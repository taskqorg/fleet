package main

import (
	"time"
)

// State limits (state deadlines, S4): how long a non-terminal state may last,
// measured from its last sign of progress. The numbers below are the only
// copies: the loops that enforce them read these constants.
const (
	// executionHandoffLimit: a run placed on a host sends its first event within it.
	executionHandoffLimit = 15 * time.Minute
	// executionDispatchWaitLimit: a preparing run shows on the stalls view past it, and its task reads Waiting instead of Moving.
	executionDispatchWaitLimit = 10 * time.Minute
	// executionSilentLimit: a running or waiting run reports progress within it.
	executionSilentLimit = 60 * time.Minute
	// taskIdleLimit: an open task with no mover (FLEET_TASK_LIVENESS_IDLE_MS overrides it).
	taskIdleLimit = 2 * time.Hour
	// workStallPassWindow: each stall stage (manager, system, diagnosis, stuck).
	workStallPassWindow = 25 * time.Minute
	// recoveryWindow: a recovery lease, a review replan and the delivery live-check budget.
	recoveryWindow = 90 * time.Minute
	// questionStallLimit: an open owner question on an open task becomes a stall.
	questionStallLimit = 30 * time.Minute
	// deliveryProofStallLimit: a task waiting for delivery or live-check proof this long becomes a delivery_proof stall.
	deliveryProofStallLimit = 30 * time.Minute
	// problemOwnerLimit: an open Problem with nobody able to act gets the next actor.
	problemOwnerLimit = 30 * time.Minute
	// problemStuckLimit: a Problem working this long without a change turns stuck.
	problemStuckLimit = 48 * time.Hour
	// problemWatchTTL: the watch term. A watching Problem with no event in it closes as quiet-watch; one with
	// events returns to working (FLEET_PROBLEMS_WATCH_TTL_MS overrides it).
	problemWatchTTL = 7 * 24 * time.Hour
	// reviewReplanStopGrace: a started replan gets this long past its deadline to finish before reporting it.
	reviewReplanStopGrace = 15 * time.Minute
	// lostRunLimit: an unconfirmed run or an unanswered stop (FLEET_LOST_AFTER_MS overrides it).
	lostRunLimit = time.Hour
)
