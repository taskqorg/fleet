package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"

	"fleet/errtrack"
)

// The command loop is single-threaded and does journal-writer work (tick, drain, reconcile) before it starts each poll,
// so a blocked writer can keep it from polling at all. The heartbeat loop is the host report's own: it never touches
// the writer and keeps polling while the command loop is stuck.
const (
	// heartbeatAfter: a poll is normally sent at least every longPollWait (25 s); this much silence from the command
	// loop starts the heartbeat's own polls.
	heartbeatAfter = 45 * time.Second
	// pollStallAfter: the same silence at which the stall is logged once with a goroutine stack summary.
	pollStallAfter = 2 * time.Minute
)

type keepaliveKey struct{}

// monoBase anchors the loop's clock: monotonic, so a wall-clock step never hides or invents a stall.
var monoBase = time.Now()

func monoMs() int64 { return time.Since(monoBase).Milliseconds() }

// heartbeat runs until ctx ends. Every tick it checks when the command loop last sent a poll; once that is older than
// `beat` it sends a heartbeat poll of its own (the reply is dropped: commands stay pending on the coordinator and reach
// the command loop's next poll), and once older than `stall` it logs a stack summary, once per stall.
func (e *executor) heartbeat(ctx context.Context, tick, beat, stall time.Duration) {
	e.lastSendMs.Store(monoMs())
	errtrack.Go("poll.heartbeat-loop", func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		var reported int64 = -1
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			last := e.lastSendMs.Load()
			age := time.Duration(monoMs()-last) * time.Millisecond
			if age >= stall && last != reported {
				reported = last
				fmt.Fprintf(os.Stderr, "executor: host poll stalled %s while the process is alive\n%s", age.Round(time.Second), stackSummary())
			}
			if age >= beat && e.sendHeartbeatPoll(ctx) {
				// Host removed: polling stops; the command loop, which owns the runs, starts the removal shutdown as
				// soon as it is free (it checks hostRemoved before each tick).
				fmt.Fprintln(os.Stderr, "executor: heartbeat poll: host removed; heartbeat stops, runs stop when the command loop is free")
				return
			}
		}
	})
}

// sendHeartbeatPoll: one report-only poll for the host report; its answer is dropped. The poll's own ctx value keeps
// it from counting as the command loop's progress and makes it report-only. True when the host was removed.
func (e *executor) sendHeartbeatPoll(ctx context.Context) (removed bool) {
	pctx, cancel := context.WithTimeout(context.WithValue(ctx, keepaliveKey{}, true), 30*time.Second)
	defer cancel()
	_, _, err := e.pollWaitSignal(pctx, 0, false)
	if errors.Is(err, errHostRemoved) {
		e.hostRemoved.Store(true)
		return true
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "executor: heartbeat poll: %v\n", err)
	}
	return false
}

var stackDumpMax = 16 << 20 // a var so a test can cut the dump

const (
	stackReportAt = 64 << 10
	stackFrames   = 9 // lines per goroutine
)

// stackSummary: one block per goroutine, cut to its first frames. A summary that does not hold every goroutine says so.
func stackSummary() string {
	total := runtime.NumGoroutine()
	buf := make([]byte, 1<<20)
	cut := false
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) || len(buf) >= stackDumpMax {
			cut = n == len(buf) // the dump filled the largest buffer: later goroutines are missing
			buf = buf[:n]
			break
		}
		buf = make([]byte, len(buf)*2)
	}
	groups := bytes.Split(buf, []byte("\n\n"))
	if cut && len(groups) > 1 {
		groups = groups[:len(groups)-1] // the last block is cut mid-stack
	}
	if !cut || total < len(groups) { // a whole dump is its own count; the count only stands in for what a cut dump lost
		total = len(groups)
	}
	var out bytes.Buffer
	shown := 0
	for _, g := range groups {
		lines := bytes.Split(g, []byte("\n"))
		if len(lines) > stackFrames {
			lines = lines[:stackFrames]
		}
		block := append(bytes.Join(lines, []byte("\n")), '\n', '\n')
		if out.Len()+len(block) > stackReportAt {
			break
		}
		out.Write(block)
		shown++
	}
	if shown < total {
		fmt.Fprintf(&out, "INCOMPLETE: %d of about %d goroutines shown\n", shown, total)
	}
	return out.String()
}
