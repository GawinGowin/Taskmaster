package process

import (
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"syscall"
	"taskmaster/internal/config"
	"testing"
	"time"
)

var describeNow = time.Date(2026, 11, 7, 20, 2, 0, 0, time.Local)

// describeProc は、起動に 3 回失敗して FATAL になった earlyexit:0 を返す。
// 各ケースは、見たいフィールドだけを書き換えて使う。
func describeProc() *Process {
	p := New(&config.Program{
		Cmd:          config.Command{"/path/to/Taskmaster/scripts/test.sh"},
		Numprocs:     1,
		Autorestart:  config.Unexpected,
		Exitcodes:    config.ExitCodes{0},
		Starttime:    5,
		Startretries: 2,
		Stopsignal:   config.Stopsignal(syscall.SIGTERM),
		Stoptime:     10,
		Stdout:       "/tmp/tm-earlyexit.stdout",
		Stderr:       "/tmp/tm-earlyexit.stderr",
	}, "earlyexit", 0, nil, nil, nil)

	at := func(sec int) time.Time { return time.Date(2026, 11, 7, 20, 1, sec, 0, time.Local) }
	p.state = Fatal
	p.gen = 3
	p.retries = 0                    // FATAL になるときに 0 へ戻る
	p.proc = &os.Process{Pid: 41050} // 子が終了しても最後の値が残る
	p.started = at(5)
	p.stopped = at(6)
	p.lastExit = "exit status 1"
	p.history = []Transition{
		{time: at(3), from: Backoff, next: Starting},
		{time: at(4), from: Starting, next: Backoff, attrs: []slog.Attr{
			slog.Int("exitcode", 1), slog.Int("retries", 2), slog.Int("startretries", 2), slog.Duration("delay", time.Second),
		}},
		{time: at(5), from: Backoff, next: Starting},
		{time: at(6), from: Starting, next: Backoff, attrs: []slog.Attr{
			slog.Int("exitcode", 1), slog.Int("retries", 3), slog.Int("startretries", 2),
		}},
		{time: at(6), from: Backoff, next: Fatal, attrs: []slog.Attr{
			slog.Int("retries", 3), slog.Int("startretries", 2),
		}},
	}
	return p
}

// section は label の行と、それに続く字下げされた行を返す。label が無ければ空を返す。
func section(out []string, label string) string {
	var got []string
	for _, l := range out {
		if len(got) > 0 {
			if !strings.HasPrefix(l, " ") {
				break
			}
			got = append(got, l)
		} else if strings.HasPrefix(l, label+":") {
			got = append(got, l)
		}
	}
	return strings.Join(got, "\n")
}

// quoted は、行末の空白も見えるように 1 行ずつ引用符で囲む。
func quoted(lines []string) string {
	var b strings.Builder
	for _, l := range lines {
		fmt.Fprintf(&b, "%q\n", l)
	}
	return b.String()
}

// TestAddTransition は、遷移を 5 件まで持ち、6 件目からは一番古いものを捨てることを見る。
func TestAddTransition(t *testing.T) {
	for _, tc := range []struct {
		calls int
		want  []int64 // 残る遷移が何回目の呼び出しのものか。古い順
	}{
		{0, nil},
		{1, []int64{1}},
		{5, []int64{1, 2, 3, 4, 5}},
		{6, []int64{2, 3, 4, 5, 6}},
	} {
		p := New(minimal(), "p", 0, nil, nil, nil)
		for i := range tc.calls {
			p.AddTransition(Stopped, Starting, []slog.Attr{slog.Int("n", i+1)})
		}
		var got []int64
		for _, h := range p.history {
			got = append(got, h.attrs[0].Value.Int64())
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%d 回呼んだあとに残る遷移 = %v, want %v", tc.calls, got, tc.want)
		}
	}
}

// 項目の順序と桁揃えも含めて、出力の全体を見る。
func TestGenerateDescription(t *testing.T) {
	want := strings.Split(`Name:         earlyexit:0
State:        FATAL
Pid:          -
Uptime:       -
Starts:       3
Last Exit:    exit status 1
Cmd:
  - "/path/to/Taskmaster/scripts/test.sh"
Autorestart:  unexpected (exitcodes: 0)
Start:        starttime 5s, startretries 2
Stop:         signal SIGTERM, stoptime 10s
Stdout:       /tmp/tm-earlyexit.stdout
Stderr:       /tmp/tm-earlyexit.stderr
Transitions:
  20:01:06  BACKOFF  -> FATAL     retries=3 startretries=2
  20:01:06  STARTING -> BACKOFF   exitcode=1 retries=3 startretries=2
  20:01:05  BACKOFF  -> STARTING
  20:01:04  STARTING -> BACKOFF   exitcode=1 retries=2 startretries=2 delay=1s
  20:01:03  BACKOFF  -> STARTING`, "\n")

	got := describeProc().Describe(describeNow)
	if !slices.Equal(got, want) {
		t.Errorf("\ngot:\n%s\nwant:\n%s", quoted(got), quoted(want))
	}
}

// 項目ごとに見る。実装の途中でも、書き終えた項目のケースから通る。
func TestGenerateDescription_Fields(t *testing.T) {
	running := func(s State) func(*Process) {
		return func(p *Process) {
			p.state = s
			p.started = describeNow.Add(-62 * time.Second)
		}
	}
	neverStarted := func(p *Process) {
		p.state = Stopped
		p.gen = 0
		p.proc = nil
		p.started, p.stopped = time.Time{}, time.Time{}
		p.lastExit = ""
		p.history = nil
	}

	for _, tc := range []struct {
		name  string
		setup func(p *Process)
		want  map[string]string // ラベル → その項目の出力
	}{
		{
			name: "STARTING は pid と uptime を出す", setup: running(Starting),
			want: map[string]string{
				"State": "State:        STARTING", "Pid": "Pid:          41050", "Uptime": "Uptime:       62s",
			},
		},
		{
			name: "RUNNING は pid と uptime を出す", setup: running(Running),
			want: map[string]string{
				"State": "State:        RUNNING", "Pid": "Pid:          41050", "Uptime": "Uptime:       62s",
			},
		},
		{
			name: "STOPPING は pid と uptime を出す", setup: running(Stopping),
			want: map[string]string{
				"State": "State:        STOPPING", "Pid": "Pid:          41050", "Uptime": "Uptime:       62s",
			},
		},
		{
			name: "FATAL は最後の pid が残っていても出さない", setup: func(p *Process) {},
			want: map[string]string{"Pid": "Pid:          -", "Uptime": "Uptime:       -"},
		},
		{
			name: "一度も起動していない", setup: neverStarted,
			want: map[string]string{
				"Pid": "Pid:          -", "Uptime": "Uptime:       -", "Starts": "Starts:       0",
				"Last Exit": "Last Exit:    -", "Transitions": "Transitions:  -",
			},
		},
		{
			name: "出力先が空", setup: func(p *Process) { p.prog.Stdout, p.prog.Stderr = "", "" },
			want: map[string]string{"Stdout": "Stdout:       -", "Stderr": "Stderr:       -"},
		},
		{
			name: "cmd は引数 1 つにつき 1 行",
			setup: func(p *Process) {
				p.prog.Cmd = config.Command{"/bin/sh", "-c", "date +%T 1>&2; sleep 1"}
			},
			want: map[string]string{
				"Cmd": "Cmd:\n  - \"/bin/sh\"\n  - \"-c\"\n  - \"date +%T 1>&2; sleep 1\"",
			},
		},
		{
			name: "遷移は新しい順", setup: func(p *Process) { p.history = p.history[:2] },
			want: map[string]string{
				"Transitions": "Transitions:\n" +
					"  20:01:04  STARTING -> BACKOFF   exitcode=1 retries=2 startretries=2 delay=1s\n" +
					"  20:01:03  BACKOFF  -> STARTING",
			},
		},
		{
			name: "空白を含む属性の値だけ引用符で囲む",
			setup: func(p *Process) {
				p.history = []Transition{{
					time: describeNow, from: Starting, next: Backoff, attrs: []slog.Attr{
						slog.String("err", "fork/exec /nonexistent: no such file or directory"), slog.Int("retries", 1),
					},
				}}
			},
			want: map[string]string{
				"Transitions": "Transitions:\n" +
					"  20:02:00  STARTING -> BACKOFF   err=\"fork/exec /nonexistent: no such file or directory\" retries=1",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := describeProc()
			tc.setup(p)

			out := p.Describe(describeNow)
			t.Logf("出力:\n%s", strings.Join(out, "\n"))

			for label, want := range tc.want {
				if got := section(out, label); got != want {
					t.Errorf("%s:\ngot  %q\nwant %q", label, got, want)
				}
			}
		})
	}
}
