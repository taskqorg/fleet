package main

import (
	"fmt"
	"strings"
	"time"
)

// State limits (state deadlines, S4): the one registry of how long a
// non-terminal state may last, measured from its last sign of progress, what
// happens at the limit and who acts. The numbers below are the only copies:
// the loops that enforce them read these constants. state_limits_test.go fails
// when a non-terminal state enum or CHECK value has no entry, when an entry's
// actor chain is empty or does not end in the owner, or when its sentence
// lacks a field.
const (
	// executionHandoffLimit: a run placed on a host sends its first event within it.
	executionHandoffLimit = 15 * time.Minute
	// executionDispatchWaitLimit: a preparing run shows on the stalls view past it.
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

// limitAction is the closed list of what happens when a state outlives its limit.
type limitAction string

const (
	// limitAbandonRetryOnce ends a run that never started and retries its task once.
	limitAbandonRetryOnce limitAction = "abandon-retry-once"
	// limitWithdraw closes children with a reason recorded in history.
	limitWithdraw limitAction = "withdraw"
	// limitEscalate moves the item to the next stage or the next actor.
	limitEscalate limitAction = "escalate"
	// limitRaiseProblem reports the item as a stall Problem through the cause registry.
	limitRaiseProblem limitAction = "raise-problem"
	// limitShow lists the item on the stalls view without a Problem.
	limitShow limitAction = "show"
	// limitAskOwner opens one owner card.
	limitAskOwner limitAction = "ask-owner"
	// limitHold: a person's own hold or open card carries the state; it has no limit of its own.
	limitHold limitAction = "hold"
	// limitDeclared: the state carries its own end (a snooze deadline); Fleet acts at that time.
	limitDeclared limitAction = "declared"
)

type stateKey struct{ Entity, State string }

// stateLimit is one registry entry. Owner names the function that enforces it.
type stateLimit struct {
	Class  string
	Clock  string // what the age counts from
	Limit  time.Duration
	Action limitAction
	Then   string   // what happens at the limit, in words
	Actors []string // the actor chain; the owner closes every chain
	Owner  string
	// LimitName is read by the owner or the named setter, directly or through
	// a few helpers or variables (state_limits_test.go).
	LimitName string
	// SetBy names the function that supplies a query threshold or stores a
	// deadline when the owner acts on that value.
	SetBy string
}

// stateLimits: every non-terminal state value of the state enums and CHECKs that
// state_limits_test.go reads. An entity with a suffix (execution-unplaced,
// problem-progress) is a second clock on the same state.
var stateLimits = map[stateKey]stateLimit{
	{"execution", "preparing"}: {Class: "Handoff", Clock: "host placement or coordinator startup, whichever is later, with no event since",
		Limit: executionHandoffLimit, Action: limitAbandonRetryOnce,
		Then:   "Fleet cancels an unhanded start and retries the task once per session if admitted, while handed-out starts and refused or spent retries go to the stall ladder",
		Actors: []string{"dispatch", "the duty bot", "the owner"}, Owner: "recordTaskStallSignal", LimitName: "executionHandoffLimit", SetBy: "taskStallSignalParams"},
	{"execution-unplaced", "preparing"}: {Class: "Preparing", Clock: "run creation",
		Limit: executionDispatchWaitLimit, Action: limitShow,
		Then:   "the run shows on the stalls view",
		Actors: []string{"dispatch", "the duty bot", "the owner"}, Owner: "workStallsView", LimitName: "executionDispatchWaitLimit"},
	{"execution", "running"}: {Class: "Silent run", Clock: "its last event",
		Limit: executionSilentLimit, Action: limitRaiseProblem,
		Then:   "a stall Problem is raised and the run is never stopped",
		Actors: []string{"the task's managing bot", "the duty bot", "the owner"}, Owner: "recordTaskStallSignal", LimitName: "executionSilentLimit"},
	{"execution", "waiting"}: {Class: "Silent run", Clock: "its last update",
		Limit: executionSilentLimit, Action: limitShow,
		Then:   "the run shows on the stalls view",
		Actors: []string{"the task's managing bot", "the duty bot", "the owner"}, Owner: "workStallsView", LimitName: "executionSilentLimit"},
	{"observation", "unconfirmed"}: {Class: "Lost run", Clock: "its last host report",
		Limit: lostRunLimit, Action: limitAbandonRetryOnce,
		Then:   "the run is abandoned and its task continued once when that is safe",
		Actors: []string{"the lost-run pass", "the duty bot", "the owner"}, Owner: "reconcileLostExecutions", LimitName: "lostRunLimit"},
	{"task", "queued"}:      taskIdleEntry,
	{"task", "in_progress"}: taskIdleEntry,
	{"task", "waiting"}:     taskIdleEntry,
	{"task", "paused"}: {Class: "Operator pause", Clock: "the pause", Action: limitHold,
		Then:   "nothing: the person who paused it resumes it",
		Actors: []string{"the owner"}, Owner: "taskTransition"},
	{"question", "open"}: {Class: "Question", Clock: "the question", Limit: questionStallLimit, Action: limitEscalate,
		Then:   "the task counts as stalled and the stall ladder starts",
		Actors: []string{"the asker's managing bot", "the duty bot", "the owner"}, Owner: "recordTaskStallSignal", LimitName: "questionStallLimit"},
	{"command", "pending"}:  commandEntry,
	{"command", "accepted"}: commandEntry,
	{"command", "started"}:  commandEntry,
	{"command", "unknown"}:  commandEntry,
	{"problem", "new"}:      problemOwnerEntry,
	{"problem", "working"}:  problemOwnerEntry,
	{"problem", "stuck"}:    problemOwnerEntry,
	{"problem-progress", "working"}: {Class: "Problem progress", Clock: "its last phase change",
		Limit: problemStuckLimit, Action: limitEscalate,
		Then:   "the Problem turns stuck and shows loud",
		Actors: []string{"the owner bot", "the duty bot", "the owner"}, Owner: "problemsWatch", LimitName: "problemStuckLimit"},
	{"problem", "review"}: {Class: "Problem under review", Clock: "its last phase change", Action: limitHold,
		Then:   "nothing: its owner bot holds it with the linked fix",
		Actors: []string{"the owner bot", "the owner"}, Owner: "problemUpdateOp"},
	{"problem", "watching"}: {Class: "Problem watch", Clock: "entry into watching", Limit: problemWatchTTL, Action: limitEscalate,
		Then:   "a Problem with no event in the term closes as quiet-watch; one with events returns to working and its owner bot is woken",
		Actors: []string{"the owner bot", "the duty bot", "the owner"}, Owner: "problemsWatch", LimitName: "problemWatchTTL"},
	{"problem", "escalated"}: {Class: "Problem decision", Clock: "the owner card", Action: limitHold,
		Then:   "nothing: the open owner card carries it",
		Actors: []string{"the owner"}, Owner: "createProblemDecision"},
	{"problem", "snoozed"}: {Class: "Problem snooze", Clock: "the snooze deadline", Action: limitDeclared,
		Then:   "the Problem returns to new and its duty is woken",
		Actors: []string{"the owner bot", "the duty bot", "the owner"}, Owner: "problemsWatch"},
	{"problem-stall", "manager"}:   stallStageEntry,
	{"problem-stall", "system"}:    stallStageEntry,
	{"problem-stall", "diagnosis"}: stallStageEntry,
	{"problem-stall", "owner"}: {Class: "Stall owner stage", Clock: "entry into the owner stage", Action: limitHold,
		Then:   "one owner card offers eligible recovery actions or asks for direction if no recovery can be offered",
		Actors: []string{"the owner"}, Owner: "askWorkStallDecision"},
	{"recovery", "lease"}: {Class: "Recovery", Clock: "the lease start", Limit: recoveryWindow, Action: limitEscalate,
		Then:   "the task takes the stall ladder as recovery exhausted",
		Actors: []string{"the task's managing bot", "the duty bot", "the owner"}, Owner: "settleExpiredRecovery", LimitName: "recoveryWindow", SetBy: "taskRecoveryBudget"},
	{"review-replan", "running"}: {Class: "Review replan", Clock: "the replan start", Limit: recoveryWindow, Action: limitAskOwner,
		Then:   "Fleet opens the owner card immediately for a replan still preparing and cancels only unhanded starts, while a run past preparing gets the reporting grace period",
		Actors: []string{"the replan run", "the owner"}, Owner: "reviewReplanStep", LimitName: "recoveryWindow"},
	{"review-replan", "grace"}: {Class: "Review replan grace", Clock: "the replan deadline", Limit: reviewReplanStopGrace, Action: limitAskOwner,
		Then:   "the owner card opens even if the started replan is still active",
		Actors: []string{"the host", "the owner"}, Owner: "reviewReplanStep", LimitName: "reviewReplanStopGrace"},
}

var (
	taskIdleEntry = stateLimit{Class: "Task without mover", Clock: "its last movement, with no live run, question, scheduled event or hold",
		Limit: taskIdleLimit, Action: limitEscalate, Then: "an idle stall starts the stall ladder",
		Actors: []string{"the task's managing bot", "the duty bot", "the owner"}, Owner: "auditTaskLiveness", LimitName: "taskIdleLimit"}
	commandEntry = stateLimit{Class: "Host command", Clock: "its last status change", Limit: lostRunLimit,
		Action: limitAbandonRetryOnce, Then: "its run is settled by the lost-run pass",
		Actors: []string{"the lost-run pass", "the duty bot", "the owner"}, Owner: "reconcileLostExecutions", LimitName: "lostRunLimit"}
	problemOwnerEntry = stateLimit{Class: "Problem owner", Clock: "its last phase change or coordinator startup, whichever is later, with no owner bot, open linked question, stall ladder or named live run",
		Limit: problemOwnerLimit, Action: limitEscalate, Then: "Fleet admits a turn for an eligible bot or opens one linked owner card, skipping the project PM bot for task recovery Problems and deferring watchdog, breaker, reader-watch, connection-health, stuck-cluster and review replan Problems to their own routes",
		Actors: []string{"the Problems duty bot", "the project's bot", "the owner"}, Owner: "assignDueProblemOwners", LimitName: "problemOwnerLimit"}
	stallStageEntry = stateLimit{Class: "Stall stage", Clock: "entry into the stage", Limit: workStallPassWindow,
		Action: limitEscalate, Then: "the stall moves to its next stage; stuck moves to the owner stage",
		Actors: []string{"the stage's bot", "the duty bot", "the owner"}, Owner: "advanceWorkStall", LimitName: "workStallPassWindow"}
)

// stateTerminal: the values of each state enum or CHECK that end their row.
var stateTerminal = map[string][]string{
	"execution":     {"succeeded", "failed", "cancelled"},
	"task":          {"completed", "failed", "cancelled"},
	"question":      {"answered", "withdrawn"},
	"command":       {"completed", "failed", "stopped"},
	"observation":   {"confirmed"},
	"problem":       {},
	"problem-stall": {},
}

// sentence renders an entry for people: its age clock, limit, what happens and who acts.
func (l stateLimit) sentence(k stateKey) string {
	limit := "no limit of its own"
	switch {
	case l.Action == limitDeclared:
		limit = "the time it declares"
	case l.Limit > 0:
		limit = "a limit of " + l.Limit.String()
	}
	return fmt.Sprintf("%s (%s %s) counts from %s and has %s; then %s. Who acts: %s.",
		l.Class, k.Entity, k.State, l.Clock, limit, l.Then, strings.Join(l.Actors, ", then "))
}
