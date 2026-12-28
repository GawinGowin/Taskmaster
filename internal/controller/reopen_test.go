package controller

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"taskmaster/internal/process"
)

// sayUp は、起動するたびに up を 1 行書く。
const sayUp = `cmd: ["sh", "-c", "echo up; exec sleep 30"]`

// awaitLines は、path に line の行が n 行以上出るまで 3 秒まで待つ。path が無い間も待つ。
func awaitLines(t *testing.T, path, line string, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, err := os.ReadFile(path)
		got := 0
		for l := range strings.Lines(string(b)) {
			if l == line+"\n" {
				got++
			}
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("3 秒待っても %s に %q が %d 行出ない（err = %v）\n%s", path, line, n, err, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// countFDs は、このプロセスの fd のうち、リンク先が target のものを数える。
// 消したファイルの fd は、リンク先が「<パス> (deleted)」になる。
func countFDs(t *testing.T, target string) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if got, _ := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); got == target {
			n++
		}
	}
	return n
}

// TestStart_ReopensRemovedOutput は、動作中に消した出力ファイルが、次に子を起動するときに同じパスに作り直され、
// 消したファイルの fd が残らないことを、起動の経路ごとに見る。
func TestStart_ReopensRemovedOutput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(t *testing.T, l *reloadLoop, src string)
	}{
		{"restart", func(t *testing.T, l *reloadLoop, _ string) {
			request(t, l.c, CmdRestart, "app")
		}},
		{"stop のあとの start", func(t *testing.T, l *reloadLoop, _ string) {
			request(t, l.c, CmdStop, "app")
			awaitState(t, l.c, "app:0", process.Stopped)
			request(t, l.c, CmdStart, "app")
		}},
		{"autorestart", func(t *testing.T, l *reloadLoop, _ string) {
			if err := syscall.Kill(pidOf(t, l.c, "app:0"), syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}},
		{"reload で設定が変わる", func(t *testing.T, l *reloadLoop, src string) {
			l.reload(t, src+"    env: {CHANGED: \"1\"}\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out.log")
			src := yamlConfig(yamlProgram("app", sayUp, "stdout: "+out, "stderr: "+out,
				"autorestart: always", quick, stopFast))
			l := newReloadLoop(t, src)
			awaitState(t, l.c, "app:0", process.Running)
			awaitLines(t, out, "up", 1)

			if err := os.Remove(out); err != nil {
				t.Fatal(err)
			}
			tc.start(t, l, src)

			awaitLines(t, out, "up", 1)
			if n := countFDs(t, out); n != 1 {
				t.Errorf("%s を開いている fd が %d 本, want 1 本", out, n)
			}
			if n := countFDs(t, out+" (deleted)"); n != 0 {
				t.Errorf("消したファイルの fd が %d 本残っている", n)
			}
		})
	}
}

// TestStart_KeepsOutputInPlace は、出力ファイルが元のパスにあれば作り直さず、再起動の前の行に続けて書くことを見る。
func TestStart_KeepsOutputInPlace(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.log")
	l := newReloadLoop(t, yamlConfig(yamlProgram("app", sayUp, "stdout: "+out, quick, stopFast)))
	awaitLines(t, out, "up", 1)
	before, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}

	request(t, l.c, CmdRestart, "app")
	awaitLines(t, out, "up", 2)

	after, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Error("元のパスにあるファイルを作り直した")
	}
	if n := countFDs(t, out); n != 1 {
		t.Errorf("%s を開いている fd が %d 本, want 1 本", out, n)
	}
}

// TestStart_ReopenLosesNoLine は、出力ファイルの名前を変えてから、同じパスに書く別の program を再起動すると、
// 動いたままの program の出力も新しいファイルに移り、切り替えの前後で行が欠けないことを見る。
func TestStart_ReopenLosesNoLine(t *testing.T) {
	const counter = `cmd: ["sh", "-c", "i=0; while :; do i=$$((i+1)); echo $$i; sleep 0.01; done"]`
	for _, tc := range []struct {
		name     string
		recreate bool
	}{
		{"パスにファイルが無い", false},
		{"パスが別のファイルに替わっている", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out.log")
			rotated := out + ".1"
			l := newReloadLoop(t, yamlConfig(
				yamlProgram("quiet", sleep30, "stdout: "+out, quick, stopFast),
				yamlProgram("writer", counter, "stdout: "+out, quick, stopFast),
			))
			awaitLines(t, out, "1", 1)
			time.Sleep(100 * time.Millisecond) // フラッシュの間隔（200 ms）の途中で切り替え、行がたまった状態にする

			if err := os.Rename(out, rotated); err != nil {
				t.Fatal(err)
			}
			if tc.recreate {
				writeConfig(t, out, "")
			}
			request(t, l.c, CmdRestart, "quiet")

			deadline := time.Now().Add(3 * time.Second)
			for {
				if fi, err := os.Stat(out); err == nil && fi.Size() > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("3 秒待っても、動いたままの writer の行が %s に出ない", out)
				}
				time.Sleep(10 * time.Millisecond)
			}
			l.finish(t)
			if err := l.c.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			for i, line := range strings.Fields(readFile(t, rotated) + readFile(t, out)) {
				if line != strconv.Itoa(i+1) {
					t.Fatalf("2 つのファイルをつなげた %d 行目 = %q, want %d", i+1, line, i+1)
				}
			}
		})
	}
}

// TestStart_ReopenFailureIsStartFailure は、出力ファイルを開き直せないときに、起動失敗として BACKOFF に入り、
// その行に前の世代の pid が付かないことを見る。
// 同じファイルに書く app:1 は動き続け、開き直せるようになったら、app:0 の start で両方の出力が新しいファイルに出る。
func TestStart_ReopenFailureIsStartFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.log")
	l := newReloadLoop(t, yamlConfig(yamlProgram("app",
		`cmd: ["sh", "-c", "while :; do echo $$$$; sleep 0.05; done"]`,
		"numprocs: 2", "startretries: 0", "stdout: "+out, quick, stopFast)))
	awaitState(t, l.c, "app:0", process.Running)
	awaitState(t, l.c, "app:1", process.Running)

	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	request(t, l.c, CmdRestart, "app:0")
	awaitState(t, l.c, "app:0", process.Fatal)
	if got := stateOf(t, l.c, "app:1"); got != process.Running.String() {
		t.Errorf("app:1 の状態 = %s, want RUNNING のまま", got)
	}
	lines := l.log.lines()
	backoff := mustIndexAfter(t, lines, -1, "msg=transition id=app:0 from=STARTING to=BACKOFF")
	if !strings.Contains(lines[backoff], out) {
		t.Errorf("BACKOFF の行に、開けなかったパス %s が無い: %s", out, lines[backoff])
	}
	if strings.Contains(lines[backoff], " pid=") {
		t.Errorf("BACKOFF の行に、起動していない世代の pid が付いている: %s", lines[backoff])
	}

	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	request(t, l.c, CmdStart, "app:0")
	awaitState(t, l.c, "app:0", process.Running)
	awaitLines(t, out, strconv.Itoa(pidOf(t, l.c, "app:0")), 1)
	awaitLines(t, out, strconv.Itoa(pidOf(t, l.c, "app:1")), 1)
}

// TestStart_KeepsOutputWhenUnknown は、出力ファイルが元のパスにあるかを権限不足で確かめられないとき、
// 開いてあるファイルに書き続け、起動も失敗しないことを見る。
// -u でユーザーを変えたあとは、root で開いた出力ファイルのディレクトリをたどれないことがある。
func TestStart_KeepsOutputWhenUnknown(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root はディレクトリの権限に関係なくたどれる")
	}
	dir := filepath.Join(t.TempDir(), "log")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.log")
	l := newReloadLoop(t, yamlConfig(yamlProgram("app", sayUp, "startretries: 0", "stdout: "+out, quick, stopFast)))
	awaitLines(t, out, "up", 1)

	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	pid := pidOf(t, l.c, "app:0")
	request(t, l.c, CmdRestart, "app")
	l.awaitLog(t, "msg=transition id=app:0 from=STOPPING to=STOPPED")
	awaitState(t, l.c, "app:0", process.Running)
	if got := pidOf(t, l.c, "app:0"); got == pid {
		t.Fatalf("pid が %d のまま。起動し直していない", pid)
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	awaitLines(t, out, "up", 2)
}
