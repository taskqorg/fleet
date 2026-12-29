package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

func init() { hostRoute(contract.RoutePublishingApp, publishingAppRoute) }

type appPackState string

func (s appPackState) Error() string { return string(s) }

func publishingAppRoute(q *Request, b *contract.PublishingAppRequest) (contract.PublishingAppReply, error) {
	return publishApp(q, b, projectpublisher.Authorize)
}

func publishApp(q *Request, b *contract.PublishingAppRequest, authorize func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error)) (contract.PublishingAppReply, error) {
	var reply contract.PublishingAppReply
	if b.HostId != q.hostID() || b.AgentToolKey == "" {
		return reply, fail(403, "Repository publisher host rejected")
	}
	var g appPublishingGrant
	var relayCommand string
	var draftRebase bool
	var out projectpublisher.Reply
	var authorizeErr error
	// Ticket issuance and merge requests share the operator veto lock. The publisher
	// fences outstanding tickets before the transaction admits the durable veto.
	fenced := b.Action == projectpublisher.RepublishDraft || b.Action == "request_merge"
	remoteDraft := b.HostId != projectpublisher.Executor && b.Action == "publish_draft"
	if b.Action == "mark_ready" || b.Action == "request_merge" {
		if err := q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(rq *Request) error {
			scope, err := appPublishingScope(rq, b)
			if err != nil || !scope.directMutation { // a publishing command was checked when it was requested
				return err
			}
			return checkHumanStop(rq, scope.project, scope.ref, scope.op.Number, scope.op.Branch, scope.op.TaskID)
		}); err != nil {
			return reply, err
		}
	}
	err := q.app.store.Write(q.ctx(), q, nil, func(rq *Request) error {
		if fenced || remoteDraft {
			if err := acquireTxLock(rq, appRecoveryLock); err != nil {
				return err
			}
		}
		var err error
		g, err = appPublishingScope(rq, b)
		if err != nil {
			return err
		}
		if g.directMutation {
			if err := lockActiveAppSource(rq, g.source); err != nil {
				return err
			}
		}
		if b.HostId != projectpublisher.Executor && projectpublisher.PushAction(g.op.Action) {
			relayCommand, err = queueAppPack(rq, g, deref(b.PackArtifactId))
			return err
		}
		draftRebase = g.op.DraftOnly
		if g.directMutation || draftRebase {
			seen, err := rq.db().DirectPublishingIntentExists(rq.ctx(), db.DirectPublishingIntentExistsParams{
				ExecutionID: g.source, AuthorizationKey: b.AgentToolKey,
			})
			if err != nil {
				return err
			}
			if seen {
				return fail(409, "Publishing authorization is already recorded. Read live status before retrying.")
			}
			intent := struct {
				CommandID        string `json:"commandId"`
				RequestID        string `json:"requestId"`
				AuthorizationKey string `json:"authorizationKey"`
				Action           string `json:"action"`
				Branch           string `json:"branch"`
				Head             string `json:"head"`
				DraftRebase      bool   `json:"draftRebase,omitempty"`
				Lease            string `json:"lease,omitempty"`
				Number           int64  `json:"number,omitempty"`
			}{b.CommandId, g.request, b.AgentToolKey, g.op.Action, g.op.Branch, g.op.Head, draftRebase, g.op.Lease, g.op.Number}
			return audit(rq, "execution:"+g.source, "publishing_intent", nil, intent, auditExtra{ProjectID: &g.project})
		}
		return nil
	})
	var packState appPackState
	if errors.As(err, &packState) {
		offer := projectpublisher.PackOffer{State: string(packState)}
		if packState == appPackState(projectpublisher.PackRequired) && g.op.Base == "main" &&
			g.packChainReady && os.Getenv("FLEET_PUBLISH_INCREMENTAL_PACKS") == "1" {
			ctx, cancel := context.WithTimeout(q.ctx(), 3*time.Second)
			defer cancel()
			ready := projectpublisher.Probe(ctx, g.ref.Slug)
			offer.IncrementalPack = ready.Ready && ready.IncrementalPack
			if offer.IncrementalPack && g.packSession != "" {
				err := q.app.store.Read(q.ctx(), q, func(rq *Request) error {
					return lastAppPackBase(rq, g, &offer)
				})
				if err != nil {
					return reply, err
				}
			}
		}
		reply.Result = jsonBytes(offer)
		return reply, nil
	}
	if err != nil {
		return reply, err
	}
	if relayCommand != "" {
		q.app.wakeHost(projectpublisher.Executor)
		return appPackResult(q, relayCommand)
	}
	if fenced {
		// The intent is committed. Reacquire the veto fence and recheck
		// eligibility so a later veto or lost source still blocks the call.
		providerCalled := false
		err = q.app.store.Write(q.ctx(), q, []string{appRecoveryLock}, func(rq *Request) error {
			if providerCalled {
				return fail(409, "Publishing outcome is unconfirmed. Read live status before retrying.")
			}
			var err error
			g, err = appPublishingScope(rq, b)
			if err != nil {
				return err
			}
			if g.directMutation {
				if err := lockActiveAppSource(rq, g.source); err != nil {
					return err
				}
			}
			ctx, cancel := context.WithTimeout(rq.ctx(), 30*time.Second)
			defer cancel()
			if g.op.Action == "request_merge" {
				code, err := openMergePermissionCode(rq, g.project, mergePermissionTarget(g.ref, g.op.Base))
				if err != nil {
					return err
				}
				if code != "" {
					authorizeErr = errors.New(mergeOnHold(code))
					return associateMergePermission(rq, g.source, code)
				}
				if err := bindAppMergeTarget(ctx, rq, g.project, &g.op, authorize); err != nil {
					return err
				}
			}
			op := g.op
			if draftRebase {
				op.RecoverDraftReceipt, err = rq.db().AuditDraftRebaseAttempted(rq.ctx(), db.AuditDraftRebaseAttemptedParams{
					SourceID: g.source, AuthorizationKey: b.AgentToolKey, Branch: op.Branch,
					Number: strconv.FormatInt(op.Number, 10), Head: op.Head, Lease: op.Lease,
				})
				if err != nil {
					return err
				}
			}
			providerCalled = true
			out, authorizeErr = authorize(ctx, op)
			if g.op.Action == "request_merge" && authorizeErr != nil && contract.IsMergePermissionError(authorizeErr.Error()) {
				d := mergePermissionTarget(g.ref, g.op.Base)
				d.Branch, d.Number, d.Head = g.op.Branch, g.op.Number, g.op.Head
				d.Mediator, d.Observation = projectpublisher.Executor, authorizeErr.Error()
				code, err := recordMergePermissionProblem(rq, g.project, g.source, d)
				if err != nil {
					return err
				}
				authorizeErr = errors.New(contract.MergePermissionProblemDetail(d.Observation, code))
			}
			return nil
		})
		if err != nil {
			return reply, err
		}
	}
	if g.op.Action == projectpublisher.ClosePR {
		return publishAppRetirement(q, b, g, authorize)
	}
	if g.op.Action == "capabilities" {
		ctx, cancel := context.WithTimeout(q.ctx(), 3*time.Second)
		defer cancel()
		reply.Result = jsonBytes(projectpublisher.Probe(ctx, g.ref.Slug))
		return reply, nil
	}
	var evidence contract.ForgeReviewReply
	if g.op.Action == "record_code_review" {
		evidence, err = verifyForgeReview(q, &g.review, true)
		if err != nil {
			return reply, err
		}
		if !evidence.Verified {
			return reply, fail(409, "Repository App code-review requires verified evidence")
		}
		g.op.TargetURL = deref(evidence.TargetUrl)
	}
	if !fenced {
		call := func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			out, authorizeErr = authorize(ctx, g.op)
		}
		if g.op.TaskID == "" {
			call(q.ctx())
		} else {
			providerCalled := false
			err = q.app.store.Write(q.ctx(), q, nil, func(rq *Request) error {
				if providerCalled {
					return fail(409, "Publishing outcome is unconfirmed. Read live status before retrying.")
				}
				if err := checkCurrentPublishingSession(rq, g.project, g.op.TaskID, g.writerSession); err != nil {
					return err
				}
				providerCalled = true
				call(rq.ctx())
				return nil
			})
			if err != nil {
				return reply, err
			}
		}
	}
	if authorizeErr != nil {
		reply.Error = ptr(authorizeErr.Error())
		return reply, nil
	}
	if out.Ticket != "" {
		reply.Ticket = &out.Ticket
		return reply, nil
	}
	m, err := recordRaw(out.Result)
	if err != nil || m == nil {
		return reply, fail(502, "Repository publisher returned an invalid result")
	}
	if g.source != "" {
		m["sourceExecutionId"] = jsonBytes(g.source)
	}
	if g.request != "" {
		m["requestId"] = jsonBytes(g.request)
	}
	if g.op.ReleaseNow {
		m["releaseNow"] = jsonBytes(*b.ReleaseNow)
	}
	if g.op.Action == "record_code_review" {
		m["artifactId"], m["artifactSha256"], m["fleetActor"] = jsonBytes(evidence.ArtifactId), jsonBytes(evidence.ArtifactSha256), jsonBytes(evidence.Actor)
		m["githubActor"], m["independentReview"] = jsonBytes(projectpublisher.Actor), jsonBytes(evidence.Independent)
		m["reviewExecutionId"], m["onBehalfOf"] = jsonBytes(evidence.ReviewExecutionId), jsonBytes(evidence.OnBehalfOf)
		if deref(evidence.Advice) != "" {
			m["advice"] = jsonBytes(*evidence.Advice)
		}
	}
	reply.Result = jsonBytes(m)
	return reply, nil
}

func lockActiveAppSource(q *Request, id string) error {
	// Lock in abandonment's order, then recheck the scoped source.
	if err := lockExecutionTask(q, id); err != nil {
		return err
	}
	if err := q.db().DispExecLock(q.ctx(), id); err != nil {
		return err
	}
	source, err := getExecution(q, id)
	if err != nil {
		return err
	}
	if source.State != "running" || source.unconfirmed() || isTrue(source.StopRequested) || isTrue(source.TaskStopRequested) {
		return fail(409, "Publishing requires an active source execution")
	}
	return nil
}

type appPublishingGrant struct {
	op               projectpublisher.Operation
	project          string           // of the asking run or command
	ref              contract.RepoRef // that project's repository, which the App publishes for it alone
	source, request  string
	writerSession    string
	directMutation   bool
	recoveryArtifact string
	packTask         string
	packWorkspace    string
	packWorkspaceKey string
	packSession      string
	packReuseReady   bool
	packChainReady   bool
	review           contract.ForgeReviewRequest
	person           *Person
}

// The coordinator derives authority from the dispatched command and current project grant. The executor
// supplies a publication's content and expected head, never its repo or branch.
func appPublishingScope(q *Request, b *contract.PublishingAppRequest) (appPublishingGrant, error) {
	var g appPublishingGrant
	c, err := commandOf(q, b.HostId, b.ExecutionId, b.CommandId, "Publisher command rejected")
	if err != nil {
		return g, err
	}
	hostJob := c.Kind == string(contract.CommandKindPublishing)
	if c.Status != "accepted" && c.Status != "started" &&
		!(hostJob && c.Status == "pending" && isTrue(c.HandedOut)) {
		return g, fail(409, "Publisher command is inactive")
	}
	op := &g.op
	op.Action, op.Base, op.Head = b.Action, "main", deref(b.ExpectedHeadSha)
	op.Title, op.Body, op.Description, op.Lease = deref(b.Title), deref(b.Body), deref(b.Description), deref(b.Lease)
	op.Replaces, op.ReleaseNow = deref(b.Replaces), b.ReleaseNow != nil
	recovery := op.Action == projectpublisher.RepublishDraft
	push := projectpublisher.PushAction(op.Action)
	if recovery {
		op.Number = valueOr(b.Number)
	} else if op.Lease != "" || b.Number != nil {
		return g, fail(403, "Use project-publishing rebase recovery on the existing PR; read its live status first")
	}
	artifactID, projectID, reviewCommand := deref(b.ArtifactId), c.ProjectID, ""
	g.request = deref(b.RequestId)
	var e agentExecution
	var person *Person
	var start contract.StartPayload
	var payload contract.PublishingCommandPayload
	relay := false
	if b.PackArtifactId != nil && (b.HostId == projectpublisher.Executor || !push) {
		return g, fail(400, "Publishing pack is only allowed for a remote draft")
	}
	remotePush := b.HostId != projectpublisher.Executor && push
	if remotePush && !hostJob {
		if !recovery && b.PackArtifactId == nil && strings.TrimSpace(g.request) == "" {
			return g, fail(400, "Remote draft requires a requestId or its verified publishing pack")
		}
		if err := acquireTxLock(q, "execution:"+b.ExecutionId); err != nil {
			return g, err
		}
	}
	switch contract.CommandKind(c.Kind) {
	case contract.CommandKindStart, contract.CommandKindInput:
		// A corrected description leaves its receipt only: an unsettled intent would hold the recovery of a lost run.
		g.directMutation = op.Action != "status" && op.Action != "capabilities" && op.Action != projectpublisher.EditBody
		e, err = getExecution(q, c.ExecutionID)
		if err != nil {
			return g, err
		}
		if json.Unmarshal(c.Payload, &start) != nil || c.SessionID == "" || e.SessionID != c.SessionID ||
			(start.Branch != nil && !*start.Branch) {
			return g, fail(403, "Publisher start requires a writable managed branch")
		}
		if op.Action != "status" && op.Action != "capabilities" {
			var flight contract.ProjectExecution
			if isTrue(start.ReadOnly) || json.Unmarshal(start.Project["execution"], &flight) != nil || !isTrue(flight.Forge) {
				return g, fail(403, "Execution start does not grant publishing")
			}
		}
		projectID = firstString(e.dispatchProject(), e.ProjectID, deref(start.ProjectId))
		if (c.ProjectID != "" && c.ProjectID != projectID) || (start.ProjectId != nil && *start.ProjectId != projectID) {
			return g, fail(403, "Publisher start project binding changed")
		}
		g.source, reviewCommand = e.ID, c.ID
	case contract.CommandKindPublishing:
		if b.HostId != projectpublisher.Executor {
			return g, fail(403, "Publishing host commands require the PDS18 executor")
		}
		if json.Unmarshal(c.Payload, &payload) != nil || payload.Action != b.Action || payload.ProjectId != projectID ||
			payload.BaseBranch != op.Base || op.Lease != deref(payload.Lease) {
			return g, fail(403, "Publishing command does not match the repository operation")
		}
		relay = payload.PackArtifactId != nil
		if relay && (b.HostId != projectpublisher.Executor || !push || deref(payload.SourceExecutionId) == "") {
			return g, fail(403, "Publishing pack command is outside its relay scope")
		}
		if payload.ExpectedHeadSha != nil && *payload.ExpectedHeadSha != op.Head {
			return g, fail(403, "Publishing command head changed")
		}
		job, err := getExecution(q, c.ExecutionID)
		if err != nil {
			return g, err
		}
		person = q.peopleSnapshot().person(job.DirectedBy)
		if !mayAccessProjectID(person, projectID) {
			return g, fail(403, "Operator no longer has publishing project access")
		}
		g.source, g.request = deref(payload.SourceExecutionId), payload.RequestId
		op.Branch, op.Title, op.Body, op.Description, op.KeepBranch = deref(payload.Branch), deref(payload.Title), deref(payload.Body), deref(payload.Description), isTrue(payload.KeepBranch)
		if payload.Number != nil {
			op.Number = *payload.Number
		}
		if recovery && (!relay || valueOr(b.Number) != op.Number || deref(b.ArtifactId) != deref(payload.ArtifactId)) {
			return g, fail(403, "Publishing relay recovery binding changed; read the existing PR status")
		}
		artifactID = deref(payload.ArtifactId)
	default:
		return g, fail(403, "Publisher command kind rejected")
	}
	settings, prefix, err := loadPublishingSettings(q, projectID)
	if err != nil {
		return g, err
	}
	ref, ok := forgeSelectedRepoRef(settings.runSettings, b.HostId)
	if settings.Execution == nil || !settings.Execution.Forge || !ok || !projectpublisher.Serves(projectID, ref) {
		return g, fail(403, "Project does not grant the repository publisher")
	}
	if hostJob && (payload.Provider != ref.Provider || payload.Host != ref.Host || !strings.EqualFold(payload.Repo, ref.Slug)) {
		return g, fail(403, "Publishing command does not match the repository operation")
	}
	g.project, g.ref, op.Repo = projectID, ref, projectpublisher.OperationRepo(ref)
	if !slices.Contains([]string{"capabilities", "status", "publish_draft", projectpublisher.RepublishDraft, "record_code_review", "mark_ready", projectpublisher.EditBody, "request_merge", "cancel_merge_request", projectpublisher.ClosePR}, op.Action) ||
		(op.Head != "" && !forgeSHAPattern.MatchString(op.Head)) || op.Number < 0 ||
		(op.Lease != "" && !forgeSHAPattern.MatchString(op.Lease)) ||
		((remotePush || relay) && (op.Head == "" || strings.TrimSpace(op.Title) == "")) {
		return g, fail(400, "Invalid publishing action or head")
	}
	op.MergeMethod = "squash"
	if settings.Integration != nil && settings.Integration.MergeMethod != "" {
		op.MergeMethod = settings.Integration.MergeMethod
	}
	if (b.MergeMethod != nil && *b.MergeMethod != op.MergeMethod) || (hostJob && payload.MergeMethod != op.MergeMethod) {
		return g, fail(403, "Merge method differs from project integration policy")
	}
	if op.Action == "request_merge" && (settings.Integration == nil || settings.Integration.Mode != "pr" ||
		!settings.Integration.AutoMerge || (hostJob && !payload.AutoMerge)) {
		return g, fail(403, "Project auto-merge not granted")
	}
	if err := checkAppPublishingSourceRoute(q, ref, b.HostId, hostJob); err != nil {
		return g, err
	}
	if b.HostId != projectpublisher.Executor || relay {
		online, err := publishingOnlineHosts(q)
		if err != nil {
			return g, err
		}
		if !publishingAppHostReady(q, online, projectID) {
			return g, fail(409, "Repository App publisher route on PDS18 is unavailable")
		}
		packCapability := projectpublisher.DraftPackReuseCapability
		if recovery {
			packCapability = projectpublisher.PackReuseCapability
		}
		g.packReuseReady = slices.ContainsFunc(online, func(h publishingHostView) bool {
			return h.id == projectpublisher.Executor && contract.HasCapability(h.caps, packCapability)
		})
		g.packChainReady = slices.ContainsFunc(online, func(h publishingHostView) bool {
			return h.id == projectpublisher.Executor && contract.HasCapability(h.caps, projectpublisher.PackChainCapability)
		})
	}
	if op.Action == projectpublisher.ClosePR {
		allowed, err := mayRetirePublishingBranch(q, person, payload)
		if err != nil {
			return g, err
		}
		if !hostJob || !allowed || deref(payload.Prefix) != prefix || op.Number <= 0 ||
			!contract.ValidPublishingSHA(op.Head) || !validForgeBranch(op.Branch) ||
			!projectpublisher.ManagedCloseBranch(op.Branch, prefix, op.Base) {
			return g, fail(403, "Publishing close is outside the authorized managed branch")
		}
		if err := checkPublishingRetirementOwner(q, projectID, prefix, op.Branch, ref, payload.RequestId); err != nil {
			return g, err
		}
		op.Prefix = prefix
		op.RetirementStep, op.ProviderRepositoryID, op.HygieneRequestState =
			deref(payload.HygieneStep), valueOr(payload.HygieneRepositoryId), deref(payload.HygieneRequestState)
		if op.RetirementStep == projectpublisher.ConfirmBranchCleanup {
			if err := requireBranchCleanupReceipt(q, projectID, prefix, op.Branch, op.Head, ref, op.Number); err != nil {
				return g, err
			}
		}
		return g, nil
	}

	// The coordinator already authorized this operator's veto. An open PR can outlive its session or task.
	if hostJob && op.Action == "cancel_merge_request" && deref(payload.SourceExecutionId) == "" {
		if op.Branch != "" && !validForgeBranch(op.Branch) {
			return g, fail(400, "Publishing branch invalid")
		}
		return g, nil
	}
	if !hostJob {
		op.Branch = prefix + "/" + contract.WorkspaceSession(c.SessionID, deref(start.WorkspaceKey))
	} else if g.source != "" {
		e, err = getExecution(q, g.source)
	} else if !push && op.Action != "record_code_review" {
		e, err = appBranchExecution(q, prefix, op.Branch)
		g.source = e.ID
	}
	if err != nil {
		return g, err
	}
	if e.ID == "" || e.SessionID == "" || firstString(e.dispatchProject(), e.ProjectID) != projectID ||
		!validForgeBranch(op.Branch) || (hostJob && op.Branch != publicationExecutionBranch(prefix, e)) {
		return g, fail(403, "Publishing source does not match the managed branch")
	}
	session, err := sessionByID(q, e.SessionID)
	if err != nil {
		return g, err
	}
	if session.ProjectID != projectID || (session.Branch != nil && !*session.Branch) ||
		session.ArchivedAt != nil || session.DirectorAccessRevokedAt != nil ||
		(op.Action != "status" && op.Action != "capabilities" && session.Access == "read") {
		return g, fail(403, "Publishing requires a writable session branch")
	}
	if !relay && (!hostJob || push || op.Action == "record_code_review") && deref(e.HostID) != b.HostId {
		return g, fail(403, "Publishing source is not on the calling host")
	}
	if !hostJob || op.Action == "record_code_review" || relay {
		if e.State != "running" || e.unconfirmed() || isTrue(e.StopRequested) || isTrue(e.TaskStopRequested) {
			return g, fail(409, "Publishing requires an active source execution")
		}
		holder := q.host.Holder
		if relay {
			h, err := hostRecordByID(q, deref(e.HostID))
			if err != nil {
				return g, err
			}
			if h == nil || h.removed() || deref(h.Holder) == "" {
				return g, fail(403, "Publishing source host is unavailable")
			}
			holder = *h.Holder
		}
		actor, err := forgeResolveActor(q, e, projectID, holder)
		if err != nil {
			return g, err
		}
		if !hostJob {
			person = actor
		}
		if relay && (person == nil || person.Email != actor.Email) {
			return g, fail(403, "Publishing relay actor changed")
		}
	}
	g.person = person
	if op.Action == "mark_ready" || op.Action == "request_merge" {
		// A command that names no run is a person's request; e is then only the run that owns the branch.
		byPerson := hostJob && deref(payload.SourceExecutionId) == ""
		if err := checkTaskMerge(q, op.Action, projectID, ref.Slug, op.Number, op.Branch, publishingTask(e, session)); err != nil &&
			!(byPerson && errors.Is(err, errEndedTaskMerge)) {
			return g, err
		}
	}
	if op.ReleaseNow {
		if hostJob || op.Action != "mark_ready" {
			return g, fail(403, "releaseNow is for a run that marks its own change ready")
		}
		if err := checkReleaseNow(q, person, projectID, ref.Slug, op.Branch, *b.ReleaseNow); err != nil {
			return g, err
		}
	}
	if op.Action != "status" && op.Action != "capabilities" {
		if !hostJob || deref(payload.SourceExecutionId) != "" {
			g.writerSession = session.ID
			op.TaskID = publishingTask(e, session)
			if err := checkCurrentPublishingSession(q, projectID, op.TaskID, g.writerSession); err != nil {
				return g, err
			}
		}
		dispatch, err := executionGetAs[dispatchExecution](q, e.ID)
		if err != nil {
			return g, err
		}
		if !publishes(&dispatch) {
			return g, fail(403, "Execution is not authorized to publish")
		}
	}
	profile, _ := profileOf(e.AgentConfig)
	if fleetDesigner(projectID, profile.ID) || (len(settings.Execution.Profiles) != 0 && !slices.Contains(settings.Execution.Profiles, profile.ID)) {
		return g, fail(403, "Execution profile is not granted publishing access")
	}
	frozen, pinnedPrefix, err := forgeProjectSettings(q, e, projectID)
	if err != nil {
		return g, err
	}
	pinnedRef, ok := forgeSelectedRepoRef(frozen, deref(e.HostID))
	if !ok || !projectpublisher.Serves(projectID, pinnedRef) || pinnedPrefix != prefix || frozen.Execution == nil || !frozen.Execution.Forge ||
		(len(frozen.Execution.Profiles) != 0 && !slices.Contains(frozen.Execution.Profiles, profile.ID)) {
		return g, fail(403, "Repository publisher is not granted by the execution snapshot")
	}
	admission := *q
	admission.person = person
	if err := checkPublishingDesign(&admission, projectID, e, op.Action, op.Head, ref); err != nil {
		return g, err
	}
	taskID := firstString(e.TaskID, session.TaskID)
	owningTask := taskID != "" && (session.TaskID == "" || session.TaskID == taskID)
	if remotePush && owningTask {
		g.packTask, g.packWorkspace, g.packSession = taskID, "/"+strings.TrimPrefix(op.Branch, prefix+"/"), e.SessionID
		if e.Dispatch != nil {
			g.packWorkspaceKey = deref(e.Dispatch.WorkspaceKey)
		}
	}
	if recovery {
		if !forgeSHAPattern.MatchString(op.Head) || !forgeSHAPattern.MatchString(op.Lease) || op.Head == op.Lease ||
			op.Number <= 0 || strings.TrimSpace(g.request) == "" || (b.ArtifactId != nil &&
			(!forgeArtifactPattern.MatchString(artifactID) || len(artifactID) > 200 || strings.Contains(artifactID, ".."))) {
			return g, fail(400, "Rebase recovery requires the PR number, both exact heads, requestId and a valid artifactId when supplied; read the existing PR status")
		}
		if !owningTask {
			return g, fail(403, "Rebase recovery requires the owning task session; contact the orchestrator")
		}
		if err := checkAppRepublish(q, session, projectID, op, taskID, artifactID); err != nil {
			return g, err
		}
		g.recoveryArtifact = artifactID
	}
	if op.Action == "record_code_review" {
		if reviewCommand == "" {
			cs, err := q.db().CommandsOfExecution(q.ctx(), &g.source)
			if err != nil {
				return g, err
			}
			for _, cmd := range cs {
				if (cmd.Kind == "start" || cmd.Kind == "input") && (cmd.Status == "accepted" || cmd.Status == "started") {
					reviewCommand = cmd.ID
				}
			}
		}
		if reviewCommand == "" {
			return g, fail(409, "Review source command is unavailable")
		}
		g.review = contract.ForgeReviewRequest{HostId: b.HostId, ExecutionId: g.source, CommandId: reviewCommand, AgentToolKey: b.AgentToolKey,
			Repo: ref.Slug, Provider: &ref.Provider, Host: &ref.Host, Branch: op.Branch, HeadSha: op.Head, ArtifactId: artifactID,
			Description: op.Description, GithubActor: projectpublisher.Actor, RequestId: optStr(g.request), SourceExecutionId: &g.source}
	}
	return g, nil
}

// checkReleaseNow admits the label release:now for the repair of a known break: an open Problem that is older than the run
// that first published the change. So neither a commit text nor a Problem raised by the same work passes the gathering.
func checkReleaseNow(q *Request, person *Person, project, repo, branch, code string) error {
	const other = ". Nothing was changed. Call mark_ready without releaseNow, and ask a person with full access for publishing_release_start after the merge if this cannot wait"
	if !problemCodePattern.MatchString(code) {
		return fail(400, "releaseNow takes the number of the open Problem that this change repairs, as P-123"+other)
	}
	seq, _ := strconv.ParseInt(strings.TrimPrefix(code, "P-"), 10, 64)
	p, err := q.db().ProblemBySeq(q.ctx(), seq)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && p.ProjectID != nil && !mayAccessProjectID(person, *p.ProjectID) {
		return fail(404, "There is no Problem "+code+other)
	}
	if err != nil {
		return err
	}
	if p.State != "open" {
		return fail(409, code+" is closed"+other)
	}
	wrote, err := q.db().ChangeFirstRunStart(q.ctx(), db.ChangeFirstRunStartParams{ProjectID: project, Target: "publishing:" + repo, Branch: branch})
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(409, "Fleet has no record of the run that wrote this change"+other)
	}
	if err == nil && !p.OpenedAt.Before(wrote.Time) {
		err = fail(409, code+" is younger than the run that wrote this change"+other)
	}
	return err
}

func publicationExecutionBranch(prefix string, e agentExecution) string {
	var key string
	if e.Dispatch != nil {
		key = deref(e.Dispatch.WorkspaceKey)
	}
	return prefix + "/" + contract.WorkspaceSession(e.SessionID, key)
}

func appBranchExecution(q *Request, prefix, branch string) (agentExecution, error) {
	var none agentExecution
	sid, ok := strings.CutPrefix(branch, prefix+"/")
	if !ok || sid == "" || strings.Contains(sid, "/") {
		return none, fail(403, "Repository App publication requires a managed branch")
	}
	if i := strings.LastIndexByte(sid, '-'); i >= 0 && len(sid)-i == 65 {
		sid = sid[:i]
	}
	es, err := executionsAs[agentExecution](q, &sid)
	if err != nil {
		return none, err
	}
	for i := len(es) - 1; i >= 0; i-- {
		if deref(es[i].HostID) != "" && publicationExecutionBranch(prefix, es[i]) == branch {
			return es[i], nil
		}
	}
	return none, nil
}

func checkAppPublishingSourceRoute(q *Request, ref contract.RepoRef, hostID string, hostJob bool) error {
	// A running PDS18 execution talks to the local publisher, which verifies its
	// installation on the operation. Poll readiness can lag the publisher.
	if hostID == projectpublisher.Executor && !hostJob {
		return nil
	}
	row, err := q.db().HostObservationOf(q.ctx(), hostID)
	if err != nil {
		return err
	}
	var obs hostPollObservationPayload
	if json.Unmarshal(row.Payload, &obs) != nil || obs.Capabilities == nil ||
		!publishingHostHasRoute(*obs.Capabilities, ref, hostID, true) ||
		(hostID == projectpublisher.Executor && !publishingAppLoginAvailable(obs.ForgeLogins)) {
		return fail(409, "Host has no verified repository App route")
	}
	return nil
}

// publishingAppHostReady: the repository App publisher on PDS18 can serve a publishing call. A drain or update of
// PDS18 does not change it: an update blocks only new placement there (RefusalHostUpdating), never the publishing
// calls of tasks already running, which keep publishing through the drain.
func publishingAppHostReady(q *Request, online []publishingHostView, project string) bool {
	return slices.ContainsFunc(online, func(h publishingHostView) bool {
		return h.id == projectpublisher.Executor && hostHolderAllowsProject(q, h.holder, project) &&
			publishingAppExecutorReady(h.caps) && publishingAppLoginAvailable(h.forgeLogins)
	})
}

func publishingAppLoginAvailable(logins *[]contract.ForgeLogin) bool {
	return publishingForgeLoginRank(logins, projectpublisher.Mode, projectpublisher.Host) < publishingLoginFailed
}

func publishingAppExecutorReady(caps []string) bool {
	return contract.HasCapability(caps, projectpublisher.Capability) &&
		contract.HasCapability(caps, projectpublisher.SourceCapability)
}

func lastAppPackBase(q *Request, g appPublishingGrant, offer *projectpublisher.PackOffer) error {
	base, err := q.db().LastAppPackBase(q.ctx(), db.LastAppPackBaseParams{
		TaskID: ptr(g.packTask), SessionID: ptr(g.packSession), MediaType: projectpublisher.PackMediaType, WorkspaceKey: g.packWorkspaceKey,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	e, err := getExecution(q, base.ExecutionID)
	if err != nil {
		return err
	}
	if publicationExecutionBranch("", e) == g.packWorkspace {
		offer.BaseArtifact = base.ID
		offer.BaseHead = projectpublisher.PackHead(base.Name)
	}
	return nil
}

// queueAppPack holds the publishing and source execution locks. A task's draft
// request keeps one relay across turns on the managed branch.
func queueAppPack(q *Request, g appPublishingGrant, packID string) (string, error) {
	if g.source == "" || g.person == nil || (packID != "" && !artifactIDPattern.MatchString(packID)) {
		return "", fail(400, "Invalid publishing pack binding")
	}
	op := g.op
	recovery := op.Action == projectpublisher.RepublishDraft
	cmdID := appPackCommandID(g.source, firstString(g.request, packID))
	if recovery {
		cmdID = appPackCommandID(g.packTask+"\x00"+op.Branch, g.request)
	}
	id, err := existingAppPackRelay(q, g, cmdID)
	if err != nil || id != "" {
		return id, err
	}
	explicitPack := packID != ""
	if !explicitPack {
		if recovery {
			return "", appPackState(projectpublisher.PackRequired)
		}
		packID = projectpublisher.DraftPackID(g.source, g.request)
	}
	x, err := artifactRow(withTx(q), q.app, packID)
	if err != nil {
		var unavailable *HTTPError
		if errors.As(err, &unavailable) && unavailable.Code == 404 {
			if explicitPack {
				return "", appPackState(projectpublisher.PackUnreserved)
			}
			return "", appPackState(projectpublisher.PackRequired)
		}
		return "", err
	}
	if x.ID != packID || deref(x.ProjectID) != g.project || deref(x.ExecutionID) == "" ||
		x.MediaType != projectpublisher.PackMediaType || x.Name != "publishing-"+op.Head+".pack" || x.Size <= 0 {
		return "", fail(403, "Publishing pack does not match the source execution and head")
	}
	packSource := deref(x.ExecutionID)
	requestBoundPack := strings.HasPrefix(packID, projectpublisher.DraftPackPrefix)
	if !recovery && requestBoundPack &&
		packID != projectpublisher.DraftPackID(packSource, g.request) {
		return "", fail(403, "Publishing pack belongs to another draft request")
	}
	if packSource != g.source {
		if g.packTask == "" || strings.TrimSpace(g.request) == "" || deref(x.TaskID) != g.packTask {
			return "", fail(403, "Publishing pack does not match the owning task session and workspace")
		}
		prior, err := getExecution(q, packSource)
		if err != nil {
			return "", err
		}
		if prior.SessionID != g.packSession || publicationExecutionBranch("", prior) != g.packWorkspace ||
			firstString(prior.dispatchProject(), prior.ProjectID) != g.project ||
			(prior.TaskID != "" && prior.TaskID != g.packTask) {
			return "", fail(403, "Publishing pack does not match the owning task session and workspace")
		}
		if !recovery && !requestBoundPack {
			matches, err := q.db().LegacyDraftRequestMatches(q.ctx(), db.LegacyDraftRequestMatchesParams{
				ExecutionID: &packSource, RequestID: g.request, HeadSha: op.Head, Title: op.Title, Body: op.Body,
			})
			if err != nil {
				return "", err
			}
			if !matches {
				return "", fail(403, "Legacy publishing pack has no unambiguous retained draft request")
			}
		}
	}
	switch x.State {
	case "stored":
	case "pending", "verifying", "copying":
		if !explicitPack {
			// The executor can recover the reservation from its transfer journal.
			return "", appPackState(projectpublisher.PackRequired)
		}
		return "", appPackState(projectpublisher.PackPending)
	default:
		return "", fail(409, "Publishing pack could not be stored. Read live status and resolve the transfer failure before staging another pack")
	}
	if x.DerivedFrom != nil && !g.packChainReady {
		return "", fail(409, "PDS18 executor cannot restore the publishing pack chain")
	}
	if x.DerivedFrom != nil {
		parent, err := artifactRow(q.ctx(), q.app, *x.DerivedFrom)
		if err != nil {
			return "", err
		}
		if err := verifyPublishingPackParent(q, x, parent); err != nil {
			return "", err
		}
	}
	if packSource != g.source && !g.packReuseReady {
		return "", fail(409, "PDS18 executor has not advertised verified pack reuse. Wait for the updated relay and read live status before retrying")
	}
	payload := contract.PublishingCommandPayload{
		Action: op.Action, RequestId: g.request, ProjectId: g.project, Provider: g.ref.Provider, Host: g.ref.Host,
		Repo: g.ref.Slug, Branch: &op.Branch, BaseBranch: op.Base, MergeMethod: op.MergeMethod,
		ExpectedHeadSha: &op.Head, SourceExecutionId: &g.source, Title: &op.Title, Body: &op.Body,
		PackArtifactId: &packID, Lease: optStr(op.Lease), ArtifactId: optStr(g.recoveryArtifact),
	}
	if op.Number > 0 {
		payload.Number = &op.Number
	}
	sub := *q
	sub.person = g.person
	return cmdID, insertPublishingCommand(&sub, projectpublisher.Executor, cmdID, payload)
}

func existingAppPackRelay(q *Request, g appPublishingGrant, cmdID string) (string, error) {
	c, err := commandGet(q, cmdID)
	if err == nil {
		return cmdID, matchAppPackRelay(c, g)
	}
	if !errors.Is(err, errNotFound) {
		return "", err
	}
	if g.packTask == "" || strings.TrimSpace(g.request) == "" {
		return "", nil
	}
	// Check the owning workspace's earlier source-keyed relays independently
	// of any pack supplied here. Initial drafts retain that key for rollback.
	prior, err := executionsAs[agentExecution](q, &g.packSession)
	if err != nil {
		return "", err
	}
	var found string
	for _, e := range prior {
		if deref(e.HostID) == "" || (e.TaskID != "" && e.TaskID != g.packTask) ||
			publicationExecutionBranch("", e) != g.packWorkspace {
			continue
		}
		id := appPackCommandID(e.ID, g.request)
		if id == cmdID {
			continue
		}
		c, err := commandGet(q, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		if found != "" {
			return "", fail(409, "Multiple legacy publishing relays share this request. Read live PR status")
		}
		if err := matchAppPackRelay(c, g); err != nil {
			return "", err
		}
		found = id
	}
	return found, nil
}

func matchAppPackRelay(c agentCommand, g appPublishingGrant) error {
	op := g.op
	var old contract.PublishingCommandPayload
	if json.Unmarshal(c.Payload, &old) != nil || c.HostID != projectpublisher.Executor || c.Kind != string(contract.CommandKindPublishing) ||
		old.Action != op.Action || old.ProjectId != g.project || old.RequestId != g.request ||
		old.Provider != g.ref.Provider || old.Host != g.ref.Host || old.Repo != g.ref.Slug || old.BaseBranch != op.Base ||
		(g.packTask == "" && deref(old.SourceExecutionId) != g.source) ||
		deref(old.PackArtifactId) == "" || deref(old.ExpectedHeadSha) != op.Head || deref(old.Branch) != op.Branch ||
		deref(old.Title) != op.Title || deref(old.Body) != op.Body || deref(old.Lease) != op.Lease ||
		valueOr(old.Number) != op.Number || deref(old.ArtifactId) != g.recoveryArtifact {
		return fail(409, "Publishing request already binds a different draft")
	}
	return nil
}

func appPackCommandID(scope, request string) string {
	return fmt.Sprintf("publishing-pack-%x", sha256.Sum256([]byte(scope+"\x00"+request)))
}

func appPackResult(q *Request, cmdID string) (contract.PublishingAppReply, error) {
	var reply contract.PublishingAppReply
	// The host relay has its own bounded push and reports later. Keep each read within the host outbox deadline.
	ch, cleanup := publishingRegisterWaiter(cmdID)
	defer cleanup()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		out, err := appPackReadback(q, cmdID)
		if err != nil {
			return reply, err
		}
		if len(out.result) > 0 && out.outcome == "completed" {
			reply.Result = out.result
			return reply, nil
		}
		if out.outcome == "failed" {
			reply.Error = ptr(firstString(out.errMsg, "Repository App draft unconfirmed; inspect live status before retry"))
			return reply, nil
		}
		select {
		case <-ch:
			ch = nil // a terminal receipt can precede its publishing record
		case <-timer.C:
			reply.Pending = ptr(true)
			return reply, nil
		case <-q.ctx().Done():
			return reply, q.ctx().Err()
		}
	}
}

func appPackReadback(q *Request, cmdID string) (publishingCmdOutcome, error) {
	pubMu.Lock()
	out := pubCmdOutcomes[cmdID]
	pubMu.Unlock()
	if out.reported {
		return out, nil
	}
	out = publishingCmdOutcome{}
	d := connDB(q.ctx(), q.app)
	row, err := d.CommandByID(q.ctx(), cmdID)
	if err != nil {
		return out, err
	}
	command, err := commandOfRow(row)
	if err != nil {
		return out, err
	}
	switch command.Status {
	case "completed", "failed", "stopped":
	default:
		return out, nil
	}
	relayed, _ := jsonAs[contract.PublishingCommandPayload](command.Payload)
	raw, err := d.AuditAppPackResult(q.ctx(), db.AuditAppPackResultParams{
		Target: "publishing:" + relayed.Repo, ProjectID: relayed.ProjectId, CommandID: cmdID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if command.Status == "stopped" {
			out.outcome = "failed"
		}
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var record contract.PublishingHostRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return out, err
	}
	if deref(record.Error) != "" {
		return publishingCmdOutcome{outcome: "failed", errMsg: *record.Error}, nil
	}
	return publishingCmdOutcome{outcome: "completed", result: record.Result}, nil
}

func checkAppRepublish(q *Request, writer agentSession, project string, op *projectpublisher.Operation, taskID, artifactID string) error {
	number := strconv.FormatInt(op.Number, 10)
	owned, err := q.db().AuditFleetRepublishOwned(q.ctx(), db.AuditFleetRepublishOwnedParams{
		ProjectID: project, Target: "publishing:" + op.Repository(), TaskID: taskID, Branch: op.Branch, Number: number, StatusProof: true,
	})
	if err != nil {
		return err
	}
	if !owned {
		return fail(403, "Rebase recovery requires this task's existing published PR and branch; resume its owning workspace or contact the orchestrator")
	}
	if err := checkAppPublishingVeto(q, project, op); err != nil {
		return err
	}
	if artifactID == "" {
		if _, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
			TaskID: taskID, ProjectID: project, Repo: op.Repository(), Host: projectpublisher.Host,
			Branch: op.Branch, HeadSha: op.Lease, Number: number,
		}); errors.Is(err, pgx.ErrNoRows) {
			// A push Fleet authorized can land without its publication receipt; a retained
			// authorization of exactly this head, task, PR and branch still binds it.
			observed, obsErr := q.db().AuditDraftHeadAuthorized(q.ctx(), db.AuditDraftHeadAuthorizedParams{
				ProjectID: project, TaskID: taskID, Branch: op.Branch, Number: number, HeadSha: op.Lease,
			})
			if obsErr != nil {
				return obsErr
			}
			if !observed {
				return fail(409, "Draft rebase recovery requires a recorded publication of the current head")
			}
		} else if err != nil {
			return err
		}
		// The publisher must enforce draft state at the leased push. An older
		// publisher rejects this operation because its request decoder is strict.
		op.DraftOnly = true
		return nil
	}
	art, err := artifactRow(withTx(q), q.app, artifactID)
	if err != nil {
		return err
	}
	if art.State != "stored" || art.Role == "example" || deref(art.ProjectID) != project ||
		deref(art.TaskID) != taskID || deref(art.ExecutionID) == "" {
		return fail(403, "Rebase recovery needs a stored exact-head review from this task; save or retrieve its review before retrying")
	}
	content, err := artifactBytes(withTx(q), q.app, art.ID, 1<<20)
	if err != nil {
		return err
	}
	if !passingRepublishReview(string(content), op.Head) {
		return fail(409, "Rebase recovery requires a passing review with head_sha and a Verdict section; save exact-head approval before retrying")
	}
	reviewer, err := getExecution(q, deref(art.ExecutionID))
	if err != nil {
		return err
	}
	if err := republishReviewedIndependently(q, writer, reviewer, op); err != nil {
		return err
	}
	return verifyPipelineReviewEvidence(q, reviewer, taskID, op.Head, string(content))
}

const republishSelfReviewRefusal = "Rebase recovery requires a passing review from an independent reviewer; this artifact comes from the writer or another session that is not a reviewer."

// republishReviewedIndependently: rebase-recovery evidence comes from an independent branchless reviewer
// session running a non-publishing reviewer profile, never the writer or another writing session.
func republishReviewedIndependently(q *Request, writer agentSession, review agentExecution, op *projectpublisher.Operation) error {
	if !independentReviewIdentity(review, "", writer.ID) {
		return fail(409, republishSelfReviewRefusal)
	}
	reviewer, err := sessionByID(q, review.SessionID)
	if err != nil {
		return fail(403, "Review session unavailable")
	}
	if reviewer.Branch == nil || *reviewer.Branch || !reviewerProfile(q, &reviewer) {
		return fail(409, republishSelfReviewRefusal)
	}
	if detachedReview(&reviewer) {
		if binding := reviewer.ReviewRecovery; binding != nil &&
			(reviewer.CreatedBySessionID != writer.ID || reviewer.ReviewHead != op.Head ||
				binding.Branch != op.Branch || binding.Number != op.Number || binding.Lease != op.Lease) {
			return fail(409, "The recovery review belongs to a different candidate or PR binding")
		}
		return nil
	}
	independent, err := pipelineReviewStep(q, review, op.Head, op.Branch)
	if err != nil {
		return err
	}
	if !independent {
		return fail(409, republishSelfReviewRefusal)
	}
	return nil
}

const appRecoveryLock = "publishing:fleet"

// fenceAppRecovery runs inside the same transaction and lock as the durable hold.
func fenceAppRecovery(q *Request, op projectpublisher.Operation, authorize func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error)) (string, error) {
	op.Action = projectpublisher.FenceRecovery
	out, err := authorize(q.ctx(), op)
	if err != nil && err.Error() == "publisher-operation-invalid" {
		// Preserve legacy cancellation; only the completed provider receipt is evidence of a veto.
		return "", nil
	}
	var result struct {
		Fenced bool   `json:"fenced"`
		Branch string `json:"branch"`
	}
	if err != nil || json.Unmarshal(out.Result, &result) != nil || !result.Fenced || result.Branch == "" {
		return "", fail(409, "Publisher recovery fence unconfirmed; read PR status before retrying the merge veto")
	}
	return result.Branch, nil
}

// The hold and the provider mutation must refer to the same current PR.
func bindAppMergeTarget(ctx context.Context, q *Request, project string, op *projectpublisher.Operation, authorize func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error)) error {
	err := resolveAppMergeTarget(ctx, op, authorize)
	// An old mediator retains its existing merge route and checks the known branch or number.
	if err != nil && err.Error() != "publisher-operation-invalid" {
		return err
	}
	return checkAppPublishingVeto(q, project, op)
}

func resolveAppMergeTarget(ctx context.Context, op *projectpublisher.Operation, authorize func(context.Context, projectpublisher.Operation) (projectpublisher.Reply, error)) error {
	lookup := *op
	lookup.Action = projectpublisher.ResolveMergeTarget
	out, err := authorize(ctx, lookup)
	if err != nil {
		if err.Error() == projectpublisher.MergeTargetConflict {
			return fail(409, projectpublisher.MergeTargetConflict)
		}
		return err
	}
	var live struct {
		Number int64  `json:"number"`
		Branch string `json:"branch"`
		Head   string `json:"headSha"`
	}
	if json.Unmarshal(out.Result, &live) != nil || live.Number <= 0 || !forgeSHAPattern.MatchString(live.Head) ||
		live.Branch != op.Branch || (op.Number != 0 && op.Number != live.Number) || (op.Head != "" && op.Head != live.Head) {
		return fail(409, "Current merge target could not be bound; read PR status before retrying")
	}
	op.Number, op.Head = live.Number, live.Head
	return nil
}

func checkAppPublishingVeto(q *Request, project string, op *projectpublisher.Operation) error {
	var number string
	if op.Number > 0 {
		number = strconv.FormatInt(op.Number, 10)
	}
	vetoed, err := publishingVetoed(q, project, op.Repository(), number, op.Branch)
	if err != nil {
		return err
	}
	if vetoed {
		return fail(409, "Delivery is on hold after a merge veto; ask the orchestrator to resume delivery")
	}
	return nil
}

// passingRepublishReview: the review report's header names head and its verdict is Pass (reviewVerdict).
func passingRepublishReview(content, head string) bool {
	if !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
		return false
	}
	reviewed, verdict := reviewVerdict(content)
	return reviewed == head && verdict == reviewPass
}

const (
	reviewPass = "pass"
	reviewFail = "fail"
)

// reviewVerdict reads a review report's header and verdict instead of references in its findings: the
// head of its first "head_sha:" line, and the verdict of its first "## Verdict" section (heading in any case,
// "## Verdict: Pass" inline too). The verdict is the first non-empty line of the section, without Markdown
// emphasis, starting with Pass or Fail followed by its end, ".", ":" or a spaced dash; otherwise "" (unreadable).
// Lines inside code fences are quoted material, never the header or the verdict.
func reviewVerdict(content string) (head, verdict string) {
	head, verdict, _ = reviewVerdictDetail(content)
	return head, verdict
}

func reviewVerdictDetail(content string) (head, verdict, summary string) {
	headed, inVerdict, fenced := false, false, false
	for line := range strings.Lines(content) {
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "*_`"))
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if inVerdict {
			v := verdictWord(lower)
			return head, v, verdictSummary(line, v)
		}
		if sha, ok := strings.CutPrefix(lower, "head_sha:"); ok && !headed {
			head, headed = strings.Trim(strings.TrimSpace(sha), "`*_ "), true
			continue
		}
		heading := strings.NewReplacer("*", "", "_", "", "`", "").Replace(lower)
		if rest, ok := strings.CutPrefix(heading, "## verdict"); ok && (rest == "" || rest[0] == ':') {
			if rest = strings.TrimSpace(strings.TrimPrefix(rest, ":")); rest != "" {
				v := verdictWord(rest)
				rawRest := line
				if idx := strings.Index(line, ":"); idx >= 0 {
					rawRest = strings.TrimSpace(line[idx+1:])
				}
				return head, v, verdictSummary(rawRest, v)
			}
			inVerdict = true
		}
	}
	return head, "", ""
}

// earlierFinding: "F1 closed", also in a list, with a level tag, colon or dash before the mark. The title of a new finding can
// begin with the same word ("F4: closed tabs"), so the mark must end the line or be followed by punctuation or "by".
var earlierFinding = regexp.MustCompile(`(?i)^(?:(?:[-*]|[0-9]+\.) +)?(F[1-9][0-9]*)(?: *\[[^\]]+\])?[ :–—-]+(closed|not fixed|new case)(?:$|[.:;,]| +(?:[(–—-]|by ))`)

// reviewEarlierFindings: what a later review says of each earlier finding (config/skills/code-review), as "F1 not fixed".
func reviewEarlierFindings(content string) (marks []string) {
	fenced := false
	for line := range strings.Lines(content) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
		}
		line = strings.TrimSpace(strings.NewReplacer("*", "", "`", "").Replace(line))
		if m := earlierFinding.FindStringSubmatch(line); m != nil && !fenced {
			marks = append(marks, strings.ToUpper(m[1])+" "+strings.ToLower(m[2]))
		}
	}
	return marks
}

func verdictSummary(line, verdict string) string {
	if verdict == "" {
		return ""
	}
	s := strings.TrimSpace(strings.Trim(line, "*_`"))
	if len(s) >= len(verdict) && strings.EqualFold(s[:len(verdict)], verdict) {
		s = strings.TrimLeft(s[len(verdict):], "*_`:.- \u2013\u2014")
	}
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 240 {
		return string(r[:239]) + "…"
	}
	return s
}

// verdictWord: reviewPass or reviewFail when the lowercased verdict line starts with that word and the word
// ends there, at ".", ":" or a dash after a space ("Pass-fail criteria" is no verdict).
func verdictWord(line string) string {
	line = strings.TrimSpace(strings.Trim(line, "*_`"))
	for _, word := range []string{reviewPass, reviewFail} {
		rest, ok := strings.CutPrefix(line, word)
		if !ok {
			continue
		}
		rest = strings.TrimLeft(rest, "*_`")
		spaced := strings.TrimLeft(rest, " ")
		dash := strings.HasPrefix(spaced, "-") || strings.HasPrefix(spaced, "\u2013") || strings.HasPrefix(spaced, "\u2014")
		if spaced == "" || strings.HasPrefix(rest, ".") || strings.HasPrefix(rest, ":") || dash && spaced != rest {
			return word
		}
	}
	return ""
}
