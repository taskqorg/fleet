package main

import (
	"context"
	"errors"
	"os"
	"sync/atomic"

	"fleet/contract"
)

// The target list comes from an authenticated poll reply, including a report-only reply.
// Reads here never share the command loop's live map, lock or journal writer.
type attemptProbe struct {
	targets atomic.Pointer[[]contract.AttemptProbeTarget]
	call    boundedCall[[]contract.AttemptObservation]
}

func (p *attemptProbe) setTargets(targets []contract.AttemptProbeTarget) {
	p.targets.Store(&targets)
}

func (p *attemptProbe) read(ctx context.Context, e *executor) []contract.AttemptObservation {
	targets := p.targets.Load()
	if targets == nil || len(*targets) == 0 {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, journalReadTimeout)
	defer cancel()
	observations, _ := p.call.run(journalReadTimeout, func() []contract.AttemptObservation {
		journalCtx, cancelJournal := context.WithTimeout(readCtx, pollProbeBound)
		defer cancelJournal()
		var out []contract.AttemptObservation
		for _, target := range *targets {
			if readCtx.Err() != nil {
				break
			}
			if _, err := checkedField("executionId", target.ExecutionId); err != nil {
				continue
			}
			state := e.inspectAttempt(journalCtx, target)
			out = append(out, contract.AttemptObservation{ExecutionId: target.ExecutionId, CommandId: target.CommandId, State: state})
		}
		return out
	})
	return observations
}

func (e *executor) inspectAttempt(ctx context.Context, target contract.AttemptProbeTarget) contract.AttemptProbeState {
	dir := workerDirFor(e.root, target.ExecutionId)
	alive, lockErr := workerLockAlive(dir)
	_, hasExit, exitErr := readWorkerExit(dir)
	db := e.pollDB()
	var launch, clean, pending bool
	var journalErr error
	if db != nil {
		// Read these facts in the same snapshot. A terminal local start fences a duplicate
		// handout. A launch fence, queued event or set-aside result takes precedence.
		journalErr = db.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM launches WHERE execution=?1),
			EXISTS(SELECT 1 FROM commands WHERE id=?2 AND terminal=1 AND finish_clean=1
				AND json_extract(body,'$.executionId')=?1 AND json_extract(body,'$.kind') IN ('start','script','input')),
			EXISTS(SELECT 1 FROM outbox WHERE json_extract(body,'$.executionId')=?1)
			 OR EXISTS(SELECT 1 FROM outbox_failed WHERE json_extract(body,'$.executionId')=?1)
             OR EXISTS(SELECT 1 FROM transfers WHERE state IN ('queued','running','failed') AND (json_extract(body,'$.executionId')=?1 OR json_extract(body,'$.command.executionId')=?1))`,
			target.ExecutionId, target.CommandId).Scan(&launch, &clean, &pending)
	}
	switch {
	case pending || hasExit && exitErr == nil:
		return contract.AttemptProbeStateDeliveryPending
	case alive:
		return contract.AttemptProbeStateWorkerPresent
	case lockErr != nil && !errors.Is(lockErr, os.ErrNotExist) || exitErr != nil:
		return contract.AttemptProbeStateUnknown
	case db == nil || journalErr != nil:
		return contract.AttemptProbeStateJournalUnavailable
	case lockErr == nil:
		// The worker lock exists and is free. The launch fence may still own descendants.
		return contract.AttemptProbeStateWorkerAbsent
	case clean && !launch:
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return contract.AttemptProbeStateSettled
		}
	}
	return contract.AttemptProbeStateUnknown
}
