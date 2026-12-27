package controller

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"taskmaster/internal/config"
	"taskmaster/internal/process"
)

// ここのテストは testing/synctest の中でイベントループ（run）を動かし、starttime・stoptime・backoff を偽の時計で進める。
// 偽の時計は、synctest の中の goroutine がすべて channel や time.Sleep で止まったときにだけ進む。
// 子の終了を cmd.Wait() で待つ goroutine はシステムコールの中にいるので、子が生きている間は時計が進まない。
// そのため、時計を進めるのは、子がすぐ終わるか、子を止め終えたあとにする。

// bubbleLoop は、synctest の中で作った Controller と、そのイベントログ。
type bubbleLoop struct {
	c   *Controller
	log *lockedBuffer
}

// newBubbleLoop は、synctest.Test に渡した関数の中から呼ぶ。シグナルは受けないので、run を直接動かす。
func newBubbleLoop(t *testing.T, programs map[string]config.Program) *bubbleLoop {
	t.Helper()
	c, err := New("", &config.Config{Programs: programs})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var buf lockedBuffer
	go c.run(slog.New(slog.NewTextHandler(&buf, nil)))
	return &bubbleLoop{c: c, log: &buf}
}

// request は要求を 1 つ送って応答を返す。時間切れは持たない。ループが応答しなければ synctest がデッドロックとして報告する。
func (b *bubbleLoop) request(cmd Command, targets ...string) []string {
	reply := make(chan []string, 1)
	b.c.events <- evRequest{cmd: cmd, targets: targets, reply: reply}
	return <-reply
}

func (b *bubbleLoop) state(t *testing.T, id string) process.State {
	t.Helper()
	got := b.request(CmdStatus, id)
	if len(got) != 2 {
		t.Fatalf("status %s = %q, want 見出しと 1 行", id, got)
	}
	name := strings.Fields(got[1])[1]
	for s := process.Stopped; s <= process.Fatal; s++ {
		if s.String() == name {
			return s
		}
	}
	t.Fatalf("status %s の状態の欄 %q を読めない", id, name)
	return 0
}

// quit は quit を送り、run が返るのを待つ。
func (b *bubbleLoop) quit() {
	b.request(CmdQuit)
	<-b.c.done
}

// logLine は、イベントログの 1 行を、偽の時計の開始からの経過時間と、time= を除いた本文に分けたもの。
type logLine struct {
	at   time.Duration
	text string
}

// lines は、イベントログのうち、msg= が msgs のどれかの行を返す。
func (b *bubbleLoop) lines(t *testing.T, origin time.Time, msgs ...string) []logLine {
	t.Helper()
	var out []logLine
	for _, l := range b.log.lines() {
		head, rest, ok := strings.Cut(l, " ")
		if !ok || !strings.HasPrefix(head, "time=") {
			continue
		}
		if !slices.ContainsFunc(msgs, func(m string) bool { return strings.HasPrefix(rest, "level=") && strings.Contains(rest, " msg="+m+" ") }) {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(head, "time="))
		if err != nil {
			t.Fatalf("time の欄を読めない: %s", l)
		}
		out = append(out, logLine{at: at.Sub(origin), text: rest})
	}
	return out
}

func exitsAtOnce(startretries int) config.Program {
	return config.Program{
		Cmd:          config.Command{"false"},
		Numprocs:     1,
		Starttime:    1,
		Startretries: startretries,
		Stopsignal:   config.Stopsignal(syscall.SIGTERM),
		Stoptime:     1,
	}
}

// TestBubble_BackoffDelaysAndFatalRestart は、starttime の前に終わる子の再試行が、n 回目の失敗の n × backoffUnit 後に起動し、
// startretries を超えたら FATAL に入ることを見る。FATAL のまま 1 時間たっても起動せず、
// そこへ start を送ると、再試行の回数を 1 から数え直して同じ間隔で起動し直すことも見る。
// 子は false で、起動するとすぐ終わるので、偽の時計を止めない。
func TestBubble_BackoffDelaysAndFatalRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBubbleLoop(t, map[string]config.Program{"app": exitsAtOnce(3)})
		defer b.quit()

		// 1 回分の起動から FATAL までの遷移。経過時間は、その回の start を送った時刻から数える。
		round := []logLine{
			{0, "from=STOPPED to=STARTING"},
			{0, "from=STARTING to=BACKOFF retries=1 delay=500ms"},
			{500 * time.Millisecond, "from=BACKOFF to=STARTING"},
			{500 * time.Millisecond, "from=STARTING to=BACKOFF retries=2 delay=1s"},
			{1500 * time.Millisecond, "from=BACKOFF to=STARTING"},
			{1500 * time.Millisecond, "from=STARTING to=BACKOFF retries=3 delay=1.5s"},
			{3 * time.Second, "from=BACKOFF to=STARTING"},
			{3 * time.Second, "from=STARTING to=BACKOFF retries=4"},
			{3 * time.Second, "from=BACKOFF to=FATAL retries=4"},
		}
		fatalToStarting := slices.Clone(round)
		fatalToStarting[0].text = "from=FATAL to=STARTING"

		origin := time.Now()
		b.request(CmdStart, "app")
		time.Sleep(time.Hour)
		if got := b.state(t, "app:0"); got != process.Fatal {
			t.Fatalf("1 時間後の状態 = %s, want FATAL", got)
		}

		restart := time.Now()
		b.request(CmdStart, "app")
		time.Sleep(time.Hour)
		if got := b.state(t, "app:0"); got != process.Fatal {
			t.Fatalf("FATAL から start を送った 1 時間後の状態 = %s, want FATAL", got)
		}

		lines := b.lines(t, origin, "transition")
		if len(lines) != 2*len(round) {
			t.Fatalf("遷移の行が %d 行, want %d 行\n%s", len(lines), 2*len(round), joinLines(lines))
		}
		for i, want := range slices.Concat(round, fatalToStarting) {
			got := lines[i]
			if i >= len(round) {
				want.at += restart.Sub(origin)
			}
			if got.at != want.at || !hasAttrs(got.text, want.text) {
				t.Errorf("遷移の %d 行目 = %v %s, want %v に %s", i+1, got.at, got.text, want.at, want.text)
			}
		}
	})
}

// TestBubble_Describe は、FATAL になったプロセスの describe が、起動した回数、直前の終わり方、直近 5 件の遷移を出すことを見る。
// 遷移は to が、終わり方は evExited が記録する。exec に失敗したときは子が無いので、終わり方は - のまま。
// 続けて 2 回打っても同じ行を返すことも見る。
func TestBubble_Describe(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prog     config.Program
		lastExit string
	}{
		{"子がすぐ終わる", exitsAtOnce(2), "exit status 1"},
		{"exec に失敗する", missing(2), "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBubbleLoop(t, map[string]config.Program{"app": tc.prog})
				defer b.quit()

				b.request(CmdStart, "app")
				time.Sleep(time.Minute) // 再試行を使い切って FATAL に入る
				got := b.request(CmdDescribe, "app:0")

				for _, want := range []string{"State:        FATAL", "Starts:       3", "Last Exit:    " + tc.lastExit} {
					if !slices.Contains(got, want) {
						t.Errorf("%q の行が無い\n%s", want, strings.Join(got, "\n"))
					}
				}

				head := slices.Index(got, "Transitions:")
				if head < 0 {
					t.Fatalf("Transitions の行が無い\n%s", strings.Join(got, "\n"))
				}
				var steps []string
				for _, l := range got[head+1:] {
					steps = append(steps, strings.Join(strings.Fields(l)[1:4], " "))
				}
				want := []string{
					"BACKOFF -> FATAL",
					"STARTING -> BACKOFF",
					"BACKOFF -> STARTING",
					"STARTING -> BACKOFF",
					"BACKOFF -> STARTING",
				}
				if !slices.Equal(steps, want) {
					t.Errorf("Transitions = %q, want %q", steps, want)
				}

				if again := b.request(CmdDescribe, "app:0"); !slices.Equal(again, got) {
					t.Errorf("2 回目の describe が 1 回目と違う\n1 回目:\n%s\n2 回目:\n%s", strings.Join(got, "\n"), strings.Join(again, "\n"))
				}
			})
		})
	}
}

// TestBubble_StopStaysStopped は、autorestart: always のプロセスを STARTING か RUNNING で stop したあと、
// 1 時間たっても STOPPED のまま起動しないことを見る。
// その間に、stop で設定した stoptime のタイマーが発火する。STARTING で止めたときは、起動したときに設定した starttime のタイマーも発火する。
// どちらのタイマーも、STOPPED のプロセスには何もしない（状態を変えず、SIGKILL も送らない）。
//
// 子は sleep で、生きている間は偽の時計が進まない。starttime: 0 のタイマーは時計を進めずに発火するので、RUNNING には進める。
func TestBubble_StopStaysStopped(t *testing.T) {
	for _, tc := range []struct {
		name      string
		starttime int
		state     process.State
	}{
		{"STARTING", 5, process.Starting},
		{"RUNNING", 0, process.Running},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := sleeper(1)
				p.Starttime = tc.starttime
				p.Stoptime = 10
				p.Autorestart = config.Always
				b := newBubbleLoop(t, map[string]config.Program{"app": p})
				defer b.quit()

				b.request(CmdStart, "app")
				for i := 0; b.state(t, "app:0") != tc.state; i++ {
					if i == 10000 {
						t.Fatalf("status を 10000 回見ても %s に進まない", tc.state)
					}
				}
				b.request(CmdStop, "app")
				synctest.Wait()
				if got := b.state(t, "app:0"); got != process.Stopped {
					t.Fatalf("stop のあとの状態 = %s, want STOPPED", got)
				}

				time.Sleep(time.Hour)
				if got := b.state(t, "app:0"); got != process.Stopped {
					t.Errorf("stop の 1 時間後の状態 = %s, want STOPPED のまま", got)
				}
				if spawns := b.lines(t, time.Time{}, "spawn"); len(spawns) != 1 {
					t.Errorf("spawn の行が %d 行, want 1 行\n%s", len(spawns), joinLines(spawns))
				}
				if kills := b.lines(t, time.Time{}, "kill"); len(kills) != 0 {
					t.Errorf("STOPPED のプロセスに SIGKILL を送った\n%s", joinLines(kills))
				}
			})
		})
	}
}

// TestBubble_TimersAfterRunReturns は、run が返ったあとにタイマーが発火しても、
// イベントを送る goroutine が止まったまま残らないことを見る。
// events のバッファ（64）より多いタイマーを残して quit する。run が返ったあとは誰も events を読まない。
// 送る goroutine が残ると、synctest.Test は終わるときにデッドロックとして報告する。
func TestBubble_TimersAfterRunReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := exitsAtOnce(3)
		p.Numprocs = 70
		b := newBubbleLoop(t, map[string]config.Program{"app": p})

		b.request(CmdStart, "app")
		synctest.Wait() // 70 個の子が終わり、どれも BACKOFF に入る。backoff と starttime のタイマーが 70 個ずつ残る
		b.quit()
		time.Sleep(time.Hour)
	})
}

// hasAttrs は、line が want の空白区切りの属性をすべて持つかを見る。
func hasAttrs(line, want string) bool {
	for a := range strings.FieldsSeq(want) {
		if !hasAttr(line, a) {
			return false
		}
	}
	return true
}

func joinLines(lines []logLine) string {
	var b strings.Builder
	for _, l := range lines {
		fmt.Fprintf(&b, "%v %s\n", l.at, l.text)
	}
	return b.String()
}
