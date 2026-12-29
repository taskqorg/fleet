// Forge code-review verification (T-FLT-27): verifies project/host/actor grants and auditable stored review
// evidence referencing the exact 40-character commit SHA before recording an audit row and authorizing project-forge
// to post the GitHub `code-review` commit status.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

var (
	forgeSHAPattern      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	forgeArtifactPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func init() {
	hostRoute(contract.RouteForgeReview, forgeReviewRoute)
}

type forgeAuditEntry struct {
	ExecutionID       string `json:"executionId"`
	SessionID         string `json:"sessionId"`
	TaskID            string `json:"taskId,omitempty"`
	Provider          string `json:"provider,omitempty"`
	Host              string `json:"host,omitempty"`
	Repo              string `json:"repo"`
	Branch            string `json:"branch"`
	HeadSha           string `json:"headSha"`
	ArtifactID        string `json:"artifactId"`
	ArtifactSha256    string `json:"artifactSha256"`
	ReviewExecutionID string `json:"reviewExecutionId"`
	ReviewSessionID   string `json:"reviewSessionId"`
	ReviewHarness     string `json:"reviewHarness,omitempty"`
	SourceExecutionID string `json:"sourceExecutionId,omitempty"`
	RequestID         string `json:"requestId,omitempty"`
	GithubActor       string `json:"githubActor"`
	ProviderActor     string `json:"providerActor,omitempty"`
	Description       string `json:"description"`
	Independent       bool   `json:"independent"`
}

type forgeWorktreeSettings struct {
	Worktree *struct {
		BranchPrefix string `json:"branchPrefix"`
	} `json:"worktree"`
}

func validForgeRepoSlug(repo string) bool {
	return validForgeRepoSlugForProvider(repo, "")
}

func validForgeRepoSlugForProvider(repo, provider string) bool {
	parts := strings.Split(repo, "/")
	if provider == "gitlab" {
		if len(parts) < 2 {
			return false
		}
	} else if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return false
		}
		for i := 0; i < len(p); i++ {
			c := p[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
	}
	return true
}

func validForgeBranch(branch string) bool {
	if branch == "" || len(branch) > 255 || strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") || strings.Contains(branch, "//") || strings.Contains(branch, "..") {
		return false
	}
	if strings.ContainsAny(branch, " \t\r\n:~^?*[\\") {
		return false
	}
	for i := 0; i < len(branch); i++ {
		if branch[i] < 0x20 || branch[i] == 0x7f {
			return false
		}
	}
	return true
}

func validForgeDescription(desc string) bool {
	trimmed := strings.TrimSpace(desc)
	if trimmed == "" || len(desc) > 140 {
		return false
	}
	for i := 0; i < len(desc); i++ {
		if desc[i] < 0x20 || desc[i] == 0x7f {
			return false
		}
	}
	return true
}

func validForgeGithubActor(actor string) bool {
	if actor == "" || len(actor) > 100 || strings.ContainsAny(actor, " \t\r\n/") {
		return false
	}
	for i := 0; i < len(actor); i++ {
		if actor[i] < 0x20 || actor[i] == 0x7f {
			return false
		}
	}
	return true
}

func forgeProjectSettings(q *Request, e agentExecution, projectID string) (runSettings, string, error) {
	var settings runSettings
	var wt forgeWorktreeSettings
	var snapSettings json.RawMessage
	if jsonGiven(e.ProjectSnapshot) {
		var snap projectSnapshot
		_ = lenientDecode(e.ProjectSnapshot, &snap)
		snapSettings = snap.Settings
	}
	raw := snapSettings
	if !jsonIsObject(raw) {
		raw = jsonBytes(projectSettingsOf(q, projectID))
	}
	if err := lenientDecode(raw, &settings); err != nil {
		return settings, "", err
	}
	if e.SessionID != "" {
		// A bound task writer's merge request is in its frozen repository (bindTaskWriter), whatever host entry comes
		// first; the task's current selection is never recomputed here. One whose repository the project no longer has
		// is refused: never the primary one instead. Other sessions keep the host's selection.
		if s, err := dispatchSessionByID(q, e.SessionID); err == nil {
			if jsonGiven(s.rest[taskWriterRepositoryField]) && !pinRepoSettings(&settings, s.StartRepo, true) {
				return settings, "", fail(409, "The session's repository is no longer configured on this project")
			}
		} else if !errors.Is(err, errNotFound) {
			return settings, "", err
		}
	}
	_ = lenientDecode(raw, &wt)
	prefix := "fleet"
	if wt.Worktree != nil && wt.Worktree.BranchPrefix != "" {
		prefix = wt.Worktree.BranchPrefix
	}
	return settings, prefix, nil
}

func forgeSelectedRepoRef(settings runSettings, hostID string) (contract.RepoRef, bool) {
	repo := forgeSelectedRepo(settings, hostID)
	if repo != nil {
		if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok && validForgeRepoSlugForProvider(ref.Slug, ref.Provider) {
			return ref, true
		}
	}
	return contract.RepoRef{}, false
}

func forgeSelectedRepo(settings runSettings, hostID string) *projectRepo {
	var envRepo *string
	for _, co := range settings.Environments {
		if co.HostID == hostID {
			envRepo = co.Repo
			break
		}
	}
	for i := range settings.Repos {
		if envRepo == nil || settings.Repos[i].ID == *envRepo {
			return &settings.Repos[i]
		}
	}
	return nil
}

func forgeResolveActor(q *Request, e agentExecution, projectID, holder string) (*Person, error) {
	sub := *q
	sub.host = &authHost{HostID: deref(e.HostID), Holder: holder}
	actor, err := hostAgentPerson(&sub, firstString(e.DirectedBy, holder), e.TakenFrom, e.EffectiveAccount)
	if err != nil {
		return nil, err
	}
	hostPerson, err := resolvePersonLive(q, holder)
	if err != nil {
		return nil, err
	}
	if !mayAccessProjectID(hostPerson, projectID) {
		return nil, fail(403, "Source host lacks access to the publishing project")
	}
	person, err := resolvePersonLive(q, actor.Email)
	if err != nil {
		return nil, err
	}
	if !mayAccessProjectID(person, projectID) {
		return nil, fail(403, "Project outside actor grants")
	}
	return person, nil
}

func forgeReviewRoute(q *Request, b *contract.ForgeReviewRequest) (contract.ForgeReviewReply, error) {
	return verifyForgeReview(q, b, false)
}

func verifyForgeReview(q *Request, b *contract.ForgeReviewRequest, appRoute bool) (contract.ForgeReviewReply, error) {
	var none contract.ForgeReviewReply
	if b.HostId != q.hostID() {
		return none, fail(403, "Host rejected")
	}
	if !forgeSHAPattern.MatchString(b.HeadSha) {
		return none, fail(400, "Expected full 40-character lowercase headSha")
	}
	if !forgeArtifactPattern.MatchString(b.ArtifactId) || len(b.ArtifactId) > 200 || strings.Contains(b.ArtifactId, "..") {
		return none, fail(400, "Invalid artifactId")
	}
	if !validForgeRepoSlugForProvider(b.Repo, deref(b.Provider)) {
		return none, fail(400, "Invalid repo")
	}
	if !validForgeBranch(b.Branch) {
		return none, fail(400, "Invalid branch")
	}
	if !validForgeDescription(b.Description) {
		return none, fail(400, "Invalid description")
	}
	providerActor := b.GithubActor
	if deref(b.ProviderActor) != "" {
		providerActor = *b.ProviderActor
	}
	if !validForgeGithubActor(providerActor) {
		return none, fail(400, "Invalid providerActor")
	}
	if b.AgentToolKey == "" {
		return none, fail(400, "Expected agentToolKey")
	}

	var (
		e           agentExecution
		projectID   string
		taskID      string
		person      *Person
		holder      string
		art         *Artifact
		revExec     agentExecution
		independent bool
		targetURL   string
		repoRef     contract.RepoRef
		baseAdvice  string
	)
	err := q.app.store.Read(q.ctx(), q, func(rq *Request) error {
		c, err := commandOf(rq, b.HostId, b.ExecutionId, b.CommandId, "Command rejected")
		if err != nil {
			return err
		}
		if c.Status != "accepted" && c.Status != "started" {
			return fail(409, "Command is not active")
		}
		e, err = getExecution(rq, b.ExecutionId)
		if err != nil {
			return err
		}
		if e.State != "running" {
			return fail(409, "Execution is not running")
		}
		s, err := sessionByID(rq, e.SessionID)
		if err != nil {
			return err
		}
		link, err := rq.db().AgentExecutionLink(rq.ctx(), b.ExecutionId)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		projectID = firstString(deref(link.ProjectID), e.ProjectID, s.ProjectID)
		taskID = firstString(deref(link.TaskID), e.TaskID, s.TaskID)
		if projectID == "" {
			return fail(403, "Execution has no project")
		}
		if s.Access == "read" {
			return fail(403, "Read-only session cannot attest code review")
		}
		if s.Branch != nil && !*s.Branch {
			return fail(403, "Branchless session cannot attest code review")
		}
		holder = rq.host.Holder
		person, err = forgeResolveActor(rq, e, projectID, holder)
		if err != nil {
			return err
		}
		settings, prefix, err := forgeProjectSettings(rq, e, projectID)
		if err != nil {
			return err
		}
		if settings.Execution == nil || !settings.Execution.Forge {
			return fail(403, "Project does not grant forge execution")
		}
		prof, _ := profileOf(e.AgentConfig)
		if len(settings.Execution.Profiles) > 0 && !slices.Contains(settings.Execution.Profiles, prof.ID) {
			return fail(403, "Execution profile is not granted forge access")
		}
		ref, ok := forgeSelectedRepoRef(settings, b.HostId)
		if !ok || !strings.EqualFold(ref.Slug, b.Repo) {
			return fail(403, "Repository is not granted by project")
		}
		if b.Provider != nil && string(*b.Provider) != ref.Provider {
			return fail(403, "Provider does not match project repository")
		}
		if deref(b.Host) != "" && !strings.EqualFold(*b.Host, ref.Host) {
			return fail(403, "Repository host does not match project repository")
		}
		if projectpublisher.Required(ref) && (!projectpublisher.Serves(projectID, ref) || providerActor != projectpublisher.Actor ||
			(b.HostId != projectpublisher.Executor && !appRoute)) {
			return fail(403, "Review attestation requires the repository App identity")
		}
		// App operations have already passed appPublishingScope before review
		// attestation. The standalone forge review still needs a host route.
		if !appRoute {
			obsRow, err := rq.db().HostObservationOf(rq.ctx(), b.HostId)
			if errors.Is(err, pgx.ErrNoRows) {
				return fail(403, "Host lacks forge capability for "+b.Repo)
			}
			if err != nil {
				return err
			}
			var obs hostPollObservationPayload
			if json.Unmarshal(obsRow.Payload, &obs) != nil || obs.Capabilities == nil ||
				!publishingHostHasRoute(*obs.Capabilities, ref, b.HostId, true) {
				return fail(403, "Host lacks forge capability for "+b.Repo)
			}
		}
		repoRef = ref
		if !strings.HasPrefix(b.Branch, prefix+"/") {
			return fail(403, "Branch is outside project branchPrefix")
		}
		art, err = artifactRow(rq.ctx(), rq.app, b.ArtifactId)
		if err != nil {
			return err
		}
		if art.State != "stored" {
			return fail(409, "Review artifact is not stored")
		}
		if art.Role == "example" {
			return fail(403, "Example artifact cannot attest code review")
		}
		if art.ProjectID == nil || *art.ProjectID != projectID {
			return fail(403, "Review artifact belongs to another project")
		}
		if art.TaskID != nil && taskID != "" && *art.TaskID != taskID {
			return fail(403, "Review artifact belongs to another task")
		}
		if art.ExecutionID == nil || *art.ExecutionID == "" {
			return fail(403, "Review artifact lacks execution provenance")
		}
		revExec, err = getExecution(rq, *art.ExecutionID)
		if err != nil {
			return fail(403, "Review execution unavailable")
		}
		independent, err = reviewedIndependently(rq, s, revExec, b.HeadSha, b.Branch)
		if err != nil {
			return err
		}
		if !independent {
			return fail(409, selfReviewRefusal(b.HeadSha, b.Branch))
		}
		baseAdvice, err = headBaseAdvice(rq, projectID, repoRef.Provider, repoRef.Host, b.Repo, b.Branch, "", b.HeadSha, false)
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return none, err
	}

	content, err := artifactBytes(q.ctx(), q.app, art.ID, 1<<20)
	if err != nil {
		return none, err
	}
	if len(bytes.TrimSpace(content)) == 0 || bytes.Contains(content, []byte{0}) || !utf8.Valid(content) {
		return none, fail(400, "Review artifact must contain non-empty UTF-8 text evidence")
	}
	if !strings.Contains(strings.ToLower(string(content)), b.HeadSha) {
		return none, fail(409, "Review artifact does not reference exact commit "+b.HeadSha)
	}
	if err := passingReview(string(content), b.HeadSha); err != nil {
		return none, err
	}

	var recordedActor string
	var reviewHarness string
	if jsonIsObject(revExec.AgentConfig) {
		reviewHarness = harnessOfProfile(revExec.AgentConfig)
	}
	if jsonGiven(revExec.rest["pipelineRunId"]) {
		if err := q.app.store.Read(q.ctx(), q, func(rq *Request) error {
			return verifyPipelineReviewEvidence(rq, revExec, taskID, b.HeadSha, string(content))
		}); err != nil {
			return none, err
		}
	}
	err = q.app.store.Write(q.ctx(), q, []string{"execution:" + b.ExecutionId}, func(wq *Request) error {
		c, err := commandOf(wq, b.HostId, b.ExecutionId, b.CommandId, "Command rejected")
		if err != nil {
			return err
		}
		if c.Status != "accepted" && c.Status != "started" {
			return fail(409, "Command is not active")
		}
		cur, err := getExecution(wq, b.ExecutionId)
		if err != nil {
			return err
		}
		if cur.State != "running" {
			return fail(409, "Execution is not running")
		}
		wq.agent = "execution:" + e.ID
		wq.person = person
		recordedActor = actor(wq, wq.agent)
		entry := forgeAuditEntry{
			ExecutionID:       e.ID,
			SessionID:         e.SessionID,
			TaskID:            taskID,
			Provider:          repoRef.Provider,
			Host:              repoRef.Host,
			Repo:              b.Repo,
			Branch:            b.Branch,
			HeadSha:           b.HeadSha,
			ArtifactID:        art.ID,
			ArtifactSha256:    art.ContentHash,
			ReviewExecutionID: revExec.ID,
			ReviewSessionID:   revExec.SessionID,
			ReviewHarness:     reviewHarness,
			SourceExecutionID: deref(b.SourceExecutionId),
			RequestID:         deref(b.RequestId),
			GithubActor:       providerActor,
			ProviderActor:     providerActor,
			Description:       b.Description,
			Independent:       independent,
		}
		return audit(wq, "forge:"+b.Repo+":"+b.HeadSha, "code-review", nil, entry, auditExtra{
			ProjectID: &projectID,
			Holder:    holder,
			Note:      b.Description,
		})
	})
	if err != nil {
		return none, err
	}

	if strings.HasPrefix(browserOrigin, "https://") {
		targetURL = strings.TrimRight(browserOrigin, "/") + "/results/" + art.ID
	}
	return contract.ForgeReviewReply{
		Verified:          true,
		ArtifactId:        art.ID,
		ArtifactSha256:    art.ContentHash,
		ExecutionId:       e.ID,
		SessionId:         e.SessionID,
		ReviewExecutionId: ptr(revExec.ID),
		ReviewSessionId:   ptr(revExec.SessionID),
		Actor:             recordedActor,
		OnBehalfOf:        ptr(person.Email),
		Independent:       independent,
		TargetUrl:         optStr(targetURL),
		Provider:          optStr(repoRef.Provider),
		Host:              optStr(repoRef.Host),
		ProviderActor:     optStr(providerActor),
		Advice:            optStr(baseAdvice),
	}, nil
}

// startReviewerHint: how the writer gets a review that can set the check.
func startReviewerHint(head, branch string) string {
	return "After publish_draft, start a reviewer with session_start (role \"reviewer\", reviewHeadSha \"" + head +
		"\", reviewBranch \"" + branch + "\") and record its review."
}

// selfReviewRefusal tells the writer why its own review does not satisfy the required check and how to get one that does.
func selfReviewRefusal(head, branch string) string {
	return "The code-review check needs a review by an independent reviewer; this artifact comes from the writer " +
		"or another session that is not a reviewer. It stays saved but does not set the check. " + startReviewerHint(head, branch)
}

// reviewCheckoutRefusal: a detached reviewer whose checkout did not start at the head being recorded.
func reviewCheckoutRefusal(checkout, head, branch string) string {
	saw := "was started without reviewHeadSha, so its checkout began at the base branch"
	if checkout != "" {
		saw = "checked out head " + checkout
	}
	return "This reviewer " + saw + ", not head " + head + ", so its review does not set the check. " + startReviewerHint(head, branch)
}

// reviewKeepsItsHead refuses a message that asks a review conversation for the head published after its own on the same
// change: its checkout and its review_run copy stay at the head of session_start, on every host. A head without a
// publishing receipt has no place in that order, so a review of it takes every message.
func reviewKeepsItsHead(q *Request, sid, text string) error {
	s, err := sessionMaybe(q, sid)
	if err != nil || s == nil || s.ReviewHead == "" {
		return err
	}
	published, err := q.db().TaskReviewPublishedChanges(q.ctx(), firstString(s.TaskID, s.ReviewTaskID))
	if err != nil {
		return err
	}
	var newest db.TaskReviewPublishedChangesRow
	for _, p := range published {
		if p.HeadSha == s.ReviewHead || newest.HeadSha != "" && reviewChangeKeyOf(p) == reviewChangeKeyOf(newest) {
			newest = p
		}
	}
	if newest.HeadSha == "" || newest.HeadSha == s.ReviewHead || !strings.Contains(text, newest.HeadSha[:min(7, len(newest.HeadSha))]) {
		return nil
	}
	return fail(409, reviewCheckoutRefusal(s.ReviewHead, newest.HeadSha, newest.Branch)+
		" If the message is about "+s.ReviewHead+" itself, send it without the newer head.")
}

// passingReview: the report attests head and passes; otherwise a refusal that names the case and the next step.
func passingReview(content, head string) error {
	reviewed, verdict := reviewVerdict(content)
	switch {
	case reviewed != head:
		return fail(409, "The review report has no \"head_sha: "+head+"\" line, so it does not review this head. "+
			"Request an independent review of head "+head+" (the reviewer fetches the pushed branch), then record that review.")
	case verdict == reviewFail:
		return fail(409, "The independent review of this head says Fail, so the code-review check stays unset. "+
			"Fix the reviewer's findings, commit and push them with publish_draft, then request a review of the new head and record it.")
	case verdict != reviewPass:
		return fail(409, "The review report's verdict is unreadable. It needs a \"## Verdict\" section whose first line is "+
			"\"Pass\" or \"Fail: <reason>\" (or \"## Verdict: Pass\"). Ask the reviewer to restate its verdict in that form "+
			"for the same head; no new head is needed.")
	}
	return nil
}

// reviewedIndependently: the review evidence comes from another session that is a reviewer of this head: a detached
// review started by a caller session whose checkout began at head (session_start reviewHeadSha), or the review step
// of a pipeline run for head. Neither may write a branch or run a publishing profile.
func reviewedIndependently(q *Request, writer agentSession, review agentExecution, head, branch string) (bool, error) {
	if !independentReviewIdentity(review, "", writer.ID) {
		return false, nil
	}
	reviewer, err := sessionByID(q, review.SessionID)
	if err != nil {
		return false, fail(403, "Review session unavailable")
	}
	if reviewer.Branch == nil || *reviewer.Branch || !reviewerProfile(q, &reviewer) {
		return false, nil
	}
	if detachedReview(&reviewer) {
		if reviewer.ReviewHead != head {
			return false, fail(409, reviewCheckoutRefusal(reviewer.ReviewHead, head, branch))
		}
		return true, nil
	}
	return pipelineReviewStep(q, review, head, branch)
}

// reviewerProfile: the session runs a known profile that neither publishes nor designs, so a writer cannot
// label a session of its own kind "reviewer".
func reviewerProfile(q *Request, s *agentSession) bool {
	p, ok := s.profile()
	if !ok || p.ID == "" || agentView[struct {
		Publishing bool `json:"publishing"`
	}](s.AgentConfig).Publishing {
		return false
	}
	return validateReviewerProfile(roleProfile(q, p.ID)) == nil
}

// pipelineReviewStep: the execution ran a pipeline's non-publishing review step for head.
func pipelineReviewStep(q *Request, review agentExecution, head, branch string) (bool, error) {
	native := agentView[pipelineNativeRecord](review)
	if native.PipelineRunID == "" {
		return false, nil
	}
	run, err := getRun(q, native.PipelineRunID)
	if err != nil || run == nil {
		return false, err
	}
	index := pipelineStepIndex(run, native.PipelineStepID)
	if index < 0 || index >= len(run.Steps) || index >= len(run.Definition.Steps) || run.Steps[index].ExecutionID != review.ID {
		return false, nil
	}
	step := run.def(index)
	output, _ := jsonString(step.Output)
	if step.Kind != "agent" || step.Publishes || step.Role != "reviewer" && output != pipelineReviewReply {
		return false, nil
	}
	if run.reviewHead() != head {
		return false, fail(409, "The pipeline review was of candidate "+firstString(run.reviewHead(), "without a reviewHeadSha")+
			", not head "+head+", so it does not set the check. "+startReviewerHint(head, branch))
	}
	return true, nil
}

func verifyPipelineReviewEvidence(q *Request, execution agentExecution, taskID, head, content string) error {
	native := agentView[pipelineNativeRecord](execution)
	if native.PipelineRunID == "" {
		return nil
	}
	run, err := getRun(q, native.PipelineRunID)
	if err != nil {
		return err
	}
	if run == nil {
		return fail(409, "Review pipeline is unavailable")
	}
	if run.ReviewerChoice == "" {
		return nil
	}
	index := pipelineStepIndex(run, native.PipelineStepID)
	if index < 0 {
		return fail(409, "Review pipeline step is unavailable")
	}
	if !fleetReviewStep(run, run.def(index)) {
		return fail(403, "Pipeline evidence must come from its native reviewer step")
	}
	if taskID != "" && firstString(run.DeliveryID, run.TaskID) != taskID {
		return fail(403, "Pipeline review belongs to another task or has no task binding")
	}
	step := &run.Steps[index]
	verdict, _ := jsonString(pipelineRuleOf(step.Output)["verdict"])
	if step.ExecutionID != execution.ID || step.State != "succeeded" || step.unconfirmed() ||
		!strings.EqualFold(strings.TrimSpace(verdict), "pass") || run.reviewHead() != head || !passingRepublishReview(content, head) {
		return fail(409, "Pipeline review requires passing native evidence bound to the exact head")
	}
	return nil
}

// reviewCheckoutAt: a reviewer's detached checkout starts at the head it reviews; the executor fetches it first.
func reviewCheckoutAt(p *contract.StartPayload, head string) {
	if p.Project == nil {
		return
	}
	var wt contract.ProjectWorktree
	_ = json.Unmarshal(p.Project["worktree"], &wt)
	wt.BaseRef = &head
	p.Project["worktree"] = jsonBytes(wt)
}

// restrictReviewCheckout makes the admitted repository the only checkout binding in the start payload.
func restrictReviewCheckout(q *Request, project, host string, p *contract.StartPayload, pin string) error {
	return restrictRepoCheckout(q, project, host, p, pin, "review")
}

// restrictTaskCheckout narrows a bound writer's start like a review checkout, except that an environment naming no
// repository serves the project's primary repository (checkoutServesRepo), as placement already decided.
func restrictTaskCheckout(q *Request, project, host string, p *contract.StartPayload, pin string) error {
	return restrictRepoCheckout(q, project, host, p, pin, "task")
}

// restrictRepoCheckout narrows a start to the pinned repository alone and the environments that serve it, and
// requires its checkout on this host (the explicit working directory included). noun names the binding in refusals.
func restrictRepoCheckout(q *Request, project, host string, p *contract.StartPayload, pin, noun string) error {
	primaryID := "" // the project's own first repository: the start payload may already list the pin first
	if noun == "task" && q != nil {
		if specs := projectRepoSpecs(q, project); len(specs) > 0 {
			primaryID = specs[0].ID
		}
	}
	if err := startFreshCheckoutAt(q, project, p, "", pin); err != nil {
		return fail(409, "The "+noun+" repository is no longer configured on this project")
	}
	var repos, environments []json.RawMessage
	if json.Unmarshal(p.Project["repos"], &repos) != nil || len(repos) == 0 {
		return fail(409, "The "+noun+" repository is no longer configured on this project")
	}
	var selected projectRepo
	if json.Unmarshal(repos[0], &selected) != nil {
		return fail(409, "The "+noun+" repository is no longer configured on this project")
	}
	_ = json.Unmarshal(p.Project["environments"], &environments)
	compatible := make([]json.RawMessage, 0, len(environments))
	hasCheckout := false
	for _, raw := range environments {
		var bind projectEnvironment
		if json.Unmarshal(raw, &bind) != nil || bind.Repo != nil && *bind.Repo != selected.ID ||
			bind.Repo == nil && len(repos) != 1 && !(noun == "task" && selected.ID == primaryID) {
			continue
		}
		compatible = append(compatible, raw)
		if bind.HostID == host && bind.CheckoutPath != "" &&
			(p.WorkingDirectory == nil || sameCheckoutPath(*p.WorkingDirectory, bind.CheckoutPath)) {
			hasCheckout = true
		}
	}
	if !hasCheckout {
		return fail(409, "The "+noun+" repository has no matching checkout on this host")
	}
	if raw := p.Project["contextSources"]; jsonGiven(raw) {
		sources, err := contract.ParseContextSources(raw)
		if err != nil {
			return fail(409, "The "+noun+" project's instruction sources are invalid")
		}
		if len(sources) != 0 {
			p.ContextSourceBindings, err = reviewContextSourceBindings(sources, repos, environments, host)
			if err != nil {
				return err
			}
		}
	}
	p.Project["repos"], p.Project["environments"] = jsonBytes(repos[:1]), jsonBytes(compatible)
	return nil
}

// Keep instruction-source identities and host paths separate from worktree selection.
func reviewContextSourceBindings(sources []contract.ContextSource, repos, environments []json.RawMessage, host string) (*contract.ContextSourceBindings, error) {
	bindings := &contract.ContextSourceBindings{}
	named := func(id string) bool {
		return slices.ContainsFunc(sources, func(source contract.ContextSource) bool { return source.Repo == id })
	}
	for _, raw := range repos {
		var repo contract.ProjectRepo
		if err := json.Unmarshal(raw, &repo); err != nil {
			return nil, fail(409, "The review project's instruction source repository bindings are invalid")
		}
		if named(deref(repo.Id)) {
			bindings.Repos = append(bindings.Repos, contract.ProjectRepo{Id: repo.Id, Remote: repo.Remote})
		}
	}
	for _, raw := range environments {
		var env contract.ProjectEnvironment
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fail(409, "The review project's instruction source host bindings are invalid")
		}
		if deref(env.HostId) == host && named(deref(env.Repo)) {
			bindings.Environments = append(bindings.Environments, contract.ProjectEnvironment{
				HostId: env.HostId, Repo: env.Repo, CheckoutPath: env.CheckoutPath,
			})
		}
	}
	return bindings, nil
}

// sessionReviewHead binds a detached reviewer to the caller's own managed branch and repository.
func sessionReviewHead(q *Request, r *contract.SessionStartRequest, pid string, reviewer bool) (head, repoPin string, err error) {
	head, branch := deref(r.ReviewHeadSha), deref(r.ReviewBranch)
	if head == "" && branch == "" {
		return "", "", nil
	}
	if !forgeSHAPattern.MatchString(head) || !validForgeBranch(branch) {
		return "", "", fail(400, "Expected reviewHeadSha (exact 40-character lowercase commit SHA) with reviewBranch")
	}
	if !reviewer {
		return "", "", fail(400, "reviewHeadSha starts a detached read-only reviewer only")
	}
	callerID := deref(r.CallerExecutionId)
	if pid == "" || callerID == "" {
		return "", "", fail(403, "reviewHeadSha needs the calling agent's own branch")
	}
	caller, err := getExecution(q, callerID)
	if err != nil || caller.SessionID != deref(r.CallerSessionId) || caller.ProjectID != pid {
		return "", "", fail(403, "reviewHeadSha needs the calling agent's own branch")
	}
	settings, prefix, err := forgeProjectSettings(q, caller, pid)
	if err != nil {
		return "", "", err
	}
	if branch != publicationExecutionBranch(prefix, caller) {
		return "", "", fail(403, "reviewBranch is not the calling agent's own branch")
	}
	if r.ReviewRecovery != nil {
		return head, "", nil
	}
	repo, ok := reviewWriterRepo(q, caller, settings)
	if !ok {
		repo, ok, err = reviewWriterRepoFromPublication(q, caller, settings, branch, head)
		if err != nil {
			return "", "", err
		}
		if !ok {
			return "", "", fail(409, "The calling writer's review repository is missing, changed, or ambiguous")
		}
		return head, reviewRepoKey(repo), nil
	}
	pushed, err := reviewBranchHeadPublished(q, caller, repo, branch, head, false)
	if err != nil {
		return "", "", err
	}
	if !pushed {
		// A push outside publish_draft leaves no receipt. The pre-lock observation must still match the active binding.
		live := q.reviewLive
		if live == nil || live.Project != pid || live.Execution != callerID || live.Session != caller.SessionID ||
			live.Branch != branch || live.Requested != head || live.Repo != repo || live.Observed != head ||
			nowMs()-live.At > reviewLiveMaxAge.Milliseconds() || live.At > nowMs() {
			return "", "", fail(409, "Head "+head+" of "+branch+" was not pushed with publish_draft; push it, then start the review")
		}
	}
	return head, reviewRepoKey(repo), nil
}

func reviewBranchHeadPublished(q *Request, caller agentExecution, repo contract.RepoRef, branch, head string, requireSuccessful bool) (bool, error) {
	return q.db().AuditReviewBranchHeadPublished(q.ctx(), db.AuditReviewBranchHeadPublishedParams{
		ProjectID: caller.ProjectID, WriterSessionID: caller.SessionID, Provider: repo.Provider,
		Host: repo.Host, Repo: repo.Slug, Branch: branch, HeadSha: head,
		RequireSuccessful: requireSuccessful, WriterTaskID: optStr(caller.TaskID),
	})
}

func reviewRepoKey(ref contract.RepoRef) string {
	return ref.Provider + ":" + ref.Host + "/" + ref.Slug
}

// reviewWriterRepo resolves the writer's established pin or a single repository in the writer's settings.
// Selecting the first environment of a multi-repository writer does not prove which repository it used.
func reviewWriterRepo(q *Request, caller agentExecution, frozen runSettings) (contract.RepoRef, bool) {
	var none contract.RepoRef
	s, err := dispatchSessionByID(q, caller.SessionID)
	if err != nil || deref(s.row.ProjectID) != caller.ProjectID {
		return none, false
	}
	legacyPin := !strings.Contains(s.StartRepo, ":")
	if legacyPin && len(frozen.Repos) != 1 {
		return none, false
	}
	for _, r := range frozen.Repos {
		ref, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host)
		if !ok || legacyPin && !validForgeRepoSlugForProvider(ref.Slug, ref.Provider) {
			continue
		}
		pin := reviewRepoKey(ref)
		if legacyPin {
			pin = ref.Slug
		}
		if s.StartRepo != "" && s.StartRepo != pin {
			continue
		}
		return ref, reviewRepoConfigured(q, caller.ProjectID, ref)
	}
	return none, false
}

// A writer without a pin can prove which of its frozen repositories it used only with a unique exact publication.
// Count eligible receipts before checking the current grant so a removed repository cannot hide ambiguity.
func reviewWriterRepoFromPublication(q *Request, caller agentExecution, frozen runSettings, branch, head string) (contract.RepoRef, bool, error) {
	var none contract.RepoRef
	if len(frozen.Repos) < 2 || !jsonIsObject(agentView[projectSnapshot](caller.ProjectSnapshot).Settings) {
		return none, false, nil
	}
	s, err := dispatchSessionByID(q, caller.SessionID)
	if err != nil || deref(s.row.ProjectID) != caller.ProjectID || s.StartRepo != "" || s.TaskID != "" && s.TaskID != caller.TaskID {
		return none, false, nil
	}
	repos := make(map[contract.RepoRef]struct{}, len(frozen.Repos))
	for _, r := range frozen.Repos {
		if ref, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host); ok && validForgeRepoSlugForProvider(ref.Slug, ref.Provider) {
			repos[ref] = struct{}{}
		}
	}
	if len(repos) < 2 {
		return none, false, nil
	}
	var selected contract.RepoRef
	for ref := range repos {
		published, err := reviewBranchHeadPublished(q, caller, ref, branch, head, true)
		if err != nil {
			return none, false, err
		}
		if published {
			if selected != none {
				return none, false, nil
			}
			selected = ref
		}
	}
	return selected, selected != none && reviewRepoConfigured(q, caller.ProjectID, selected), nil
}

func reviewRepoConfigured(q *Request, projectID string, ref contract.RepoRef) bool {
	return slices.ContainsFunc(projectRepoSpecs(q, projectID), func(current projectRepo) bool {
		live, ok := contract.ParseRepoRemote(current.Remote, current.Forge, current.Host)
		return ok && live == ref
	})
}

// reviewLiveHead is one provider observation of a caller's own branch, taken before session_start takes the write
// lock (readReviewLiveHead). The locked path only compares it with the current facts and never does network IO.
type reviewLiveHead struct {
	Project, Execution, Session, Branch, Requested string
	Repo                                           contract.RepoRef
	Observed                                       string // the live branch head, "" when unreadable
	At                                             int64  // observation time, ms; the locked step accepts it for reviewLiveMaxAge only
}

// reviewLiveMaxAge bounds how long a branch observation may wait for the lock. The reviewer's checkout still fetches
// the exact commit and the PR head fences the review, so a branch that moves later never carries a stale review.
const reviewLiveMaxAge = 30 * time.Second

// reviewBranchFacts: the caller's own managed branch and the project repository it lives in, from current grants.
func reviewBranchFacts(q *Request, r *contract.SessionStartRequest, pid string) (caller agentExecution, repo contract.RepoRef, ok bool) {
	head, branch := deref(r.ReviewHeadSha), deref(r.ReviewBranch)
	callerID := deref(r.CallerExecutionId)
	if pid == "" || callerID == "" || r.ReviewRecovery != nil || !forgeSHAPattern.MatchString(head) || !validForgeBranch(branch) {
		return caller, repo, false
	}
	caller, err := getExecution(q, callerID)
	if err != nil || caller.SessionID != deref(r.CallerSessionId) || caller.ProjectID != pid {
		return caller, repo, false
	}
	settings, prefix, err := forgeProjectSettings(q, caller, pid)
	if err != nil || branch != publicationExecutionBranch(prefix, caller) {
		return caller, repo, false
	}
	repo, ok = reviewWriterRepo(q, caller, settings)
	return caller, repo, ok
}

// readReviewLiveHead looks up a head that has no publish_draft receipt on the provider. Facts come from a read
// transaction that ends before the network call; a published head or any refusal returns nil and the locked path decides.
func (a *App) readReviewLiveHead(q *Request, name string, b json.RawMessage) *reviewLiveHead {
	var r contract.SessionStartRequest
	if json.Unmarshal(b, &r) != nil {
		return nil
	}
	pid := deref(r.ProjectId)
	var out *reviewLiveHead
	pq := *q
	pq.tx, pq.accessTx, pq.reviewLive = nil, nil, nil
	_ = a.store.Read(withDBPoolOperation(q.ctx(), name), &pq, func(sub *Request) error {
		if err := authorizeOp(sub, name); err != nil {
			return err
		}
		caller, repo, ok := reviewBranchFacts(sub, &r, pid)
		if !ok {
			return nil
		}
		head, branch := deref(r.ReviewHeadSha), deref(r.ReviewBranch)
		if pushed, err := reviewBranchHeadPublished(sub, caller, repo, branch, head, false); err != nil || pushed {
			return nil
		}
		out = &reviewLiveHead{Project: pid, Execution: caller.ID, Session: caller.SessionID, Branch: branch, Requested: head, Repo: repo}
		return nil
	})
	if out == nil {
		return nil
	}
	out.Observed, _ = reviewLiveBranchHead(q.ctx(), a, out.Project, out.Repo, out.Branch)
	out.At = nowMs()
	return out
}

// reviewLiveBranchHead reads the branch head from the project's repository on its provider; "" when unreadable.
// Tests replace it.
var reviewLiveBranchHead = func(ctx context.Context, app *App, pid string, ref contract.RepoRef, branch string) (string, error) {
	if app == nil {
		return "", errors.New("no app")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	owner, repo, _ := strings.Cut(ref.Slug, "/")
	switch ref.Provider {
	case "github":
		raw, err := readGitHubKeyed(ctx, app, pid, "delivery_required_branch", map[string]string{"owner": owner, "repo": repo, "ref": branch}, 0)
		var b struct {
			Name   string
			Commit struct{ SHA string }
		}
		if err != nil || json.Unmarshal(raw, &b) != nil || b.Name != branch {
			return "", err
		}
		return b.Commit.SHA, nil
	case "gitlab":
		raw, err := readGitlab(ctx, app, pid, ref.Host, owner, "", "delivery_branch", map[string]string{"project_id": url.PathEscape(ref.Slug), "branch": branch}, 0)
		var b struct {
			Name   string
			Commit struct{ ID string }
		}
		if err != nil || json.Unmarshal(raw, &b) != nil || b.Name != branch {
			return "", err
		}
		return b.Commit.ID, nil
	}
	return "", errors.New("unsupported provider")
}
