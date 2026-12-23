// Publishing blockers are Problems. Reports carry classified evidence, never
// provider output or credentials. A duty bot can ask for a scoped owner decision.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const publishingBlockerSource = "publishing-blocker"

type deliveryBlocker struct {
	Provider    string `json:"provider,omitempty"`
	Host        string `json:"host,omitempty"`
	Repo        string `json:"repo,omitempty"`
	Branch      string `json:"branch"`
	Base        string `json:"baseBranch,omitempty"`
	Number      int64  `json:"number,omitempty"`
	Head        string `json:"headSha,omitempty"`
	Run         int64  `json:"runId,omitempty"`
	Attempt     int64  `json:"attempt,omitempty"`
	Job         int64  `json:"jobId,omitempty"`
	Task        string `json:"taskId"`
	Session     string `json:"sessionId"`
	Execution   string `json:"executionId"`
	Mediator    string `json:"mediatorHostId,omitempty"`
	Operation   string `json:"operation"`
	Reason      string `json:"reason"`
	Recovery    string `json:"recoveryId,omitempty"`
	Observation string `json:"observation,omitempty"`
}

type publishingBlockerData struct {
	Delivery deliveryBlocker `json:"delivery"`
	NextStep string          `json:"nextStep,omitempty"`
	Links    []string        `json:"links,omitempty"`
}

func init() {
	op("publishing_report_blocker", publishingReportBlocker)
}

func publishingReportBlocker(q *Request, r *contract.PublishingReportBlockerRequest) (contract.ProblemGetReply, error) {
	var out contract.ProblemGetReply
	project, execution := deref(r.ProjectId), deref(r.SourceExecutionId)
	if execution == "" || q.agent != "execution:"+execution {
		return out, fail(403, "A blocker report must come from its source execution")
	}
	if project == "" || !mayAccessProjectID(q.person, project) {
		return out, errNotFound
	}
	e, err := getExecution(q, execution)
	if err != nil {
		return out, err
	}
	if e.ProjectID != project || e.SessionID == "" || e.State != "running" || e.unconfirmed() ||
		isTrue(e.StopRequested) || isTrue(e.TaskStopRequested) {
		return out, fail(409, "Delivery blocker requires an active source execution")
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return out, err
	}
	tid := firstString(e.DeliveryID, e.TaskID, s.DeliveryID, s.TaskID)
	if tid == "" || s.ProjectID != project || s.Access == "read" || s.Branch != nil && !*s.Branch ||
		s.ArchivedAt != nil || s.DirectorAccessRevokedAt != nil {
		return out, fail(403, "Delivery blocker requires a task and a bound worktree")
	}
	task, err := taskLoad(q, tid)
	if err != nil {
		return out, err
	}
	if deref(task.ProjectID) != project || !deliveryTaskActive(task.State) {
		return out, fail(409, "Delivery blocker requires an active task in the project")
	}
	settings, prefix, err := forgeProjectSettings(q, e, project)
	if err != nil {
		return out, err
	}
	ref, bound := forgeSelectedRepoRef(settings, deref(e.HostID))
	d := deliveryBlocker{
		Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, Branch: prefix + "/" + s.ID,
		Number: valueOr(r.Number), Head: deref(r.ExpectedHeadSha), Run: valueOr(r.RunId),
		Attempt: valueOr(r.Attempt), Job: valueOr(r.JobId), Task: tid, Session: s.ID, Execution: e.ID,
		Mediator: deref(e.HostID), Operation: string(r.Operation), Reason: string(r.Reason),
	}
	if (d.Head != "" && !contract.ValidPublishingSHA(d.Head)) ||
		(d.Number > 0 && (!bound || d.Head == "")) ||
		(d.Run > 0 && (d.Number == 0 || (ref.Provider == "github" && d.Attempt == 0))) ||
		(d.Attempt > 0 && (d.Run == 0 || ref.Provider != "github")) ||
		(d.Job > 0 && (!bound || d.Head == "")) {
		return out, fail(400, "Expected exact head for delivery evidence and an observed attempt for a GitHub run")
	}
	if err := validateReportedDelivery(q, project, d, time.Time{}); err != nil {
		return out, err
	}
	p, err := unscoped(q, func() (db.Problem, error) {
		return raiseDeliveryBlocker(q, project, deref(task.Code), d)
	})
	if err != nil {
		return out, err
	}
	return contract.ProblemGetReply{Problem: problemOut(q, p)}, nil
}

func deliveryTaskActive(state db.TaskState) bool {
	return state == db.TaskStateInProgress || state == db.TaskStateWaiting
}

func (d deliveryBlocker) changeLabel() string {
	if d.Number <= 0 {
		return d.Repo
	}
	if d.Provider == "gitlab" {
		return fmt.Sprintf("%s MR !%d", d.Repo, d.Number)
	}
	return fmt.Sprintf("%s PR #%d", d.Repo, d.Number)
}

func (d deliveryBlocker) changeURL() string {
	if d.Number <= 0 {
		return ""
	}
	path := "pull"
	if d.Provider == "gitlab" {
		path = "-/merge_requests"
	}
	return fmt.Sprintf("https://%s/%s/%s/%d", d.Host, d.Repo, path, d.Number)
}

func (d deliveryBlocker) cause(project string) string {
	if d.mergePermission() {
		return "problem:publishing-merge-permission:" + frameHash([]string{project, d.Provider, d.Host, strings.ToLower(d.Repo), d.Base})
	}
	return "problem:publishing-blocker:" + sha256Text(fmt.Sprintf("%s|%s|%s|%s|%d|%s|%d|%d|%s|%s",
		project, d.Host, strings.ToLower(d.Repo), d.Branch, d.Number, d.Head, d.Run, d.Attempt, d.Operation, d.Reason))
}

func raiseDeliveryBlocker(q *Request, project, taskCode string, d deliveryBlocker) (db.Problem, error) {
	label := strings.ReplaceAll(d.Operation, "_", " ") + ": " + strings.ReplaceAll(d.Reason, "_", " ")
	if d.mergePermission() {
		label = "Forge merge permission denied for " + d.Repo + " @ " + d.Base
	}
	if change := d.changeLabel(); change != "" && !d.mergePermission() {
		label += " on " + change
	}
	if taskCode != "" {
		label += " (" + taskCode + ")"
	}
	data := publishingBlockerData{Delivery: d}
	if d.isFleetRelease() {
		workflow := "https://github.com/" + githubPublicRepo + "/actions/workflows/release.yml"
		if d.Run > 0 && d.Attempt > 0 {
			workflow = fmt.Sprintf("https://github.com/%s/actions/runs/%d/attempts/%d", githubPublicRepo, d.Run, d.Attempt)
		}
		data.Links = []string{workflow}
		data.NextStep = "Inspect the failed native release attempt. If publication may have started, verify the tag, release and assets before retrying."
	}
	id, err := problemRaiseID(q, publishingBlockerSource, Problem{
		Cause: d.cause(project), Text: label, ProjectID: project, RefreshText: true,
		Data: data, PreserveDataKey: ptr(publishingTechnicalBlockersKey),
	})
	if err != nil {
		return db.Problem{}, err
	}
	return q.db().ProblemGet(q.ctx(), id)
}

// A report can precede the next provider snapshot. Reject a known different
// branch at intake, but let the duty bot see a blocker on a just-pushed head.
func validateReportedDelivery(q *Request, project string, d deliveryBlocker, reportedAt time.Time) error {
	snap, err := savedDeliverySnapshot(q)
	if err != nil {
		return err
	}
	if repo, ok := snap.Repos[d.repositoryKey()]; ok &&
		slices.Contains(repo.Projects, project) {
		if change, ok := repo.CI.Changes[d.Number]; ok && change.Branch != "" && change.Branch != d.Branch {
			return fail(409, "The reported delivery belongs to another branch")
		}
		if !reportedAt.IsZero() && !repo.CI.formedAt().Before(reportedAt) && repo.CI.conflicts(d) {
			return fail(409, "The reported delivery head or run is stale")
		}
	}
	return nil
}

// A scoped answer is useful evidence for the bot. It cannot alter grants or run
// provider operations. The existing publishing operations still fence every write.
type deliveryAuthorityQuestion struct {
	ProblemID string                             `json:"problemId"`
	Problem   string                             `json:"problem"`
	Decision  contract.DeliveryAuthorityDecision `json:"deliveryAuthority"`
	Policy    string                             `json:"deliveryPolicy"`
	Target    deliveryBlocker                    `json:"deliveryTarget"`
	// Reopened is the blocker's reopen count when the card was asked; a close and reopen spends its answer.
	Reopened int32 `json:"problemReopened,omitempty"`
}

func deliveryAuthorityOf(raw []byte) (deliveryAuthorityQuestion, bool) {
	var d deliveryAuthorityQuestion
	err := json.Unmarshal(raw, &d)
	return d, err == nil && d.Policy != "" && d.ProblemID != ""
}

func deliveryPolicy(q *Request, project, ownerBot string, d deliveryBlocker) (string, error) {
	s, prefix, err := loadPublishingSettings(q, project)
	if err != nil {
		return "", err
	}
	var connection *apiConnection
	var name string
	var ready bool
	owner, _, _ := strings.Cut(d.Repo, "/")
	switch d.Provider {
	case "github":
		name, connection, ready, err = githubConnectionOf(q, owner)
	case "gitlab":
		var configured string
		for _, repo := range s.Repos {
			if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok && ref.Slug == d.Repo && ref.Host == d.Host {
				configured = repo.Connection
				break
			}
		}
		name, connection, ready, err = gitlabConnectionOf(q, d.Host, owner, configured)
	}
	if err != nil {
		return "", err
	}
	source, err := sessionMaybe(q, d.Session)
	if err != nil {
		return "", err
	}
	bot, err := readBot(q, ownerBot)
	if err != nil {
		return "", err
	}
	version := func(email string) string {
		if p := q.peopleSnapshot().person(email); p != nil {
			return grantsVersion(p)
		}
		return ""
	}
	sourceGrant := ""
	if source != nil {
		sourceGrant = version(source.DirectedBy)
	}
	grant, _ := connGrantOf(connection)
	var tools []string
	if connection != nil {
		tools = connection.Tools
	}
	hostGrant, err := deliveryMediatorGrant(q, d, project)
	if err != nil {
		return "", err
	}
	return sha256Text(string(jsonBytes(s.Repos)) + string(jsonBytes(s.Environments)) +
		string(jsonBytes(s.Execution)) + string(jsonBytes(s.Integration)) + prefix +
		string(jsonBytes([]any{name, ready, grant.Access, grant.Holder, tools, sourceGrant, version(bot.Director), hostGrant}))), nil
}

func deliveryMediatorGrant(q *Request, d deliveryBlocker, project string) (string, error) {
	if d.Mediator == "" {
		return "", nil
	}
	h, err := q.db().HostObservationOf(q.ctx(), d.Mediator)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var payload hostPollObservationPayload
	if err := json.Unmarshal(h.Payload, &payload); err != nil {
		return "", err
	}
	ref := contract.RepoRef{Provider: d.Provider, Host: d.Host, Slug: d.Repo}
	appReady := false
	if project == "fleet" && projectpublisher.Required(ref) && d.Mediator != projectpublisher.Executor {
		hosts, err := publishingOnlineHosts(q)
		if err != nil {
			return "", err
		}
		appReady = publishingAppHostReady(q, hosts)
	}
	return fmt.Sprintf("%t/%t/%t", hostHolderAllowsProject(q, deref(h.Holder), project),
		publishingHostHasRoute(valueOr(payload.Capabilities), ref, d.Mediator, appReady),
		slices.Contains(valueOr(payload.Capabilities), string(contract.CapabilityPublishingCiRerunV1))), nil
}

func deliveryAuthorityCurrent(q *Request, p db.Problem, data deliveryAuthorityQuestion) (bool, error) {
	if p.State != "open" || p.OwnerBotID == nil {
		return false, nil
	}
	policy, err := deliveryPolicy(q, deref(p.ProjectID), deref(p.OwnerBotID), data.Target)
	if errors.Is(err, errNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if policy != data.Policy {
		return false, nil
	}
	if data.Target.mergePermission() {
		return true, nil
	}
	t, err := taskLoad(q, data.Target.Task)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return deref(t.ProjectID) == deref(p.ProjectID) && deliveryTaskActive(t.State), nil
}

func reconcileDeliveryAuthority(q *Request) error {
	ps, err := q.db().OpenDeliveryEscalations(q.ctx())
	if err != nil {
		return err
	}
	for _, p := range ps {
		qu, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
		if err != nil {
			return err
		}
		data, ok := deliveryAuthorityOf(qu.Data)
		if !ok {
			continue
		}
		current, err := deliveryAuthorityCurrent(q, p, data)
		if err != nil {
			return err
		}
		if current {
			eligible, err := eligibleDeliveryAuthorityControls(q, p, qu, data, tgChoices(qu.Options))
			if err != nil {
				return err
			}
			if len(eligible) == 0 {
				if err := recoveryCardFault(q, p, qu.ID); err != nil {
					return err
				}
				continue
			}
		}
		if !current {
			if err := withdrawDeliveryAuthority(q, p, data, "Delivery authority or task changed", true); err != nil {
				return err
			}
		}
	}
	return nil
}

func withdrawDeliveryAuthority(q *Request, p db.Problem, data deliveryAuthorityQuestion, reason string, keepOpen bool) error {
	if p.QuestionID == nil {
		return nil
	}
	if _, err := questionTransition(q, *p.QuestionID, questionEvent{To: "withdrawn",
		Withdrawal: jsonBytes(struct {
			Reason string `json:"reason"`
			At     int64  `json:"at"`
		}{reason, nowMs()})}); err != nil {
		return err
	}
	if keepOpen {
		if err := problemAnswerAfter(q, *p.QuestionID, jsonBytes(data), true, ""); err != nil {
			return err
		}
	}
	if data.Target.Task != "" {
		if _, err := settleTask(q, data.Target.Task, ""); err != nil && !errors.Is(err, errNotFound) {
			return err
		}
	}
	return nil
}

func closeDeliveryBlocker(q *Request, p db.Problem, closeReason, reason string) error {
	if err := requireMergePermissionRepair(q, p); err != nil {
		return err
	}
	if p.QuestionID != nil {
		qu, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if data, ok := deliveryAuthorityOf(qu.Data); ok {
			if err := withdrawDeliveryAuthority(q, p, data, reason, false); err != nil {
				return err
			}
		}
	}
	return problemsCloseIDs(q, []string{p.ID}, closeReason)
}

func askDeliveryAuthority(q *Request, p db.Problem, r *contract.ProblemEscalateRequest, session, bot string) (contract.ProblemEscalateReply, error) {
	if bot == "" { // the choices are applied in the owner bot's conversation
		return contract.ProblemEscalateReply{}, fail(409, "Only a run of the Problem's owner bot asks for a delivery decision, because the answer works in its conversation")
	}
	var d publishingBlockerData
	if err := json.Unmarshal(p.Data, &d); err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	target, decision := d.Delivery, r.DeliveryAuthority
	if decision == nil || !deliveryAuthorityKind(r.Kind, decision.Authority) || len(r.Options) != 0 {
		return contract.ProblemEscalateReply{}, fail(400, "A delivery problem requires structured owner authority. Keep diagnostics and routine retries with Problems duty")
	}
	if !target.mergePermission() && !contract.ValidPublishingSHA(target.Head) && (target.Number > 0 || decision.Authority != "project_grant") {
		return contract.ProblemEscalateReply{}, fail(409, "An authority decision needs an exact delivery head")
	}
	title := strings.TrimSpace(r.Text)
	authority, choices, consequences, err := deliveryAuthorityCopy(title, *decision)
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	project := deref(p.ProjectID)
	if !target.mergePermission() {
		if err := validateReportedDelivery(q, project, target, p.SeenAt); err != nil {
			return contract.ProblemEscalateReply{}, err
		}
	}
	rows, err := q.db().OpenDeliveryProblems(q.ctx(), db.OpenDeliveryProblemsParams{Host: optStr(target.Host), Repo: optStr(target.Repo), ProjectID: &project})
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	for _, other := range rows {
		if other.ID == p.ID || other.QuestionID == nil {
			continue
		}
		var otherData publishingBlockerData
		if err := json.Unmarshal(other.Data, &otherData); err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		t := otherData.Delivery
		if t.Branch != target.Branch || t.Head != target.Head || t.Number != target.Number {
			continue
		}
		open, err := q.db().ProblemQuestionOpen(q.ctx(), *other.QuestionID)
		if err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		if open {
			return contract.ProblemEscalateReply{}, escalationConflict(*other.QuestionID, "This delivery already has an open authority decision")
		}
	}
	if target.Operation == "record_code_review" && target.Task != "" {
		// An answered grant for this exact-head review is a recorded owner decision: its admission
		// blocker stays with Problems duty instead of a second card for the same decision.
		decided, err := q.db().TaskStallExternalDecisions(q.ctx(), db.TaskStallExternalDecisionsParams{TaskID: target.Task, ProjectID: project})
		if err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		for _, row := range decided {
			prior, ok := deliveryAuthorityOf(row.Data)
			t := prior.Target
			if !ok || t.Task != target.Task || t.Provider != target.Provider || !strings.EqualFold(t.Host, target.Host) || !strings.EqualFold(t.Repo, target.Repo) || t.Number != target.Number || t.Branch != target.Branch || t.Head != target.Head {
				continue
			}
			held, err := heldReviewGrant(q, project, prior, row)
			if err != nil {
				return contract.ProblemEscalateReply{}, err
			}
			if held {
				return contract.ProblemEscalateReply{}, escalationConflict(row.ID, "The owner already granted this exact-head review; its admission blocker stays with Problems duty")
			}
		}
	}
	policy, err := deliveryPolicy(q, project, bot, target)
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	code := problemCode(p.Seq)
	data := deliveryAuthorityQuestion{ProblemID: p.ID, Problem: code, Decision: *decision, Policy: policy, Target: target, Reopened: p.Reopened}
	taskID, subject := "", target.Repo+" @ "+target.Base
	if target.Task != "" {
		task, err := taskLoad(q, target.Task)
		if err != nil && (!target.mergePermission() || !errors.Is(err, errNotFound)) {
			return contract.ProblemEscalateReply{}, err
		}
		if err == nil && deref(task.ProjectID) == project && deliveryTaskActive(task.State) {
			taskID, subject = task.ID, firstString(deref(task.Code), task.Title)
		}
	}
	if taskID == "" && !target.mergePermission() {
		return contract.ProblemEscalateReply{}, fail(409, "The delivery task is no longer active")
	}
	eligible, err := eligibleDeliveryAuthorityControls(q, p, db.Question{SessionID: optStr(session)}, data, choices)
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	if len(eligible) == 0 {
		return contract.ProblemEscalateReply{Problem: problemOut(q, p)}, recoveryCardFault(q, p, "")
	}
	if len(eligible) != len(choices) {
		decisionCopy := *decision
		decisionCopy.Choices = slices.DeleteFunc(slices.Clone(decision.Choices), func(choice contract.DeliveryAuthorityChoice) bool {
			return !slices.Contains(eligible, choice.Label)
		})
		if !slices.Contains(eligible, decisionCopy.Recommendation) {
			decisionCopy.Recommendation = eligible[0]
		}
		data.Decision = decisionCopy
		choices = eligible
		var lines []string
		for _, label := range choices {
			for _, choice := range decisionCopy.Choices {
				if choice.Label == label {
					lines = append(lines, choice.Label+" — "+choice.Consequence)
				}
			}
		}
		consequences = strings.Join(lines, "\n")
	}
	botName, err := q.db().ProblemOwnerName(q.ctx(), bot)
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	text := fmt.Sprintf("%s\n\n%s · %s · %s → Fleet owner\n%s\nCheck: %s\n%s\nAttempts: %s\nStill unknown: %s\nWaiting: %s\n\n%s\nRecommended: %s",
		title, subject, code, botName, target.changeLabel(), decision.Check, decision.Diagnosis, decision.Attempts, decision.Uncertainty,
		decision.Waiting, consequences, data.Decision.Recommendation)
	text += "\nAuthority: " + authority
	if link := target.changeURL(); link != "" {
		text += "\n" + link
	}
	by := actor(q, "fleet")
	ask := questionAsk{
		Kind: "operator_decision", Text: text, Options: jsonBytes(deliveryAuthorityOptions{Choices: choices, DeliveryAuthority: true}),
		AskedBy: &by, ProjectID: project, TaskID: taskID, SessionID: optStr(session), Data: jsonBytes(data),
		DirectToOwner: true,
	}
	if target.mergePermission() {
		return createProblemDecision(q, p, ask, "")
	}
	return askProblemDecision(q, p, ask, "")
}

// The first choice is primary on every surface. Keep the recommendation and each
// consequence in the question body as Telegram and web use that same record.
type deliveryAuthorityOptions struct {
	Choices           []string `json:"choices"`
	DeliveryAuthority bool     `json:"deliveryAuthority"`
}

func deliveryAuthorityCopy(title string, d contract.DeliveryAuthorityDecision) (authority string, labels []string, consequences string, err error) {
	switch d.Authority {
	case "project_grant":
		authority = "Change a project grant"
	case "project_policy":
		authority = "Change a project delivery policy"
	case "external_authority":
		authority = "Act with authority held outside Fleet"
	case "product_decision":
		authority = "Choose the delivery outcome"
	default:
		return "", nil, "", fail(400, "Choose the owner authority needed")
	}
	for _, field := range []string{title, d.Check, d.Diagnosis, d.Attempts, d.Uncertainty, d.Waiting} {
		if !deliveryDecisionLine(field, 240) {
			return "", nil, "", fail(400, "Supply one concise line for each part of the authority decision, using entity codes")
		}
	}
	if len(d.Choices) < 2 || len(d.Choices) > 4 {
		return "", nil, "", fail(400, "Supply two to four choices and their consequences")
	}
	var lines []string
	marked := ""
	for _, c := range d.Choices {
		if !deliveryDecisionLine(c.Label, 30) || !deliveryDecisionLine(c.Consequence, 200) || slices.Contains(labels, c.Label) {
			return "", nil, "", fail(400, "Supply distinct choice labels and one consequence per choice, using entity codes")
		}
		line := c.Label + " — " + c.Consequence
		if choiceGrants(c) {
			if d.Authority != "project_grant" && d.Authority != "project_policy" {
				return "", nil, "", fail(400, "Only a project grant or policy decision can mark a granting choice")
			}
			if marked != "" {
				return "", nil, "", fail(400, "Mark at most one granting choice")
			}
			marked = c.Label
			line += " " + grantingChoiceNote
		}
		labels = append(labels, c.Label)
		lines = append(lines, line)
	}
	recommended := slices.Index(labels, d.Recommendation)
	if recommended < 0 {
		return "", nil, "", fail(400, "Recommend one of the listed choices")
	}
	if marked != "" && marked != d.Recommendation {
		return "", nil, "", fail(400, "Mark only the recommended choice as the granting choice")
	}
	if recommended > 0 {
		label, line := labels[recommended], lines[recommended]
		copy(labels[1:], labels[:recommended])
		copy(lines[1:], lines[:recommended])
		labels[0], lines[0] = label, line
	}
	return authority, labels, strings.Join(lines, "\n"), nil
}

// Keep the decision record intact while projecting the consequences and recommendation
// that are still relevant to the available controls.
func deliveryAuthorityWebCopy(text string, decision contract.DeliveryAuthorityDecision, choices []string) string {
	omit := make(map[string]bool)
	for _, choice := range decision.Choices {
		if !slices.Contains(choices, choice.Label) {
			omit[choice.Label+" — "+choice.Consequence] = true
		}
	}
	if !slices.Contains(choices, decision.Recommendation) {
		omit["Recommended: "+decision.Recommendation] = true
	}
	lines := slices.DeleteFunc(strings.Split(text, "\n"), func(line string) bool {
		return omit[line]
	})
	return strings.Join(lines, "\n")
}

func deliveryAuthorityKind(kind contract.ProblemEscalationKind, scope contract.DeliveryAuthorityKind) bool {
	switch scope {
	case "project_grant", "project_policy":
		return kind == "authority"
	case "external_authority":
		return kind == "authority" || kind == "only-you"
	case "product_decision":
		return kind == "product"
	default:
		return false
	}
}

var deliveryMachineID = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{40}|[0-9a-f]{64}|[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})\b`)

func deliveryDecisionLine(s string, size int) bool {
	return s == strings.TrimSpace(s) && s != "" && len([]rune(s)) <= size &&
		!strings.ContainsAny(s, "\r\n\t") && !deliveryMachineID.MatchString(s)
}

func checkDeliveryAuthorityAnswer(q *Request, row db.Question, d deliveryAuthorityQuestion) error {
	// The duty bot may belong to a different project. Check the stored target without widening the answerer's grant.
	_, err := unscoped(q, func() (struct{}, error) {
		return struct{}{}, checkDeliveryAuthorityTarget(q, row, d)
	})
	return err
}

func checkDeliveryAuthorityTarget(q *Request, row db.Question, d deliveryAuthorityQuestion) error {
	p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
	if err != nil {
		return err
	}
	current, err := deliveryAuthorityCurrent(q, p, d)
	if err != nil {
		return err
	}
	if !current || deref(p.QuestionID) != row.ID || deref(p.ProjectID) != deref(row.ProjectID) {
		return fail(409, "This delivery authority decision is stale")
	}
	if d.Target.mergePermission() {
		return nil
	}
	return validateReportedDelivery(q, deref(p.ProjectID), d.Target, p.SeenAt)
}

func deliveryAuthoritySession(q *Request, p db.Problem, asked db.Question) (string, error) {
	sid := deref(asked.SessionID)
	if sid == "" {
		return "", fail(409, "The duty conversation is unavailable")
	}
	s, err := sessionMaybe(q, sid)
	if err != nil {
		return "", err
	}
	if s == nil {
		return "", fail(409, "The duty conversation is unavailable")
	}
	if s.BotID == "" || s.BotID != deref(p.OwnerBotID) || s.ArchivedAt != nil || s.DirectorAccessRevokedAt != nil {
		return "", fail(409, "The duty conversation can no longer continue this decision")
	}
	person := q.peopleSnapshot().person(s.DirectedBy)
	if person == nil || !mayAccessProjectID(person, deref(p.ProjectID)) {
		return "", fail(409, "The duty bot lost access to this delivery project")
	}
	return sid, nil
}

func projectedDeliveryAuthorityControls(q *Request, row db.Question, d deliveryAuthorityQuestion) ([]string, error) {
	return unscoped(q, func() ([]string, error) {
		p, err := q.db().ProblemGet(q.ctx(), d.ProblemID)
		if err != nil {
			return nil, err
		}
		return eligibleDeliveryAuthorityControls(q, p, row, d, tgChoices(row.Options))
	})
}

func checkDeliveryAuthorityControl(q *Request, p db.Problem, row db.Question, d deliveryAuthorityQuestion, answer string) error {
	if answer == rerunCIAnswer {
		_, err := checkOwnerCIRerun(q, p, d.Target, row.ID)
		return err
	}
	_, err := deliveryAuthoritySession(q, p, row)
	return err
}

func eligibleDeliveryAuthorityControls(q *Request, p db.Problem, row db.Question, d deliveryAuthorityQuestion, choices []string) ([]string, error) {
	return checkedRecoveryControls(choices, func(answer string) error {
		return checkDeliveryAuthorityControl(q, p, row, d, answer)
	})
}

func continueDeliveryAuthority(q *Request, asked db.Question, data deliveryAuthorityQuestion, answer string) error {
	if answer == rerunCIAnswer {
		return applyOwnerCIRerun(q, asked, data)
	}
	if err := acquireTxLock(q, "session:"+deref(asked.SessionID)); err != nil {
		return err
	}
	p, err := q.db().ProblemGet(q.ctx(), data.ProblemID)
	if err != nil {
		return err
	}
	if recoveryCancellation(answer) {
		eligible, err := eligibleDeliveryAuthorityControls(q, p, asked, data, tgChoices(asked.Options))
		if err != nil {
			return err
		}
		if !slices.Contains(eligible, answer) {
			return fail(409, "This delivery no longer has an eligible recovery route")
		}
	}
	sid, err := deliveryAuthoritySession(q, p, asked)
	if err != nil {
		return err
	}
	// Give the bot the exact recorded target privately. Any follow-up must read
	// current provider state and use the original, fenced publishing operation.
	body := fmt.Sprintf("Fleet delivery decision for %s:\n%s\n\nAnswer by %s: %s\n\nTarget evidence: %s\nRecheck the exact delivery and current grants before acting. This reply changes no grant and authorizes no action on a different head or run.",
		data.Problem, asked.Text, actor(q, "fleet"), answer, jsonBytes(data.Target))
	defer sendsPersonDecision(q)()
	if _, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &sid, RequestId: ptr("reply:" + asked.ID), Text: &body}, "wake", goesOnWith(deref(asked.ExecutionID), fleetDelivery).and(fleetFor(q, fleetDelivery))); err != nil {
		return err
	}
	wakeDispatchAfter(q)
	return q.db().ProblemsWoken(q.ctx(), []string{p.ID})
}

// grantingChoiceNote tells the owner, on the card, which answer approves the review.
const grantingChoiceNote = "(this answer approves the one exact-head review)"

// choiceGrants: the choice the asking bot marked as granting the exact-head review. Fleet accepts at most one
// such mark, only on the recommended choice, and shows it on the owner's card, so the owner sees which answer approves.
func choiceGrants(c contract.DeliveryAuthorityChoice) bool { return c.Grants != nil && *c.Grants }
