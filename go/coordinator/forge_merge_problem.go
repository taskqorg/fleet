package main

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

func (d deliveryBlocker) mergePermission() bool {
	return d.Operation == "request_merge" && d.Reason == contract.ForgePermissionDenied
}

func mergePermissionTarget(ref contract.RepoRef, base string) deliveryBlocker {
	return deliveryBlocker{
		Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, Base: base,
		Operation: "request_merge", Reason: contract.ForgePermissionDenied,
	}
}

func recordMergePermissionProblem(q *Request, project, source string, d deliveryBlocker) (string, error) {
	if err := acquireTxLock(q, "problems:"+d.cause(project)); err != nil {
		return "", err
	}
	// Keep the first worker target usable for duty's authority decision. Later
	// workers update the same Problem's count without swapping its task or head.
	open, err := q.db().ProblemOpenByCause(q.ctx(), d.cause(project))
	if err == nil {
		p, err := q.db().ProblemGet(q.ctx(), open.ID)
		if err != nil {
			return "", err
		}
		code := problemCode(p.Seq)
		if err := associateMergePermission(q, source, code); err != nil {
			return "", err
		}
		return code, q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: open.ID, IncrementCount: true})
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var taskCode string
	if source != "" {
		e, err := getExecution(q, source)
		if err != nil {
			return "", err
		}
		if e.ProjectID != project || e.SessionID == "" {
			return "", fail(403, "Merge permission report does not match a project session")
		}
		s, err := sessionByID(q, e.SessionID)
		if err != nil {
			return "", err
		}
		d.Session, d.Execution, d.Task = s.ID, e.ID, firstString(e.DeliveryID, e.TaskID, s.DeliveryID, s.TaskID)
		if d.Task != "" {
			t, err := taskLoad(q, d.Task)
			if err != nil {
				return "", err
			}
			taskCode = deref(t.Code)
		}
	}
	p, err := raiseDeliveryBlocker(q, project, taskCode, d)
	if err != nil {
		return "", err
	}
	code := problemCode(p.Seq)
	if err := associateMergePermission(q, source, code); err != nil {
		return "", err
	}
	if q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return code, nil
}

func associateMergePermission(q *Request, source, code string) error {
	if source == "" {
		return nil
	}
	return q.db().EventsMergePermissionBlocked(q.ctx(), db.EventsMergePermissionBlockedParams{ID: source, Code: code})
}

func openMergePermissionCode(q *Request, project string, d deliveryBlocker) (string, error) {
	p, err := q.db().ProblemOpenGet(q.ctx(), d.cause(project))
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return problemCode(p.Seq), nil
}

func mergeOnHold(code string) string {
	return contract.ForgePermissionDenied + ": merge is waiting for " + code
}

func recordLegacyMergePermission(q *Request, b *contract.PublishingHostRecord, c agentCommand, source string) (string, error) {
	msg, project := deref(b.Error), deref(b.ProjectId)
	ref := contract.RepoRef{Provider: b.Provider, Host: b.Host, Slug: b.Repo}
	preflight := deref(b.Action) == contract.ForgeMergeScopeCheck
	if !preflight && (!contract.IsMergePermissionError(msg) || deref(b.Action) != "request_merge" || projectpublisher.Required(ref)) {
		return "", nil
	}
	if preflight && (msg != "" || projectpublisher.Required(ref)) {
		return "", fail(403, "Merge permission preflight does not match the legacy publishing route")
	}
	if preflight && contract.SmenaPublishingRepo(project, ref) &&
		(deref(b.BaseBranch) != "main" || deref(b.MergeMethod) != contract.SmenaNoQueueMergeMethod) {
		return "", fail(409, "Declared Smena no-queue delivery requires squash into main")
	}
	if project == "" || (c.ProjectID != "" && c.ProjectID != project) || b.Number <= 0 || !contract.ValidPublishingSHA(b.HeadSha) ||
		!validForgeBranch(b.Branch) || !validForgeBranch(deref(b.BaseBranch)) {
		return "", fail(403, "Merge permission receipt is outside the command scope")
	}
	var operatorVetoSeq int64
	switch contract.CommandKind(c.Kind) {
	case contract.CommandKindPublishing:
		var p contract.PublishingCommandPayload
		if err := json.Unmarshal(c.Payload, &p); err != nil {
			return "", err
		}
		if p.Action != "request_merge" || p.ProjectId != project || p.RequestId != deref(b.RequestId) || p.Provider != b.Provider || p.Host != b.Host ||
			!strings.EqualFold(p.Repo, b.Repo) || p.BaseBranch != deref(b.BaseBranch) || (p.Branch != nil && *p.Branch != b.Branch) ||
			(p.Number != nil && *p.Number != b.Number) || (p.ExpectedHeadSha != nil && *p.ExpectedHeadSha != b.HeadSha) {
			return "", fail(403, "Merge permission receipt does not match the dispatched operation")
		}
		if deref(p.ExpectedHeadSha) == b.HeadSha && (p.Number != nil || p.Branch != nil) {
			operatorVetoSeq = valueOr(p.OperatorVetoSeq)
		}
	case contract.CommandKindStart, contract.CommandKindInput:
		e, err := getExecution(q, source)
		if err != nil {
			return "", err
		}
		s, prefix, err := forgeProjectSettings(q, e, project)
		if err != nil {
			return "", err
		}
		var start contract.StartPayload
		if err := json.Unmarshal(c.Payload, &start); err != nil {
			return "", err
		}
		session, err := sessionByID(q, e.SessionID)
		if err != nil {
			return "", err
		}
		bound, ok := forgeSelectedRepoRef(s, b.HostId)
		repo := forgeSelectedRepo(s, b.HostId)
		branch := prefix + "/" + contract.WorkspaceSession(c.SessionID, deref(start.WorkspaceKey))
		if !ok || repo == nil || bound.Provider != ref.Provider || bound.Host != ref.Host || !strings.EqualFold(bound.Slug, ref.Slug) ||
			deref(b.BaseBranch) != firstString(repo.DefaultBranch, "main") || s.Execution == nil || !s.Execution.Forge ||
			s.Integration == nil || !s.Integration.AutoMerge || isTrue(start.ReadOnly) || session.Access == "read" ||
			session.Branch != nil && !*session.Branch || b.Branch != branch {
			return "", fail(403, "Merge permission receipt does not match the execution's writable branch")
		}
	default:
		return "", fail(403, "Invalid merge permission receipt command")
	}
	d := mergePermissionTarget(ref, deref(b.BaseBranch))
	request := deref(b.RequestId)
	if request == "" {
		return "", fail(403, "A merge receipt needs its admitted request identity")
	}
	binding := mergeReceiptBinding(project, c.ID, b)
	if preflight {
		var sourceTask string
		if source != "" {
			e, err := getExecution(q, source)
			if err != nil {
				return "", err
			}
			s, err := sessionByID(q, e.SessionID)
			if err != nil {
				return "", err
			}
			sourceTask = publishingTask(e, s)
		}
		if err := checkTaskMerge(q, "request_merge", project, ref.Slug, b.Number, b.Branch, sourceTask); err != nil {
			return "", err
		}
		if c.Kind != string(contract.CommandKindPublishing) { // that command was checked when it was requested
			if err := checkHumanStop(q, project, ref, b.Number, b.Branch, sourceTask); err != nil {
				return "", err
			}
		}
		// The approved merge may have waited long for its host: a review can have failed since the owner's yes.
		if id, ok := strings.CutPrefix(request, ownerMergeRequest); ok {
			card, err := q.db().TaskQuestion(q.ctx(), id)
			if err != nil {
				return "", err
			}
			if refusal, err := failedReviewRefusal(q, deref(card.TaskID), b.HeadSha); err != nil {
				return "", err
			} else if refusal != "" {
				return "", fail(409, refusal)
			}
		}
		code, err := openMergePermissionCode(q, project, d)
		if err != nil {
			return "", err
		}
		if code != "" {
			return code, associateMergePermission(q, source, code)
		}
		var queuePolicy string
		var vetoSeq int64
		if contract.DeclaresNoMergeQueue(project, ref, deref(b.BaseBranch)) {
			var facts struct {
				MergeQueuePolicy string `json:"mergeQueuePolicy"`
				OperatorVetoSeq  int64  `json:"operatorVetoSeq,omitempty"`
			}
			if json.Unmarshal(b.Result, &facts) != nil || facts.MergeQueuePolicy != "none" {
				return "", fail(409, "Publisher does not support the project's declared no-queue merge policy")
			}
			reviewed, err := recordedPublishingReview(q, project, ref, b.Branch, b.HeadSha, true)
			if err != nil {
				return "", err
			}
			if !reviewed {
				return "", fail(409, "Declared no-queue delivery requires a recorded independent review of the exact head")
			}
			vetoSeq, err = publishingVetoSequence(q, project, ref.Slug, strconv.FormatInt(b.Number, 10), b.Branch)
			if err != nil {
				return "", err
			}
			if vetoSeq != 0 && vetoSeq != operatorVetoSeq {
				return "", fail(409, "Delivery is on hold after a merge veto; ask the orchestrator to resume delivery")
			}
			queuePolicy = facts.MergeQueuePolicy
		}
		stable := mergeRequestBinding(project, b)
		admitted, err := legacyMergeAlreadyAdmitted(q, project, c.ID, b, stable, binding)
		if err != nil {
			return "", err
		}
		if admitted {
			return "", fail(409, "Merge request was already admitted. Inspect exact-head status before retry")
		}
		return "", recordMergeAdmission(q, b, c.ID, sourceTask, queuePolicy, vetoSeq)
	}
	admitted, err := q.db().AuditMergeAdmission(q.ctx(), db.AuditMergeAdmissionParams{Target: binding, ProjectID: project})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fail(403, "Merge refusal did not match an admitted project, branch, number and head")
	}
	if err != nil {
		return "", err
	}
	if admitted.Field == "merge_refused" {
		var previous string
		err := json.Unmarshal(admitted.Value, &previous)
		return previous, err
	}
	// An admitted mutation can report late after the owner resolved its cause.
	// A close recorded after admission supersedes that historical refusal.
	_, err = q.db().ProblemRecentClosed(q.ctx(), db.ProblemRecentClosedParams{Cause: d.cause(project), Since: tsOf(&admitted.At)})
	if err == nil {
		return "", nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	d.Branch, d.Number, d.Head, d.Mediator, d.Observation = b.Branch, b.Number, b.HeadSha, b.HostId, msg
	code, err := recordMergePermissionProblem(q, project, source, d)
	if err != nil {
		return "", err
	}
	entry, err := mergeEntry(q, project, "", b)
	if err != nil {
		return "", err
	}
	return code, audit(q, binding, "merge_refused", nil, code, entry)
}

// mergeEntry: what History says of an admitted or refused merge: the change, and its task where a receipt or the source
// names one.
func mergeEntry(q *Request, project, sourceTask string, b *contract.PublishingHostRecord) (auditExtra, error) {
	number := strconv.FormatInt(b.Number, 10)
	task, err := q.db().PublishedChangeTask(q.ctx(), db.PublishedChangeTaskParams{ProjectID: project, Target: "publishing:" + b.Repo, Number: number, Branch: b.Branch})
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return auditExtra{ProjectID: &project, TaskID: firstString(task, sourceTask), Change: b.Repo + "#" + number}, err
}

func mergeReceiptBinding(project, command string, b *contract.PublishingHostRecord) string {
	return "publishing-merge:" + frameHash([]any{project, command, deref(b.RequestId), b.Provider, b.Host,
		strings.ToLower(b.Repo), deref(b.BaseBranch), b.Branch, b.Number, b.HeadSha})
}

func mergeChangeScope(b *contract.PublishingHostRecord) string {
	return frameHash([]any{b.Provider, b.Host, strings.ToLower(b.Repo), deref(b.BaseBranch), b.Branch, b.Number, b.HeadSha})
}

func recordMergeAdmission(q *Request, b *contract.PublishingHostRecord, command, task, queuePolicy string, vetoSeq int64) error {
	project := deref(b.ProjectId)
	// The host route holds GLOBAL until both records commit.
	if err := audit(q, mergeRequestBinding(project, b), "merge_admitted", nil, nil, auditExtra{ProjectID: &project}); err != nil {
		return err
	}
	entry, err := mergeEntry(q, project, task, b)
	if err != nil {
		return err
	}
	admission := struct {
		ChangeScope      string `json:"changeScope"`
		MergeQueuePolicy string `json:"mergeQueuePolicy,omitempty"`
		OperatorVetoSeq  int64  `json:"operatorVetoSeq,omitempty"`
	}{mergeChangeScope(b), queuePolicy, vetoSeq}
	return audit(q, mergeReceiptBinding(project, command, b), "merge_admitted", nil, admission, entry)
}

func mergeRequestBinding(project string, b *contract.PublishingHostRecord) string {
	return "publishing-merge-request:" + frameHash([]any{project, deref(b.RequestId), b.Provider, b.Host,
		strings.ToLower(b.Repo), deref(b.BaseBranch), b.Branch, b.Number, b.HeadSha})
}

func legacyMergeAlreadyAdmitted(q *Request, project, command string, b *contract.PublishingHostRecord, stable, binding string) (bool, error) {
	database := q.db()
	seen, err := database.AuditAnyMergeAdmission(q.ctx(), db.AuditAnyMergeAdmissionParams{ProjectID: project, Targets: []string{stable, binding}})
	if err != nil || seen {
		return seen, err
	}
	// Older audit rows have only an opaque command-scoped hash. The historical
	// command may be a publishing job or a native execution on this session branch.
	branch := b.Branch[strings.LastIndexByte(b.Branch, '/')+1:]
	sessions := []string{branch}
	if i := len(branch) - 65; i > 0 && branch[i] == '-' {
		sessions = append(sessions, branch[:i]) // keyed workspace: session + "-" + 64 hex digits
	}
	// Only this historical candidate lookup needs to see retained tombstones.
	if err := showDeleted(q); err != nil {
		return false, err
	}
	commands, err := database.LegacyMergeAdmissionCommandIDs(q.ctx(), db.LegacyMergeAdmissionCommandIDsParams{
		ProjectID: project, RequestID: deref(b.RequestId), SessionIds: sessions, CurrentID: command,
	})
	if err = errors.Join(err, database.TxShowDeleted(q.ctx(), "off")); err != nil || len(commands) == 0 {
		return false, err
	}
	targets := make([]string, 0, len(commands))
	for _, id := range commands {
		targets = append(targets, mergeReceiptBinding(project, id, b))
	}
	return database.AuditAnyMergeAdmission(q.ctx(), db.AuditAnyMergeAdmissionParams{ProjectID: project, Targets: targets})
}

// mergeReceiptAdmitted: Fleet recorded the admission of the merge that this receipt reports. It is evidence, not a right.
func mergeReceiptAdmitted(q *Request, b *contract.PublishingHostRecord, c agentCommand) (bool, error) {
	if projectpublisher.Required(contract.RepoRef{Provider: b.Provider, Host: b.Host, Slug: b.Repo}) {
		return true, nil
	}
	confirmed, err := q.db().AuditMergeAdmission(q.ctx(), db.AuditMergeAdmissionParams{
		Target: mergeReceiptBinding(deref(b.ProjectId), c.ID, b), ProjectID: deref(b.ProjectId),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && confirmed.Field == "merge_admitted", err
}

// releaseMergeAdmission ends the admission of a merge request that the forge definitely refused, so the same request may
// ask again. An unknown outcome keeps its admission: the change may be merged or set to merge.
func releaseMergeAdmission(q *Request, b *contract.PublishingHostRecord, c agentCommand) error {
	admitted, err := mergeReceiptAdmitted(q, b, c)
	if err != nil || !admitted {
		return err
	}
	project := deref(b.ProjectId)
	entry, err := mergeEntry(q, project, "", b)
	if err != nil {
		return err
	}
	for _, target := range []string{mergeRequestBinding(project, b), mergeReceiptBinding(project, c.ID, b)} {
		if err := audit(q, target, "merge_refused", nil, "", entry); err != nil {
			return err
		}
	}
	return nil
}

func requireMergePermissionRepair(q *Request, p db.Problem) error {
	var data publishingBlockerData
	if err := json.Unmarshal(p.Data, &data); err != nil {
		return err
	}
	d := data.Delivery
	if !d.mergePermission() {
		return nil
	}
	project := deref(p.ProjectID)
	settings, _, err := loadPublishingSettings(q, project)
	if err != nil {
		return err
	}
	observed, err := projectMergeReadiness(q, project)
	if err != nil {
		return err
	}
	for _, repo := range settings.Repos {
		ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
		if ok && ref.Host == d.Host && ref.Provider == d.Provider && strings.EqualFold(ref.Slug, d.Repo) &&
			firstString(repo.DefaultBranch, "main") == d.Base {
			target := contract.ForgeMergeTarget(repo.Remote, d.Base)
			readback := observed[d.Mediator][target]
			if readback.Status == contract.CheckStatusOk && readback.at.After(p.SeenAt) {
				return nil
			}
		}
	}
	return fail(409, "Run project readiness and verify merge permission on "+d.Mediator+" before resolving "+problemCode(p.Seq))
}

func projectMergePermissionProblems(q *Request, project string) (map[string]string, error) {
	rows, err := q.db().OpenDeliveryProblems(q.ctx(), db.OpenDeliveryProblemsParams{ProjectID: &project})
	if err != nil {
		return nil, err
	}
	problems := make(map[string]string)
	for _, row := range rows {
		var stored publishingBlockerData
		if err := json.Unmarshal(row.Data, &stored); err != nil {
			return nil, err
		}
		if stored.Delivery.mergePermission() {
			problems[row.Cause] = problemCode(row.Seq)
		}
	}
	return problems, nil
}

func mergePermissionBlock(problems map[string]string, project string, settings runSettings, host string) string {
	repo := forgeSelectedRepo(settings, host)
	if repo == nil {
		return ""
	}
	ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
	if !ok {
		return ""
	}
	base := firstString(repo.DefaultBranch, "main")
	return problems[mergePermissionTarget(ref, base).cause(project)]
}

func executionMergePermissionBlock(q *Request, e *agentExecution) (string, error) {
	if e == nil || e.ProjectID == "" {
		return "", nil
	}
	if code, _ := jsonText(e.rest["mergePermissionProblem"]); code != "" {
		p, err := problemFind(q, code, "")
		if errors.Is(err, errNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if p.State == "open" && deref(p.ProjectID) == e.ProjectID {
			return code, nil
		}
		return "", nil
	}
	if !strings.HasPrefix(e.Problem, "preparation failed: "+contract.ForgePermissionDenied+":") {
		return "", nil
	}
	settings, _, err := forgeProjectSettings(q, *e, e.ProjectID)
	if err != nil {
		return "", err
	}
	observed, err := projectMergeReadiness(q, e.ProjectID)
	if err != nil {
		return "", err
	}
	if mergeReadinessBlock(observed, settings, deref(e.HostID)) != "" {
		return "project readiness", nil
	}
	return "", nil
}

type observedForgeCheck struct {
	contract.ReadinessCheck
	at time.Time
}

func projectMergeReadiness(q *Request, project string) (map[string]map[string]observedForgeCheck, error) {
	rows, err := q.db().ProjectForgeReadiness(q.ctx(), project)
	if err != nil {
		return nil, err
	}
	observed := make(map[string]map[string]observedForgeCheck)
	for _, row := range rows {
		var check contract.ReadinessCheck
		if json.Unmarshal(row.Data, &check) != nil || row.HostID == nil {
			continue
		}
		if observed[*row.HostID] == nil {
			observed[*row.HostID] = make(map[string]observedForgeCheck)
		}
		observed[*row.HostID][check.Target] = observedForgeCheck{ReadinessCheck: check, at: time.UnixMilli(row.RequestedAtMs)}
	}
	return observed, nil
}

type forgeMergeProbe struct {
	repo   projectRepo
	host   string
	target string
}

func mergeReadinessRoute(settings runSettings, host string) *forgeMergeProbe {
	repo := forgeSelectedRepo(settings, host)
	if repo == nil {
		return nil
	}
	ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
	if !ok {
		return nil
	}
	if projectpublisher.Required(ref) {
		host = projectpublisher.Executor
	}
	return &forgeMergeProbe{repo: *repo, host: host,
		target: contract.ForgeMergeTarget(repo.Remote, firstString(repo.DefaultBranch, "main"))}
}

func mergeReadinessBlock(observed map[string]map[string]observedForgeCheck, settings runSettings, host string) string {
	probe := mergeReadinessRoute(settings, host)
	if probe == nil {
		return ""
	}
	c := observed[probe.host][probe.target]
	if c.Status == contract.CheckStatusFailed && strings.HasPrefix(deref(c.Reason), contract.ForgePermissionDenied+": ") {
		return deref(c.Reason)
	}
	return ""
}

func ensureForgeMergeProbe(q *Request, project string, probe forgeMergeProbe) (bool, error) {
	status, err := q.db().ProjectMergeProbe(q.ctx(), db.ProjectMergeProbeParams{
		ProjectID: project, HostID: probe.host, Target: probe.target,
	})
	if err == nil {
		// Older or unavailable hosts may finish without a recorded check. That
		// transport outcome remains unknown; the executor also checks at launch.
		return status == "pending" || status == "accepted" || status == "started", nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	id := newID()
	e := agentExecution{ID: id, ExecutionID: id, HostID: &probe.host, State: "preparing",
		CreatedAt: nowMs(), Actor: "program-worker", ProjectID: project}
	if err := executionStart(q, fleetFor(q, fleetHostJob), &e); err != nil {
		return false, err
	}
	type probeProject struct {
		Repos     []projectRepo             `json:"repos"`
		Execution contract.ProjectExecution `json:"execution"`
	}
	payload := struct {
		ProjectID string       `json:"projectId"`
		Target    string       `json:"forgeMergeProbe"`
		Project   probeProject `json:"project"`
	}{
		ProjectID: project,
		Target:    probe.target,
		Project:   probeProject{Repos: []projectRepo{probe.repo}, Execution: contract.ProjectExecution{Forge: ptr(true)}},
	}
	if err := commandPut(q, &agentCommand{ID: newID(), ExecutionID: id, HostID: probe.host, ProjectID: project,
		Kind: "readiness", Status: "pending", Payload: jsonBytes(payload)}); err != nil {
		return false, err
	}
	if q.app != nil {
		afterCommit(q, func() { q.app.wakeHost(probe.host) })
	}
	return true, nil
}
