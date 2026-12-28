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
	clockTick = 10 * time.Millisecond // utime と stime の単位。Go が対応する Linux では USER_HZ が 100（man 5 proc_pid_stat）
)

var (
	procMountPoint = "/proc" // 読めないときの行を確かめるテストが差し替える
	topHeader      = []string{"NAME", "PID", "CPU%", "TIME", "RSS", "PROCS"}
)

type usage struct {
	id      string
	pid     int
	started time.Time
	cpu     time.Duration
	pages   int
	procs   int
}

func Top(ps []*Process) []string {
	rows := make([]*usage, 0, len(ps))
	byPgrp := map[int]*usage{}
	for _, p := range ps {
		u := &usage{id: p.ID()}
		rows = append(rows, u)
		switch p.State() {
		case Starting, Running, Stopping:
			u.pid = p.Pid()
			u.started = p.Started()
			byPgrp[u.pid] = u
		}
	}
	procs, err := allProcs()
	if err != nil {
		return []string{fmt.Sprintf("top: ERROR (%s)", err)}
	}
	for _, pid := range procs {
		pgrp, cpu, err := readStat(pid)
		if err != nil {
			continue
		}
		u := byPgrp[pgrp]
		if u == nil {
			continue
		}
		pages, err := readResident(pid)
		if err != nil {
			continue
		}
		u.pages += pages
		u.cpu += cpu
		u.procs += 1
	}
	return topTable(rows, time.Now())
}

func topTable(rows []*usage, now time.Time) []string {
	var buf bytes.Buffer
	w := tabwriter.NewWriter(&buf, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, strings.Join(topHeader, "\t"))
	for _, u := range rows {
		fmt.Fprintln(w, strings.Join(topCells(u, now), "\t"))
	}
	w.Flush()
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	return lines
}

func topCells(u *usage, now time.Time) []string {
	if u.pid == 0 {
		return []string{u.id, "-", "-", "-", "-", "-"}
	}
	rate := 100 * u.cpu.Seconds() / now.Sub(u.started).Seconds()
	rateStr := strconv.FormatFloat(rate, 'f', 1, 64)
	return []string{
		u.id,
		strconv.Itoa(u.pid),
		rateStr,
		u.cpu.String(),
		fmt.Sprintf("%d K", u.pages*os.Getpagesize()/1024),
		strconv.Itoa(u.procs),
	}
}

// https://github.com/prometheus/procfs/blob/0d159052f8a507edbf4344f91c97c31b8a4ed805/proc.go#L104-L126
func allProcs() ([]int, error) {
	d, err := os.Open(procMountPoint)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	procs := []int{}
	for _, n := range names {
		pid, err := strconv.Atoi(n)
		if err != nil {
			continue
		}
		procs = append(procs, pid)
	}
	return procs, nil
}

func readStat(pid int) (pgrp int, cpu time.Duration, err error) {
	stat, err := os.ReadFile(filepath.Join(procMountPoint, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, 0, err
	}
	statFields := parseStat(stat)
	if len(statFields) < 16 {
		return 0, 0, fmt.Errorf("stat: too few fields: %d", len(statFields))
	}
	pgrp, err1 := strconv.Atoi(statFields[5])
	utime, err2 := strconv.Atoi(statFields[14])
	stime, err3 := strconv.Atoi(statFields[15])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, errors.Join(err1, err2, err3)
	}
	return pgrp, time.Duration(utime+stime) * clockTick, nil
}

func readResident(pid int) (pages int, err error) {
	// man 5 proc_pid_statm
	// https://github.com/shirou/gopsutil/blob/5733253c35a636b7986cb8e9de67fbe9880c409d/process/process_linux.go#L807-L865
	statm, err := os.ReadFile(filepath.Join(procMountPoint, strconv.Itoa(pid), "statm"))
	if err != nil {
		return 0, err
	}
	statmFields := strings.Fields(string(statm))
	if len(statmFields) < 7 {
		return 0, fmt.Errorf("statm: too few fields: %d", len(statmFields))
	}
	rss, err := strconv.Atoi(statmFields[1])
	if err != nil {
		return 0, err
	}
	return rss, nil
}

// man 5 proc_pid_stat
// https://github.com/shirou/gopsutil/blob/5733253c35a636b7986cb8e9de67fbe9880c409d/process/process_linux.go#L1314-L1331
func parseStat(content []byte) []string {
	nameStart := bytes.IndexByte(content, '(')
	nameEnd := bytes.LastIndexByte(content, ')')
	if nameStart < 0 || nameEnd < nameStart || nameEnd+2 > len(content) {
		return []string{}
	}
	// man と index を合わせるため
	restFields := strings.Fields(string(content[nameEnd+2:])) // +2 skip ') '
	fields := make([]string, 3, len(restFields)+3)
	fields = append(fields, restFields...)
	return fields
}
