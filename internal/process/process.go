package process

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"taskmaster/internal/config"
)

const SpawnMarker = "__spawn"

// 今動いているバイナリそのものを指す。os.Executable() などでパスに直すと、
// 実行中にバイナリが置き換えられたとき新しい方が起動してしまう。
var spawnHelper = "/proc/self/exe"

type Transition struct {
	time  time.Time
	from  State
	next  State
	attrs []slog.Attr
}

type Process struct {
	prog           config.Program
	proc           *os.Process // ループ専用。exec.Cmd は watcher だけが持つ
	index          int
	name           string
	stdout         *Sink // nil なら破棄
	stderr         *Sink // nil なら破棄
	view           *View
	state          State
	gen            uint64
	retries        int
	started        time.Time // (p *Process) Start() で設定
	stopped        time.Time // (p *Process) SetStoppedtime() で設定
	spawnErr       string    // (p *Process) SetSpawnErr() で設定
	startAfterStop string    // 起動予約、何によって起動予約されたかの文字列を持つ
	lastExit       string    // 直前の子の終わり方, spawnErr は起動しなおすとリセットされる値
	history        []Transition
}

func New(p *config.Program, name string, index int, stdout *Sink, stderr *Sink, view *View) *Process {
	return &Process{
		prog:   *p,
		proc:   nil, // Start() にて設定する
		index:  index,
		name:   name,
		stdout: stdout,
		stderr: stderr,
		view:   view,
		state:  Stopped,
		gen:    0,
	}
}

func IsSpawned(args []string) bool {
	return len(args) >= 6 && args[1] == SpawnMarker && args[4] == "--"
}

func RunSpawn(args []string) (int, error) {
	mask, err := strconv.ParseUint(args[2], 8, 32)
	if err != nil {
		return 125, fmt.Errorf("%s: %w", SpawnMarker, err)
	}
	syscall.Umask(int(mask))
	path := args[3]
	argv := args[5:]
	env := os.Environ()
	err = syscall.Exec(path, argv, env)
	code := 126
	if err == syscall.ENOENT {
		code = 127
	}
	return code, fmt.Errorf("%s: %w", SpawnMarker, &os.PathError{Op: "exec", Path: path, Err: err})
}

func (p *Process) buildCmd() (cmd *exec.Cmd) {
	cmd = exec.Command(p.prog.Cmd[0], p.prog.Cmd[1:]...)

	// umask 指定時は自分自身を踏み台に再 exec する: <argv0> __spawn <8進umask> <解決済みパス> -- <元の argv...>
	// cmd を作り直さないのは、LookPath の失敗（cmd.Err）を残して fork 前に失敗させるため。
	m := p.prog.Umask
	if m != nil {
		path := cmd.Path
		args := cmd.Args
		cmd.Path = spawnHelper
		cmd.Args = []string{
			os.Args[0], SpawnMarker, strconv.FormatInt(int64(*m), 8), path, "--",
		}
		cmd.Args = append(cmd.Args, args...)
	}
	cmd.Dir = string(p.prog.Workingdir)
	cmd.Env = envSlice(p.prog.Env)

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// 戻り値の wait は watcher ゴルーチンから 1 回だけ呼ぶ。
// exec.Cmd は wait の中にだけ閉じ込め、p には *os.Process しか残さない。
// cmd.Wait() が書き込む cmd.ProcessState をループ側から読めないようにするため。
func (p *Process) Start() (wait func() (*os.ProcessState, error), err error) {
	p.proc = nil // どこで失敗しても、前の世代の pid をこの世代のものとして出さない
	cmd := p.buildCmd()

	var w1, r1 *os.File
	var w2, r2 *os.File
	if err = p.stdout.EnsureOpen(); err != nil {
		return nil, err
	}
	if err = p.stderr.EnsureOpen(); err != nil {
		return nil, err
	}
	if p.stdout != nil {
		r1, w1, err = os.Pipe()

		if err != nil {
			return nil, fmt.Errorf("stdout pipe: %w", err)
		}

		cmd.Stdout = w1
	}
	if p.stderr != nil {
		r2, w2, err = os.Pipe()

		if err != nil {
			w1.Close()
			r1.Close()
			return nil, fmt.Errorf("stderr pipe: %w", err)
		}

		cmd.Stderr = w2
	}
	p.started = time.Now()
	err = cmd.Start()
	w1.Close()
	w2.Close()
	if err != nil {
		r1.Close()
		r2.Close()
		return nil, err
	}

	p.proc = cmd.Process
	if r1 != nil {
		go pump(r1, p.stdout, p.view, Source{Name: p.name, Index: p.index, Pid: cmd.Process.Pid})
	}
	if r2 != nil {
		go pump(r2, p.stderr, p.view, Source{Name: p.name, Index: p.index, Pid: cmd.Process.Pid, Stderr: true})
	}

	return func() (*os.ProcessState, error) {
		err := cmd.Wait()
		return cmd.ProcessState, err
	}, nil
}

func (p *Process) Pid() int {
	if p.proc == nil {
		return 0
	}
	return p.proc.Pid
}

func (p *Process) ID() string { return fmt.Sprintf("%s:%d", p.name, p.index) }

func (p *Process) Name() string { return p.name }

func (p *Process) State() State {
	return p.state
}

func (p *Process) Gen() uint64 {
	return p.gen
}

// to() 以外からは呼ばない
func (p *Process) SetState(s State) {
	p.state = s
}

// start() からのみ呼ばれる
func (p *Process) NextGen() uint64 {
	p.gen++
	return p.gen
}

func (p *Process) Retries() int {
	return p.retries
}

func (p *Process) NextRetries() int {
	p.retries++
	return p.retries
}

func (p *Process) ResetRetries() int {
	p.retries = 0
	return p.retries
}

func (p *Process) Spec() config.Program {
	return p.prog
}

func (p *Process) Started() time.Time {
	return p.started
}

func (p *Process) Stopped() time.Time {
	return p.stopped
}

func (p *Process) SpawnErr() string {
	return p.spawnErr
}

func (p *Process) SetStoppedtime(t time.Time) {
	p.stopped = t
}

func (p *Process) SetSpawnErr(e string) {
	p.spawnErr = e
}

func (p *Process) StartAfterStop() string {
	return p.startAfterStop
}

func (p *Process) SetStartAfterStop(by string) {
	p.startAfterStop = by
}

// reload で retired から戻すときだけ呼ぶ。gen と最後の pid、describe で見せる lastExit と history は残し、
// ほかを作ったばかりと同じ状態に戻す
func (p *Process) Renew() {
	p.state = Stopped
	p.retries = 0
	p.started = time.Time{}
	p.stopped = time.Time{}
	p.spawnErr = ""
}

// reload からのみ呼び出す
func (p *Process) SetSpec(prog *config.Program, stdout *Sink, stderr *Sink) {
	p.prog = *prog
	p.stdout = stdout
	p.stderr = stderr
}

func (p *Process) SetLastExit(msg string) {
	p.lastExit = msg
}

func (p *Process) AddTransition(from, next State, attrs []slog.Attr) {
	p.history = append(p.history, Transition{
		time:  time.Now(),
		from:  from,
		next:  next,
		attrs: attrs,
	})
	if len(p.history) > 5 {
		p.history = p.history[1:]
	}
}

func envSlice(m map[string]config.EnvString) []string {
	if m == nil {
		return nil
	}
	out := os.Environ()
	for k, v := range m {
		out = append(out, k+"="+string(v))
	}
	return out
}

func (p *Process) Describe(now time.Time) []string {
	var b strings.Builder

	field := func(label, value string) {
		if value == "" {
			value = "-"
		}
		fmt.Fprintf(&b, "%-13s %s\n", label+":", value)
	}

	field("Name", p.ID())
	st := p.state
	field("State", st.String())
	pid := ""
	uptime := ""
	switch st {
	case Starting, Running, Stopping:
		pid = fmt.Sprint(p.proc.Pid)
		uptime = humanDuration(now.Sub(p.Started()))
	}
	field("Pid", pid)
	field("Uptime", uptime)
	field("Starts", fmt.Sprint(p.gen))
	field("Last Exit", p.lastExit)
	b.WriteString("Cmd:\n")
	for _, arg := range p.prog.Cmd {
		fmt.Fprintf(&b, "  - %q\n", arg)
	}
	m := ""
	switch p.prog.Autorestart {
	case config.Unexpected:
		if len(p.prog.Exitcodes) > 0 {
			m = fmt.Sprintf(" (exitcodes: %s)", p.prog.Exitcodes)
		}
	}
	field("Autorestart", fmt.Sprintf("%s%s", p.prog.Autorestart, m))
	field("Start", fmt.Sprintf("starttime %ds, startretries %d", p.prog.Starttime, p.prog.Startretries))
	field("Stop", fmt.Sprintf("signal %s, stoptime %ds", p.prog.Stopsignal, p.prog.Stoptime))
	field("Stdout", string(p.prog.Stdout))
	field("Stderr", string(p.prog.Stderr))

	b.WriteString("Transitions:")
	if len(p.history) > 0 {
		b.WriteByte('\n')
		for _, h := range slices.Backward(p.history) {
			attr := ""
			for _, a := range h.attrs {
				format := "%s=%s "
				if strings.Contains(a.Value.String(), " ") {
					format = "%s=%q "
				}
				attr += fmt.Sprintf(format, a.Key, a.Value)
			}
			line := fmt.Sprintf("  %s  %-8s -> %-8s  %s", h.time.Format(time.TimeOnly), h.from, h.next, attr)
			b.WriteString(strings.TrimRight(line, " "))
			b.WriteByte('\n')
		}
	} else {
		b.WriteString("  -")
	}
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return lines
}
