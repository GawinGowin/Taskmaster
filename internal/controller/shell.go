package controller

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/chzyer/readline"

	"taskmaster/internal/process"
)

const usageText = `commands:
  start   <name>... | all   start programs
  stop    <name>... | all   stop programs
  restart <name>... | all   stop and start programs
  status  [<name>...]       show program status (all if no name)
  reload                    reread the config file and apply changes
  logs                      follow the target log output continuously
                            press q to return to the prompt (all if no name)
  quit                      stop all programs and exit taskmasterd
  help                      show this message`

const replyTimeout = 5 * time.Second

func usage(w io.Writer) {
	fmt.Fprintln(w, usageText)
}

type Shell struct {
	rl     *readline.Instance
	done   <-chan struct{}
	events chan<- event
	exited chan struct{}
	view   *process.View
	stdin  io.Closer
}

func NewShell(events chan<- event, done <-chan struct{}, names func() []string, view *process.View) (*Shell, error) {
	var s Shell
	// close で閉じるために自分で作る。readline に作らせると参照が手元に残らない。
	stdin := readline.NewCancelableStdin(os.Stdin)
	rl, err := readline.NewEx(&readline.Config{
		Stdin:           stdin,
		Prompt:          "taskmaster> ",
		AutoComplete:    newCompleter(names),
		InterruptPrompt: "^C",
		EOFPrompt:       "quit",
	})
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

func newCompleter(names func() []string) *readline.PrefixCompleter {
	programNames := func(line string) []string {
		return append([]string{"all"}, names()...)
	}

	args := readline.PcItemDynamic(programNames)
	args.Children = []readline.PrefixCompleterInterface{args}

	return readline.NewPrefixCompleter(
		readline.PcItem("start", args),
		readline.PcItem("stop", args),
		readline.PcItem("restart", args),
		readline.PcItem("status", args),
		readline.PcItem("logs", args),
		readline.PcItem("reload"),
		readline.PcItem("quit"),
		readline.PcItem("help"),
	)
}

func (s *Shell) Exited() <-chan struct{} { return s.exited }

func (s *Shell) Run() error {
	defer close(s.exited)
	defer s.close()

	// controller.Run 側の終了監視。stdin を閉じるだけにして、Readline() を io.EOF で戻らせる。
	// rl.Close() は Readline() が戻ったあと、この goroutine の defer で呼ぶ。
	// rl.Close() は raw モードを抜ける（RawMode.state を読む）ので、ここで呼ぶと、
	// Readline() が raw モードに入る（同じ state に書く）のと排他なしで並ぶ（#23）。
	// CancelableStdin.Close() は atomic のフラグと close(chan) だけなので、並行に呼んでよい。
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
		case err == io.EOF: // Ctrl-D
			select {
			// s.done で rl.Close() されたときも Readline() は io.EOF を返すので、Ctrl-D と区別できない。
			// 先に s.done が閉じているかを確認し、閉じていれば CmdQuit を送らずに戻る。
			case <-s.done:
				return nil
			default:
				select {
				case s.events <- evRequest{
					cmd:     CmdQuit,
					targets: nil,
					reply:   nil,
				}:
				case <-s.done:
				}
			}
			return nil
		case err != nil:
			return err
		}
		argv := strings.Fields(line)
		if len(argv) == 0 {
			continue
		}
		if argv[0] == "help" {
			usage(s.rl.Stderr())
			continue
		}
		cmd, targets, err := parseLine(argv)
		if err != nil {
			fmt.Fprintln(s.rl.Stderr(), err)
			usage(s.rl.Stderr())
			continue
		}

		reply := make(chan []string, 1)
		select {
		case s.events <- evRequest{
			cmd:     cmd,
			targets: targets,
			reply:   reply,
		}:
		case <-s.done:
		}

		select {
		case r := <-reply:
			if cmd == CmdLogs {
				if len(r) > 0 {
					fmt.Fprintln(s.rl.Stdout(), strings.Join(r, "\n"))
				}
				if hasErrorLine(r) {
					continue
				}
				if err := s.follow(targets); err != nil {
					// 追従中に shutdown が始まると、rl.Close() で Readline() が io.EOF を返す。
					select {
					case <-s.done:
						return nil
					default:
						return err
					}
				}
				continue
			}
			fmt.Fprintln(s.rl.Stdout(), strings.Join(r, "\n"))
		case <-s.done:
			return nil
		case <-time.After(replyTimeout):
			fmt.Fprintln(s.rl.Stderr(), "reply timeout")
		}
		if cmd == CmdQuit {
			return nil
		}
	}
}

// close は Run の defer から、Readline() が戻ったあとに呼ぶ。
// q で追従を抜けると readline の goroutine が stdin の Read で待ったままになり、rl.Close() が戻らないので、先に stdin を閉じる。
func (s *Shell) close() {
	if s.stdin != nil {
		s.stdin.Close()
	}
	s.rl.Close()
}

func parseLine(argv []string) (Command, []string, error) {
	cmd, ok := availableCommand[argv[0]]
	if !ok {
		return 0, nil, fmt.Errorf("%s: unknown command", argv[0])
	}
	var targets []string
	if len(argv) > 1 {
		targets = argv[1:]
	}
	for _, t := range targets {
		if err := checkTarget(t); err != nil {
			return 0, nil, err
		}
	}
	return cmd, targets, nil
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
