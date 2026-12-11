package main

import (
	"context"
	"strconv"
	"time"

	"fleet/obs"
)

// pollTraceKey carries a pollTrace on the request context of POST /api/hosts/poll so
// every coordinator stage records bounded attribution onto the existing HTTP server span.
type pollTraceKey struct{}

type pollTrace struct {
	hostID   string
	waitMode string
	waitMs   int64

	stage      string
	stageStart time.Time
	stageEnd   time.Time
	frozen     bool

	observeLockReached bool
	observeLockDur     time.Duration
	observeFlushSet    bool
	observeFlush       bool
	observeFlushStores bool
	observeWriteCalled bool
	observeWriteDur    time.Duration
	observeWriteTiming storeWriteTiming

	dispatchWaitCalled    bool
	dispatchFlushGen      uint64
	dispatchTargetGen     uint64
	dispatchDoneBeforeGen uint64
	dispatchDoneAfterGen  uint64
	dispatchWaitDur       time.Duration

	commandsReadCalled    bool
	commandsReadDur       time.Duration
	commandsReadAdmission time.Duration
	commandsReadBegun     bool
	commandsReadWork      time.Duration
	commandsPendingSet    bool
	commandsPending       bool

	commandsWriteCalled     bool
	commandsWriteGlobalLock bool
	commandsWriteDur        time.Duration
	commandsWriteTiming     storeWriteTiming

	longPollWaitCalled bool
	longPollWaitDur    time.Duration
	longPollCycles     int
}

func newPollTrace(hostID string, wait time.Duration) *pollTrace {
	mode := "no_wait"
	if wait > 0 {
		mode = "long_poll"
	}
	return &pollTrace{
		hostID:   hostID,
		waitMode: mode,
		waitMs:   wait.Milliseconds(),
	}
}

func pollTraceFrom(ctx context.Context) *pollTrace {
	if ctx == nil {
		return nil
	}
	pt, _ := ctx.Value(pollTraceKey{}).(*pollTrace)
	return pt
}

func (pt *pollTrace) enter(ctx context.Context, stage string) {
	if pt == nil || pt.frozen {
		return
	}
	if pt.stage != "" && ctx != nil && ctx.Err() != nil {
		pt.frozen = true
		pt.stageEnd = time.Now()
		return
	}
	pt.stage = stage
	pt.stageStart = time.Now()
}

func (pt *pollTrace) record(span *obs.Span) {
	if pt == nil || span == nil {
		return
	}
	if pt.hostID != "" {
		span.Set("fleet.poll.host_id", pt.hostID)
	}
	span.Set("fleet.poll.wait_mode", pt.waitMode)
	span.Set("fleet.poll.wait_ms", strconv.FormatInt(pt.waitMs, 10))
	if pt.stage != "" {
		span.Set("fleet.poll.stage", pt.stage)
		if pt.stage != "done" && !pt.stageStart.IsZero() {
			end := pt.stageEnd
			if end.IsZero() {
				end = time.Now()
			}
			span.Set("fleet.poll.stage_us", strconv.FormatInt(end.Sub(pt.stageStart).Microseconds(), 10))
		}
	}
	if pt.observeLockReached {
		span.Set("fleet.poll.observe_lock_us", strconv.FormatInt(pt.observeLockDur.Microseconds(), 10))
	}
	if pt.observeFlushSet {
		span.Set("fleet.poll.observe_flush", strconv.FormatBool(pt.observeFlush))
		if pt.observeFlush {
			span.Set("fleet.poll.observe_flush_stores", strconv.FormatBool(pt.observeFlushStores))
		}
	}
	if pt.observeWriteCalled {
		span.Set("fleet.poll.observe_write_us", strconv.FormatInt(pt.observeWriteDur.Microseconds(), 10))
		recordPollWriteTiming(span, "fleet.poll.observe_write", &pt.observeWriteTiming)
	}
	if pt.dispatchWaitCalled {
		if pt.dispatchFlushGen > 0 {
			span.Set("fleet.poll.dispatch_flush_gen", strconv.FormatUint(pt.dispatchFlushGen, 10))
		}
		span.Set("fleet.poll.dispatch_target_gen", strconv.FormatUint(pt.dispatchTargetGen, 10))
		span.Set("fleet.poll.dispatch_done_before_gen", strconv.FormatUint(pt.dispatchDoneBeforeGen, 10))
		span.Set("fleet.poll.dispatch_done_after_gen", strconv.FormatUint(pt.dispatchDoneAfterGen, 10))
		span.Set("fleet.poll.dispatch_wait_us", strconv.FormatInt(pt.dispatchWaitDur.Microseconds(), 10))
	}
	if pt.commandsReadCalled {
		span.Set("fleet.poll.commands_read_us", strconv.FormatInt(pt.commandsReadDur.Microseconds(), 10))
		span.Set("fleet.poll.commands_read_admission_us", strconv.FormatInt(pt.commandsReadAdmission.Microseconds(), 10))
		if pt.commandsReadBegun {
			span.Set("fleet.poll.commands_read_work_us", strconv.FormatInt(pt.commandsReadWork.Microseconds(), 10))
		}
	}
	if pt.commandsPendingSet {
		span.Set("fleet.poll.commands_pending", strconv.FormatBool(pt.commandsPending))
	}
	if pt.commandsWriteCalled {
		span.Set("fleet.poll.commands_global_lock", strconv.FormatBool(pt.commandsWriteGlobalLock))
		span.Set("fleet.poll.commands_write_us", strconv.FormatInt(pt.commandsWriteDur.Microseconds(), 10))
		recordPollWriteTiming(span, "fleet.poll.commands_write", &pt.commandsWriteTiming)
	}
	if pt.longPollWaitCalled {
		span.Set("fleet.poll.long_poll_wait_us", strconv.FormatInt(pt.longPollWaitDur.Microseconds(), 10))
		span.Set("fleet.poll.long_poll_cycles", strconv.Itoa(pt.longPollCycles))
	}
}

func recordPollWriteTiming(span *obs.Span, prefix string, t *storeWriteTiming) {
	if t.writeAttempts > 0 {
		span.Set(prefix+"_admission_us", strconv.FormatInt(t.writeAdmission.Microseconds(), 10))
	}
	if t.writeBegun > 0 {
		span.Set(prefix+"_lock_us", strconv.FormatInt(t.writeLock.Microseconds(), 10))
		span.Set(prefix+"_work_us", strconv.FormatInt(t.writeWork.Microseconds(), 10))
		span.Set(prefix+"_settlement_us", strconv.FormatInt(t.writeSettlement.Microseconds(), 10))
	}
	if t.writeRetries > 0 {
		span.Set(prefix+"_retries", strconv.Itoa(t.writeRetries))
		span.Set(prefix+"_backoff_us", strconv.FormatInt(t.writeBackoff.Microseconds(), 10))
	}
}
