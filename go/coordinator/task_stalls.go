package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	workStallPassWindow  = 25 * time.Minute
	systemWorkStallCause = "problem:work-stall:system"
)

type workStallEvidence struct {
	TaskID       string `json:"taskId,omitempty"`
	TaskCode     string `json:"taskCode,omitempty"`
	ExecutionID  string `json:"executionId,omitempty"`
	QuestionID   string `json:"sourceQuestionId,omitempty"`
	RecoveryKind string `json:"-"`
	OwnerOnly    bool   `json:"ownerOnly,omitempty"`
	Kind         string `json:"stallKind"`
	Reason       string `json:"reason"`
}

func init() {
	op("work_stalls_view", workStallsView)
}

func (a *App) wakeTaskStalls() {
	a.ensureRuntime()
	select {
	case a.taskStallWake <- struct{}{}:
	default:
	}
}

func workStallsView(q *Request, r *contract.WorkStallsViewRequest) (contract.WorkStallsViewReply, error) {
	out := contract.WorkStallsViewReply{Stalls: []contract.WorkStallRow{}}
	if err := excludeCheck(r.ExcludeProjectIds); err != nil {
		return out, err
	}
	if slices.Contains(r.ProjectIds, "") {
		return out, fail(400, "Use '-' for work outside projects")
	}
	rows, err := q.db().WorkStallsView(q.ctx(), db.WorkStallsViewParams{
		Include: append([]string{}, r.ProjectIds...), Exclude: append([]string{}, r.ExcludeProjectIds...),
	})
	for _, row := range rows {
		out.Stalls = append(out.Stalls, contract.WorkStallRow{
			TaskId: row.ID, Code: row.Code, Title: row.Title, Reason: row.Reason, Since: row.StallSince.UnixMilli(), Kind: row.Kind,
		})
	}
	return out, err
}

func recordWorkStall(q *Request, now, since time.Time, project, title string, evidence workStallEvidence) error {
	cause, source := systemWorkStallCause, "work-stall"
	if evidence.TaskID != "" {
		cause, source = taskRecoveryCause(evidence.TaskID, firstString(evidence.RecoveryKind, "stalled")), "task-recovery"
	}
	bot, err := problemOwner(q, "")
	if err != nil {
		return err
	}
	stage := "system"
	if evidence.TaskID != "" {
		manager, err := q.db().TaskManagingBot(q.ctx(), evidence.TaskID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if manager == "" && bot == nil {
			projectDuty, err := problemOwner(q, project)
			if err != nil {
				return err
			}
			manager = deref(projectDuty)
		}
		if manager != "" && manager != deref(bot) {
			stage, bot = "manager", &manager
		}
	}
	if evidence.OwnerOnly {
		stage, bot = "owner", nil
	}
	text := title + " · " + evidence.Reason + ". Recommendation: inspect the blocker and resume the task when the prerequisite is ready."
	switch evidence.Kind {
	case "system":
		text = evidence.Reason + ". Recommendation: ask HAL0 to check execution capacity and unblock eligible work."
	case "question":
		text = title + " · " + evidence.Reason + ". Recommendation: open the task and answer the waiting question."
	}
	p := Problem{Cause: cause, Text: text, ProjectID: project, Data: evidence, Owner: deref(bot), Unowned: bot == nil}
	var open db.Problem
	if evidence.TaskID == "" {
		open, err = q.db().ProblemOpenGet(q.ctx(), cause)
	} else {
		open, err = q.db().TaskWorkStallProblem(q.ctx(), evidence.TaskID)
	}
	if err == nil && open.StallStage != nil {
		if open.QuestionID != nil {
			return nil
		}
		data, err := problemData(source, p)
		if err != nil {
			return err
		}
		if open.Text != text || !open.StallSince.Equal(since) {
			if err := q.db().WorkStallRefresh(q.ctx(), db.WorkStallRefreshParams{ID: open.ID, Since: tsOf(&since), Text: text, Data: data}); err != nil {
				return err
			}
		}
		if stage == "owner" && *open.StallStage != "owner" {
			return workStallStage(q, open.ID, project, nil, "owner", since, now, text, evidence.TaskCode)
		}
		return nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	legacy, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if err == nil {
		data, err := problemData(source, p)
		if err != nil {
			return err
		}
		if err := q.db().WorkStallRefresh(q.ctx(), db.WorkStallRefreshParams{ID: legacy.ID, Since: tsOf(&since), Text: text, Data: data}); err != nil {
			return err
		}
		return workStallStage(q, legacy.ID, project, bot, stage, since, now, text, evidence.TaskCode)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	id, err := problemRaiseID(q, source, p)
	if err != nil {
		return err
	}
	return workStallStage(q, id, project, bot, stage, since, now, text, evidence.TaskCode)
}

func workStallStage(q *Request, id, project string, bot *string, stage string, since, now time.Time, text, taskCode string) error {
	var deadline *time.Time
	if stage != "owner" {
		deadline = new(now.Add(workStallPassWindow))
	}
	if err := q.db().WorkStallStage(q.ctx(), db.WorkStallStageParams{
		ID: id, Since: tsOf(&since), Stage: stage, Deadline: tsOf(deadline), OwnerBotID: bot,
	}); err != nil {
		return err
	}
	if err := audit(q, "problem:"+id, "stall-stage", nil, stage, auditExtra{ProjectID: optStr(project)}); err != nil {
		return err
	}
	if stage != "owner" {
		if q.app != nil {
			afterCommit(q, q.app.wakeTaskStalls)
			afterCommit(q, q.app.wakeBots)
		}
		return nil
	}
	owner := ownerEmail(q)
	if owner == "" {
		return errors.New("work stall: Fleet owner is unavailable")
	}
	data := jsonBytes(struct {
		ProblemID       string `json:"problemId"`
		Escalation      string `json:"escalation"`
		StallEscalation bool   `json:"stallEscalation"`
		TaskCode        string `json:"stallTaskCode,omitempty"`
	}{id, "only-you", true, taskCode})
	qid, err := askQuestionAs(q, questionAsk{
		Kind: "operator_decision", ProjectID: project, Text: text, Data: data, AskedBy: ptr("fleet"), DirectToOwner: true,
	})
	if err != nil {
		return err
	}
	if err := q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{Holder: owner, ID: qid}); err != nil {
		return err
	}
	_, err = linkProblemEscalation(q, id, qid)
	return err
}

// This is part of the existing task lifecycle audit. The normal Problems wake
// records the exact bot turn, including wakes admitted by an existing trigger.
func auditWorkStalls(ctx context.Context, a *App, now time.Time) error {
	var signals []db.TaskStallSignalsRow
	var open []db.OpenWorkStallsRow
	var system bool
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		signals, err = q.db().TaskStallSignals(q.ctx(), tsOf(&now))
		if err != nil {
			return err
		}
		open, err = q.db().OpenWorkStalls(q.ctx())
		if err != nil {
			return err
		}
		system, err = q.db().SystemWorkStall(q.ctx(), tsOf(new(now.Add(-time.Hour))))
		return err
	}); err != nil {
		return err
	}

	lock := []string{GLOBAL, DISPATCH}
	active := make(map[string]bool, len(signals))
	var failed error
	for _, s := range signals {
		if !s.Since.Valid {
			continue
		}
		active[s.TaskID] = true
		failed = errors.Join(failed, a.store.Write(ctx, nil, lock, func(q *Request) error {
			title := firstString(deref(s.Code), "Task") + " " + s.Title
			reason := cutRunes(strings.Join(strings.Fields(s.Reason), " "), 240)
			return recordWorkStall(q, now, s.Since.Time, deref(s.ProjectID), title, workStallEvidence{
				TaskID: s.TaskID, TaskCode: deref(s.Code), ExecutionID: s.ExecutionID,
				QuestionID: s.QuestionID, OwnerOnly: s.QuestionID != "" && firstString(s.QuestionHolder, ownerEmail(q)) == ownerEmail(q),
				RecoveryKind: s.RecoveryKind, Kind: s.StallKind, Reason: reason,
			})
		}))
	}
	if system {
		failed = errors.Join(failed, a.store.Write(ctx, nil, lock, func(q *Request) error {
			return recordSystemWorkStall(q, now, open)
		}))
	}
	for _, p := range open {
		failed = errors.Join(failed, a.store.Write(ctx, nil, lock, func(q *Request) error {
			return advanceWorkStall(q, now, p, active[p.TaskID], system)
		}))
	}
	return failed
}

func recordSystemWorkStall(q *Request, now time.Time, open []db.OpenWorkStallsRow) error {
	for _, s := range open {
		if s.Cause == systemWorkStallCause {
			return nil
		}
	}
	return recordWorkStall(q, now, now.Add(-time.Hour), "", "", workStallEvidence{
		Kind: "system", Reason: "No open task moved for an hour while work was eligible",
	})
}

func advanceWorkStall(q *Request, now time.Time, previous db.OpenWorkStallsRow, signal, system bool) error {
	p, err := q.db().ProblemGet(q.ctx(), previous.ID)
	if err != nil || p.State != "open" || p.StallStage == nil || deref(p.StallStage) != deref(previous.StallStage) {
		return err
	}
	if previous.StallKind == "system" && !system || previous.StallKind != "system" && previous.StallKind != "idle" && !signal {
		return problemsCloseIDs(q, []string{p.ID}, "cleared")
	}
	if previous.StallKind == "idle" && !signal {
		idleBefore := now.Add(-max(time.Millisecond, envMs("FLEET_TASK_LIVENESS_IDLE_MS", 2*60*60*1000)))
		ids, err := q.db().TaskLivenessDue(q.ctx(), db.TaskLivenessDueParams{
			IdleBefore: tsOf(&idleBefore), TaskID: &previous.TaskID, IncludeOpenStall: true,
		})
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return problemsCloseIDs(q, []string{p.ID}, "cleared")
		}
	}
	if p.QuestionID != nil || *p.StallStage == "owner" {
		return nil
	}
	passEnded := previous.PassObservation == "confirmed" &&
		slices.Contains([]string{"succeeded", "failed", "cancelled"}, previous.PassState)
	if passEnded || p.StallDeadline != nil && !p.StallDeadline.After(now) {
		if *p.StallStage == "manager" {
			bot, err := problemOwner(q, "")
			if err != nil {
				return err
			}
			if err := workStallStage(q, p.ID, deref(p.ProjectID), bot, "system", *p.StallSince, now, p.Text, ""); err != nil {
				return err
			}
			return admitWorkStallPass(q, bot, p.ID, p.Reopened, "system")
		}
		var evidence workStallEvidence
		if err := lenientDecode(p.Data, &evidence); err != nil {
			return err
		}
		return workStallStage(q, p.ID, deref(p.ProjectID), nil, "owner", *p.StallSince, now, p.Text, evidence.TaskCode)
	}
	if p.StallPassID != nil {
		return nil
	}
	return admitWorkStallPass(q, p.OwnerBotID, p.ID, p.Reopened, *p.StallStage)
}

func admitWorkStallPass(q *Request, owner *string, id string, reopened int32, stage string) error {
	if owner == nil {
		return nil
	}
	bot, err := readBotFull(q, *owner)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, _, _, err = admitBotWake(q, &bot, botWakeReq{
		Cause: "work-stall", DedupKey: fmt.Sprintf("stall:%s:%d:%s", id, reopened, stage),
		SentBy: "fleet", Source: "trigger", CheckPause: true, Thread: problemsSubject,
	})
	return err
}
