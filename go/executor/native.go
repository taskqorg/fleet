package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fleet/executor/supervise"
	"fleet/obs"
)

// identity is the start-time identity of a process (processIdentity per platform); a variable so a check can make
// the read fail.
var identity = processIdentity

type proc struct {
	pid, ppid int
	stat      string
	rssKB     uint64  // resident memory, KiB
	cpu       float64 // CPU seconds used so far (ps time)
	name      string  // base name of the program (the first word of args: comm is cut to 15 bytes on Linux)
}

var processes = snapshotProcesses // Tests can inject a missed snapshot.

var snapshotPS = readPSSnapshot // Tests can make ps itself unavailable.

// readPSSnapshot includes the executable names used by host telemetry.
func readPSSnapshot() ([]proc, error) {
	var out bytes.Buffer
	cmd := obs.Command("/bin/ps", "-ww", "-axo", "pid=,ppid=,stat=,rss=,time=,args=")
	cmd.Stdout = &out
	child, err := supervise.Spawn(supervise.Spec{Cmd: cmd.Cmd, Deadline: 5 * time.Second, KillLeftovers: true})
	if err != nil || child.Wait() != nil {
		return nil, errors.New("process snapshot failed")
	}
	var ps []proc
	for _, l := range strings.Split(out.String(), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		if e1 == nil && e2 == nil {
			p := proc{pid: pid, ppid: ppid, stat: f[2]}
			if len(f) >= 5 {
				p.rssKB, _ = strconv.ParseUint(f[3], 10, 64)
				p.cpu = psTime(f[4])
			}
			if len(f) >= 6 {
				p.name = strings.TrimSuffix(filepath.Base(f[5]), ":") // postgres children retitle as "postgres: walwriter"
			}
			ps = append(ps, p)
		}
	}
	return ps, nil
}

// settledProcesses is the snapshot behind a final outcome. On a loaded host ps can miss its deadline once, which says
// nothing about the run, so a failed snapshot is read again, up to three reads. If all fail the caller gets the error
// and the outcome stays unknown.
func settledProcesses() ([]proc, error) {
	table, err := processes()
	for i := 1; err != nil && i < 3; i++ {
		table, err = processes()
	}
	return table, err
}

// psTime: ps "time" as seconds: [[dd-]hh:]mm:ss[.cc] (procps prints hh:mm:ss, macOS mm:ss.cc).
func psTime(t string) float64 {
	days := 0.0
	if d, rest, ok := strings.Cut(t, "-"); ok {
		days, _ = strconv.ParseFloat(d, 64)
		t = rest
	}
	total := 0.0
	for _, part := range strings.Split(t, ":") {
		v, _ := strconv.ParseFloat(part, 64)
		total = total*60 + v
	}
	return days*86400 + total
}
