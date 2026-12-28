package process

// 参考: https://github.com/prometheus/procfs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	DefaultProcMountPoint = "/proc"
)

var (
	topHeader = []string{"NAME", "PID", "CPU%", "TIME", "RSS", "PROCS"}
)

type Procs []int

type usage struct {
	id      string
	pid     int
	started time.Time
	cpu     time.Duration
	rss     int
	procs   int
}

func Top(ps []*Process) []string {
	rows := make([]*usage, 0, len(ps))
	ret := map[int]*usage{} // key は pgrp
	for _, p := range ps {
		u := &usage{id: p.ID()}
		rows = append(rows, u)
		switch p.State() {
		case Starting, Running, Stopping:
			u.pid = p.Pid()
			u.started = p.Started()
			ret[u.pid] = u
		}
	}

	m := DefaultProcMountPoint
	procs, err := allProcs(m)
	if err != nil {
		return []string{err.Error()}
	}
	for _, pid := range procs {
		stat, err := os.ReadFile(filepath.Join(m, strconv.Itoa(pid), "stat"))
		if err != nil {
			continue
		}
		statFields := parseStat(stat)
		if len(statFields) < 16 {
			continue
		}
		pgrp, err1 := strconv.Atoi(statFields[5])
		utime, err2 := strconv.Atoi(statFields[14])
		stime, err3 := strconv.Atoi(statFields[15])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		u := ret[pgrp]
		if u == nil {
			continue
		}
		// man 5 proc_pid_statm
		// https://github.com/shirou/gopsutil/blob/5733253c35a636b7986cb8e9de67fbe9880c409d/process/process_linux.go#L807-L865
		statm, err := os.ReadFile(filepath.Join(m, strconv.Itoa(pid), "statm"))
		statmFields := strings.Fields(string(statm))
		if len(statmFields) < 7 {
			continue
		}
		rss, err := strconv.Atoi(statmFields[1])
		if err != nil {
			continue
		}
		u.rss += rss
		u.cpu += time.Duration(utime+stime) * 10 * time.Millisecond
		u.procs += 1
	}
	return topTable(&rows, &ret, time.Now())
}

// https://github.com/prometheus/procfs/blob/0d159052f8a507edbf4344f91c97c31b8a4ed805/proc.go#L104-L126
func allProcs(m string) (Procs, error) {
	info, err := os.Stat(m)
	if err != nil {
		return Procs{}, fmt.Errorf("could not read %q: %w", m, err)
	}
	if !info.IsDir() {
		return Procs{}, fmt.Errorf("mount point %q is not a directory", m)
	}
	d, err := os.Open(m)
	if err != nil {
		return Procs{}, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		errFileRead := errors.New("error reading file")
		return Procs{}, fmt.Errorf("%w: Cannot read file: %v: %w", errFileRead, names, err)
	}
	procs := Procs{}
	for _, n := range names {
		pid, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			continue
		}
		procs = append(procs, int(pid))
	}
	return procs, nil
}

// man 5 proc_pid_stat
// https://github.com/shirou/gopsutil/blob/5733253c35a636b7986cb8e9de67fbe9880c409d/process/process_linux.go#L1314-L1331
func parseStat(content []byte) []string {
	nameStart := bytes.IndexByte(content, '(')
	nameEnd := bytes.LastIndexByte(content, ')')
	if nameStart < 0 || nameEnd < nameStart || nameEnd+2 > len(content) {
		return []string{}
	}
	restFields := strings.Fields(string(content[nameEnd+2:])) // +2 skip ') '
	name := content[nameStart+1 : nameEnd]
	pid := strings.TrimSpace(string(content[:nameStart]))
	fields := make([]string, 3, len(restFields)+3)
	fields[1] = string(pid)
	fields[2] = string(name)
	fields = append(fields, restFields...)
	return fields
}

func topTable(rows *[]*usage, us *map[int]*usage, now time.Time) []string {
	var buf bytes.Buffer
	w := tabwriter.NewWriter(&buf, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, strings.Join(topHeader, "\t"))
	for _, u := range *rows {
		fmt.Fprintln(w, strings.Join(topCells(u, us, now), "\t"))
	}
	w.Flush()
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return lines
}

func topCells(u *usage, us *map[int]*usage, now time.Time) []string {
	if u.pid == 0 {
		return []string{u.id, "-", "-", "-", "-", "-"}
	}
	pgrp := (*us)[u.pid].pid
	rate := 100 * u.cpu.Seconds() / now.Sub(u.started).Seconds()
	rateStr := strconv.FormatFloat(rate, 'f', 1, 64)
	return []string{
		u.id,
		strconv.Itoa(pgrp),
		rateStr,
		u.cpu.String(),
		fmt.Sprintf("%d K", u.rss*os.Getpagesize()/1024),
		strconv.Itoa(u.procs),
	}
}
