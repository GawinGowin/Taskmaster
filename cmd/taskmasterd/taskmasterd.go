package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/user"
	"strconv"
	"syscall"

	"taskmaster/internal/config"
	"taskmaster/internal/controller"
	"taskmaster/internal/notify"
	"taskmaster/internal/process"
)

var (
	cfgPath     = flag.String("c", "taskmasterd.yaml", "path to config file")
	logPath     = flag.String("l", "taskmasterd.log", "path to event log file")
	runAs       = flag.String("u", "", "user to switch to before starting programs; ignored unless started as root")
	showVersion = flag.Bool("V", false, "print version and exit")
	noShell     = flag.Bool("noshell", false, "run without the control shell; stop with SIGINT or SIGTERM")
	syslogLevel = flag.String("syslog-level", "", "lowest event level to send to syslog: error, warn or info; empty disables it")
)

var (
	version   = "dev"
	commit    = "none"
	buildDate = "unknown"
)

// usageError は使い方の誤り。終了コード 2 と usage 表示を伴う。
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usage() {
	w := flag.CommandLine.Output()
	fmt.Fprintf(w, "usage: %s [flags]\n\nflags:\n", flag.CommandLine.Name())
	flag.PrintDefaults()
}

func main() {
	if process.IsSpawned(os.Args) {
		exitcode, err := process.RunSpawn(os.Args)
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(exitcode)
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		var ue *usageError
		if errors.As(err, &ue) {
			usage()
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func run() error {
	flag.Usage = usage
	flag.Parse()

	if *showVersion {
		fmt.Printf("taskmasterd %s (commit %s, built %s)\n", version, commit, buildDate)
		return nil
	}

	if flag.NArg() > 0 {
		return &usageError{fmt.Sprintf("unexpected argument: %q", flag.Arg(0))}
	}
	if _, ok := notify.AvailableSysloglvl[*syslogLevel]; !ok && *syslogLevel != "" {
		return &usageError{fmt.Sprintf("invalid value %q for flag -syslog-level: must be error, warn or info", *syslogLevel)}
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	logfile, err := os.OpenFile(*logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("log file: %w", err)
	}
	defer logfile.Close()
	logHandler := slog.NewTextHandler(logfile, nil)
	handler, err := notify.WithSyslog(logHandler, *syslogLevel, version)
	if err != nil {
		return fmt.Errorf("syslog handler: %w", err)
	}
	c, err := controller.New(*cfgPath, cfg)
	if err != nil {
		return err
	}
	err = dropPrivileges(*runAs)
	if err != nil {
		return errors.Join(fmt.Errorf("drop privileges: %w", err), c.Close())
	}

	logger := slog.New(handler)

	var shell *controller.Shell
	if !*noShell {
		shell, err = controller.NewShell(c.Events(), c.Done(), c.Names, c.View())
		if err != nil {
			return errors.Join(fmt.Errorf("shell: %w", err), c.Close())
		}
	}

	self := os.Getpid()
	logger.LogAttrs(context.Background(), slog.LevelInfo, "startup", []slog.Attr{
		slog.Int("self", self),
		slog.String("version", version),
		slog.String("config", *cfgPath),
	}...)

	shellErr := make(chan error, 1)
	if shell == nil {
		shellErr <- nil
		c.Run(logger)
	} else {
		go func() { shellErr <- shell.Run() }()
		c.Run(logger)
		<-shell.Exited()
	}

	err = c.Close()
	logger.LogAttrs(context.Background(), slog.LevelInfo, "exit", slog.Int("self", self))
	if err != nil {
		err = fmt.Errorf("output: %w", err)
	}
	if serr := <-shellErr; serr != nil {
		err = errors.Join(fmt.Errorf("shell: %w", serr), err)
	}
	return err
}

func dropPrivileges(name string) error {
	if name == "" || os.Geteuid() != 0 {
		return nil
	}
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	groups, err := u.GroupIds()
	if err != nil {
		return err
	}
	groupids := []int{}
	for _, g := range groups {
		i, err := strconv.Atoi(g)
		if err != nil {
			return err
		}
		groupids = append(groupids, i)
	}
	if err := syscall.Setgroups(groupids); err != nil {
		return err
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if err := syscall.Setgid(gid); err != nil {
		return err
	}
	return syscall.Setuid(uid)

}
