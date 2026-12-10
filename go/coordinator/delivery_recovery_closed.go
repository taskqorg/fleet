package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	closedChangeStartFresh = "Start fresh from main"
	closedChangeReopen     = "Reopen the closed change"
	closedChangeCancel     = "Cancel the task"

	closedActionStartFresh = "start_fresh"
	closedActionReopen     = "reopen"
	closedActionCancel     = "cancel"
)

type closedChangeDecision struct {
	Change     string   `json:"change"`
	Provider   string   `json:"provider"`
	Host       string   `json:"host"`
	Repo       string   `json:"repo"`
	Number     string   `json:"number"`
	Branch     string   `json:"branch"`
	BaseBranch string   `json:"baseBranch"`
	Head       string   `json:"head"`
	URL        string   `json:"url,omitempty"`
	SessionID  string   `json:"sessionId,omitempty"`
	Actions    []string `json:"actions"`
}

type closedChangeRecord struct {
	Change     string `json:"change"`
	Action     string `json:"action"`
	Abandoned  bool   `json:"abandoned,omitempty"`
	QuestionID string `json:"questionId,omitempty"`
	SessionID  string `json:"sessionId,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Head       string `json:"head,omitempty"`
}

func closedChangeQuestionSpec(open db.Problem, target deliveryRecoveryTarget, o deliveryRecoveryObservation, head string) ([]string, workStallDecision) {
	w := target.worker
	options := []string{closedChangeStartFresh}
	actions := []string{closedActionStartFresh}
	if o.canReopen && (target.ref.Provider == "github" || target.ref.Provider == "gitlab") {
		options = append(options, closedChangeReopen)
		actions = append(actions, closedActionReopen)
	}
	options = append(options, closedChangeCancel)
	actions = append(actions, closedActionCancel)
	return options, workStallDecision{
		ProblemID:  open.ID,
		Problem:    problemCode(open.Seq),
		Escalation: "closed-change",
		ClosedChange: &closedChangeDecision{
			Change:     target.key(),
			Provider:   target.ref.Provider,
			Host:       target.ref.Host,
			Repo:       target.ref.Slug,
			Number:     w.Number,
			Branch:     w.Branch,
			BaseBranch: firstString(w.BaseBranch, "main"),
			Head:       head,
			URL:        o.url,
			SessionID:  deref(w.SessionID),
			Actions:    actions,
		},
	}
}

func closedChangeAction(row db.Question, cc *closedChangeDecision, answer string) (string, error) {
	i := slices.Index(tgChoices(row.Options), answer)
	if i < 0 || i >= len(cc.Actions) {
		return "", fail(400, "Choose one of the listed closed-change actions")
	}
	return cc.Actions[i], nil
}

func isClosedChangeProblem(p db.Problem, kind string) bool {
	if kind != deliveryRecoveryCause {
		return false
	}
	var evidence struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(p.Data, &evidence) == nil && evidence.Code == string(deliveryClosed)
}

func applyClosedChangeAnswer(q *Request, row db.Question, d workStallDecision, answer string) error {
	cc := d.ClosedChange
	action, err := closedChangeAction(row, cc, answer)
	if err != nil {
		return err
	}
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if err != nil {
		return err
	}
	if p.State != "open" || deref(p.QuestionID) != row.ID {
		return fail(409, "The closed-change decision is no longer current")
	}
	tid := deref(row.TaskID)
	var reopenSid string
	if action == closedActionReopen {
		reopenSid = cc.SessionID
		if reopenSid == "" {
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &tid})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			reopenSid = deref(latest.SessionID)
		}
		if reopenSid == "" {
			return fail(409, "The closed change has no task session to continue")
		}
		// Match message admission lock order: session lock before task lock.
		if err := kitLock(q, "session:"+reopenSid); err != nil {
			return err
		}
	}
	if _, err := q.db().TaskRecoveryTaskLock(q.ctx(), tid); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		return err
	}
	t, err := taskLoad(q, tid)
	if err != nil {
		return err
	}
	if !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
		return fail(409, "The task is no longer open for this closed-change decision")
	}
	record := closedChangeRecord{
		Change:     cc.Change,
		Action:     action,
		Abandoned:  action == closedActionStartFresh,
		QuestionID: row.ID,
		SessionID:  firstString(reopenSid, cc.SessionID),
		Branch:     cc.Branch,
		Head:       cc.Head,
	}
	if err := audit(q, "task:"+t.ID, "delivery-closed-decision", nil, record,
		auditExtra{ProjectID: t.ProjectID, Reason: answer}); err != nil {
		return err
	}
	switch action {
	case closedActionStartFresh:
		if err := startFreshClosedChangeTurn(q, t, row.ID, cc); err != nil {
			return err
		}
		return problemClose(q, p.Cause)
	case closedActionReopen:
		if err := reopenClosedChangeTurn(q, t, row.ID, reopenSid, cc); err != nil {
			return err
		}
		return problemClose(q, p.Cause)
	case closedActionCancel:
		if err := cancelTask(q, t.ID); err != nil {
			return err
		}
		return problemClose(q, p.Cause)
	}
	return fail(409, "The closed-change action is unavailable")
}

func startFreshClosedChangeTurn(q *Request, t db.Task, questionID string, cc *closedChangeDecision) error {
	pid := deref(t.ProjectID)
	if pid == "" {
		return fail(409, "The task has no project")
	}
	director, err := resolveClosedChangeDirector(q, t, pid)
	if err != nil {
		return err
	}
	base := firstString(cc.BaseBranch, "main")
	changeLabel := firstString(cc.URL, cc.Change)
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s: %s\n", firstString(deref(t.Code), t.ID), t.Title)
	if s := strings.TrimSpace(deref(t.ExpectedOutcome)); s != "" {
		fmt.Fprintf(&b, "\nExpected outcome:\n%s\n", s)
	}
	fmt.Fprintf(&b, "\nThe previous change %s was closed without merge and recorded as abandoned (do not reopen it). Start fresh from %s on a new branch and deliver the current expected outcome under the project rules.",
		changeLabel, base)
	text := b.String()
	reqID := "delivery-closed:start-fresh:" + questionID
	r := contract.SessionStartRequest{
		ProjectId: &pid,
		TaskId:    &t.ID,
		RequestId: &reqID,
		Text:      &text,
	}
	if profileForRole(projectSettingsOf(q, pid), "worker") {
		role := "worker"
		r.Role = &role
	} else {
		prevID := cc.SessionID
		if prevID == "" {
			if latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID}); err == nil {
				prevID = deref(latest.SessionID)
			}
		}
		if prevID == "" {
			return fail(409, "The project has no configured worker role and no previous session profile")
		}
		prev, err := sessionMaybe(q, prevID)
		if err != nil {
			return err
		}
		if prev == nil {
			return fail(409, "The previous task session is unavailable")
		}
		profile, _ := prev.profile()
		if profile.ID == "" {
			return fail(409, "The previous task session has no worker profile")
		}
		access := contract.SessionAccessWrite
		branch := true
		r.ProfileId, r.Access, r.Branch = &profile.ID, &access, &branch
	}
	person, body, agent := q.person, q.body, q.agent
	q.person, q.body, q.agent = director, jsonBytes(r), ""
	defer func() { q.person, q.body, q.agent = person, body, agent }()
	out, err := sessionStart(q, &r)
	if err != nil {
		return err
	}
	if out.NextAction != nil {
		return fail(409, *out.NextAction)
	}
	if deref(t.WaitReason) != "" {
		if err := q.db().DispTaskSetWaitReason(q.ctx(), db.DispTaskSetWaitReasonParams{ID: t.ID}); err != nil {
			return err
		}
	}
	return nil
}

func resolveClosedChangeDirector(q *Request, t db.Task, pid string) (*Person, error) {
	candidates := []string{deref(t.DirectedBy)}
	if q.person != nil {
		candidates = append(candidates, q.person.Email)
	}
	candidates = append(candidates, ownerEmailOf(q.app))
	for _, email := range candidates {
		if email == "" {
			continue
		}
		p, err := resolvePersonLive(q, email)
		if err != nil {
			continue
		}
		if mayWriteProject(p) && mayAccessProjectID(p, pid) {
			return p, nil
		}
	}
	return nil, fail(403, "No eligible director with project write access can start a fresh worker turn")
}

func reopenClosedChangeTurn(q *Request, t db.Task, questionID, sid string, cc *closedChangeDecision) error {
	s, err := sessionLocked(q, sid)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return fail(409, "The closed change's task session is unavailable")
		}
		return err
	}
	if s.TaskID != t.ID || s.ProjectID != deref(t.ProjectID) || s.ArchivedAt != nil || s.DirectorAccessRevokedAt != nil {
		return fail(409, "The closed change's task session can no longer continue")
	}
	base := firstString(cc.BaseBranch, "main")
	changeLabel := firstString(cc.URL, cc.Change)
	input := fmt.Sprintf("Operator chose to reopen the closed change %s on branch %s targeting %s. Reopen the closed change on the forge when allowed, read current forge status, preserve existing work, and complete review and merge under the project publishing policy.",
		changeLabel, cc.Branch, base)
	run, err := submitTaskContinuation(q, &s, "delivery-closed:reopen:"+questionID, input)
	if err != nil {
		return err
	}
	if run == nil {
		return fail(409, "The task conversation already owns a turn")
	}
	wakeDispatchAfter(q)
	return nil
}
