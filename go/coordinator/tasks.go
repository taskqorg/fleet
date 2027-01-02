// Tasks and questions (docs/designs/fleet-data-foundation.md §2): state only through transition(), one typed question table with one
// answer path, the operator-app task list (page, counts, groups, membership) and the task operations.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

var taskStates = []string{"queued", "in_progress", "waiting", "paused", "completed", "failed", "cancelled"}

// listStates: the states of lists and counts; "held" is a paused task with pause_reason 'held' (fleet-pm-agent.md §4).
var listStates = append([]string{"held"}, taskStates...)

var openTask = map[string]bool{"queued": true, "in_progress": true, "waiting": true, "paused": true}

const (
	deliveredResult        = "delivered"
	awaitingResult         = "awaiting result"
	awaitingRecovery       = "awaiting recovery"
	awaitingImplementation = "awaiting implementation"
)

func taskCanReviewResult(t db.Task) bool {
	reason := deref(t.WaitReason)
	return t.State == db.TaskStateWaiting && (reason == deliveredResult || reason == awaitingResult || reason == awaitingRecovery || reason == awaitingImplementation ||
		reason == awaitingDeliveryProof || reason == awaitingLiveCheckProof || reason == awaitingAcceptancePolicy ||
		strings.HasPrefix(reason, finishingOutsideFleet))
}

type taskRule struct {
	from []string
	to   string
}

// taskTransitions: the states (schema.sql, task_state) a task may move each state to.
// A paused task resumes or releases to its prior state. An explicit verified result can complete it directly.
var taskTransitions = map[string][]string{
	"queued":      {"in_progress", "waiting", "paused", "completed", "failed", "cancelled"},
	"in_progress": {"in_progress", "waiting", "paused", "completed", "failed", "cancelled"},
	"waiting":     {"queued", "in_progress", "waiting", "paused", "completed", "failed", "cancelled"},
	"paused":      {"queued", "in_progress", "waiting", "completed", "cancelled"},
	"completed":   nil,
	"failed":      {"completed", "queued", "cancelled"},
	"cancelled":   nil,
}

var taskRules = map[string]taskRule{
	"delivered_with_gap":  {[]string{"queued", "in_progress", "waiting", "failed"}, "completed"},
	"first_execution":     {[]string{"queued"}, "in_progress"},
	"blocked":             {[]string{"queued", "in_progress", "waiting"}, "waiting"},
	"unblocked":           {[]string{"waiting"}, "in_progress"},
	"dependency_released": {[]string{"waiting"}, "queued"},
	"accepted":            {[]string{"queued", "in_progress", "waiting"}, "completed"},
	"recovery_fail":       {[]string{"queued", "in_progress", "waiting"}, "failed"},
	"operator_fail":       {[]string{"in_progress", "waiting"}, "failed"},
	"pause":               {[]string{"queued", "in_progress", "waiting"}, "paused"},
	"hold":                {[]string{"queued", "waiting"}, "paused"},
	"hold_from_forge":     {[]string{"queued", "in_progress", "waiting"}, "paused"},
	"release":             {[]string{"paused"}, "previous"},
	"given_back":          {[]string{"waiting"}, "in_progress"},
	"resume":              {[]string{"paused"}, "previous"},
	"retry":               {[]string{"failed"}, "queued"},
	"cancel":              {[]string{"queued", "in_progress", "waiting", "paused", "failed"}, "cancelled"},
}

var priorities = map[string]string{"urgent": "urgent", "normal": "normal", "background": "background", "p0": "urgent", "p1": "normal", "p2": "background"}

func priorityClass(v any) (string, error) {
	if s, ok := v.(string); ok && priorities[s] != "" {
		return priorities[s], nil
	}
	return "", fail(400, "Invalid priority: use urgent, normal or background")
}

// taskLoad: the task's row; errNotFound when absent.
func taskLoad(q *Request, id string) (db.Task, error) {
	if t, found, loaded := q.waitingBatch.task(id); loaded {
		if !found {
			return db.Task{}, errNotFound
		}
		return t, nil
	}
	t, err := q.db().TaskGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		logTaskLoadNotFound(q, id, err)
		return t, errNotFound
	}
	return t, err
}

type taskNotFoundDiag struct {
	txProjectIDs   string
	txPerson       string
	txDeleted      string
	exists         bool
	rowProjectID   string
	tombstoned     bool
	projectDeleted bool
	diagErr        error
}

// inspectTaskVisibility reads the current transaction's RLS/deleted settings and probes whether id exists outside RLS
// or deleted filtering in the same snapshot, then restores the caller's transaction settings.
func inspectTaskVisibility(q *Request, id string) (out taskNotFoundDiag) {
	if q == nil || q.tx == nil {
		return out
	}
	ctx := q.ctx()
	d := q.db()
	vis, err := d.TxVisibility(ctx)
	if err != nil {
		out.diagErr = err
		return out
	}
	out.txProjectIDs, out.txPerson, out.txDeleted = vis.ProjectIds, vis.Person, vis.Deleted
	if vis.ProjectIds != "*" || vis.Person != "" {
		if err := d.TxSetScope(ctx, db.TxSetScopeParams{ProjectIds: "*", Person: ""}); err != nil {
			out.diagErr = err
			return out
		}
		defer func() {
			if rerr := d.TxSetScope(ctx, db.TxSetScopeParams{ProjectIds: vis.ProjectIds, Person: vis.Person}); rerr != nil && out.diagErr == nil {
				out.diagErr = rerr
			}
		}()
	}
	if vis.Deleted != "on" {
		if err := d.TxShowDeleted(ctx, "on"); err != nil {
			out.diagErr = err
			return out
		}
		defer func() {
			if rerr := d.TxShowDeleted(ctx, vis.Deleted); rerr != nil && out.diagErr == nil {
				out.diagErr = rerr
			}
		}()
	}
	row, err := d.TaskNotFoundDiag(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return out
	}
	if err != nil {
		out.diagErr = err
		return out
	}
	out.exists = true
	out.rowProjectID = row.ProjectID
	out.tombstoned = row.Tombstoned
	out.projectDeleted = row.ProjectDeleted
	return out
}

// logTaskLoadNotFound records structured diagnostic fields and span attributes on a taskLoad 404 without leaking secrets.
func logTaskLoadNotFound(q *Request, id string, loadErr error) {
	var personEmail, actorName, route, hostID string
	var full, accessTxSynced bool
	expectedScope := "*"
	ctx := context.Background()
	if q != nil {
		ctx = q.ctx()
		if q.person != nil {
			personEmail = q.person.Email
		}
		full = fullAccess(q.person)
		actorName = actor(q, "")
		if sc := scopeOf(q.person); sc != nil {
			expectedScope = sc.ProjectIDs
		}
		accessTxSynced = q.tx != nil && q.accessTx == q.tx
		if q.r != nil && q.r.URL != nil {
			route = q.r.URL.Path
		}
		if q.host != nil {
			hostID = q.host.HostID
		}
	}
	diag := inspectTaskVisibility(q, id)
	deletedVisible := diag.txDeleted == "on"
	if span := obs.From(ctx); span != nil {
		span.Set("fleet.task.not_found.task_id", id)
		span.Set("fleet.task.not_found.person", personEmail)
		span.Set("fleet.task.not_found.actor", actorName)
		span.Set("fleet.task.not_found.expected_project_ids", expectedScope)
		span.Set("fleet.task.not_found.project_ids", diag.txProjectIDs)
		span.Set("fleet.task.not_found.tx_person", diag.txPerson)
		span.Set("fleet.task.not_found.deleted_visible", strconv.FormatBool(deletedVisible))
		span.Set("fleet.task.not_found.exists", strconv.FormatBool(diag.exists))
		span.Set("fleet.task.not_found.tombstoned", strconv.FormatBool(diag.tombstoned))
		span.Set("fleet.task.not_found.project_deleted", strconv.FormatBool(diag.projectDeleted))
		if diag.exists {
			span.Set("fleet.task.not_found.row_project_id", diag.rowProjectID)
		}
		span.Set("fleet.task.not_found.err", loadErr.Error())
		if diag.diagErr != nil {
			span.Set("fleet.task.not_found.diag_err", diag.diagErr.Error())
		}
	}
	attrs := []slog.Attr{
		slog.String("task_id", id),
		slog.String("person", personEmail),
		slog.String("actor", actorName),
		slog.Bool("full_access", full),
		slog.String("expected_project_ids", expectedScope),
		slog.String("project_ids", diag.txProjectIDs),
		slog.String("tx_person", diag.txPerson),
		slog.Bool("deleted_visible", deletedVisible),
		slog.Bool("access_tx_synced", accessTxSynced),
		slog.Bool("exists", diag.exists),
		slog.Bool("tombstoned", diag.tombstoned),
		slog.Bool("project_deleted", diag.projectDeleted),
	}
	if diag.exists {
		attrs = append(attrs, slog.String("row_project_id", diag.rowProjectID))
	}
	if route != "" {
		attrs = append(attrs, slog.String("route", route))
	}
	if hostID != "" {
		attrs = append(attrs, slog.String("host_id", hostID))
	}
	attrs = append(attrs, slog.String("err", loadErr.Error()))
	if diag.diagErr != nil {
		attrs = append(attrs, slog.String("diag_err", diag.diagErr.Error()))
	}
	slog.LogAttrs(ctx, slog.LevelWarn, "taskLoad: not found", attrs...)
}

// taskRow: the task's row as a record (column names); errNotFound when absent.
func taskRow(q *Request, id string) (json.RawMessage, error) {
	return record(q.db().TaskRowRecord(q.ctx(), id))
}

// questionRecord: the question's row as a record (column names), as the answer checks and callers outside this file
// read it; nil when absent.
func questionRecord(q *Request, id string) (json.RawMessage, error) {
	d, err := record(q.db().QuestionRowRecord(q.ctx(), id))
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	return d, err
}

func waitReason(q *Request, id string) (string, error) {
	return waitReasonIgnoring(q, id, "")
}

func waitReasonIgnoring(q *Request, id, ignoreQuestionID string) (string, error) {
	if ignoreQuestionID == "" {
		if flags, ok := q.waitingBatch.unscoped(id); ok {
			if flags.HasOpenBlockingQuestion {
				return "question", nil
			}
			if flags.HasOpenDependency {
				return "dependency", nil
			}
			return "", nil
		}
	}
	// An owner-only decision still blocks the task for its other operators.
	ok, err := unscoped(q, func() (bool, error) {
		if ignoreQuestionID != "" {
			return q.db().TaskHasOpenBlockingQuestionExcept(q.ctx(), db.TaskHasOpenBlockingQuestionExceptParams{
				TaskID: &id, ID: ignoreQuestionID,
			})
		}
		return q.db().TaskHasOpenBlockingQuestion(q.ctx(), &id)
	})
	if err != nil || ok {
		return "question", err
	}
	if ok, err := openDependency(q, id); err != nil || ok {
		return "dependency", err
	}
	return "", nil
}

// taskSetHoldReason writes why a paused or held task waits. Its state and holder stay; an fplan hold keeps its gate, and a
// stop on the forge keeps the sentence that says who stopped the change, with the text as its one note.
func taskSetHoldReason(q *Request, t db.Task, why string) error {
	why = strings.TrimSpace(why)
	if t.State != db.TaskStatePaused || deref(t.HoldReason) == holdReasonFplan || why == holdReasonFplan {
		return fail(409, "holdReason without an action needs a paused task, and neither replaces nor sets fplan")
	}
	if err := taskTextLimit("holdReason", why); err != nil {
		return err
	}
	if heldFromForge(t) {
		stop, _, _ := strings.Cut(deref(t.HoldReason), forgeStopNote)
		if why != "" {
			stop += forgeStopNote + why
		}
		why = stop
	}
	changed, err := q.db().TaskSetState(q.ctx(), db.TaskSetStateParams{ID: t.ID, State: t.State, FromState: t.State,
		WaitReason: t.WaitReason, StateBeforePause: t.StateBeforePause, PauseReason: t.PauseReason,
		HeldBy: t.HeldBy, HeldByName: t.HeldByName, HoldReason: strPtr(why)})
	if err != nil {
		return err
	}
	if changed != 1 {
		return fail(409, "Task state changed concurrently")
	}
	return audit(q, "task:"+t.ID, "holdReason", t.HoldReason, why, auditExtra{ProjectID: t.ProjectID})
}

func openDependency(q *Request, id string) (bool, error) {
	return unscoped(q, func() (bool, error) { return q.db().TaskHasOpenDependency(q.ctx(), id) })
}

// signedMove writes a move of a task, an experiment or a question under the name of who made it. A run and an outside
// session name every transaction of their call; the owner's and Fleet's own transactions carry no name (scopeOf), so
// History would sign their moves by nobody. A person whose rights Fleet only borrows did not make the move.
func signedMove(q *Request, move func() error) error {
	if named, _ := q.ctx().Value(actorKey{}).(string); named != "" {
		return move()
	}
	by := actor(q, "fleet")
	if q.borrowedPerson {
		by = firstString(q.asker, "fleet")
	}
	if err := q.db().TxSetActor(q.ctx(), by); err != nil {
		return err
	}
	if err := move(); err != nil {
		return err
	}
	return q.db().TxSetActor(q.ctx(), "")
}

func taskTransition(q *Request, id, trigger, reason string) (string, error) {
	return taskTransitionBy(q, id, trigger, reason, "", "")
}

// taskTransitionBy: by and byName hold the task for somebody who acted on the forge (hold_from_forge, human_stop.go).
func taskTransitionBy(q *Request, id, trigger, reason, by, byName string) (string, error) {
	failing := trigger == "operator_fail" || trigger == "recovery_fail"
	withGap := trigger == "delivered_with_gap"
	if failing || withGap {
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return "", err
		}
	}

	t, err := taskLoad(q, id)
	if err != nil {
		return "", err
	}
	rule := taskRules[trigger]
	fromForge := trigger == "hold_from_forge"
	if fromForge {
		trigger = "hold"
	}
	state := string(t.State)
	if !slices.Contains(rule.from, state) {
		return "", fail(409, fmt.Sprintf("Task %s cannot %s", state, strings.Replace(trigger, "_", " ", 1)))
	}
	if failing {
		if err := checkTaskFailureDelivery(q, t, nil); err != nil {
			return "", err
		}
	}
	if trigger == "cancel" && t.State == db.TaskStateFailed {
		if strings.TrimSpace(reason) == "" {
			return "", fail(400, "Say why the failed task is cancelled (reason)")
		}
		if _, _, installed, err := retainedTaskInstallation(q, t, nil); err != nil {
			return "", err
		} else if installed {
			return "", errFailedTaskInstalled
		}
	}
	if withGap {
		if err := experimentRefusal(q, id, nil); err != nil {
			return "", err
		}
		_, retained, installed, err := retainedTaskInstallation(q, t, nil)
		if err != nil {
			return "", err
		}
		// A change closed without a merge has no installation to wait for (T-FLT-1116).
		if !installed && !(retained.Stage == "closed" && !retained.Delivered && retained.MergedAt == "") {
			return "", errAcceptanceDeliveryProof
		}
	}
	if trigger == "first_execution" {
		started, err := q.db().TaskHasStartedExecution(q.ctx(), &id)
		if err != nil {
			return "", err
		}
		dep, err := openDependency(q, id)
		if err != nil {
			return "", err
		}
		if !started || dep {
			return "", fail(409, "Task has no started execution or a blocking dependency is open")
		}
	}
	if trigger == "unblocked" || trigger == "dependency_released" {
		if r, err := waitReason(q, id); err != nil || r != "" {
			if err == nil {
				err = fail(409, "Task is still blocked")
			}
			return "", err
		}
	}
	if trigger == "accepted" {
		if t.State == db.TaskStateWaiting && !taskCanReviewResult(t) {
			return "", fail(409, "Task is still blocked")
		}
		dep, err := openDependency(q, id)
		if err != nil {
			return "", err
		}
		if dep {
			return "", fail(409, "Task has an open blocking dependency")
		}
	}
	if (trigger == "release" || trigger == "resume") && deref(t.HoldReason) == holdReasonFplan {
		if _, err := q.db().FplanLatest(q.ctx(), id); errors.Is(err, pgx.ErrNoRows) {
			return "", fail(409, "Record the accepted agreement with fplan_apply implement before release")
		} else if err != nil {
			return "", err
		}
	}
	if trigger == "release" && deref(t.PauseReason) != "held" {
		return "", fail(409, "Paused by a person: resume it")
	}
	if (trigger == "release" || trigger == "resume") && heldFromForge(t) && !mayDecideTask(q, t.ID) {
		return "", fail(403, "Somebody else stopped this change on the forge: "+firstString(deref(t.HoldReason), forgeStopRelease))
	}
	if (trigger == "pause" || trigger == "hold") && !fromForge {
		if reason = strings.TrimSpace(reason); trigger == "pause" && reason == holdReasonFplan {
			return "", fail(400, "fplan is a hold: use task_hold")
		}
		if err := taskTextLimit("holdReason", reason); err != nil {
			return "", err
		}
	}
	to := rule.to
	if to == "previous" && t.StateBeforePause != nil {
		to = string(*t.StateBeforePause)
	}
	if !slices.Contains(taskTransitions[state], to) {
		return "", fail(409, fmt.Sprintf("Task %s cannot become %s", state, to))
	}
	if offer, ok := deliveredTaskResultOf(t); trigger == "resume" && ok && offer.PausedProof != "" {
		if err := audit(q, "task:"+id, "paused_result_withdrawn", offer, nil, auditExtra{ProjectID: t.ProjectID, Reason: "Task resumed"}); err != nil {
			return "", err
		}
		if err := q.db().TaskSetDeliveredResult(q.ctx(), db.TaskSetDeliveredResultParams{ID: id}); err != nil {
			return "", err
		}
		t.DeliveredResult = nil
	}
	set := db.TaskSetStateParams{ID: id, State: db.TaskState(to), FromState: t.State}
	if to == "waiting" {
		if reason == "" && (trigger == "resume" || trigger == "release") && finishingOutside(t) {
			reason = deref(t.WaitReason)
		} else if reason == "" {
			if reason, err = waitReason(q, id); err != nil {
				return "", err
			}
			if reason == "" && trigger == "resume" && len(t.DeliveredResult) > 0 {
				reason = deliveredResult
			}
		}
		set.WaitReason = strPtr(reason)
	}
	if trigger == "pause" || trigger == "hold" {
		set.StateBeforePause, set.HoldReason = &t.State, strPtr(reason)
		if finishingOutside(t) {
			set.WaitReason = t.WaitReason
		}
	}
	if trigger == "cancel" {
		set.HoldReason = strPtr(reason) // History keeps it (fleet_activity)
	}
	if trigger == "hold" {
		set.PauseReason = strPtr("held")
		if fromForge {
			set.HeldBy, set.HeldByName = &by, &byName
		} else if set.HeldBy, set.HeldByName, err = taskHolder(q); err != nil {
			return "", err
		}
	}
	var changed int64
	err = signedMove(q, func() (err error) { changed, err = q.db().TaskSetState(q.ctx(), set); return })
	if err != nil {
		return "", err
	}
	if changed != 1 {
		return "", fail(409, "Task state changed concurrently")
	}
	if trigger == "cancel" || trigger == "first_execution" {
		if err := wakeFplanTaskChange(q, t); err != nil {
			return "", err
		}
	}
	if trigger == "release" || trigger == "resume" || trigger == "given_back" {
		if err := letsTaskGo(q, id, t.ProjectID, trigger); err != nil {
			return "", err
		}
	}
	stops := trigger == "pause" || trigger == "hold" || trigger == "blocked" && strings.HasPrefix(reason, finishingOutsideFleet)
	ends := rule.to == "cancelled" || rule.to == "failed"
	if stops || ends {
		// The task's next wake switches off a merge Fleet has in flight (stopTaskMerges).
		if err := audit(q, "task:"+id, mergeStopRequested, nil, trigger, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return "", err
		}
	}
	if stops || trigger == "resume" || trigger == "release" {
		// The task update and first handout serialize on the task row. Fence the old placement now;
		// dispatch restores session state under its normal session-before-task lock order.
		// Resume/Release also fence a placement held by a pause predating this code.
		if err := unscopedNoVal(q, func() error {
			return q.db().DispMarkPausedStarts(q.ctx(), id)
		}); err != nil {
			return "", err
		}
	}
	if trigger == "operator_fail" {
		if err := recordTaskFailure(q, t, reason); err != nil {
			return "", err
		}
	}
	switch trigger {
	case "blocked":
		if stops {
			wakeDispatchAfter(q)
			err = wakeTask(q, id)
		}
		if reason == awaitingRecovery {
			var needed bool
			needed, err = q.db().TaskNeedsRecoveryWake(q.ctx(), id)
			if err == nil && needed {
				err = wakeTask(q, id)
			}
		}
	case "accepted", "delivered_with_gap", "operator_fail", "recovery_fail", "cancel":
		if trigger == "delivered_with_gap" {
			if err := carryRemainder(q, id, "", ""); err != nil {
				return "", err
			}
		}
		// A closed task has no continuation left to unblock.
		if rule.to == "completed" || rule.to == "cancelled" {
			if err := closeTerminalTaskLinks(q, t, rule.to); err != nil {
				return "", err
			}
		}
		if t.DuplicateAnchor != nil {
			if err := refreshTaskDuplicateProblem(q, *t.DuplicateAnchor); err != nil {
				return "", err
			}
		}
		if err := withdrawStaleLifecycleDecisions(q, db.StaleLifecycleDecisionsParams{TaskID: &id}); err != nil {
			return "", err
		}
		if err := closeTerminalTaskProblems(q, id); err != nil {
			return "", err
		}
		// Nothing wakes a closed task: its design-stage problem closes with it.
		if err := problemClose(q, designPicturesCause(id)); err != nil {
			return "", err
		}
		_, err = unscoped(q, func() (struct{}, error) {
			return struct{}{}, wakeBlocker(q, id)
		})
		if err == nil && rule.to == "failed" {
			err = deliveredTeardown(q, id)
		}
		if err == nil && ends {
			err = wakeTask(q, id)
		}
	case "resume", "release", "given_back":
		if err := wakePrimaryTaskPipelines(q, id); err != nil {
			return "", err
		}
		wakeDispatchAfter(q)
		err = wakeTask(q, id)
	case "pause", "hold":
		wakeDispatchAfter(q)
		err = wakeTask(q, id)
	}
	return to, err
}

// taskHolder: who holds a task now and the name to show for it (fleet-pm-agent.md §4): the calling agent execution
// (its bot's name, else its profile, else its harness), else the request person; nil for the coordinator. Any other
// transition clears both with pause_reason (TaskSetState).
// holdReasonFplan: the named hold gate for the agreement round (task-lifecycle.md#agreement-outcomes).
const holdReasonFplan = "fplan"

// pauseWhy: why a paused task stands still. Any other text than fplan is what its holder wrote: shown, never a gate.
func pauseWhy(t db.Task) string {
	if deref(t.HoldReason) == holdReasonFplan {
		return "waits for the owner's agreement round (fplan)"
	}
	if deref(t.HeldBy) == "fleet" {
		return firstString(deref(t.HoldReason), problemTaskHoldReason(t.Title))
	}
	return firstString(deref(t.HoldReason), "no reason given")
}

// taskHolder: the holder's login, which rights compare, and its signature, which the row keeps to be shown.
func taskHolder(q *Request) (*string, *string, error) {
	by := actor(q, "")
	if by == "" {
		return nil, nil, nil
	}
	name, err := actingAs(q)
	return &by, &name, err
}

// taskAllowsWork holds the task row against a concurrent cancellation until
// the caller commits. Only a write may call it: a read-only transaction cannot
// take a row lock. Reads use taskShowsWork.
func taskAllowsWork(q *Request, id string) error {
	if id == "" {
		return nil
	}
	state, err := q.db().TaskStateForShare(q.ctx(), id)
	if err := taskStateAllowsWork(state, err); err != nil {
		return err
	}
	if idle, err := problemTaskNoOpenLink(q, id); err != nil || idle {
		if err == nil {
			err = errProblemTaskIdle
		}
		return err
	}
	return nil
}

// taskShowsWork is the same answer for a read, without the row lock.
func taskShowsWork(q *Request, id string) error {
	if id == "" {
		return nil
	}
	task, err := q.db().TaskGet(q.ctx(), id)
	return taskStateAllowsWork(task.State, err)
}

func taskStateAllowsWork(state db.TaskState, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if state == db.TaskStateCancelled {
		return fail(409, "Task is cancelled")
	}
	return nil
}

var errProblemTaskIdle = fail(409, "No open Problem is linked to this task")

func cancelTask(q *Request, id, reason string) error {
	return cancelTaskExpected(q, id, reason, nil)
}

var errChangedStopScope = fail(409, "The task or its active runs changed. Refresh before stopping work.")

func cancelTaskExpected(q *Request, id, reason string, expectedPausedRuns *int64) error {
	if reason = strings.TrimSpace(reason); reason == holdReasonFplan {
		return fail(400, "fplan is a hold: use task_hold")
	}
	if err := taskTextLimit("holdReason", reason); err != nil {
		return err
	}
	// Dispatch uses the same fence before claims and promotions. Admitted turns
	// hold the task row until they commit, so the sweep includes them.
	if err := acquireTxLock(q, DISPATCH); err != nil {
		return err
	}
	var pausedTask db.Task
	if expectedPausedRuns != nil {
		if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), id); errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		} else if err != nil {
			return err
		}
		var err error
		pausedTask, err = taskLoad(q, id)
		if err != nil {
			return err
		}
		if pausedTask.State != db.TaskStatePaused {
			return errChangedStopScope
		}
	}
	if _, err := taskTransition(q, id, "cancel", reason); err != nil {
		return err
	}
	// The scoped transition above checked the operator's authority. The
	// selected work may have coordinator-owned commands without a project.
	_, err := unscoped(q, func() (struct{}, error) {
		return struct{}{}, cancelTaskWork(q, id, expectedPausedRuns, pausedTask.ProjectID)
	})
	if err != nil {
		return err
	}
	return deliveredTeardown(q, id)
}

func cancelTaskWork(q *Request, id string, expectedPausedRuns *int64, projectID *string) error {
	linked, err := q.db().TaskCancelLinkedExecutions(q.ctx(), db.TaskCancelLinkedExecutionsParams{TaskID: &id})
	if err != nil {
		return err
	}
	var stoppedIDs []string
	if expectedPausedRuns != nil {
		if int64(len(linked)) != *expectedPausedRuns {
			return errChangedStopScope
		}
		stoppedIDs = make([]string, 0, len(linked))
	}
	for _, e := range linked {
		eid := e.ID
		if err := agentMayStop(q, eid); err != nil {
			// In a paused task, a run that no host has taken is nobody's running work.
			run, readErr := getExecution(q, eid)
			if expectedPausedRuns == nil || readErr != nil || run.State != "preparing" || run.HostID != nil {
				return err
			}
		}
		if expectedPausedRuns != nil {
			stoppedIDs = append(stoppedIDs, eid)
		}
		if e.Kind == db.ExecutionKindPipelineRun {
			owned, _, err := pipelineCancelIn(q, eid)
			if pipelineFormatUnsupported(err) {
				// A historical plan cannot run. Its retained native executions
				// are handled below without decoding or resuming the old plan.
				if _, err := executionTransition(q, eid, executionEvent{To: "cancelled", Observation: "unconfirmed"}); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if owned == "" {
				continue
			}
			eid = owned
			if expectedPausedRuns != nil {
				// The coordinator has closed the pipeline. Its handed-off
				// execution owns the remaining host acknowledgement.
				stoppedIDs[len(stoppedIDs)-1] = owned
			}
		} else if active, err := getExecution(q, eid); err != nil || active.terminal() {
			if err != nil {
				return err
			}
			continue
		}
		if _, err := requestExecutionStop(q, eid, true); err != nil {
			return err
		}
	}
	if err := q.db().TaskCancelQueuedMessages(q.ctx(), &id); err != nil {
		return err
	}
	if expectedPausedRuns != nil {
		slices.Sort(stoppedIDs)
		if err := audit(q, "task:"+id, "paused_run_stop", nil, slices.Compact(stoppedIDs), auditExtra{ProjectID: projectID}); err != nil {
			return err
		}
	}
	return q.db().TaskDeleteTriggers(q.ctx(), &id)
}

// settleTask moves an open task toward target through the transitions whose guards hold now.
func settleTask(q *Request, id, target string) (string, error) {
	t, err := taskLoad(q, id)
	if err != nil {
		return "", err
	}
	state := string(t.State)
	if !openTask[state] || state == "paused" || (target == "" && finishingOutside(t)) {
		return state, nil
	}
	reason, err := waitReason(q, id)
	if err == nil && reason == "" && target == "" && deref(t.WaitReason) == deliveredResult && len(t.DeliveredResult) > 0 {
		return state, nil
	}
	if err != nil {
		return "", err
	}
	step := func(trigger, r string) error {
		to, err := taskTransition(q, id, trigger, r)
		var he *HTTPError
		if errors.As(err, &he) && he.Code == 409 {
			return nil
		}
		if err == nil {
			state = to
		}
		return err
	}
	if target == "failed" {
		if state == "queued" {
			if err := step("first_execution", ""); err != nil {
				return "", err
			}
		}
		if state == "in_progress" || state == "waiting" {
			err = step("operator_fail", "")
		}
		return state, err
	}
	if reason == "" && target == "" {
		if state == "queued" {
			if err := step("first_execution", ""); err != nil || state == "queued" {
				return state, err
			}
		}
		// A task waiting on its result or recovery counts as started unless it never ran (TaskNeverRan): it has nothing to
		// recover and goes back to the queue below (T-FLT-1125 dead end).
		started := state == "in_progress"
		if !started && (deref(t.WaitReason) == awaitingRecovery || deref(t.WaitReason) == awaitingResult) {
			never, err := q.db().TaskNeverRan(q.ctx(), id)
			if err != nil {
				return "", err
			}
			started = !never
		}
		reason, err = taskResultWait(q, t, started)
		if err != nil {
			return "", err
		}
	}
	if reason != "" || target == "waiting" {
		if state == "queued" && reason == "dependency" {
			return state, nil
		}
		if state != "waiting" || reason != "" && deref(t.WaitReason) != reason {
			if reason == "" {
				reason = "question"
			}
			err = step("blocked", reason)
		}
		return state, err
	}
	if state == "waiting" {
		// A waiting task that never started goes back to the queue, where autostart gives it its first run once what it
		// waited for (a dependency, a role, a capability) exists. "unblocked" would put it in progress with no run, and
		// the next pass in recovery with zero runs (T-FLT-1125 dead end).
		started, err := q.db().TaskHasStartedExecution(q.ctx(), &id)
		if err != nil {
			return "", err
		}
		if !started {
			if err := step("dependency_released", ""); err != nil {
				return "", err
			}
			if state == "queued" {
				wakeDispatchAfter(q)
			}
			return state, nil
		}
		if err := step("unblocked", ""); err != nil {
			return "", err
		}
	}
	if state == "queued" && target != "queued" {
		err = step("first_execution", "")
	}
	return state, err
}

func taskResultWait(q *Request, t db.Task, started bool) (string, error) {
	id := t.ID

	pending, err := q.db().TaskHasPendingWork(q.ctx(), &id)
	if err != nil || pending && !needsDesignSelection(t) {
		return "", err
	}
	if pending {
		// A selected design can wait for its implementation while the selection reply is queued.
		active, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &id})
		if err != nil || active {
			return "", err
		}
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id, Acceptance: true})
	if errors.Is(err, pgx.ErrNoRows) {
		if pending {
			return "", nil
		}
		if started {
			return awaitingRecovery, nil
		}
		if t.State == db.TaskStateWaiting {
			if _, err := taskRecovery(q, id); !errors.Is(err, pgx.ErrNoRows) {
				return awaitingRecovery, err
			}
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if retired, err := designRetiredSession(q, t, deref(latest.SessionID)); retired || err != nil {
		return awaitingImplementation, err
	}
	successful := latest.State == db.ExecutionStateSucceeded && latest.Observation == db.ObservationConfirmed &&
		latest.Outcome != "failed" && (latest.Kind == db.ExecutionKindAgentRun || latest.Kind == db.ExecutionKindPipelineRun)
	if successful && designStageExecution(latest) {
		return awaitingImplementation, nil
	}
	if pending {
		return "", nil
	}
	if !successful {
		offers, err := q.db().TaskOpenAcceptances(q.ctx(), &id)
		if err != nil {
			return "", err
		}
		if slices.ContainsFunc(offers, func(offer db.TaskOpenAcceptancesRow) bool {
			return deref(offer.AskedBy) == deliveryActor && jsonPathString(offer.Data, "delivery.stage") == string(contract.DeliveryStageInstalled)
		}) {
			return awaitingResult, nil
		}
		return awaitingRecovery, nil
	}
	req, err := taskAcceptancePolicy(t)
	if err == nil {
		_, err = requestedAcceptanceDelivery(q, t, req, deliveryPolicyForProject(q, deref(t.ProjectID)))
	}
	if reason := acceptanceEvidenceWait(err); reason != "" {
		if reason == awaitingDeliveryProof && latest.Kind == db.ExecutionKindAgentRun {
			if unfinished, uerr := unfinishedDraftChange(q, t, latest); uerr != nil {
				return "", uerr
			} else if unfinished {
				return awaitingRecovery, nil
			}
		}
		return reason, nil
	}
	return awaitingResult, err
}

// questionAsk: a new question. ProjectID and TaskID "" are none (TaskID is then its execution's); Options is JSON or
// nil; AskedAt nil is now; Data is a JSON object (nil: {}).
type questionAsk struct {
	ID, Kind, Text                             string
	ProjectID, TaskID                          string
	ExecutionID, SessionID, AskedBy, RequestID *string
	AddressedTo                                *string
	Options, Data                              []byte
	AskedAt                                    *time.Time
	TaskLaunch                                 bool
}

// Fresh asks check launch eligibility under their existing task lock.
func checkTaskLaunchQuestion(q *Request, taskID, projectID string) error {
	if taskID == "" {
		return fail(400, "A task launch question requires a task")
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return err
	}
	if deref(t.ProjectID) != projectID || !openTask[string(t.State)] {
		return fail(409, "A task launch question requires an open task in this project")
	}
	return nil
}

// taskDecisionReference recognizes a deliberate reference at the start of an ask.
func taskDecisionReference(text string) string {
	prefix, _, found := strings.Cut(strings.TrimSpace(text), ",")
	code, startsWithFor := strings.CutPrefix(strings.ToUpper(prefix), "FOR ")
	if found && startsWithFor && strings.HasPrefix(code, "Q-") && codePattern.FindString(code) == code {
		return code
	}
	return ""
}

func reusableTaskDecision(q *Request, ask questionAsk, matchText bool) (db.Question, error) {
	if ask.TaskID == "" {
		return db.Question{}, nil
	}
	// Serialize lookup and insertion across the asks that can open a task decision.
	if err := q.db().TaskLifecycleLock(q.ctx(), ask.TaskID); err != nil {
		return db.Question{}, err
	}
	params := db.TaskReusableDecisionParams{TaskID: ask.TaskID, ProjectID: strPtr(ask.ProjectID), TaskLaunch: ask.TaskLaunch}
	if action := ownerActionOf(ask.Options); action != nil {
		params.OwnerAction = jsonBytes(action)
	}
	code := taskDecisionReference(ask.Text)
	if code != "" && params.OwnerAction == nil {
		found, err := resolveCodes(q, []string{code})
		if err != nil {
			return db.Question{}, err
		}
		if ref, ok := found[code]; ok {
			params.QuestionID = &ref.Id
		} else {
			return db.Question{}, fail(409, "Referenced question is unavailable in this task and launch scope")
		}
	} else if matchText {
		params.QuestionText, params.QuestionOptions = &ask.Text, ask.Options
	}
	row, err := q.db().TaskReusableDecision(q.ctx(), params)
	if errors.Is(err, pgx.ErrNoRows) {
		if params.QuestionID != nil {
			return db.Question{}, fail(409, "Referenced question is unavailable in this task and launch scope")
		}
		err = nil
	}
	return row, err
}

func questionOptions(options []string) ([]byte, error) {
	if len(options) == 0 {
		return nil, nil
	}
	if len(unique(options)) != len(options) || slices.ContainsFunc(options, func(option string) bool {
		return strings.TrimSpace(option) == ""
	}) {
		return nil, fail(400, "Set options to distinct, nonblank answer values")
	}
	return jsonBytes(options), nil
}

const blockerPMUnavailable = "No unambiguous project PM bot. Record the prerequisite through task recovery."

func configureTaskBlocker(q *Request, blocker string, ask *questionAsk) (string, error) {
	if err := q.db().TaskLifecycleLock(q.ctx(), ask.TaskID); err != nil {
		return "", err
	}
	task, err := taskLoad(q, ask.TaskID)
	if err != nil {
		return "", err
	}
	if deref(task.ProjectID) != ask.ProjectID || !openTask[string(task.State)] {
		return "", fail(409, "The blocker requires an open task in this project")
	}
	data := questionData{Blocker: blocker}
	var holder string
	switch data.Blocker {
	case "technical", "product": // askQuestionAs finds the bot; without one the coordinator answers
	case "authority", "access":
		holder = ownerEmail(q)
	default:
		return "", fail(400, "Use technical, product, authority or access for blocker")
	}
	ask.Data = jsonBytes(data)
	return holder, nil
}

// actingQuestionKinds are the kinds whose answer is applied by a handler (answerQuestion and its task, stall,
// acceptance, rating and secret branches). A question whose answer does nothing is refused (T-FLT-1224).
var actingQuestionKinds = []string{"operator_decision", "agent_question", "acceptance", "rating", "secret"}

// inertQuestionData: data keys no answer handler acts on by themselves. A notice ("notice", the holder notice retired
// by T-FLT-1224) or a launch flag alone gives the answer nothing to change. A product choice ("productChoice",
// "samePicturesAs") acts only through its task or its asking run (wakeTask, wakeQuestionReply), which
// checkQuestionAnswerActs admits before it reads the data.
var inertQuestionData = []string{"notice", "taskLaunch", "productChoice", "samePicturesAs"}

// checkQuestionAnswerActs refuses a question whose answer would change no work. Acceptance, rating and secret
// questions have their own handlers. A decision or agent question acts through its task (wakeTask, settleTask),
// its asking session (wakeQuestionReply), an owner action in its options, or a typed action in its data (Problem,
// stall, approval, delivery, design, triage, budget, Lab and the other answer handlers).
func checkQuestionAnswerActs(a questionAsk) error {
	if !slices.Contains(actingQuestionKinds, a.Kind) {
		return fail(400, "A question kind needs an answer handler that acts: "+a.Kind)
	}
	if a.Kind != "operator_decision" && a.Kind != "agent_question" {
		return nil
	}
	if a.TaskID != "" || ownerActionOf(a.Options) != nil {
		return nil
	}
	if eid := deref(a.ExecutionID); eid != "" && deref(a.SessionID) != "" && deref(a.AskedBy) == "execution:"+eid {
		return nil // questionAskerSession: the answer wakes the asking session
	}
	var data map[string]json.RawMessage
	if len(a.Data) > 0 && json.Unmarshal(a.Data, &data) != nil {
		return nil // not an object: a typed handler reads it
	}
	for key, value := range data {
		if !slices.Contains(inertQuestionData, key) && !isNull(value) {
			return nil
		}
	}
	return fail(400, "A question needs an answer that changes work: give it a task or ask it from a run. A choice acts only through its task or asking run.")
}

// askQuestionAs asks a; a task's question (but an acceptance) settles its task.
func askQuestionAs(q *Request, a questionAsk) (string, error) {
	if a.TaskID == "" && deref(a.ExecutionID) != "" {
		e, err := q.db().TaskExecutionLink(q.ctx(), *a.ExecutionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if err == nil {
			a.TaskID = deref(e.TaskID)
			if a.ProjectID == "" {
				a.ProjectID = deref(e.ProjectID)
			}
		}
	}
	if err := checkQuestionAnswerActs(a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Text) == "" {
		return "", refuseEmptyQuestion(q, a.Kind, a.TaskID, a.ProjectID, deref(a.AskedBy))
	}
	if a.ID == "" {
		a.ID = newID()
	}
	if a.Data == nil {
		a.Data = []byte("{}")
	}
	if a.TaskLaunch {
		data, err := recordMap(a.Data)
		if err != nil {
			return "", err
		}
		data["taskLaunch"] = jsonBytes(true)
		a.Data = jsonBytes(data)
	}
	var at pgtype.Timestamptz
	if a.AskedAt != nil {
		at = pgtype.Timestamptz{Time: *a.AskedAt, Valid: true}
	}
	if err := q.db().TaskQuestionInsert(q.ctx(), db.TaskQuestionInsertParams{ID: a.ID, Kind: db.QuestionKind(a.Kind), ProjectID: strPtr(a.ProjectID), TaskID: strPtr(a.TaskID),
		ExecutionID: a.ExecutionID, SessionID: a.SessionID, Text: a.Text, Options: a.Options, AskedBy: a.AskedBy, AskedAt: at, RequestID: a.RequestID, Data: a.Data, AddressedTo: a.AddressedTo}); err != nil {
		return "", err
	}
	if a.TaskID != "" {
		if err := q.db().AddressQuestionToBot(q.ctx(), db.AddressQuestionToBotParams{ID: a.ID, TaskID: a.TaskID, PmProfile: projectPMProfile(q, a.ProjectID)}); err != nil {
			return "", err
		}
	}
	if a.TaskID != "" && a.Kind != "acceptance" {
		if _, err := settleTask(q, a.TaskID, ""); err != nil {
			return "", err
		}
	}
	return a.ID, nil
}

// refuseEmptyQuestion is the one refusal of a question with no text: an error log, and a Problem raised once this transaction rolls back.
func refuseEmptyQuestion(q *Request, kind, task, project, askedBy string) error {
	slog.Error("question refused: empty text", "kind", kind, "task", task, "project", project, "askedBy", askedBy)
	app := q.app
	afterRollback(q, func() { recordEmptyQuestionRefusal(app, kind, task, project) })
	return fail(400, "A question needs text")
}

func recordEmptyQuestionRefusal(app *App, kind, task, project string) {
	if app == nil {
		return
	}
	err := app.store.Write(context.Background(), nil, []string{GLOBAL}, func(q *Request) error {
		return problemRaise(q, "empty-question", Problem{
			Cause: "problem:empty-question:" + firstString(project, "system") + ":" + kind, Rule: "empty-question", ProjectID: project, RefreshText: true,
			Text: fmt.Sprintf("Fleet refused to create a %s question with empty text (task %s).", kind, firstString(task, "none")),
		})
	})
	if err != nil {
		slog.Error("empty question problem not recorded", "err", err)
	}
}

func projectPMProfile(q *Request, project string) string {
	return firstString(presetSettingsOf(projectSettingsOf(q, project)).Roles["pm"], "pm")
}

func designStageExecution(run db.TaskAcceptanceExecutionRow) bool {
	return run.Kind == db.ExecutionKindAgentRun && fleetDesigner(deref(run.ProjectID), run.ProfileID)
}

func idleExecutionNeedsDecision(latest db.TaskAcceptanceExecutionRow) bool {
	return deref(latest.Problem) == "unknown:abandoned" || latest.Observation == db.ObservationConfirmed &&
		(latest.State == db.ExecutionStateFailed || latest.State == db.ExecutionStateCancelled && latest.AutomaticStop != "superseded" ||
			latest.State == db.ExecutionStateSucceeded && latest.Outcome == "failed")
}

func withdrawUnsupportedAcceptanceOffers(q *Request, taskID string) error {
	offers, err := q.db().TaskUnsupportedAcceptanceOffers(q.ctx(), &taskID)
	if err != nil {
		return err
	}
	for _, offer := range offers {
		if err := withdrawLifecycleDecision(q, offer.ID, offer.ProjectID, offer.Reason); err != nil {
			return err
		}
	}
	return nil
}

// settleIdleTask reconciles offers and generated decisions against the task's current evidence.
// Only eligible results and observed failures that need an operator can create an inbox item.
func settleIdleTask(q *Request, id string) (bool, error) {
	task, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	if err := withdrawUnsupportedAcceptanceOffers(q, id); err != nil {
		return false, err
	}
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &id)
	if err != nil {
		return false, err
	}
	// A run that never started does not hide a finished one from acceptance. Every other decision here keeps it.
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id, Acceptance: true})
	if err == nil && (latest.State != db.ExecutionStateSucceeded || latest.Observation != db.ObservationConfirmed) {
		latest, err = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	var bindingFailure bool
	var proof db.TaskDeliveryResult
	if !pending && isNativeBindingPreparationFailure(latest) {
		proof, err = q.db().TaskDeliveryProof(q.ctx(), id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		bindingFailure, err = withdrawDeliveredBindingFailureCard(q, task, latest, proof)
		if err != nil {
			return false, err
		}
	}
	if offer, ok := deliveredTaskResultOf(task); ok && deref(task.WaitReason) == deliveredResult &&
		(offer.ExecutionID == latest.ID || offer.EarlierResult) {
		return false, nil
	}
	if err := rerouteTechnicalTaskQuestions(q, task); err != nil {
		return false, err
	}
	open, err := q.db().TaskOpenAcceptances(q.ctx(), &id)
	if err != nil {
		return false, err
	}
	var superseded []string
	for _, question := range open {
		var data questionData
		if len(question.Data) > 0 {
			if err := json.Unmarshal(question.Data, &data); err != nil {
				superseded = append(superseded, question.ID)
				continue
			}
		}
		if data.EarlierResult && !pending {
			if err := withdrawEarlierDeliveryConflict(q, id); err != nil {
				return false, err
			}
		}
		selected, err := eligibleOfferedTaskResult(q, id, question.ID, data, pending, deref(question.AskedBy))
		var conflict *HTTPError
		if err != nil && (!errors.As(err, &conflict) || conflict.Code != 409) {
			return false, err
		}
		if errors.Is(err, errUnconfiguredObservation) && deref(question.AskedBy) == deliveryActor {
			if err := withdrawLifecycleDecision(q, question.ID, task.ProjectID, awaitingObservationPolicy); err != nil {
				return false, err
			}
			continue
		}
		if errors.Is(err, errRetainedResultReconciliation) &&
			!data.EarlierResult && len(data.ArtifactIds) == 0 && selected.id == deref(question.ExecutionID) {
			// Existing empty cards stay visible. The answer path rechecks eligibility.
			continue
		}
		if err != nil || selected.id != deref(question.ExecutionID) || !selected.matches(data.ArtifactIds) {
			superseded = append(superseded, question.ID)
		}
	}
	if err := questionsWithdraw(q, superseded); err != nil {
		return false, err
	}
	needsDecision := idleExecutionNeedsDecision(latest)
	if pending || !needsDecision {
		if err := withdrawSettledIdleDecision(q, id, pending); err != nil {
			return false, err
		}
	}
	state, err := settleTask(q, id, "")
	if err != nil || pending {
		return false, err
	}
	if reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &id, SessionID: latest.SessionID}); err != nil || reply {
		return false, err
	}
	if retired, err := designRetiredSession(q, task, deref(latest.SessionID)); retired || err != nil {
		return false, err
	}
	if bindingFailure {
		return false, reportDeliveredBindingFailure(q, task, latest, proof)
	}
	if !needsDecision && (latest.State != db.ExecutionStateSucceeded || latest.Observation != db.ObservationConfirmed || designStageExecution(latest)) {
		return false, nil
	}
	if !needsDecision && deliveryPolicyForProject(q, deref(task.ProjectID)).autoAccept {
		awaitsDelivery, err := taskAwaitsDelivery(q, task)
		if err != nil {
			return false, err
		}
		if awaitsDelivery {
			if bypass, err := noChangeAwaitsNoProof(q, task, nil); err != nil || !bypass {
				return false, err
			}
		}
	}
	if !needsDecision && (state == "in_progress" || state == "waiting") {
		open = slices.DeleteFunc(open, func(offer db.TaskOpenAcceptancesRow) bool {
			return slices.Contains(superseded, offer.ID)
		})
		accepted, err := autoAcceptNonPRBotResult(q, task, latest, open)
		if accepted || err != nil {
			return accepted, err
		}
	}
	t, err := q.db().TaskIdle(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !needsDecision {
		_, err = requestAcceptance(q, acceptTask{ID: t.ID, Title: t.Title, ProjectID: t.ProjectID}, nil, nil, "fleet")
		var ineligible *HTTPError
		if errors.As(err, &ineligible) && ineligible.Code == 409 {
			if err := recordAcceptanceRefusalAudit(q, task, latest.ID, ineligible.Msg); err != nil {
				return false, err
			}
			if errors.Is(err, errRetainedResultReconciliation) {
				return true, taskRecoveryProblem(q, task, latest.ID, deref(latest.SessionID), ineligible.Msg, "result")
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, errors.Join(closeTaskRecoveryKind(q, id, "result"), closeTaskRecoveryKind(q, id, recoveryContinuationBlocked), closeTaskRecoveryKind(q, id, "missing_result"))
	}
	if installed, err := installedDeliverySupersedesStall(q, task.ID, latest.ID); err != nil || installed {
		return false, err
	}
	// The delivery reducer owns the retry and final Problem for its verification turns.
	if owned, err := q.db().TaskDeliveryVerificationOwnsExecution(q.ctx(), latest.ID); err != nil || owned {
		return false, err
	}
	if latest.AutomaticStop == "deadline" {
		recovery, err := taskRecovery(q, id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if deref(recovery.ExecutionID) == latest.ID {
			// The durable task wake can lock and validate the session before offering a retry.
			return false, wakeTask(q, id)
		}
	}
	reason, cause := "The last run of "+t.Title+" "+t.Latest, "run_failed"
	switch {
	case deref(latest.Problem) == "unknown:abandoned":
		// Keep the specific evidence recorded by host-loss settlement for duty.
		p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(id, "abandoned"))
		if err == nil && jsonPathString(p.Data, "executionId") == latest.ID {
			return true, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		reason, cause = "The last run was abandoned. Its outcome is unknown", "abandoned"
	case latest.AutomaticStop == "deadline":
		reason, cause = "Fleet stopped the automatic turn after its recovery deadline", "missing_result"
	case latest.Outcome == "failed":
		reason, cause = "The worker reported that the task is incomplete", "worker_incomplete"
	}
	if (cause == "run_failed" || cause == "worker_incomplete") && latest.Kind == db.ExecutionKindAgentRun &&
		latest.Observation == db.ObservationConfirmed {
		return true, recordTaskStallSignal(q, task.ID, time.Now(), false)
	}
	return true, taskRecoveryProblem(q, task, t.LatestID, deref(t.LatestSession), reason, cause)
}

type acceptanceRefusalAudit struct {
	ExecutionID string `json:"executionId"`
	Reason      string `json:"reason"`
}

func recordAcceptanceRefusalAudit(q *Request, task db.Task, executionID, reason string) error {
	if executionID == "" || reason == "" {
		return nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), task.ID); err != nil {
		return err
	}
	recorded, err := q.db().TaskAcceptanceRefusalAudited(q.ctx(), db.TaskAcceptanceRefusalAuditedParams{
		TaskID:      task.ID,
		ExecutionID: executionID,
	})
	if err != nil || recorded {
		return err
	}
	return audit(q, "task:"+task.ID, "acceptance_refused", nil, acceptanceRefusalAudit{
		ExecutionID: executionID,
		Reason:      reason,
	}, auditExtra{ProjectID: task.ProjectID, Reason: reason})
}

// Startup task settlement runs in the background so it cannot delay serving health requests.
func init() {
	onStart(func(ctx context.Context, a *App) {
		untilDone(ctx, "startup task settlement", time.Minute, func(ctx context.Context) error {
			return settleStartupTasks(ctx, a)
		})
	})
}

// Each candidate gets its own transaction so a failure cannot roll back other settlements.
// A failed candidate read retries the pass. Snapshot replay and individual writes are best effort.
func settleStartupTasks(ctx context.Context, a *App) (passErr error) {
	ctx, pass := obs.Start(ctx, "pass.startup-task-settlement", obs.KindPass)
	defer func() { pass.End(passErr) }()
	pass.Set("fleet.startup_settlement.version", version)
	if err := a.store.Write(ctx, nil, []string{GLOBAL}, restoreMissedTaskDeliveries); err != nil {
		pass.Fail(obs.Classify(err))
		log.Printf("startup task settlement: replay delivery snapshot: %v", err)
	}
	var ids []string
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ids, err = q.db().TaskStartupSettlementIDs(q.ctx())
		return err
	}); err != nil {
		return fmt.Errorf("read candidates: %w", err)
	}
	pass.Set("fleet.startup_settlement.candidates", strconv.Itoa(len(ids)))
	n := 0
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		taskCtx, span := obs.Start(ctx, "startup-task-settlement.task", obs.KindInternal)
		span.Set("fleet.task_id", id)
		started := time.Now()
		asked := false
		var idle, retained, blocked time.Duration
		err := a.store.Write(taskCtx, nil, []string{GLOBAL}, func(q *Request) error {
			stage := time.Now()
			var err error
			asked, err = settleIdleTask(q, id)
			idle += time.Since(stage)
			if err != nil {
				return err
			}
			stage = time.Now()
			retainedErr := wakeRetainedTaskDelivery(q, id)
			retained += time.Since(stage)
			stage = time.Now()
			blockedErr := wakeBlockedContinuation(q, id)
			blocked += time.Since(stage)
			return errors.Join(retainedErr, blockedErr)
		})
		total := time.Since(started)
		timings := []slog.Attr{slog.Int64("total_ns", total.Nanoseconds())}
		if idle > 0 {
			timings = append(timings, slog.Int64("settle_idle_task_ns", idle.Nanoseconds()))
		}
		if retained > 0 {
			timings = append(timings, slog.Int64("wake_retained_task_delivery_ns", retained.Nanoseconds()),
				slog.Int64("wake_blocked_continuation_ns", blocked.Nanoseconds()))
		}
		for _, timing := range timings {
			span.Set("fleet.startup_settlement."+timing.Key, timing.Value.String())
		}
		span.End(err)
		slog.LogAttrs(taskCtx, slog.LevelInfo, "startup task settlement timing", append(timings, slog.String("task_id", id))...)
		if err != nil {
			pass.Fail(obs.Classify(err))
			log.Printf("startup task settlement: task %s: %v", id, err)
		} else if asked {
			n++
		}
	}
	if n > 0 {
		log.Printf("startup task settlement: %d tasks settled", n)
	}
	return ctx.Err()
}

const idleFail, idleAccept, idleRetryResult = "fail task", "accept earlier result", "retry result"
const idleOfferRetainedResult = "offer retained result"

// withdrawIdleDecision: a new run of the task answers settleIdleTask's decision by itself.
func withdrawIdleDecision(q *Request, id string) error {
	idle, err := q.db().TaskIdleDecisions(q.ctx(), &id)
	if err != nil {
		return err
	}
	return questionsWithdraw(q, idle)
}

func withdrawSettledIdleDecision(q *Request, id string, pending bool) error {
	if pending {
		return withdrawIdleDecision(q, id)
	}
	ids, err := q.db().TaskFailureDecisions(q.ctx(), &id)
	if err != nil {
		return err
	}
	return questionsWithdraw(q, ids)
}

type taskAcceptanceResult struct {
	id               string
	artifacts        []string
	required         []string
	liveEvidence     []Artifact
	delivery         *deliveryMergedPR
	requireHuman     bool
	remainderThrough string
	carriedNote      string
}

const retainedResultReconciliation = "The selected execution has no required original. Reconcile the earlier required file on this task before offering acceptance."

var (
	errRetainedResultReconciliation = fail(409, retainedResultReconciliation)
	errMissingSuccessfulWorkReport  = deliveryRefusal("missing_worker_report", "The agent process finished without a successful work report")
)

func acceptanceExecution(q *Request, taskID string, earlier bool, latest *db.TaskAcceptanceExecutionRow) (db.TaskAcceptanceExecutionRow, error) {
	if !earlier && latest != nil {
		return *latest, nil
	}
	if earlier {
		if row, err, ok := q.waitingBatch.earlierExec(taskID); ok {
			return row, err
		}
	} else if row, err, ok := q.waitingBatch.latestExec(taskID); ok && (err != nil || !row.NeverStarted) {
		// With no primary run, or a latest run that started, acceptance
		// ordering cannot change the result of the page's primary-run read.
		return row, err
	}
	return q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID, Earlier: earlier, Acceptance: true})
}

func taskHasLinkedExecution(q *Request, taskID string) (bool, error) {
	if b := q.waitingBatch; b != nil && b.eligibleTasks[taskID] {
		return b.linkedExecution[taskID], nil
	}
	ids, err := q.db().TasksWithLinkedExecution(q.ctx(), []string{taskID})
	return len(ids) != 0, err
}

// acceptanceResult is shared by automatic and direct requests, stale-question settlement and answers.
// When requireReport is true (automatic Fleet offers), an agent_run requires a successful work report;
// explicit operator/agent requests still require confirmed success, no pending work, stored required artifacts,
// and no failed work report.
func acceptanceResult(q *Request, taskID string, earlier, pending, requireReport bool) (taskAcceptanceResult, error) {
	return acceptanceResultWithLatest(q, taskID, earlier, pending, requireReport, nil)
}

func acceptanceResultWithLatest(q *Request, taskID string, earlier, pending, requireReport bool, latest *db.TaskAcceptanceExecutionRow) (taskAcceptanceResult, error) {
	var result taskAcceptanceResult
	if pending {
		return result, fail(409, "Task work or a queued continuation is still pending")
	}
	task, err := taskLoad(q, taskID)
	if err != nil {
		return result, err
	}
	visual := needsDesignSelection(task) || minorUITask(task)
	e, err := acceptanceExecution(q, taskID, earlier, latest)
	if errors.Is(err, pgx.ErrNoRows) {
		if visual {
			return result, fail(409, "The visual task awaits a successful implementation execution")
		}
		if earlier {
			return result, fail(409, "No successful earlier work result is available")
		}
		// Results may be supplied without a Fleet execution; required task artifacts still apply.
		linked, err := taskHasLinkedExecution(q, taskID)
		if err != nil {
			return result, err
		}
		if linked {
			return result, fail(409, "No primary task result is available")
		}
		var stored []db.TaskStoredArtifactNamesRow
		if b := q.waitingBatch; b != nil && b.eligibleTasks[taskID] {
			stored = b.taskOnlyOriginals[taskID]
		} else {
			stored, err = q.db().TaskStoredArtifactNames(q.ctx(), &taskID)
			if err != nil {
				return result, err
			}
		}
		for _, row := range stored {
			result.artifacts = append(result.artifacts, row.ID)
		}
		for _, p := range taskArtifactPatterns(task.CompletionRequirements) {
			g := glob(p)
			matched := false
			for _, row := range stored {
				if g.MatchString(row.Name) {
					matched = true
					if !slices.Contains(result.required, row.ID) {
						result.required = append(result.required, row.ID)
					}
				}
			}
			if !matched {
				return taskAcceptanceResult{}, fail(409, "Required artifacts are unavailable for this execution")
			}
		}
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if !earlier && !visual && e.Kind == db.ExecutionKindAgentRun {
		delivered, ok, err := sessionDeliveredResult(q, task, e.ID)
		if err != nil {
			return result, err
		}
		if ok {
			e = delivered
		}
	}
	result, err = acceptanceExecutionResult(q, task, e, requireReport, "")
	if err != nil || e.Kind != db.ExecutionKindAgentRun || visual || len(result.required) != 0 {
		return result, err
	}
	if err := carryEarlierRequiredOriginals(q, taskID, e.ID, &result); err != nil {
		return result, err
	}
	return result, nil
}

func taskHasEarlierRequiredOriginal(q *Request, taskID, executionID string) (bool, error) {
	rows, err := q.db().TaskEarlierRequiredOriginals(q.ctx(), db.TaskEarlierRequiredOriginalsParams{
		TaskID: &taskID, ExecutionID: executionID,
	})
	return slices.ContainsFunc(rows, func(r db.TaskEarlierRequiredOriginalsRow) bool { return !r.Purged }), err
}

func carryEarlierRequiredOriginals(q *Request, taskID, executionID string, result *taskAcceptanceResult) error {
	rows, err := q.db().TaskEarlierRequiredOriginals(q.ctx(), db.TaskEarlierRequiredOriginalsParams{
		TaskID: &taskID, ExecutionID: executionID,
	})
	if err != nil || len(rows) == 0 {
		return err
	}
	for _, row := range rows {
		if !row.Purged && !row.SameSession {
			return errRetainedResultReconciliation
		}
	}
	rejected, err := q.db().TaskDeliveryRejections(q.ctx(), taskID)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var carried []db.TaskEarlierRequiredOriginalsRow
	for _, row := range rows {
		if seen[row.Name] {
			continue
		}
		seen[row.Name] = true
		if row.ReplacedByCurrent {
			continue
		}
		if row.Purged || slices.ContainsFunc(rejected, func(r db.TaskDeliveryRejectionsRow) bool { return r.ExecutionID == row.ExecutionID }) {
			return errRetainedResultReconciliation
		}
		carried = append(carried, row)
		if !slices.Contains(result.artifacts, row.ID) {
			result.artifacts = append(result.artifacts, row.ID)
		}
		if !slices.Contains(result.required, row.ID) {
			result.required = append(result.required, row.ID)
		}
	}
	result.carriedNote = carriedOriginalsNote(carried)
	return nil
}

func carriedOriginalsNote(carried []db.TaskEarlierRequiredOriginalsRow) string {
	if len(carried) == 0 {
		return ""
	}
	parts := make([]string, 0, len(carried))
	for _, r := range carried {
		parts = append(parts, r.Name+" from "+r.ExecutionCode)
	}
	return "carried earlier required originals: " + strings.Join(parts, ", ")
}

// sessionDeliveredResult: the run whose result stands after acknowledge-only
// follow-ups in its conversation (TaskSessionDeliveredRun). Only for a task
// that awaits no delivery: a PR, branch, landing or publication can carry
// later changes that the stored report does not describe.
func sessionDeliveredResult(q *Request, task db.Task, latestID string) (db.TaskAcceptanceExecutionRow, bool, error) {
	var none db.TaskAcceptanceExecutionRow
	id, err := sessionDeliveredRun(q, task, latestID)
	if err != nil || id == "" {
		return none, false, err
	}
	run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &task.ID, ExecutionID: &id})
	return run, err == nil, err
}

// sessionDeliveredRun: the id of the run whose result an acknowledge-only run
// keeps (TaskSessionDeliveredRun), or "". One rule for qualification, the
// per-run artifact check and acceptance: never for a task that awaits delivery.
func sessionDeliveredRun(q *Request, task db.Task, executionID string) (string, error) {
	if awaits, err := taskAwaitsDelivery(q, task); err != nil || awaits {
		return "", err
	}
	id, err := q.db().TaskSessionDeliveredRun(q.ctx(), db.TaskSessionDeliveredRunParams{TaskID: &task.ID, ExecutionID: executionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func acceptanceExecutionResult(q *Request, task db.Task, e db.TaskAcceptanceExecutionRow, requireReport bool, head string, liveEvidence ...Artifact) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	if e.Outcome == "failed" {
		return none, deliveryRefusal("latest_turn_failed", "The worker reported that the task is incomplete")
	}
	if e.State != db.ExecutionStateSucceeded || e.Observation != db.ObservationConfirmed {
		return none, fail(409, "Latest work has no confirmed successful result")
	}
	if designStageExecution(e) {
		return none, fail(409, "Design-stage work awaits implementation")
	}
	if requireReport && e.Kind == db.ExecutionKindAgentRun && e.Outcome != "succeeded" {
		return none, errMissingSuccessfulWorkReport
	}
	return acceptanceExecutionArtifacts(q, task, e, head, liveEvidence...)
}

func acceptanceExecutionArtifacts(q *Request, task db.Task, e db.TaskAcceptanceExecutionRow, head string, liveEvidence ...Artifact) (taskAcceptanceResult, error) {
	var result taskAcceptanceResult
	var evidence []string
	if needsDesignSelection(task) || minorUITask(task) {
		var err error
		evidence, err = visualResultEvidence(q, task, e, head)
		if err != nil {
			return result, err
		}
		result.required = slices.Clone(evidence)
	}
	var canonical []Artifact
	if e.Kind == db.ExecutionKindPipelineRun {
		row, err := q.db().TaskPipelineResultArtifact(q.ctx(), e.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return result, fail(409, "The pipeline has no verified final result artifact")
		}
		if err != nil {
			return result, err
		}
		canonical = append(canonical, artifactOf(row.Artifact))
		result.artifacts = append(result.artifacts, firstString(deref(row.Artifact.LegacyID), row.Artifact.ID))
	}
	canonical = append(canonical, liveEvidence...)
	requirements, err := artifactRequirement(withTx(q), q.app, e.ID, nil, canonical...)
	if err != nil {
		return result, err
	}
	if len(requirements.Missing)+len(requirements.Failed)+len(requirements.Pending) > 0 {
		return result, fail(409, "Required artifacts are unavailable for this execution")
	}
	if requirements.requiredRefused {
		return result, fail(409, "A required implementation artifact could not be stored")
	}
	result.id = e.ID
	result.liveEvidence = liveEvidence
	result.required = append(result.required, requirements.storedRequired...)
	for _, id := range result.artifacts {
		if !slices.Contains(result.required, id) {
			result.required = append(result.required, id)
		}
	}
	originals, err := q.db().TaskAcceptanceArtifacts(q.ctx(), db.TaskAcceptanceArtifactsParams{TaskID: &task.ID, ExecutionID: &result.id})
	result.artifacts = append(result.artifacts, originals...)
	// The minor UI evidence that another turn of the conversation stored belongs to the result too.
	for _, id := range evidence {
		if !slices.Contains(result.artifacts, id) {
			result.artifacts = append(result.artifacts, id)
		}
	}
	for _, artifact := range liveEvidence {
		if artifact.State != "stored" {
			return taskAcceptanceResult{}, fail(409, "Required live-check originals are unavailable")
		}
		result.artifacts = append(result.artifacts, firstString(deref(artifact.LegacyID), artifact.ID))
	}
	if err == nil && !result.matches(result.artifacts) {
		return taskAcceptanceResult{}, fail(409, "Required artifacts are unavailable for this execution")
	}
	return result, err
}

func (r taskAcceptanceResult) matches(selected []string) bool {
	for _, id := range selected {
		if !slices.Contains(r.artifacts, id) {
			return false
		}
	}
	for _, id := range r.required {
		if !slices.Contains(selected, id) {
			return false
		}
	}
	return true
}

// acceptTask: the task an acceptance is asked for; EarlierResult selects its latest successful run over its latest.
type acceptTask struct {
	ID, Title               string
	ProjectID               *string
	EarlierResult           bool
	ReconcileMergeOriginals bool
	AutoAccept              bool
	FailedCheckExecutionID  string
	FailedCheckSummary      string
}

// requestAcceptance asks the task's acceptance question with the given artifacts (default: its stored originals). An open
// acceptance question matching the exact execution and artifacts is reused and updated; obsolete ones are withdrawn.
func requestAcceptance(q *Request, t acceptTask, artifactIDs []string, text *string, askedBy string) (string, error) {
	return requestAcceptanceWithDelivery(q, t, artifactIDs, text, askedBy, nil)
}

func requestAcceptanceWithDelivery(q *Request, t acceptTask, artifactIDs []string, text *string, askedBy string, delivery *deliveryMergedPR) (string, error) {
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
	if err != nil {
		return "", err
	}
	resultDelivery := delivery
	if t.AutoAccept {
		// An explicit offer selects its own result. Verified delivery is a gate and provenance for that result.
		resultDelivery = nil
	}
	var selected taskAcceptanceResult
	if t.FailedCheckExecutionID != "" && delivery != nil {
		row, err := taskLoad(q, t.ID)
		if err != nil {
			return "", err
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &row.ID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if latest.ID != t.FailedCheckExecutionID {
			return "", fail(409, "The installed delivery is not eligible for an operator offer")
		}
		var ok bool
		selected, ok, err = installedDeliveryFailedCheckResult(q, row, latest, pending, delivery)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fail(409, "The installed delivery is not eligible for an operator offer")
		}
	} else if t.EarlierResult && resultDelivery != nil && askedBy == deliveryActor {
		data := questionData{EarlierResult: true, Delivery: resultDelivery}
		selected, err = eligibleOfferedTaskResult(q, t.ID, "", data, pending, askedBy)
	} else {
		selected, err = eligibleTaskResult(q, t.ID, t.EarlierResult, pending, askedBy == "fleet", resultDelivery)
	}
	reconciled := false
	if t.ReconcileMergeOriginals && (errors.Is(err, errRetainedResultReconciliation) ||
		err == nil && !selected.matches(artifactIDs)) {
		row, readErr := taskLoad(q, t.ID)
		if readErr != nil {
			return "", readErr
		}
		merged, reconcileErr := mergeOriginalsResult(q, row, artifactIDs, pending, nil, nil)
		if reconcileErr != nil {
			return "", reconcileErr
		}
		if merged.id != "" {
			selected, err = merged, nil
			reconciled, t.EarlierResult = true, true
		}
	}

	if err != nil {
		return "", err
	}
	if selected.delivery != nil {
		delivery = selected.delivery
	}
	ids := append([]string{}, selected.artifacts...)
	if artifactIDs != nil {
		if !selected.matches(artifactIDs) {
			return "", fail(409, "Acceptance must select stored originals and include all required artifacts")
		}
		ids = append([]string{}, artifactIDs...)
	}
	row, err := taskLoad(q, t.ID)
	if err != nil {
		return "", err
	}
	var noChange, judge bool
	if selected.id != "" {
		if noChange, judge, err = noChangeResult(q, row, selected.id); err != nil {
			return "", err
		}
	}
	body := t.Title
	if selected.id != "" && text == nil {
		summary, err := q.db().TaskResultReportSummary(q.ctx(), db.TaskResultReportSummaryParams{
			ExecutionID: selected.id, TaskID: &t.ID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		body = firstString(summary, body)
		if judge {
			note := "This run changed nothing."
			if check, err := taskLiveCheck(row); err != nil || check != "" {
				note += " The live check did not run."
			}
			body = note + " The worker reported: " + body
		}
	}
	if text != nil {
		if t.FailedCheckExecutionID != "" {
			body = *text
		} else {
			body = string([]rune(*text)[:min(len([]rune(*text)), 2000)])
		}
	}
	if err := withdrawUnsupportedAcceptanceOffers(q, t.ID); err != nil {
		return "", err
	}
	open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return "", err
	}
	data := struct {
		MergeOriginals         bool              `json:"mergeOriginals,omitempty"`
		ArtifactIds            []string          `json:"artifactIds"`
		EarlierResult          bool              `json:"earlierResult,omitempty"`
		Delivery               *deliveryMergedPR `json:"delivery,omitempty"`
		FailedCheckExecutionID string            `json:"failedCheckExecutionId,omitempty"`
		FailedCheckSummary     string            `json:"failedCheckSummary,omitempty"`
	}{MergeOriginals: reconciled, ArtifactIds: ids, EarlierResult: t.EarlierResult, Delivery: delivery, FailedCheckExecutionID: t.FailedCheckExecutionID, FailedCheckSummary: t.FailedCheckSummary}
	ask := questionAsk{Kind: "acceptance", TaskID: t.ID, ProjectID: deref(t.ProjectID), Text: body, Options: jsonBytes([]string{"accepted", "rejected"}),
		AskedBy: &askedBy, ExecutionID: strPtr(selected.id), Data: jsonBytes(data)}
	// A site check without browser-session proof waits for a person instead of an automatic acceptance.
	proofMissing := false
	if t.AutoAccept || askedBy == "fleet" {
		if proofMissing, err = taskSiteProofMissing(q, row, selected.id); err != nil {
			return "", err
		}
	}
	if t.AutoAccept && !selected.requireHuman && !proofMissing && !judge {
		return autoAcceptRequestedResult(q, t, ask, ids, open, "project automatic acceptance", selected.carriedNote)
	}
	if askedBy == "fleet" && delivery == nil && !t.EarlierResult && !selected.requireHuman && !proofMissing && !judge {
		if isEvidenceOnlyResult(row, deliveryPolicyForProject(q, deref(row.ProjectID)), noChange) {
			return autoAcceptRequestedResult(q, t, ask, ids, open, "evidence-only completion", selected.carriedNote)
		}
	}
	if err := retainDeliveredResult(q, t.ID, selected.id, body, askedBy, ask.Data, open); err != nil {
		return "", err
	}
	return t.ID, nil
}

func automaticOfferMaySupersede(raw json.RawMessage) error {
	var data questionData
	if json.Unmarshal(raw, &data) != nil || data.EarlierResult {
		return fail(409, "The outstanding acceptance offer requires an explicit answer")
	}
	return nil
}

func autoAcceptRequestedResult(q *Request, t acceptTask, ask questionAsk, ids []string, open []db.TaskOpenAcceptancesRow, policy, carriedNote string) (string, error) {
	rejected, err := q.db().TaskDeliveryRejections(q.ctx(), t.ID)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(rejected, func(r db.TaskDeliveryRejectionsRow) bool {
		return matchesRejectedResult(r, deref(ask.ExecutionID), ids)
	}) {
		return "", fail(409, "The selected result was previously rejected")
	}
	superseded := make([]string, 0, len(open))
	for _, offer := range open {
		if err := automaticOfferMaySupersede(offer.Data); err != nil {
			return "", err
		}
		superseded = append(superseded, offer.ID)
	}
	if err := questionsWithdraw(q, superseded); err != nil {
		return "", err
	}
	var data questionData
	if err := json.Unmarshal(ask.Data, &data); err != nil {
		return "", err
	}
	row, err := taskLoad(q, t.ID)
	if err != nil {
		return "", err
	}
	if offer, ok := deliveredTaskResultOf(row); ok && offer.RepresentOriginals != nil {
		return "", fail(409, "Decide the re-presented result explicitly using its current result ID")
	}
	basis, err := checkedAcceptanceBasis(q, row, data.Delivery, policy, false)
	if err != nil {
		return "", err
	}
	basis.executionID = deref(ask.ExecutionID)
	basis.addNote(carriedNote)
	if err := acceptTaskResult(q, t.ID, "fleet", ids, basis); err != nil {
		return "", err
	}
	return t.ID, audit(q, "task:"+t.ID, "result_auto_accepted", nil, deref(ask.ExecutionID), auditExtra{ProjectID: t.ProjectID})
}

// questionData: the fields of a question's data the answer path reads.
type questionData struct {
	DesignRepair           *designRepair                    `json:"designRepair,omitempty"`
	HumanOnly              bool                             `json:"humanOnly,omitempty"`
	InstalledGap           string                           `json:"installedGap,omitempty"`
	TaskFailureTriage      *taskFailureTriage               `json:"taskFailureTriage,omitempty"`
	BlockerBot             string                           `json:"blockerBot,omitempty"`
	BlockerDelivery        map[string]string                `json:"blockerDelivery,omitempty"`
	UnansweredExecution    string                           `json:"unansweredExecution,omitempty"`
	Blocker                string                           `json:"blocker,omitempty"`
	Need                   string                           `json:"need,omitempty"` // what only the owner can give (classify_question)
	SiteAccessKeys         []string                         `json:"siteAccessKeys,omitempty"`
	MergeOriginals         bool                             `json:"mergeOriginals,omitempty"`
	RepresentOriginals     *contract.TaskRepresentOriginals `json:"representOriginals,omitempty"`
	RepresentedFiles       []representedOriginalRead        `json:"representedFiles,omitempty"`
	EarlierResult          bool                             `json:"earlierResult"`
	Idle                   bool                             `json:"idle"`
	StallEscalation        bool                             `json:"stallEscalation,omitempty"`
	TaskRecovery           string                           `json:"taskRecovery,omitempty"`
	ArtifactIds            []string                         `json:"artifactIds"`
	Delivery               *deliveryMergedPR                `json:"delivery,omitempty"`
	FailedCheckExecutionID string                           `json:"failedCheckExecutionId,omitempty"`
	FailedCheckSummary     string                           `json:"failedCheckSummary,omitempty"`
}

func sameDeliveryRef(a, b *deliveryMergedPR) bool {
	return a.URL == b.URL && a.Repo == b.Repo && a.Number == b.Number && a.HeadSHA == b.HeadSHA && a.MergeSHA == b.MergeSHA && a.Release == b.Release && a.Stage == b.Stage
}

// visualByPerson: the project keeps the acceptance of its visible results to a person (integration.visualAcceptance).
func visualByPerson(q *Request, t db.Task) bool {
	return designImpactOf(t.CompletionRequirements) == "visual" && deliveryPolicyForProject(q, deref(t.ProjectID)).visualByPerson
}

func checkHumanAcceptance(q *Request, t db.Task, by string, requireIndependent bool) error {
	view := acceptancePolicyView(t)
	if (view.human || visualByPerson(q, t)) && (by == deliveryActor || !answersInPerson(q)) {
		return fail(403, "This result requires human acceptance")
	}
	if (requireIndependent || view.visual) && (by == deliveryActor || !mayDecideTask(q, t.ID)) {
		return fail(403, "This result needs a decision of somebody other than the task's own run")
	}
	return nil
}

// answerableOffer checks the current result and authority for both decision display and submission.
func answerableOffer(q *Request, row db.Question, data questionData) (taskAcceptanceResult, error) {
	if err := checkBotOfferedGap(q, data, false); err != nil {
		return taskAcceptanceResult{}, err
	}
	if data.HumanOnly {
		t, err := taskLoad(q, deref(row.TaskID))
		if err != nil {
			return taskAcceptanceResult{}, err
		}
		if data.Delivery == nil || !mayAcceptInstalledGap(q, t, *data.Delivery) {
			return taskAcceptanceResult{}, fail(403, "An independent project operator must decide this offer. Only the Fleet owner, or an agent acting for the owner, can waive minor-UI evidence.")
		}
	}
	pending, err := q.db().TaskHasPendingWork(q.ctx(), row.TaskID)
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	selected, err := eligibleOfferedTaskResult(q, deref(row.TaskID), row.ID, data, pending, deref(row.AskedBy))
	if err == nil && (selected.id != deref(row.ExecutionID) || !selected.matches(data.ArtifactIds)) {
		err = fail(409, "The offer no longer matches the eligible result")
	}
	return selected, err
}

// exactQuestionEligibility observes the current authority and acceptance offer. Submission rechecks both.
func exactQuestionEligibility(q *Request, id string, blocked *[]string) (string, error) {
	row, err := q.db().TaskQuestion(q.ctx(), id)
	if err != nil {
		return "", err
	}
	return questionEligibility(q, row, blocked)
}

// With no blocked-answer output, only action visibility matters. Blocked choices can
// change an eligible decision to rework-only, which remains visible in the daily summary.
func questionEligibility(q *Request, row db.Question, blocked *[]string) (string, error) {
	defer q.questionListTiming.start(questionListEligibility)()
	if row.State != db.QuestionStateOpen {
		return "read-only", nil
	}
	if err := questionAnswerAuthority(q, row); err != nil {
		var denied *HTTPError
		if errors.As(err, &denied) && denied.Code == 403 {
			return "read-only", nil
		}
		return "", err
	}
	stale := staleAgentPreferenceApproval
	if jsonGiven(recOf(row.Data)[fplanAmendmentVersion]) {
		stale = staleQuestionAnswerReason
	}
	if reason, err := stale(q, row); reason != "" || err != nil {
		return "unavailable", err
	}
	data, err := taskBlockerDataOf(row)
	if err != nil {
		return "", err
	}
	decision, authority := deliveryAuthorityOf(row.Data)
	design, err := designRecord(row)
	if err != nil {
		return "", err
	}
	if design != nil {
		err = observeDesignDecision(q, row)
	}
	if err == nil && authority {
		err = checkDeliveryAuthorityAnswer(q, row, decision)
		if err == nil {
			var eligible []string
			eligible, err = projectedDeliveryAuthorityControls(q, row, decision)
			if err == nil {
				if blocked != nil {
					for _, answer := range tgChoices(row.Options) {
						if !slices.Contains(eligible, answer) {
							*blocked = append(*blocked, answer)
						}
					}
				}
				if len(eligible) == 0 {
					return "unavailable", nil
				}
			}
		}
	}
	var denied *HTTPError
	var stall workStallDecision
	if err == nil && lenientDecode(row.Data, &stall) == nil {
		stallRead := q
		if stall.StallEscalation && stall.Escalation == "work-stall" && stall.Key != nil {
			stallRead = withQuestionPublicationRead(q)
		}
		if wait, err := stallQuestionPrerequisite(stallRead, row, stall.ProblemID); err != nil || wait.Reason != "" {
			return "unavailable", err
		}
		options := tgChoices(row.Options)
		if isDeliveryCancelDecision(row, stall) {
			if blocked != nil {
				*blocked = append(*blocked, options...)
			}
			return "unavailable", nil
		}
		if stall.ClosedChange != nil || stall.StallEscalation && stall.Escalation == "work-stall" && stall.Key != nil {
			eligible, err := recoveryQuestionActions(stallRead, row, stall)
			if err != nil {
				return "", err
			}
			actions := stall.Actions
			if blocked != nil {
				for i, answer := range options {
					if i >= len(actions) || !slices.Contains(eligible, actions[i]) {
						*blocked = append(*blocked, answer)
					}
				}
			}
			if len(eligible) == 0 {
				return "unavailable", nil
			}
		}
	}
	if errors.As(err, &denied) && denied.Code < 500 {
		if denied.Code == 403 {
			return "read-only", nil
		}
		return "unavailable", nil
	}
	if err != nil {
		return "", err
	}
	if design != nil && blocked != nil {
		err = checkDesignEvidence(q, row, design, false)
	}
	if row.Kind == db.QuestionKindAcceptance {
		_, err = answerableOffer(q, row, data)
		if acceptanceEvidenceWait(err) != "" {
			return "unavailable", nil
		}
	}
	if errors.Is(err, errRetiredRecoveryOffer) {
		return "unavailable", nil
	}
	if errors.As(err, &denied) && denied.Code < 500 {
		return "rework-only", nil
	}
	if err != nil {
		return "", err
	}
	if blocked == nil {
		return "eligible", nil
	}
	if budget, err := budgetAskOf(recOf(row.Data)["budgetAsk"]); err != nil {
		return "", err
	} else if budget != nil && !fullAccess(q.person) {
		*blocked = append(*blocked, "approve")
	}
	var choiceData productChoiceData
	if json.Unmarshal(row.Data, &choiceData) == nil && choiceData.Choice != nil && len(choiceData.Choice.UnsealedArtifacts) > 0 {
		for _, answer := range choiceData.Choice.Options {
			_, err := planUnsealedChoice(q, &contract.DesignUnsealedSelectRequest{
				TaskId: deref(row.TaskID), ArtifactIds: choiceData.Choice.UnsealedArtifacts[answer],
			}, false)
			if err != nil {
				if !errors.As(err, &denied) || denied.Code >= 500 {
					return "", err
				}
				*blocked = append(*blocked, answer)
			}
		}
		if len(*blocked) == len(choiceData.Choice.Options) {
			return "rework-only", nil
		}
	}
	return "eligible", nil
}

// A failed authority read leaves the question readable and leaves eligibility unknown.
func observeQuestionEligibility(q *Request, id string, blocked *[]string, text *string) (*string, bool) {
	finishRead := q.questionListTiming.start(questionListEligibility)
	row, err := q.db().TaskQuestion(q.ctx(), id)
	finishRead()
	if err != nil {
		slog.Warn("question eligibility unavailable", "question", id, "error", err)
		return ptr("unknown"), false
	}
	return observeRowEligibility(q, row, blocked, text)
}

// observeRowEligibility is observeQuestionEligibility for a question row already read.
func observeRowEligibility(q *Request, row db.Question, blocked *[]string, text *string) (*string, bool) {
	var stall workStallDecision
	_ = lenientDecode(row.Data, &stall)
	authority, delivery := deliveryAuthorityOf(row.Data)
	recovery := delivery || stall.ClosedChange != nil || isDeliveryCancelDecision(row, stall) ||
		stall.StallEscalation && stall.Escalation == "work-stall" && stall.Key != nil
	state, err := questionEligibility(q, row, blocked)
	if err != nil {
		slog.Warn("question eligibility unavailable", "question", row.ID, "error", err)
		state = "unknown"
	}
	if delivery {
		choices := webRecoveryChoices(tgChoices(row.Options), *blocked, optStr(state))
		*text = decisionCardCopy(deliveryAuthorityWebCopy(row.Text, authority.Decision, choices))
	}

	return optStr(state), recovery
}

func webRecoveryChoices(choices, blocked []string, eligibility *string) []string {
	if deref(eligibility) != "eligible" {
		return []string{}
	}
	return slices.DeleteFunc(choices, func(choice string) bool {
		return slices.Contains(blocked, choice)
	})
}

func webRecoveryOptions(raw []byte, blocked []string, eligibility *string) []byte {
	var authority deliveryAuthorityOptions
	if json.Unmarshal(raw, &authority) == nil && authority.DeliveryAuthority {
		authority.Choices = webRecoveryChoices(authority.Choices, blocked, eligibility)
		return jsonBytes(authority)
	}
	return jsonBytes(webRecoveryChoices(tgChoices(raw), blocked, eligibility))
}

// resolveQuestionForAnswer loads question id for answering. If id was withdrawn and another
// open question exists for the same cause (or the same Problem for legacy rows without cause),
// it may redirect to the current open question. A review replan choice and an owner card's action belong to the exact card.
func resolveQuestionForAnswer(q *Request, id string) (db.Question, error) {
	return resolveQuestionAnswerTarget(q, id, false)
}

func resolveQuestionAnswerTarget(q *Request, id string, followReceipt bool) (db.Question, error) {
	cur, err := q.db().TaskQuestionForAnswer(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Question{}, errNotFound
	}
	if err != nil {
		return db.Question{}, err
	}
	if cur.State != db.QuestionStateWithdrawn {
		return cur, nil
	}
	if problemDecisionOf(cur) != nil || jsonPathString(cur.Data, "withdrawal.kind") == stallPrerequisiteWithdrawal ||
		jsonPathString(cur.Data, "reviewConvergence.replanProblemId") != "" {
		return cur, nil
	}
	var stall workStallDecision
	if lenientDecode(cur.Data, &stall) == nil && (stall.DeliveryPremise != nil || stall.ClosedChange != nil || isDeliveryCancelDecision(cur, stall)) {
		return cur, nil
	}
	var prob struct {
		ProblemID string `json:"problemId"`
	}
	if len(cur.Data) > 0 {
		_ = json.Unmarshal(cur.Data, &prob)
	}
	cause := optStr(deref(cur.Cause))
	problemID := optStr(prob.ProblemID)
	if cause == nil && problemID == nil {
		return cur, nil
	}
	current, err := q.db().QuestionForCauseRedirect(q.ctx(), db.QuestionForCauseRedirectParams{
		ExcludeID:     cur.ID,
		FollowReceipt: followReceipt,
		Cause:         cause,
		ProblemID:     problemID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return cur, nil
	}
	if err != nil {
		return db.Question{}, err
	}
	if problemDecisionOf(current) != nil || jsonPathString(current.Data, "reviewConvergence.replanProblemId") != "" ||
		!sameDeliveryAuthorityTerms(cur.Data, current.Data) {
		return cur, nil
	}
	return current, nil
}

// answerQuestion: one answer wins; an acceptance completes (or keeps in progress) its task, other answers unblock it.
// runAnswerChecks and runAnswerAfter apply the Lab and budget rules of the question. The reply is the question's record.
func answerQuestion(q *Request, id, answer, by string, artifactIDs []any) (json.RawMessage, error) {
	return applyQuestionAnswer(q, id, answer, by, artifactIDs, nil)
}

func applyQuestionAnswer(q *Request, id, answer, by string, artifactIDs []any, submission *questionSubmission) (json.RawMessage, error) {
	if answer == retryFailedTask || answer == ackFailedTask {
		row, err := q.db().TaskQuestion(q.ctx(), id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		// Match task_retry's lock order before resolveQuestionForAnswer locks the row.
		if row.State == db.QuestionStateOpen && row.TaskID != nil && jsonGiven(recOf(row.Data)["taskFailureTriage"]) {
			if err := q.db().TaskLifecycleLock(q.ctx(), *row.TaskID); err != nil {
				return nil, err
			}
		}
	}
	var retrySession string
	if answer == idleRetryResult {
		var err error
		retrySession, err = lockLegacyTaskResultRetry(q, id)
		if err != nil {
			return nil, err
		}
	}
	sourceID := id
	cur, err := resolveQuestionAnswerTarget(q, id, submission != nil)
	if err != nil {
		return nil, err
	}
	id = cur.ID
	var data questionData
	var decodeErr error
	if len(cur.Data) > 0 {
		decodeErr = json.Unmarshal(cur.Data, &data)
	}
	if err := questionAnswerAuthority(q, cur); err != nil {
		return nil, err
	}
	var answerData []byte
	if submission != nil {
		answerData, err = submission.check(q, cur, sourceID, answer)
		if err != nil {
			return nil, err
		}
		if _, recorded := questionReceiptOf(cur.Data); recorded && cur.State == db.QuestionStateAnswered {
			if jsonGiven(recOf(cur.Data)["designOffer"]) {
				if err := designDecisionRecipient(q, cur); err != nil {
					return nil, err
				}
			}
			return questionRecord(q, id)
		}
	}
	if data.DesignRepair != nil && data.DesignRepair.Designer != "" {
		answer, err = designRepairAnswer(q, cur, *data.DesignRepair, answer, artifactIDs)
		if err != nil {
			return nil, err
		}
	}
	if cur.State == db.QuestionStateOpen {
		reason, err := staleQuestionAnswerReason(q, cur)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			if err := withdrawLifecycleDecision(q, cur.ID, cur.ProjectID, reason); err != nil {
				return nil, err
			}
			return nil, &committedRefusal{reason: reason}
		}
	}
	ownerAction := ownerActionOf(cur.Options)
	if ownerAction != nil && answer != approveVisualPromotion && answer != declineOwnerAction {
		return nil, fail(400, "Choose Promote to full design or Decline")
	}
	if data.TaskFailureTriage != nil {
		return answerTaskFailure(q, cur, data, answer, by, answerData)
	}
	if jsonGiven(recOf(cur.Data)["reviewConvergence"]) {
		return nil, fail(409, "This review decision is retired")
	}
	if len(data.SiteAccessKeys) > 0 && answer != approveSiteAccess && answer != declineOwnerAction {
		return nil, fail(400, "Choose Approve site access or Decline")
	}
	if err := productChoiceMayAnswer(q, cur, answer); err != nil {
		return nil, err
	}
	design, err := designRecord(cur)
	if err != nil {
		return nil, err
	}
	if design != nil {
		if err := designMayAnswer(q, cur, design, answer); err != nil {
			return nil, err
		}
	}
	var stall workStallDecision
	if err := lenientDecode(cur.Data, &stall); err != nil {
		return nil, err
	}
	autoStall := stall.StallEscalation && stall.Escalation == "work-stall" && stall.Key != nil
	closedChange := stall.ClosedChange != nil
	deliveryCancel := isDeliveryCancelDecision(cur, stall)
	managedRecovery := autoStall || closedChange || deliveryCancel
	delivery, authority := deliveryAuthorityOf(cur.Data)
	if cur.State == db.QuestionStateAnswered {
		if deref(cur.Answer) != answer {
			return nil, fail(409, "Question already answered differently")
		}
		if ownerAction == nil && !authority && !managedRecovery && !data.Idle && (cur.Kind == db.QuestionKindAgentQuestion || cur.Kind == db.QuestionKindOperatorDecision) {
			if err := wakeQuestionReply(q, cur); err != nil {
				return nil, err
			}
		}
		return questionRecord(q, id)
	}
	if cur.State != db.QuestionStateOpen {
		if jsonPathString(cur.Data, "withdrawal.kind") == stallPrerequisiteWithdrawal {
			return nil, fail(409, jsonPathString(cur.Data, "withdrawal.reason"))
		}
		if closedChange || deliveryCancel {
			if reason := jsonPathString(cur.Data, "withdrawal.reason"); reason != "" {
				return nil, fail(409, reason)
			}
		}
		return nil, fail(409, "Question withdrawn")
	}
	if wait, err := stallQuestionPrerequisite(q, cur, stall.ProblemID); err != nil {
		return nil, err
	} else if wait.Reason != "" {
		return nil, fail(409, wait.Reason)
	}
	if d := problemDecisionOf(cur); d != nil && !slices.ContainsFunc(d.Choices, func(c contract.ProblemDecisionChoice) bool { return c.Label == answer }) {
		return nil, fail(400, "Choose one of the listed Problem decisions")
	}
	if answer == coverageWaitOption && coverageResetExpired(stall.CoverageResetAt, nowMs()) {
		return nil, fail(409, coverageResetPassed)
	}
	if cur.Kind == db.QuestionKindAcceptance {
		if err := checkRetiredRecoveryOffer(q, cur.ID, deref(cur.AskedBy)); err != nil {
			return nil, err
		}
	}
	if managedRecovery {
		if err := kitLock(q, DISPATCH); err != nil {
			return nil, err
		}
	}
	if authority {
		if !slices.Contains(tgChoices(cur.Options), answer) {
			return nil, fail(400, "Choose one of the listed delivery actions")
		}
		if err := checkDeliveryAuthorityAnswer(q, cur, delivery); err != nil {
			return nil, err
		}
	}
	if cur.Kind == db.QuestionKindAcceptance && answer != "accepted" && answer != "rejected" {
		return nil, fail(400, "Acceptance answer is accepted or rejected")
	}
	var acceptedCarriedNote string
	if cur.Kind == db.QuestionKindAcceptance && answer == "accepted" {
		if decodeErr != nil {
			return nil, fail(409, "The offer has invalid result data")
		}
		selected, err := answerableOffer(q, cur, data)
		if err != nil {
			return nil, err
		}
		acceptedCarriedNote = selected.carriedNote
		if artifactIDs != nil {
			ids := make([]string, 0, len(artifactIDs))
			for _, artifact := range artifactIDs {
				id, ok := artifact.(string)
				if !ok || !slices.Contains(data.ArtifactIds, id) {
					return nil, fail(409, "Acceptance must select artifacts from the offer")
				}
				ids = append(ids, id)
			}
			if !selected.matches(ids) {
				return nil, fail(409, "Acceptance must include all required artifacts")
			}
			data.ArtifactIds = ids
		}
	}
	var retryTask db.Task
	if cur.Kind == db.QuestionKindOperatorDecision && data.Idle {
		switch {
		case answer == idleRetryResult && legacyTaskResultRetry(cur, data):
			retryTask, err = taskRecoveryOperator(q, deref(cur.TaskID))
			if err != nil {
				return nil, err
			}
			if deref(cur.ProjectID) != deref(retryTask.ProjectID) {
				return nil, fail(409, "The retry decision no longer belongs to the task's project. Inspect the task's current recovery controls.")
			}
		case answer == idleOfferRetainedResult && data.TaskRecovery == recoveryContinuationBlocked &&
			slices.Contains(jsonStrings(cur.Options), answer):
			if _, err := taskRecoveryOperator(q, deref(cur.TaskID)); err != nil {
				return nil, err
			}
		case answer == idleFail, answer == idleAccept && data.TaskRecovery == "":
		default:
			return nil, fail(400, "Choose one of the listed recovery options")
		}
	}
	qu, err := questionRecord(q, id)
	if err != nil {
		return nil, err
	}
	if err := runAnswerChecks(q, qu, answer); err != nil { // Lab and budget answers
		return nil, err
	}
	if err := answerOwnerMerge(q, cur, answer); err != nil {
		return nil, err
	}
	moved, err := recordQuestionAnswerWithData(q, cur, answer, by, answerData)
	if err != nil {
		return nil, err
	}
	if !moved {
		now, _ := q.db().TaskQuestion(q.ctx(), id)
		if now.State == db.QuestionStateAnswered && deref(now.Answer) == answer {
			return questionRecord(q, id)
		}
		if now.State == db.QuestionStateAnswered {
			return nil, fail(409, "Question already answered differently")
		}
		return nil, fail(409, "Question withdrawn")
	}
	if ownerAction != nil && answer == approveVisualPromotion {
		if err := applyOwnerQuestionAction(q, cur, *ownerAction); err != nil {
			return nil, err
		}
	}
	if len(data.SiteAccessKeys) > 0 && answer == approveSiteAccess {
		if err := grantApprovedSites(q, cur); err != nil {
			return nil, err
		}
	}
	projectPrep := isProjectPreparationQuestion(cur.Data)
	if projectPrep {
		if err := recheckProjectPreparation(q, deref(cur.ProjectID)); err != nil {
			return nil, err
		}
	}
	if autoStall {
		if err := applyWorkStallAnswer(q, cur, stall, answer); err != nil {
			return nil, err
		}
	}
	if deliveryCancel {
		return nil, fail(409, "This delivery recovery belongs to Problems duty")
	}
	if err := runAnswerAfter(q, id); err != nil {
		return nil, err
	}
	if retryTask.ID != "" {
		if err := applyLegacyTaskResultRetry(q, retryTask, cur, retrySession); err != nil {
			return nil, err
		}
	}
	if authority {
		_, err := unscoped(q, func() (struct{}, error) {
			return struct{}{}, continueDeliveryAuthority(q, cur, delivery, answer)
		})
		if err != nil {
			return nil, err
		}
	} else if (ownerAction == nil || answer == declineOwnerAction) && !projectPrep && !managedRecovery && !data.Idle && (cur.Kind == db.QuestionKindAgentQuestion || cur.Kind == db.QuestionKindOperatorDecision) {
		if err := wakeQuestionReply(q, cur); err != nil {
			return nil, err
		}
	}
	if t := deref(cur.TaskID); t != "" {
		if err := wakeTask(q, t); err != nil {
			return nil, err
		}
		if cur.Kind == db.QuestionKindAcceptance {
			if answer == "accepted" {
				task, err := taskLoad(q, t)
				if err != nil {
					return nil, err
				}
				basis, err := checkedAcceptanceBasis(q, task, data.Delivery, "", data.FailedCheckExecutionID != "")
				if err != nil {
					return nil, err
				}
				basis.executionID = deref(cur.ExecutionID)
				basis.failedCheck(data.FailedCheckExecutionID, cur.Text)
				basis.addNote(acceptedCarriedNote)
				if err := acceptTaskResult(q, t, by, data.ArtifactIds, basis); err != nil {
					return nil, err
				}
			}
		} else {
			target := ""
			if data.Idle && answer == idleFail {
				target = "failed"
			}
			if _, err := settleTask(q, t, target); err != nil {
				return nil, err
			}
			if data.Idle && answer == idleAccept {
				task, err := taskLoad(q, t)
				if err != nil {
					return nil, err
				}
				if _, err := requestAcceptance(q, acceptTask{ID: task.ID, Title: task.Title, ProjectID: task.ProjectID, EarlierResult: true}, nil, nil, by); err != nil {
					return nil, err
				}
			}
			if data.Idle && answer == idleOfferRetainedResult {
				result, err := retainedRecoveryResult(q, t, deref(cur.ExecutionID))
				if err != nil {
					return nil, err
				}
				task, err := taskLoad(q, t)
				if err != nil {
					return nil, err
				}
				if _, err := requestAcceptance(q, acceptTask{ID: task.ID, Title: task.Title, ProjectID: task.ProjectID}, result.artifacts, nil, by); err != nil {
					return nil, err
				}
			}
			if _, err := settleIdleTask(q, t); err != nil { // an answered decision may leave the task with nothing to move it
				return nil, err
			}
		}
	}
	return questionRecord(q, id)
}

func acceptTaskResult(q *Request, id, by string, artifacts []string, basis acceptanceBasis) error {
	// Every automatic acceptance (the project's, the delivery observer's, the evidence-only fallback) shares this
	// boundary: a task that needs a site check is accepted without a person only on browser-session proof.
	if by == "fleet" || by == deliveryActor {
		t, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		if missing, err := taskSiteProofMissing(q, t, basis.executionID); err != nil || missing {
			if err == nil {
				err = fail(409, awaitingSiteProof)
			}
			return err
		}
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return err
	}
	pending, err := q.db().ReservationPendingTask(q.ctx(), db.ReservationPendingTaskParams{TaskID: &id, ExecutionID: basis.executionID})
	if err != nil {
		return err
	}
	if pending {
		return fail(409, "Required artifact reservation is unresolved")
	}
	if err := experimentRefusal(q, id, nil); err != nil {
		return err
	}
	evidence, err := basis.record(q, by)
	if err != nil {
		return err
	}
	gap, err := basis.recordedGap(q, id, evidence)
	if err != nil {
		return err
	}
	if _, err := taskTransition(q, id, "accepted", ""); err != nil {
		return err
	}
	if err := q.db().TaskAccept(q.ctx(), db.TaskAcceptParams{
		ID: id, AcceptedBy: &by, ArtifactIds: append([]string{}, artifacts...), Evidence: jsonBytes(storedTaskAcceptance{TaskAcceptanceEvidence: evidence, Gap: gap}),
	}); err != nil {
		return err
	}
	if err := carryRemainder(q, id, firstString(basis.remainderThrough, basis.executionID), basis.liveCheck); err != nil {
		return err
	}
	if err := queueYoutrackOutcome(q, id, ""); err != nil {
		return err
	}
	return deliveredTeardown(q, id)
}

// excludeCheck: an excludeProjectIds list holds no empty id (a JSON null decodes to one), so an exclusion is never skipped
// silently; '-' is no project.
func excludeCheck(ids []string) error {
	if slices.Contains(ids, "") {
		return fail(400, "excludeProjectIds: an empty id; '-' is work outside projects")
	}
	return nil
}

// projectSplit: a project id list ('-' is no project) as its named projects and whether it names no project; named is
// nil (no condition) when ids is empty.
func projectSplit(ids []string) (named []string, null bool) {
	if len(ids) == 0 {
		return nil, false
	}
	named = slices.DeleteFunc(slices.Clone(ids), func(x string) bool { return x == "-" })
	return named, len(named) < len(ids)
}

// optTime: an optional timestamp as its JSON text (timeText); nil stays nil.
func optTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := timeText(*t)
	return &s
}

// rawJSON: a jsonb value as a JSON field; SQL NULL is JSON null.
func rawJSON(b []byte) json.RawMessage {
	if b == nil {
		return json.RawMessage("null")
	}
	return json.RawMessage(b)
}

// questionsList: projects keeps those projects only, exclude leaves those out ('-' is no project in both; OR-34).
func questionsList(q *Request, taskID, botID, state, kind string, projects, exclude []string, limit *int64) ([]contract.QuestionRow, error) {
	return questionRows(q, db.TaskQuestionsParams{TaskID: strPtr(taskID), BotID: strPtr(botID), State: strPtr(state), Kind: strPtr(kind), Lim: limit}, projects, exclude, true)
}

func questionRows(q *Request, p db.TaskQuestionsParams, projects, exclude []string, includeEligibility bool) ([]contract.QuestionRow, error) {
	if includeEligibility {
		return memoReads(q, func(q *Request) ([]contract.QuestionRow, error) {
			return questionRowsRead(q, p, projects, exclude, true)
		})
	}
	return questionRowsRead(q, p, projects, exclude, false)
}

func questionRowsRead(q *Request, p db.TaskQuestionsParams, projects, exclude []string, includeEligibility bool) ([]contract.QuestionRow, error) {
	rows, err := readQuestionListRows(q, p, projects, exclude, includeEligibility)
	if err != nil {
		return nil, err
	}
	return enrichQuestionListRows(q, rows, includeEligibility)
}

func readQuestionListRows(q *Request, p db.TaskQuestionsParams, projects, exclude []string, includeEligibility bool) ([]db.TaskQuestionsRow, error) {
	p.Projects, p.ProjectsNull = projectSplit(projects)
	p.Excluded, p.ExcludeNull = projectSplit(exclude)
	p.IncludeEligibility = includeEligibility
	p.ExcludeProblemDecisions = delegatedProblemDecisionRead(q)
	p.OutsideProject = outsideQuestionProject(q)
	if p.OutsideProject != nil {
		p.Projects = nil
	}
	finishRows := q.questionListTiming.start(questionListRows)
	defer finishRows()
	return q.db().TaskQuestions(q.ctx(), p)
}

func enrichQuestionListRows(q *Request, rs []db.TaskQuestionsRow, includeEligibility bool) ([]contract.QuestionRow, error) {
	contexts, err := acceptanceContexts(q, rs)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rs))
	for _, r := range rs {
		if r.State == "answered" {
			ids = append(ids, r.ID)
		}
	}
	var ofPeople, subjects []string
	stored := make([]*string, 0, 2*len(rs))
	for _, r := range rs {
		if r.TaskID != nil && strings.Contains(deref(r.AskedBy), "@") {
			ofPeople = append(ofPeople, *r.TaskID)
		}
		stored, subjects = append(stored, r.AskedBy, r.AnsweredBy), append(subjects, "question:"+r.ID)
	}
	acts, err := outsideActs(q, ofPeople, subjects, stored...)
	if err != nil {
		return nil, err
	}
	receipts, err := answerReceipts(q, ids)
	if err != nil {
		return nil, err
	}
	full, err := openQuestionRows(q, rs, includeEligibility)
	if err != nil {
		return nil, err
	}
	out := make([]contract.QuestionRow, 0, len(rs))
	for _, r := range rs {
		if string(r.ArtifactIds) == "null" {
			r.ArtifactIds = nil
		}
		if string(r.Cause) == "null" {
			r.Cause = nil
		}
		choice, err := productChoiceForWeb(q, r.ChoiceData)
		if err != nil {
			return nil, err
		}
		options := rawJSON(r.Options)
		resetAt, _ := jsonAs[int64](r.CoverageReset)
		if r.State == "open" && coverageResetExpired(resetAt, nowMs()) {
			options = jsonBytes(coverageQuestionChoices(r.Options, resetAt))
		}
		row := contract.QuestionRow{ChoiceCard: choice, Id: r.ID, Code: r.Code, Class: strPtr(r.Class), Kind: contract.QuestionKind(r.Kind), ProjectId: r.ProjectID, TaskId: r.TaskID, ExecutionId: r.ExecutionID,
			SessionId: r.SessionID, Text: decisionCardCopy(r.Text), Options: options, AskedBy: personOr(r.AskedBy, acts, "question:"+r.ID+" asked"), AskedAt: timeText(r.AskedAt), Answer: r.Answer, AnsweredBy: personOr(r.AnsweredBy, acts, "question:"+r.ID+" answered"),
			AnsweredAt: optTime(r.AnsweredAt), State: r.State, ArtifactIds: r.ArtifactIds, Acceptance: contexts[r.ID], Cause: r.Cause, ReworkNote: optStr(r.ReworkNote), UnansweredReason: optStr(r.UnansweredReason), AddressedTo: strPtr(r.AddressedTo)}
		if receipt, ok := receipts[r.ID]; ok {
			row.AnswerDelivery = ptr(answerDelivery(receipt))
			row.AnswerReceipt = questionReceiptView(receipt)
		}
		if r.State == "open" {
			row.QuestionVersion = ptr(questionVersion(r.ID, r.UpdatedAt))
		}
		if includeEligibility {
			if r.RetiredRecoveryOffer {
				row.AnswerEligibility = ptr("unavailable")
			} else if row.State == "open" {
				var recovery bool
				if question, ok := full[row.Id]; ok {
					row.AnswerEligibility, recovery = observeRowEligibility(q, question, &row.BlockedAnswers, &row.Text)
				} else {
					row.AnswerEligibility = ptr("unknown")
				}
				if recovery {
					row.Options = webRecoveryOptions(row.Options, row.BlockedAnswers, row.AnswerEligibility)
				}
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// openQuestionRows reads the full rows of the listed open questions in one statement; eligibility needs them, and one
// read per question was a round trip per open card (T-FLT-1199).
func openQuestionRows(q *Request, rs []db.TaskQuestionsRow, includeEligibility bool) (map[string]db.Question, error) {
	var ids []string
	for _, r := range rs {
		if includeEligibility && r.State == "open" && !r.RetiredRecoveryOffer {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	defer q.questionListTiming.start(questionListEligibility)()
	rows, err := q.db().TaskQuestionsByID(q.ctx(), ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]db.Question, len(rows))
	for _, row := range rows {
		out[row.ID] = row
	}
	return out, nil
}

// newTask: task_create's fields; CreatedBy "execution:<id>" also records that execution and its session.
type newTask struct {
	ProjectID, ExpectedOutcome, Priority, ResultDestination *string
	BotID                                                   *string
	Title, CreatedBy, DirectedBy, BlocksTaskID              string
	DeliveryRepair                                          bool
	CompletionRequirements                                  json.RawMessage
	DependsOn                                               []string
	RequireVisualImpact                                     bool       // public Fleet intake requires the caller to classify scope
	HoldReason                                              string     // fplan, or why it is held and what ends that (fleet-pm-agent.md §4)
	NotBefore                                               *time.Time // scheduled start (task-lifecycle.md Scheduled start)
	Placement                                               *contract.TaskPlacement
	RepositoryID                                            *string // project repository of the work; nil is the primary one
	Held                                                    bool    // a Held task: paused before its first queue (fleet-pm-agent.md §4)
	Youtrack                                                *taskYoutrackLink
	// Carries: Fleet's own follow-up of a closing task (task_remainder.go). What the project can run is no reason to
	// refuse it: the closure would fail with it. It keeps the closed task's repository, also one since removed, so a
	// start is refused (task_repository.go) instead of running against another one.
	Carries bool
}

func createTask(q *Request, v newTask) (string, error) {
	if strings.TrimSpace(v.Title) == "" || len([]rune(v.Title)) > 500 {
		return "", fail(400, "Expected task title")
	}
	return insertTask(q, v)
}

// insertTask also accepts a title copied from an existing task, which may have
// been edited after creation under the task_update contract.
func insertTask(q *Request, v newTask) (string, error) {
	id := newID()
	pr := "normal"
	if v.Priority != nil {
		pr = *v.Priority
	}
	priority, err := priorityClass(pr)
	if err != nil {
		return "", err
	}
	cr := []byte(v.CompletionRequirements)
	if normalized, err := normalizeCompletionRequirements(cr); err == nil {
		cr = normalized
	} else if v.RequireVisualImpact {
		return "", fail(400, "Expected completionRequirements as a JSON object")
	} else if len(cr) == 0 || string(cr) == "null" {
		cr = []byte("{}")
	}
	var createdByExec, createdBySess *string
	if eid, ok := strings.CutPrefix(v.CreatedBy, "execution:"); ok && eid != "" {
		createdByExec = &eid
		sid, err := unscoped(q, func() (*string, error) {
			s, err := q.db().TaskExecutionSession(q.ctx(), eid)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			return s, err
		})
		if err != nil {
			return "", err
		}
		createdBySess = strPtr(sid)
	}
	var resolvedBotID, linkKind string
	var linkSessionID, linkExecID *string
	if deref(v.BotID) != "" {
		b, err := readBotFull(q, *v.BotID)
		if err != nil {
			return "", err
		}
		if q.agent != "" {
			if err := botAuthorityCheck(q, &b); err != nil {
				return "", err
			}
		}
		if deref(v.ProjectID) == "" {
			v.ProjectID = &b.ProjectId
		} else if *v.ProjectID != b.ProjectId {
			return "", fail(400, "Task project does not match bot project")
		}
		resolvedBotID = b.Id
		linkKind = string(contract.BotTaskLinkKindManaged)
		if createdByExec != nil {
			if s, err := sessionMaybe(q, deref(createdBySess)); err != nil {
				return "", err
			} else if s != nil && s.BotID == b.Id {
				linkKind = string(contract.BotTaskLinkKindCreated)
				linkSessionID = &s.ID
				linkExecID = createdByExec
			}
		}
	} else if createdBySess != nil && *createdBySess != "" {
		if s, err := sessionMaybe(q, *createdBySess); err != nil {
			return "", err
		} else if s != nil && s.BotID != "" {
			if deref(v.ProjectID) == "" && s.ProjectID != "" {
				v.ProjectID = &s.ProjectID
			}
			if deref(v.ProjectID) == s.ProjectID {
				resolvedBotID = s.BotID
				linkKind = string(contract.BotTaskLinkKindCreated)
				linkSessionID = &s.ID
				linkExecID = createdByExec
			}
		}
	}
	if deref(v.ProjectID) == "fleet" {
		var requirements rawObject
		_ = json.Unmarshal(cr, &requirements)
		if _, declared := requirements["visualImpact"]; declared || v.RequireVisualImpact {
			switch designImpactOf(cr) {
			case "visual", "unknown", minorUIImpact, "nonvisual":
			default:
				return "", fail(400, "Expected completionRequirements.visualImpact: visual, unknown, minor-ui or nonvisual")
			}
		}
	}
	if pid := deref(v.ProjectID); pid != "" && !v.Carries {
		if retired, err := projectRetired(q, pid); err != nil || retired {
			if err == nil {
				err = fail(404, "Unknown project")
			}
			return "", err
		}
	}
	// A project that blocks the worker role (roles.worker "none") never runs a task: refuse it here, not in the queue.
	if pid := deref(v.ProjectID); pid != "" && !v.Carries && linkKind != string(contract.BotTaskLinkKindManaged) && roleBlocked(projectSettingsOf(q, pid), "worker") {
		return "", fail(400, "Project "+pid+" blocks the worker role (roles.worker is none), so it cannot run a task. Remove the block in the project's roles to create tasks")
	}
	// Fleet's visual tasks also need the designer role (autostart waits on "no designer role" otherwise).
	if pid := deref(v.ProjectID); pid == "fleet" && !v.Carries && linkKind != string(contract.BotTaskLinkKindManaged) {
		var req struct {
			VisualImpact string `json:"visualImpact"`
		}
		json.Unmarshal(cr, &req)
		if (req.VisualImpact == "visual" || req.VisualImpact == "unknown") && roleBlocked(projectSettingsOf(q, pid), "designer") {
			return "", fail(400, "Project "+pid+" blocks the designer role (roles.designer is none), so it cannot run a visual task")
		}
	}
	var dependent db.Task
	if v.DeliveryRepair && v.BlocksTaskID == "" {
		return "", fail(400, "deliveryRepair requires blocksTaskId")
	}
	if v.BlocksTaskID != "" {
		dependent, err = taskLoad(q, v.BlocksTaskID)
		if err != nil {
			return "", err
		}
		if deref(v.ProjectID) == "" || deref(dependent.ProjectID) != deref(v.ProjectID) ||
			!mayAccessProjectID(q.person, deref(v.ProjectID)) {
			return "", fail(403, "An inverse dependency requires authority over both tasks in the same project")
		}
		if !openTask[string(dependent.State)] {
			return "", fail(409, "The dependent task is closed")
		}
	}
	// A predecessor of another project needs read access to that project, as task_dependency_set does.
	for _, d := range v.DependsOn {
		if err := requireReadableDependency(q, v.ProjectID, d); err != nil {
			return "", err
		}
	}
	if pid := deref(v.ProjectID); v.Carries && pid != "" && roleBlocked(projectSettingsOf(q, pid), "worker") {
		v.Held = true
	}
	var heldBy, heldByName *string
	if v.HoldReason = strings.TrimSpace(v.HoldReason); v.HoldReason != "" && !v.Held {
		return "", fail(400, "holdReason needs held")
	}
	if err := taskTextLimit("holdReason", v.HoldReason); err != nil {
		return "", err
	}
	if v.Held {
		var err error
		if heldBy, heldByName, err = taskHolder(q); err != nil {
			return "", err
		}
	}
	repositoryID := v.RepositoryID
	if !v.Carries {
		var err error
		if repositoryID, err = validTaskRepository(q, v.ProjectID, deref(v.RepositoryID)); err != nil {
			return "", err
		}
	}
	if !v.Carries {
		if err := validateTaskPlacement(q, deref(v.ProjectID), cr, v.Placement, true); err != nil {
			return "", err
		}
	}
	if err := q.db().TaskInsert(q.ctx(), db.TaskInsertParams{ID: id, ProjectID: v.ProjectID, Title: v.Title, ExpectedOutcome: v.ExpectedOutcome, CompletionRequirements: cr,
		ResultDestination: v.ResultDestination, CreatedBy: strPtr(v.CreatedBy), CreatedByExecutionID: createdByExec, CreatedBySessionID: createdBySess, Held: v.Held,
		HeldBy: heldBy, HeldByName: heldByName, HoldReason: strPtr(v.HoldReason), NotBefore: pgTime(v.NotBefore), RepositoryID: repositoryID, Placement: taskPlacementBytes(v.Placement),
		DirectedBy: strPtr(v.DirectedBy), Priority: priority}); err != nil {
		return "", err
	}
	for _, d := range v.DependsOn {
		if _, err := addTaskDependency(q, db.TaskDependencyAddParams{TaskID: id, DependsOn: d, ProjectID: v.ProjectID}); err != nil {
			return "", err
		}
	}
	if dependent.ID != "" {
		if err := q.db().TaskLifecycleLock(q.ctx(), dependent.ID); err != nil {
			return "", err
		}
		// The check runs with the new task and its prerequisites in place, so the path names the whole cycle.
		if err := dependencyCycle(q, dependent.ID, []string{id}); err != nil {
			return "", err
		}
		if _, err := addTaskDependency(q, db.TaskDependencyAddParams{TaskID: dependent.ID, DependsOn: id, ProjectID: dependent.ProjectID}); err != nil {
			return "", err
		}
		if v.DeliveryRepair {
			if err := linkDeliveryCheckRepair(q, dependent.ID, id); err != nil {
				return "", err
			}
		}
		if err := wakeTask(q, dependent.ID); err != nil {
			return "", err
		}
	}
	if resolvedBotID != "" {
		if err := linkBotTask(q, resolvedBotID, id, deref(v.ProjectID), linkKind, v.CreatedBy, linkSessionID, linkExecID); err != nil {
			return "", err
		}
	}
	if v.Youtrack != nil {
		if err := v.Youtrack.adopt(q, deref(v.ProjectID), id); err != nil {
			return "", err
		}
	}
	return id, nil
}

// ensureProblemHeldTask returns an existing open task in the Fleet project with the same normalized title,
// or creates a new held task in the Fleet project without a model call (D1, D4).
func ensureProblemHeldTask(q *Request, title, expectedOutcome string) (string, error) {
	title = strings.TrimSpace(title)
	if existing, err := q.db().TaskOpenHeldByTitle(q.ctx(), db.TaskOpenHeldByTitleParams{
		ProjectID: ciProject, Title: title,
	}); err == nil {
		return existing.Code, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	id := newID()
	if err := q.db().TaskInsert(q.ctx(), db.TaskInsertParams{
		ID:                     id,
		ProjectID:              ptr(ciProject),
		Title:                  title,
		ExpectedOutcome:        optStr(expectedOutcome),
		CompletionRequirements: []byte("[]"),
		CreatedBy:              ptr("fleet"),
		Held:                   true,
		HeldBy:                 ptr("fleet"),
		HeldByName:             ptr("Fleet"),
		HoldReason:             ptr(problemTaskHoldReason(title)),
		DirectedBy:             optStr(ownerEmail(q)),
		Priority:               "normal",
	}); err != nil {
		return "", err
	}
	code, err := q.db().TaskCodeByID(q.ctx(), id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	return firstString(deref(code), id), nil
}

// problemTaskTitle: the tasks Fleet itself holds for a reader-watch rule (problems_readers.go, ensureProblemHeldTask).
func problemTaskTitle(title string) bool { return strings.HasPrefix(title, "Reader watch:") }

func problemTaskHoldReason(title string) string {
	if problemTaskTitle(title) {
		return "Reader watch found no eligible recovery action. Review the linked Problems and release the task to start the investigation."
	}
	return "Fleet held this task for Problem triage. Review the linked Problems and release the task to start the investigation."
}

// refreshProblemTaskBrief rewrites the brief of a Fleet problem task so it names the problems linked to it now, not
// the first one it was created for. With none open the brief says so. Only Fleet-project text is copied into it.
func refreshProblemTaskBrief(q *Request, code string) error {
	open, err := q.db().ProblemsOpenOfWork(q.ctx(), code)
	if err != nil {
		return err
	}
	_, err = q.db().TaskProblemBriefSet(q.ctx(), db.TaskProblemBriefSetParams{Outcome: problemTaskBrief(open), Code: code})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func problemTaskBrief(open []db.ProblemsOpenOfWorkRow) string {
	if len(open) == 0 {
		return "No open Problem is linked to this task any more. Report that and stop."
	}
	const head = "Open Problems of this project linked to this task (read each with problem_get and delivery_status; one that closed since needs nothing):"
	// Only Fleet-project codes are named; another project's Problems are counted. A closing "and N more" line is reserved.
	const reserve = 60
	var b strings.Builder
	b.WriteString(head)
	used, listed := len([]rune(head)), 0
	for _, p := range open {
		if p.ProjectID == nil || *p.ProjectID != ciProject {
			continue
		}
		line := "\n- " + problemCode(p.Seq)
		if used+len([]rune(line)) > problemTaskBriefMax-reserve {
			break
		}
		b.WriteString(line)
		used += len([]rune(line))
		listed++
	}
	if n := len(open) - listed; n > 0 {
		fmt.Fprintf(&b, "\n- and %d more", n)
	}
	return b.String()
}

// problemTaskBriefMax is the 4,000 code point limit of expectedOutcome.
const problemTaskBriefMax = 4000

// problemTaskOpen: the problem's work still tracks it. Work is free text (problem_update, a PR URL, a note): only a
// value that resolves to a tombstoned task, or to a closed Fleet reader-watch task, leaves the problem untracked, so
// reader-watch links it again. Anything else, a person's task or text that names no task, keeps the person's link.
func problemTaskOpen(q *Request, work string) (bool, error) {
	if err := showDeleted(q); err != nil {
		return false, err
	}
	t, err := q.db().TaskByRef(q.ctx(), work)
	if resetErr := hideDeleted(q); resetErr != nil {
		return false, resetErr
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if t.Tombstoned {
		return false, nil
	}
	if t.CreatedBy != "fleet" || !problemTaskTitle(t.Title) {
		return true, nil
	}
	return openTask[string(t.State)], nil
}

// retireProblemTask runs when a problem closes (task wake, or inside a close that holds DISPATCH): the Fleet task it
// was linked to is retired once no open problem is linked to it.
func retireProblemTask(q *Request, problemID string) error {
	p, err := q.db().ProblemGet(q.ctx(), problemID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (p.State == "open" || strings.TrimSpace(p.Work) == "") {
		return nil
	}
	if err != nil {
		return err
	}
	id, err := q.db().TaskIDByCode(q.ctx(), p.Work)
	if errors.Is(err, pgx.ErrNoRows) {
		id = p.Work
	} else if err != nil {
		return err
	}
	return retireProblemTaskID(q, id, "linked problem "+problemCode(p.Seq)+" closed and no open problem is linked")
}

// retireProblemTaskID cancels an open Fleet reader-watch task with a recorded reason when no open problem is linked to
// it and it was never worked (ProblemTaskRetirable), which also stops its queued runs; with problems still open it
// refreshes the brief to them. A task that was worked (a run started, is waiting for CI, or left a delivery or a
// result awaiting acceptance) is left to its normal lifecycle, brief unchanged, so a fix in flight is not lost.
// Callers hold GLOBAL and DISPATCH; the task row lock comes after them, as in every other DISPATCH pass
// (auditTaskLiveness, the terminal-links backlog), and is the serialization point with reader-watch linking
// (TaskOpenHeldByTitle locks the same row).
func retireProblemTaskID(q *Request, id, reason string) error {
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return err
	}
	t, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if deref(t.CreatedBy) != "fleet" || !problemTaskTitle(t.Title) || !openTask[string(t.State)] {
		return nil
	}
	code := firstString(deref(t.Code), t.ID)
	open, err := q.db().ProblemsOpenOfWork(q.ctx(), code)
	if err != nil {
		return err
	}
	if len(open) > 0 {
		return refreshProblemTaskBrief(q, code)
	}
	if retirable, err := q.db().ProblemTaskRetirable(q.ctx(), id); err != nil || !retirable {
		return err
	}
	if err := refreshProblemTaskBrief(q, code); err != nil {
		return err
	}
	if err := cancelTask(q, id, reason); err != nil {
		return err
	}
	return audit(q, "task:"+id, "cancel_reason", nil, reason, auditExtra{ProjectID: t.ProjectID})
}

// retireIdleProblemTasks retires the never-worked reader-watch tasks no close wake retired (closed before this change).
// Without it such a task, once released, is refused (errProblemTaskIdle) forever. One transaction per task, under
// GLOBAL and DISPATCH; Store.Write retries a deadlock abort (40P01).
func retireIdleProblemTasks(ctx context.Context, a *App) error {
	var ids []string
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ids, err = q.db().ProblemTasksIdle(q.ctx(), taskWakeCohort)
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, id := range ids {
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return retireProblemTaskID(q, id, "no open problem is linked")
		}))
	}
	return failed
}

// problemTaskNoOpenLink: a Fleet problem task a run is about to start for has no open linked problem and was never
// worked, the same tasks retirement cancels. A worked task (a CI-failure continuation or recovery turn of a delivery)
// may start. Under the task row lock the caller holds, so a close committed on any lock path stops the run.
func problemTaskNoOpenLink(q *Request, id string) (bool, error) {
	t, err := q.db().TaskGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (deref(t.CreatedBy) != "fleet" || !problemTaskTitle(t.Title)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	open, err := q.db().ProblemsOpenOfWork(q.ctx(), t.ID)
	if err != nil || len(open) > 0 {
		return false, err
	}
	return q.db().ProblemTaskRetirable(q.ctx(), id)
}

var errTaskPrerequisiteNotFound = fail(404, "Prerequisite task not found")

// taskTextMaxLength is the task_update limit of each text field, in Unicode code points.
const taskTextMaxLength = 4000

// holdReasonMaxLength: why a task waits and what ends that stands in one line of the task page.
const holdReasonMaxLength = 500

// taskTextLimit refuses (400) a task_update text field longer than taskTextMaxLength (holdReason: holdReasonMaxLength) code points.
func taskTextLimit(name, v string) error {
	limit := taskTextMaxLength
	if name == "holdReason" {
		limit = holdReasonMaxLength
	}
	if length := utf8.RuneCountInString(v); length > limit {
		return fail(400, fmt.Sprintf("%s has %d Unicode code points (maximum %d)", name, length, limit))
	}
	return nil
}

// addTaskDependency reports whether it changed anything (false: the blocks link already existed).
func addTaskDependency(q *Request, params db.TaskDependencyAddParams) (bool, error) {
	n, err := q.db().TaskDependencyAdd(q.ctx(), params)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "task_dependency_depends_on_task_id_fkey" {
		return false, errTaskPrerequisiteNotFound
	}
	return n > 0, err
}

// dependencyCycle refuses (409, naming the path by task codes) a blocks link from dependent to any of prerequisites that
// would close a cycle. Every way of adding a blocks link runs it.
func dependencyCycle(q *Request, dependent string, prerequisites []string) error {
	path, err := unscoped(q, func() ([]string, error) {
		return q.db().TaskDependencyCyclePath(q.ctx(), db.TaskDependencyCyclePathParams{Dependent: dependent, Prerequisites: prerequisites})
	})
	if err != nil || len(path) == 0 {
		return err
	}
	label := func(id string) string {
		// Unscoped: a cycle may pass through another project; its codes are shown, as on the dependent's card.
		if code, err := unscoped(q, func() (*string, error) { return q.db().TaskCodeByID(q.ctx(), id) }); err == nil && deref(code) != "" {
			return *code
		}
		return id
	}
	steps := make([]string, 0, len(path)-1)
	for i := 0; i+1 < len(path); i++ {
		steps = append(steps, label(path[i])+" depends on "+label(path[i+1])+".")
	}
	return fail(409, "This link creates a cycle. "+strings.Join(steps, " "))
}

func changeTaskDependency(q *Request, taskID string, project *string, blocker, replacement, reason string) error {
	if replacement != "" {
		if err := dependencyCycle(q, taskID, []string{replacement}); err != nil {
			return err
		}
	}
	if blocker != "" {
		n, err := q.db().TaskDependencyWaive(q.ctx(), db.TaskDependencyWaiveParams{TaskID: taskID, Blocker: blocker})
		if err != nil {
			return err
		}
		if n == 0 {
			return fail(409, "The task has no matching dependency")
		}
		if err := q.db().TaskDeliveryCheckRepairUnlink(q.ctx(), db.TaskDeliveryCheckRepairUnlinkParams{TaskID: taskID, RepairTaskID: &blocker}); err != nil {
			return err
		}
	}
	if replacement != "" {
		changed, err := addTaskDependency(q, db.TaskDependencyAddParams{TaskID: taskID, DependsOn: replacement, ProjectID: project})
		if err != nil {
			return err
		}
		if !changed && blocker == "" {
			return nil
		}
	}
	if err := audit(q, "task:"+taskID, "dependency", blocker, replacement, auditExtra{ProjectID: project, Reason: reason}); err != nil {
		return err
	}
	failed, err := unscoped(q, func() (bool, error) { return q.db().TaskUnresolvableDependency(q.ctx(), taskID) })
	if err != nil {
		return err
	}
	if !failed {
		decision, err := q.db().TaskRecoveryDecision(q.ctx(), db.TaskRecoveryDecisionParams{TaskID: &taskID, Cause: "dependency"})
		if err == nil {
			if err := questionsWithdraw(q, []string{decision}); err != nil {
				return err
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := problemClose(q, taskRecoveryCause(taskID, "dependency")); err != nil {
			return err
		}
	}
	return wakeTask(q, taskID)
}

func executionsList(q *Request, f contract.ExecutionsListRequest) ([]contract.ExecutionRow, error) {
	page, err := executionsPage(q, f)
	return page.Executions, err
}

func executionsPage(q *Request, f contract.ExecutionsListRequest) (contract.ExecutionsListReply, error) {
	empty := contract.ExecutionsListReply{}
	if f.Limit != nil && (*f.Limit < 1 || *f.Limit > 1000) {
		return empty, fail(400, "limit must be 1..1000")
	}
	if f.After != nil && (f.Limit == nil || *f.After == "") {
		return empty, fail(400, "after requires limit and a nonempty cursor")
	}
	if err := excludeCheck(f.ExcludeProjectIds); err != nil {
		return empty, err
	}
	p := db.TaskExecutionsPageParams{TaskID: strPtr(f.TaskId), ProjectID: strPtr(f.ProjectId), ParentExecutionID: strPtr(f.ParentExecutionId), SessionID: strPtr(f.SessionId),
		BotID: strPtr(f.BotId), Problem: f.Problem != nil && *f.Problem, NeedsYou: f.NeedsYou != nil && *f.NeedsYou}
	if s := systemOf(f.System, deref(f.ParentExecutionId) != ""); s != nil {
		p.System = string(*s)
	}
	p.Projects, p.ProjectsNull = projectSplit(f.ProjectIds)
	p.Excluded, p.ExcludeNull = projectSplit(f.ExcludeProjectIds)
	if f.After != nil {
		// The cursor is a row of this same list.
		at := p
		at.ID = f.After
		cursor, err := q.db().TaskExecutionsPage(q.ctx(), at)
		if err != nil {
			return empty, err
		}
		if len(cursor) == 0 {
			return empty, fail(400, "Invalid execution cursor")
		}
		p.AfterSeq, p.AfterID = cursor[0].Seq, f.After
	}
	if f.Limit != nil {
		lim := int32(*f.Limit + 1)
		p.Lim = &lim
	}
	rs, err := q.db().TaskExecutionsPage(q.ctx(), p)
	if err != nil {
		return empty, err
	}
	es := make([]contract.ExecutionRow, 0, len(rs))
	for _, r := range rs {
		e := contract.ExecutionRow{Id: deref(r.ID), Kind: string(*r.Kind), State: contract.ExecutionState(*r.State), Observation: string(*r.Observation), LastSeenAt: optTime(r.LastSeenAt),
			ProjectId: r.ProjectID, TaskId: r.TaskID, ExperimentId: r.ExperimentID, Variant: r.Variant, ParentExecutionId: r.ParentExecutionID, SessionId: r.SessionID,
			AccountId: r.AccountID, HostId: r.HostID, EnvironmentId: r.EnvironmentID, Harness: r.Harness, HarnessVersion: r.HarnessVersion, Model: r.Model,
			ConfigRef: rawJSON(r.ConfigRef), Problem: r.Problem, StartedAt: optTime(r.StartedAt), SystemActor: r.SystemActor}
		if r.EndAt.Valid {
			e.EndedAt = optTime(&r.EndAt.Time)
		}
		if e.State == contract.ExecutionStateFailed || e.State == contract.ExecutionStateCancelled {
			e.Failure = executionFailure(deref(r.Problem), r.FailureDetail) // a succeeded run may carry a problem; it did not fail
		}
		if err := json.Unmarshal(rawJSON(r.Definitions), &e.Definitions); err != nil {
			return empty, err
		}
		if r.Report != nil {
			if err := json.Unmarshal(r.Report, &e.Report); err != nil {
				return empty, err
			}
		}
		if len(r.RunWork) > 0 {
			if err := json.Unmarshal(r.RunWork, &e.RunWork); err != nil {
				return empty, err
			}
		}
		es = append(es, e)
	}
	reply := contract.ExecutionsListReply{Executions: es}
	if f.Limit != nil {
		// Metadata is present only when the caller opts in to paging.
		more := len(es) > int(*f.Limit)
		reply.HasMore = &more
		if more {
			reply.Executions = es[:*f.Limit]
			cursor := reply.Executions[len(reply.Executions)-1].Id
			reply.NextAfter = &cursor
		}
	}
	return reply, nil
}

// scheduledWait: the wait reason a task shows. A task whose start time lies ahead reads "scheduled until <time> UTC"
// (task-lifecycle.md Scheduled start); every list view builds it with sqlScheduledWait.
func scheduledWait(t db.Task) *string {
	if !scheduledAhead(t, time.Now()) {
		return t.WaitReason
	}
	return strPtr(scheduledUntil(*t.NotBefore))
}

func scheduledUntil(at time.Time) string {
	return "scheduled until " + at.UTC().Format("2006-01-02 15:04") + " UTC"
}

// scheduledAhead: the one scheduled predicate (task-lifecycle.md Scheduled start), the Go form of the SQL function
// task_scheduled (schema/functions.sql) that every query uses: a queued or waiting task whose start time lies after
// now. Nothing starts, retries, recovers or raises a Problem for it; a running turn is not stopped by a schedule.
func scheduledAhead(t db.Task, now time.Time) bool {
	return (t.State == db.TaskStateQueued || t.State == db.TaskStateWaiting) && t.NotBefore != nil && t.NotBefore.After(now)
}

// pgTime: a nullable time as a nullable query argument.
func pgTime(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// parseNotBefore: the RFC 3339 time of a notBefore field; empty is no schedule.
func parseNotBefore(s string) (*time.Time, error) {
	if s = strings.TrimSpace(s); s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fail(400, "Expected notBefore as an RFC 3339 time, for example 2026-12-23T10:00:00Z")
	}
	t = t.UTC()
	return &t, nil
}

// taskItem: a task row as the list shows it, with its view's progress and open questions.
func taskItem(t db.Task, count *int64, byState, open []byte) contract.TaskListItem {
	return contract.TaskListItem{Id: t.ID, Code: t.Code, ProjectId: t.ProjectID, Title: t.Title, ExpectedOutcome: t.ExpectedOutcome, State: contract.TaskState(t.State),
		WaitReason: scheduledWait(t), NotBefore: optTime(t.NotBefore), Placement: taskPlacementOf(t.Placement), Priority: t.Priority, CompletionRequirements: completionRequirementsOrRaw(t.CompletionRequirements), ResultDestination: t.ResultDestination,
		DeliveryMethod: rawJSON(t.DeliveryMethod), AcceptedBy: t.AcceptedBy, AcceptedAt: optTime(t.AcceptedAt), AcceptedArtifactIds: t.AcceptedArtifactIds,
		CreatedBy: t.CreatedBy, DirectedBy: t.DirectedBy, RequestedBy: t.RequestedBy, TakenFrom: t.TakenFrom, CreatedAt: timeText(t.CreatedAt),
		UpdatedAt: timeText(t.UpdatedAt), PauseReason: t.PauseReason, HeldBy: t.HeldBy, HeldByName: t.HeldByName, HoldReason: t.HoldReason,
		Progress: contract.TaskProgress{Executions: rawJSON(jsonBytes(count)), ByState: rawJSON(byState)}, OpenQuestions: rawJSON(open)}
}

// taskCompletionReportMissing is a read-only explanation of the latest agent run's evidence.
func taskCompletionReportMissing(q *Request, t db.Task) (bool, error) {
	if !openTask[string(t.State)] || t.AcceptedAt != nil {
		return false, nil
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || latest.Kind != db.ExecutionKindAgentRun || latest.State != db.ExecutionStateSucceeded ||
		latest.Observation != db.ObservationConfirmed || latest.Outcome != "" {
		return false, err
	}
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
	if err != nil || pending {
		return false, err
	}
	offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return false, err
	}
	for _, offer := range offers {
		var data questionData
		if len(offer.Data) > 0 && json.Unmarshal(offer.Data, &data) != nil {
			continue
		}
		if !data.EarlierResult && deref(offer.AskedBy) == "fleet" {
			continue
		}
		selected, err := guardedAcceptanceResult(q, t.ID, data.EarlierResult, false, deref(offer.AskedBy) == "fleet")
		var conflict *HTTPError
		if errors.As(err, &conflict) && conflict.Code == 409 {
			continue
		}
		if err != nil || selected.id == deref(offer.ExecutionID) && selected.matches(data.ArtifactIds) {
			return false, err
		}
	}
	return true, nil
}

// The task was already checked in the caller's scope. Return only aggregate
// evidence for its linked runs, using the same scope as cancellation.
func taskPausedRunFacts(q *Request, t db.Task, d *contract.TaskDetail) error {
	switch t.State {
	case db.TaskStatePaused:
		count, err := unscoped(q, func() (int64, error) {
			return walkingIndex(q, func() (int64, error) { return q.db().TaskActiveLinkedExecutionCount(q.ctx(), &t.ID) })
		})
		d.PausedActiveRuns = &count
		return err
	case db.TaskStateCancelled:
		counts, err := unscoped(q, func() (db.TaskPausedRunStopCountsRow, error) {
			return q.db().TaskPausedRunStopCounts(q.ctx(), t.ID)
		})
		if err != nil || counts.Total == 0 {
			return err
		}
		outcome := "ended"
		switch {
		case counts.Unconfirmed > 0:
			outcome = "unconfirmed"
		case counts.Active > 0:
			outcome = "pending"
		case counts.Stopped == counts.Total:
			outcome = "stopped"
		}
		d.PausedRunStop = &contract.TaskPausedRunStop{ActiveRuns: counts.Active, Runs: counts.Total, Outcome: outcome}
	}
	return nil
}

// taskDetail: task_get's task with its progress, latest (or accepted) result, resources, runs, dependencies and questions.
func taskDetail(q *Request, id string) (contract.TaskDetail, error) {
	var none contract.TaskDetail
	t, err := taskLoad(q, id)
	if err != nil {
		return none, err
	}
	v, err := q.db().TaskView(q.ctx(), &id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	it := taskItem(t, v.ExecutionCount, v.ExecutionsByState, v.OpenQuestions)
	d := contract.TaskDetail{Id: it.Id, Code: it.Code, ProjectId: it.ProjectId, Title: it.Title, ExpectedOutcome: it.ExpectedOutcome, State: it.State, WaitReason: it.WaitReason, NotBefore: it.NotBefore, Repository: taskRepositoryOf(q, t), Placement: it.Placement,
		Priority: it.Priority, CompletionRequirements: it.CompletionRequirements, ResultDestination: it.ResultDestination, DeliveryMethod: it.DeliveryMethod,
		AcceptedBy: it.AcceptedBy, AcceptedAt: it.AcceptedAt, AcceptedArtifactIds: it.AcceptedArtifactIds, CreatedBy: it.CreatedBy, DirectedBy: it.DirectedBy,
		RequestedBy: it.RequestedBy, TakenFrom: it.TakenFrom, CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt, PauseReason: it.PauseReason,
		HeldBy: it.HeldBy, HeldByName: it.HeldByName, HoldReason: it.HoldReason,
		SiteTargetId: strPtr(taskSiteTargetOf(it.CompletionRequirements)),
		CanControl:   ptr(q.person != nil && !isViewer(q.person)),
		CanLinkTasks: ptr(mayEditProject(q) && it.ProjectId != nil && mayAccessProjectID(q.person, *it.ProjectId)),
		Progress:     it.Progress, OpenQuestions: it.OpenQuestions, LatestResult: rawJSON(v.LatestResult)}
	outcomes, err := taskOutcomes(q, []string{id})
	if err != nil {
		return none, err
	}
	if outcome, ok := outcomes[id]; ok {
		d.Outcome = &outcome
		if outcome.State == "waiting" {
			d.WaitReason = outcome.Reason
		}
	}
	if d.Outcome == nil || deref(d.Outcome.WaitKind) != string(RefusalPlacementTaskCapability) {
		// Before a start is attempted, task creation already names an unmet capability.
		if gap, err := taskCapabilityGap(q, t); err != nil {
			return none, err
		} else if gap != "" {
			d.WaitReason = &gap
		}
	}
	if d.LiveCheckAttestations, err = taskLiveCheckAttestationFacts(q, t); err != nil {
		return none, err
	}
	if err := taskPausedRunFacts(q, t, &d); err != nil {
		return none, err
	}
	d.DeliveredResult = deliveredTaskResultFor(q, t)
	d.AcceptanceEvidence = taskAcceptanceEvidenceFor(t)
	stored := []*string{t.CreatedBy, t.AcceptedBy}
	for i := range d.LiveCheckAttestations {
		stored = append(stored, &d.LiveCheckAttestations[i].RecordedBy)
	}
	acts, err := outsideActs(q, []string{id}, nil, stored...)
	if err != nil {
		return none, err
	}
	for i := range d.LiveCheckAttestations {
		a := &d.LiveCheckAttestations[i]
		a.RecordedBy = *personOr(&a.RecordedBy, acts, "")
	}
	d.CreatedBy, d.AcceptedBy = personOr(t.CreatedBy, acts, "task:"+id+" created"), personOr(t.AcceptedBy, acts, "task:"+id+" completed")
	if e := d.AcceptanceEvidence; e != nil && e.Actor == deref(t.AcceptedBy) { // a record that holds the login
		if deref(e.AutomaticBy) == e.Actor {
			e.AutomaticBy = d.AcceptedBy
		}
		e.Actor = deref(d.AcceptedBy)
	}
	told, err := q.db().TaskRemainderTold(q.ctx(), "task:"+id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	var remainder taskRemainder
	if json.Unmarshal(told, &remainder) == nil {
		d.Remainder = remainder.Parts
	}
	sources, err := taskRemainderSources(q, t.ID, t.ProjectID)
	if err != nil {
		return none, err
	}
	for _, source := range sources {
		d.RemainderSources = append(d.RemainderSources, jsonBytes(source))
	}
	d.VisualStage, err = taskVisualStage(q, t)
	if err != nil {
		return none, err
	}
	if openTask[string(t.State)] && t.State != db.TaskStatePaused && t.HeldBy == nil {
		stall, err := q.db().TaskOpenStall(q.ctx(), id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
		if err == nil {
			d.Stall = &contract.WorkStallRow{
				TaskId: id, Code: t.Code, Title: t.Title, Reason: viewerStallReason(q, stall.Kind, stall.Reason), Since: stall.StallSince.UnixMilli(), Kind: stall.Kind,
			}
		}
	}
	if openTask[string(t.State)] {
		runs, err := q.db().TaskRunBudgetRuns(q.ctx(), id)
		if err != nil {
			return none, err
		}
		if len(runs) == 1 {
			d.RunBudgetRuns = &runs[0]
		}
	}
	missingReport, err := taskCompletionReportMissing(q, t)
	if err != nil {
		return none, err
	}
	if missingReport {
		d.CompletionReportMissing = ptr(true)
	}
	if t.State == db.TaskStateCompleted && (t.AcceptedAt == nil || deref(t.AcceptedBy) == deliveryActor) {
		seq, err := q.db().ProblemLatestSeqForCause(q.ctx(), deliveryGapCause(id))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
		if err == nil {
			d.DeliveryGapProblem = ptr(problemCode(seq))
		}
	}
	// A completed task presents its explicitly accepted collection in selection
	// order. Missing/hidden/unretained selections cannot turn a later diagnostic
	// into the accepted result. Unaccepted work keeps task_view version ordering.
	if t.State == db.TaskStateCompleted && t.AcceptedAt != nil && t.AcceptedArtifactIds != nil {
		selected, err := resourceLineageQuery(q, func() ([]byte, error) {
			r, err := q.db().TaskAcceptedResult(q.ctx(), db.TaskAcceptedResultParams{TaskID: &id, Column2: jsonBytes(t.AcceptedArtifactIds)})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			return r, err
		})
		if err != nil {
			return none, err
		}
		d.LatestResult = rawJSON(selected)
	}
	rollup, err := taskResourceRollup(q, id)
	if err != nil {
		return none, err
	}
	d.Cost, d.Resources = rollup.Total.Cost, &rollup
	execs, err := executionsList(q, contract.ExecutionsListRequest{TaskId: &id})
	if err != nil {
		return none, err
	}
	d.Executions = make([]contract.ExecutionRow, 0, len(execs))
	for _, ex := range execs {
		if ex.Kind != "tool_run" {
			d.Executions = append(d.Executions, ex)
			if ex.Kind == "agent_run" {
				d.RunWork = ex.RunWork
			}
		}
	}
	// Read outside the caller's project scope: a predecessor of another project shows by dependencyView, whatever the scope.
	deps, err := unscoped(q, func() ([]db.TaskDependenciesRow, error) { return q.db().TaskDependencies(q.ctx(), id) })
	if err != nil {
		return none, err
	}
	d.Dependencies = make([]contract.TaskDependency, 0, len(deps))
	for _, x := range deps {
		if v, ok := dependencyView(q, x, t.ProjectID); ok {
			d.Dependencies = append(d.Dependencies, v)
		}
	}
	if d.DependencySuggestions, err = dependencySuggestions(q, t, deps); err != nil {
		return none, err
	}
	d.Questions, err = questionsList(q, id, "", "", "", nil, nil, nil)
	if err != nil {
		return none, err
	}
	for i := range d.Questions {
		if d.Questions[i].State == "open" {
			if reason := deref(d.Questions[i].UnansweredReason); reason != "" {
				d.Questions[i].Text += "\n\nBot pass ended without an answer. " + reason
			}
		}
	}
	d.NextAction, err = taskNextAction(q, t, d)
	if err != nil {
		return none, err
	}
	hist, err := q.db().TaskHistory(q.ctx(), id)
	if err != nil {
		return none, err
	}
	d.History = make([]contract.TaskConversation, 0, len(hist))
	for _, h := range hist {
		c := contract.TaskConversation{SessionId: h.ID, Code: h.Code, Title: h.Title, Role: h.Role, BotId: h.BotID, State: h.State, Turns: h.Turns, CreatedTask: h.CreatedTask}
		if h.BotName != "" {
			c.BotName = &h.BotName
		}
		if h.ActivityAt != nil {
			c.ActivityAt = ptr(h.ActivityAt.UnixMilli())
		}
		d.History = append(d.History, c)
	}
	if bl, err := q.db().BotTaskGetByTask(q.ctx(), id); err == nil {
		link := botTaskLinkToContract(bl.BotID, bl.BotName, bl.TaskID, bl.ProjectID, bl.SessionID, bl.ExecutionID, bl.LinkKind, bl.CreatedBy, bl.CreatedAt)
		d.BotLink = &link
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	return d, nil
}

func likePattern(s string) string {
	r := strings.NewReplacer(`%`, `\%`, `_`, `\_`, `\`, `\\`)
	return "%" + r.Replace(strings.ToLower(strings.TrimSpace(s))) + "%"
}

// taskListDBRow: a task_page and list_membership row (sqlTaskListCols) with its group and sort keys.
type taskListDBRow struct {
	ID                string          `db:"id"`
	Code              *string         `db:"code"`
	ProjectID         *string         `db:"project_id"`
	Title             string          `db:"title"`
	State             string          `db:"state"`
	PauseReason       *string         `db:"pause_reason"`
	HeldBy            *string         `db:"held_by"`
	HeldByName        *string         `db:"held_by_name"`
	HoldReason        *string         `db:"hold_reason"`
	WaitReason        *string         `db:"wait_reason"`
	Priority          string          `db:"priority"`
	CreatedAt         string          `db:"created_at"`
	UpdatedAt         string          `db:"updated_at"`
	Agent             *string         `db:"agent"`
	Host              *string         `db:"host"`
	StartedAt         *string         `db:"started_at"`
	OpenQuestions     int64           `db:"open_questions"`
	AsksYou           bool            `db:"asks_you"`
	StateAt           *string         `db:"state_at"`
	Executions        int64           `db:"executions"`
	LastAgent         *string         `db:"last_agent"`
	LastStartedAt     *string         `db:"last_started_at"`
	ActiveState       *string         `db:"active_state"`
	ActiveStartedAt   *string         `db:"active_started_at"`
	ActiveObservation *string         `db:"active_observation"`
	ActiveLastSeenAt  *string         `db:"active_last_seen_at"`
	ActiveStalled     bool            `db:"active_stalled"`
	RunBudgetRuns     *int64          `db:"run_budget_runs"`
	RunWork           json.RawMessage `db:"run_work"`
	Placement         json.RawMessage `db:"placement"`
	G                 string          `db:"g"`
	Sk                float64         `db:"sk"`
}

func (x taskListDBRow) row() contract.TaskRow {
	stalled := x.ActiveStalled
	var runWork *contract.RunWork
	_ = json.Unmarshal(x.RunWork, &runWork)
	return contract.TaskRow{Id: x.ID, Code: x.Code, ProjectId: x.ProjectID, Title: x.Title, State: x.State, PauseReason: x.PauseReason,
		HeldBy: x.HeldBy, HeldByName: x.HeldByName, HoldReason: x.HoldReason, WaitReason: x.WaitReason, Priority: x.Priority, Agent: x.Agent, Host: x.Host, StartedAt: x.StartedAt, CreatedAt: x.CreatedAt,
		UpdatedAt: x.UpdatedAt, OpenQuestions: x.OpenQuestions, AsksYou: x.AsksYou, StateAt: x.StateAt, Executions: x.Executions, LastAgent: x.LastAgent, LastStartedAt: x.LastStartedAt,
		ActiveState: x.ActiveState, ActiveStartedAt: x.ActiveStartedAt, ActiveObservation: x.ActiveObservation,
		ActiveLastSeenAt: x.ActiveLastSeenAt, ActiveStalled: &stalled, RunBudgetRuns: x.RunBudgetRuns, RunWork: runWork, Placement: taskPlacementOf(x.Placement), SortKey: sortKey(x.G, x.Sk, x.ID)}
}

// taskFilter: a task list's filter as sent (rowFilterOf).
func taskFilter(q *Request, raw json.RawMessage) (rowFilter, error) {
	f, err := rowFilterOf(raw, "projectId", "excludeProjectId", "state", "search", "untriaged", "view", "pins", "changedSince")
	if err != nil {
		return f, err
	}
	// pins: the caller's pinned tasks join the rows and the counts (OR-12, counts-are-views), as the Tasks page shows them.
	var pinned struct {
		Pins bool `json:"pins"`
	}
	if json.Unmarshal(raw, &pinned) == nil && pinned.Pins {
		if f.Pins, err = taskPins(q); err != nil {
			return f, err
		}
	}
	// A named Tasks view is resolved here, by the one lookup the counters use (navSystemView), so a client names the view
	// and never copies its states (design-system/README.md#counts-are-views).
	var named struct {
		View *string `json:"view"`
	}
	if json.Unmarshal(raw, &named) == nil && named.View != nil {
		v, ok := navSystemView("tasks", *named.View)
		if !ok || len(v.states) == 0 {
			return f, fail(400, "view: no Tasks view named "+*named.View)
		}
		if len(f.States) > 0 {
			return f, fail(400, "view and state are exclusive")
		}
		f.States = v.states
	}
	return f, nil
}

// taskPins: the caller's pinned Tasks rows (person setting rowPins.tasks), the director's for an agent.
func taskPins(q *Request) ([]string, error) {
	email, err := settingsEmail(q, nil)
	if err != nil {
		return nil, err
	}
	ps, err := personSettings(q, email)
	if err != nil {
		return nil, err
	}
	return ps.RowPins["tasks"], nil
}

// taskListRows: the task rows of an assembled list statement.
func taskListRows(q *Request, sql string, p []any, err error) ([]contract.TaskRow, error) {
	if err != nil {
		return nil, err
	}
	rs, err := typedRows[taskListDBRow](q, sql, p)
	if err != nil {
		return nil, err
	}
	out := make([]contract.TaskRow, 0, len(rs))
	ids := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.row())
		ids = append(ids, out[len(out)-1].Id)
	}
	stages, err := taskDeliveryStages(q, ids)
	if err != nil {
		return nil, err
	}
	outcomes, err := taskOutcomes(q, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if outcome, ok := outcomes[out[i].Id]; ok {
			out[i].Outcome = &outcome
			if outcome.State == "waiting" {
				out[i].WaitReason = outcome.Reason
			}
		}
		if s, ok := stages[out[i].Id]; ok {
			out[i].Stage = &s
		}
	}
	return out, err
}

func pageLimit(v any, def int) int {
	if v == nil {
		return def
	}
	return int(math.Max(1, math.Min(500, math.Floor(num(v)))))
}

func zeroCounts(states []string) map[string]int64 {
	c := map[string]int64{}
	for _, s := range states {
		c[s] = 0
	}
	return c
}

func total(c map[string]int64) int64 {
	t := int64(0)
	for _, v := range c {
		t += v
	}
	return t
}

// listCount: a count of a list's rows by group key and state (sqlTaskStateCounts, sqlTaskGroups), with the group's label.
type listCount struct {
	G     string  `db:"g"`
	State string  `db:"state"`
	N     int64   `db:"n"`
	Label *string `db:"label"`
}

func taskSummary(q *Request, f rowFilter, group *string, groupCounts bool) (map[string]int64, []contract.ListGroup, error) {
	name, G, err := groupOf(group)
	if err != nil {
		return nil, nil, err
	}
	sql, p, err := sqlTaskStateCounts(f, nil)
	if err != nil {
		return nil, nil, err
	}
	rs, err := typedRows[listCount](q, sql, p)
	if err != nil {
		return nil, nil, err
	}
	byState := zeroCounts(listStates)
	for _, r := range rs {
		byState[r.State] = r.N
	}
	groups := []contract.ListGroup{}
	if name == "none" {
		return byState, groups, nil
	}
	sql, p = sqlTaskGroups(f, name, G)
	gr, err := typedRows[listCount](q, sql, p)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range gr {
		groups = append(groups, contract.ListGroup{Key: r.G, Label: r.Label, Count: r.N})
	}
	if !groupCounts || len(groups) == 0 {
		return byState, groups, nil
	}
	by := map[string]map[string]int64{}
	for _, g := range groups {
		by[g.Key] = zeroCounts(listStates)
	}
	if sql, p, err = sqlTaskStateCounts(f, &G); err != nil {
		return nil, nil, err
	}
	if rs, err = typedRows[listCount](q, sql, p); err != nil {
		return nil, nil, err
	}
	for _, r := range rs {
		if c := by[r.G]; c != nil {
			c[r.State] = r.N
		}
	}
	for i := range groups {
		groups[i].Counts = by[groups[i].Key]
	}
	return byState, groups, nil
}

// taskPage: task_page. The filter is read as sent (raw): a null projectId means work outside projects, which the typed
// list of strings cannot hold.
func taskPage(q *Request, r *contract.TaskPageRequest, raw json.RawMessage) (contract.TaskPageReply, error) {
	var out contract.TaskPageReply
	f, err := taskFilter(q, raw)
	if err != nil {
		return out, err
	}
	_, G, err := groupOf(r.Group)
	if err != nil {
		return out, err
	}
	S, err := taskSortOf(r.Sort)
	if err != nil {
		return out, err
	}
	limit := 100
	if r.Limit != nil {
		limit = pageLimit(float64(*r.Limit), 100)
	}
	after, err := listAfter(r.After)
	if err != nil {
		return out, err
	}
	sql, p, err := sqlTaskPage(f, G, S, after, limit+1)
	rs, err := taskListRows(q, sql, p, err)
	if err != nil {
		return out, err
	}
	if out.Counts, out.Groups, err = taskSummary(q, f, r.Group, r.GroupCounts != nil && *r.GroupCounts); err != nil {
		return out, err
	}
	out.Tasks = rs[:min(limit, len(rs))]
	if r.IncludeSpend != nil && *r.IncludeSpend {
		if err := taskRowSpend(q, out.Tasks); err != nil {
			return out, err
		}
	}
	if len(rs) > limit {
		out.NextAfter = jsonBytes(out.Tasks[len(out.Tasks)-1].SortKey)
	}
	out.Total = total(out.Counts)
	return out, nil
}

func taskMembership(q *Request, f rowFilter, group, sort *string, ids []string) ([]contract.TaskRow, error) {
	_, G, err := groupOf(group)
	if err != nil {
		return nil, err
	}
	S, err := taskSortOf(sort)
	if err != nil {
		return nil, err
	}
	sql, p, err := sqlTaskRows(f, G, S, ids)
	return taskListRows(q, sql, p, err)
}

func init() {
	op("task_create", taskCreateOp)
	op("task_update", func(q *Request, r *contract.TaskUpdateRequest) (contract.TaskDetail, error) {
		var none contract.TaskDetail
		id := r.TaskId
		if !idOK(id) {
			return none, fail(400, "Expected taskId")
		}
		t, err := taskLoad(q, id)
		if err != nil {
			return none, err
		}
		if r.Placement != nil && r.Action != nil {
			return none, fail(400, "Change placement without a task action")
		}
		if r.ExpectedPausedRuns != nil && (deref(r.Action) != "cancel" || *r.ExpectedPausedRuns < 1) {
			return none, fail(400, "expectedPausedRuns requires cancel and a positive run count")
		}
		if r.HoldReason != nil && r.Action == nil {
			if err := taskSetHoldReason(q, t, *r.HoldReason); err != nil {
				return none, err
			}
		} else if r.HoldReason != nil && *r.Action != "pause" {
			return none, fail(400, "holdReason goes with pause or without an action")
		}

		if r.Action != nil {
			trig := map[string]string{"pause": "pause", "resume": "resume", "cancel": "cancel", "fail": "operator_fail"}[*r.Action]
			if trig == "" {
				return none, fail(400, "Unknown task action")
			}
			if trig == "cancel" {
				if err := cancelTaskExpected(q, id, deref(r.Reason), r.ExpectedPausedRuns); err != nil {
					return none, err
				}
			} else if _, err := taskTransition(q, id, trig, deref(r.HoldReason)); err != nil {
				return none, err
			}
			if trig == "resume" { // runs may have ended, a decision been withdrawn, or a linked PR delivered while paused
				if _, err := settleTask(q, id, ""); err != nil {
					return none, err
				}
				if _, err := settleIdleTask(q, id); err != nil {
					return none, err
				}
			}
		}
		if r.YoutrackIssue != nil {
			if q.taskYoutrack == nil {
				return none, fail(409, "YouTrack issue verification is missing. Retry the update")
			}
			if err := q.taskYoutrack.attach(q, t); err != nil {
				return none, err
			}
		}
		if r.WaiveDependencyId != nil || r.ReplaceDependencyId != nil || r.Reason != nil && deref(r.Action) != "cancel" {
			if err := resolveTaskDependency(q, t, deref(r.WaiveDependencyId), deref(r.ReplaceDependencyId), deref(r.Reason)); err != nil {
				return none, err
			}
		}

		if r.VisualImpact != nil {
			if err := declareDesignImpact(q, id, string(*r.VisualImpact), false); err != nil {
				return none, err
			}
		}
		if req := r.CompletionRequirements; req != nil && req.RequiredCapabilities != nil {
			if deref(t.ProjectID) != "fleet" || !slices.Equal(req.RequiredCapabilities, []string{contract.PostgreSQLFixtureTool}) {
				return none, fail(400, "The task update only adds the PostgreSQL fixture requirement to Fleet tasks")
			}
			_, err := q.db().TaskDeclarePostgreSQLFixture(q.ctx(), db.TaskDeclarePostgreSQLFixtureParams{
				TaskID: id, Capability: contract.PostgreSQLFixtureTool,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return none, fail(409, "Hold the task before adding the PostgreSQL fixture requirement")
			}
			if err != nil {
				return none, err
			}
		}
		siteTarget := r.SiteTargetId
		if siteTarget == nil && r.CompletionRequirements != nil {
			siteTarget = r.CompletionRequirements.SiteTargetId
		}
		if siteTarget != nil {
			if !openTask[string(t.State)] {
				return none, fail(409, "Task is closed")
			}
			if sid := *siteTarget; sid != "" {
				if err := checkTaskSiteTarget(q, deref(t.ProjectID), sid); err != nil {
					return none, err
				}
			}
			if err := setTaskSiteTarget(q, t, *siteTarget); err != nil {
				return none, err
			}
			if err := wakeTask(q, id); err != nil {
				return none, err
			}
		}
		set := db.TaskUpdateFieldsParams{ID: id}
		if r.Placement != nil {
			if err := editTaskPlacement(q, t, r.Placement, &set); err != nil {
				return none, err
			}
		}
		if r.NotBefore != nil {
			nb, err := parseNotBefore(*r.NotBefore)
			if err != nil {
				return none, err
			}
			if !openTask[string(t.State)] {
				return none, fail(409, "Task is closed")
			}
			set.SetNotBefore, set.NotBefore = true, pgTime(nb)
		}
		if r.RepositoryId != nil {
			if !openTask[string(t.State)] {
				return none, fail(409, "Task is closed")
			}
			repo, err := validTaskRepository(q, t.ProjectID, *r.RepositoryId)
			if err != nil {
				return none, err
			}
			set.SetRepository, set.RepositoryID = true, repo
		}
		for _, f := range []struct {
			name string
			v    *string
			to   **string
		}{{"title", r.Title, &set.Title}, {"expectedOutcome", r.ExpectedOutcome, &set.ExpectedOutcome}, {"priority", r.Priority, &set.Priority}, {"resultDestination", r.ResultDestination, &set.ResultDestination}, {"liveCheck", r.LiveCheck, &set.LiveCheck}} {
			if f.v == nil {
				continue
			}
			v := *f.v
			if f.name == "priority" {
				var err error
				if v, err = priorityClass(v); err != nil {
					return none, err
				}
			} else if err := taskTextLimit(f.name, v); err != nil &&
				// Allow editing a legacy brief that already exceeds the current length limit.
				!(f.name == "expectedOutcome" && taskTextLimit(f.name, deref(t.ExpectedOutcome)) != nil) {
				return none, err
			}
			*f.to = &v
		}
		if set.LiveCheck != nil {
			*set.LiveCheck = strings.TrimSpace(*set.LiveCheck)
		}
		if set.Title != nil || set.ExpectedOutcome != nil || set.Priority != nil || set.ResultDestination != nil || set.LiveCheck != nil || set.SetNotBefore || set.SetRepository || set.SetPlacement {
			if err := q.db().TaskUpdateFields(q.ctx(), set); err != nil {
				return none, err
			}
			if err := taskEdited(q, t, "", set); err != nil {
				return none, err
			}
			if err := wakeTask(q, id); err != nil {
				return none, err
			}
			if set.SetNotBefore {
				var nb *time.Time
				if set.NotBefore.Valid {
					nb = &set.NotBefore.Time
				}
				if err := rescheduleTaskRecovery(q, t, nb); err != nil {
					return none, err
				}
				// A Problem continuation deferred to the old time is due again: it re-reads the new schedule.
				deferred, err := q.db().TaskDeferredProblemWakes(q.ctx(), id)
				if err != nil {
					return none, err
				}
				now := time.Now()
				for _, w := range deferred {
					if err := kitSchedule(q, taskWakeQueue, w, now); err != nil {
						return none, err
					}
				}
				if err := kitNotify(q, taskWakeQueue); err != nil {
					return none, err
				}
			}
		}
		return taskDetail(q, id)
	})
	for _, x := range []holdOp{{"task_hold", "hold"}, {"task_release", "release"}, {"task_cancel", "cancel"}} {
		transition := func(q *Request, r *contract.TaskHoldRequest) (contract.TaskDetail, error) {
			if !idOK(r.TaskId) {
				return contract.TaskDetail{}, fail(400, "Expected taskId")
			}
			if x.trig == "release" {
				if given, err := giveTaskBack(q, r.TaskId); err != nil {
					return contract.TaskDetail{}, err
				} else if given {
					return taskDetail(q, r.TaskId)
				}
			}
			if x.trig == "cancel" {
				if err := cancelTask(q, r.TaskId, deref(r.Reason)); err != nil {
					return contract.TaskDetail{}, err
				}
			} else if to, err := taskTransition(q, r.TaskId, x.trig, x.reason(r)); err != nil {
				return contract.TaskDetail{}, err
			} else if x.trig == "release" && to != "queued" {
				// A task held while waiting gets its wait reason back, as resume settles a paused one. A stop on the
				// forge also holds a task in progress, whose run can have ended meanwhile.
				if _, err := settleTask(q, r.TaskId, ""); err != nil {
					return contract.TaskDetail{}, err
				}
				if _, err := settleIdleTask(q, r.TaskId); err != nil {
					return contract.TaskDetail{}, err
				}
			}
			return taskDetail(q, r.TaskId)
		}
		if x.trig != "release" {
			op(x.name, transition)
			continue
		}
		op(x.name, func(q *Request, r *contract.TaskHoldRequest) (taskIntakeReply, error) {
			detail, err := transition(q, r)
			if err != nil {
				return taskIntakeReply{}, err
			}
			return taskIntakeDetail(detail), nil
		})
	}
	op("task_retry", taskRetry)
	op("task_dependency_set", taskDependencySet)
	op("task_get", func(q *Request, r *contract.TaskGetRequest) (contract.TaskDetail, error) {
		if !idOK(r.TaskId) {
			return contract.TaskDetail{}, fail(400, "Expected taskId")
		}
		detail, err := taskDetail(q, r.TaskId)
		if err != nil {
			return detail, err
		}
		detail.MergedChange, err = taskMergedChange(q, r.TaskId, detail.ProjectId)
		return detail, err
	})
	op("task_accept", func(q *Request, r *contract.TaskAcceptRequest) (contract.TaskDetail, error) {
		return settleDeliveredResult(q, r, false)
	})
	op("task_reopen", func(q *Request, r *contract.TaskReopenRequest) (contract.TaskDetail, error) {
		return settleDeliveredResult(q, r, true)
	})
	op("task_request_acceptance", func(q *Request, r *contract.TaskRequestAcceptanceRequest) (contract.TaskDetail, error) {
		var none contract.TaskDetail
		id := r.TaskId
		if !idOK(id) {
			return none, fail(400, "Expected taskId")
		}
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return none, err
		}
		t, err := taskLoad(q, id)
		if err != nil {
			return none, err
		}
		if t.State == db.TaskStatePaused {
			return none, errResumeBeforeAcceptance
		}
		if t.State != db.TaskStateInProgress && !taskCanReviewResult(t) {
			if t.State != db.TaskStateQueued {
				return none, fail(409, "Task is not in progress")
			}
			hasExec, err := taskHasLinkedExecution(q, id)
			if err != nil {
				return none, err
			}
			if hasExec {
				return none, fail(409, "Task is not in progress")
			}
			dep, err := openDependency(q, id)
			if err != nil {
				return none, err
			}
			if dep {
				return none, fail(409, "Task has an open blocking dependency")
			}
		}
		offer := acceptTask{ID: t.ID, Title: t.Title, ProjectID: t.ProjectID}
		offer.ReconcileMergeOriginals = len(r.ArtifactIds) >= 2 && mayWriteIn(q.person, deref(t.ProjectID)) && mayDecideTask(q, t.ID)
		var delivery *deliveryMergedPR
		if q.hubFleet != nil || q.agent != "" {
			offer.AutoAccept, delivery, err = requestedAutoAcceptance(q, t)
		}
		if err == nil {
			_, err = requestAcceptanceWithDelivery(q, offer, r.ArtifactIds, r.Text, actor(q, "operator"), delivery)
		}
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 && r.ArtifactIds == nil {
			pending, readErr := q.db().TaskHasPendingWork(q.ctx(), &id)
			if readErr != nil {
				return none, readErr
			}
			pr, gap, readErr := installedHumanOffer(q, t, pending)
			if readErr != nil {
				return none, readErr
			}
			if gap != "" {
				err = retainInstalledHumanOffer(q, t, pr, gap, actor(q, "operator"))
			}
		}
		if err != nil {
			return none, err
		}
		// The blocked continuation's Problem names this request as its control.
		if err := problemClose(q, taskRecoveryCause(t.ID, recoveryContinuationBlocked)); err != nil {
			return none, err
		}
		return taskDetail(q, id)
	})
	op("task_list", func(q *Request, r *contract.TaskListRequest) (contract.TaskListReply, error) {
		rs, err := q.db().TaskList(q.ctx(), db.TaskListParams{ProjectID: strPtr(r.ProjectId), State: strPtr(r.State)})
		if err != nil {
			return contract.TaskListReply{}, err
		}
		var ofPeople []string
		var stored []*string
		for _, t := range rs {
			if stored = append(stored, t.Task.CreatedBy, t.Task.AcceptedBy); strings.Contains(deref(t.Task.CreatedBy)+deref(t.Task.AcceptedBy), "@") {
				ofPeople = append(ofPeople, t.Task.ID)
			}
		}
		acts, err := outsideActs(q, ofPeople, nil, stored...)
		if err != nil {
			return contract.TaskListReply{}, err
		}
		var constrained []string
		for _, t := range rs {
			if jsonGiven(t.Task.Placement) {
				constrained = append(constrained, t.Task.ID)
			}
		}
		outcomes, err := taskOutcomes(q, constrained)
		if err != nil {
			return contract.TaskListReply{}, err
		}
		tasks := make([]contract.TaskListItem, 0, len(rs))
		for _, t := range rs {
			item := taskItem(t.Task, t.ExecutionCount, t.ExecutionsByState, t.OpenQuestions)
			if outcome := outcomes[item.Id]; outcome.State == "waiting" {
				item.WaitReason = outcome.Reason
			}
			item.CreatedBy = personOr(item.CreatedBy, acts, "task:"+item.Id+" created")
			item.AcceptedBy = personOr(item.AcceptedBy, acts, "task:"+item.Id+" completed")
			tasks = append(tasks, item)
		}
		return contract.TaskListReply{Tasks: tasks}, nil
	})
	op("task_take", func(q *Request, r *contract.TaskTakeRequest) (contract.TaskDetail, error) {
		var none contract.TaskDetail
		id := r.TaskId
		if !idOK(id) {
			return none, fail(400, "Expected taskId")
		}
		t, err := taskLoad(q, id)
		if err != nil {
			return none, err
		}
		p := q.person
		if p == nil || !mayAccessProjectID(p, deref(t.ProjectID)) {
			return none, fail(403, "Take needs a grant on the task project")
		}
		if deref(t.DirectedBy) != p.Email {
			if err := q.db().TaskSetDirector(q.ctx(), db.TaskSetDirectorParams{ID: id, DirectedBy: &p.Email, TakenFrom: t.DirectedBy}); err != nil {
				return none, err
			}
			if err := audit(q, "task:"+id, "directedBy", t.DirectedBy, p.Email, auditExtra{ProjectID: t.ProjectID}); err != nil {
				return none, err
			}
		}
		return taskDetail(q, id)
	})
	op("questions_list", func(q *Request, r *contract.QuestionsListRequest) (contract.QuestionsListReply, error) {
		mode := "list"
		if r.QuestionId != nil && (r.OwnerOnly == nil || !*r.OwnerOnly) {
			mode = "single"
		}
		includeEligibility := r.IncludeEligibility == nil || *r.IncludeEligibility
		obs.From(q.ctx()).Set("fleet.questions.read", mode)
		obs.From(q.ctx()).Set("fleet.questions.include_eligibility", strconv.FormatBool(includeEligibility))
		if err := excludeCheck(r.ExcludeProjectIds); err != nil {
			return contract.QuestionsListReply{}, err
		}
		if r.Limit != nil && *r.Limit <= 0 {
			return contract.QuestionsListReply{}, fail(400, "Expected positive integer limit")
		}
		if r.QuestionId != nil && !idOK(*r.QuestionId) {
			return contract.QuestionsListReply{}, fail(400, "Expected questionId")
		}
		if r.OwnerOnly != nil && *r.OwnerOnly {
			ids, err := dailySummaryOwnerQuestionIDs(q, r.ProjectIds, r.ExcludeProjectIds)
			if err != nil {
				return contract.QuestionsListReply{}, err
			}
			if len(ids) == 0 {
				return contract.QuestionsListReply{Questions: []contract.QuestionRow{}}, nil
			}
			qs, err := questionRows(q, db.TaskQuestionsParams{State: ptr("open"), PeopleOnly: true}, r.ProjectIds, r.ExcludeProjectIds, includeEligibility)
			if err != nil {
				return contract.QuestionsListReply{}, err
			}
			byID := make(map[string]contract.QuestionRow, len(qs))
			for _, row := range qs {
				byID[row.Id] = row
			}
			out := make([]contract.QuestionRow, 0, len(ids))
			for _, id := range ids {
				if row, ok := byID[id]; ok {
					out = append(out, row)
				}
			}
			return contract.QuestionsListReply{Questions: out}, nil
		}
		qs, err := questionRows(q, db.TaskQuestionsParams{ID: r.QuestionId, TaskID: strPtr(deref(r.TaskId)), BotID: strPtr(deref(r.BotId)), State: strPtr(deref(r.State)), Kind: strPtr(deref(r.Kind)), Lim: r.Limit,
			PeopleOnly: r.ForPeople != nil && *r.ForPeople, IncludeFailureTriage: r.IncludeFailureTriage != nil && *r.IncludeFailureTriage}, r.ProjectIds, r.ExcludeProjectIds, includeEligibility)
		return contract.QuestionsListReply{Questions: qs}, err
	})
	// Withdrawals preserve the actor and reason and schedule normal task settlement.
	op("questions_withdraw", func(q *Request, r *contract.QuestionsWithdrawRequest) (contract.QuestionsWithdrawReply, error) {
		out := contract.QuestionsWithdrawReply{Withdrawn: []string{}, Skipped: []contract.QuestionSkipped{}}
		if strings.TrimSpace(r.Reason) == "" || len([]rune(r.Reason)) > 4000 {
			return out, fail(400, "Expected reason")
		}
		if len(r.Ids) == 0 || len(r.Ids) > 1000 {
			return out, fail(400, "Expected 1 to 1000 ids")
		}
		var refused []string
		for _, id := range r.Ids {
			if !idOK(id) {
				return out, fail(400, "Expected question ids")
			}
			row, err := q.db().TaskQuestionForAnswer(q.ctx(), id)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return out, err
			}
			var triage bool
			if err == nil {
				data, decodeErr := recordMap(row.Data)
				if decodeErr != nil {
					return out, decodeErr
				}
				_, triage = data["taskFailureTriage"]
			}
			if err != nil || row.State != db.QuestionStateOpen || row.TombstonedAt != nil || triage {
				state := "unknown"
				if err == nil {
					state = string(row.State)
				}
				out.Skipped = append(out.Skipped, contract.QuestionSkipped{Id: id, State: state})
				continue
			}
			allowed, err := mayWithdrawQuestion(q, row)
			if err != nil {
				return out, err
			}
			if !allowed { // the others of the call are still withdrawn
				refused = append(refused, id)
				out.Skipped = append(out.Skipped, contract.QuestionSkipped{Id: id, State: string(row.State)})
				continue
			}
			by, at := actor(q, "operator"), nowMs()
			w := struct { // as lab_rating_withdraw records it
				Reason string `json:"reason"`
				Actor  string `json:"actor"`
				At     int64  `json:"at"`
			}{r.Reason, by, at}
			if _, err := questionTransition(q, id, questionEvent{To: "withdrawn", Withdrawal: jsonBytes(w)}); err != nil {
				return out, err
			}
			if err := audit(q, "question:"+id, "state", "open", "withdrawn", auditExtra{ProjectID: row.ProjectID, Reason: r.Reason}); err != nil {
				return out, err
			}
			out.Withdrawn = append(out.Withdrawn, id)
		}
		if len(refused) > 0 && len(out.Withdrawn) == 0 {
			return out, fail(403, "Question withdrawal is outside the caller’s authority: "+strings.Join(refused, ", "))
		}
		publish(q)
		return out, nil
	})
	op("questions_answer", func(q *Request, r *contract.QuestionsAnswerRequest) (contract.QuestionRow, error) {
		rec, err := submitQuestionAnswer(q, r.QuestionId, r.Answer, questionSubmission{r.QuestionVersion, r.ReworkNote, r.ArtifactIds})
		if err != nil {
			return contract.QuestionRow{}, err
		}
		return questionRow(q, "", rawText(recOf(rec)["id"]))
	})
	op("executions_list", func(q *Request, r *contract.ExecutionsListRequest) (contract.ExecutionsListReply, error) {
		if span := obs.From(q.ctx()); span != nil {
			var filters []string
			for _, filter := range []struct {
				name string
				set  bool
			}{
				{"after", r.After != nil},
				{"botId", r.BotId != nil},
				{"excludeProjectIds", r.ExcludeProjectIds != nil},
				{"needsYou", r.NeedsYou != nil},
				{"parentExecutionId", r.ParentExecutionId != nil},
				{"problem", r.Problem != nil},
				{"projectId", r.ProjectId != nil},
				{"projectIds", r.ProjectIds != nil},
				{"sessionId", r.SessionId != nil},
				{"system", r.System != nil},
				{"taskId", r.TaskId != nil},
			} {
				if filter.set {
					filters = append(filters, filter.name)
				}
			}
			limit := "unbounded"
			if r.Limit != nil {
				limit = strconv.FormatInt(*r.Limit, 10)
			}
			span.Set("fleet.executions_list.filters", firstString(strings.Join(filters, ","), "none"))
			span.Set("fleet.executions_list.limit", limit)
		}
		return executionsPage(q, *r)
	})
	op("task_page", func(q *Request, r *contract.TaskPageRequest) (contract.TaskPageReply, error) {
		var raw struct {
			Filter json.RawMessage `json:"filter"`
		}
		json.Unmarshal(q.body, &raw)
		return taskPage(q, r, raw.Filter)
	})
	op("task_derived_check", func(q *Request, _ *contract.TaskDerivedCheckRequest) (contract.TaskDerivedCheckReply, error) {
		n, err := q.db().TaskCount(q.ctx())
		if err != nil {
			return contract.TaskDerivedCheckReply{}, err
		}
		d, err := q.db().TaskDerivedDrift(q.ctx())
		if err != nil {
			return contract.TaskDerivedCheckReply{}, err
		}
		out := contract.TaskDerivedCheckReply{Checked: n}
		return out, json.Unmarshal(d, &out.Drifted)
	})
}

// questionRow: one question row as its contract type (404 when the row is not in the caller's scope); taskID, when set,
// must be its task.
func questionRow(q *Request, taskID, id string) (contract.QuestionRow, error) {
	rs, err := questionRows(q, db.TaskQuestionsParams{ID: &id, TaskID: strPtr(taskID)}, nil, nil, true)
	if err != nil {
		return contract.QuestionRow{}, err
	}
	if len(rs) == 0 {
		return contract.QuestionRow{}, errNotFound
	}
	return rs[0], nil
}

// idOK: a record id argument: non-empty, at most 200 characters (strArg's rule).
func idOK(id string) bool { return id != "" && len([]rune(id)) <= 200 }

// rawAny: an optional request field as a record value (nil when absent).
func rawAny(m json.RawMessage) any {
	if len(m) == 0 {
		return nil
	}
	var v any
	json.Unmarshal(m, &v)
	return v
}

// findQuestion: the question id of the task as its row, nil when it is not one.
func findQuestion(q *Request, taskID, id string) (any, error) {
	rs, err := questionRows(q, db.TaskQuestionsParams{ID: &id, TaskID: strPtr(taskID)}, nil, nil, true)
	if err != nil || len(rs) == 0 {
		return nil, err
	}
	return rs[0], nil
}

const deliveryActor = "fleet:delivery"

var (
	ghPRRefPattern     = regexp.MustCompile(`(?i)https?://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/(\d+)`)
	ghShortRefPattern  = regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#(\d+)\b`)
	landingWaitPattern = regexp.MustCompile(`(?im)^\s*(?:[-*]\s*)?landing:\s*wait\b`)
)

type deliveryProjectPolicy struct {
	repos                map[string]bool
	autoAccept           bool
	autoAcceptConfigured bool
	visualByPerson       bool // only a person accepts a visible result
	visualConditions     string
}

type taskCompletionReq struct {
	ResultOnly  bool   `json:"resultOnly"`
	AutoAccept  *bool  `json:"autoAccept"`
	Acceptance  string `json:"acceptance"`
	PrNumber    *int64 `json:"prNumber"`
	PullRequest any    `json:"pullRequest"`
	PrURL       string `json:"prUrl"`
	Branch      string `json:"branch"`
	LiveCheck   any    `json:"liveCheck"`
	Experiment  bool   `json:"experiment"`
	// RequiredCapabilities names tools a run needs; "browser" places runs only where project-browser is granted.
	RequiredCapabilities []string `json:"requiredCapabilities"`
	// Preserved legacy array entries require policy correction before acceptance.
	LegacyRequirements json.RawMessage `json:"legacyRequirements,omitempty"`
}

type taskDeliveryMatch struct {
	taskID    string
	projectID string
	pr        deliveryMergedPR
}

type deliveryPRRef struct {
	repo   string
	number int64
}

func findTaskDeliveryMatches(q *Request, delivered []deliveryMergedPR) ([]taskDeliveryMatch, error) {
	candidates, err := q.db().TaskDeliveryCandidates(q.ctx())
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	taskIDs := make([]string, len(candidates))
	for i, c := range candidates {
		taskIDs[i] = c.ID
	}
	sessions, err := q.db().TaskDeliverySessions(q.ctx(), taskIDs)
	if err != nil {
		return nil, err
	}
	forgeRefs, err := q.db().TaskDeliveryForgeRefs(q.ctx(), taskIDs)
	if err != nil {
		return nil, err
	}
	sessionsByTask := map[string][]string{}
	for _, s := range sessions {
		ownerTask := ""
		if s.TaskID != "" {
			ownerTask = s.TaskID
		} else if len(s.ExecTaskIds) == 1 {
			ownerTask = s.ExecTaskIds[0]
		}
		if ownerTask != "" {
			sessionsByTask[ownerTask] = append(sessionsByTask[ownerTask], s.SessionID)
		}
	}
	forgeByTask := map[string][]db.TaskDeliveryForgeRefsRow{}
	for _, r := range forgeRefs {
		forgeByTask[r.TaskID] = append(forgeByTask[r.TaskID], r)
	}
	publications, err := q.db().DeliveryReplacementPublications(q.ctx(), nil)
	if err != nil {
		return nil, err
	}
	currentByTask := map[string]*db.DeliveryReplacementPublicationsRow{}
	for i := range publications {
		currentByTask[publications[i].TaskID] = &publications[i]
	}
	policies := map[string]deliveryProjectPolicy{}
	var matches []taskDeliveryMatch
	for _, t := range candidates {
		pol, ok := policies[t.ProjectID]
		if !ok {
			pol = deliveryPolicyForProject(q, t.ProjectID)
			policies[t.ProjectID] = pol
		}
		pr, matched := matchTaskDeliveryObservations(t, pol, sessionsByTask[t.ID], forgeByTask[t.ID], currentByTask[t.ID], delivered)
		if !matched {
			continue
		}
		matches = append(matches, taskDeliveryMatch{taskID: t.ID, projectID: t.ProjectID, pr: pr})
	}
	return matches, nil
}

func deliveryPolicyForProject(q *Request, projectID string) deliveryProjectPolicy {
	out := deliveryProjectPolicy{repos: map[string]bool{}}
	if projectID == "" {
		return out
	}
	raw := projectSettingsOf(q, projectID)
	if raw == nil {
		return out
	}
	var settings struct {
		Repos []struct {
			Remote string `json:"remote"`
			Forge  string `json:"forge"`
			Host   string `json:"host"`
		} `json:"repos"`
		Integration struct {
			Mode             string `json:"mode"`
			AutoMerge        bool   `json:"autoMerge"`
			AutoAccept       *bool  `json:"autoAccept"`
			VisualAcceptance string `json:"visualAcceptance"`
			VisualConditions string `json:"visualConditions"`
		} `json:"integration"`
	}
	jsonRoundTrip(raw, &settings)
	for _, r := range settings.Repos {
		if ref, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host); ok {
			out.repos[strings.ToLower(ref.Host+"/"+ref.Slug)] = true
		} else if m := githubRemote.FindStringSubmatch(r.Remote); len(m) >= 3 {
			out.repos[strings.ToLower("github.com/"+m[1]+"/"+m[2])] = true
		}
	}
	out.visualByPerson, out.visualConditions = settings.Integration.VisualAcceptance == "person", settings.Integration.VisualConditions
	out.autoAccept = settings.Integration.Mode == "pr" && settings.Integration.AutoMerge
	if settings.Integration.AutoAccept != nil {
		out.autoAccept = *settings.Integration.AutoAccept
		out.autoAcceptConfigured = true
	}
	return out
}

func matchTaskDeliveredPR(
	t db.TaskDeliveryCandidatesRow,
	pol deliveryProjectPolicy,
	sessionIDs []string,
	forgeRefs []db.TaskDeliveryForgeRefsRow,
	delivered []deliveryMergedPR,
) (deliveryMergedPR, bool) {
	return matchTaskDeliveryObservations(t, pol, sessionIDs, forgeRefs, nil, delivered)
}

func matchTaskDeliveryObservations(
	t db.TaskDeliveryCandidatesRow,
	pol deliveryProjectPolicy,
	sessionIDs []string,
	forgeRefs []db.TaskDeliveryForgeRefsRow,
	current *db.DeliveryReplacementPublicationsRow,
	delivered []deliveryMergedPR,
) (deliveryMergedPR, bool) {
	var req taskCompletionReq
	validRequirements := true
	if len(t.CompletionRequirements) > 0 {
		cr, err := normalizeCompletionRequirements(t.CompletionRequirements)
		validRequirements = err == nil && json.Unmarshal(cr, &req) == nil && len(req.LegacyRequirements) == 0
	}
	var destRefs []deliveryPRRef
	destRefs = append(destRefs, explicitPRRefs(t.ResultDestination)...)
	destRefs = append(destRefs, explicitPRRefs(req.PrURL)...)
	if s, ok := req.PullRequest.(string); ok {
		destRefs = append(destRefs, explicitPRRefs(s)...)
	}
	slices.SortFunc(destRefs, func(a, b deliveryPRRef) int {
		if a.repo != b.repo {
			return strings.Compare(a.repo, b.repo)
		}
		return cmp.Compare(a.number, b.number)
	})
	destRefs = slices.Compact(destRefs)
	inferred := validRequirements && len(destRefs) == 0 &&
		req.PrNumber == nil && req.PullRequest == nil && req.PrURL == "" && req.Branch == "" &&
		!strings.Contains(t.ResultDestination, "/-/merge_requests/")
	var matched []deliveryMergedPR
	for _, pr := range delivered {
		if current != nil {
			ref, err := url.Parse(pr.URL)
			if err != nil || !strings.EqualFold(ref.Hostname(), current.Host) || !strings.EqualFold(pr.Repo, current.Repo) ||
				pr.Number != current.Number ||
				!strings.EqualFold(pr.HeadSHA, current.HeadSha) && !rebasedPublishedMerge(pr, current.Branch, current.HeadSha) {
				continue
			}
		}
		if prMatchesTask(t, req, pol, destRefs, sessionIDs, forgeRefs, pr, inferred && current != nil) {
			matched = append(matched, pr)
		}
	}
	if slices.ContainsFunc(matched, func(pr deliveryMergedPR) bool { return pr.Stage != "closed" }) {
		matched = slices.DeleteFunc(matched, func(pr deliveryMergedPR) bool { return pr.Stage == "closed" })
	}
	if len(matched) == 0 {
		return deliveryMergedPR{}, false
	}
	if len(matched) > 1 && inferred {
		if last, ok := latestSequentialGitLabMerge(matched, sessionIDs); ok {
			return last, true
		}
	}
	if len(matched) > 1 || len(destRefs) > 1 {
		// Keep an explicit decision for competing matches. No one member can stand for the others.
		sort.Slice(matched, func(i, j int) bool { return matched[i].URL < matched[j].URL })
		conflict := matched[0]
		conflict.Stage, conflict.Delivered = "ambiguous", false
		return conflict, true
	}
	return matched[0], true
}

// GitLab can rebase the published branch as it merges (fast-forward with no merge_commit_sha), so the merged
// head differs from the last publication. Only a merge of the same request and branch whose patch equals the
// published one links (markGitLabRebasedPatches). On GitHub the head moves only by a push, so it never links;
// an open request with a moved head never links either (T-CBZ-188: !256 merged at a rebased head).
func rebasedPublishedMerge(pr deliveryMergedPR, branch, head string) bool {
	return gitLabMerge(pr) && branch != "" && pr.Branch == branch && pr.Stage != "closed" && pr.Stage != "ambiguous" &&
		pr.gitLabPatchSame && strings.EqualFold(pr.gitLabPatchFrom, head)
}

// rebasedMergeMismatches raises a Problem for each task whose current publication merged at a moved head
// with different content. The task keeps waiting for delivery proof.
func rebasedMergeMismatches(q *Request, delivered []deliveryMergedPR) error {
	var moved []deliveryMergedPR
	for _, pr := range delivered {
		if gitLabMerge(pr) && pr.gitLabPatchFrom != "" && !pr.gitLabPatchSame {
			moved = append(moved, pr)
		}
	}
	if len(moved) == 0 {
		return nil
	}
	publications, err := q.db().DeliveryReplacementPublications(q.ctx(), nil)
	if err != nil {
		return err
	}
	for _, pub := range publications {
		for _, pr := range moved {
			ref, err := url.Parse(pr.URL)
			if err != nil || !strings.EqualFold(ref.Hostname(), pub.Host) || !strings.EqualFold(pr.Repo, pub.Repo) ||
				pr.Number != pub.Number || pr.Branch != pub.Branch || !strings.EqualFold(pr.gitLabPatchFrom, pub.HeadSha) {
				continue
			}
			t, err := taskLoad(q, pub.TaskID)
			if errors.Is(err, errNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if err := problemRaise(q, "delivery-observer", Problem{
				Cause: rebasedMergeMismatchCause(t.ID), ProjectID: deref(t.ProjectID), RefreshText: true,
				KeepClosed: true, Count: 1, // One merge is one occurrence, however many passes see it.
				Text: fmt.Sprintf("Merged content differs from the reviewed head: %s merged at %s, reviewed head %s (%s). "+
					"The task waits for delivery proof; review the merged change and accept or reopen the task.",
					pr.URL, pr.HeadSHA, pub.HeadSha, firstString(pr.gitLabPatchReason, "patch differs")),
				Data: map[string]string{"taskId": t.ID, "url": pr.URL, "mergedHead": pr.HeadSHA, "reviewedHead": pub.HeadSha},
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func rebasedMergeMismatchCause(taskID string) string { return "delivery-merged-content:" + taskID }

// A task branch can be reused after its MR merges. Disjoint intervals on the
// same source and target identify successive deliveries of that branch.
func latestSequentialGitLabMerge(matched []deliveryMergedPR, sessionIDs []string) (deliveryMergedPR, bool) {
	first := matched[0]
	repository, _, ok := strings.Cut(first.URL, "/-/merge_requests/")
	if !ok || first.gitLabSource <= 0 || first.gitLabTarget == "" || !slices.Contains(sessionIDs, branchSession(first.Branch)) {
		return deliveryMergedPR{}, false
	}
	type interval struct {
		pr             deliveryMergedPR
		opened, merged time.Time
	}
	series := make([]interval, 0, len(matched))
	for _, pr := range matched {
		repo, _, ok := strings.Cut(pr.URL, "/-/merge_requests/")
		if !ok || repo != repository || pr.Repo != first.Repo || pr.Branch != first.Branch ||
			pr.gitLabSource != first.gitLabSource || pr.gitLabTarget != first.gitLabTarget ||
			!pr.Delivered || pr.Stage != string(contract.DeliveryStageMerged) {
			return deliveryMergedPR{}, false
		}
		opened, openErr := time.Parse(time.RFC3339Nano, pr.OpenedAt)
		merged, mergeErr := time.Parse(time.RFC3339Nano, pr.MergedAt)
		if openErr != nil || mergeErr != nil || merged.Before(opened) {
			return deliveryMergedPR{}, false
		}
		series = append(series, interval{pr, opened, merged})
	}
	slices.SortFunc(series, func(a, b interval) int { return a.opened.Compare(b.opened) })
	for i := 1; i < len(series); i++ {
		if !series[i].opened.After(series[i-1].merged) {
			return deliveryMergedPR{}, false
		}
	}
	return series[len(series)-1].pr, true
}

func deliveryRepositoryAllowed(pol deliveryProjectPolicy, pr deliveryMergedPR) bool {
	ref, err := url.Parse(pr.URL)
	return err == nil && ref.Scheme == "https" && ref.User == nil && pol.repos[strings.ToLower(ref.Hostname()+"/"+pr.Repo)]
}

func prMatchesTask(
	t db.TaskDeliveryCandidatesRow,
	req taskCompletionReq,
	pol deliveryProjectPolicy,
	destRefs []deliveryPRRef,
	sessionIDs []string,
	forgeRefs []db.TaskDeliveryForgeRefsRow,
	pr deliveryMergedPR,
	managedMatch bool,
) bool {
	if pr.Number <= 0 || !validCommitSHA(pr.HeadSHA) || pr.Delivered && !validCommitSHA(pr.MergeSHA) ||
		!deliveryRepositoryAllowed(pol, pr) {
		return false
	}
	if managedMatch {
		return true // The exact managed publication supplies the task link.
	}
	if s, _ := req.PullRequest.(string); pr.URL == strings.TrimSpace(t.ResultDestination) || pr.URL == strings.TrimSpace(req.PrURL) || pr.URL == strings.TrimSpace(s) {
		return true
	}
	if strings.HasPrefix(strings.TrimSpace(req.PrURL), "https://") && len(destRefs) == 0 {
		return false
	}
	if len(destRefs) > 0 {
		return strings.HasPrefix(pr.URL, "https://github.com/") && slices.ContainsFunc(destRefs, func(ref deliveryPRRef) bool {
			return strings.EqualFold(ref.repo, pr.Repo) && ref.number == pr.Number
		})
	}
	if (req.PrNumber != nil || req.PullRequest != nil) && len(pol.repos) != 1 {
		return false
	}
	if req.PrNumber != nil && *req.PrNumber == pr.Number {
		return true
	}
	switch v := req.PullRequest.(type) {
	case float64:
		if int64(v) == pr.Number {
			return true
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(v, "#")), 10, 64); err == nil && n == pr.Number {
			return true
		}
	}
	mergedAt, err := time.Parse(time.RFC3339, pr.MergedAt)
	mergedAfterTask := pr.MergedAt == "" && !pr.Delivered && pr.Stage != string(contract.DeliveryStageMerged) ||
		err == nil && !mergedAt.Before(t.CreatedAt)
	if req.Branch != "" && pr.Branch == req.Branch && mergedAfterTask {
		return true
	}
	for _, f := range forgeRefs {
		if !strings.EqualFold(f.Repo, pr.Repo) {
			continue
		}
		if f.HeadSha != "" && pr.HeadSHA != "" && f.HeadSha == pr.HeadSHA {
			return true
		}

	}
	if !mergedAfterTask {
		return false
	}
	if pr.Branch != "" {
		for _, sid := range sessionIDs {
			if sid != "" && (pr.Branch == sid || strings.HasSuffix(pr.Branch, "/"+sid)) {
				return true
			}
		}
	}
	return false
}

func explicitPRRefs(text string) []deliveryPRRef {
	if text == "" {
		return nil
	}
	var out []deliveryPRRef
	for _, m := range ghPRRefPattern.FindAllStringSubmatch(text, -1) {
		if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
			out = append(out, deliveryPRRef{repo: m[1], number: n})
		}
	}
	for _, m := range ghShortRefPattern.FindAllStringSubmatch(text, -1) {
		if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
			out = append(out, deliveryPRRef{repo: m[1], number: n})
		}
	}
	return out
}

func deliveryRejectedEarlier(q *Request, taskID, executionID string, pr deliveryMergedPR) (bool, error) {
	rows, err := q.db().TaskDeliveryRejections(q.ctx(), taskID)
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if executionID != "" && r.ExecutionID == executionID {
			return true, nil
		}
		var data questionData
		if json.Unmarshal(r.Data, &data) != nil || data.Delivery == nil {
			mergedAt, err := time.Parse(time.RFC3339, pr.MergedAt)
			if err != nil || r.AnsweredAt == nil || !mergedAt.After(*r.AnsweredAt) {
				return true, nil // Older evidence cannot establish that the offered result is different.
			}
			continue
		}
		if sameRejectedDelivery(*data.Delivery, pr) {
			return true, nil
		}
	}
	return false, nil
}

func sameRejectedDelivery(a, b deliveryMergedPR) bool {
	return a.Repo == b.Repo && a.Number == b.Number && a.HeadSHA == b.HeadSHA &&
		(a.URL == "" || b.URL == "" || strings.EqualFold(urlHost(a.URL), urlHost(b.URL)))
}

// holdOp: a hold, release or cancel operation; a hold and a cancel take a reason.
type holdOp struct{ name, trig string }

func (x holdOp) reason(r *contract.TaskHoldRequest) string {
	if x.trig == "hold" {
		return deref(r.Reason)
	}
	return ""
}

// liveCheckWriteChanges: whether TaskUpdateFields with this live check alters the row: "" removes the
// key (a change only when it exists), text sets it as a string (a boolean or other text differs).
func liveCheckWriteChanges(t db.Task, written string) bool {
	var policy struct {
		LiveCheck json.RawMessage `json:"liveCheck"`
	}
	if cr, err := normalizeCompletionRequirements(t.CompletionRequirements); err == nil {
		_ = json.Unmarshal(cr, &policy)
	}
	present := len(policy.LiveCheck) != 0
	if written == "" {
		return present
	}
	var v string
	return !present || json.Unmarshal(policy.LiveCheck, &v) != nil || v != written
}
