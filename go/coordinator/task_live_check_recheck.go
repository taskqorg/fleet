package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("task_recheck_live_check", recheckLiveCheck)
}

type liveCheckRecheck struct {
	Request contract.TaskRecheckLiveCheckRequest `json:"request"`
	Receipt contract.TaskReconcileLiveCheckReply `json:"receipt"`
}

func fixtureRecheckKey(original string) string {
	return frameHash([]string{"registered-fixture-recheck", original})
}

func recheckLiveCheck(q *Request, r *contract.TaskRecheckLiveCheckRequest) (contract.TaskRecheckLiveCheckReply, error) {
	var out contract.TaskReconcileLiveCheckReply
	if !idOK(r.TaskId) || !idOK(r.DecisionId) || !idOK(r.FixtureArtifactId) || !idOK(r.FixtureReportArtifactId) || !validDigest(r.OriginalLiveCheck) {
		return out, fail(400, "Expected the task, original live-check key, decision, fixture binding and fixture verification report")
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return out, err
	}
	decision, _, err := fixtureRecheckAuthority(q, t, r.DecisionId, false)
	if err != nil {
		return out, err
	}
	registration := registeredLiveCheck(t)
	if err := checkFixtureRecheckRegistration(registration, r.OriginalLiveCheck); err != nil {
		return out, err
	}
	if q.agent == "execution:"+registration.Receipt.ExecutionId ||
		q.agent == "execution:"+registration.Request.PublisherExecutionId {
		return out, fail(403, "The publishing and original reporting executions cannot admit their own recheck")
	}
	evidence, err := loadFixtureRecheckEvidence(q, t, r, decision)
	if err != nil {
		return out, err
	}
	if err := evidence.verifyBytes(q, registration.Request); err != nil {
		return out, err
	}

	if err := kitLock(q, DISPATCH); err != nil {
		return out, err
	}
	publisher, err := registrationPublisher(q, t, registration.Request.PublisherExecutionId)
	if err != nil {
		return out, err
	}
	sessionID := *publisher.SessionID
	if err := kitLock(q, "session:"+sessionID); err != nil {
		return out, err
	}
	if _, err := sessionLocked(q, sessionID); err != nil {
		return out, err
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return out, err
	}
	t, err = taskLoad(q, t.ID)
	if err != nil {
		return out, err
	}
	decision, problemID, err := fixtureRecheckAuthority(q, t, r.DecisionId, true)
	if err != nil {
		return out, err
	}
	current := registeredLiveCheck(t)
	if err := checkFixtureRecheckRegistration(current, r.OriginalLiveCheck); err != nil {
		return out, err
	}
	if current.Request != registration.Request || current.Target != registration.Target || current.Receipt != registration.Receipt {
		return out, fail(409, "The live-check registration changed")
	}
	pr, gap, err := fixtureRecheckTarget(q, t, current, sessionID)
	if err != nil {
		return out, err
	}
	evidenceNow, err := loadFixtureRecheckEvidence(q, t, r, decision)
	if err != nil {
		return out, err
	}
	if evidenceNow.binding.ContentHash != evidence.binding.ContentHash || evidenceNow.report.ContentHash != evidence.report.ContentHash ||
		evidenceNow.binding.CreatedAt.Before(*gap.EndedAt) || evidenceNow.report.CreatedAt.Before(*gap.EndedAt) ||
		!decision.AnsweredAt.After(*gap.EndedAt) {
		return out, fail(409, "The fixture or decision does not follow the original confirmed gap")
	}
	s, err := omittedLiveCheckSession(q, t, sessionID)
	if err != nil {
		return out, err
	}
	key := fixtureRecheckKey(r.OriginalLiveCheck)
	input := deliveryCheckInput(t, pr, current.Request.Criterion, key, true) +
		fmt.Sprintf(" This is the one registered fixture recheck. Use the already authorized isolated fixture described by %s (artifact %s) and %s (artifact %s) for exact release target %s. Reproduce the check in this execution, retain your own live originals and name their result codes in your report.",
			deref(evidence.binding.Code), evidence.binding.ID, deref(evidence.report.Code), evidence.report.ID, pr.ReleaseTarget)
	out, err = admitRegisteredLiveCheck(q, t, s, key, input)
	if err != nil {
		return out, err
	}
	current.Recheck = &liveCheckRecheck{Request: *r, Receipt: out}
	if err := audit(q, "task:"+t.ID, "live_check_fixture_recheck", current.Receipt, current.Recheck,
		auditExtra{ProjectID: t.ProjectID, Reason: "Recovery Problem " + problemID}); err != nil {
		return out, err
	}
	return out, persistRegisteredLiveCheck(q, t, *current)
}

func checkFixtureRecheckRegistration(r *liveCheckRegistration, key string) error {
	if r == nil || r.Receipt.LiveCheck != key {
		return fail(409, "The original live-check key does not match the registration")
	}
	if r.Recheck != nil {
		return fail(409, "The registered live check already has a fixture recheck")
	}
	return nil
}

func fixtureRecheckAuthority(q *Request, t db.Task, decisionID string, locked bool) (db.Question, string, error) {
	var decision db.Question
	if isViewer(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) {
		return decision, "", recoveryAuthorityRefusal("recheck")
	}
	decision, err := unscoped(q, func() (db.Question, error) {
		return q.db().TaskFixtureRecheckDecision(q.ctx(), db.TaskFixtureRecheckDecisionParams{
			ID: decisionID, TaskID: &t.ID, ProjectID: t.ProjectID,
		})
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return decision, "", err
	}
	approver := q.peopleSnapshot().person(deref(decision.AnsweredBy))
	problemID := jsonPathString(decision.Data, "problemId")
	var options []string
	_ = json.Unmarshal(decision.Options, &options)
	owner := ownerEmail(q)
	if decision.AnsweredAt == nil || owner == "" || deref(decision.AddressedTo) != owner ||
		approver == nil || !fullAccess(approver) || problemID == "" ||
		!slices.Contains(options, "Allow one fixture recheck") {
		return decision, "", fail(409, "Expected the authorized fixture-recheck decision for this task")
	}
	p, err := problemFind(q, problemID, "")
	if err == nil && locked {
		p, err = q.db().ProblemLock(q.ctx(), p.ID)
	}
	if err != nil {
		return decision, "", err
	}
	link, err := q.db().ProblemLinkedTask(q.ctx(), p.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return decision, "", err
	}
	if link.ID != t.ID || p.State != "open" || p.Phase == "snoozed" || p.QuestionID != nil {
		return decision, "", fail(409, "The linked recovery Problem is no longer available for the fixture recheck")
	}
	bot, _ := problemCaller(q)
	if assignedRecoveryBot(q, p, bot) {
		return decision, problemCode(p.Seq), checkRecoveryDuty(q, p, bot)
	}
	allowed, err := recoveryOperatorAllowed(q, p, false)
	if err != nil {
		return decision, "", err
	}
	if !allowed {
		return decision, "", recoveryAuthorityRefusal("recheck")
	}
	return decision, problemCode(p.Seq), nil
}

type fixtureRecheckEvidence struct {
	binding, report db.Artifact
}

func loadFixtureRecheckEvidence(q *Request, t db.Task, r *contract.TaskRecheckLiveCheckRequest, decision db.Question) (fixtureRecheckEvidence, error) {
	var evidence fixtureRecheckEvidence
	binding, err := fixtureRecheckArtifact(q, t, r.FixtureArtifactId, "application/json")
	if err != nil {
		return evidence, err
	}
	report, err := fixtureRecheckArtifact(q, t, r.FixtureReportArtifactId, "text/markdown")
	if err != nil {
		return evidence, err
	}
	if deref(binding.ExecutionID) != deref(report.ExecutionID) || deref(binding.TaskID) != deref(report.TaskID) ||
		!binding.CreatedAt.Before(*decision.AnsweredAt) || !report.CreatedAt.Before(*decision.AnsweredAt) {
		return evidence, fail(409, "The fixture evidence must come from the same confirmed execution before approval")
	}
	createdAt := binding.CreatedAt
	if report.CreatedAt.After(createdAt) {
		createdAt = report.CreatedAt
	}
	code, err := q.db().TaskFixtureRecheckSource(q.ctx(), db.TaskFixtureRecheckSourceParams{
		TaskID: deref(binding.TaskID), ProjectID: t.ProjectID, ExecutionID: deref(binding.ExecutionID),
		ArtifactCreatedAt: &createdAt, DecisionAskedAt: tstz(decision.AskedAt),
		BindingCode: deref(binding.Code), ReportCode: deref(report.Code),
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return evidence, err
	}
	if deref(code) == "" || !slices.Contains(codePattern.FindAllString(decision.Text, -1), deref(code)) {
		return evidence, fail(409, "The approved fixture source did not confirm both originals")
	}
	return fixtureRecheckEvidence{binding: binding, report: report}, nil
}

func fixtureRecheckArtifact(q *Request, t db.Task, id, mediaType string) (db.Artifact, error) {
	a, err := q.db().ArtByID(q.ctx(), id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return a, err
	}
	if deref(a.ProjectID) != deref(t.ProjectID) || a.State != "stored" || a.Role != "original" ||
		a.DeletedAt != nil || a.TombstonedAt != nil || strings.SplitN(a.MediaType, ";", 2)[0] != mediaType ||
		a.ExecutionID == nil || a.TaskID == nil || deref(a.Code) == "" {
		return a, fail(409, "Expected a stored original same-project fixture artifact")
	}
	return a, nil
}

func (e fixtureRecheckEvidence) verifyBytes(q *Request, registration contract.TaskReconcileLiveCheckRequest) error {
	content, err := artifactBytes(withTx(q), q.app, e.binding.ID, 1<<20)
	if err != nil {
		return err
	}
	var binding struct {
		Fixture       string `json:"fixture"`
		ArchiveSHA256 string `json:"archiveSHA256"`
		Manifest      struct {
			Version string `json:"version"`
			Commit  string `json:"commit"`
		} `json:"manifest"`
	}
	if sha256hex(content) != e.binding.ContentHash || json.Unmarshal(content, &binding) != nil ||
		strings.TrimSpace(binding.Fixture) == "" || !validDigest(binding.ArchiveSHA256) ||
		binding.Manifest.Version != releaseVersionOf(registration.Release) || binding.Manifest.Commit != registration.ReleaseTarget {
		return fail(409, "The stored fixture binding does not match the registered exact release")
	}
	report, err := artifactBytes(withTx(q), q.app, e.report.ID, 1<<20)
	if err != nil {
		return err
	}
	if sha256hex(report) != e.report.ContentHash ||
		!fixtureReportConfirmsRelease(string(report), registration, binding.ArchiveSHA256) ||
		!slices.Contains(codePattern.FindAllString(string(report), -1), deref(e.binding.Code)) {
		return fail(409, "The fixture report does not corroborate the binding and signed archive")
	}
	return nil
}

var (
	fixtureReportToken          = regexp.MustCompile(`[A-Za-z0-9_.+-]+`)
	fixtureReportParagraph      = regexp.MustCompile(`\r?\n[ \t]*\r?\n`)
	fixtureSignatureObservation = regexp.MustCompile(`(?:^|[.!?][ \t]+)(?:` +
		`SHA256SUMS verified with the pinned Fleet Ed25519 release key, and the archive matched the signed digest |` +
		`The published SHA256SUMS verified with Fleet's pinned Ed25519 release key, and the Linux archive matched the signed digest )` +
		`(?:\x60([[:xdigit:]]{64})\x60|([[:xdigit:]]{64}))(?:\.(?:[ \t]|$)|$)`)
)

func fixtureReportConfirmsRelease(report string, registration contract.TaskReconcileLiveCheckRequest, archiveDigest string) bool {
	for _, paragraph := range fixtureReportParagraph.Split(report, -1) {
		paragraph = strings.Join(strings.Fields(paragraph), " ")
		signature := fixtureSignatureObservation.FindStringSubmatch(paragraph)
		if len(signature) != 3 || firstString(signature[1], signature[2]) != archiveDigest {
			continue
		}
		tokens := fixtureReportToken.FindAllString(paragraph, -1)
		for i, token := range tokens {
			tokens[i] = strings.TrimRight(token, ".")
		}
		if slices.Contains(tokens, registration.ReleaseTarget) && slices.Contains(tokens, registration.Release) {
			return true
		}
	}
	return false
}

func fixtureRecheckTarget(q *Request, t db.Task, r *liveCheckRegistration, sessionID string) (deliveryMergedPR, db.TaskAcceptanceExecutionRow, error) {
	var pr deliveryMergedPR
	var gap db.TaskAcceptanceExecutionRow
	if t.State != db.TaskStateWaiting || t.HeldBy != nil || t.AcceptedAt != nil || !needsDesignSelection(t) {
		return pr, gap, fail(409, "Expected an idle installed Fleet visual task")
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return pr, gap, fail(409, "The task has no retained installed delivery")
	}
	if err != nil {
		return pr, gap, err
	}
	pr, err = scopedRetainedDelivery(q, proof)
	if err != nil {
		return pr, gap, err
	}
	requirement, err := taskLiveCheck(t)
	if err != nil {
		return pr, gap, err
	}
	current, err := registeredLiveCheckCurrent(q, t, *r, proof, pr, requirement)
	if err != nil {
		return pr, gap, err
	}
	if !current {
		return pr, gap, fail(409, "The registered installation, publisher or selection changed")
	}
	current, err = fixtureRecheckRolloutCurrent(q, pr)
	if err != nil {
		return pr, gap, err
	}
	if !current {
		return pr, gap, fail(409, "The registered release has a confirmed rollout downgrade")
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), r.Receipt.LiveCheck)
	if err != nil {
		return pr, gap, err
	}
	if len(attempts) != 1 || attempts[0].TaskID != t.ID || deref(attempts[0].ProjectID) != deref(t.ProjectID) ||
		attempts[0].ExecutionID != r.Receipt.ExecutionId {
		return pr, gap, fail(409, "The original registered admission could not be confirmed")
	}
	gap, err = q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{
		TaskID: &t.ID, ExecutionID: &r.Receipt.ExecutionId,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return pr, gap, err
	}
	if gap.ID != r.Receipt.ExecutionId || deref(gap.SessionID) != sessionID || gap.EndedAt == nil {
		return pr, gap, fail(409, "The original registered execution has no confirmed terminal record in the publisher's conversation")
	}
	e, err := executionMaybe(q, gap.ID)
	if err != nil {
		return pr, gap, err
	}
	if e == nil || !reportedDeliveryGap(e, r.Receipt.LiveCheck) ||
		valueOr(e.Report.LiveCheckGap) != contract.LiveCheckGapMissingFixture {
		return pr, gap, fail(409, "The original attempt lacks a confirmed missing_fixture report")
	}
	conflict, err := q.db().TaskFixtureRecheckConflictingWork(q.ctx(), gap.ID)
	if err == nil && conflict {
		err = fail(409, "Newer task work conflicts with the original registered check")
	}
	return pr, gap, err
}

func registeredCheckReportCurrent(q *Request, executionID, key string) (bool, error) {
	rows, err := q.db().TaskRegisteredCheckReport(q.ctx(), db.TaskRegisteredCheckReportParams{
		ExecutionID: executionID, ClaimedKey: key,
	})
	if err != nil || len(rows) == 0 {
		return err == nil, err
	}
	row := rows[0]
	if len(rows) != 1 || row.ExecutionID != executionID || row.VerificationKey != key || !valueOr(row.Current) {
		return false, nil
	}
	t, err := taskLoad(q, row.TaskID)
	if err != nil {
		return false, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil {
		return false, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return false, err
	}
	registration := registeredLiveCheck(t)
	requirement, err := taskLiveCheck(t)
	if err != nil || registration == nil {
		return false, err
	}
	return registeredLiveCheckCurrent(q, t, *registration, proof, pr, requirement)
}
