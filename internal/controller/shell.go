package controller

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chzyer/readline"

	"taskmaster/internal/process"
)

type argKind int

const (
	argNone        argKind = iota
	argTargets             // 対象を 0 個以上
	argSomeTargets         // 対象を 1 個以上
	argCommand             // コマンド名を 0 個か 1 個
)

type shellCommand struct {
	name    string
	cmd     Command
	args    argKind
	argText string
	summary string
	detail  string
}

type dropNUL struct{ io.ReadCloser }

func (d dropNUL) Read(p []byte) (int, error) {
	for {
		n, err := d.ReadCloser.Read(p)
		kept := len(slices.DeleteFunc(p[:n], func(b byte) bool { return b == 0 }))
		// 0 バイトで返すことが 100 回続くと bufio.Reader がエラーにして quit になるので、残るまで読み直す。
		if kept > 0 || n == 0 || err != nil {
			return kept, err
		}
	}
}

func (c shellCommand) takesTargets() bool {
	return c.args == argTargets || c.args == argSomeTargets
}

func (c shellCommand) usageLine() string {
	if c.argText == "" {
		return c.name
	}
	return c.name + " " + c.argText
}

var commands = []shellCommand{
	{
		name: "status", cmd: CmdStatus, args: argTargets, argText: "[<target>...]",
		summary: "show status (all processes when no target)",
		detail: `  Show NAME, STATE, PID, UPTIME and INFO of processes (all processes when no target).
  PID and UPTIME are shown only while the child exists (STARTING, RUNNING, STOPPING).`,
	},
	{
		name: "start", cmd: CmdStart, args: argSomeTargets, argText: "<target>...",
		summary: "start processes",
		detail: `  Start processes that are STOPPED, EXITED or FATAL.
  A STOPPING process starts after it reaches STOPPED.
  <name> and all skip processes that are already started.
  <name>:<index> reports them as an error.
  Returns when the process enters STARTING. Use status to see if it reaches RUNNING.`,
	},
	{
		name: "stop", cmd: CmdStop, args: argSomeTargets, argText: "<target>...",
		summary: "stop processes",
		detail: `  Send the stop signal to processes that are STARTING or RUNNING.
  SIGKILL follows if a process does not exit within stoptime.
  A BACKOFF process stops retrying and enters STOPPED.
  A STOPPING process drops a pending start, if any.
  <name> and all skip processes that have nothing to stop.
  <name>:<index> reports them as an error.
  Returns without waiting. Use status to see if they reach STOPPED.`,
	},
	{
		name: "restart", cmd: CmdRestart, args: argSomeTargets, argText: "<target>...",
		summary: "stop processes, then start them",
		detail: `  Stop processes, then start them when they reach STOPPED.
  Processes that are STOPPED, EXITED, FATAL or BACKOFF start right away.
  Returns without waiting. Use status to see if they reach RUNNING.`,
	},
	{
		name: "reload", cmd: CmdReload, args: argNone,
		summary: "reread the config file and apply the changes",
		detail: `  Reread the config file and apply the changes.
  Lists added, changed, removed and resized programs, then the number of unchanged ones.
  Only changed programs restart. Nothing is applied if the file has an error.`,
	},
	{
		name: "quit", cmd: CmdQuit, args: argNone,
		summary: "stop all processes and exit (also Ctrl-D)",
		detail: `  Stop all processes and exit taskmasterd. Ctrl-D does the same.
  taskmasterd exits after every process reaches STOPPED, EXITED or FATAL.`,
	},
	{
		name: "logs", cmd: CmdLogs, args: argTargets, argText: "[<target>...]",
		summary: "follow output of processes (q to go back)",
		detail: `  Follow stdout and stderr of processes (all processes when no target).
  Each line starts with <name>:<index>/<pid>, then | for stdout or ! for stderr.
  Press q or Ctrl-C to go back to the prompt.
  Output written before logs is in the output files.`,
	},
	{
		name: "describe", cmd: CmdDescribe, args: argSomeTargets, argText: "<target>...",
		summary: "show the settings, state and last 5 transitions of processes",
		detail: `  Show the settings, state and last 5 transitions of processes.
  Transitions are listed from newest to oldest.
  Pid and Uptime are shown only while the child exists (STARTING, RUNNING, STOPPING).
  Stdout and Stderr show the paths of the output files, not their contents.
  A field with no value is shown as -.`,
	},
	{
		name: "top", cmd: CmdTop, args: argTargets, argText: "[<target>...]",
		summary: "show CPU and memory usage (all processes when no target)",
		detail: `  Show CPU and memory usage of processes (all processes when no target).
  CPU%, TIME and RSS are totals of the process group, and PROCS is its size.
  CPU% is TIME divided by the time since the child started. RSS is in KiB.
  Values are shown only while the child exists (STARTING, RUNNING, STOPPING).`,
	},
	{
		name: "help", cmd: CmdHelp, args: argCommand, argText: "[<command>]",
		summary: "show this list, or details of <command>",
		detail:  `  Show the list of commands, or details of <command>.`,
	},
}

func lookupCommand(name string) (shellCommand, bool) {
	for _, c := range commands {
		if c.name == name {
			return c, true
		}
	}
	return shellCommand{}, false
}

func lookupCmd(cmd Command) (shellCommand, bool) {
	for _, c := range commands {
		if c.cmd == cmd {
			return c, true
		}
	}
	return shellCommand{}, false
}

// checkArgs は引数の数を確かめる。シェルの parseLine とループの両方で呼ぶ。
func (c shellCommand) checkArgs(args []string) error {
	switch {
	case c.args == argSomeTargets && len(args) == 0:
		return fmt.Errorf("%s: requires a target\n%s", c.name, c.usageLine())
	case c.args == argNone && len(args) > 0:
		return fmt.Errorf("%s: takes no arguments", c.name)
	case c.args == argCommand && len(args) > 1:
		return fmt.Errorf("%s: takes at most one argument", c.name)
	}
	return nil
}

func helpList() string {
	var b strings.Builder
	for _, c := range commands {
		fmt.Fprintf(&b, "%-9s %-13s  %s\n", c.name, c.argText, c.summary)
	}
	b.WriteString("\n<target> is <name>, <name>:<index> or all")
	return b.String()
}

func helpDetail(c shellCommand) string {
	return c.usageLine() + "\n" + c.detail
}

const replyTimeout = 5 * time.Second

type Shell struct {
	rl     *readline.Instance
	done   <-chan struct{}
	events chan<- event
	exited chan struct{}
	view   *process.View
	stdin  io.Closer
}

func NewShell(events chan<- event, done <-chan struct{}, names func() []ProgramName, view *process.View) (*Shell, error) {
	var s Shell
	// close で閉じるために自分で作る。readline に作らせると参照が手元に残らない。
	stdin := readline.NewCancelableStdin(os.Stdin)
	rl, err := readline.NewEx(shellConfig(stdin, names, historyFile(), readline.GetScreenWidth()))
	if err != nil {
		return nil, err
	}
	s.rl = rl
	s.stdin = stdin
	s.done = done
	s.exited = make(chan struct{})
	s.events = events
	s.view = view
	return &s, nil
}

// テストも同じ設定から始め、端末まわりだけを差し替える。
func shellConfig(stdin io.ReadCloser, names func() []ProgramName, history string, width int) *readline.Config {
	cfg := &readline.Config{
		Stdin:           dropNUL{stdin}, // readline は入力の 0x00 を EOF と区別しないので、0x00 を捨てる処理を加える。
		Prompt:          "taskmaster> ",
		HistoryFile:     history,
		InterruptPrompt: "^C",
		EOFPrompt:       "quit",

		// stdin が閉じると readline は打ちかけの行も履歴に書くので、自動保存をやめ、Run が done を見たあとで書く。
		DisableAutoSaveHistory: true,
	}
	// stdout と stderr が端末でないと幅は -1 で、readline は補完の一覧を描くときに panic する。
	if width > 0 {
		cfg.AutoComplete = newCompleter(names)
	}
	return cfg
}

// $HOME が取れなければ空を返し、履歴はメモリにだけ持つ。
func historyFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".taskmaster_history")
}

func (s *Shell) Exited() <-chan struct{} { return s.exited }

func (s *Shell) Run() error {
	defer close(s.exited)
	defer s.close()

	// done が閉じたら stdin を閉じ、Readline() を戻らせる。
	// rl.Close() は Readline() の raw モードの出入りと競合するので、ここでは呼ばず Run の defer に任せる（#23）。
	go func() {
		<-s.done
		if s.stdin != nil {
			s.stdin.Close()
		}
	}()

	for {
		line, err := s.rl.Readline()
		switch {
		case err == readline.ErrInterrupt: // Ctrl-C
			continue
		case err != nil:
			return s.quitOn(err)
		}
		// stdin を閉じたとき、readline は編集中の行が空でなければ Enter に置き換えて返す。打ちかけの行は捨てる。
		if s.loopDone() {
			return nil
		}
		s.rl.SaveHistory(line) // 書き込みの失敗は、readline の自動保存と同じく無視する
		argv := strings.Fields(line)
		if len(argv) == 0 {
			continue
		}
		c, targets, err := parseLine(argv)
		if err != nil {
			fmt.Fprintln(s.rl.Stderr(), err)
			continue
		}
		if c.cmd == CmdHelp {
			s.help(targets)
			continue
		}
		cmd := c.cmd

		r, got := s.request(cmd, targets)
		if !got {
			if cmd == CmdQuit || s.loopDone() {
				return nil
			}
			continue
		}
		if cmd == CmdLogs {
			if len(r) > 0 {
				fmt.Fprintln(s.rl.Stdout(), strings.Join(r, "\n"))
			}
			if hasErrorLine(r) || slices.Contains(r, noPrograms) {
				continue
			}
			if err := s.follow(targets); err != nil {
				return s.quitOn(err)
			}
			continue
		}
		fmt.Fprintln(s.rl.Stdout(), strings.Join(r, "\n"))
		if cmd == CmdQuit {
			return nil
		}
	}
}

// request は要求を 1 つ送り、応答を返す。応答が来ないまま done が閉じるか、replyTimeout が過ぎたら got を false にする。
func (s *Shell) request(cmd Command, targets []string) (r []string, got bool) {
	reply := make(chan []string, 1)
	select {
	case s.events <- evRequest{cmd: cmd, targets: targets, reply: reply}:
	case <-s.done:
		return nil, false
	}

	select {
	case r := <-reply:
		return r, true
	case <-s.done:
		// quit で全プロセスがもう終端状態なら、ループは応答を返してすぐ done を閉じる。
		// 両方が用意できた select はどちらを選ぶか決まらないので、応答が残っていればそちらを返す。
		select {
		case r := <-reply:
			return r, true
		default:
			return nil, false
		}
	case <-time.After(replyTimeout):
		fmt.Fprintln(s.rl.Stderr(), "reply timeout")
		return nil, false
	}
}

func (s *Shell) loopDone() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// done が閉じて stdin を閉じたときも io.EOF が返り、Ctrl-D と区別できないので、先に done を見る。
func (s *Shell) quitOn(err error) error {
	if s.loopDone() {
		return nil
	}
	if r, got := s.request(CmdQuit, nil); got {
		fmt.Fprintln(s.rl.Stdout(), strings.Join(r, "\n"))
	}
	if err == io.EOF {
		return nil
	}
	return err
}

// close は Run の defer から、Readline() が戻ったあとに呼ぶ。
// q で追従を抜けると readline の goroutine が stdin の Read で待ったままになり、rl.Close() が戻らないので、先に stdin を閉じる。
func (s *Shell) close() {
	if s.stdin != nil {
		s.stdin.Close()
	}
	s.rl.Close()
}

func (s *Shell) help(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(s.rl.Stdout(), helpList())
		return
	}
	c, _ := lookupCommand(args[0]) // parseLine が名前を確かめている
	fmt.Fprintln(s.rl.Stdout(), helpDetail(c))
}

func unknownCommand(name string) error {
	return fmt.Errorf("%s: unknown command (type \"help\")", name)
}

// help のときは、targets にコマンド名を入れて返す。
func parseLine(argv []string) (shellCommand, []string, error) {
	c, ok := lookupCommand(argv[0])
	if !ok {
		return shellCommand{}, nil, unknownCommand(argv[0])
	}
	var args []string
	if len(argv) > 1 {
		args = argv[1:]
	}
	if err := c.checkArgs(args); err != nil {
		return shellCommand{}, nil, err
	}
	if c.takesTargets() {
		for _, t := range args {
			if err := checkTarget(t); err != nil {
				return shellCommand{}, nil, err
			}
		}
	}
	if c.args == argCommand && len(args) == 1 {
		if _, ok := lookupCommand(args[0]); !ok {
			return shellCommand{}, nil, unknownCommand(args[0])
		}
	}
	return c, args, nil
}

// target が all / <name> / <name>:<index> のどれかの形かを見る。
func checkTarget(t string) error {
	name, index, hasIndex := strings.Cut(t, ":")
	if name == "" {
		return fmt.Errorf("%q: missing program name", t)
	}
	if !hasIndex {
		return nil
	}
	if name == "all" {
		return fmt.Errorf("%q: all does not take an index", t)
	}
	if index == "" {
		return fmt.Errorf("%q: missing index after ':'", t)
	}
	// strconv.Atoi は "+1" や "-1" も受け付けるので、数字だけかを 1 文字ずつ見る。
	for _, b := range []byte(index) {
		if b < '0' || b > '9' {
			return fmt.Errorf("%q: index must be a non-negative integer", t)
		}
	}
	return nil
}
