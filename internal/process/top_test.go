package process

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestTop は、値がプロセスグループの合計になることと、子がいないプロセスの行が - になることを見る。
func TestTop(t *testing.T) {
	// 計算で CPU 時間を使ってから sleep に変わるので、ブレークポイントで止めていても TIME と RSS が動かない。
	script := `(i=0; while [ $i -lt 50000 ]; do i=$((i+1)); done; exec sleep 600) & sleep 600 & wait`
	busy := New(shell(script), "busy", 0, nil, nil, nil)
	wait, err := busy.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-busy.Pid(), syscall.SIGKILL)
		_, _ = wait()
	})
	busy.SetState(Running)
	manual := New(minimal(), "manual", 0, nil, nil, nil)

	time.Sleep(time.Second) // 計算が終わるのを待つ

	minElapsed := time.Since(busy.Started())
	lines := Top([]*Process{busy, manual})
	maxElapsed := time.Since(busy.Started())
	t.Logf("Top() =\n%s", strings.Join(lines, "\n"))

	if len(lines) != 3 {
		t.Fatalf("行数 = %d, want 3", len(lines))
	}
	if got, want := strings.Fields(lines[0]), []string{"NAME", "PID", "CPU%", "TIME", "RSS", "PROCS"}; !slices.Equal(got, want) {
		t.Errorf("見出し = %q, want %q", got, want)
	}
	if got, want := strings.Fields(lines[2]), []string{"manual:0", "-", "-", "-", "-", "-"}; !slices.Equal(got, want) {
		t.Errorf("子がいない行 = %q, want %q", got, want)
	}

	got := strings.Fields(lines[1])
	if len(got) != 7 {
		t.Fatalf("busy:0 の行 = %q, want 7 語", got)
	}
	rss, procs := groupRSS(t, busy.Pid())
	want := []string{"busy:0", strconv.Itoa(busy.Pid()), got[2], got[3], strconv.Itoa(rss / 1024), "K", strconv.Itoa(procs)}
	if !slices.Equal(got, want) {
		t.Errorf("busy:0 の行 = %q, want %q", got, want)
	}
	cpu, err := time.ParseDuration(got[3])
	if err != nil || cpu <= 0 || cpu%(10*time.Millisecond) != 0 {
		t.Errorf("TIME = %q, want 10ms の倍数で 0 より大きい値", got[3])
	}
	rate, err := strconv.ParseFloat(got[2], 64)
	lo, hi := 100*cpu.Seconds()/maxElapsed.Seconds(), 100*cpu.Seconds()/minElapsed.Seconds()
	if err != nil || rate < lo-0.05 || rate > hi+0.05 {
		t.Errorf("CPU%% = %q, want %.1f 以上 %.1f 以下", got[2], lo, hi)
	}
}

func groupRSS(t *testing.T, pgid int) (bytes, procs int) {
	t.Helper()
	dirs, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		pid, _ := strconv.Atoi(filepath.Base(dir))
		if g, err := syscall.Getpgid(pid); err != nil || g != pgid {
			continue
		}
		var size, resident int
		statm, err := os.ReadFile(filepath.Join(dir, "statm"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Sscan(string(statm), &size, &resident); err != nil {
			t.Fatal(err)
		}
		bytes += resident * os.Getpagesize()
		procs++
	}
	return bytes, procs
}
