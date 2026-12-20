package controller

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chzyer/readline"

	"taskmaster/internal/process"
)

// wait は、テストが止まったと判断するまでの時間。readline は端末なしでもミリ秒で応答するので、
// これを超えたら Run がどこかで止まっている。
const wait = time.Second

// testShell は、端末の代わりに io.Pipe をつないだ Shell と、ループの役をするための channel を持つ。
type testShell struct {
	sh     *Shell
	in     *io.PipeWriter // 書いた行が Readline() に届く。Close すると Readline() が io.EOF を返す（Ctrl-D と同じ）
	events chan event     // 受信しなければ、シェルの送信はそこで止まる
	done   chan struct{}
	ret    chan error // Run の戻り値。Run の中で panic したら、その値を error にして入れる

	closeDone sync.Once
	closeIn   sync.Once

	writeMu   sync.Mutex
	lastWrite chan struct{} // 直前の write の goroutine が書き終えたら閉じる
}

// newTestShell は、Shell を作って Run を別の goroutine で始める。
//
// NewShell は readline の Config を中で決めていて、入出力を差し替えられない。
// そこで、NewShell と同じフィールドの Shell をここで組み立てる。
// FuncIsTerminal で端末ではないと答えると、readline は raw モードに入らず、Stdin から 1 行ずつ読む。
// raw モードの出入りは fakeRawMode に差し替える。readline v1.5.1 の RawMode と同じく state を排他なしで読み書きするので、
// Readline() と並行に rl.Close() を呼ぶと、EnterRawMode と ExitRawMode の衝突を -race が報告する（#23）。
//
// 本番の CancelableStdin の代わりに、パイプの読み端を Shell.stdin に入れる。
// done が閉じたら見張り goroutine がこれを閉じ、Readline() が io.EOF で戻る。
func newTestShell(t *testing.T) *testShell {
	t.Helper()

	pr, pw := io.Pipe()
	raw := &fakeRawMode{}
	rl, err := readline.NewEx(&readline.Config{
		Prompt:         "taskmaster> ",
		Stdin:          pr,
		Stdout:         io.Discard,
		Stderr:         io.Discard,
		FuncIsTerminal: func() bool { return false },
		FuncMakeRaw:    raw.enter,
		FuncExitRaw:    raw.exit,
	})
	if err != nil {
		t.Fatalf("readline.NewEx: %v", err)
	}

	ts := &testShell{
		in:     pw,
		events: make(chan event),
		done:   make(chan struct{}),
		ret:    make(chan error, 1),
	}
	ts.sh = &Shell{
		rl:     rl,
		stdin:  pr,
		events: ts.events,
		done:   ts.done,
		exited: make(chan struct{}),
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				ts.ret <- fmt.Errorf("Run が panic した: %v", r)
			}
		}()
		ts.ret <- ts.sh.Run()
	}()

	t.Cleanup(func() {
		ts.closeLoop()
		ts.eof()
	})
	return ts
}

// fakeRawMode は、readline v1.5.1 の RawMode（utils.go）と同じく、Enter で state に書き、Exit で state を読む。
// 排他をしないところも同じにして、raw モードの出入りが別々の goroutine から並行に呼ばれたら -race で見つかるようにする。
type fakeRawMode struct {
	state *int
}

func (r *fakeRawMode) enter() error {
	r.state = new(int)
	return nil
}

func (r *fakeRawMode) exit() error {
	if r.state == nil {
		return nil
	}
	_ = *r.state
	return nil
}

// write は、ユーザーが 1 行打って Enter を押したのと同じ。
//
// io.Pipe への書き込みは、読み手が読むまで戻らない。シェルが送信や応答待ちで止まっていると
// テストも止まるので、別の goroutine で書く。書き込みの順番は、この呼び出しの順番に揃える。
func (ts *testShell) write(t *testing.T, line string) {
	t.Helper()
	ts.writeMu.Lock()
	prev := ts.lastWrite
	next := make(chan struct{})
	ts.lastWrite = next
	ts.writeMu.Unlock()

	go func() {
		defer close(next)
		if prev != nil {
			<-prev
		}
		io.WriteString(ts.in, line+"\n") // 後始末で書き端を閉じると ErrClosedPipe になるが、そのときはもう見ない
	}()
}

// eof は Ctrl-D と同じ。
func (ts *testShell) eof() { ts.closeIn.Do(func() { ts.in.Close() }) }

// closeLoop は、ループの Run() が抜けて done を閉じたのと同じ。
func (ts *testShell) closeLoop() { ts.closeDone.Do(func() { close(ts.done) }) }

// recvRequest は、ループの役として要求を 1 つ受け取る。
func (ts *testShell) recvRequest(t *testing.T) evRequest {
	t.Helper()
	select {
	case ev := <-ts.events:
		req, ok := ev.(evRequest)
		if !ok {
			t.Fatalf("要求ではないイベントが届いた: %#v", ev)
		}
		return req
	case err := <-ts.ret:
		t.Fatalf("要求が届く前に Run が戻った: %v", err)
	case <-time.After(wait):
		t.Fatalf("%v 待っても要求が届かない", wait)
	}
	panic("unreachable")
}

// noRequest は、wait の間に要求が届かないことを確かめる。
func (ts *testShell) noRequest(t *testing.T) {
	t.Helper()
	select {
	case ev := <-ts.events:
		t.Fatalf("要求を送らないはずが、届いた: %#v", ev)
	case err := <-ts.ret:
		t.Fatalf("Run が戻った: %v", err)
	case <-time.After(wait / 10):
	}
}

// waitExit は、Run が戻り、Exited() が閉じることを確かめて、Run の戻り値を返す。
func (ts *testShell) waitExit(t *testing.T) error {
	t.Helper()
	var err error
	select {
	case err = <-ts.ret:
	case <-time.After(wait):
		t.Fatalf("%v 待っても Run が戻らない", wait)
	}
	select {
	case <-ts.sh.Exited():
	case <-time.After(wait):
		t.Fatalf("Run は戻ったが、Exited() が閉じない")
	}
	return err
}

// TestShell_LineSendsRequest は、打った 1 行が解析済みの要求として 1 つ届くことを見る。
// 応答を返したあと、次の行も読むことまで確かめる。
func TestShell_LineSendsRequest(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "start nginx db:0")
	req := ts.recvRequest(t)
	if req.cmd != CmdStart {
		t.Errorf("cmd = %v, want CmdStart(%v)", req.cmd, CmdStart)
	}
	if want := []string{"nginx", "db:0"}; !slices.Equal(req.targets, want) {
		t.Errorf("targets = %q, want %q", req.targets, want)
	}
	if req.reply == nil {
		t.Fatal("reply が nil。ループは応答を返せない")
	}
	req.reply <- nil

	ts.write(t, "status")
	if req := ts.recvRequest(t); req.cmd != CmdStatus {
		t.Errorf("2 行目の cmd = %v, want CmdStatus(%v)", req.cmd, CmdStatus)
	}
}

// TestShell_BlankLineSendsNothing は、空行と空白だけの行をループに送らず、プロンプトに戻ることを見る。
// 次の行が普通に届けば、シェルは落ちずに読み続けている。
func TestShell_BlankLineSendsNothing(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "")
	ts.write(t, "   \t ")
	ts.write(t, "status")
	if req := ts.recvRequest(t); req.cmd != CmdStatus {
		t.Errorf("空行のあとの最初の要求の cmd = %v, want CmdStatus(%v)", req.cmd, CmdStatus)
	}
}

// TestShell_HelpStaysInShell は、help と構文エラーの行をループに送らないことを見る。
// help の文面はディスパッチ表から作れて、Controller の状態を読まないから。
func TestShell_HelpStaysInShell(t *testing.T) {
	for _, line := range []string{"help", "help start", "help foo", "quit now"} {
		t.Run(line, func(t *testing.T) {
			ts := newTestShell(t)

			ts.write(t, line)
			ts.noRequest(t)
		})
	}
}

// TestShell_EOFSendsQuit は、Ctrl-D で quit を 1 つ送り、Run が nil で戻ることを見る。
// シェルは自分で終了処理をせず、quit の要求でループの shutdown に合流させる。
func TestShell_EOFSendsQuit(t *testing.T) {
	ts := newTestShell(t)

	ts.eof()
	if req := ts.recvRequest(t); req.cmd != CmdQuit {
		t.Errorf("cmd = %v, want CmdQuit(%v)", req.cmd, CmdQuit)
	}
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
}

func TestShell_EOFWhileFollowingSendsQuit(t *testing.T) {
	ts := newTestShell(t)
	ts.sh.view = process.NewView()

	ts.write(t, "logs")
	ts.recvRequest(t).reply <- nil
	time.Sleep(wait / 10) // follow の Readline() に入るまで待つ
	ts.eof()
	if req := ts.recvRequest(t); req.cmd != CmdQuit {
		t.Errorf("cmd = %v, want CmdQuit(%v)", req.cmd, CmdQuit)
	}
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
}

// TestShell_DoneWhileReading は、Readline() で入力を待っている間に done が閉じたら、
// quit を送らずに Run が戻ることを見る。
//
// done が閉じたときには、ループはもう events を受信していない。ここで quit を送ると、
// 受け手のいない channel への送信で止まり、main が <-Exited() から先に進まない。
//
// 1 行読ませてから閉じるので、2 回目の Readline() が raw モードに入ったあとに done が閉じる。
// 見張り goroutine が rl.Close() を呼んでいたころは、ここで EnterRawMode と ExitRawMode が衝突していた（#23）。
func TestShell_DoneWhileReading(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "status")
	ts.recvRequest(t).reply <- nil
	ts.closeLoop()
	ts.waitExit(t)
}

// TestShell_DoneWhileSending は、要求を送ろうとしている間に done が閉じたら、Run が戻ることを見る。
// ループが受信しないまま抜けた場合に当たる。
func TestShell_DoneWhileSending(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "status")
	time.Sleep(wait / 10) // シェルが送信で止まるまで待つ。誰も events を受信しない
	ts.closeLoop()
	ts.waitExit(t)
}

// TestShell_DoneWhileWaitingReply は、応答を待っている間に done が閉じたら、Run が戻ることを見る。
// ループが要求を受け取ったあと、応答を返さずに抜けた場合に当たる。
func TestShell_DoneWhileWaitingReply(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "status")
	ts.recvRequest(t) // 応答は返さない
	ts.closeLoop()
	ts.waitExit(t)
}

func TestShell_DoneWhileFollowing(t *testing.T) {
	ts := newTestShell(t)
	ts.sh.view = process.NewView()

	ts.write(t, "logs")
	ts.recvRequest(t).reply <- nil
	time.Sleep(wait / 10)
	ts.closeLoop()
	ts.waitExit(t)
}

// TestShell_WaitsReplyBeforeNextLine は、応答が返るまで次の要求を送らないことを見る。
// 先に次の行を送ると、応答の表示と次のプロンプトの順番が入れ替わる。
func TestShell_WaitsReplyBeforeNextLine(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "status")
	req := ts.recvRequest(t)
	ts.write(t, "status")
	ts.noRequest(t)

	req.reply <- nil
	if req := ts.recvRequest(t); req.cmd != CmdStatus {
		t.Errorf("応答のあとの cmd = %v, want CmdStatus(%v)", req.cmd, CmdStatus)
	}
}

func TestCheckTarget(t *testing.T) {
	tests := []struct {
		target string
		ok     bool
	}{
		{"all", true},
		{"app", true},
		{"app:0", true},
		{"app:12", true},
		{"all:0", false},
		{":0", false},
		{"app:", false},
		{"app:-1", false},
		{"app:+1", false},
		{"app:x", false},
		{"app:0:1", false},
	}
	for _, tt := range tests {
		err := checkTarget(tt.target)
		if (err == nil) != tt.ok {
			t.Errorf("checkTarget(%q) = %v, want ok=%v", tt.target, err, tt.ok)
		}
	}
}

func TestParseLine(t *testing.T) {
	tests := []struct {
		line    string
		wantErr string
		want    string   // エラーが無いときのエントリの名前
		args    []string // エラーが無いときの対象。help ではコマンド名
	}{
		{line: "foo", wantErr: `foo: unknown command (type "help")`},
		{line: "start", wantErr: "start: requires a target\nstart <target>..."},
		{line: "stop", wantErr: "stop: requires a target\nstop <target>..."},
		{line: "restart", wantErr: "restart: requires a target\nrestart <target>..."},
		{line: "reload now", wantErr: "reload: takes no arguments"},
		{line: "quit now", wantErr: "quit: takes no arguments"},
		{line: "start :0", wantErr: `":0": missing program name`},
		{line: "start workers:", wantErr: `"workers:": missing index after ':'`},
		{line: "start workers:x", wantErr: `"workers:x": index must be a non-negative integer`},
		{line: "start all:0", wantErr: `"all:0": all does not take an index`},
		{line: "status nginx:x", wantErr: `"nginx:x": index must be a non-negative integer`},
		{line: "help foo", wantErr: `foo: unknown command (type "help")`},
		{line: "help start stop", wantErr: "help: takes at most one argument"},
		{line: "help workers:x", wantErr: `workers:x: unknown command (type "help")`},
		{line: "status", want: "status"},
		{line: "logs", want: "logs"},
		{line: "reload", want: "reload"},
		{line: "quit", want: "quit"},
		{line: "start workers:2 all", want: "start", args: []string{"workers:2", "all"}},
		{line: "help", want: "help"},
		{line: "help start", want: "help", args: []string{"start"}},
	}
	for _, tt := range tests {
		t.Run(tt.line, func(t *testing.T) {
			c, args, err := parseLine(strings.Fields(tt.line))
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if c.name != tt.want {
				t.Errorf("name = %q, want %q", c.name, tt.want)
			}
			if !slices.Equal(args, tt.args) {
				t.Errorf("args = %q, want %q", args, tt.args)
			}
		})
	}
}

// TestHelpText は、一覧と help start / help logs の文面が wiki の Shell-Commands.md の help の節と同じであることを見る。
func TestHelpText(t *testing.T) {
	wantList := `status  [<target>...]  show status (all processes when no target)
start   <target>...    start processes
stop    <target>...    stop processes
restart <target>...    stop processes, then start them
reload                 reread the config file and apply the changes
quit                   stop all processes and exit (also Ctrl-D)
logs    [<target>...]  follow output of processes (q to go back)
help    [<command>]    show this list, or details of <command>

<target> is <name>, <name>:<index> or all`
	if got := helpList(); got != wantList {
		t.Errorf("helpList() =\n%s\nwant\n%s", got, wantList)
	}

	details := map[string]string{
		"start": `start <target>...
  Start processes that are STOPPED, EXITED or FATAL.
  A STOPPING process starts after it reaches STOPPED.
  <name> and all skip processes that are already started.
  <name>:<index> reports them as an error.
  Returns when the process enters STARTING. Use status to see if it reaches RUNNING.`,
		"logs": `logs [<target>...]
  Follow stdout and stderr of processes (all processes when no target).
  Each line starts with <name>:<index>/<pid>, then | for stdout or ! for stderr.
  Press q, Ctrl-C or Esc to go back to the prompt.
  Output written before logs is in the output files.`,
	}
	for name, want := range details {
		c, ok := lookupCommand(name)
		if !ok {
			t.Fatalf("%s が表に無い", name)
		}
		if got := helpDetail(c); got != want {
			t.Errorf("help %s =\n%s\nwant\n%s", name, got, want)
		}
	}

	for _, c := range commands {
		if c.detail == "" {
			t.Errorf("%s に詳細が無い", c.name)
		}
	}
}

// TestShell_DoneBeforeAnyLine は、1 行も読ませないうちに done が閉じても、Run が戻ることを見る。
// 起動の直後に shutdown が始まった場合に当たる。
func TestShell_DoneBeforeAnyLine(t *testing.T) {
	ts := newTestShell(t)

	ts.closeLoop()
	ts.waitExit(t)
}
