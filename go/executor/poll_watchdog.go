package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"runtime"
	"time"

	"fleet/errtrack"
)

// pollStallAfter: a host poll is sent at least every longPollWait while the process lives. A longer silence with the
// process alive is a stall the coordinator sees as a silent host.
const pollStallAfter = 2 * time.Minute

// watchPolls logs a stack summary of every goroutine that waits on the journal, a lock or the network once no poll has
// left for `after`, once per stall. It only observes.
func (e *executor) watchPolls(ctx context.Context, after time.Duration) {
	e.lastSendMs.Store(nowMs())
	errtrack.Go("poll.watchdog", func() {
		tick := time.NewTicker(max(after/4, time.Millisecond))
		defer tick.Stop()
		var reported int64
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			last := e.lastSendMs.Load()
			if nowMs()-last < after.Milliseconds() || last == reported {
				continue
			}
			reported = last
			fmt.Fprintf(os.Stderr, "executor: host poll stalled %s while the process is alive\n%s", time.Duration(nowMs()-last)*time.Millisecond, stackSummary())
		}
	})
}

// stackSummary: one block per goroutine, cut to its first frames, for the log line.
func stackSummary() string {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	var out bytes.Buffer
	for _, g := range bytes.Split(buf, []byte("\n\n")) {
		lines := bytes.Split(g, []byte("\n"))
		if len(lines) > 9 {
			lines = lines[:9]
		}
		out.Write(bytes.Join(lines, []byte("\n")))
		out.WriteString("\n\n")
	}
	if out.Len() > 64<<10 {
		out.Truncate(64 << 10)
	}
	return out.String()
}
