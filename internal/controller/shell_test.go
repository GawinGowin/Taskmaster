package controller

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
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
	events chan event     // newTestShell ではバッファなしで、受信しなければシェルの送信はそこで止まる
	done   chan struct{}
	ret    chan error  // Run の戻り値。Run の中で panic したら、その値を error にして入れる
	out    *syncBuffer // rl.Stdout() に書かれた内容

	// 端末ではない readline はエコーを出さないので、編集中の行は Listener で受け取る。
	editMu  sync.Mutex
	editing string

	closeDone sync.Once
	closeIn   sync.Once

	writeMu   sync.Mutex
	lastWrite chan struct{} // 直前の write の goroutine が書き終えたら閉じる
}

// newTestShell は、Shell を作って Run を別の goroutine で始める。
//
// NewShell は os.Stdin と端末を使うので、readline の設定は NewShell と同じ shellConfig から作り、入出力と端末まわりだけを差し替える。
// Shell も、NewShell と同じフィールドをここで組み立てる。
// FuncIsTerminal で端末ではないと答えると、readline は raw モードに入らず、Stdin から 1 行ずつ読む。
// raw モードの出入りは fakeRawMode に差し替える。readline v1.5.1 の RawMode と同じく state を排他なしで読み書きするので、
// Readline() と並行に rl.Close() を呼ぶと、EnterRawMode と ExitRawMode の衝突を -race が報告する（#23）。
//
// 本番の CancelableStdin の代わりに、パイプの読み端を Shell.stdin に入れる。
// done が閉じたら見張り goroutine がこれを閉じ、Readline() が io.EOF で戻る。
func newTestShell(t *testing.T) *testShell {
	t.Helper()
	return newTestShellWith(t, make(chan event), "")
}

// newTestShellWithBuffer は、events を本番と同じくバッファ付きにした testShell を作る。
// 受け手がいなくてもシェルの送信が通るので、done が閉じたあとに要求を送っていないかを、Run が戻ったあとの events の中身で確かめられる。
func newTestShellWithBuffer(t *testing.T) *testShell {
	t.Helper()
	return newTestShellWith(t, make(chan event, 64), "")
}

// newTestShellWith の historyFile は readline の HistoryFile に渡す。空なら履歴はメモリにだけ持つ。
func newTestShellWith(t *testing.T, events chan event, historyFile string) *testShell {
	t.Helper()

	pr, pw := io.Pipe()
	raw := &fakeRawMode{}
	out := &syncBuffer{}
	ts := &testShell{
		in:     pw,
		events: events,
		done:   make(chan struct{}),
		ret:    make(chan error, 1),
		out:    out,
	}
	// stdout と stderr が端末でないときと同じく、幅は -1 にする。補完は TestCompleter で見る。
	cfg := shellConfig(pr, func() []ProgramName { return []ProgramName{{Name: "stable"}, {Name: "stubborn"}} }, historyFile, -1)
	cfg.Stdout = out
	cfg.Stderr = io.Discard
	cfg.FuncIsTerminal = func() bool { return false }
	cfg.FuncGetWidth = func() int { return -1 }
	// readline は SIGWINCH のコールバックを排他なしのパッケージ変数に置くので、Shell を何度も作るテストでは race になる。
	cfg.FuncOnWidthChanged = func(func()) {}
	cfg.FuncMakeRaw = raw.enter
	cfg.FuncExitRaw = raw.exit
	cfg.Listener = readline.FuncListener(func(line []rune, _ int, _ rune) ([]rune, int, bool) {
		ts.editMu.Lock()
		ts.editing = string(line)
		ts.editMu.Unlock()
		return nil, 0, false
	})
	rl, err := readline.NewEx(cfg)
	if err != nil {
		t.Fatalf("readline.NewEx: %v", err)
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

// syncBuffer は、readline の goroutine が書き、テストが読む bytes.Buffer。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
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

// waitEditing は、readline の編集中の行が want になるまで待つ。
func (ts *testShell) waitEditing(t *testing.T, want string) {
	t.Helper()
	waitFor(t, func() bool {
		ts.editMu.Lock()
		defer ts.editMu.Unlock()
		return ts.editing == want
	}, fmt.Sprintf("編集中の行が %q にならない", want))
}

// waitFor は、cond が true を返すまで wait の間待つ。
func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%v 待っても、%s", wait, what)
		}
		time.Sleep(time.Millisecond)
	}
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

// noLeftRequest は、Run が戻ったあとの events に要求が残っていないことを確かめる。newTestShellWithBuffer の testShell で使う。
func (ts *testShell) noLeftRequest(t *testing.T) {
	t.Helper()
	select {
	case ev := <-ts.events:
		t.Errorf("done が閉じたあとに要求を送った: %#v", ev)
	default:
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

// TestShell_TabWithoutWidth は、端末の幅が取れないとき、Tab で補完の候補を 2 つ以上出す行を打っても落ちず、次の行を読むことを見る。
// readline v1.5.1 は幅が -1 のまま補完の一覧を描こうとして、bytes.Repeat に負の数を渡して panic する。
func TestShell_TabWithoutWidth(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "st\t\t")
	ts.write(t, "status s\t\t")
	ts.write(t, "status")
	for {
		req := ts.recvRequest(t)
		req.reply <- nil
		if req.cmd == CmdStatus && len(req.targets) == 0 {
			return
		}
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
	req := ts.recvRequest(t)
	if req.cmd != CmdQuit {
		t.Errorf("cmd = %v, want CmdQuit(%v)", req.cmd, CmdQuit)
	}
	req.reply <- nil
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
}

// TestShell_EOFPrintsQuitReply は、Ctrl-D でも quit と同じく応答を待ち、その行を出してから戻ることを見る。
func TestShell_EOFPrintsQuitReply(t *testing.T) {
	ts := newTestShell(t)
	line := "shutting down: stopping 2 processes, up to 1.0s"

	ts.eof()
	req := ts.recvRequest(t)
	if req.reply == nil {
		t.Fatal("reply が nil。ループは Ctrl-D の quit に応答を返せない")
	}
	req.reply <- []string{line}
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	if got := ts.out.String(); !strings.Contains(got, line) {
		t.Errorf("出力 = %q, want %q を含む", got, line)
	}
}

// TestShell_QuitReplyAndDoneTogether は、quit の応答と done が両方用意できた状態でシェルが待ち始めても、
// 応答の行を出すことを見る。全プロセスがもう終端状態のとき、ループは応答を返してすぐ done を閉じる。
//
// GOMAXPROCS を 1 にし、シェルが要求の送信で止まってからテストが受け取る。
// こうすると、テストの goroutine はシェルに切り替わらずに応答を入れて done を閉じる。
// シェルは両方が用意できた select に入るので、どちらを選ぶかは毎回ランダムになる。
// テストが先に受信で待っていると、送ったシェルがそのまま応答待ちの select に入るので、この状態にならない。
// done だけを見て戻る実装なら、20 回のうちほぼ確実にどこかで行が出ない。
func TestShell_QuitReplyAndDoneTogether(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	line := "shutting down: stopping 0 processes, up to 0.0s"

	for i := range 20 {
		ts := newTestShell(t)
		ts.write(t, "quit")
		time.Sleep(wait / 50) // シェルが送信で止まるまで待つ
		req := ts.recvRequest(t)
		req.reply <- []string{line}
		ts.closeLoop()
		if err := ts.waitExit(t); err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
		if got := ts.out.String(); !strings.Contains(got, line) {
			t.Fatalf("%d 回目: 出力 = %q, want %q を含む", i, got, line)
		}
	}
}

func TestShell_EOFWhileFollowingSendsQuit(t *testing.T) {
	ts := newTestShell(t)
	ts.sh.view = process.NewView()

	ts.write(t, "logs")
	ts.recvRequest(t).reply <- nil
	time.Sleep(wait / 10) // follow の Readline() に入るまで待つ
	ts.eof()
	req := ts.recvRequest(t)
	if req.cmd != CmdQuit {
		t.Errorf("cmd = %v, want CmdQuit(%v)", req.cmd, CmdQuit)
	}
	req.reply <- nil
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
}

// TestShell_IgnoresNUL は、空のプロンプトに 0x00（Ctrl-Space）が届いても quit を送らず、0x00 の後ろのバイトと次の行を読むことを見る。
func TestShell_IgnoresNUL(t *testing.T) {
	const line = "status web\r"
	cases := []struct {
		name   string
		writes []string // 1 要素が、dropNUL の受け取る 1 回の Read になる
	}{
		{"1 回", []string{"\x00", line}},
		{"直後に 1 バイトずつ続く", strings.Split("\x00"+line, "")},
		{"ほかのバイトと同じ Read に入る", []string{"\x00" + line}},
		{"押しっぱなし", append(slices.Repeat([]string{"\x00"}, 300), line)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestShell(t)

			go func() {
				for _, w := range tc.writes {
					io.WriteString(ts.in, w)
				}
				io.WriteString(ts.in, "status\n")
			}()
			req := ts.recvRequest(t)
			if want := []string{"web"}; req.cmd != CmdStatus || !slices.Equal(req.targets, want) {
				t.Fatalf("cmd = %v, targets = %q, want CmdStatus(%v), %q", req.cmd, req.targets, CmdStatus, want)
			}
			req.reply <- nil
			// 0x00 を詰めたあとの余りのバイトまで渡すと、行の後ろに 0x00 が残り、次の要求が quit になる。
			if req := ts.recvRequest(t); req.cmd != CmdStatus || len(req.targets) != 0 {
				t.Errorf("次の行の cmd = %v, targets = %q, want CmdStatus(%v), 対象なし", req.cmd, req.targets, CmdStatus)
			}
		})
	}
}

// TestShell_IgnoresNULWhileFollowing は、logs の追従中に 0x00 が届いても quit を送らないことを見る。
func TestShell_IgnoresNULWhileFollowing(t *testing.T) {
	ts := newTestShell(t)
	ts.sh.view = process.NewView()

	ts.write(t, "logs")
	ts.recvRequest(t).reply <- nil
	go io.WriteString(ts.in, "\x00")
	ts.noRequest(t)
}

// TestShell_DoneWhileReading は、Readline() で入力を待っている間に done が閉じたら、
// quit を送らずに Run が戻ることを見る。
//
// done が閉じたときには、ループはもう events を受信しない。stdin が閉じたことによる io.EOF は Ctrl-D と区別できないので、
// シェルは先に done を見て、閉じていれば黙って終わる。
// events をバッファ付きにして、受け手がいなくても quit の送信が通る状態で、要求が残っていないことを見る。
//
// 1 行読ませてから閉じるので、2 回目の Readline() が raw モードに入ったあとに done が閉じることがある。
// 見張り goroutine が rl.Close() を呼んでいたころは、ここで EnterRawMode と ExitRawMode が衝突していた（#23）。
func TestShell_DoneWhileReading(t *testing.T) {
	ts := newTestShellWithBuffer(t)

	ts.write(t, "status")
	ts.recvRequest(t).reply <- nil
	ts.closeLoop()
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	ts.noLeftRequest(t)
}

// TestShell_DoneDropsPartialLine は、Enter を押していない行を打ちかけたまま done が閉じたら、
// その行をコマンドとして扱わずに Run が戻ることを見る。
//
// 見張り goroutine が stdin を閉じると、readline v1.5.1 は編集中の行が空でなければ Enter に置き換えて、その行を Readline() から返す。
// 主に確かめるのは help のケースで、ループに送らずに一覧を出すので、行を捨てていなければ毎回出力に現れる。
// status のケースは補助で、要求の送信と done の select がどちらを選ぶかで結果が変わり、行を捨てていなくても通ることがある。
func TestShell_DoneDropsPartialLine(t *testing.T) {
	for _, line := range []string{"help", "status"} {
		t.Run(line, func(t *testing.T) {
			ts := newTestShellWithBuffer(t)

			go io.WriteString(ts.in, line) // 改行なし
			// 編集中の行に入る前に stdin を閉じると、Readline() は行を返さずに io.EOF を返すので、行を捨てる経路を確かめられない
			ts.waitEditing(t, line)
			ts.closeLoop()
			if err := ts.waitExit(t); err != nil {
				t.Errorf("Run = %v, want nil", err)
			}
			ts.noLeftRequest(t)
			if got := ts.out.String(); strings.Contains(got, "<target> is") {
				t.Errorf("出力 = %q, help の一覧を出した", got)
			}
		})
	}
}

// TestShell_DoneKeepsPartialLineOutOfHistory は、打ちかけのまま done が閉じた行を、履歴ファイルに書かないことを見る。
// 次に起動したときに ↑ で出てくると、Enter を押していない行を実行したように見える。
// Run が戻ったときには rl.Close() が履歴ファイルを閉じているので、そのあとに書かれることはない。
func TestShell_DoneKeepsPartialLineOutOfHistory(t *testing.T) {
	history := filepath.Join(t.TempDir(), "history")
	ts := newTestShellWith(t, make(chan event, 64), history)

	go io.WriteString(ts.in, "help") // 改行なし
	ts.waitEditing(t, "help")
	ts.closeLoop()
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	if got := readHistory(t, history); got != "" {
		t.Errorf("履歴ファイル = %q, want 空", got)
	}
}

// TestShell_HistorySavesEnteredLine は、Enter を押した行を履歴ファイルに書き、空行は書かないことを見る。
func TestShell_HistorySavesEnteredLine(t *testing.T) {
	history := filepath.Join(t.TempDir(), "history")
	ts := newTestShellWith(t, make(chan event, 64), history)

	ts.write(t, "")
	ts.write(t, "help")
	waitFor(t, func() bool { return strings.Contains(ts.out.String(), "<target> is") }, "help の一覧が出ない")
	ts.closeLoop()
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	if got, want := readHistory(t, history), "help\n"; got != want {
		t.Errorf("履歴ファイル = %q, want %q", got, want)
	}
}

func readHistory(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("履歴ファイルを読めない: %v", err)
	}
	return string(b)
}

// TestShell_DoneWhileSending は、要求を送ろうとしている間に done が閉じたら、Run が戻ることを見る。
// ループが受信しないまま抜けた場合に当たる。
func TestShell_DoneWhileSending(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "status")
	time.Sleep(wait / 10) // シェルが送信で止まるまで待つ。誰も events を受信しない
	ts.closeLoop()
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
}

// TestShell_DoneWhileWaitingReply は、応答を待っている間に done が閉じたら、Run が戻ることを見る。
// ループが要求を受け取ったあと、応答を返さずに抜けた場合に当たる。
func TestShell_DoneWhileWaitingReply(t *testing.T) {
	ts := newTestShell(t)

	ts.write(t, "status")
	ts.recvRequest(t) // 応答は返さない
	ts.closeLoop()
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
}

// TestShell_DoneWhileFollowing は、logs の追従中に done が閉じたら、quit を送らずに Run が戻ることを見る。
func TestShell_DoneWhileFollowing(t *testing.T) {
	ts := newTestShellWithBuffer(t)
	ts.sh.view = process.NewView()

	ts.write(t, "logs")
	ts.recvRequest(t).reply <- nil
	time.Sleep(wait / 10) // follow の Readline() に入るまで待つ
	ts.closeLoop()
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	ts.noLeftRequest(t)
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
	wantList := `status    [<target>...]  show status (all processes when no target)
start     <target>...    start processes
stop      <target>...    stop processes
restart   <target>...    stop processes, then start them
reload                   reread the config file and apply the changes
quit                     stop all processes and exit (also Ctrl-D)
logs      [<target>...]  follow output of processes (q to go back)
describe  <target>...    show the settings, state and last 5 transitions of processes
top       [<target>...]  show CPU and memory usage (all processes when no target)
help      [<command>]    show this list, or details of <command>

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
  Press q or Ctrl-C to go back to the prompt.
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
	ts := newTestShellWithBuffer(t)

	ts.closeLoop()
	if err := ts.waitExit(t); err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	ts.noLeftRequest(t)
}
