package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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

	closedReopenPending     = "pending"
	closedReopenUnconfirmed = "unconfirmed"
	closedReopenReopened    = "reopened"
	closedReopenFailed      = "failed"
)

type closedReopenUnconfirmedErr struct{ err error }

func (e closedReopenUnconfirmedErr) Error() string { return e.err.Error() }
func (e closedReopenUnconfirmedErr) Unwrap() error { return e.err }

// closedReopenPendingErr marks an inconclusive preflight read before any forge write.
type closedReopenPendingErr struct{ err error }

func (e closedReopenPendingErr) Error() string { return e.err.Error() }
func (e closedReopenPendingErr) Unwrap() error { return e.err }

// startFreshCheckoutAt pins a start-fresh worker's repository (failing if the requested repo is no longer configured
// in live project settings or the dispatch snapshot) and worktree base ref to origin/<baseBranch>.
func startFreshCheckoutAt(q *Request, projectID string, p *contract.StartPayload, baseBranch, startRepo string) error {
	if startRepo != "" && q != nil && projectID != "" {
		foundLive := false
		for _, repo := range projectRepoSpecs(q, projectID) {
			if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok {
				full := ref.Provider + ":" + ref.Host + "/" + ref.Slug
				if strings.EqualFold(full, startRepo) || (!strings.Contains(startRepo, ":") && strings.EqualFold(ref.Slug, startRepo)) {
					foundLive = true
					break
				}
			}
		}
		if !foundLive {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
	}
	if p.Project == nil {
		if startRepo != "" {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
		return nil
	}
	if startRepo != "" {
		var rawRepos []json.RawMessage
		if err := json.Unmarshal(p.Project["repos"], &rawRepos); err != nil || len(rawRepos) == 0 {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
		matched := false
		for i, raw := range rawRepos {
			var spec struct {
				Remote string `json:"remote"`
				Forge  string `json:"forge"`
				Host   string `json:"host"`
			}
			if json.Unmarshal(raw, &spec) != nil {
				continue
			}
			if ref, ok := contract.ParseRepoRemote(spec.Remote, spec.Forge, spec.Host); ok {
				full := ref.Provider + ":" + ref.Host + "/" + ref.Slug
				if strings.EqualFold(full, startRepo) || (!strings.Contains(startRepo, ":") && strings.EqualFold(ref.Slug, startRepo)) {
					matched = true
					if i > 0 {
						reordered := make([]json.RawMessage, 0, len(rawRepos))
						reordered = append(reordered, rawRepos[i])
						reordered = append(reordered, rawRepos[:i]...)
						reordered = append(reordered, rawRepos[i+1:]...)
						p.Project["repos"] = jsonBytes(reordered)
					}
					break
				}
			}
		}
		if !matched {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
	}
	if baseBranch != "" {
		var wt contract.ProjectWorktree
		_ = json.Unmarshal(p.Project["worktree"], &wt)
		ref := "origin/" + baseBranch
		wt.BaseRef = &ref
		wt.StartFromOrigin = ptr(true)
		p.Project["worktree"] = jsonBytes(wt)
	}
	return nil
}

// closedChangeProblemQuestionID returns p.QuestionID only when it points to a Fleet-generated
// closed-change card (or legacy optionless closed-change card), never a separate human decision.
func closedChangeProblemQuestionID(q *Request, p db.Problem) (string, error) {
	if p.QuestionID == nil {
		return "", nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var d workStallDecision
	_ = json.Unmarshal(row.Data, &d)
	if d.ClosedChange != nil || isLegacyClosedChangeQuestion(row) {
		return row.ID, nil
	}
	return "", nil
}

func isDefinitiveForge4xx(err error) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Code >= 400 && he.Code < 500 &&
		he.Code != http.StatusRequestTimeout && he.Code != http.StatusTooManyRequests
}

func problemMatchesClosedChange(q *Request, open db.Problem, changeKey string) bool {
	var d map[string]string
	_ = json.Unmarshal(open.Data, &d)
	if d["code"] != string(deliveryClosed) {
		return false
	}
	if d["change"] == changeKey {
		return true
	}
	if d["change"] == "" {
		if open.QuestionID == nil {
			return true
		}
		if row, err := q.db().TaskQuestion(q.ctx(), *open.QuestionID); err == nil {
			var qd workStallDecision
			_ = json.Unmarshal(row.Data, &qd)
			if (qd.ClosedChange != nil && qd.ClosedChange.Change == changeKey) || isLegacyClosedChangeQuestion(row) {
				return true
			}
		}
	}
	return false
}

// closeDeliveryProblemForChange closes the task's delivery Problem only when it belongs to changeKey
// (or carries no change key), so an older in-flight PR cannot clear a newer PR's open decision.
func closeDeliveryProblemForChange(q *Request, taskID, changeKey string) error {
	cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var d map[string]string
	_ = json.Unmarshal(open.Data, &d)
	if d["change"] != "" && d["change"] != changeKey {
		return nil
	}
	return problemClose(q, cause)
}

func closeSupersededClosedChangeProblemInTx(q *Request, taskID, changeKey string) error {
	cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !problemMatchesClosedChange(q, open, changeKey) {
		return nil
	}
	return problemClose(q, cause)
}

func closeSupersededClosedChangeProblem(ctx context.Context, a *App, target deliveryRecoveryTarget) {
	id := deref(target.worker.TaskID)
	if id == "" {
		return
	}
	cause := taskRecoveryCause(id, deliveryRecoveryCause)
	var staleProblem bool
	var staleReopen *closedChangeRecord
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		if open, err := q.db().ProblemOpenGet(q.ctx(), cause); err == nil {
			staleProblem = problemMatchesClosedChange(q, open, target.key())
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if raw, err := q.db().DeliveryClosedDecisionRecord(q.ctx(), db.DeliveryClosedDecisionRecordParams{
			TaskTarget: "task:" + id, Change: target.key(),
		}); err == nil {
			var rec closedChangeRecord
			if json.Unmarshal(raw, &rec) == nil && rec.Action == closedActionReopen &&
				(rec.ReopenState == closedReopenPending || rec.ReopenState == closedReopenUnconfirmed) {
				staleReopen = &rec
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return nil
	}); err != nil || (!staleProblem && staleReopen == nil) {
		return
	}
	project := deref(target.worker.ProjectID)
	_ = a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return err
		}
		if staleReopen != nil {
			rec := *staleReopen
			rec.ReopenState = closedReopenFailed
			rec.ReopenError = "A newer published change has superseded this closed change"
			if err := audit(q, "task:"+id, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: &project, Reason: rec.ReopenError}); err != nil {
				return err
			}
		}
		return closeSupersededClosedChangeProblemInTx(q, id, target.key())
	})
}

func closedChangeStartFreshLabel(baseBranch string) string {
	return "Start fresh from " + firstString(baseBranch, "main")
}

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
	Change      string `json:"change"`
	Provider    string `json:"provider,omitempty"`
	Host        string `json:"host,omitempty"`
	Repo        string `json:"repo,omitempty"`
	Number      string `json:"number,omitempty"`
	Action      string `json:"action"`
	Abandoned   bool   `json:"abandoned,omitempty"`
	Reopened    bool   `json:"reopened,omitempty"`
	ReopenState string `json:"reopenState,omitempty"`
	ReopenError string `json:"reopenError,omitempty"`
	QuestionID  string `json:"questionId,omitempty"`
	SessionID   string `json:"sessionId,omitempty"`
	Branch      string `json:"branch,omitempty"`
	BaseBranch  string `json:"baseBranch,omitempty"`
	Head        string `json:"head,omitempty"`
	URL         string `json:"url,omitempty"`
}

func deliveryCanReopen(q *Request, target deliveryRecoveryTarget, o deliveryRecoveryObservation) bool {
	if !o.branchPresent {
		return false
	}
	if q.app != nil && q.app.closedChangeReopen != nil {
		return true
	}
	if target.ref.Provider != "gitlab" {
		return false
	}
	return gitlabProjectCanReopen(q, deref(target.worker.ProjectID), target.ref)
}

func gitlabProjectCanReopen(q *Request, project string, ref contract.RepoRef) bool {
	if project == "" || ref.Provider != "gitlab" {
		return false
	}
	var repoConn string
	found := false
	for _, repo := range projectRepoSpecs(q, project) {
		parsed, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		if ok && parsed.Provider == "gitlab" && strings.EqualFold(parsed.Host, ref.Host) && strings.EqualFold(parsed.Slug, ref.Slug) {
			repoConn = repo.Connection
			found = true
			break
		}
	}
	if !found {
		return false
	}
	owner, _, _ := strings.Cut(ref.Slug, "/")
	_, conn, keyed, err := gitlabConnectionOf(q, ref.Host, owner, repoConn)
	if err != nil || !keyed || conn == nil {
		return false
	}
	return slices.Contains(conn.Tools, gatewayGrantTool("gitlab", "delivery_mr_reopen"))
}

func closedChangeQuestionSpec(open db.Problem, target deliveryRecoveryTarget, o deliveryRecoveryObservation, head string, canReopen bool) ([]string, workStallDecision) {
	w := target.worker
	base := firstString(w.BaseBranch, "main")
	options := []string{closedChangeStartFreshLabel(base)}
	actions := []string{closedActionStartFresh}
	if canReopen {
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
			BaseBranch: base,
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

func isLegacyClosedChangeQuestion(row db.Question) bool {
	if row.State != db.QuestionStateOpen || row.Kind != db.QuestionKindOperatorDecision || deref(row.AskedBy) != "fleet" {
		return false
	}
	if len(tgChoices(row.Options)) != 0 {
		return false
	}
	var stall workStallDecision
	return lenientDecode(row.Data, &stall) == nil && stall.ClosedChange == nil
}

func legacyClosedQuestionID(q *Request, taskID string) (string, error) {
	open, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(taskID, deliveryRecoveryCause))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil || open.QuestionID == nil || !isClosedChangeProblem(open, deliveryRecoveryCause) {
		return "", err
	}
	existing, err := q.db().TaskQuestion(q.ctx(), *open.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if isLegacyClosedChangeQuestion(existing) {
		return existing.ID, nil
	}
	return "", nil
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
	if cc.Repo != "" && cc.Provider != "" && cc.Host != "" && workerNumber(cc.Number) > 0 {
		newer, err := q.db().DeliveryTaskNewerChange(q.ctx(), db.DeliveryTaskNewerChangeParams{
			Repo: cc.Repo, ProjectID: deref(t.ProjectID), TaskID: t.ID,
			Provider: cc.Provider, Host: cc.Host, Number: workerNumber(cc.Number),
		})
		if err != nil {
			return err
		}
		if newer {
			return fail(409, "A newer published change has superseded this closed change")
		}
	}
	if action == closedActionReopen {
		if err := validateClosedChangeReopenSession(q, t, reopenSid); err != nil {
			return err
		}
	}
	record := closedChangeRecord{
		Change:     cc.Change,
		Provider:   cc.Provider,
		Host:       cc.Host,
		Repo:       cc.Repo,
		Number:     cc.Number,
		Action:     action,
		Abandoned:  action == closedActionStartFresh,
		QuestionID: row.ID,
		SessionID:  firstString(reopenSid, cc.SessionID),
		Branch:     cc.Branch,
		BaseBranch: firstString(cc.BaseBranch, "main"),
		Head:       cc.Head,
		URL:        cc.URL,
	}
	if action == closedActionReopen {
		record.ReopenState = closedReopenPending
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
		// Persist the reopen intent and close the Problem now; deliveryCIWorkerPoll
		// executes and verifies the forge reopen outside any DB transaction.
		return problemClose(q, p.Cause)
	case closedActionCancel:
		if err := cancelTask(q, t.ID); err != nil {
			return err
		}
		return problemClose(q, p.Cause)
	}
	return fail(409, "The closed-change action is unavailable")
}

func validateClosedChangeReopenSession(q *Request, t db.Task, sid string) error {
	s, err := sessionLocked(q, sid)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return fail(409, "The closed change's task session is unavailable")
		}
		return err
	}
	if s.TaskID != t.ID || s.ProjectID != deref(t.ProjectID) {
		return fail(409, "The closed change's task session can no longer continue")
	}
	ok, err := taskSessionAuthorized(q, &s)
	if err != nil {
		return err
	}
	if !ok {
		return fail(409, "The closed change's task session can no longer continue")
	}
	if busy, err := taskSessionBusy(q, s.ID); err != nil {
		return err
	} else if busy {
		return fail(409, "The task conversation already owns a turn")
	}
	return nil
}

func checkClosedChangeReopenReady(ctx context.Context, a *App, id string, cc *closedChangeDecision, latestChange bool) (superseded, deferred bool, err error) {
	if !latestChange {
		return true, false, nil
	}
	err = a.store.Read(ctx, nil, func(q *Request) error {
		t, err := taskLoad(q, id)
		if err != nil {
			return err
		}
		if !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
			return fail(409, "The task is no longer open for reopen")
		}
		if cc.Repo != "" && cc.Provider != "" && cc.Host != "" && workerNumber(cc.Number) > 0 {
			newer, err := q.db().DeliveryTaskNewerChange(q.ctx(), db.DeliveryTaskNewerChangeParams{
				Repo: cc.Repo, ProjectID: deref(t.ProjectID), TaskID: t.ID,
				Provider: cc.Provider, Host: cc.Host, Number: workerNumber(cc.Number),
			})
			if err != nil {
				return err
			}
			if newer {
				superseded = true
				return nil
			}
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := recoveryControlReadyFor(q, t, latest, prCIRecovery, "retry", false, false, ""); err != nil {
			var he *HTTPError
			if errors.As(err, &he) && he.Code == 409 {
				deferred = true
				return nil
			}
			return err
		}
		s, err := sessionMaybe(q, cc.SessionID)
		if err != nil {
			return err
		}
		if s == nil || s.TaskID != t.ID || s.ProjectID != deref(t.ProjectID) {
			return fail(409, "The closed change's task session can no longer continue")
		}
		ok, err := taskSessionAuthorized(q, s)
		if err != nil {
			return err
		}
		if !ok {
			return fail(409, "The closed change's task session director lost project access")
		}
		if busy, err := taskSessionBusy(q, s.ID); err != nil {
			return err
		} else if busy {
			return fail(409, "The task conversation already owns a turn")
		}
		return nil
	})
	return superseded, deferred, err
}

// runPendingClosedChangeReopen executes and verifies a pending forge reopen outside any
// database transaction, then commits the outcome and admits the continuation turn.
func runPendingClosedChangeReopen(ctx context.Context, a *App, target deliveryRecoveryTarget, rec closedChangeRecord, o deliveryRecoveryObservation, readErr error) error {
	id := deref(target.worker.TaskID)
	project := deref(target.worker.ProjectID)
	cc := closedChangeDecision{
		Change:     rec.Change,
		Provider:   firstString(rec.Provider, target.ref.Provider),
		Host:       firstString(rec.Host, target.ref.Host),
		Repo:       firstString(rec.Repo, target.ref.Slug),
		Number:     firstString(rec.Number, target.worker.Number),
		Branch:     firstString(rec.Branch, target.worker.Branch),
		BaseBranch: firstString(rec.BaseBranch, target.worker.BaseBranch, "main"),
		Head:       firstString(rec.Head, target.worker.Head),
		URL:        firstString(rec.URL, o.url),
		SessionID:  firstString(rec.SessionID, deref(target.worker.SessionID)),
	}
	superseded, deferred, reopenErr := checkClosedChangeReopenReady(ctx, a, id, &cc, target.latestChange)
	if deferred {
		return nil
	}
	if superseded {
		return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
			rec.ReopenState = closedReopenFailed
			rec.ReopenError = "A newer published change has superseded this closed change"
			if err := audit(q, "task:"+id, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: &project, Reason: rec.ReopenError}); err != nil {
				return err
			}
			return closeSupersededClosedChangeProblemInTx(q, id, target.key())
		})
	}
	keepPending := false
	unconfirmed := false
	if reopenErr == nil && cc.Provider == "gitlab" && (a == nil || a.closedChangeReopen == nil) {
		// Always verify GitLab MR identity, state, and head with a fresh uncached read before acting or admitting.
		if live, err := readLiveGitLabMR(ctx, a, project, &cc); err != nil {
			reopenErr = err
			if !isDefinitiveForge4xx(err) {
				if rec.ReopenState == closedReopenUnconfirmed {
					unconfirmed = true
				} else {
					keepPending = true
				}
			}
		} else if err := applyLiveGitLabMR(&o, live, &cc); err != nil {
			reopenErr = err
		} else {
			readErr = nil
			if o.closed && !o.merged && rec.ReopenState == closedReopenPending {
				// Refresh source-branch existence live as well; the cached poll may have skipped it or staled.
				present, berr := readLiveGitLabBranch(ctx, a, project, &cc)
				o.branchPresent, o.branchErr = present, berr
			}
		}
	}
	if reopenErr == nil {
		switch {
		case readErr != nil:
			reopenErr = readErr
			if isDefinitiveForge4xx(readErr) {
				// Definite 4xx (such as 400/404/422): terminal refusal, not transient.
			} else if rec.ReopenState == closedReopenUnconfirmed {
				unconfirmed = true
			} else {
				keepPending = true
			}
		case o.merged:
			return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				rec.ReopenState = closedReopenReopened
				if err := audit(q, "task:"+id, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
				return problemClose(q, taskRecoveryCause(id, deliveryRecoveryCause))
			})
		case cc.Head != "" && o.head != cc.Head:
			reopenErr = fmt.Errorf("closed change head moved from %s to %s before reopen", cc.Head, o.head)
		case !o.closed:
			// Already open on the approved head (including after an unconfirmed reopen write).
		case rec.ReopenState == closedReopenUnconfirmed:
			// Fresh read confirms the change is still closed; do not replay the mutation blindly.
			reopenErr = errors.New("forge did not reopen the closed change after an unconfirmed write")
		case !o.branchPresent && o.branchErr != nil:
			reopenErr = o.branchErr
			if !isDefinitiveForge4xx(o.branchErr) {
				keepPending = true
			}
		case !o.branchPresent:
			reopenErr = errors.New("source branch is no longer present on the forge")
		default:
			reopenErr = reopenClosedChangeOnForge(ctx, a, project, id, &cc, target.latestChange)
			if errors.Is(reopenErr, errClosedReopenDeferred) {
				return nil
			}
			if errors.Is(reopenErr, errClosedReopenSuperseded) {
				return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
						return err
					}
					rec.ReopenState = closedReopenFailed
					rec.ReopenError = "A newer published change has superseded this closed change"
					if err := audit(q, "task:"+id, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: &project, Reason: rec.ReopenError}); err != nil {
						return err
					}
					return closeSupersededClosedChangeProblemInTx(q, id, target.key())
				})
			}
			var unc closedReopenUnconfirmedErr
			var pend closedReopenPendingErr
			if errors.As(reopenErr, &unc) {
				unconfirmed = true
			} else if errors.As(reopenErr, &pend) {
				keepPending = true
			}
		}
	}
	return a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if cc.SessionID != "" && reopenErr == nil {
			if err := kitLock(q, "session:"+cc.SessionID); err != nil {
				return err
			}
		}
		if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
			return err
		}
		t, err := taskLoad(q, id)
		if errors.Is(err, errNotFound) || err == nil && (t.State != db.TaskStateInProgress && t.State != db.TaskStateWaiting) {
			return nil
		}
		if err != nil {
			return err
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &id})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if reopenErr != nil {
			if keepPending {
				rec.ReopenState = closedReopenPending
				rec.ReopenError = reopenErr.Error()
				return audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: reopenErr.Error()})
			}
			if unconfirmed {
				rec.ReopenState = closedReopenUnconfirmed
				rec.ReopenError = reopenErr.Error()
				return audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: reopenErr.Error()})
			}
			rec.ReopenState = closedReopenFailed
			rec.ReopenError = reopenErr.Error()
			if err := audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: reopenErr.Error()}); err != nil {
				return err
			}
			return deliveryRecoveryProblemWith(q, t, target, latest, o, deliveryClosed, "The forge refused to reopen the closed change: "+reopenErr.Error())
		}
		if cc.Repo != "" && cc.Provider != "" && cc.Host != "" && workerNumber(cc.Number) > 0 {
			newer, err := q.db().DeliveryTaskNewerChange(q.ctx(), db.DeliveryTaskNewerChangeParams{
				Repo: cc.Repo, ProjectID: deref(t.ProjectID), TaskID: t.ID,
				Provider: cc.Provider, Host: cc.Host, Number: workerNumber(cc.Number),
			})
			if err != nil {
				return err
			}
			if newer {
				rec.ReopenState = closedReopenFailed
				rec.ReopenError = "A newer published change has superseded this closed change"
				if err := audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: rec.ReopenError}); err != nil {
					return err
				}
				return closeSupersededClosedChangeProblemInTx(q, t.ID, target.key())
			}
		}
		if err := recoveryControlReadyFor(q, t, latest, prCIRecovery, "retry", true, false, ""); err != nil {
			var he *HTTPError
			if errors.As(err, &he) && he.Code == 409 {
				// A blocker opened while the reopen was in flight: record unconfirmed so the next poll
				// reconciles the already-open change once the blocker clears without replaying PUT.
				rec.ReopenState = closedReopenUnconfirmed
				rec.ReopenError = he.Msg
				return audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID, Reason: he.Msg})
			}
			return err
		}
		rec.ReopenState = closedReopenReopened
		rec.Reopened = true
		if err := audit(q, "task:"+t.ID, "delivery-closed-decision", nil, rec, auditExtra{ProjectID: t.ProjectID}); err != nil {
			return err
		}
		if err := reopenClosedChangeTurn(q, t, rec.QuestionID, cc.SessionID, &cc); err != nil {
			var refusal *HTTPError
			if errors.As(err, &refusal) && refusal.Code < 500 {
				return deliveryRecoveryProblemWith(q, t, target, latest, o, deliveryCustody, refusal.Msg)
			}
			return err
		}
		return problemClose(q, taskRecoveryCause(t.ID, deliveryRecoveryCause))
	})
}

func readLiveGitLabMR(ctx context.Context, a *App, project string, cc *closedChangeDecision) (glMR, error) {
	var mr glMR
	origin, err := url.Parse(gatewayProviders["gitlab"].BaseUrl)
	if err != nil || origin.Scheme != "https" || !strings.EqualFold(cc.Host, origin.Host) {
		return mr, errors.New("GitLab host does not match the configured gateway origin")
	}
	var connection string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		for _, repo := range projectRepoSpecs(q, project) {
			ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
			if ok && ref.Provider == "gitlab" && strings.EqualFold(ref.Host, cc.Host) && strings.EqualFold(ref.Slug, cc.Repo) {
				connection = repo.Connection
				return nil
			}
		}
		return errors.New("project has no matching GitLab repository binding")
	}); err != nil {
		return mr, err
	}
	owner, _, _ := strings.Cut(cc.Repo, "/")
	liveCtx := context.WithValue(ctx, forgePollRepoKey{}, nil)
	raw, err := readGitlab(liveCtx, a, project, cc.Host, owner, connection, "delivery_mr", map[string]string{
		"project_id": url.PathEscape(cc.Repo),
		"mr_iid":     cc.Number,
	}, 0)
	if err != nil {
		return mr, err
	}
	if err := json.Unmarshal(raw, &mr); err != nil || mr.IID == 0 || mr.State == "" {
		return mr, errors.New("forge returned an unreadable merge request")
	}
	return mr, nil
}

func readLiveGitLabBranch(ctx context.Context, a *App, project string, cc *closedChangeDecision) (bool, error) {
	origin, err := url.Parse(gatewayProviders["gitlab"].BaseUrl)
	if err != nil || origin.Scheme != "https" || !strings.EqualFold(cc.Host, origin.Host) {
		return false, errors.New("GitLab host does not match the configured gateway origin")
	}
	var connection string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		for _, repo := range projectRepoSpecs(q, project) {
			ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
			if ok && ref.Provider == "gitlab" && strings.EqualFold(ref.Host, cc.Host) && strings.EqualFold(ref.Slug, cc.Repo) {
				connection = repo.Connection
				return nil
			}
		}
		return errors.New("project has no matching GitLab repository binding")
	}); err != nil {
		return false, err
	}
	owner, _, _ := strings.Cut(cc.Repo, "/")
	liveCtx := context.WithValue(ctx, forgePollRepoKey{}, nil)
	raw, err := readGitlab(liveCtx, a, project, cc.Host, owner, connection, "delivery_branch", map[string]string{
		"project_id": url.PathEscape(cc.Repo),
		"branch":     cc.Branch,
	}, 0)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Code == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	var branch struct{ Name string }
	if err := json.Unmarshal(raw, &branch); err != nil || branch.Name != cc.Branch {
		return false, nil
	}
	return true, nil
}

func gitlabMRIdentityMatches(mr glMR, cc *closedChangeDecision) bool {
	return strconv.FormatInt(mr.IID, 10) == cc.Number &&
		mr.SourceProjectID > 0 && mr.SourceProjectID == mr.TargetProjectID &&
		mr.SourceBranch == cc.Branch &&
		mr.TargetBranch == cc.BaseBranch &&
		contract.ValidPublishingSHA(mr.SHA)
}

func applyLiveGitLabMR(o *deliveryRecoveryObservation, live glMR, cc *closedChangeDecision) error {
	if !gitlabMRIdentityMatches(live, cc) {
		return errors.New("GitLab merge request no longer matches its managed repository, branch or target")
	}
	switch live.State {
	case "merged":
		o.head, o.closed, o.merged = live.SHA, false, true
		return nil
	case "closed":
		o.head, o.closed, o.merged = live.SHA, true, false
		return nil
	case "opened":
		o.head, o.closed, o.merged = live.SHA, false, false
		return nil
	default:
		return fmt.Errorf("GitLab returned an unexpected merge request state %q", live.State)
	}
}

func verifyGitLabReopenResponse(raw []byte, cc *closedChangeDecision) error {
	var mr glMR
	if err := json.Unmarshal(raw, &mr); err != nil ||
		mr.IID == 0 || mr.State == "" ||
		mr.SourceProjectID <= 0 || mr.TargetProjectID <= 0 ||
		mr.SourceBranch == "" || mr.TargetBranch == "" || mr.SHA == "" {
		return closedReopenUnconfirmedErr{err: errors.New("forge returned an incomplete reopen response")}
	}
	if !gitlabMRIdentityMatches(mr, cc) || mr.State != "opened" || (cc.Head != "" && mr.SHA != cc.Head) {
		return errors.New("forge did not confirm that the closed merge request reopened on the expected head")
	}
	return nil
}

var (
	errClosedReopenSuperseded = errors.New("closed change superseded before reopen")
	errClosedReopenDeferred   = errors.New("closed change reopen deferred by task blocker")
)

func reopenClosedChangeOnForge(ctx context.Context, a *App, project, taskID string, cc *closedChangeDecision, latestChange bool) error {
	if a != nil && a.closedChangeReopen != nil {
		sup, def, err := checkClosedChangeReopenReady(ctx, a, taskID, cc, latestChange)
		if def {
			return errClosedReopenDeferred
		}
		if sup {
			return errClosedReopenSuperseded
		}
		if err != nil {
			return err
		}
		return a.closedChangeReopen(ctx, project, *cc)
	}
	if cc.Provider != "gitlab" {
		return errors.New("this forge does not support reopening the closed change")
	}
	if gatewayURL() == "" {
		return closedReopenPendingErr{err: errors.New("gitlab delivery_mr_reopen: connection-unavailable")}
	}
	owner, _, _ := strings.Cut(cc.Repo, "/")
	var connName string
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var repoConn string
		found := false
		for _, repo := range projectRepoSpecs(q, project) {
			ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
			if ok && ref.Provider == "gitlab" && strings.EqualFold(ref.Host, cc.Host) && strings.EqualFold(ref.Slug, cc.Repo) {
				repoConn = repo.Connection
				found = true
				break
			}
		}
		if !found {
			return errors.New("project has no matching GitLab repository binding")
		}
		name, conn, keyed, err := gitlabConnectionOf(q, cc.Host, owner, repoConn)
		if err != nil {
			return err
		}
		if !keyed || conn == nil {
			return errors.New("project has no active GitLab gateway connection")
		}
		if !slices.Contains(conn.Tools, gatewayGrantTool("gitlab", "delivery_mr_reopen")) {
			return errors.New("GitLab connection lacks delivery_mr_reopen grant")
		}
		connName = name
		return nil
	}); err != nil {
		return err
	}
	token, release, err := readTokenFor(ctx, a, connName, project)
	if err != nil {
		return closedReopenPendingErr{err: err}
	}
	defer release()
	spec := gatewayProviders["gitlab"].Tools["delivery_mr_reopen"]
	body, err := forgeGatewayBody("gitlab", spec, map[string]string{
		"project_id": url.PathEscape(cc.Repo),
		"mr_iid":     cc.Number,
	})
	if err != nil {
		return err
	}
	// Final lifecycle fence immediately before the external PUT: no token mint, binding lookup, or backoff sits after this.
	sup, def, err := checkClosedChangeReopenReady(ctx, a, taskID, cc, latestChange)
	if def {
		return errClosedReopenDeferred
	}
	if sup {
		return errClosedReopenSuperseded
	}
	if err != nil {
		return err
	}
	line := gatewayCall(ctx, token, connName, "delivery_mr_reopen", body, false)
	if line.Outcome != contract.CallOutcomeOk {
		if line.Status >= 400 && line.Status < 500 && line.Status != http.StatusRequestTimeout && line.Status != http.StatusTooManyRequests {
			return fail(int(line.Status), fmt.Sprintf("GitLab delivery_mr_reopen: HTTP %d", line.Status))
		}
		return closedReopenUnconfirmedErr{err: fmt.Errorf("gitlab delivery_mr_reopen: %s %d", deref(line.ErrorCode), line.Status)}
	}
	return verifyGitLabReopenResponse(line.Output, cc)
}

func startFreshClosedChangeTurn(q *Request, t db.Task, questionID string, cc *closedChangeDecision) error {
	pid := deref(t.ProjectID)
	if pid == "" {
		return fail(409, "The task has no project")
	}
	if cc.Repo != "" {
		foundRepo := false
		for _, repo := range projectRepoSpecs(q, pid) {
			if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok &&
				(cc.Provider == "" || ref.Provider == cc.Provider) &&
				(cc.Host == "" || strings.EqualFold(ref.Host, cc.Host)) &&
				strings.EqualFold(ref.Slug, cc.Repo) {
				foundRepo = true
				break
			}
		}
		if !foundRepo {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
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
	if s, err := sessionLocked(q, out.SessionId); err != nil {
		return err
	} else {
		s.StartBaseBranch = base
		if cc.Provider != "" && cc.Host != "" && cc.Repo != "" {
			s.StartRepo = cc.Provider + ":" + cc.Host + "/" + cc.Repo
		} else {
			s.StartRepo = cc.Repo
		}
		if err := sessionPut(q, &s); err != nil {
			return err
		}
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
	input := fmt.Sprintf("Operator reopened the closed change %s on branch %s targeting %s. Read current forge status, preserve existing work, and complete review and merge under the project publishing policy.",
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
