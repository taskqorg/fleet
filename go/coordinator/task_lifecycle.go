package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

const (
	taskWakeQueue            = "task-lifecycle"
	taskWakeCohort           = 48
	taskLifecycleAuditPeriod = time.Minute

	recoveryContinuationBlocked = "continuation_blocked"
	recoveryRetryRefused        = "retry_refused"
	legacyRecoveryDeadline      = "recovery_deadline"
)

var (
	taskWakeOverdueAfter = 30 * time.Second
	taskWakeLockTimeout  = 15 * time.Second
)

func init() {
	kitRegister(&kitQueue{
		Name: taskWakeQueue, Period: 5 * time.Second, Limit: taskWakeCohort,
		Due: taskWakesDue, Step: applyTaskWake,
		Retry: kitRetry{
			Table: "task_wake", Key: "id", Guard: "disposition IS NULL AND revision=$5 AND attempts=$2-1",
			Class: func(error) string { return "task wake reconciliation failed" },
		},
	})
	onStart(func(ctx context.Context, a *App) {
		a.ensureRuntime()
		everyWake(ctx, "task-lifecycle-audit", taskLifecycleAuditPeriod, a.taskStallWake, true, func(ctx context.Context, _ bool) error {
			return runTaskLifecycleAudit(ctx, func(ctx context.Context) error {
				return terminalTaskLinksBacklog(ctx, a, terminalLinksBacklogTask)
			}, [8]func(context.Context) error{
				func(ctx context.Context) error { return auditTaskBlockers(ctx, a) },
				func(ctx context.Context) error { return auditAutomaticDeadlines(ctx, a) },
				func(ctx context.Context) error {
					return auditTaskLiveness(ctx, a, time.Now())
				},
				func(ctx context.Context) error { return auditWorkStalls(ctx, a, time.Now()) },
				func(ctx context.Context) error { return auditTaskLifecycle(ctx, a) },
				func(ctx context.Context) error { return auditClosedConversations(ctx, a) },
				func(ctx context.Context) error { return auditDesignPictures(ctx, a, time.Now()) },
				func(ctx context.Context) error { return auditTaskRunBudgets(ctx, a) },
			})
		})
	})
}

// runTaskLifecycleAudit preserves the backlog gate and the ordered, non-short-circuiting phases.
func runTaskLifecycleAudit(ctx context.Context, backlog func(context.Context) error, phases [8]func(context.Context) error) error {
	if err := traceLifecyclePhase(ctx, taskAuditTerminalLinkBacklog, backlog); err != nil {
		return fmt.Errorf("terminal task links backlog: %w", err)
	}
	return errors.Join(
		traceLifecyclePhase(ctx, taskAuditBlockers, phases[0]),
		traceLifecyclePhase(ctx, taskAuditAutomaticDeadlines, phases[1]),
		traceLifecyclePhase(ctx, taskAuditLiveness, phases[2]),
		traceLifecyclePhase(ctx, taskAuditWorkStalls, phases[3]),
		traceLifecyclePhase(ctx, taskAuditWakeReconciliation, phases[4]),
		traceLifecyclePhase(ctx, taskAuditClosedConversations, phases[5]),
		traceLifecyclePhase(ctx, taskAuditDesignPictures, phases[6]),
		traceLifecyclePhase(ctx, taskAuditRunBudgets, phases[7]),
	)
}

type taskLifecycleAuditPhase uint8

const (
	taskAuditTerminalLinkBacklog taskLifecycleAuditPhase = iota
	taskAuditBlockers
	taskAuditAutomaticDeadlines
	taskAuditLiveness
	taskAuditWorkStalls
	taskAuditWakeReconciliation
	taskAuditClosedConversations
	taskAuditDesignPictures
	taskAuditRunBudgets
)

type taskLifecycleAuditPhaseKey struct{}

func (p taskLifecycleAuditPhase) label() string {
	names := [...]string{
		taskAuditTerminalLinkBacklog: "terminal-link-backlog",
		taskAuditBlockers:            "blockers",
		taskAuditAutomaticDeadlines:  "automatic-deadlines",
		taskAuditLiveness:            "liveness",
		taskAuditWorkStalls:          "work-stalls",
		taskAuditWakeReconciliation:  "wake-reconciliation",
		taskAuditClosedConversations: "closed-conversations",
		taskAuditDesignPictures:      "design-pictures",
		taskAuditRunBudgets:          "run-budgets",
	}
	if int(p) >= len(names) {
		return ""
	}
	return names[p]
}

type taskLifecycleGlobalHoldKey struct{}

type taskLifecycleGlobalHolds struct {
	duration time.Duration
	count    int
	unknown  int
}

// recordTaskLifecycleGlobalHold receives the existing client-side lock and settlement timestamps.
// A failed transaction lacks the successful settlement boundary needed for the duration.
func recordTaskLifecycleGlobalHold(ctx context.Context, acquired, settled time.Time, err error) {
	holds, _ := ctx.Value(taskLifecycleGlobalHoldKey{}).(*taskLifecycleGlobalHolds)
	if holds == nil {
		return
	}
	if err != nil {
		holds.unknown++
		return
	}
	holds.duration += settled.Sub(acquired)
	holds.count++
}

// traceLifecyclePhase records elapsed time; the enclosing pass retains error handling.
func traceLifecyclePhase(ctx context.Context, phase taskLifecycleAuditPhase, fn func(context.Context) error) error {
	ctx = context.WithValue(ctx, taskLifecycleAuditPhaseKey{}, phase)
	if spanStore == nil || obs.From(ctx) == nil {
		return fn(ctx)
	}
	// Keep the caller's span context so nested work cannot attach task data or errors to the phase.
	_, span := obs.Start(ctx, "task-lifecycle."+phase.label(), obs.KindInternal)
	var holds *taskLifecycleGlobalHolds
	if phase == taskAuditRunBudgets {
		// The run-budget audit writes candidates sequentially and waits for each settlement.
		holds = &taskLifecycleGlobalHolds{}
		ctx = context.WithValue(ctx, taskLifecycleGlobalHoldKey{}, holds)
	}
	err := fn(ctx)
	if holds != nil {
		span.Set("fleet.task_lifecycle.global_hold_ns", strconv.FormatInt(holds.duration.Nanoseconds(), 10))
		span.Set("fleet.task_lifecycle.global_hold_count", strconv.Itoa(holds.count))
		span.Set("fleet.task_lifecycle.global_hold_unknown", strconv.Itoa(holds.unknown))
	}
	span.End(nil)
	return err
}

func taskWakesDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rows, err := q.db().TaskWakeDue(q.ctx(), db.TaskWakeDueParams{DueAt: now, Limit: int32(limit)})
	var claims []*kitClaim
	for _, r := range rows {
		c := &kitClaim{Key: r.ID, Attempts: int(r.Attempts), Guard: []any{r.Revision}, DueAt: r.NextAttemptAt}
		if now.Sub(r.NextAttemptAt) > taskWakeOverdueAfter {
			c.WaitLock = taskWakeLockTimeout
		}
		claims = append(claims, c)
	}
	return claims, err
}

func wakeTask(q *Request, id string) error {
	return wakeTaskAt(q, id, time.Now())
}

func wakeTaskAt(q *Request, id string, at time.Time) error {
	if err := q.db().TaskWakeDirty(q.ctx(), id); err != nil {
		return err
	}
	if err := kitSchedule(q, taskWakeQueue, "task:"+id, at); err != nil {
		return err
	}
	return kitNotify(q, taskWakeQueue)
}

func wakeBlocker(q *Request, id string) error {
	if err := q.db().TaskWakeBlocker(q.ctx(), id); err != nil {
		return err
	}
	if err := kitSchedule(q, taskWakeQueue, "blocker:"+id, time.Now()); err != nil {
		return err
	}
	return kitNotify(q, taskWakeQueue)
}

func auditAutomaticDeadlines(ctx context.Context, a *App) error {
	now := time.Now()
	var ids []string
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ids, err = q.db().TaskAutomaticOverdue(q.ctx(), taskWakeCohort)
		return err
	}); err != nil {
		return err
	}
	var stops error
	for _, id := range ids {
		stops = errors.Join(stops, a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return stopAutomaticTurn(q, now, id, now, false)
		}))
	}
	return stops
}

// auditTaskLifecycle starts from source facts and repairs missing custody. The work kit still owns admission.
func auditTaskLifecycle(ctx context.Context, a *App) error {
	var answers, tasks, inactive []string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		answers, err = q.db().TaskWakeAuditAnswers(q.ctx(), taskWakeCohort)
		if err != nil {
			return err
		}
		tasks, err = q.db().TaskWakeAuditTasks(q.ctx(), db.TaskWakeAuditTasksParams{
			Lim: taskWakeCohort, RecoveryWindowSeconds: int32(recoveryWindow / time.Second),
		})
		if err != nil {
			return err
		}
		inactive, err = walkingIndex(q, func() ([]string, error) { return q.db().TaskInactiveInProgress(q.ctx(), taskWakeCohort) })
		return err
	}); err != nil {
		return errors.Join(err, auditStaleLifecycleDecisions(ctx, a))
	}
	failed := errors.Join(auditStaleLifecycleDecisions(ctx, a), auditReservationStalls(ctx, a))
	for _, id := range inactive {
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			_, err := settleTask(q, id, "")
			if errors.Is(err, errNotFound) {
				return nil
			}
			return err
		}))
	}
	if len(answers)+len(tasks) > 0 {
		log.Printf("task lifecycle audit: missing wakes for %d answers and %d tasks (bounded scan)", len(answers), len(tasks))
	}
	if len(tasks) > 0 {
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL}, restoreMissedTaskDeliveries))
	}
	for _, id := range answers {
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if err := q.db().TaskWakeAnswer(q.ctx(), id); err != nil {
				return err
			}
			return kitNotify(q, taskWakeQueue)
		}))
	}
	for _, id := range tasks {
		failed = errors.Join(failed, a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return wakeTask(q, id)
		}))
	}
	return failed
}

func auditStaleLifecycleDecisions(ctx context.Context, a *App) error {
	err := runPassItems(ctx, a, "stale-lifecycle-decisions", &a.staleDecisionCursor, taskWakeCohort, []string{GLOBAL},
		func(q *Request, page *passCursor) ([]db.StaleLifecycleDecisionsRow, error) {
			if page.after == 0 {
				through, err := q.db().LifecycleDecisionSweepEnd(q.ctx())
				if err != nil {
					return nil, err
				}
				page.through = through
			}
			return q.db().StaleLifecycleDecisions(q.ctx(), db.StaleLifecycleDecisionsParams{
				AfterSeq: page.after, ThroughSeq: &page.through, Lim: ptr(int32(taskWakeCohort)), AuditDelivery: true,
			})
		},
		func(row db.StaleLifecycleDecisionsRow) (int64, string) { return row.Seq, row.ID },
		func(q *Request, row db.StaleLifecycleDecisionsRow) error {
			return withdrawStaleLifecycleDecisions(q, db.StaleLifecycleDecisionsParams{DecisionID: &row.ID, AuditDelivery: true})
		})
	closeErr := runPassItems(ctx, a, "resolved-workflow-problems", &a.staleDeliveryProblemCursor, taskWakeCohort, []string{GLOBAL},
		func(q *Request, page *passCursor) ([]db.ResolvedWorkflowProblemsRow, error) {
			if page.after == 0 {
				through, err := q.db().ProblemSweepEnd(q.ctx())
				if err != nil {
					return nil, err
				}
				page.through = through
			}
			return q.db().ResolvedWorkflowProblems(q.ctx(), db.ResolvedWorkflowProblemsParams{
				AfterSeq: page.after, ThroughSeq: &page.through, Lim: int32(taskWakeCohort),
			})
		},
		func(row db.ResolvedWorkflowProblemsRow) (int64, string) { return row.Seq, row.ID },
		func(q *Request, row db.ResolvedWorkflowProblemsRow) error {
			rows, err := q.db().ResolvedWorkflowProblems(q.ctx(), db.ResolvedWorkflowProblemsParams{
				ProblemID: &row.ID, Lim: 1,
			})
			if err != nil || len(rows) == 0 {
				return err
			}
			if rows[0].Terminal {
				return problemsClear(q, []string{row.ID}, "The task reached a terminal state.")
			}
			return problemsClear(q, []string{row.ID}, "An existing task recovery Problem tracks the same delivery verification blocker.")
		})
	return errors.Join(err, closeErr)
}

// A host inventory cannot name a conversation whose worktree is already gone.
func auditClosedConversations(ctx context.Context, a *App) (err error) {
	ctx, span := obs.Start(ctx, "task-lifecycle.archive-page", obs.KindInternal)
	span.Set("fleet.archive.from_seq", fmt.Sprint(a.archiveCursor.after))
	defer func() {
		span.Set("fleet.archive.after_seq", fmt.Sprint(a.archiveCursor.after))
		span.End(err)
	}()
	return runPassItems(ctx, a, "closed-task-conversations", &a.archiveCursor, taskWakeCohort, []string{GLOBAL},
		func(q *Request, page *passCursor) ([]db.OpenConversationPageRow, error) {
			if page.after == 0 {
				through, err := q.db().ClosedConversationSweepEnd(q.ctx())
				if err != nil {
					return nil, err
				}
				page.through = through
			}
			span.Set("fleet.archive.through_seq", fmt.Sprint(page.through))
			return q.db().OpenConversationPage(q.ctx(), db.OpenConversationPageParams{
				AfterSeq: page.after, ThroughSeq: page.through, PageSize: taskWakeCohort,
			})
		},
		func(row db.OpenConversationPageRow) (int64, string) { return row.Seq, row.ID },
		func(q *Request, row db.OpenConversationPageRow) error {
			if busy, err := trySessionLock(q, row.ID); err != nil || busy {
				return err
			}
			rows, err := q.db().InventorySessions(q.ctx(), []string{row.ID})
			if err != nil {
				return err
			}
			if r := rows[0]; r.TaskTerminal && !r.Archived {
				_, err = inventoryTeardownOf(q, "", r, nil, false, nil, 0, nil)
			}
			return err
		})
}

func withdrawStaleLifecycleDecisions(q *Request, filter db.StaleLifecycleDecisionsParams) error {
	rows, err := q.db().StaleLifecycleDecisions(q.ctx(), filter)
	if err != nil {
		return err
	}
	var closeProblems []string
	for _, row := range rows {
		reason := row.Reason
		if reason == completedQuestionReason {
			card, err := q.db().TaskQuestion(q.ctx(), row.ID)
			if err != nil {
				return err
			}
			if card.TaskID != nil && jsonGiven(recOf(card.Data)[fplanAmendmentVersion]) {
				task, err := q.db().TaskGet(q.ctx(), *card.TaskID)
				if err != nil {
					return err
				}
				keep, err := keepCompletedFplanRound(q, card, task)
				if err != nil {
					return err
				}
				if keep {
					continue
				}
			}
		}
		if reason == "" {
			card, err := q.db().TaskQuestion(q.ctx(), row.ID)
			if err != nil {
				return err
			}
			reason, err = staleDeliveryQuestionReason(q, card)
			if err != nil {
				return err
			}
			if reason == "" {
				continue
			}
		}
		if err := withdrawLifecycleDecision(q, row.ID, row.ProjectID, reason); err != nil {
			return err
		}
		if row.CloseProblemID != "" && !slices.Contains(closeProblems, row.CloseProblemID) {
			closeProblems = append(closeProblems, row.CloseProblemID)
		}
	}
	return problemsCloseIDs(q, closeProblems, "cleared")
}

func withdrawLifecycleDecision(q *Request, id string, projectID *string, reason string) error {
	return withdrawLifecycleDecisionWithKind(q, id, projectID, reason, "")
}

func withdrawLifecycleDecisionWithKind(q *Request, id string, projectID *string, reason, kind string) error {
	withdrawal := jsonBytes(struct {
		Kind      string `json:"kind,omitempty"`
		Reason    string `json:"reason"`
		Actor     string `json:"actor"`
		At        int64  `json:"at"`
		Automatic bool   `json:"automatic"`
	}{kind, reason, actor(q, "fleet"), nowMs(), true})
	moved, err := questionTransition(q, id, questionEvent{To: "withdrawn", Withdrawal: withdrawal})
	if err != nil || !moved {
		return err
	}
	return audit(q, "question:"+id, "state", "open", "withdrawn", auditExtra{ProjectID: projectID, Reason: reason})
}

func applyTaskWake(q *Request, now time.Time, c *kitClaim) error {
	var err error
	if c.WaitLock > 0 {
		err = kitLockWait(q, c.WaitLock, GLOBAL, DISPATCH)
	} else {
		err = kitLock(q, GLOBAL, DISPATCH)
	}
	if err != nil {
		return err
	}
	w, err := q.db().TaskWakeGet(q.ctx(), c.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return errKitSkip
	}
	if err != nil {
		return err
	}
	if w.Disposition != nil || w.NextAttemptAt.After(now) || w.Revision != c.Guard[0] {
		return errKitSkip
	}
	if int(w.Attempts) >= kitFailingAttempts() && w.TaskID != nil {
		t, err := taskLoad(q, *w.TaskID)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		if err == nil && (t.State == db.TaskStatePaused || taskEnded(t)) {
			return kitSchedule(q, taskWakeQueue, w.ID, now.Add(time.Minute))
		}
		if err == nil && scheduledAhead(t, now) {
			return kitSchedule(q, taskWakeQueue, w.ID, *t.NotBefore)
		}
		if err == nil && openTask[string(t.State)] {
			if err := taskRecoveryProblem(q, t, "", "", "Fleet could not reconcile this task after repeated failures.", "wake_failed"); err != nil {
				return err
			}
		}
		return q.db().TaskWakeFinish(q.ctx(), db.TaskWakeFinishParams{ID: w.ID, Disposition: ptr("reconciliation exhausted")})
	}
	var disposition string
	var due time.Time
	switch w.Kind {
	case "problem":
		disposition, due, err = fanOutProblemWake(q, now, w)
	case "problem-task":
		disposition, due, err = deliverProblemWake(q, now, w)
	case "blocker":
		disposition, due, err = wakeDependents(q, now, w)
	case "reply":
		disposition, due, err = deliverTaskReply(q, now, w)
	case "task":
		q.taskWakeEvidence = c
		disposition, due, err = decideTaskAction(q, now, w)
		if c.Call != nil {
			return err
		}
		if err == nil && due.IsZero() && !strings.HasPrefix(disposition, stalledInstalledOriginalPrefix) {
			if disposition != "" && disposition != "operator pause" {
				err = clearSupersededTaskRecovery(q, w.SourceID)
			}
			if err == nil {
				err = ownAwaitingRecoveryDeadEnd(q, w.SourceID, disposition)
			}
		}
	}
	if err != nil {
		return err
	}
	if !due.IsZero() {
		if disposition == "" {
			disposition = "waiting for reconciliation"
		}
		if err := q.db().TaskWakeWait(q.ctx(), db.TaskWakeWaitParams{ID: w.ID, Reason: &disposition}); err != nil {
			return err
		}
		return kitSchedule(q, taskWakeQueue, w.ID, due)
	}
	if err := q.db().TaskWakeFinish(q.ctx(), db.TaskWakeFinishParams{ID: w.ID, Disposition: &disposition}); err != nil {
		return err
	}
	if w.Kind == "reply" {
		return q.db().QuestionReceiptChange(q.ctx(), w.SourceID)
	}
	return nil
}

// ownAwaitingRecoveryDeadEnd: a task the wake leaves awaiting recovery with no run or pending work, no open question
// and no open task-recovery Problem gets a Problem that names the wake's disposition and offers the retry, so its next
// action is never unknown (T-FLT-1105 sat resumed in 'awaiting recovery' with no run and no Problem).
func ownAwaitingRecoveryDeadEnd(q *Request, taskID, disposition string) error {
	t, err := taskLoad(q, taskID)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil || !taskAwaitingRecovery(t) || t.HeldBy != nil {
		return err
	}
	if active, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &t.ID}); err != nil || active {
		return err
	}
	if open, err := q.db().TaskDirectOpenQuestions(q.ctx(), t.ID); err != nil || len(open) > 0 {
		return err
	}
	if open, err := q.db().TaskRecoveryProblems(q.ctx(), t.ID); err != nil || len(open) > 0 {
		return err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return taskRecoveryProblem(q, t, latest.ID, deref(latest.SessionID), fmt.Sprintf(
		"Fleet left the task awaiting recovery with no run and no Problem (wake: %s). An authorized task operator can retry it.",
		firstString(disposition, "no action")), "missing_result")
}

func wakeDependents(q *Request, now time.Time, w db.TaskWake) (string, time.Time, error) {
	ids, err := q.db().TaskWakeDependents(q.ctx(), db.TaskWakeDependentsParams{
		Blocker: w.SourceID, AfterID: deref(w.CursorID), Limit: taskWakeCohort,
	})
	if err != nil {
		return "", time.Time{}, err
	}
	for _, dependent := range ids {
		at := now
		if dependent.Stagger {
			at = at.Add(deliveryRepairWakeJitter(dependent.TaskID))
		}
		if err := wakeTaskAt(q, dependent.TaskID, at); err != nil {
			return "", time.Time{}, err
		}
	}
	if len(ids) < taskWakeCohort {
		return "dependents scheduled", time.Time{}, nil
	}
	return "", now, q.db().TaskWakeAdvance(q.ctx(), db.TaskWakeAdvanceParams{ID: w.ID, CursorID: ptr(ids[len(ids)-1].TaskID)})
}

func deliverTaskReply(q *Request, now time.Time, w db.TaskWake) (string, time.Time, error) {
	question, err := q.db().TaskQuestion(q.ctx(), w.SourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "question unavailable", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if question.State != db.QuestionStateAnswered {
		return "question no longer answered", time.Time{}, nil
	}
	if questionReplyOwnedByProblem(question) {
		return "decision recorded", time.Time{}, nil
	}
	defer carriesPerson(q, deref(question.AnsweredBy))()
	if question.ExecutionID != nil && designAnswerStartsImplementation(question) {
		asking, err := executionMaybe(q, *question.ExecutionID)
		if err != nil {
			return "", time.Time{}, err
		}
		if asking != nil {
			profile, _ := profileOf(asking.AgentConfig)
			if fleetDesigner(asking.ProjectID, profile.ID) {
				wakeDispatchAfter(q)
				return "design selection advances implementation", time.Time{}, nil
			}
		}
	}
	sid, runID := questionAskerSession(question), deref(question.ExecutionID)
	taskID := deref(question.TaskID)
	fallback := sid == ""
	if fallback {
		task, err := taskLoad(q, taskID)
		if errors.Is(err, errNotFound) {
			return "no task worker or PM session", time.Time{}, nil
		}
		if err != nil {
			return "", time.Time{}, err
		}
		selection, err := designSelection(q, task)
		if err != nil {
			return "", time.Time{}, err
		}
		target, err := q.db().TaskWakeReplyTarget(q.ctx(), db.TaskWakeReplyTargetParams{
			TaskID: taskID, RequestID: w.ID, AllowWorker: !needsDesignSelection(task) || hasDesignSelection(selection),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return "no task worker or PM session", time.Time{}, nil
		}
		if err != nil {
			return "", time.Time{}, err
		}
		sid, runID = target.SessionID, target.ExecutionID
	}
	if err := kitLock(q, "session:"+sid); err != nil {
		return "", time.Time{}, err
	}
	answer := questionAnswerWithReworkNote(question)
	text := questionReplyText(question.ID, question.Text, answer)
	if fallback {
		text = fmt.Sprintf("Fleet answer to task question %s (%q):\n%s", deref(question.Code), question.Text, answer)
	}
	receipt, conflict, err := questionReplyReceipt(q, sid, w.ID, text)
	if err != nil || receipt != "" {
		return receipt, time.Time{}, err
	}
	s, err := sessionMaybe(q, sid)
	if err != nil {
		return "", time.Time{}, err
	}
	if s != nil {
		// A side conversation may have asked on the task's behalf. It resumes in that conversation.
		taskID = firstString(taskID, s.DeliveryID, s.TaskID)
	}
	t := db.Task{ProjectID: question.ProjectID}
	if taskID != "" {
		t, err = taskLoad(q, taskID)
		if errors.Is(err, errNotFound) || err == nil && !openTask[string(t.State)] {
			return "task closed", time.Time{}, nil
		}
		if err != nil {
			return "", time.Time{}, err
		}
		if t.State == db.TaskStatePaused {
			return "task paused", now.Add(time.Minute), nil
		}
		if blocked, err := openDependency(q, taskID); err != nil || blocked {
			return "task dependency", now.Add(5 * time.Second), err
		}
		grantIDs := accessCardOf(question.Data).Grants
		if grantID := jsonPathString(question.Data, "access.grant"); grantID != "" && len(grantIDs) == 0 {
			grantIDs = []string{grantID}
		}
		for _, grantID := range grantIDs {
			grant, err := q.db().AccessGrantGet(q.ctx(), grantID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return "", time.Time{}, err
			}
			if grant.State == "provisioning" && grant.ProjectID == deref(t.ProjectID) && deref(grant.QuestionID) == question.ID {
				latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return "", time.Time{}, err
				}
				if latest.ID == runID {
					unfinished, err := unfinishedDraftChange(q, t, latest)
					if err != nil || unfinished {
						return "awaiting access grant", now.Add(5 * time.Second), err
					}
				}
			}
		}
		if fallback {
			active, err := q.db().TaskReplyOtherRunActive(q.ctx(), db.TaskReplyOtherRunActiveParams{TaskID: &taskID, SessionID: sid})
			if err != nil || active {
				return "another task conversation is busy", now.Add(5 * time.Second), err
			}
		}
		if s != nil && s.BotID == "" && firstString(s.DeliveryID, s.TaskID) == taskID {
			blocked, err := unscoped(q, func() (bool, error) {
				return q.db().TaskReplyBlockedByQuestion(q.ctx(), db.TaskReplyBlockedByQuestionParams{TaskID: &taskID, QuestionID: question.ID})
			})
			if err != nil || blocked {
				return "open task question", now.Add(5 * time.Second), err
			}
		}
	}
	if conflict {
		return "reply receipt needs recovery", time.Time{}, taskRecoveryProblem(q, t, runID, sid,
			"The answer is retained, but an incompatible or cancelled message occupies its delivery receipt.", "reply")
	}
	authorized, err := taskSessionAuthorized(q, s)
	if err != nil {
		return "", time.Time{}, err
	}
	if !authorized ||
		(serviceGrantName.MatchString(s.DirectedBy) && (t.ID == "" || s.TaskID != t.ID)) ||
		(t.ID != "" && deref(t.ProjectID) != s.ProjectID) ||
		firstString(deref(question.ProjectID), s.ProjectID) != s.ProjectID ||
		firstString(s.DeliveryID, s.TaskID, taskID) != taskID {
		return "asking session requires recovery", time.Time{}, taskRecoveryProblem(q, t, runID, sid,
			"The answer is retained, but the reply session is unavailable or its authority changed.", "reply")
	}
	if w.CursorID != nil {
		return reconcileQuestionAnswerRead(q, now, t, question, sid, *w.CursorID)
	}
	asking, err := executionMaybe(q, runID)
	if err != nil {
		return "", time.Time{}, err
	}
	if asking == nil || asking.SessionID != sid || fallback && asking.ProjectID != s.ProjectID {
		return "asking execution unavailable", time.Time{}, taskRecoveryProblem(q, t, runID, sid,
			"The answer is retained, but Fleet cannot prove ownership of the previous execution.", "reply")
	}
	if asking.unconfirmed() && !now.Before(w.CreatedAt.Add(recoveryWindow)) {
		return "asking turn ownership requires recovery", time.Time{}, taskRecoveryProblem(q, t, asking.ID, sid,
			"The answer is retained and the asking execution's closure is still unconfirmed.", "reply")
	}
	if asking.unconfirmed() {
		return "previous run closure unconfirmed", now.Add(5 * time.Second), nil
	}
	earlier, err := sessionEarlierReply(q, sid, taskID, &question.ID, nil)
	if err != nil || earlier {
		return "earlier owner answer", now.Add(5 * time.Second), err
	}
	answeredAt := question.AnsweredAt
	if answeredAt == nil {
		answeredAt = &w.CreatedAt
	}
	delivery, err := agentSubmitFrom(q, &contract.MessageSendRequest{SessionId: &sid, RequestId: &w.ID, Text: &text},
		"wake", "", nil, answeredAt, goesOnWith(asking.ID, fleetWake).and(fleetFor(q, fleetWake)))
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Code < 500 {
			return "reply requires recovery", time.Time{}, taskRecoveryProblem(q, t, asking.ID, sid, he.Msg, "reply")
		}
		return "", time.Time{}, err
	}
	if t.ID != "" {
		err = wakeTask(q, t.ID)
	}
	wakeDispatchAfter(q)
	if delivery.execution != nil {
		return "ordinary message admitted", time.Time{}, err
	}
	return "ordinary message recorded", time.Time{}, err
}

func obsoleteQueuedReply(q *Request, m agentQueued) (string, error) {
	id, reply := strings.CutPrefix(m.RequestID, "reply:")
	if !reply || m.Source != "wake" {
		return "", nil
	}
	question, err := q.db().TaskQuestion(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (question.State != db.QuestionStateAnswered || question.TombstonedAt != nil) {
		return "question no longer answered", nil
	}
	if err != nil {
		return "", err
	}
	if questionReplyOwnedByProblem(question) {
		return "answer belongs to Problem", nil
	}
	session, err := sessionMaybe(q, m.SessionID)
	if err != nil {
		return "", err
	}
	if session == nil || session.TaskID != m.TaskID || session.ProjectID != m.ProjectID {
		return "reply conversation changed scope", nil
	}
	return "", nil
}

func reconcileQuestionAnswerRead(q *Request, now time.Time, t db.Task, question db.Question, sid, readerID string) (string, time.Time, error) {
	reader, err := executionMaybe(q, readerID)
	if err != nil {
		return "", time.Time{}, err
	}
	if reader != nil && reader.SessionID == sid && !reader.terminal() {
		return "waiting for answer read confirmation", now.Add(5 * time.Second), nil
	}
	if reader != nil && reader.SessionID == sid && reader.State == "succeeded" && reader.Observation == "confirmed" {
		results, err := q.db().QuestionAnswerReadResults(q.ctx(), db.QuestionAnswerReadResultsParams{ExecutionID: readerID, QuestionID: question.ID})
		if err != nil {
			return "", time.Time{}, err
		}
		for _, result := range results {
			var read agentQuestion
			isError, _ := jsonBool(recOf(result)["isError"])
			if !isError && json.Unmarshal([]byte(outputText(result)), &read) == nil &&
				read.ID == question.ID && read.State == string(db.QuestionStateAnswered) && read.Answer == deref(question.Answer) {
				return "read by asking session", time.Time{}, nil
			}
		}
	}
	return "reply receipt needs recovery", time.Time{}, taskRecoveryProblem(q, t, readerID, sid,
		fmt.Sprintf("Fleet retained the answer to %s, but the asking execution has no confirmed read result.", firstString(deref(question.Code), "the question")), "reply")
}

func questionReplyReceipt(q *Request, sid, requestID, text string) (string, bool, error) {
	sent, err := messagesBySession(q, sid, &requestID)
	if err != nil {
		return "", false, err
	}
	if len(sent) > 0 {
		if sent[0].Text != text {
			return "", true, nil
		}
		return "ordinary message admitted", false, nil
	}
	queued, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &sid, RequestID: &requestID})
	if err != nil || len(queued) == 0 {
		return "", false, err
	}
	if queued[0].Text != text || queued[0].State == "cancelled" {
		return "", true, nil
	}
	return "ordinary message recorded", false, nil
}

func taskSessionAuthorized(q *Request, s *agentSession) (bool, error) {
	if s == nil || s.ArchivedAt != nil || s.DirectorAccessRevokedAt != nil {
		return false, nil
	}
	person, err := resolvePersonLive(q, s.DirectedBy)
	return mayWriteIn(person, s.ProjectID), err
}

func taskSessionBusy(q *Request, sid string) (bool, error) {
	if _, busy, err := conversationBusy(q, sid); err != nil || busy != "" {
		return true, err
	}
	for _, state := range []string{"steering", "queued"} {
		rows, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &sid, State: &state})
		if err != nil {
			return false, err
		}
		if len(rows) != 0 {
			return true, nil
		}
	}
	return false, nil
}

func decideTaskAction(q *Request, now time.Time, w db.TaskWake) (string, time.Time, error) {
	t, err := taskLoad(q, w.SourceID)
	if errors.Is(err, errNotFound) {
		return "task closed", time.Time{}, nil
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if taskEnded(t) {
		if due, err := stopTaskMerges(q, t, now); err != nil || !due.IsZero() {
			return "switching off the merge of a closed task", due, err
		}
	}
	if t.State == db.TaskStateFailed {
		cache := &recoveryReadinessCache{}
		if _, _, installed, err := retainedTaskInstallation(q, t, cache); err != nil || !installed {
			return "task closed", time.Time{}, err
		}
		disposition := "historical installed delivery gap eligible"
		var telemetry deliveryRecoveryTelemetry
		detail := "Fleet recorded a failure despite a retained installation. Review the remaining evidence and complete with a gap."
		if _, err := planHistoricalDeliveryGap(q, t, cache); err != nil {
			var refusal *HTTPError
			if !errors.As(err, &refusal) || refusal.Code >= 500 {
				return "", time.Time{}, err
			}
			telemetry.GapRefusalReason = deliveryRefusalCode(refusal)
			telemetry.ReasonCode = telemetry.GapRefusalReason
			traceDeliveryGapRefusal(q, telemetry.GapRefusalReason)
			disposition = "historical installed delivery ineligible for gap"
			detail = "Fleet recorded a failure with a retained installation; delivery-gap completion is not eligible: " + refusal.Msg + "."
		}
		return disposition, time.Time{}, taskRecoveryProblem(q, t, "", "", detail, "delivery", telemetry)
	}
	if !openTask[string(t.State)] {
		return "task closed", time.Time{}, nil
	}
	if scheduledAhead(t, now) {
		due, err := stopTaskMerges(q, t, now)
		if due.IsZero() || !scheduledAhead(t, due) {
			due = *t.NotBefore
		}
		return "scheduled", due, err
	}
	if err := withdrawUnsupportedAcceptanceOffers(q, t.ID); err != nil {
		return "", time.Time{}, err
	}
	if adopted, err := adoptLegacyDeliveredResult(q, t); err != nil || adopted {
		return deliveredResult, time.Time{}, err
	}
	recovery, err := taskRecovery(q, t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, err
	}
	if finishingOutside(t) && t.State == db.TaskStateWaiting {
		// The owner finishes this outside Fleet: no recovery or restart touches it (T-FLT-1141). An automatic recovery
		// turn that no host has yet is withdrawn: nobody would start it.
		if recovery.ExecutionID != nil && !recovery.ExplicitRetry {
			if err := stopAutomaticTurn(q, now, *recovery.ExecutionID, time.Time{}, true); err != nil {
				return "", time.Time{}, err
			}
		}
		due, err := stopTaskMerges(q, t, now)
		return deref(t.WaitReason), due, err
	}
	deadlineWake, err := reconcileAutomaticTurns(q, now, t, recovery, proof)
	if err != nil {
		return "", time.Time{}, err
	}
	noChange, err := noChangeAwaitsNoProof(q, t, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	reportOnly, err := taskReportOnly(q, t)
	if err != nil {
		return "", time.Time{}, err
	}
	if noChange || reportOnly {
		proof.TaskID = "" // no delivery to reconcile
	}
	if t.State == db.TaskStatePaused {
		due, err := stopTaskMerges(q, t, now)
		if err != nil {
			return "", time.Time{}, err
		}
		if deadlineWake.IsZero() || !due.IsZero() && due.Before(deadlineWake) {
			deadlineWake = due
		}
		return "operator pause", deadlineWake, rerouteTechnicalTaskQuestions(q, t)
	}
	if t.HeldBy != nil {
		return "task held", deadlineWake, nil
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, err
	}
	bindingFailure, err := withdrawDeliveredBindingFailureCard(q, t, latest, proof)
	if err != nil {
		return "", time.Time{}, err
	}
	if err := rerouteTechnicalTaskQuestions(q, t); err != nil {
		return "", time.Time{}, err
	}
	if err := clearPreDeliveryRecovery(q, t, proof); err != nil {
		return "", time.Time{}, err
	}
	if err := withdrawResolvedTaskRecovery(q, t, proof); err != nil {
		return "", time.Time{}, err
	}
	blocked, err := waitReason(q, t.ID)
	if err != nil {
		return "", time.Time{}, err
	}
	unresolvable, err := unscoped(q, func() (bool, error) { return q.db().TaskUnresolvableDependency(q.ctx(), t.ID) })
	if err != nil {
		return "", time.Time{}, err
	}
	if unresolvable {
		failedRepair, err := reportFailedDeliveryCheckRepair(q, t)
		if err != nil || failedRepair {
			return "dependency recovery", deadlineWake, err
		}
		if blocked != "question" {
			return "dependency recovery", deadlineWake, taskRecoveryProblem(q, t, "", "",
				"A required task failed, was cancelled or is unavailable. Resolve the dependency or close this task.", "dependency")
		}
	}
	if !unresolvable {
		if err := problemClose(q, taskRecoveryCause(t.ID, "dependency")); err != nil {
			return "", time.Time{}, err
		}
	}
	if blocked != "" {
		_, err := settleTask(q, t.ID, "")
		return blocked, deadlineWake, err
	}
	active, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &t.ID})
	if err != nil {
		return "", time.Time{}, err
	}
	reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: latest.SessionID})
	if err != nil {
		return "", time.Time{}, err
	}
	lease := expiredRecoveryLease(now, t, recovery, latest)
	if reply && active {
		return "pending owner answer", now.Add(5 * time.Second), nil
	}
	if active {
		return "conversation busy or linked work pending", now.Add(15 * time.Second), nil
	}
	if !reply {
		if asked, err := askDesignerForPictures(q, t); err != nil || asked {
			return "designer asked for pictures", time.Time{}, err
		}
	}
	// Idle state follows retained work even when a reply, delivery, or existing Problem owns the next action.
	state, err := settleTask(q, t.ID, "")
	if err != nil {
		return "", time.Time{}, err
	}
	e, err := executionMaybe(q, latest.ID)
	if err != nil {
		return "", time.Time{}, err
	}
	if e != nil {
		e.DirectedBy = deref(latest.DirectedBy)
		e.Problem = deref(latest.Problem)
	}
	var pr deliveryMergedPR
	if proof.TaskID != "" {
		pr, err = scopedRetainedDelivery(q, proof)
		if err != nil {
			return "", time.Time{}, err
		}
		if deref(proof.ProjectID) == deref(t.ProjectID) {
			switch {
			case taskDeliveryInstalled(pr):
				return decideDeliveredTask(q, now, t, e, proof, pr, latest, bindingFailure)
			case gitLabMerge(pr) && pr.Stage == string(contract.DeliveryStageInstalling) && !reply:
				retained, err := retainedDelivery(proof)
				if err != nil {
					return "", time.Time{}, err
				}
				if taskDeliveryInstalled(retained) {
					return "installation predates the deployment policy", time.Time{}, deliveredTaskDecision(q, t, e, "The retained installation predates the current GitLab deployment policy.")
				}
			}
		}
	}
	if reply && lease.IsZero() {
		return "pending owner answer", now.Add(5 * time.Second), nil
	}
	if e != nil && !reply && taskAwaitingRecovery(t) && latest.State == db.ExecutionStateCancelled {
		// The unreconciled-reply guard decides first, ahead of lease expiry and the delivery observation.
		if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
			return "technical recovery blocked", time.Time{}, err
		}
	}
	if proof.TaskID == "" && deref(t.WaitReason) == deliveredResult && len(t.DeliveredResult) > 0 {
		_, err := settleIdleTask(q, t.ID)
		return deliveredResult, time.Time{}, err
	}
	const idlePR = "The linked pull request is open without observed delivery progress. Inspect its review and delivery status."
	const pendingReply = "A retained answer still needs reconciliation."
	const reviewEvidence = "Review the retained work and delivery evidence."
	unfinishedDraft := false
	if proof.TaskID != "" && deref(proof.ProjectID) == deref(t.ProjectID) &&
		openRecoveryDeliveryStage(contract.DeliveryStage(pr.Stage)) &&
		!pr.Delivered && !pr.RollbackConfirmed && pr.ClosedAt == "" && pr.MergedAt == "" && pr.MergeSHA == "" &&
		lease.IsZero() && !reply {
		unfinishedDraft, err = unfinishedDraftChange(q, t, latest)
		if err != nil {
			return "", time.Time{}, err
		}
	}
	if proof.TaskID != "" && !unfinishedDraft {
		if reply && !taskDeliveryPending(contract.DeliveryStage(pr.Stage)) {
			return settleExpiredRecovery(q, now, lease, t, latest, pendingReply)
		}
		retainedStage := contract.DeliveryStage(pr.Stage)
		retainedFailed := retainedStage == contract.DeliveryStagePrFailed || retainedStage == contract.DeliveryStageMqFailed
		retainedActiveOutsideScope := !lease.IsZero() && deliveryInFlight(retainedStage) &&
			!deliveryRepositoryAllowed(deliveryPolicyForProject(q, deref(t.ProjectID)), pr)
		if retainedFailed && !reply && !pr.Delivered && !pr.RollbackConfirmed && deref(proof.ProjectID) == deref(t.ProjectID) {
			candidate, found, err := recoveryPendingCandidate(q, t, proof, pr, lease.IsZero())
			if err != nil {
				return "", time.Time{}, err
			}
			if !found && q.taskWakeEvidence != nil {
				if _, ok := q.taskWakeEvidence.Result.(recoveryHeadResult); ok {
					// The newer observation changed during the read, for example to a failure of its own. The next wake
					// decides from the current records.
					return "delivery observation unconfirmed", now.Add(time.Minute), nil
				}
			}
			if found {
				// The live read below decides about an idle head, whatever the age of its record.
				if candidate.Stage != contract.DeliveryStagePrOpen && !deliveryObservationFresh(now, candidate.ObservedAt) {
					if !lease.IsZero() {
						return settleExpiredRecovery(q, now, lease, t, latest, "The newer delivery observation is stale; its current status is unknown.")
					}
					return "delivery observation stale", time.Time{}, deliveredTaskDecision(q, t, e, "The newer delivery observation is stale; its current status is unknown. Inspect the current linked change before continuing.")
				}
				inProgress := func() (string, time.Time, error) {
					return "delivery in progress", now.Add(time.Minute), problemClose(q, taskRecoveryCause(t.ID, "delivery"))
				}
				if deliveryLanded(candidate.Stage) {
					return inProgress()
				}
				claim := q.taskWakeEvidence
				if claim == nil {
					return "delivery observation unconfirmed", now.Add(time.Minute), nil
				}
				result, ok := claim.Result.(recoveryHeadResult)
				if !ok {
					app := q.app
					claim.Call = func(ctx context.Context) any { return confirmRecoveryHead(ctx, app, candidate) }
					return "", time.Time{}, nil
				}
				granted, err := recoveryObservationToolsGranted(q, candidate, result.UsedTools)
				if err != nil {
					return "", time.Time{}, err
				}
				outcome := result.Outcome
				if !granted || result.Started.IsZero() || time.Now().UTC().Before(result.Started) || time.Since(result.Started) > time.Minute {
					outcome = recoveryHeadUnread
				}
				same, fresh := result.Binding == candidate, deliveryObservationFresh(now, candidate.ObservedAt)
				switch {
				case !same && (fresh || candidate.Stage == contract.DeliveryStagePrOpen), fresh && outcome == recoveryHeadDeferred:
					// The change moved on during the read, or the forge asked to wait: ask again.
					return "delivery observation unconfirmed", now.Add(time.Minute), nil
				case same && outcome == recoveryHeadSuperseded:
					return inProgress()
				case same && outcome == recoveryHeadStillOld:
					// The failed head is the live one: its failure is current and takes the ordinary path below.
				case !lease.IsZero():
					return settleExpiredRecovery(q, now, lease, t, latest, "Current delivery head could not be confirmed.")
				case same && outcome == recoveryHeadBlocked:
					return "blocked delivery decision", time.Time{}, deliveredTaskDecision(q, t, e, "The newer head of the linked change is closed, needs a rebase or failed its checks. Inspect the current linked change before continuing.")
				default:
					return "delivery head unknown", time.Time{}, deliveredTaskDecision(q, t, e, "The current delivery head could not be confirmed. Inspect the current linked change before continuing.")
				}
			}
		}
		if !lease.IsZero() && deref(proof.ProjectID) == deref(t.ProjectID) &&
			!pr.Delivered && !pr.RollbackConfirmed &&
			(retainedActiveOutsideScope || openRecoveryDeliveryStage(retainedStage)) {
			stage, err := taskRecoveryDeliveryStage(q, t, proof, pr)
			if err != nil {
				return "", time.Time{}, err
			}
			switch {
			case deliveryInFlight(stage):
				if !deliveryInFlight(retainedStage) || retainedActiveOutsideScope {
					return "delivery in progress", now.Add(time.Minute), nil
				}
				if deliveryHeadInFlight(retainedStage) {
					fresh, err := currentHeadObservationFresh(q, t, proof, pr, now)
					if err != nil {
						return "", time.Time{}, err
					}
					if !fresh {
						return settleExpiredRecovery(q, now, lease, t, latest, "The delivery observation is stale; its current status is unknown.")
					}
				}
			case stage == contract.DeliveryStagePrOpen || !retainedFailed && openRecoveryDeliveryStage(retainedStage) || retainedActiveOutsideScope:
				if reply {
					return settleExpiredRecovery(q, now, lease, t, latest, pendingReply)
				}
				if stage == contract.DeliveryStagePrOpen {
					return settleExpiredRecovery(q, now, lease, t, latest, idlePR)
				}
				return settleExpiredRecovery(q, now, lease, t, latest, reviewEvidence)
			}
		}
		if retainedFailed && !reply && !pr.Delivered && !pr.RollbackConfirmed && deref(proof.ProjectID) == deref(t.ProjectID) {
			// Wake order: an expired recovery lease settles first, as on the path without a retained proof.
			if !lease.IsZero() {
				return settleExpiredRecovery(q, now, lease, t, latest, reviewEvidence)
			}
			if woke, disposition, due, err := autoWakeFailedDelivery(q, now, t, e, recovery); err != nil || woke {
				return disposition, due, err
			}
		}
		if lease.IsZero() && !pr.Delivered && !pr.RollbackConfirmed && deref(proof.ProjectID) == deref(t.ProjectID) {
			current, err := taskRecoveryDeliveryChange(q, t, proof, pr)
			if err != nil {
				return "", time.Time{}, err
			}
			if current.replaces(pr, latest.EndedAt, now) {
				return "delivery in progress", now.Add(time.Minute), problemClose(q, taskRecoveryCause(t.ID, "delivery"))
			}
		}
		disposition, due, err := decideDeliveredTask(q, now, t, e, proof, pr, latest, false)
		if err != nil || !due.IsZero() || lease.IsZero() || taskDeliveryPending(contract.DeliveryStage(pr.Stage)) {
			return disposition, due, err
		}
		return settleExpiredRecovery(q, now, lease, t, latest, "Inspect the retained delivery and remaining result requirements.")
	}
	var stage contract.DeliveryStage
	if lease.IsZero() {
		stages, err := taskDeliveryActivity(q, []string{t.ID})
		if err != nil {
			return "", time.Time{}, err
		}
		stage = stages[t.ID]
		// Whether a change failed is the recovery selector's answer alone (selectTaskDeliveryChanges), the same one
		// the cause, the prompt and the failed-head wake read: closure evidence of another project decides nothing.
		sel, err := pendingRecoveryDeliveryChange(q, t)
		if err != nil {
			return "", time.Time{}, err
		}
		if failedRecoveryDeliveryStage(stage) || failedRecoveryDeliveryStage(sel.stage) {
			stage = sel.stage
		}
		// The global activity view drops failed repositories. Keep a scoped
		// unfinished draft on the draft recovery path while its source is down.
		draftSel := sel.currentDraftObservation()
		if !unfinishedDraft && !reply && (stage == contract.DeliveryStagePrOpen || stage == "" && (taskAwaitingRecovery(t) || deref(t.WaitReason) == awaitingDeliveryProof)) {
			unfinishedDraft = recoveryTurnUnfinished(latest) && latest.SessionID != nil &&
				draftSel.stage == contract.DeliveryStagePrOpen && draftSel.draft && branchSession(draftSel.branch) == *latest.SessionID
		}
	} else {
		stage, err = taskRecoveryDeliveryStage(q, t, proof, pr)
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if noChange {
		stage = "" // decided above: an older record that still says open holds nothing
	}
	if unfinishedDraft && (stage == "" || stage == contract.DeliveryStagePrOpen) {
		pending, err := q.db().AccessGrantPendingForExecution(q.ctx(), db.AccessGrantPendingForExecutionParams{
			ExecutionID: latest.ID, ProjectID: deref(t.ProjectID),
		})
		if err != nil || pending {
			return "awaiting access grant", time.Time{}, err
		}
		stage = ""
	}
	switch {
	case stage == contract.DeliveryStagePrOpen && lease.IsZero() && !reply && e != nil && taskAwaitingRecovery(t) &&
		latest.State == db.ExecutionStateCancelled:
		// Wake order: replay guard and pending reply, then the delivery observation (a retained proof, an expired
		// lease), then this idle change, then the restart. Only an unproven idle change of a stopped task with no
		// pending reply and no expired lease surfaces here; it blocks the retry, so name it instead of polling it.
		if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
			return "technical recovery blocked", time.Time{}, err
		}
		return "idle pull request", time.Time{}, taskRecoveryProblem(q, t, latest.ID, deref(latest.SessionID), idlePR, "delivery")
	case deliveryInFlight(stage) || (lease.IsZero() && taskDeliveryPending(stage)):
		return "delivery in progress", now.Add(time.Minute), nil
	case !lease.IsZero():
		reason := reviewEvidence
		if reply {
			reason = pendingReply
		} else if stage == contract.DeliveryStagePrOpen {
			reason = idlePR
		} else if stage == "" {
			awaitsDelivery, err := taskAwaitsDelivery(q, t)
			if err != nil {
				return "", time.Time{}, err
			}
			if noChange || !awaitsDelivery {
				if _, err := settleIdleTask(q, t.ID); err != nil {
					return "", time.Time{}, err
				}
			}
		}
		return settleExpiredRecovery(q, now, lease, t, latest, reason)
	case stage == contract.DeliveryStagePrFailed || stage == contract.DeliveryStageMqFailed:
		if woke, disposition, due, err := autoWakeFailedDelivery(q, now, t, e, recovery); err != nil || woke {
			return disposition, due, err
		}
		return "blocked delivery decision", time.Time{}, deliveredTaskDecision(q, t, e, "Delivery checks failed. Inspect the existing pull request before authorizing corrective work.")
	case stage != "":
		offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
		if err != nil || len(offers) > 0 {
			return "acceptance pending", time.Time{}, err
		}
		return "missing delivery proof", time.Time{}, deliveredTaskDecision(q, t, e,
			"The linked pull request has left active delivery, and Fleet has no retained verification proof.")
	}
	if retired, err := designRetiredSession(q, t, deref(latest.SessionID)); retired || err != nil {
		wakeDispatchAfter(q)
		return "awaiting design workflow", time.Time{}, err
	}
	if refused, reason, err := retainedTaskRetryRefusal(q, t.ID, latest.ID); err != nil {
		return "", time.Time{}, err
	} else if refused {
		if !unfinishedDraft || reason != errRecoveryDeliveryPending.Error() {
			return "retry prerequisite", time.Time{}, nil
		}
		if err := closeTaskRecoveryKind(q, t.ID, recoveryRetryRefused); err != nil {
			return "", time.Time{}, err
		}
	}
	if started, disposition, err := startScheduledRecovery(q, t, latest); err != nil || started {
		return disposition, time.Time{}, err
	}
	if started, disposition, due, err := restartAwaitingRecovery(q, now, t, e, latest, recovery, unfinishedDraft, proof); err != nil || started {
		return disposition, due, err
	}
	opened, err := settleIdleTask(q, t.ID)
	if err != nil || opened {
		return "result or decision offered", time.Time{}, err
	}
	if state == "waiting" {
		current, err := taskLoad(q, t.ID)
		if err != nil {
			return "", time.Time{}, err
		}
		switch reason := deref(current.WaitReason); reason {
		case awaitingDeliveryProof:
			if reportOnly {
				break
			}
			// A run that ended without a success report and left no change has nothing to prove: it goes on to the recovery
			// of a missing result below.
			own, _, err := taskOwnChange(q, current)
			if err != nil {
				return "", time.Time{}, err
			}
			if own != "" || latest.Kind != db.ExecutionKindAgentRun || !recoveryTurnUnfinished(latest) {
				return reason, time.Time{}, nil
			}
		case awaitingLiveCheckProof, awaitingAcceptancePolicy:
			return reason, time.Time{}, nil
		}
	}
	if e != nil && latest.AutomaticStop == "deadline" && deref(recovery.ExecutionID) == latest.ID && idleExecutionNeedsDecision(latest) {
		if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
			return "technical recovery blocked", time.Time{}, err
		}
		s, err := taskContinuationSession(q, t, e)
		if err != nil {
			return blockedResultContinuation(q, t, e, err)
		}
		if err := closeTaskRecoveryKind(q, t.ID, recoveryContinuationBlocked); err != nil {
			return "", time.Time{}, err
		}
		return "recovery problem", time.Time{}, taskRecoveryProblem(q, t, e.ID, s.ID,
			"Fleet stopped the automatic recovery at its deadline.", "missing_result")
	}
	if latest.Kind != db.ExecutionKindAgentRun || latest.State != db.ExecutionStateSucceeded ||
		latest.Observation != db.ObservationConfirmed || latest.Outcome == "failed" || e == nil {
		if state == "waiting" && latest.ID == "" {
			return "recovery problem", time.Time{}, taskRecoveryProblem(q, t, "", "",
				"Fleet found no retained primary execution or queued work for this task.", "missing_result")
		}
		// t is the task before settling: a never-run task settling just put back in the queue has no result to recover.
		if state == "waiting" && t.State == db.TaskStateWaiting && deref(t.WaitReason) == awaitingResult {
			open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
			if err != nil || len(open) != 0 {
				return "acceptance pending", time.Time{}, err
			}
			return "result requires recovery", time.Time{}, taskRecoveryProblem(q, t, latest.ID, deref(latest.SessionID),
				"Fleet could not select an eligible result from the retained work.", "result")
		}
		wakeDispatchAfter(q)
		return "existing task lifecycle", time.Time{}, nil
	}
	if designStageExecution(latest) {
		wakeDispatchAfter(q)
		return "awaiting implementation", time.Time{}, nil
	}
	open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil || len(open) > 0 {
		return "acceptance pending", time.Time{}, err
	}
	if latest.Outcome == "succeeded" {
		return "result requires recovery", time.Time{}, taskRecoveryProblem(q, t, e.ID, e.SessionID,
			"The worker completed its report, but Fleet cannot offer the result under the current acceptance policy.", "result")
	}
	// An unresolved reply or exhausted reducer may have observed external effects.
	if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
		return "technical recovery blocked", time.Time{}, err
	}
	rejected, err := taskResultRejected(q, t.ID, e.ID)
	if err != nil {
		return "", time.Time{}, err
	}
	if rejected {
		return "result rejected", time.Time{}, taskRecoveryProblem(q, t, e.ID, e.SessionID,
			"The latest result was rejected. Any new offer requires an eligible result.", "result")
	}
	return recoverMissingTaskResult(q, now, t, e, recovery, "")
}

// Older waits can predate the recovery row. Use the point when the task
// stopped making progress so a missing row cannot hold them indefinitely.
// The clock stands still while a task waits for its delivery proof (task_recovery_deadline).
func recoveryLeaseDeadline(t db.Task, r db.TaskRecovery, latest db.TaskAcceptanceExecutionRow) time.Time {
	deadline := r.Deadline
	if deadline.IsZero() && taskCanReviewResult(t) && deref(t.WaitReason) != awaitingImplementation &&
		deref(t.WaitReason) != awaitingDeliveryProof {
		last := t.StateAt
		if latest.EndedAt != nil && latest.EndedAt.After(last) {
			last = *latest.EndedAt
		}
		deadline = last.Add(recoveryWindow)
	}
	return deadline
}

func expiredRecoveryLease(now time.Time, t db.Task, r db.TaskRecovery, latest db.TaskAcceptanceExecutionRow) time.Time {
	deadline := recoveryLeaseDeadline(t, r, latest)
	if !deadline.IsZero() && !now.Before(deadline) {
		return deadline
	}
	return time.Time{}
}

func settleExpiredRecovery(q *Request, now, deadline time.Time, t db.Task, latest db.TaskAcceptanceExecutionRow, reason string) (string, time.Time, error) {
	const settled = "recovery lease exhausted"
	current, err := taskLoad(q, t.ID)
	if err != nil || !openTask[string(current.State)] {
		return "result settled", time.Time{}, err
	}
	if _, retained := deliveredTaskResultOf(current); retained && deref(current.WaitReason) == deliveredResult {
		return deliveredResult, time.Time{}, nil
	}
	// The installed path wins: an installed delivery never expires into recovery_exhausted.
	if _, _, installed, err := retainedTaskInstallation(q, current, nil); err != nil || installed {
		return "delivery installed", time.Time{}, err
	}
	if !taskCanReviewResult(current) || deref(current.WaitReason) == awaitingImplementation {
		return "existing task lifecycle", time.Time{}, nil
	}
	if blocked, err := waitReason(q, t.ID); err != nil || blocked != "" {
		return blocked, time.Time{}, err
	}
	botOffer, err := q.db().TaskBotAcceptance(q.ctx(), &t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, err
	}
	if botOffer.ID != "" {
		if _, err := offerTaskRecoveryResult(q, current, latest, false); err == nil {
			return "acceptance pending", time.Time{}, nil
		} else if conflict := (*HTTPError)(nil); !errors.As(err, &conflict) || conflict.Code != 409 {
			return "", time.Time{}, err
		}
		if err := questionsWithdraw(q, []string{botOffer.ID}); err != nil {
			return "", time.Time{}, err
		}
	}
	offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil || len(offers) != 0 {
		return "acceptance pending", time.Time{}, err
	}
	stall, err := q.db().TaskWorkStallProblem(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", time.Time{}, err
	}
	if stall.QuestionID != nil {
		if open, err := q.db().ProblemQuestionOpen(q.ctx(), *stall.QuestionID); err != nil || open {
			return "existing recovery decision", time.Time{}, err
		}
	}
	// Persist the inferred legacy deadline before a wait-reason transition can
	// make a later audit treat the same expired episode as new.
	if err := q.db().TaskRecoveryStart(q.ctx(), db.TaskRecoveryStartParams{
		TaskID: t.ID, ProjectID: t.ProjectID, Deadline: deadline,
	}); err != nil {
		return "", time.Time{}, err
	}
	return settled, time.Time{}, recordWorkStall(q, now, deadline, deref(t.ProjectID),
		firstString(deref(t.Code), t.Title), workStallEvidence{
			TaskID: t.ID, TaskCode: deref(t.Code), ExecutionID: latest.ID,
			RecoveryKind: recoveryExhaustedStall, Kind: recoveryExhaustedStall,
			Reason: "The 90-minute recovery lease expired without an eligible result. " + reason,
		})
}

func taskResultRejected(q *Request, taskID, executionID string) (bool, error) {
	if rejections, ok := q.waitingBatch.taskDeliveryRejections(taskID); ok {
		return slices.ContainsFunc(rejections, func(r db.TaskDeliveryRejectionsRow) bool { return r.ExecutionID == executionID }), nil
	}
	rejections, err := q.db().TaskDeliveryRejections(q.ctx(), taskID)
	return slices.ContainsFunc(rejections, func(r db.TaskDeliveryRejectionsRow) bool { return r.ExecutionID == executionID }), err
}

func recoverMissingTaskResult(q *Request, now time.Time, t db.Task, e *agentExecution, r db.TaskRecovery, draftMarker string) (string, time.Time, error) {
	if wait, err := taskStallPrerequisite(q, t, now); err != nil || wait.Reason != "" {
		return wait.Reason, time.Time{}, err
	}
	s, err := taskContinuationSession(q, t, e)
	if err != nil {
		return blockedResultContinuation(q, t, e, err)
	}
	r, progress, err := taskRecoveryBudget(q, now, t, r)
	if err != nil {
		return "", time.Time{}, err
	}
	if reason := recoveryStopReason(now, r, progress); reason != "" {
		// The session check passed: the missing-result Problem replaces the continuation Problem.
		if err := closeTaskRecoveryKind(q, t.ID, recoveryContinuationBlocked); err != nil {
			return "", time.Time{}, err
		}
		return "recovery problem", time.Time{}, taskRecoveryProblem(q, t, e.ID, e.SessionID, reason, "missing_result")
	}
	if draftMarker != "" {
		progress = append(progress, draftMarker)
	}
	continued, err := admitTaskRecoveryTurn(q, t, s, r, progress, "", "")
	if err != nil {
		return blockedResultContinuation(q, t, e, err)
	}
	if continued == nil {
		return "conversation busy or owner input pending", now.Add(5 * time.Second), nil
	}
	for _, kind := range []string{recoveryContinuationBlocked, "missing_result"} {
		if err := closeTaskRecoveryKind(q, t.ID, kind); err != nil {
			return "", time.Time{}, err
		}
	}
	return recoveryTurnPreparing, now.Add(5 * time.Second), nil
}

const recoveryTurnPreparing = "recovery turn preparing"

// taskRecovery: the recovery of a task; its deadline includes the time the task has waited so far (task_recovery_deadline).
func taskRecovery(q *Request, taskID string) (db.TaskRecovery, error) {
	if r, err, ok := q.waitingBatch.taskRecovery(taskID); ok {
		return r, err
	}
	r, err := q.db().TaskRecoveryGet(q.ctx(), taskID)
	return db.TaskRecovery(r), err
}

func taskRecoveryBudget(q *Request, now time.Time, t db.Task, r db.TaskRecovery) (db.TaskRecovery, []string, error) {
	if r.TaskID == "" {
		// The episode starts only after the task and continuation are eligible.
		deadline := r.Deadline
		if deadline.IsZero() {
			deadline = now.Add(recoveryWindow)
		}
		if err := q.db().TaskRecoveryStart(q.ctx(), db.TaskRecoveryStartParams{
			TaskID: t.ID, ProjectID: t.ProjectID, Deadline: deadline,
		}); err != nil {
			return r, nil, err
		}
		var err error
		r, err = taskRecovery(q, t.ID)
		if err != nil {
			return r, nil, err
		}
	}
	return effectiveTaskRecovery(q, r)
}

// The last admitted turn can be replaced without spending another slot if it
// failed before launch on a host outside the run's own environment list.
func effectiveTaskRecovery(q *Request, r db.TaskRecovery) (db.TaskRecovery, []string, error) {
	progress, err := q.db().TaskRecoveryProgress(q.ctx(), &r.TaskID)
	if err != nil || r.Turns == 0 || r.ExecutionID == nil {
		return r, progress, err
	}
	if slices.ContainsFunc(r.Progress, func(milestone string) bool { return strings.HasPrefix(milestone, "draft-recovery:") }) {
		proof, err := q.db().TaskDeliveryProof(q.ctx(), r.TaskID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return r, progress, err
		}
		if marker := draftRecoveryProofMarker(db.Task{ID: r.TaskID, ProjectID: r.ProjectID}, proof); marker != "" && slices.Contains(r.Progress, marker) {
			// A late copy or live-check rekey of the same open draft is not new recovery progress. It stays in the
			// progress of the next turn, which starts on it.
			r.Progress = append(r.Progress, "delivery:"+proof.VerificationKey)
		}
	}
	run, err := executionMaybe(q, *r.ExecutionID)
	if err != nil {
		return r, progress, err
	}
	refused, err := oomRetryRefused(q, run, run != nil && jsonGiven(run.StartedAt))
	if err != nil {
		return r, progress, err
	}
	if refused || run != nil && run.State == "failed" && placementMisfire(run) {
		r.Turns--
		progress = append(progress, placementReplacementProgress(*r.ExecutionID))
	}
	return r, progress, nil
}

func placementReplacementProgress(executionID string) string {
	return "placement-replacement:" + executionID
}

func admitTaskRecoveryTurn(q *Request, t db.Task, s *agentSession, r db.TaskRecovery, progress []string, reason, operatorRequestID string) (*agentExecution, error) {
	input := fmt.Sprintf("Fleet recovery for task %s. Inspect the last execution and its report, resolve any transient blocker within current grants, and resume the existing task and worktree from retained work. Read back any uncertain external action. Leave it untouched if its outcome remains unknown. Finish outstanding acceptance checks and record the result with worker_done.",
		firstString(deref(t.Code), t.Title))
	requestID := fmt.Sprintf("recover:%s:%d:%d", t.ID, r.Generation, r.Turns+1)
	if r.ExecutionID != nil && slices.Contains(progress, placementReplacementProgress(*r.ExecutionID)) {
		requestID += ":" + *r.ExecutionID
	}
	if operatorRequestID != "" {
		requestID = operatorRequestID
		exactCheck, err := recoveryDeliveryCheckInput(q, t)
		if err != nil {
			return nil, err
		}
		if exactCheck != "" {
			input += "\n\n" + exactCheck
		}
	} else {
		input += fmt.Sprintf(" Recovery turn %d. Another one follows only if this turn adds a result, a reviewed or delivered change, or an answer.", r.Turns+1)
	}
	if reason != "" {
		input += "\n\nRequested recovery reason:\n" + reason
	}
	if cause := failedDeliveryCause(q, t); cause != "" {
		input += "\n\n" + cause + " Read the current forge status and the exact-head CI logs, fix the cause on the published branch and publish the next head through the managed route."
	}
	var oomSource *agentExecution
	if operatorRequestID == "" || draftRecoveryMarker(progress) != "" {
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		source, retry, err := taskRecoveryOOMSource(q, t, latest, operatorRequestID != "")
		if err != nil {
			return nil, err
		}
		if retry != nil {
			// The replacement of a refused retry is its own turn, never a replay of the refused one's request.
			if retry.Replacement && !strings.HasSuffix(requestID, ":"+source.ID) {
				requestID += ":" + source.ID
			}
			oomSource = source
			q.oomRetry = retry
			defer func() { q.oomRetry = nil }()
		}
	}
	continued, err := admitBudgetedTaskContinuation(q, t, s, requestID, input, progress, r.Turns, reason != "")
	if err == nil && continued != nil && oomSource != nil {
		err = recordOOMRetry(q, oomSource)
	}
	return continued, err
}

// failedChange is the task's change at a failed delivery stage: its stage, repository, branch, head, link and the
// delivery cache key of its own forge when the forge observed it.
type failedChange struct {
	stage                        contract.DeliveryStage
	repo, branch, head, url, key string
	number                       int64
}

// failedDeliveryChange is the change of the task's failed delivery stage, as the recovery stage selector picked it
// (selectTaskDeliveryChanges): the stage, the failed-delivery cause, the retry prompt and the failed-head wake all name
// that one change, and closure evidence is read only by the selector. The change comes from the retained proof, the
// task's own publishing records or the forge observation of its own change (by session branch or source execution).
func failedDeliveryChange(q *Request, t db.Task) (failedChange, bool) {
	sel, err := pendingRecoveryDeliveryChange(q, t)
	if err != nil || !failedRecoveryDeliveryStage(sel.stage) {
		return failedChange{}, false
	}
	return failedChange{stage: sel.stage, repo: sel.repo, branch: sel.branch, head: sel.head, url: sel.url, key: sel.repoKey, number: sel.number}, true
}

// failingRun: the run that keeps head at pr_failed: the newest failing latest run of a workflow.
func failingRun(runs []ghRun, head string) ghRun {
	var shown ghRun
	for k, run := range latestRunPerWorkflow(runs) {
		if k.sha == head && ghWorkflowFailed(run) && (run.UpdatedAt > shown.UpdatedAt || run.UpdatedAt == shown.UpdatedAt && run.ID > shown.ID) {
			shown = run
		}
	}
	return shown
}

// failedGitLabDeliveryPipeline finds the selected GitLab merge request's verified failed head pipeline.
func failedGitLabDeliveryPipeline(c failedChange, project string) (string, int64) {
	if c.stage != contract.DeliveryStagePrFailed || c.number <= 0 || !strings.HasPrefix(c.key, "gitlab:") {
		return "", 0
	}
	deliveryMu.Lock()
	defer deliveryMu.Unlock()
	repo := deliveryLast.repos[c.key]
	if repo == nil || repo.problem != "" || !slices.Contains(repo.projects, project) ||
		!changeForgeKey(c.key, strings.ToLower(c.repo), strings.ToLower(c.url), deliveryLast.repos) {
		return "", 0
	}
	revision := repo.ci.Changes[c.number]
	pipeline := revision.Pipeline
	if revision.Closed || revision.Head != c.head || revision.Branch != c.branch ||
		pipeline == nil || pipeline.ID <= 0 || pipeline.SHA != c.head || pipeline.Status != "failed" {
		return "", 0
	}
	return c.key + "#" + strconv.FormatInt(c.number, 10), pipeline.ID
}

// failedDeliveryWakeField records an admitted automatic worker wake. An unidentified failure uses the legacy
// repository-and-head fallback. Identified GitLab pipelines share an admission identity with managed delivery.
const failedDeliveryWakeField = "failed_delivery_wake"

// autoWakeFailedDelivery starts a recovery turn for a failed delivery stage without waiting for the observer or an
// operator retry. It uses the ordinary recovery ladder after checking prior admissions.
func autoWakeFailedDelivery(q *Request, now time.Time, t db.Task, e *agentExecution, r db.TaskRecovery) (bool, string, time.Time, error) {
	if e == nil {
		return false, "", time.Time{}, nil
	}
	c, ok := failedDeliveryChange(q, t)
	if !ok || c.repo == "" || c.head == "" {
		return false, "", time.Time{}, nil
	}
	if c.stage == contract.DeliveryStagePrFailed {
		// The managed delivery observer can verify the job and attach its log before admission.
		// The generic wake still handles changes without a managed receipt and queue failures.
		row, err := q.db().DeliveryCompletionReceipt(q.ctx(), e.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, "", time.Time{}, err
		}
		if err == nil {
			var receipt contract.PublishingHostRecord
			if err := json.Unmarshal(row.Value, &receipt); err != nil {
				return false, "", time.Time{}, err
			}
			state := strings.ToLower(receipt.State)
			if !receipt.IsDraft && (state == "open" || state == "opened") && receipt.Repo == c.repo &&
				receipt.Branch == c.branch && receipt.HeadSha == c.head &&
				(c.url == "" || c.url == receipt.Url) {
				return true, "awaiting exact-head CI recovery", time.Time{}, nil
			}
		}
	}
	change, pipeline := failedGitLabDeliveryPipeline(c, deref(t.ProjectID))
	// Keep the previous lifecycle head guard for unidentified wakes.
	// Identified pipeline admissions are compared by their exact keys below.
	woken, err := q.db().TaskFailedDeliveryWoken(q.ctx(), db.TaskFailedDeliveryWokenParams{
		Target: "task:" + t.ID, Field: failedDeliveryWakeField, Repo: c.repo, Head: c.head,
		LegacyOnly: pipeline > 0,
	})
	if err != nil || woken {
		return false, "", time.Time{}, err
	}
	facts := map[string]string{"repo": c.repo, "branch": c.branch, "head": c.head, "stage": string(c.stage)}
	if pipeline > 0 {
		fingerprint := gitLabFailedCIRecoveryFingerprint(c.head, pipeline)
		woken, err := q.db().GitLabFailedCIRecoveryAdmitted(q.ctx(), db.GitLabFailedCIRecoveryAdmittedParams{
			TaskTarget: "task:" + t.ID, ProjectID: deref(t.ProjectID), Change: change, Fingerprint: fingerprint,
		})
		if err != nil || woken {
			return true, "failed CI run already admitted", time.Time{}, err
		}
		facts["change"], facts["fingerprint"] = change, fingerprint
	}
	if blocked, err := taskRecoveryReplayBlocked(q, t.ID, strPtr(e.SessionID)); err != nil || blocked {
		return true, "technical recovery blocked", time.Time{}, err
	}
	disposition, due, err := recoverMissingTaskResult(q, now, t, e, r, "")
	if err == nil && disposition == recoveryTurnPreparing {
		// Only an admitted turn spends the head's wake; a busy conversation retries on the next wake.
		err = audit(q, "task:"+t.ID, failedDeliveryWakeField, nil, facts, auditExtra{ProjectID: t.ProjectID})
	}
	return true, disposition, due, err
}

// stoppedTurnRestartField marks the automatic restart after one stopped turn: at most one per stopped execution.
const stoppedTurnRestartField = "stopped_turn_restart"

// failedDeliveryCause names the change whose delivery stage failed and what the last forge read showed for
// that exact change (same repository, branch and head, never the request number alone): a failed or cancelled
// GitLab head pipeline with its link, a rebase or conflict requirement, a failed GitHub check run with its link,
// or a merge-queue drop. The change comes from the retained proof, else from the publishing records.
func failedDeliveryCause(q *Request, t db.Task) string {
	c, ok := failedDeliveryChange(q, t)
	if !ok {
		return ""
	}
	stage, repo, branch, head, url, key := c.stage, c.repo, c.branch, c.head, c.url, c.key
	cause := "its checks failed, the merge queue dropped it or it needs a rebase"
	if stage == contract.DeliveryStageMqFailed {
		cause = "the merge queue dropped it after its queue checks failed"
	}
	if head == "" {
		return fmt.Sprintf("The task's published change failed delivery at stage %s: %s.", stage, cause)
	}
	deliveryMu.Lock()
	for k, r := range deliveryLast.repos {
		// Only the cache entry of the change's own forge: the observed one, else the one its link or repository names.
		if key != "" && k != key || key == "" && !changeForgeKey(k, repo, url, deliveryLast.repos) {
			continue
		}
		gitlab := strings.HasPrefix(k, "gitlab:")
		if stage == contract.DeliveryStagePrFailed && gitlab {
			cause = "its head needs a rebase or has conflicts with the target, or its pipeline failed"
		}
		for _, rev := range r.ci.Changes {
			if rev.Branch != branch || rev.Head != head {
				continue
			}
			if p := rev.Pipeline; p != nil && p.SHA == head && (p.Status == "failed" || p.Status == "canceled") {
				cause = fmt.Sprintf("its head pipeline %d %s", p.ID, p.Status)
				if base, _, ok := strings.Cut(url, "/-/merge_requests/"); ok {
					cause += fmt.Sprintf(" (log: %s/-/pipelines/%d)", base, p.ID)
				} else if host, _, ok := strings.Cut(strings.TrimPrefix(k, "gitlab:"), "/"); ok && gitlab {
					cause += fmt.Sprintf(" (log: https://%s/%s/-/pipelines/%d)", host, repo, p.ID)
				}
			}
		}
		if gitlab && stage == contract.DeliveryStagePrFailed && !strings.HasPrefix(cause, "its head pipeline") {
			// The same forge read records the merge status of this exact head: name a rebase or conflicts.
			if host, _, ok := strings.Cut(strings.TrimPrefix(k, "gitlab:"), "/"); ok {
				if b, found, ambiguous := lookupDeliveryBaseByHead(deref(t.ProjectID), "gitlab", host, repo, branch, head); found && !ambiguous {
					switch b.obs.Class {
					case baseStateConflict:
						cause = "its head has conflicts with the target (merge status " + b.obs.Raw + ")"
					case baseStateBehind:
						cause = "its head needs a rebase onto the target (merge status " + b.obs.Raw + ")"
					}
				}
			}
		}
		if !gitlab && stage == contract.DeliveryStagePrFailed {
			// The run that keeps the head at pr_failed: the newest failing latest run of a workflow (the stage's own rule).
			shown := failingRun(r.ci.Runs, head)
			if shown.ID != 0 {
				cause = fmt.Sprintf("its head check run failed (log: https://github.com/%s/actions/runs/%d)", repo, shown.ID)
			}
		}
	}
	deliveryMu.Unlock()
	where := repo + " branch " + branch
	if url != "" {
		where = url + " (branch " + branch + ")"
	}
	return fmt.Sprintf("The task's published change %s at head %s failed delivery at stage %s: %s.", where, head, stage, cause)
}

// changeForgeKey: whether delivery cache key k is the forge of the change in repository repo with link url. GitHub
// keys are the repository; GitLab keys are "gitlab:<host>/<repository>". A GitLab key must match the link's host, or
// be the only GitLab key of that repository when there is no link: another host's same path is another change.
func changeForgeKey(k, repo, url string, repos map[string]*deliveryRepo) bool {
	if repo == "" || k != repo && !strings.HasSuffix(k, "/"+repo) {
		return false
	}
	if !strings.HasPrefix(k, "gitlab:") {
		// A GitHub key never stands for a GitLab merge request or a change on another host.
		host := urlHost(url)
		return k == repo && !strings.Contains(url, "/-/merge_requests/") && (host == "" || strings.EqualFold(host, "github.com"))
	}
	if host := urlHost(url); host != "" {
		return k == "gitlab:"+host+"/"+repo
	}
	n := 0
	for o := range repos {
		if strings.HasPrefix(o, "gitlab:") && strings.HasSuffix(o, "/"+repo) {
			n++
		}
	}
	return n == 1
}

func urlHost(raw string) string {
	if u, err := neturl.Parse(raw); err == nil {
		return u.Host
	}
	return ""
}

func recoveryDeliveryCheckInput(q *Request, t db.Task) (string, error) {
	requirement, err := taskLiveCheck(t)
	if err != nil || requirement == "" {
		return "", nil
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil || deref(proof.ProjectID) != deref(t.ProjectID) {
		return "", err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil || !pr.Delivered || proof.VerificationKey != deliveryCheckKey(t.ID, requirement, pr) {
		return "", err
	}
	return deliveryCheckInput(q, t, pr, requirement, proof.VerificationKey)
}

func admitBudgetedTaskContinuation(q *Request, t db.Task, s *agentSession, requestID, input string, progress []string, turns int32, explicitRetry bool) (*agentExecution, error) {
	first, err := taskNeverStarted(q, t.ID)
	if err != nil {
		return nil, err
	}
	fresh := first != ""
	draftBound := draftRecoveryMarker(progress) != ""
	if fresh && draftBound {
		// Keep the retained-draft instructions and bind the replacement under the existing recovery lease.
		requestID = "first-start:" + first
	} else if fresh {
		// Preserve the operator's reason without telling a never-started worker to resume retained work.
		reason := ""
		if explicitRetry {
			if at := strings.Index(input, "\n\nRequested recovery reason:\n"); at >= 0 {
				reason = input[at:]
			}
		}
		input, requestID = strings.TrimSpace(firstStartInstruction)+reason, "first-start:"+first
	}
	continued, err := submitTaskContinuation(q, s, requestID, input, fleetFor(q, fleetRecovery))
	if err != nil || continued == nil || fresh && !draftBound {
		return continued, err
	}
	err = q.db().TaskRecoveryAdmit(q.ctx(), db.TaskRecoveryAdmitParams{
		TaskID: t.ID, ExecutionID: &continued.ID, Progress: progress, Turns: turns, ExplicitRetry: explicitRetry, PreserveTurns: fresh,
	})
	return continued, err
}

func blockedResultContinuation(q *Request, t db.Task, e *agentExecution, err error) (string, time.Time, error) {
	var he *HTTPError
	if errors.As(err, &he) && he.Code < 500 {
		// The old execution remains the evidence link. The old session is not a recovery target.
		return "continuation prerequisite", time.Time{}, taskRecoveryProblem(q, t, e.ID, "", he.Msg, recoveryContinuationBlocked)
	}
	return "", time.Time{}, err
}

func recoveryStopReason(now time.Time, r db.TaskRecovery, progress []string) string {
	if !now.Before(r.Deadline) {
		return "Fleet reached the 90-minute automatic recovery deadline."
	}
	return recoveryBudgetStopReason(r, progress)
}

func recoveryBudgetStopReason(r db.TaskRecovery, progress []string) string {
	if r.Turns > 0 && !slices.ContainsFunc(progress, func(s string) bool { return !slices.Contains(r.Progress, s) }) {
		return "The recovery turn ended without new verified progress."
	}
	return ""
}

func taskAutomaticStartAllowed(q *Request, executionID string) (bool, time.Time, error) {
	n, err := q.db().TaskAutomaticStartLock(q.ctx(), executionID)
	if err != nil || n == 0 {
		return err == nil, time.Time{}, err
	}
	return taskAutomaticStartPreview(q, executionID)
}

func taskAutomaticStartPreview(q *Request, executionID string) (bool, time.Time, error) {
	check, err := q.db().TaskAutomaticStartAllowed(q.ctx(), executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, time.Time{}, nil
	}
	if check.ExplicitRetry {
		check.Deadline = time.Time{}
	}
	if err != nil || !check.Allowed || check.TaskID == "" {
		return check.Allowed, check.Deadline, err
	}
	t, err := taskLoad(q, check.TaskID)
	if err != nil {
		return false, check.Deadline, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, check.Deadline, err
	}
	if check.DraftRecoveryMarker == "" {
		// Older explicit admissions may have stored only the delivery key. Do
		// not issue a start beside an open PR without an exact draft binding.
		change, err := pendingRecoveryDeliveryChange(q, t)
		if err != nil || taskDeliveryPending(change.stage) {
			return false, check.Deadline, err
		}
		if proof.TaskID != "" {
			pr, err := retainedDelivery(proof)
			if err != nil {
				return false, check.Deadline, err
			}
			if pr.Stage == string(contract.DeliveryStagePrOpen) {
				// A newer failed observation of this exact head is corrective work.
				return failedRetryOfOpenChange(t, proof, pr, change), check.Deadline, nil
			}
		}
		if change.stage == "" && proof.TaskID == "" {
			_, open, err := liveReviewConvergencePR(q, t.ID, deref(t.ProjectID))
			return err == nil && !open, check.Deadline, err
		}
		return true, check.Deadline, nil
	}
	if _, err := confirmDraftRecoveryStart(q, t, proof, check.DraftRecoveryMarker); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			return false, check.Deadline, nil
		}
		return false, check.Deadline, err
	}
	count, err := unscoped(q, func() (int64, error) {
		return q.db().TaskActiveLinkedExecutionCount(q.ctx(), &t.ID)
	})
	return err == nil && count <= 1, check.Deadline, err
}

func draftRecoveryMarker(progress []string) string {
	for _, milestone := range progress {
		if strings.HasPrefix(milestone, "draft-recovery:") {
			return milestone
		}
	}
	return ""
}

func confirmDraftRecoveryStart(q *Request, t db.Task, proof db.TaskDeliveryResult, expected string) (string, error) {
	current, status, err := observedDraftRecoveryProof(q, t, proof, time.Now())
	if err != nil {
		return "", err
	}
	switch status {
	case draftObservationMissing:
		return "", fail(409, "Awaiting a successful project forge open-list observation of the exact draft")
	case draftObservationStale:
		return "", fail(409, "The project forge open-list observation of the exact draft is stale")
	case draftObservationMismatch:
		return "", fail(409, "The forge no longer confirms the same idle draft and head")
	}
	if expected == "" || current != expected {
		return "", fail(409, "The forge no longer confirms the same idle draft and head")
	}
	change, err := pendingRecoveryDeliveryChange(q, t)
	if err != nil {
		return "", err
	}
	change = change.currentDraftObservation()
	if selectedDraftRecoveryMarker(change) != expected || !change.draft {
		return "", fail(409, "The current delivery no longer matches the idle draft")
	}
	if t.HeldBy != nil || t.State == db.TaskStatePaused {
		return "", fail(409, "The task is held or paused")
	}
	if wait, err := waitReason(q, t.ID); err != nil || wait != "" {
		if err != nil {
			return "", err
		}
		return "", fail(409, "The task has an unresolved "+wait)
	}
	if wait, err := taskStallPrerequisite(q, t, time.Now()); err != nil || wait.Reason != "" {
		if err != nil {
			return "", err
		}
		return "", fail(409, wait.Reason)
	}
	pending, err := unscoped(q, func() (bool, error) {
		return q.db().TaskDraftRecoveryReviewPending(q.ctx(), t.ID)
	})
	if err != nil {
		return "", err
	}
	if pending {
		return "", fail(409, "An independent review is active for this task")
	}
	return current, nil
}

// Use the published change identity, independent of live-check policy rekeys.
func draftRecoveryProofMarker(t db.Task, proof db.TaskDeliveryResult) string {
	project := deref(t.ProjectID)
	if project == "" || proof.TaskID != t.ID || proof.VerificationKey == "" || deref(proof.ProjectID) != project {
		return ""
	}
	pr, err := retainedDelivery(proof)
	if err != nil || pr.Stage != string(contract.DeliveryStagePrOpen) || pr.Delivered ||
		pr.RollbackConfirmed || pr.ClosedAt != "" || pr.MergedAt != "" || pr.MergeSHA != "" ||
		pr.URL == "" || pr.Branch == "" || strings.ContainsAny(pr.URL+pr.Branch, "\r\n") || !validCommitSHA(pr.HeadSHA) {
		return ""
	}
	return "draft-recovery:" + strings.ToLower(pr.URL) + "\n" + pr.Branch + "\n" + pr.HeadSHA
}

type draftObservationStatus uint8

const (
	draftObservationMissing draftObservationStatus = iota
	draftObservationStale
	draftObservationMismatch
	draftObservationMatched
)

func draftRecoveryRetainedOpen(project string, proof db.TaskDeliveryResult, pr deliveryMergedPR) bool {
	return project != "" && proof.TaskID != "" && proof.VerificationKey != "" && deref(proof.ProjectID) == project &&
		openRecoveryDeliveryStage(contract.DeliveryStage(pr.Stage)) &&
		!pr.Delivered && !pr.RollbackConfirmed && pr.ClosedAt == "" && pr.MergedAt == "" && pr.MergeSHA == "" &&
		pr.URL != "" && pr.Repo != "" && pr.Number > 0 && pr.Branch != "" &&
		!strings.ContainsAny(pr.URL+pr.Branch, "\r\n") && validCommitSHA(pr.HeadSHA)
}

// A persisted publishing receipt identifies the request, but only a fresh
// successful project-scoped provider open list can confirm that it remains an
// idle draft. An open retained proof for the same request and branch (such as
// an earlier failed head) does not mask a newer live draft observation.
func observedDraftRecoveryProof(q *Request, t db.Task, proof db.TaskDeliveryResult, now time.Time) (marker string, status draftObservationStatus, err error) {
	project := deref(t.ProjectID)
	if project == "" {
		return "", draftObservationMissing, nil
	}
	var change selectedDeliveryChange
	if proof.TaskID == "" {
		change, err = taskRecoveryDeliveryChange(q, t, proof, deliveryMergedPR{})
		if err != nil {
			return "", draftObservationMissing, err
		}
	} else {
		pr, err := scopedRetainedDelivery(q, proof)
		if err != nil {
			return "", draftObservationMissing, err
		}
		if !draftRecoveryRetainedOpen(project, proof, pr) {
			return "", draftObservationMismatch, nil
		}
		change, err = taskRecoveryDeliveryChangeFor(q, t, proof, pr, true)
		if err != nil {
			return "", draftObservationMissing, err
		}
		change = change.currentDraftObservation()
		if !strings.EqualFold(change.repo, pr.Repo) || change.number != pr.Number || change.branch != pr.Branch {
			return "", draftObservationMismatch, nil
		}
	}
	if change.repoKey == "" || change.number <= 0 {
		return "", draftObservationMismatch, nil
	}
	status = providerDraftRecoveryObservation(project, change, now)
	if status != draftObservationMatched {
		return "", status, nil
	}
	if !change.draft {
		return "", draftObservationMismatch, nil
	}
	marker = selectedDraftRecoveryMarker(change)
	if marker == "" {
		return "", draftObservationMismatch, nil
	}
	return marker, draftObservationMatched, nil
}

// A failed or stale read retains the last items for display. It cannot
// authorize a draft recovery or prove that an existing continuation has lost
// its draft.
func providerDraftRecoveryObservation(project string, change selectedDeliveryChange, now time.Time) draftObservationStatus {
	deliveryMu.Lock()
	defer deliveryMu.Unlock()
	repo := deliveryLast.repos[change.repoKey]
	if repo == nil || repo.restored || repo.problem != "" || repo.ci.ReadProject != project ||
		!slices.Contains(repo.projects, project) || repo.ci.OpenListStartedAt.IsZero() ||
		repo.ci.OpenListReadAt.Before(repo.ci.OpenListStartedAt) {
		return draftObservationMissing
	}
	if !deliveryObservationFresh(now, repo.ci.OpenListStartedAt) {
		return draftObservationStale
	}
	head, listed := repo.ci.OpenHeads[change.number]
	if !listed {
		if repo.ci.OpenListComplete {
			return draftObservationMismatch
		}
		return draftObservationMissing
	}
	if head != change.head {
		if validCommitSHA(head) {
			return draftObservationMismatch
		}
		return draftObservationMissing
	}
	for _, item := range repo.items {
		if item.ProjectId != project || item.Number != change.number || !strings.EqualFold(item.Repo, change.repo) ||
			deref(item.HeadSha) != head || item.IsDraft == nil {
			continue
		}
		if *item.IsDraft && deref(item.Branch) == change.branch && item.Stage == contract.DeliveryStagePrOpen {
			return draftObservationMatched
		}
		return draftObservationMismatch
	}
	return draftObservationMissing
}

// Bind draft evidence to the forge's canonical request URL, including its IID.
func selectedDraftRecoveryMarker(draft selectedDeliveryChange) string {
	if draft.stage != contract.DeliveryStagePrOpen || draft.number <= 0 ||
		draft.branch == "" || strings.ContainsAny(draft.branch, "\r\n") || !validCommitSHA(draft.head) {
		return ""
	}
	var requestURL string
	if draft.repo != "" && strings.EqualFold(draft.repoKey, draft.repo) {
		requestURL = fmt.Sprintf("https://github.com/%s/pull/%d", draft.repoKey, draft.number)
	} else if remote, ok := strings.CutPrefix(draft.repoKey, "gitlab:"); ok {
		host, path, found := strings.Cut(remote, "/")
		if !found || host == "" || path == "" || !strings.EqualFold(path, draft.repo) {
			return ""
		}
		requestURL = fmt.Sprintf("https://%s/-/merge_requests/%d", remote, draft.number)
	}
	if requestURL == "" || strings.ContainsAny(requestURL, "\r\n") || draft.url != "" && !strings.EqualFold(draft.url, requestURL) {
		return ""
	}
	return "draft-recovery:" + requestURL + "\n" + draft.branch + "\n" + draft.head
}

func reconcileAutomaticTurns(q *Request, now time.Time, t db.Task, r db.TaskRecovery, proof db.TaskDeliveryResult) (time.Time, error) {
	checks, err := q.db().TaskDeliveryOwnedChecks(q.ctx(), t.ID)
	if err != nil {
		return time.Time{}, err
	}
	if r.ExecutionID != nil {
		e, err := executionMaybe(q, *r.ExecutionID)
		if err != nil {
			return time.Time{}, err
		}
		if e != nil && !e.terminal() {
			deadline := r.Deadline
			if r.ExplicitRetry || !jsonGiven(e.StartedAt) { // the clock starts with the turn
				deadline = time.Time{}
			}
			// Keep the exact retained delivery accepted at admission, or the same open draft for a draft restart
			// (TaskAutomaticStartAllowed).
			key := ""
			draft := draftRecoveryMarker(r.Progress) != ""
			delivered := false
			if proof.TaskID != "" {
				pr, err := retainedDelivery(proof)
				if err != nil {
					return time.Time{}, err
				}
				delivered = pr.Delivered
			}
			if !draft && (r.ExplicitRetry || !delivered) && proof.TaskID != "" && slices.Contains(r.Progress, "delivery:"+proof.VerificationKey) {
				key = proof.VerificationKey
			}
			if marker := draftRecoveryMarker(r.Progress); marker != "" && proof.TaskID != "" && !delivered {
				current, status, err := observedDraftRecoveryProof(q, t, proof, now)
				if err != nil {
					return time.Time{}, err
				}
				if marker == current || status == draftObservationMissing || status == draftObservationStale {
					key = proof.VerificationKey
				}
			}
			checks = append(checks, db.TaskDeliveryOwnedChecksRow{ExecutionID: e.ID, Deadline: deadline, VerificationKey: key})
		}
	}
	var due time.Time
	for _, check := range checks {
		superseded := proof.TaskID != "" && (check.VerificationKey == "" || check.VerificationKey != proof.VerificationKey)
		if err := stopAutomaticTurn(q, now, check.ExecutionID, check.Deadline, superseded); err != nil {
			return time.Time{}, err
		}
		if now.Before(check.Deadline) && (due.IsZero() || check.Deadline.Before(due)) {
			due = check.Deadline
		}
	}
	return due, nil
}

func stopAutomaticTurn(q *Request, now time.Time, id string, deadline time.Time, superseded bool) error {
	expired := !deadline.IsZero() && !now.Before(deadline)
	if !expired && !superseded {
		return nil
	}
	if !superseded {
	}
	return stopAutomaticTurnWithPolicy(q, id, expired)
}

func stopAutomaticTurnWithPolicy(q *Request, id string, expired bool) error {
	if err := lockExecutionTask(q, id); err != nil {
		return err
	}
	if err := q.db().DispExecLock(q.ctx(), id); err != nil {
		return err
	}
	e, err := executionMaybe(q, id)
	if err != nil || e == nil || e.terminal() || isTrue(e.StopRequested) {
		return err
	}
	if !expired {
		if e.State != "preparing" {
			return nil
		}
		if e.HostID != nil {
			neverHandedOut, err := q.db().DispStartNeverHandedOut(q.ctx(), &id)
			if err != nil || !neverHandedOut {
				return err
			}
		}
	}
	reason := "superseded"
	if expired {
		reason = "deadline"
	}
	_, err = requestExecutionStopWithPolicy(q, id, false, reason)
	return err
}

func admitTaskContinuation(q *Request, t db.Task, e *agentExecution, requestID, input string, from starter) (*agentExecution, error) {
	s, err := taskContinuationSession(q, t, e)
	if err != nil {
		return nil, err
	}
	return submitTaskContinuation(q, s, requestID, input, from)
}

func taskContinuationSession(q *Request, t db.Task, e *agentExecution) (*agentSession, error) {
	return taskContinuationSessionFor(q, t, e, false)
}

// lostWriter admits a continuation after an unknown:abandoned run. Only delivery recovery passes it, after it
// has read the published change back from the forge.
func taskContinuationSessionFor(q *Request, t db.Task, e *agentExecution, lostWriter bool) (*agentSession, error) {
	if e != nil {
		if refused, err := taskRetryRefused(q, t.ID, e.ID); err != nil {
			return nil, err
		} else if refused {
			return nil, fail(409, "The retained retry refusal requires a task operator's review.")
		}
	}
	return checkTaskContinuationSession(q, t, e, true, lostWriter)
}

func checkTaskContinuationSession(q *Request, t db.Task, e *agentExecution, lock, abandonedRetry bool) (*agentSession, error) {
	if e == nil || e.SessionID == "" || !e.terminal() || (e.unconfirmed() && !abandonedRetry) {
		return nil, fail(409, "Fleet cannot prove ownership has ended for the previous task session.")
	}
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil {
		return nil, err
	}
	// A check's own session is read only. Once its check has answered, the task's work goes on where the gap was reported;
	// a picture run is never continued, answered or not. The mark never changes, so it is read before the locks: the two
	// sessions are locked together, because locks are taken in the order of their keys.
	id, locks := e.SessionID, []string{"session:" + e.SessionID}
	if s != nil {
		if check := deliveryCheckOf(s.rest); check != nil && (e.Report != nil || len(check.Reads) == 0) {
			id, locks = check.Source, append(locks, "session:"+check.Source)
		}
	}
	if lock {
		if err := kitLock(q, locks...); err != nil {
			return nil, err
		}
	}
	if s, err = sessionMaybe(q, id); err != nil {
		return nil, err
	}
	if s == nil || s.ArchivedAt != nil {
		return nil, fail(409, "The previous task session is missing or archived.")
	}
	if !taskContinuationScope(t, e, s) {
		return nil, fail(409, "The previous session's task or project scope cannot authorize this continuation.")
	}
	authorized, err := taskSessionAuthorized(q, s)
	if err != nil {
		return nil, err
	}
	if !authorized {
		return nil, fail(409, "The previous task session's director access is unavailable or revoked.")
	}
	return s, nil
}

func taskContinuationScope(t db.Task, e *agentExecution, s *agentSession) bool {
	return s.TaskID == t.ID && (s.DeliveryID == "" || s.DeliveryID == t.ID) &&
		s.ProjectID == deref(t.ProjectID) && e.ProjectID == s.ProjectID && s.PipelineRunID == "" && s.BotID == ""
}

func wakeBlockedContinuation(q *Request, id string) error {
	t, err := taskLoad(q, id)
	if err != nil || t.State != db.TaskStateWaiting || t.HeldBy != nil || t.AcceptedAt != nil {
		return err
	}
	open, err := q.db().ProblemIsOpen(q.ctx(), taskRecoveryCause(id, recoveryContinuationBlocked))
	if err != nil || !open {
		return err
	}
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &id)
	if err != nil || pending {
		return err
	}
	return wakeTask(q, id)
}

func submitTaskContinuation(q *Request, s *agentSession, requestID, input string, from starter) (*agentExecution, error) {
	if busy, err := taskSessionBusy(q, s.ID); err != nil || busy {
		return nil, err
	}
	// Scheduled start (task-lifecycle.md): no automatic continuation before notBefore; callers see a busy session.
	if s.TaskID != "" {
		t, err := taskLoad(q, s.TaskID)
		if err != nil && !errors.Is(err, errNotFound) {
			return nil, err
		}
		if err == nil && scheduledAhead(t, time.Now()) {
			return nil, nil
		}
	}
	// A registered turn is not queued behind the task's question or dependency: its caller asks again.
	if err := taskKeepsNotice(q, s, firstString(s.DeliveryID, s.TaskID)); taskTurnStopped(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if pending, err := sessionEarlierReply(q, s.ID, firstString(s.DeliveryID, s.TaskID), nil, nil); err != nil || pending {
		return nil, err
	}
	d, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &s.ID, RequestId: &requestID, Text: &input}, "wake", from)
	return d.execution, err
}

// taskNeverStarted checks the latest primary attempt only. Earlier attempts may have produced work.
func taskNeverStarted(q *Request, taskID string) (string, error) {
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (latest.ID == "" || latest.StartedAt != nil ||
		latest.State != db.ExecutionStateCancelled || latest.Observation != db.ObservationConfirmed || latest.Outcome != "") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	never, err := startNeverHandedOut(q, latest.ID)
	if err != nil {
		return "", err
	}
	if !never {
		run, err := executionGetAs[agentExecution](q, latest.ID)
		if err != nil {
			return "", err
		}
		if deref(run.HostID) != "" || !isTrue(run.StopRequested) || run.StopDetail != stoppedBeforeDispatch {
			return "", nil
		}
		// A durable stop before placement can have only a stop command. An absent
		// scoped start row alone is not proof, because starts may have no project.
		hasStart, err := unscoped(q, func() (bool, error) {
			return q.db().DispHasStartCommand(q.ctx(), &latest.ID)
		})
		if err != nil || hasStart {
			return "", err
		}
	}
	return latest.ID, nil
}

// taskStartText is the task's current title, expected outcome and result destination, read when the run is placed so a
// brief edited while the run was preparing is the one the run receives.
func taskStartText(q *Request, taskID, project string) (string, error) {
	t, err := q.db().TaskGet(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if deref(t.ProjectID) != project {
		return "", fail(403, "Task brief project mismatch")
	}
	return taskText(firstString(deref(t.Code), t.ID), t.Title, deref(t.ExpectedOutcome), deref(t.ResultDestination), t.ID), nil
}

// Clear recovery evidence that now belongs to an older run, while retaining open human escalations.
func clearSupersededTaskRecovery(q *Request, taskID string) error {
	rows, err := q.db().TaskRecoveryProblems(q.ctx(), taskID)
	if err != nil || len(rows) == 0 {
		return err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &taskID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var stale []string
	for _, row := range rows {
		if row.QuestionID != nil || row.ExecutionID == latest.ID {
			continue
		}
		switch strings.TrimPrefix(row.Cause, taskRecoveryCause(taskID, "")) {
		case "stalled", recoveryExhaustedStall, recoveryRetryRefused, "missing_result", "result":
			stale = append(stale, row.ID)
		case recoveryContinuationBlocked, "run_failed", "worker_incomplete", "problem_unblocked":
			if row.ExecutionID != "" {
				stale = append(stale, row.ID)
			}
		}
	}
	return problemsCloseIDs(q, stale, "cleared")
}

func clearPreDeliveryRecovery(q *Request, t db.Task, proof db.TaskDeliveryResult) error {
	if proof.TaskID == "" || deref(proof.ProjectID) != deref(t.ProjectID) {
		return nil
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil || !taskDeliveryInstalled(pr) {
		return err
	}
	rows, err := q.db().TaskRecoveryProblems(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	var cleared []string
	for _, row := range rows {
		switch strings.TrimPrefix(row.Cause, taskRecoveryCause(t.ID, "")) {
		case legacyRecoveryDeadline, recoveryExhaustedStall:
			cleared = append(cleared, row.ID)
		case "stalled", "abandoned", "missing_result", "worker_incomplete", "run_failed", recoveryContinuationBlocked, recoveryRetryRefused:
			if row.StallKind == "question" {
				continue
			}
			preDelivery, err := deliverySupersedesRecovery(q, t.ID, row.ExecutionID, pr)
			if err != nil {
				return err
			}
			if preDelivery {
				replaceable, err := recoveryQuestionReplaceable(q, row.QuestionID)
				if err != nil {
					return err
				}
				if replaceable {
					cleared = append(cleared, row.ID)
				}
			}
		}
	}
	return problemsCloseIDs(q, cleared, "cleared")
}

func recoveryQuestionReplaceable(q *Request, id *string) (bool, error) {
	if id == nil {
		return true, nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), *id)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	return row.State != db.QuestionStateOpen ||
		deref(row.AskedBy) == "fleet" && jsonPathString(row.Data, "escalation") == "work-stall", err
}

func deliverySupersedesRecovery(q *Request, taskID, executionID string, pr deliveryMergedPR) (bool, error) {
	if !taskDeliveryInstalled(pr) {
		return false, nil
	}
	if executionID == "" {
		return true, nil // A missing-result or idle stall has no contradictory execution.
	}
	run, err := q.db().ExecutionByID(q.ctx(), executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && deref(run.TaskID) == taskID &&
		deliverySupersedesExecution(pr, run.EndedAt, jsonPathString(run.Data, "report.outcome")), err
}

func taskRecoveryCause(id, kind string) string {
	return "problem:task-recovery:" + id + ":" + kind
}

func taskRetryRefused(q *Request, taskID, executionID string) (bool, error) {
	refused, _, err := retainedTaskRetryRefusal(q, taskID, executionID)
	return refused, err
}

func retainedTaskRetryRefusal(q *Request, taskID, executionID string) (bool, string, error) {
	problem, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(taskID, recoveryRetryRefused))
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	if err != nil || jsonPathString(problem.Data, "executionId") != executionID {
		return false, "", err
	}
	return true, jsonPathString(problem.Data, "reason"), nil
}

func taskRecoveryReplayBlocked(q *Request, id string, sessionID *string) (bool, error) {
	if blocked, ok := q.waitingBatch.replyRecoveryBlocked(id, sessionID); ok {
		if blocked {
			return true, nil
		}
	} else {
		blocked, err := q.db().TaskReplyRecoveryBlocked(q.ctx(), db.TaskReplyRecoveryBlockedParams{TaskID: id, SessionID: sessionID})
		if err != nil || blocked {
			return blocked, err
		}
	}
	for _, kind := range []string{"reply", "wake_failed"} {
		cause := taskRecoveryCause(id, kind)
		if open, ok := q.waitingBatch.problemIsOpen(cause); ok {
			if open {
				return true, nil
			}
			continue
		}
		if open, err := q.db().ProblemIsOpen(q.ctx(), cause); err != nil || open {
			return open, err
		}
	}
	return false, nil
}

func taskRecoveryProblem(q *Request, t db.Task, eid, sid, reason, kind string, telemetry ...deliveryRecoveryTelemetry) error {
	cause := taskRecoveryCause(firstString(t.ID, sid, eid), kind)
	subject := firstString(deref(t.Code), t.Title, "Conversation recovery")
	next := " Inspect the retained execution and delivery evidence, then use problem_recover to choose an eligible control."
	switch kind {
	case recoveryContinuationBlocked, recoveryRetryRefused, "missing_result":
		next = " Review the retained work in Task Details. An authorized task operator can cancel the idle task."
		if kind == "missing_result" {
			break
		}
		if _, err := retainedRecoveryResult(q, t.ID, eid); err == nil {
			next += " The retained result is eligible: an authorized operator can request its acceptance."
		} else if conflict := (*HTTPError)(nil); !errors.As(err, &conflict) || conflict.Code != 409 {
			return err
		}
	case "result":
		next = " Check the retained report and required artifacts. Use problem_get to check whether duty can offer the result or retry within the remaining recovery budget."
	case "reply":
		next = " Inspect the retained answer and its message receipt. Confirm any external effects before authorizing corrective work."
	case "abandoned", "wake_failed":
		next = " Inspect retained receipts and confirm any external effects before authorizing corrective work."
	}
	data := map[string]string{"taskId": t.ID, "taskCode": deref(t.Code), "executionId": eid, "sessionId": sid, "reason": reason}
	root := map[string]string{}
	if kind == "delivery" {
		root["rootReason"] = reason
	}
	if len(telemetry) != 0 {
		if value := telemetry[0].ReasonCode; value != "" {
			root["reasonCode"] = value
		}
		if value := telemetry[0].GapRefusalReason; value != "" {
			root["gapRefusalReason"] = value
		}
		if b := telemetry[0].Blocked; b != nil {
			root["missingItem"], root["refusedRun"], root["remover"], root["resumes"] = b.Missing, b.Run, b.Remover, b.Resumes
		}
	}
	maps.Copy(data, root)
	summary, deadEndActions, err := taskRecoveryProblemSummary(q, t, cause, eid, kind, data)
	if err != nil {
		return err
	}
	if len(deadEndActions) > 0 {
		next = ""
	}
	text := subject + " · " + strings.TrimSuffix(reason, ".") + "." + next + summary
	p := Problem{Cause: cause, ProjectID: deref(t.ProjectID), Text: text, Data: data}
	if t.State == db.TaskStateFailed && kind == "delivery" {
		// The retained installation is a new incident discovered after the task failed.
		p.Lifecycle = problemIncident
		p.Target = problemTarget{Kind: "task", ID: t.ID, Defect: deliveryVerificationDefect}
	}
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if t.ID != "" && kind == "delivery" {
		rows, lookupErr := q.db().OpenDeliveryVerificationBlockers(q.ctx(), t.ID)
		if lookupErr != nil {
			return lookupErr
		}
		if blocker, ok := taskDeliveryRecoveryBlocker(rows); ok {
			open, err = blocker, nil
			p.Cause = open.Cause
		}
		if err == nil {
			if err := retireDeliveryGapBlockers(q, t.ID); err != nil {
				return err
			}
		}
	}
	if err == nil {
		if open.StallStage != nil {
			if kind == "delivery" && jsonPathString(open.Data, "stallKind") == deliveryProofStall {
				updated, err := q.db().TaskDeliveryStallRootRefresh(q.ctx(), db.TaskDeliveryStallRootRefreshParams{
					ID: open.ID, Root: jsonBytes(root), Wake: root["reasonCode"] == deliveryRepairFailed,
				})
				if updated > 0 && root["reasonCode"] == deliveryRepairFailed && q.app != nil {
					afterCommit(q, q.app.wakeBots)
				}
				return err
			}
			return nil
		}
		if len(deadEndActions) > 0 {
			recordRecoveryDeadEnd(q, "problem_raise", deref(t.ProjectID), t.ID, eid, open.ID, cause, "", deadEndActions)
		}
		return refreshTaskRecoveryProblem(q, open, p)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	id, err := problemRaiseID(q, "task-recovery", p)
	if err != nil {
		return err
	}
	if len(deadEndActions) > 0 {
		recordRecoveryDeadEnd(q, "problem_raise", deref(t.ProjectID), t.ID, eid, id, cause, "", deadEndActions)
	}
	return nil
}

func taskRecoveryProblemSummary(q *Request, t db.Task, cause, eid, kind string, data any) (string, []contract.ProblemRecoveryAction, error) {
	return taskRecoveryProblemSummaryFor(q, t, db.Problem{
		Source:    "task-recovery",
		State:     "open",
		Cause:     cause,
		ProjectID: t.ProjectID,
		Data:      jsonBytes(data),
	}, eid, kind)
}

func taskRecoveryProblemSummaryFor(q *Request, t db.Task, candidate db.Problem, eid, kind string) (string, []contract.ProblemRecoveryAction, error) {
	if t.ID == "" {
		return "", nil, nil
	}
	cur, err := taskLoad(q, t.ID)
	if errors.Is(err, errNotFound) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	cache := &recoveryReadinessCache{}
	if proof, pr, hasProof, perr := loadRecoveryProofIsolated(q, cur, cache); perr == nil && hasProof && deref(proof.ProjectID) == deref(cur.ProjectID) {
		if delivery := formatRecoveryDeliveryEvidence(pr); delivery != "" {
			b.WriteString(" Delivery: ")
			b.WriteString(delivery)
			b.WriteByte('.')
		}
	} else if perr != nil && (q.ctx().Err() != nil || retryable(perr)) {
		return "", nil, perr
	}
	if !openTask[string(cur.State)] && cur.State != db.TaskStateFailed || cur.State == db.TaskStatePaused || cur.HeldBy != nil {
		return b.String(), nil, nil
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &cur.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", nil, err
	}
	candidate.ProjectID = cur.ProjectID
	if eid != "" && latest.ID != eid && !isClosedChangeProblem(candidate, kind) && cur.State != db.TaskStateFailed {
		return b.String(), nil, nil
	}
	actions, err := evaluateRecoveryActions(q, candidate, cur, latest, kind,
		[]string{"retry", "offer", "complete_with_gap", "fail"}, false, false, "", "", cache)
	if err != nil {
		return "", nil, err
	}
	eligible := recoveryActionsEligible(actions)
	if len(eligible) > 0 {
		b.WriteString(" Eligible controls: ")
		b.WriteString(strings.Join(eligible, ", "))
		b.WriteByte('.')
		return b.String(), nil, nil
	}
	if recoveryActionsHasUnknown(actions) {
		b.WriteString(" Eligible controls: unknown (inspect problem_get).")
		return b.String(), nil, nil
	}
	if recoveryActionsDeadEnd(actions) {
		b.WriteString(" Eligible controls: none (Problems duty).")
		return b.String(), actions, nil
	}
	return b.String(), nil, nil
}

func loadRecoveryProofIsolated(q *Request, cur db.Task, cache *recoveryReadinessCache) (db.TaskDeliveryResult, deliveryMergedPR, bool, error) {
	useSavepoint := q.tx != nil
	if useSavepoint {
		if err := exec(q, "SAVEPOINT recovery_delivery_proof"); err != nil {
			return db.TaskDeliveryResult{}, deliveryMergedPR{}, false, err
		}
	}
	proof, pr, hasProof, err := cache.loadProof(q, cur)
	if useSavepoint {
		if err != nil {
			if rerr := exec(q, "ROLLBACK TO SAVEPOINT recovery_delivery_proof"); rerr != nil {
				return db.TaskDeliveryResult{}, deliveryMergedPR{}, false, rerr
			}
		}
		if rerr := exec(q, "RELEASE SAVEPOINT recovery_delivery_proof"); rerr != nil {
			return db.TaskDeliveryResult{}, deliveryMergedPR{}, false, rerr
		}
	}
	return proof, pr, hasProof, err
}

func formatRecoveryDeliveryEvidence(pr deliveryMergedPR) string {
	var ref string
	if pr.Number > 0 {
		prefix := "PR #"
		if pr.GitLab != nil || strings.Contains(pr.URL, "/-/merge_requests/") {
			prefix = "MR !"
		}
		if pr.Repo != "" {
			ref = fmt.Sprintf("%s%d (%s)", prefix, pr.Number, pr.Repo)
		} else {
			ref = fmt.Sprintf("%s%d", prefix, pr.Number)
		}
	} else if pr.URL != "" {
		ref = pr.URL
	}
	if ref == "" {
		return ""
	}
	parts := []string{ref}
	if pr.MergedAt != "" {
		parts = append(parts, "merged "+pr.MergedAt)
	}
	if pr.GitLab != nil && pr.GitLab.At != "" {
		parts = append(parts, "deployed "+pr.GitLab.At)
	} else if pr.Stage == string(contract.DeliveryStageInstalled) && pr.Release != "" {
		if pr.DeliveredAt != "" {
			parts = append(parts, fmt.Sprintf("installed %s (published %s)", pr.Release, pr.DeliveredAt))
		} else {
			parts = append(parts, "installed "+pr.Release)
		}
	}
	return strings.Join(parts, ", ")
}

func rerouteTechnicalTaskQuestions(q *Request, t db.Task) error {
	if !openTask[string(t.State)] {
		if err := withdrawStaleLifecycleDecisions(q, db.StaleLifecycleDecisionsParams{TaskID: &t.ID}); err != nil {
			return err
		}
		return closeTerminalTaskProblems(q, t.ID)
	}
	legacy, err := q.db().TaskTechnicalRecoveryQuestions(q.ctx(), &t.ID)
	if err != nil || len(legacy) == 0 {
		return err
	}
	for _, row := range legacy {
		reason, _, _ := strings.Cut(row.Text, " Review retained work before resuming")
		reason, _, _ = strings.Cut(reason, " Have an authorized task operator")
		reason, _, _ = strings.Cut(reason, ". Choose “")
		if err := taskRecoveryProblem(q, t, deref(row.ExecutionID), deref(row.SessionID), reason, row.Cause); err != nil {
			return err
		}
		cause := taskRecoveryCause(t.ID, row.Cause)
		problem, err := q.db().ProblemOpenGet(q.ctx(), cause)
		if err != nil {
			return err
		}
		why := "Technical recovery moved to " + problemCode(problem.Seq) + "."
		if err := withdrawLifecycleDecision(q, row.ID, t.ProjectID, why); err != nil {
			return err
		}
	}
	_, err = settleTask(q, t.ID, "")
	return err
}

func retainedRecoveryResult(q *Request, taskID, executionID string) (taskAcceptanceResult, error) {
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &taskID)
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	result, err := eligibleTaskResult(q, taskID, false, pending, false, nil)
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	if result.id != executionID || len(result.artifacts) == 0 {
		return taskAcceptanceResult{}, fail(409, "The decision no longer matches an eligible retained result")
	}
	if rejected, err := taskResultRejected(q, taskID, executionID); err != nil {
		return taskAcceptanceResult{}, err
	} else if rejected {
		return taskAcceptanceResult{}, fail(409, "The retained result was already rejected")
	}
	return result, nil
}

func taskRecoveryOperator(q *Request, id string) (db.Task, error) {
	t, err := taskLoad(q, id)
	if err != nil {
		return t, err
	}
	if !mayWriteIn(q.person, deref(t.ProjectID)) {
		return t, fail(403, "Result recovery requires project access with write permission")
	}
	if t.State == db.TaskStatePaused || t.HeldBy != nil || !openTask[string(t.State)] {
		return t, fail(409, "The task must be open and unpaused")
	}
	return t, nil
}

func checkTaskResultRetryAuthority(q *Request, id string) error {
	_, err := taskRecoveryOperator(q, id)
	if err != nil {
		return err
	}
	finishPending := q.startQuestionListGenericStall(questionListGenericStallPendingAuthority)
	pending, err := q.db().TaskHasPendingWork(q.ctx(), &id)
	finishPending()
	if err != nil {
		return err
	}
	if pending {
		return fail(409, "The task still has pending work")
	}
	return nil
}

func reauthorizeTaskRecovery(q *Request, t db.Task) error {
	if err := q.db().TaskRecoveryReauthorize(q.ctx(), db.TaskRecoveryReauthorizeParams{
		TaskID: t.ID, Deadline: time.Now().Add(recoveryWindow), ClockAt: time.Now(),
	}); err != nil {
		return err
	}
	return audit(q, "task:"+t.ID, "recovery_reauthorized", nil, nil, auditExtra{ProjectID: t.ProjectID})
}

func withdrawResolvedTaskRecovery(q *Request, t db.Task, proof db.TaskDeliveryResult) error {
	decisions, err := q.db().TaskGeneratedRecoveryDecisions(q.ctx(), &t.ID)
	if err != nil || len(decisions) == 0 {
		return err
	}
	if proof.TaskID == "" {
		requirement, err := taskLiveCheck(t)
		if err != nil || requirement != "" {
			return nil
		}
		if _, err := acceptanceResult(q, t.ID, false, false, true); err != nil {
			var conflict *HTTPError
			if errors.As(err, &conflict) && conflict.Code == 409 {
				return nil
			}
			return err
		}
		var cleared []string
		for _, decision := range decisions {
			if decision.Cause == "missing_result" || decision.Cause == "result" || decision.Cause == recoveryContinuationBlocked {
				cleared = append(cleared, decision.ID)
			}
		}
		return questionsWithdraw(q, cleared)
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return err
	}
	switch pr.Stage {
	case "closed", "ambiguous", string(contract.DeliveryStagePrFailed), string(contract.DeliveryStageMqFailed):
		return nil
	}
	var resolved []string
	for _, decision := range decisions {
		switch decision.Cause {
		case "missing_result", "result", recoveryContinuationBlocked:
			resolved = append(resolved, decision.ID)
		case "delivery":
			if pr.GitLabFailedJob != "" {
				continue
			}
			if !pr.Delivered {
				resolved = append(resolved, decision.ID)
				continue
			}
			requirement, err := taskLiveCheck(t)
			if err != nil {
				continue
			}
			verified, err := taskDeliveryVerified(q, t, requirement, pr)
			if err != nil {
				return err
			}
			if !verified {
				attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), proof.VerificationKey)
				if err != nil {
					return err
				}
				if len(attempts) == 0 && proof.VerificationKey == deliveryCheckKey(t.ID, requirement, pr) {
					resolved = append(resolved, decision.ID)
				}
				continue
			}
			offered, err := earlierDeliveryOffer(q, t, pr)
			var conflict *HTTPError
			if err != nil && (!errors.As(err, &conflict) || conflict.Code != 409) {
				return err
			}
			if offered {
				resolved = append(resolved, decision.ID)
				continue
			}
			selected, err := guardedAcceptanceResult(q, t.ID, false, false, !deliverySuppliesResult(t, pr))
			if err != nil {
				var conflict *HTTPError
				if errors.As(err, &conflict) && conflict.Code == 409 {
					continue
				}
				return err
			}
			rejected, err := deliveryRejectedEarlier(q, t.ID, selected.id, pr)
			if err != nil {
				return err
			}
			if !rejected {
				resolved = append(resolved, decision.ID)
			}
		}
	}
	return questionsWithdraw(q, resolved)
}

func validDigest(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil && value == strings.ToLower(value)
}

// dependencyRelease keeps a waiting task's own missing proof visible behind its dependency.
func dependencyRelease(outcome *contract.TaskOutcomeFacts) string {
	release := "The required task completes or an authorized operator resolves the dependency."
	if outcome != nil && outcome.State == "delivered" && deref(outcome.Proof) != "proven" && deref(outcome.Proof) != "not_checked" {
		release += " This task's installed change is not proven: an independent verifier then checks the evidence in outcome.proofReason on this task."
	}
	return release
}

// taskNextAction projects current ownership from the same retained facts used for admission.
func taskNextAction(q *Request, t db.Task, detail contract.TaskDetail) (*contract.TaskNextAction, error) {
	makeAction := func(kind contract.TaskNextActionKind, owner, ref, release string) *contract.TaskNextAction {
		return &contract.TaskNextAction{Kind: kind, Owner: owner, Reference: ref, ReleaseCondition: release}
	}
	sessionOwner := func(id string) string {
		if id == "" {
			return "coordinator"
		}
		return "session:" + id
	}
	executionOwner := func(action *contract.TaskNextAction, id string) (*contract.TaskNextAction, error) {
		run, err := executionMaybe(q, id)
		if run != nil {
			action.Owner = sessionOwner(run.SessionID)
		}
		return action, err
	}
	deliveryOwner := func(action *contract.TaskNextAction, pr deliveryMergedPR) (*contract.TaskNextAction, error) {
		session, err := responsibleSession(q, t, pr)
		if session != nil {
			action.Owner = sessionOwner(session.ID)
		}
		return action, err
	}
	latestPublisher := func(action *contract.TaskNextAction) (*contract.TaskNextAction, error) {
		publication, err := q.db().TaskLatestPublishedPR(q.ctx(), t.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return action, nil
		}
		if err != nil {
			return nil, err
		}
		return executionOwner(action, publication.SourceExecutionID)
	}
	latestWorker := func(action *contract.TaskNextAction) (*contract.TaskNextAction, error) {
		for _, run := range slices.Backward(detail.Executions) {
			if run.Kind != "agent_run" || deref(run.SessionId) == "" {
				continue
			}
			worker, err := q.db().RunHealthTaskWorker(q.ctx(), db.RunHealthTaskWorkerParams{
				ID: run.Id, IncludeUnmarkedReadOnly: true,
			})
			if err != nil {
				return nil, err
			}
			if worker {
				action.Owner = sessionOwner(deref(run.SessionId))
				break
			}
		}
		return action, nil
	}
	problemAction := func(seq int64, bot *string, reason string, data []byte) *contract.TaskNextAction {
		owner := "coordinator"
		if bot != nil {
			owner = "bot:" + *bot
		}
		action := makeAction(contract.TaskNextActionKindReconcile, owner, problemCode(seq), reason)
		action.ReasonCode = strPtr(jsonPathString(data, "reasonCode"))
		action.GapRefusalReason = strPtr(jsonPathString(data, "gapRefusalReason"))
		return action
	}
	wakeAction := func(wake db.TaskWake) *contract.TaskNextAction {
		action := makeAction(contract.TaskNextActionKindReconcile, "coordinator", wake.ID, "Fleet reconciles the retained fact against current work.")
		action.Attempts = ptr(int64(wake.Attempts))
		action.NextAttemptAt = ptr(wake.NextAttemptAt.UTC().Format(time.RFC3339))
		action.Error = strPtr(firstString(deref(wake.WaitReason), deref(wake.LastError)))
		return action
	}
	if t.State == db.TaskStateFailed {
		problem, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(t.ID, "delivery"))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil && jsonPathString(problem.Data, "gapRefusalReason") != "" {
			return problemAction(problem.Seq, problem.OwnerBotID, problem.Text, problem.Data), nil
		}
	}
	if taskEnded(t) { // its open wake still switches off a merge
		wake, err := q.db().TaskWakeForAction(q.ctx(), &t.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		action := wakeAction(wake)
		var pending *db.TaskReviewPublishedChangesRow
		err = visitPendingTaskMergeStops(q, t, func(change db.TaskReviewPublishedChangesRow, _ db.ChangeMergeStopRow, _ bool, _ time.Duration) (bool, error) {
			pending = &change
			return false, nil
		})
		if err != nil {
			return nil, err
		}
		if pending != nil {
			return executionOwner(action, pending.SourceExecutionID)
		}
		if t.State == db.TaskStateFailed {
			_, pr, installed, err := retainedTaskInstallation(q, t, &recoveryReadinessCache{})
			if err != nil || !installed {
				return action, err
			}
			return deliveryOwner(action, pr)
		}
		return action, nil
	}
	director := firstString(deref(t.DirectedBy), ownerEmail(q))
	if !openTask[string(t.State)] {
		return nil, nil
	}
	if t.State == db.TaskStatePaused {
		if heldFromForge(t) { // the account that stopped the change is no Fleet person
			return makeAction(contract.TaskNextActionKindPause, director, t.ID, "A person releases the task. "+deref(t.HoldReason)), nil
		}
		if deref(t.HeldBy) == "fleet" {
			return makeAction(contract.TaskNextActionKindPause, director, t.ID, "An authorized operator releases the task. Paused because: "+pauseWhy(t)), nil
		}
		return makeAction(contract.TaskNextActionKindPause, firstString(deref(t.HeldBy), director), t.ID, "An authorized operator resumes the task. Paused because: "+pauseWhy(t)), nil
	}
	for _, e := range detail.Executions {
		if e.Kind != "child_agent" && !executionEnds(string(e.State)) {
			return makeAction(contract.TaskNextActionKindRun, sessionOwner(deref(e.SessionId)), e.Id, "The active execution is placed or its result is observed."), nil
		}
	}
	// A waiting task names its question or dependency below, not a message that this wait may hold back.
	if blocked, err := waitReason(q, t.ID); err != nil {
		return nil, err
	} else if blocked == "" {
		if message, err := q.db().TaskFirstPendingMessage(q.ctx(), &t.ID); err == nil {
			return makeAction(contract.TaskNextActionKindRun, sessionOwner(message.SessionID), message.ID, "The admitted message is promoted."), nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	var offer *contract.TaskNextAction
	for _, question := range detail.Questions {
		if question.State != "open" {
			continue
		}
		if deref(question.Class) == "information" && !strings.HasPrefix(deref(question.AddressedTo), "bot:") {
			if question.Kind == "acceptance" {
				continue
			}
			// A question that holds work makes the task wait, whatever its class: name who answers it.
			if blocks, err := q.db().ProblemQuestionBlocksRecovery(q.ctx(), question.Id); err != nil {
				return nil, err
			} else if !blocks {
				continue
			}
		}
		holder := questionHolder(question.Class, question.AddressedTo, director)
		switch question.Kind {
		case "agent_question", "operator_decision", "secret":
			release := "The addressee answers or an authorized operator withdraws the question."
			if asked, err := time.Parse(time.RFC3339, question.AskedAt); err == nil {
				release += " It has waited since " + askedAt(asked) + "."
			}
			return makeAction(contract.TaskNextActionKindQuestion, holder, question.Id, release), nil
		case "acceptance":
			err := checkRetiredRecoveryOffer(q, question.Id, deref(question.AskedBy))
			if errors.Is(err, errRetiredRecoveryOffer) {
				continue
			}
			if err != nil {
				return nil, err
			}
			offer = makeAction(contract.TaskNextActionKindAcceptance, holder, question.Id, "The reviewer accepts or rejects the offered result.")
		}
	}
	// An offered result blocks its dependents until somebody decides it: name that decision.
	if t.State == db.TaskStateWaiting && deref(t.WaitReason) == deliveredResult {
		action := deliveredDecision(q, t, detail.Outcome)
		if action == nil || action.Owner != "coordinator" {
			return action, nil
		}
		proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
		if err == nil {
			stage, pr, _, err := taskOutcomeInstallation(q, t, proof)
			if err != nil {
				return nil, err
			}
			if stage == "merged" || stage == "installed" {
				if _, err = deliveryOwner(action, pr); err != nil || action.Owner != "coordinator" {
					return action, err
				}
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if detail.DeliveredResult != nil {
			return executionOwner(action, deref(detail.DeliveredResult.ExecutionId))
		}
		return action, nil
	}
	if id, err := q.db().TaskDependencyPending(q.ctx(), t.ID); err == nil {
		return makeAction(contract.TaskNextActionKindDependency, director, id, dependencyRelease(detail.Outcome)), nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	proof, proofErr := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if proofErr != nil && !errors.Is(proofErr, pgx.ErrNoRows) {
		return nil, proofErr
	}
	var pr deliveryMergedPR
	if proofErr == nil {
		var err error
		pr, err = scopedRetainedDelivery(q, proof)
		if err != nil {
			return nil, err
		}
	}
	responsible := func(action *contract.TaskNextAction) (*contract.TaskNextAction, error) {
		if action.Owner != "coordinator" {
			return action, nil
		}
		if proofErr != nil {
			if _, err := latestPublisher(action); err != nil || action.Owner != "coordinator" {
				return action, err
			}
			return latestWorker(action)
		}
		return deliveryOwner(action, pr)
	}
	if gitLabMerge(pr) && pr.Stage == string(contract.DeliveryStageInstalling) && pr.GitLabFailedJob == "" {
		return responsible(makeAction(contract.TaskNextActionKindDelivery, "coordinator", pr.URL,
			"The GitLab deploy pipeline confirms installation of the linked merge request."))
	}
	if offer != nil {
		return offer, nil
	}
	if wait, err := taskStallPrerequisite(q, t, time.Now()); err != nil {
		return nil, err
	} else if wait.Reason != "" {
		action := makeAction(contract.TaskNextActionKindReconcile, "coordinator", wait.Ref, wait.Reason)
		if wait.publisherExecutionID != "" {
			return executionOwner(action, wait.publisherExecutionID)
		}
		return responsible(action)
	}
	if problem, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(t.ID, recoveryRetryRefused)); err == nil {
		duty, err := taskRecoveryDutyStatus(q, deref(t.ProjectID))
		if err != nil {
			return nil, err
		}
		operator := director
		if !mayAccessProjectID(q.peopleSnapshot().person(operator), deref(t.ProjectID)) {
			operator = ownerEmail(q)
		}
		return makeAction(contract.TaskNextActionKindReconcile, operator, problemCode(problem.Seq), problem.Text+duty), nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	stall, stallErr := q.db().TaskStallNextAction(q.ctx(), t.ID)
	if stallErr != nil && !errors.Is(stallErr, pgx.ErrNoRows) {
		return nil, stallErr
	}
	if stallErr == nil && jsonPathString(stall.Data, "stallKind") == recoveryExhaustedStall {
		return problemAction(stall.Seq, stall.OwnerBotID, stall.Text, stall.Data), nil
	}
	problem, problemErr := q.db().TaskRecoveryProblemFind(q.ctx(), t.ID)
	if problemErr != nil && !errors.Is(problemErr, pgx.ErrNoRows) {
		return nil, problemErr
	}
	if stallErr == nil && (problemErr != nil || stall.Seq > problem.Seq) {
		return responsible(problemAction(stall.Seq, stall.OwnerBotID, stall.Text, stall.Data))
	}
	if problemErr == nil {
		return responsible(problemAction(problem.Seq, problem.OwnerBotID, problem.Text, problem.Data))
	}
	wake, wakeErr := q.db().TaskWakeForAction(q.ctx(), &t.ID)
	if wakeErr != nil && !errors.Is(wakeErr, pgx.ErrNoRows) {
		return nil, wakeErr
	}
	if proofErr == nil {
		return responsible(makeAction(contract.TaskNextActionKindDelivery, "coordinator", pr.URL, "The required delivery and live verification are confirmed."))
	}
	if wake.ID != "" {
		return responsible(wakeAction(wake))
	}
	if t.State == db.TaskStateQueued {
		return responsible(makeAction(contract.TaskNextActionKindDispatch, "coordinator", t.ID, "A suitable worker and its prerequisites become available."))
	}
	return responsible(makeAction(contract.TaskNextActionKindUnknown, "coordinator", t.ID, "The lifecycle auditor confirms or repairs the next action."))
}

func init() {
	op("task_lifecycle_check", func(q *Request, _ *contract.TaskLifecycleCheckRequest) (contract.TaskLifecycleCheckReply, error) {
		var result contract.TaskLifecycleCheckReply
		health, err := q.db().TaskWakeHealth(q.ctx())
		if err != nil {
			return result, err
		}
		tasks, err := q.db().TaskWakeAuditTasks(q.ctx(), db.TaskWakeAuditTasksParams{
			Lim: taskWakeCohort, RecoveryWindowSeconds: int32(recoveryWindow / time.Second),
		})
		if err != nil {
			return result, err
		}
		answers, err := q.db().TaskWakeAuditAnswers(q.ctx(), taskWakeCohort)
		if err != nil {
			return result, err
		}
		result.ObservedAt = time.Now().UTC().Format(time.RFC3339)
		result.Pending, result.Failing = health.Pending, health.Failing
		if health.OldestDueAt.Valid {
			result.OldestDueAt = ptr(health.OldestDueAt.Time.UTC().Format(time.RFC3339))
		}
		result.SampleLimit = taskWakeCohort
		result.MissingTaskWakes, result.MissingReplyWakes = int64(len(tasks)), int64(len(answers))
		return result, nil
	})
}

// restartAwaitingRecovery starts a recovery turn after a stopped turn or unfinished draft, once the wake has
// checked for active work, blockers and delivery in flight. When the turn cannot start,
// recoverMissingTaskResult raises the Problem that names the exact blocker (budget, session, prerequisite)
// instead of leaving the task idle.
func restartAwaitingRecovery(q *Request, now time.Time, t db.Task, e *agentExecution, latest db.TaskAcceptanceExecutionRow, recovery db.TaskRecovery, unfinishedDraft bool, proof db.TaskDeliveryResult) (bool, string, time.Time, error) {
	if e == nil || latest.Kind != db.ExecutionKindAgentRun || latest.Observation != db.ObservationConfirmed ||
		deref(latest.Problem) == "unknown:abandoned" || designStageExecution(latest) {
		return false, "", time.Time{}, nil
	}
	if latest.State != db.ExecutionStateCancelled && !unfinishedDraft {
		return false, "", time.Time{}, nil
	}
	current, err := taskLoad(q, t.ID)
	if err != nil || !taskAwaitingRecovery(current) {
		return false, "", time.Time{}, err
	}
	if open, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID); err != nil || len(open) > 0 {
		return false, "", time.Time{}, err
	}
	// An unresolved reply or exhausted reducer may have observed external effects.
	if blocked, err := taskRecoveryReplayBlocked(q, t.ID, latest.SessionID); err != nil || blocked {
		return true, "technical recovery blocked", time.Time{}, err
	}
	// One automatic restart per stopped turn: a turn stopped again is a new execution and earns its own.
	restarted, err := q.db().TaskFailedDeliveryWoken(q.ctx(), db.TaskFailedDeliveryWokenParams{
		Target: "task:" + t.ID, Field: stoppedTurnRestartField, Repo: "execution", Head: latest.ID,
	})
	if err != nil {
		return false, "", time.Time{}, err
	}
	if restarted {
		return true, "stopped turn already restarted", time.Time{}, taskRecoveryProblem(q, current, latest.ID, deref(latest.SessionID),
			"Fleet already restarted the task once after this stopped turn, and the restart left no newer execution.", "missing_result")
	}
	var draftMarker string
	if unfinishedDraft {
		// Legacy waits can have an inferred lease before the first admission.
		recovery.Deadline = recoveryLeaseDeadline(current, recovery, latest)
		draftMarker, _, err = observedDraftRecoveryProof(q, current, proof, now)
		if err != nil {
			return false, "", time.Time{}, err
		}
		if draftMarker == "" && (recovery.Deadline.IsZero() || now.Before(recovery.Deadline)) {
			due := now.Add(time.Minute)
			if !recovery.Deadline.IsZero() && recovery.Deadline.Before(due) {
				due = recovery.Deadline
			}
			return true, "awaiting draft observation", due, nil
		}
	}
	disposition, due, err := recoverMissingTaskResult(q, now, current, e, recovery, draftMarker)
	if err == nil && disposition == recoveryTurnPreparing {
		err = audit(q, "task:"+t.ID, stoppedTurnRestartField, nil, map[string]string{"repo": "execution", "head": latest.ID},
			auditExtra{ProjectID: t.ProjectID})
	}
	return true, disposition, due, err
}

// scheduledRecoveryReason: the recovery turn's stated reason when a task in recovery reaches its notBefore.
const scheduledRecoveryReason = "The task's scheduled start time (notBefore) has come. Continue the task now."

// startScheduledRecovery: a task that waited in recovery for its notBefore gets one recovery turn when the time has
// come and no turn has started since (task-lifecycle.md Scheduled start), but only when task_update renewed its
// recovery for that wait (rescheduleTaskRecovery recorded it in the current recovery generation) and no owner
// decision is pending on its recovery. Otherwise the ordinary recovery path decides.
func startScheduledRecovery(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow) (bool, string, error) {
	if t.NotBefore == nil || scheduledAhead(t, time.Now()) || !taskAwaitingRecovery(t) || latest.ID == "" ||
		latest.Kind != db.ExecutionKindAgentRun || latest.StartedAt == nil || !latest.StartedAt.Before(*t.NotBefore) {
		return false, "", nil
	}
	renewed, err := scheduledRecoveryRenewed(q, t.ID)
	if err != nil || !renewed {
		return false, "", err
	}
	if pending, err := pendingRecoveryDecision(q, t.ID); err != nil || pending {
		return false, "", err
	}
	if _, err := retryTaskRecoveryFor(q, t, latest, "problem_unblocked", scheduledRecoveryReason, "", false, ""); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			return true, "scheduled start refused: " + refusal.Msg, taskRecoveryProblem(q, t, latest.ID, deref(latest.SessionID),
				"Fleet could not start the task at its scheduled time: "+refusal.Msg, recoveryRetryRefused)
		}
		return false, "", err
	}
	return true, "scheduled start", nil
}

// scheduledRecoveryMinDelay: the least notBefore ahead of now that renews a task's recovery. A nearer time only
// delays the task, so task_update cannot renew a spent recovery by scheduling "now".
const scheduledRecoveryMinDelay = time.Hour

// scheduledRecoveryRenewed: rescheduleTaskRecovery renewed the task's current recovery generation.
func scheduledRecoveryRenewed(q *Request, taskID string) (bool, error) {
	r, err := taskRecovery(q, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return q.db().TaskRecoveryRescheduled(q.ctx(), db.TaskRecoveryRescheduledParams{Target: "task:" + taskID, Generation: strconv.Itoa(int(r.Generation))})
}

// pendingRecoveryDecision: an open owner card (question) is attached to one of the task's open recovery Problems.
func pendingRecoveryDecision(q *Request, taskID string) (bool, error) {
	rows, err := q.db().TaskRecoveryProblems(q.ctx(), taskID)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.QuestionID == nil {
			continue
		}
		if open, err := q.db().ProblemQuestionOpen(q.ctx(), *row.QuestionID); err != nil || open {
			return open, err
		}
	}
	return false, nil
}

// rescheduleTaskRecovery: a waiting task (paused or held from waiting included) given a notBefore at least scheduledRecoveryMinDelay ahead waits for its
// window instead of its spent recovery, once per recovery generation: its recovery lease is renewed to run from the
// new time (turns 0, a new generation, recorded as recovery_rescheduled) and its open recovery Problems close. A
// nearer, past or cleared time, a second reschedule in the same generation or a pending owner decision only delays
// the task: no counter is reset and no Problem or card closes.
func rescheduleTaskRecovery(q *Request, t db.Task, notBefore *time.Time) error {
	now := time.Now()
	// A paused or held waiting task is renewed now and keeps it through resume or release.
	waiting := t.State == db.TaskStateWaiting || t.State == db.TaskStatePaused && t.StateBeforePause != nil && *t.StateBeforePause == db.TaskStateWaiting
	if !waiting || notBefore == nil || notBefore.Before(now.Add(scheduledRecoveryMinDelay)) {
		return nil
	}
	if pending, err := pendingRecoveryDecision(q, t.ID); err != nil || pending {
		return err
	}
	deadline := notBefore.Add(recoveryWindow)
	if err := q.db().TaskRecoveryStart(q.ctx(), db.TaskRecoveryStartParams{TaskID: t.ID, ProjectID: t.ProjectID, Deadline: deadline}); err != nil {
		return err
	}
	if renewed, err := scheduledRecoveryRenewed(q, t.ID); err != nil || renewed {
		return err
	}
	if err := q.db().TaskRecoveryReauthorize(q.ctx(), db.TaskRecoveryReauthorizeParams{TaskID: t.ID, Deadline: deadline, ClockAt: *notBefore}); err != nil {
		return err
	}
	r, err := taskRecovery(q, t.ID)
	if err != nil {
		return err
	}
	rows, err := q.db().TaskRecoveryProblems(q.ctx(), t.ID)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	if err := problemsCloseIDs(q, ids, "cleared"); err != nil {
		return err
	}
	return audit(q, "task:"+t.ID, "recovery_rescheduled", nil, map[string]string{"generation": strconv.Itoa(int(r.Generation)),
		"notBefore": notBefore.UTC().Format(time.RFC3339), "deadline": deadline.UTC().Format(time.RFC3339)}, auditExtra{ProjectID: t.ProjectID})
}

func deliveryObservationFresh(now, observed time.Time) bool {
	return !observed.IsZero() && !now.Before(observed) && now.Before(observed.Add(deliveryProofStallLimit))
}

// failedReviewFixText: the writer's fix turn for a failed review, naming its artifact and findings. The delivery
// recovery wake (delivery_recovery.go) owns the turn; its ladder and recovery turn limit bound its turns.
func failedReviewFixText(artifactID, summary string, fails []db.TaskReviewFailsRow) string {
	text := "The independent review of your pushed head failed. Read the review report (artifact " + artifactID +
		") and fix every blocking finding in it, push the fix, then start the closing check of the new head." + reviewClosingRule + reviewSeriesText(fails)
	if summary != "" {
		text += " Verdict: " + summary
	}
	return text
}

// failedReviewForHead: the newest failed review report of the task's change at this exact head, if any.
func failedReviewForHead(q *Request, taskID, head string) (db.TaskFailedDraftReviewRow, error) {
	row, err := q.db().TaskFailedDraftReview(q.ctx(), db.TaskFailedDraftReviewParams{TaskID: taskID, Head: head})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, nil
	}
	return row, err
}
