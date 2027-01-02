package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// observeTaskDeliveries records authoritative correlations in the same transaction as the delivery snapshot.
func observeTaskDeliveries(q *Request, repos map[string]*deliveryRepo) error {
	var candidates []deliveryMergedPR
	reposByURL := map[string]*deliveryRepo{}
	deployments := map[string]*gitLabDeployment{}
	for _, repo := range repos {
		if repo == nil || repo.problem != "" {
			continue
		}
		for _, pr := range repo.delivered {
			candidates = append(candidates, pr)
			reposByURL[pr.URL] = repo
		}
		if slices.ContainsFunc(repo.delivered, gitLabMerge) {
			for _, project := range repo.projects {
				d, err := parseGitLabDeployment(projectSettingsOf(q, project)["delivery"])
				if err != nil {
					return err
				}
				deployments[project] = d
				prs := make([]deliveryMergedPR, 0, len(repo.delivered))
				for _, pr := range repo.delivered {
					prs = append(prs, applyGitLabInstallation(d, pr, repo.gitLabInstalls[project][pr.MergeSHA]))
				}
				if err := wakeLandedProblemFixes(q, []string{project}, prs); err != nil {
					return err
				}
			}
		} else if err := wakeLandedProblemFixes(q, repo.projects, repo.delivered); err != nil {
			return err
		}
		for _, it := range repo.items {
			if reposByURL[it.Url] != nil {
				continue // The exact request observation is newer than the open-list sample.
			}
			switch it.Stage {
			case contract.DeliveryStagePrOpen, contract.DeliveryStagePrCi, contract.DeliveryStagePrFailed,
				contract.DeliveryStageMqWait, contract.DeliveryStageMqCi, contract.DeliveryStageMqFailed:
				candidates = append(candidates, deliveryMergedPR{Repo: it.Repo, Number: it.Number, URL: it.Url,
					Branch: deref(it.Branch), HeadSHA: deref(it.HeadSha), Stage: string(it.Stage)})
				reposByURL[it.Url] = repo
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	if err := rebasedMergeMismatches(q, candidates); err != nil {
		return err
	}
	matches, err := findTaskDeliveryMatches(q, candidates)
	if err != nil {
		return err
	}
	slices.SortFunc(matches, func(a, b taskDeliveryMatch) int { return strings.Compare(a.taskID, b.taskID) })
	for _, match := range matches {
		repo := reposByURL[match.pr.URL]
		if !slices.Contains(repo.projects, match.projectID) {
			continue
		}
		t, err := taskLoad(q, match.taskID)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		pr := applyGitLabInstallation(deployments[match.projectID], match.pr, repo.gitLabInstalls[match.projectID][match.pr.MergeSHA])
		fact, observed := taskBlockerDeliveryFact(pr, repo.ci)
		if err := observeTaskBlockerDelivery(q, t.ID, pr, observed, fact); err != nil {
			return err
		}
		observedAt := pr.linkedStartedAt
		if observedAt.IsZero() {
			observedAt = repo.ci.OpenListStartedAt
		}
		if err := retainTaskDelivery(q, t, pr, observedAt); err != nil {
			return err
		}
	}
	return nil
}

type taskDeliveryPlan struct {
	action          string // "", "wake", "put"
	previous        db.TaskDeliveryResult
	old             deliveryMergedPR
	pr              deliveryMergedPR
	landing         deliveryMergedPR
	gitLabMergeOnly bool
	key             string
	proof           []byte
}

func prepareTaskDeliveryObservation(q *Request, t db.Task, pr deliveryMergedPR, reconciled bool, sourceObservation ...time.Time) (taskDeliveryPlan, error) {
	var plan taskDeliveryPlan
	verdict, err := deliveryProofVerdict(q, t, deliveryProofFingerprint(pr))
	if err != nil || verdict.ID != "" {
		return plan, err
	}
	previous, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return plan, err
	}
	incoming := pr
	var old deliveryMergedPR
	if previous.TaskID != "" {
		old, err = scopedRetainedDelivery(q, previous)
		if err != nil {
			return plan, err
		}
		if !old.Delivered && gitLabMerge(old) && deref(previous.ProjectID) == deref(t.ProjectID) {
			recorded, err := retainedDelivery(previous)
			if err != nil {
				return plan, err
			}
			if taskDeliveryInstalled(recorded) {
				old = recorded // Current deploy policy does not erase prior installation.
			}
		}
	}
	if previous.TaskID != "" && old.URL == incoming.URL && len(sourceObservation) > 0 && !taskDeliveryInstalled(incoming) && !(incoming.MergedAt != "" && validCommitSHA(incoming.MergeSHA)) {
		// Keep the failed receipt as the confirmation premise while the poll
		// observes a replacement head. Terminal evidence can still replace it.
		if !reconciled && deref(previous.ProjectID) == deref(t.ProjectID) && old.Repo == incoming.Repo && old.Number == incoming.Number &&
			old.Branch == incoming.Branch && old.HeadSHA != incoming.HeadSHA &&
			failedRecoveryDeliveryStage(contract.DeliveryStage(old.Stage)) &&
			openRecoveryDeliveryStage(contract.DeliveryStage(incoming.Stage)) && taskDeliveryPending(contract.DeliveryStage(incoming.Stage)) {
			plan.action = "wake"
			return plan, nil
		}
		priorAt := deliveryProofObservedAt(previous)
		if !priorAt.IsZero() && (sourceObservation[0].IsZero() || sourceObservation[0].Before(priorAt)) {
			return plan, nil
		}
	}
	if strings.EqualFold(pr.Repo, githubPublicRepo) && (!pr.ReleaseCovered ||
		!validCommitSHA(pr.ReleaseTarget) || len(pr.InstalledOn) == 0) {
		pr.Delivered = false
	}
	pr.OpenedAt, pr.MergedAt = deliveryTimestamp(pr.OpenedAt), deliveryTimestamp(pr.MergedAt)
	landing := pr
	// A merge-only GitLab observation can be marked delivered when no deployment
	// policy is configured. It cannot replace a retained installation receipt.
	gitLabMergeOnly := deref(previous.ProjectID) == deref(t.ProjectID) &&
		old.GitLab != nil && taskDeliveryInstalled(old) && gitLabMerge(pr) && pr.GitLab == nil
	if previous.TaskID != "" && pr.Stage != "ambiguous" &&
		(!pr.Delivered || gitLabMergeOnly || pr.GitLab != nil || strings.EqualFold(pr.Repo, githubPublicRepo)) {
		if old.Delivered && !pr.Delivered && pr.Stage == "closed" && old.URL != pr.URL {
			return plan, nil // A discarded branch cannot supersede confirmed delivery.
		}
		if old.RollbackConfirmed && !pr.Delivered && old.URL == pr.URL && old.HeadSHA == pr.HeadSHA &&
			old.MergeSHA == pr.MergeSHA && old.Release == pr.Release {
			pr.RollbackConfirmed = true
		}
		if old.Delivered && old.URL == pr.URL && old.HeadSHA == pr.HeadSHA && old.MergeSHA == pr.MergeSHA {
			if confirmedRolloutRollback(old, pr.ObservedOn) || old.GitLab != nil && pr.gitLabRolledBack {
				// A qualified replacement is itself new rollout evidence.
				if !pr.Delivered {
					pr.RollbackConfirmed = true
				}
			} else if !pr.Delivered || gitLabMergeOnly || sameGitLabInstallationPolicy(old, pr) || laterNativeDeliveryRelease(old, pr) ||
				deref(previous.ProjectID) == deref(t.ProjectID) && sameInstallationOfUIRelease(q, deref(t.ProjectID), old, pr) {
				old.OpenedAt = firstString(old.OpenedAt, pr.OpenedAt)
				pr = old
			}
		}
	}
	if !pr.gitLabSeen && !pr.Delivered && pr.URL == old.URL && pr.MergeSHA == old.MergeSHA {
		pr.GitLabFailedJob = old.GitLabFailedJob // An unread deployment does not clear a seen failure.
	}
	if pr.URL == incoming.URL && pr.HeadSHA == incoming.HeadSHA && pr.MergeSHA == incoming.MergeSHA && len(incoming.ChangedFiles) > 0 {
		pr.ChangedFiles = incoming.ChangedFiles
	} else if pr.URL == old.URL && pr.HeadSHA == old.HeadSHA && pr.MergeSHA == old.MergeSHA {
		pr.ChangedFiles = old.ChangedFiles
	}
	requirement, _ := taskLiveCheck(t)
	key := deliveryCheckKey(t.ID, requirement, pr)
	if needsDesignSelection(t) && deref(previous.ProjectID) == deref(t.ProjectID) &&
		old.Delivered && pr.Delivered && installedCheckTarget(old) == installedCheckTarget(pr) &&
		deliveryCheckKey(t.ID, "", old) == deliveryCheckKey(t.ID, "", pr) {
		// A later look at the same installation cannot change its registered policy.
		key = previous.VerificationKey
	}
	observation := ""
	if len(sourceObservation) > 0 && !sourceObservation[0].IsZero() && incoming.URL == pr.URL && incoming.HeadSHA == pr.HeadSHA && incoming.Stage == pr.Stage {
		at := sourceObservation[0]
		// Do not dirty the delivery row on every poll: conservatively retain
		// the previous earlier evidence within this five-minute window.
		prior := deliveryProofObservedAt(previous)
		if old.URL == pr.URL && old.HeadSHA == pr.HeadSHA && old.Stage == pr.Stage && !prior.IsZero() && !at.Before(prior) && at.Sub(prior) < 5*time.Minute {
			at = prior
		}
		observation = at.UTC().Format(time.RFC3339Nano)
	} else if previous.TaskID != "" && old.URL == pr.URL && old.HeadSHA == pr.HeadSHA && old.Stage == pr.Stage {
		if prior := deliveryProofObservedAt(previous); !prior.IsZero() {
			observation = prior.UTC().Format(time.RFC3339Nano)
		}
	}
	plan = taskDeliveryPlan{
		action:          "put",
		previous:        previous,
		old:             old,
		pr:              pr,
		landing:         landing,
		gitLabMergeOnly: gitLabMergeOnly,
		key:             key,
		proof:           jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: pr.Delivered, SnapObservedAt: observation}),
	}
	return plan, nil
}

func proofUnchanged(previous db.TaskDeliveryResult, key string, nextProof []byte) bool {
	if previous.TaskID == "" || previous.VerificationKey != key {
		return false
	}
	var prevCanon, nextCanon any
	if json.Unmarshal(previous.Proof, &prevCanon) == nil && json.Unmarshal(nextProof, &nextCanon) == nil {
		return bytes.Equal(jsonBytes(prevCanon), jsonBytes(nextCanon))
	}
	return false
}

// laterLookAtInstallation: the plan stores only a newer time of the same installation, or newer versions on its hosts
// (InstalledOn, as sameOffer: every release of Fleet changes them for every delivered task). That decides nothing new, so
// it wakes the task once an hour, for what changes without a wake of its own (a host that gains a tool, an ended window).
func laterLookAtInstallation(plan taskDeliveryPlan) bool {
	var before, next deliverySnapPR
	if !taskDeliveryInstalled(plan.pr) || plan.previous.VerificationKey != plan.key ||
		json.Unmarshal(plan.previous.Proof, &before) != nil || json.Unmarshal(plan.proof, &next) != nil {
		return false
	}
	hour := func(at string) time.Time { v, _ := time.Parse(time.RFC3339Nano, at); return v.Truncate(time.Hour) }
	sameHour := hour(before.SnapObservedAt).Equal(hour(next.SnapObservedAt))
	before.SnapObservedAt, next.SnapObservedAt = "", ""
	before.InstalledOn, next.InstalledOn = nil, nil
	return sameHour && bytes.Equal(jsonBytes(before), jsonBytes(next))
}

func retainTaskDelivery(q *Request, t db.Task, pr deliveryMergedPR, sourceObservation ...time.Time) error {
	return retainTaskDeliveryObservation(q, t, pr, false, sourceObservation...)
}

func retainTaskDeliveryObservation(q *Request, t db.Task, pr deliveryMergedPR, reconciled bool, sourceObservation ...time.Time) error {
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return err
	}
	var err error
	t, err = taskLoad(q, t.ID)
	if err != nil {
		return err
	}
	plan, err := prepareTaskDeliveryObservation(q, t, pr, reconciled, sourceObservation...)
	if err != nil || plan.action == "" {
		return err
	}
	if plan.action == "wake" {
		return wakeTask(q, t.ID)
	}
	var n int64
	if !proofUnchanged(plan.previous, plan.key, plan.proof) {
		n, err = q.db().TaskDeliveryProofPut(q.ctx(), db.TaskDeliveryProofPutParams{
			TaskID: t.ID, ProjectID: t.ProjectID, Proof: plan.proof,
			VerificationKey: plan.key,
		})
		if err != nil {
			return err
		}
	}
	old, pr, landing := plan.old, plan.pr, plan.landing
	if n != 0 && minorUITask(t) && backendOnlyInstalledChange(pr) &&
		(!backendOnlyInstalledChange(old) || old.URL != pr.URL || old.HeadSHA != pr.HeadSHA || old.MergeSHA != pr.MergeSHA) {
		if err := audit(q, "task:"+t.ID, "installed_backend_file_scope", nil, pr,
			auditExtra{ProjectID: t.ProjectID, Reason: "The exact installed PR changes only backend files"}); err != nil {
			return err
		}
	}
	if pr.Delivered && t.Code != nil && t.ProjectID != nil {
		if plan.gitLabMergeOnly || !landing.Delivered {
			landing = pr
		}
		landing.URL = *t.Code
		if err := wakeLandedProblemFixes(q, []string{*t.ProjectID}, []deliveryMergedPR{landing}); err != nil {
			return err
		}
	}
	if n == 0 || laterLookAtInstallation(plan) {
		return nil
	}
	if t.State == db.TaskStateCompleted && pr.Delivered && taskDeliveryInstalled(pr) &&
		(!old.Delivered || !taskDeliveryInstalled(old) || old.Release != pr.Release) {
		return wakeBlocker(q, t.ID)
	}
	return wakeTask(q, t.ID)
}

func sameGitLabInstallationPolicy(old, next deliveryMergedPR) bool {
	return old.GitLab != nil && next.GitLab != nil && old.GitLab.Policy == next.GitLab.Policy
}

// The rolling release read can lose the first covering release while still seeing its PR.
// Keep the verified target and its existing live-check key when a later native release takes its place.
func laterNativeDeliveryRelease(old, next deliveryMergedPR) bool {
	return old.ReleaseCovered && validCommitSHA(old.ReleaseTarget) && len(old.InstalledOn) != 0 &&
		strings.HasPrefix(old.Release, "v") && strings.HasPrefix(next.Release, "v") &&
		releaseVersionRe.MatchString(releaseVersionOf(old.Release)) &&
		olderVersion(releaseVersionOf(old.Release), releaseVersionOf(next.Release)) &&
		old.DeliveredAt != "" && old.DeliveredAt < next.DeliveredAt
}

// Successive release reads can name a UI-only release and a native one for the same Fleet change. When both receipts
// prove its installation on their own, the retained one stays whole, so its live-check key does not move (T-FLT-1672).
func sameInstallationOfUIRelease(q *Request, project string, old, next deliveryMergedPR) bool {
	if old.Release == next.Release || !strings.EqualFold(old.Repo, githubPublicRepo) || !strings.EqualFold(next.Repo, githubPublicRepo) ||
		!uiOnlyRelease(old.Release) && !uiOnlyRelease(next.Release) {
		return false
	}
	policy := deliveryPolicyForProject(q, project)
	return installedSupersedingDelivery(old, policy) && installedSupersedingDelivery(next, policy)
}

func validCommitSHA(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 40 && err == nil
}

func jsonHasNul(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.IndexByte(x, 0) >= 0
	case []any:
		return slices.ContainsFunc(x, jsonHasNul)
	case map[string]any:
		for k, val := range x {
			if strings.IndexByte(k, 0) >= 0 || jsonHasNul(val) {
				return true
			}
		}
	}
	return false
}

// normalizeCompletionRequirements returns the canonical JSON object form of a task's completionRequirements.
// Empty or null input becomes "{}". A JSON string whose RFC 8259-trimmed content is a single JSON object without
// NUL characters (matching PostgreSQL jsonb) is unwrapped to that object. Non-object values, non-object strings,
// double-encoded strings, NUL characters and malformed JSON fail.
func normalizeCompletionRequirements(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.Trim(raw, " \t\r\n")
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage("{}"), nil
	}
	if trimmed[0] == '"' {
		var encoded string
		if err := json.Unmarshal(trimmed, &encoded); err != nil {
			return nil, errAcceptancePolicy
		}
		trimmed = bytes.Trim([]byte(encoded), " \t\r\n")
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, errAcceptancePolicy
		}
	}
	if trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, errAcceptancePolicy
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil || jsonHasNul(obj) {
		return nil, errAcceptancePolicy
	}
	return json.RawMessage(trimmed), nil
}

func taskArtifactPatterns(raw json.RawMessage) []string {
	cr, err := normalizeCompletionRequirements(raw)
	if err != nil {
		return nil
	}
	var obj rawObject
	if json.Unmarshal(cr, &obj) != nil {
		return nil
	}
	return jsonStrings(obj["artifacts"])
}

func completionRequirementsOrRaw(raw json.RawMessage) json.RawMessage {
	if normalized, err := normalizeCompletionRequirements(raw); err == nil {
		return normalized
	}
	return rawJSON(raw)
}

func taskAcceptancePolicy(t db.Task) (taskCompletionReq, error) {
	var req taskCompletionReq
	if len(t.CompletionRequirements) > 0 {
		cr, err := normalizeCompletionRequirements(t.CompletionRequirements)
		if err != nil || json.Unmarshal(cr, &req) != nil || len(req.LegacyRequirements) != 0 {
			return req, errAcceptancePolicy
		}
	}
	return req, nil
}

func taskRequiresHuman(t db.Task) bool {
	return acceptancePolicyView(t).human
}

// A destination can name a PR as a deliverable before there is a PR to link.
var (
	prDestinationPattern         = regexp.MustCompile(`(?i)\b` + prDestinationTerm + `\b`)
	optionalPRDestinationPattern = regexp.MustCompile(
		`(?i)\b(?:any |optional |no |without |if code changes,\s+(?:(?:the|an?)\s+)?)(?:reviewed )?(?:fleet )?` + prDestinationTerm + `\b|` +
			`\b` + prDestinationTerm + `\s+if (?:a|the) defect is reproduced\b`)
	otherwisePRDestinationPattern = regexp.MustCompile(
		`(?i)^(?:fleet\s+)?report[- ]only investigation if no code change is needed\.\s+otherwise,?\s+(?:a\s+)?reviewed\s+` +
			prDestinationTerm + `(?:\s+with installed evidence)?\.?$`)
	// A list of delivery modes names categories, rather than requiring a PR.
	deliveryModeListPattern    = regexp.MustCompile(`(?i)(?:\bdistinguish|отличать)\s+pr-only,\s*report-only\s+(?:and|и)\s+conditional\b`)
	githubPRDestinationPattern = regexp.MustCompile(`^(?:(?:a|the)\s+)?(?:(?:merged|reviewed)(?:\s+and\s+(?:merged|reviewed))?\s+)?(?:pull\s+request|pr)(?:\s+(?:in|on)\s+([^\s,;]+))?$`)
	gitlabMRDestinationPattern = regexp.MustCompile(`^(?:(?:a|the)\s+)?(?:(?:merged|reviewed)(?:\s+and\s+(?:merged|reviewed))?\s+)?(?:merge\s+request|mr)(?:\s+(?:in|on)\s+([^\s,;]+))?$`)
)

const prDestinationTerm = `(?:pull requests?|prs?|merge requests?|mrs?)`

func taskRequiresPR(t db.Task, req taskCompletionReq) bool {
	destination := deref(t.ResultDestination)
	if req.PrNumber != nil || req.PullRequest != nil || req.PrURL != "" || req.Branch != "" || hasExplicitChangeRef(destination) {
		return true
	}
	if otherwisePRDestination(t) {
		outcome := deref(t.ExpectedOutcome)
		return hasExplicitChangeRef(outcome) || prDestinationPattern.MatchString(deliveryModeListPattern.ReplaceAllString(outcome, ""))
	}
	return prDestinationPattern.MatchString(optionalPRDestinationPattern.ReplaceAllString(destination, ""))
}

func hasExplicitChangeRef(text string) bool {
	return len(explicitPRRefs(text)) != 0 || strings.Contains(text, "/-/merge_requests/")
}

// "Otherwise" applies only to this paired destination, where the report clause names the no-change case.
func otherwisePRDestination(t db.Task) bool {
	return otherwisePRDestinationPattern.MatchString(strings.TrimSpace(deref(t.ResultDestination)))
}

// A report-only task (an investigation or report that names no repository change
// and no PR) is delivered by its stored report, never by a delivery proof.
var reportOnlyPattern = regexp.MustCompile(`(?i)\b(?:report[- ]only|investigation[- ]only|investigation task|no (?:code|repository|repo) changes?)\b`)

func reportOnlyTask(t db.Task) bool {
	req, _ := taskAcceptancePolicy(t)
	return !taskRequiresPR(t, req) && !landingWaitPattern.MatchString(deref(t.ExpectedOutcome)) &&
		(reportOnlyPattern.MatchString(deref(t.ExpectedOutcome)) || reportOnlyPattern.MatchString(deref(t.ResultDestination)))
}

// taskReportOnly: the text declares a report-only result, and the task has no change of its own. Words in a text do not
// take away the delivery of a change.
func taskReportOnly(q *Request, t db.Task) (bool, error) {
	if !reportOnlyTask(t) {
		return false, nil
	}
	if otherwisePRDestination(t) {
		if check, err := taskLiveCheck(t); err != nil || check != "" {
			return false, nil // the normal live-check policy handles missing proof or invalid requirements
		}
		latest, err := acceptanceExecution(q, t.ID, false, nil)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil || latest.Kind != db.ExecutionKindAgentRun || latest.State != db.ExecutionStateSucceeded ||
			latest.Observation != db.ObservationConfirmed {
			return false, err
		}
		run, err := executionRawMaybe(q, latest.ID)
		if err != nil || !otherwiseReportRun(run) {
			return false, err
		}
	}
	own, _, err := taskOwnChange(q, t)
	return own == "", err
}

// noChangeAwaitsNoProof: the task's latest finished run is a noChangeResult, so there is no delivery to prove.
func noChangeAwaitsNoProof(q *Request, t db.Task, knownLatest *db.TaskAcceptanceExecutionRow) (bool, error) {
	latest, err := acceptanceExecution(q, t.ID, false, knownLatest)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	noChange, _, err := noChangeResult(q, t, latest.ID)
	return noChange, err
}

func taskAwaitsDelivery(q *Request, t db.Task) (bool, error) {
	req, _ := taskAcceptancePolicy(t)
	if taskRequiresPR(t, req) || landingWaitPattern.MatchString(deref(t.ExpectedOutcome)) {
		return true, nil
	}
	if reportOnly, err := taskReportOnly(q, t); err != nil || reportOnly {
		return false, err
	}
	if otherwisePRDestination(t) {
		return true, nil
	}
	if _, err := taskDeliveryProof(q, t.ID); !errors.Is(err, pgx.ErrNoRows) {
		return err == nil, err
	}
	stages, err := taskDeliveryStages(q, []string{t.ID})
	if err != nil || stages[t.ID] != "" {
		return stages[t.ID] != "", err
	}
	if refs, err := taskDeliveryForgeRefs(q, t.ID); err != nil || len(refs) != 0 {
		return err == nil, err
	}
	own, _, err := taskOwnChange(q, t)
	return own != "", err
}

func taskRecoveryDeliveryStage(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR) (contract.DeliveryStage, error) {
	c, err := taskRecoveryDeliveryChange(q, t, proof, pr)
	return c.stage, err
}

// taskRecoveryDeliveryChange: the recovery delivery stage of the task and the exact change that holds it.
func taskRecoveryDeliveryChange(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR) (selectedDeliveryChange, error) {
	return taskRecoveryDeliveryChangeFor(q, t, proof, pr, false)
}

func taskRecoveryDeliveryChangeFor(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR, exact bool) (selectedDeliveryChange, error) {
	project := deref(t.ProjectID)
	policy := deliveryPolicyForProject(q, project)
	scope := recoveryDeliveryScope{project: project, taskID: t.ID, repositories: policy.repos, onlyRetainedChange: exact}
	stage := contract.DeliveryStage(pr.Stage)
	retainedInScope := deref(proof.ProjectID) == scope.project && deliveryRepositoryAllowed(policy, pr)
	if retainedInScope && deliveryInFlight(stage) && !openRecoveryDeliveryStage(stage) {
		return selectedDeliveryChange{stage: stage, repo: pr.Repo, branch: pr.Branch, head: pr.HeadSHA, url: pr.URL, number: pr.Number}, nil
	}
	if retainedInScope && (openRecoveryDeliveryStage(stage) || pr.Stage == "closed") {
		ref, err := url.Parse(pr.URL)
		if err != nil {
			return selectedDeliveryChange{}, err
		}
		provider := string(contract.PublishingProviderGithub)
		if strings.Contains(ref.Path, "/-/merge_requests/") {
			provider = string(contract.PublishingProviderGitlab)
		}
		repo := deliveryBlocker{Provider: provider, Host: ref.Hostname(), Repo: pr.Repo}.repositoryKey()
		if repo != "" {
			scope.retainedRepo, scope.retainedNumber = repo, pr.Number
			scope.retainedPath, scope.retainedURL = pr.Repo, pr.URL
			scope.retainedBranch, scope.retainedHead = pr.Branch, pr.HeadSHA
			scope.retainedOpenSince = proof.StageSince
			if pr.Stage == "closed" {
				scope.retainedForgeClosedAt = proof.StageSince
			} else {
				scope.retainedStage = stage
			}
			scope.retainedClosedAt, err = recoveryRetirementClosedAt(q, scope.project, retirementRevision{
				Host: ref.Hostname(), Repo: pr.Repo, Number: pr.Number, Branch: pr.Branch, Head: pr.HeadSHA,
			})
			if err != nil {
				return selectedDeliveryChange{}, err
			}
		}
	}
	changes, err := selectTaskDeliveryChanges(q, []string{t.ID}, true, &scope)
	return changes[t.ID], err
}

type retirementRevision struct {
	Host   string `json:"host"`
	Repo   string `json:"repo"`
	Number int64  `json:"number"`
	Branch string `json:"branch"`
	Head   string `json:"head"`
}

func recoveryRetirementClosedAt(q *Request, project string, target retirementRevision) (time.Time, error) {
	times, err := q.db().ForgeRetirementClosureTimes(q.ctx(), db.ForgeRetirementClosureTimesParams{
		ProjectID: project, Revisions: jsonBytes([]retirementRevision{target}),
	})
	if err != nil {
		return time.Time{}, err
	}
	return parseRetirementTime(times[0])
}

func parseRetirementTime(closedAt string) (time.Time, error) {
	if closedAt == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, closedAt)
}

const (
	awaitingDeliveryProof     = "awaiting delivery proof (project delivery observer)"
	awaitingLiveCheckProof    = "awaiting live-check proof (authorized verification execution)"
	awaitingAcceptancePolicy  = "awaiting completion policy correction (authorized task operator)"
	awaitingObservationPolicy = "awaiting live-check policy for the observation in the brief (authorized task operator)"
)

var (
	errAcceptancePolicy                 = fail(409, awaitingAcceptancePolicy)
	errUnconfiguredObservation          = fail(409, awaitingObservationPolicy)
	errAcceptanceDeliveryProof          = fail(409, "Waiting for the linked change to be verified.")
	errAcceptanceLiveCheckProof         = fail(409, "Waiting for a passing live check for the linked change.")
	errRequiredRecoveryLiveCheck        = fail(409, "Task is waiting for the required live check")
	errRequiredRecoverySiblingProof     = fail(409, "The sibling task has no retained delivery proof")
	errRequiredRecoverySiblingLiveCheck = fail(409, "The sibling task's current delivery and live check are unverified")
	errRequiredRecoverySiblingRollout   = fail(409, "The sibling delivery is not confirmed installed on the current rollout")
)

func requestedAutoAcceptance(q *Request, t db.Task) (bool, *deliveryMergedPR, error) {
	d, err := evaluateInstalledDisposition(q, t, nil, time.Now())
	if err != nil || !d.autoAccept(true) {
		return false, nil, err
	}
	delivery, err := requestedAcceptanceDelivery(q, t, d.policy.requirements, d.project)
	return err == nil, delivery, err
}

// Acceptance uses the same retained evidence regardless of who requests or answers it.
func requestedAcceptanceDelivery(q *Request, t db.Task, req taskCompletionReq, policy deliveryProjectPolicy) (*deliveryMergedPR, error) {
	return requestedAcceptanceDeliveryWithLatest(q, t, req, policy, nil)
}

func requestedAcceptanceDeliveryWithLatest(q *Request, t db.Task, req taskCompletionReq, policy deliveryProjectPolicy, latest *db.TaskAcceptanceExecutionRow) (*deliveryMergedPR, error) {
	liveCheck, err := taskLiveCheck(t)
	if err != nil {
		if errors.Is(err, errUnconfiguredObservation) {
			return nil, err
		}
		return nil, errAcceptancePolicy
	}
	if reportOnly, err := taskReportOnly(q, t); err != nil || reportOnly {
		return nil, err
	}
	if noChange, err := noChangeAwaitsNoProof(q, t, latest); err != nil || noChange {
		return nil, err
	}
	proof, err := taskDeliveryProof(q, t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		awaitsDelivery, err := taskAwaitsDelivery(q, t)
		if err != nil {
			return nil, err
		}
		if awaitsDelivery || liveCheck != "" {
			return nil, errAcceptanceDeliveryProof
		}
		if needsDesignSelection(t) || minorUITask(t) {
			_, err := q.db().TaskLatestVisualPublication(q.ctx(), &t.ID)
			if err == nil {
				return nil, errAcceptanceDeliveryProof
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return nil, err
	}
	if !pr.Delivered || deref(proof.ProjectID) != deref(t.ProjectID) || !deliveryRepositoryAllowed(policy, pr) ||
		!taskSelectsRetainedDelivery(t, req, pr, policy) {
		return nil, errAcceptanceDeliveryProof
	}
	if liveCheck != "" && proof.VerificationKey != deliveryCheckKey(t.ID, liveCheck, pr) {
		return nil, errAcceptanceLiveCheckProof
	}
	verified, err := taskDeliveryVerified(q, t, liveCheck, pr)
	if err != nil {
		return nil, err
	}
	if !verified {
		return nil, errAcceptanceLiveCheckProof
	}
	return &pr, nil
}

func acceptanceEvidenceWait(err error) string {
	switch err {
	case errAcceptancePolicy:
		return awaitingAcceptancePolicy
	case errAcceptanceDeliveryProof:
		return awaitingDeliveryProof
	case errAcceptanceLiveCheckProof:
		return awaitingLiveCheckProof
	case errUnconfiguredObservation:
		return awaitingObservationPolicy
	default:
		return ""
	}
}

func canAutoAcceptNonPRBotResult(t db.Task, run db.TaskAcceptanceExecutionRow, botID string, projectAutoAccept bool) bool {
	if botID == "" || !projectAutoAccept || run.Kind != db.ExecutionKindAgentRun ||
		run.State != db.ExecutionStateSucceeded || run.Observation != db.ObservationConfirmed || run.Outcome != "succeeded" {
		return false
	}
	req, err := taskAcceptancePolicy(t)
	if err != nil || taskRequiresHuman(t) || req.AutoAccept != nil && !*req.AutoAccept {
		return false
	}
	if impact := designImpactOf(t.CompletionRequirements); impact != "" && impact != "nonvisual" {
		return false
	}
	check, err := taskLiveCheck(t)
	return err == nil && check == "" && !landingWaitPattern.MatchString(deref(t.ExpectedOutcome)) &&
		!taskRequiresPR(t, req)
}

// A confirmed report can complete bot work directly, before any inbox question exists.
func autoAcceptNonPRBotResult(q *Request, t db.Task, run db.TaskAcceptanceExecutionRow, open []db.TaskOpenAcceptancesRow) (bool, error) {
	bot, err := q.db().TaskManagingBot(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || !canAutoAcceptNonPRBotResult(t, run, bot, deliveryPolicyForProject(q, deref(t.ProjectID)).autoAccept) {
		return false, err
	}
	if missing, err := taskSiteProofMissing(q, t, run.ID); err != nil || missing {
		return false, err
	}
	var legacy []string
	for _, offer := range open {
		var data questionData
		if deref(offer.AskedBy) != "fleet" || json.Unmarshal(offer.Data, &data) != nil ||
			data.EarlierResult || data.Delivery != nil {
			return false, nil
		}
		legacy = append(legacy, offer.ID)
	}
	if _, judge, err := noChangeResult(q, t, run.ID); err != nil || judge {
		return false, err
	}
	reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: run.SessionID})
	if err != nil || reply {
		return false, err
	}
	selected, err := eligibleTaskResult(q, t.ID, false, false, true, nil)
	var conflict *HTTPError
	if errors.As(err, &conflict) && conflict.Code == 409 {
		return false, nil
	}
	if err != nil || selected.id != run.ID || len(selected.artifacts) == 0 {
		return false, err
	}
	rejected, err := q.db().TaskDeliveryRejections(q.ctx(), t.ID)
	if err != nil || slices.ContainsFunc(rejected, func(r db.TaskDeliveryRejectionsRow) bool { return r.ExecutionID == selected.id }) {
		return false, err
	}
	if err := questionsWithdraw(q, legacy); err != nil {
		return false, err
	}
	basis := acceptanceBasis{executionID: selected.id, policy: "project automatic acceptance"}
	basis.addNote(selected.carriedNote)
	if err := acceptTaskResult(q, t.ID, "fleet", selected.artifacts, basis); err != nil {
		return false, err
	}
	return true, audit(q, t.ID, "result_auto_accepted", nil, selected.id, auditExtra{ProjectID: t.ProjectID})
}

var briefObservationWindow = regexp.MustCompile(`(?im)^[ \t]*(?:[-*][ \t]+)?how to check:[ \t]*for[ \t]+[[:alnum:]-]+[ \t]+(?:consecutive[ \t]+)?days?\b`)

func taskLiveCheck(t db.Task) (string, error) {
	var policy struct {
		LiveCheck          any             `json:"liveCheck"`
		LegacyRequirements json.RawMessage `json:"legacyRequirements"`
	}
	if len(t.CompletionRequirements) > 0 {
		cr, err := normalizeCompletionRequirements(t.CompletionRequirements)
		if err != nil || json.Unmarshal(cr, &policy) != nil || len(policy.LegacyRequirements) != 0 {
			return "", fail(409, "The task's live check requirement needs correction.")
		}
	}
	switch v := policy.LiveCheck.(type) {
	case string:
		if check := strings.TrimSpace(v); check != "" {
			return check, nil
		}
	case bool:
		if v {
			return firstString(landingCheckLine(deref(t.ExpectedOutcome)), "Verify the delivered result on its live target."), nil
		}
	case nil:
	default:
		return "", fail(409, "The task's live check requirement needs correction.")
	}
	brief := deref(t.ExpectedOutcome)
	check := landingCheckLine(brief)
	if check == "" && briefObservationWindow.MatchString(brief) {
		// Keep the old proof unkeyed so the operator can use the existing registration path.
		return "", errUnconfiguredObservation
	}
	return check, nil
}

func landingCheckLine(outcome string) string {
	for _, line := range strings.Split(outcome, "\n") {
		if landingWaitPattern.MatchString(line) && strings.Contains(strings.ToLower(line), "live check") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

type taskIntakeReply struct {
	contract.TaskDetail
	LiveCheckHint string `json:"liveCheckHint,omitempty"`
}

func taskIntakeDetail(detail contract.TaskDetail) taskIntakeReply {
	task := db.Task{ExpectedOutcome: detail.ExpectedOutcome, CompletionRequirements: detail.CompletionRequirements}
	return taskIntakeReply{TaskDetail: detail, LiveCheckHint: taskLiveCheckHint(task)}
}

const checkScopeExclusion = `(?:out of scope|not (?:part of|in scope for|required (?:for|in)) (?:this|the) task|(?:done|handled|made|run|performed|covered) (?:elsewhere|separately|in (?:another|a separate|a follow-up) task))`

var (
	briefSentences = regexp.MustCompile(`(?m)[^\r\n]+?(?:[.!?][ \t]+|\r?$)`)
	briefCheckLead = regexp.MustCompile(`(?i)^(?:(?:[-*]|\d+[.)])[ \t]+)?(?:(?:proof|verification|how to check|acceptance(?: check)?):[ \t]*)?`)
	postInstall    = regexp.MustCompile(`(?i)\b(?:after (?:the )?(?:install(?:ation)?|deploy(?:ment)?|landing|release lands)|after (?:it|the change) (?:lands|is installed|is deployed)|once (?:installed|deployed|it lands)|on the installed (?:version|release|build)|post[- ](?:install(?:ation)?|deploy(?:ment)?|landing))\b`)
	preInstall     = regexp.MustCompile(`(?i)\bbefore (?:the )?(?:merg(?:e|ing)|deploy(?:ment|ing)?|install(?:ation|ing)?|landing|release)\b`)
	checkRequest   = regexp.MustCompile(`(?i)^(?:(?:the worker|we|I) (?:must|will|should) )?(?:(?:check|recheck|verify|validate|confirm|read|test|smoke[- ]test)\b|(?:run|repeat) (?:\S+ ){0,3}(?:browser|checks?|tests?|smoke|verification)\b)`)
	checkAfterOpen = regexp.MustCompile(`(?i)^(?:open|visit|navigate to|load)\b.*\b(?:and|then) (?:check|verify|validate|confirm)\b`)
	checkRequired  = regexp.MustCompile(`(?i)\b(?:check|verification)\b.*\b(?:is required|must be (?:run|done|made|performed))\b`)
	checkExcluded  = regexp.MustCompile(`(?i)^(?:no|skip|omit)\b|\b(?:` + checkScopeExclusion + `|in (?:another|a separate|a follow-up) task)\b`)
	checkHandoff   = regexp.MustCompile(`(?i)^(?:the|this|that) (?:live |browser |smoke )?(?:check|verification) (?:is|will be) ` + checkScopeExclusion + `[.!?]?$`)
)

func taskLiveCheckHint(t db.Task) string {
	// Use the delivery rule for registered checks, including legacy brief declarations.
	if check, err := taskLiveCheck(t); check != "" || err != nil {
		return ""
	}
	sentences := briefSentences.FindAllString(deref(t.ExpectedOutcome), -1)
	for i, match := range sentences {
		sentence := strings.TrimSpace(match)
		request := briefCheckLead.ReplaceAllString(sentence, "")
		timing := postInstall.FindStringIndex(request)
		if timing == nil || preInstall.MatchString(request[:timing[0]]) {
			continue
		}
		if timing[0] == 0 {
			request = strings.TrimLeft(request[timing[1]:], " ,:\t—–-")
		}
		if checkExcluded.MatchString(request) || !(checkRequest.MatchString(request) || checkAfterOpen.MatchString(request) || checkRequired.MatchString(request)) {
			continue
		}
		if i+1 < len(sentences) && checkHandoff.MatchString(strings.TrimSpace(sentences[i+1])) {
			continue
		}
		return "Set completionRequirements.liveCheck. Without it, Fleet closes automatically accepted tasks at installation. The brief says “" + sentence + "”"
	}
	return ""
}

func installedCheckTarget(pr deliveryMergedPR) string {
	return frameHash([]string{pr.URL, pr.Branch, pr.HeadSHA, pr.MergeSHA, pr.Stage, pr.Release, pr.ReleaseTarget, pr.DeliveredAt})
}

func deliveryCheckKey(taskID, requirement string, pr deliveryMergedPR) string {
	parts := []string{taskID, requirement, pr.URL, pr.HeadSHA, pr.MergeSHA, pr.Stage, pr.Release}
	if pr.GitLab != nil {
		parts = append(parts, pr.GitLab.Policy)
	}
	return frameHash(parts)
}

func retainedDelivery(row db.TaskDeliveryResult) (deliveryMergedPR, error) {
	var snapshot deliverySnapPR
	err := json.Unmarshal(row.Proof, &snapshot)
	pr := snapshot.deliveryMerge()
	pr.Delivered = snapshot.SnapDelivered
	return pr, err
}

func taskDeliveryVerified(q *Request, t db.Task, requirement string, pr deliveryMergedPR) (bool, error) {
	verified, _, err := taskDeliveryVerification(q, t, requirement, pr)
	return verified, err
}

func taskDeliveryVerification(q *Request, t db.Task, requirement string, pr deliveryMergedPR) (bool, string, error) {
	if pr.Delivered {
		if wait, err := scheduledStallObservation(q, t, time.Now()); err != nil || wait.Reason != "" {
			return false, "", err
		}
	}
	if requirement == "" {
		return pr.Delivered, "not_required", nil
	}
	milestone, err := taskDeliveryMilestoneRecord(q, t, requirement, pr)
	if err != nil {
		return false, "", err
	}
	if milestone.VerifiedAt != nil {
		if milestone.Attempt == 0 {
			return true, "unadmitted", nil
		}
		return true, deliveryVerifyAttempt(int(milestone.Attempt)), nil
	}
	external, err := externalLiveCheckMilestone(q, t, requirement, pr)
	return external != nil, "external", err
}

// taskDeliveryMilestone returns the required delivery or live verification time.
func taskDeliveryMilestone(q *Request, t db.Task, requirement string, pr deliveryMergedPR) (*time.Time, error) {
	milestone, err := taskDeliveryMilestoneRecord(q, t, requirement, pr)
	if err != nil || milestone.VerifiedAt != nil || requirement == "" {
		return milestone.VerifiedAt, err
	}
	return externalLiveCheckMilestone(q, t, requirement, pr)
}

func taskDeliveryMilestoneRecord(q *Request, t db.Task, requirement string, pr deliveryMergedPR) (db.TaskDeliveryVerifiedAtRow, error) {
	if !pr.Delivered {
		return db.TaskDeliveryVerifiedAtRow{}, nil
	}
	at, err := time.Parse(time.RFC3339, pr.DeliveredAt)
	if err != nil {
		return db.TaskDeliveryVerifiedAtRow{}, nil
	}
	if requirement == "" {
		return db.TaskDeliveryVerifiedAtRow{VerifiedAt: &at}, nil
	}
	verified, err := q.db().TaskDeliveryVerifiedAt(q.ctx(), db.TaskDeliveryVerifiedAtParams{
		TaskID: &t.ID, VerificationKey: deliveryCheckKey(t.ID, requirement, pr), DeliveredAt: pgtype.Timestamptz{Time: at, Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.TaskDeliveryVerifiedAtRow{}, nil
	}
	return verified, err
}

func taskDeliveryInstalled(pr deliveryMergedPR) bool {
	return pr.Delivered && pr.Stage == string(contract.DeliveryStageInstalled) && !pr.RollbackConfirmed &&
		validCommitSHA(pr.HeadSHA) && validCommitSHA(pr.MergeSHA)
}

// taskDeliveryEndsAtMerge: the observer confirmed a merge as the last stage, because Fleet observes no release or
// deployment of that repository. Fleet's own merge, and one whose project has a deployment policy, is not delivered yet.
func taskDeliveryEndsAtMerge(pr deliveryMergedPR) bool {
	merged, err := time.Parse(time.RFC3339, pr.MergedAt)
	delivered, deliveredErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	return pr.Delivered && pr.Stage == string(contract.DeliveryStageMerged) && !pr.RollbackConfirmed && pr.Number > 0 &&
		err == nil && deliveredErr == nil && !delivered.Before(merged) &&
		validCommitSHA(pr.HeadSHA) && validCommitSHA(pr.MergeSHA)
}

func deliverySupersedesExecution(pr deliveryMergedPR, endedAt *time.Time, outcome string) bool {
	cutoff := pr.DeliveredAt
	if outcome == "failed" {
		// Failed reports at or after merge may contain evidence about delivery.
		cutoff = pr.MergedAt
	}
	at, err := time.Parse(time.RFC3339, cutoff)
	return err == nil && endedAt != nil && endedAt.Before(at)
}

func verifiedSupersedingDelivery(q *Request, duplicate, source db.Task, prURL string) (deliveryMergedPR, error) {
	proof, err := q.db().TaskDeliveryProof(q.ctx(), source.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return deliveryMergedPR{}, errRequiredRecoverySiblingProof
	}
	if err != nil {
		return deliveryMergedPR{}, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return deliveryMergedPR{}, err
	}
	policy := deliveryPolicyForProject(q, deref(duplicate.ProjectID))
	if deref(proof.ProjectID) != deref(duplicate.ProjectID) || pr.URL != prURL ||
		!installedSupersedingDelivery(pr, policy) {
		return deliveryMergedPR{}, fail(409, "The selected PR has no verified merge and installation in this project")
	}
	req, err := taskAcceptancePolicy(duplicate)
	if err != nil {
		return deliveryMergedPR{}, err
	}
	destination := strings.TrimSpace(deref(duplicate.ResultDestination))
	if (strings.Contains(destination, "/-/merge_requests/") && destination != pr.URL) ||
		!taskSelectsRetainedDelivery(duplicate, req, pr, policy) {
		return deliveryMergedPR{}, fail(409, "The selected PR conflicts with the duplicate task's delivery requirements")
	}
	check, err := taskLiveCheck(source)
	if err != nil {
		return deliveryMergedPR{}, err
	}
	verified, err := taskDeliveryVerified(q, source, check, pr)
	if err != nil {
		return deliveryMergedPR{}, err
	}
	if !verified || proof.VerificationKey != deliveryCheckKey(source.ID, check, pr) {
		return deliveryMergedPR{}, errRequiredRecoverySiblingLiveCheck
	}
	// Closed tasks no longer receive rollout updates. Recheck current host evidence before reusing their proof.
	rollout, err := unscoped(q, func() (taskDeliveryRollout, error) { return observeFleetTaskRollout(q, uiServed()) })
	if err != nil {
		return deliveryMergedPR{}, err
	}
	if len(rollout.installation(pr.Release)) == 0 {
		return deliveryMergedPR{}, errRequiredRecoverySiblingRollout
	}
	return pr, nil
}

func installedSupersedingDelivery(pr deliveryMergedPR, policy deliveryProjectPolicy) bool {
	required := releaseVersionOf(pr.Release)
	if !pr.Delivered || pr.Stage != string(contract.DeliveryStageInstalled) || pr.RollbackConfirmed ||
		!pr.ReleaseCovered || !validCommitSHA(pr.ReleaseTarget) || !validCommitSHA(pr.HeadSHA) ||
		!validCommitSHA(pr.MergeSHA) || pr.Number <= 0 || !deliveryRepositoryAllowed(policy, pr) ||
		!deliveryReleaseTag(pr.Release) || !releaseVersionRe.MatchString(required) {
		return false
	}
	target := "coordinator"
	if uiOnlyRelease(pr.Release) {
		target = "site"
	}
	merged, mergeErr := time.Parse(time.RFC3339, pr.MergedAt)
	installed, installErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	return mergeErr == nil && installErr == nil && !installed.Before(merged) &&
		slices.ContainsFunc(pr.InstalledOn, func(host taskDeliveryHostProof) bool {
			return host.Target == target && releaseVersionRe.MatchString(host.Version) &&
				!olderVersion(host.Version, required)
		})
}

const nativeBindingPreparationFailure = "preparation failed: native account/session binding mismatch"

func isNativeBindingPreparationFailure(run db.TaskAcceptanceExecutionRow) bool {
	return run.Kind == db.ExecutionKindAgentRun && run.State == db.ExecutionStateFailed &&
		run.Observation == db.ObservationConfirmed && run.StartedAt == nil && run.EndedAt != nil &&
		deref(run.SessionID) != "" && run.Outcome == "" && deref(run.Problem) == nativeBindingPreparationFailure
}

func installedDeliveryBeforeBindingFailure(t db.Task, run db.TaskAcceptanceExecutionRow, proof db.TaskDeliveryResult, pr deliveryMergedPR, policy deliveryProjectPolicy) bool {
	if !isNativeBindingPreparationFailure(run) || proof.TaskID != t.ID || deref(proof.ProjectID) != deref(t.ProjectID) ||
		!pr.Delivered || pr.Stage != string(contract.DeliveryStageInstalled) || pr.RollbackConfirmed ||
		!pr.ReleaseCovered || !validCommitSHA(pr.ReleaseTarget) || !validCommitSHA(pr.HeadSHA) ||
		!validCommitSHA(pr.MergeSHA) || pr.Number <= 0 || !deliveryRepositoryAllowed(policy, pr) ||
		!releaseVersionRe.MatchString(releaseVersionOf(pr.Release)) || uiOnlyRelease(pr.Release) ||
		!slices.ContainsFunc(pr.InstalledOn, func(host taskDeliveryHostProof) bool { return host.Target == "coordinator" }) {
		return false
	}
	deliveredAt, err := time.Parse(time.RFC3339, pr.DeliveredAt)
	if err != nil || !deliveredAt.Before(*run.EndedAt) {
		return false
	}
	requirement, err := taskLiveCheck(t)
	if err != nil || proof.VerificationKey != deliveryCheckKey(t.ID, requirement, pr) {
		return false
	}
	req, err := taskAcceptancePolicy(t)
	return err == nil && taskSelectsRetainedDelivery(t, req, pr, policy)
}

func taskSelectsRetainedDelivery(t db.Task, req taskCompletionReq, pr deliveryMergedPR, policy deliveryProjectPolicy) bool {
	if req.Branch != "" && req.Branch != pr.Branch {
		return false
	}
	// The retained row already correlates the PR to the task. Recheck explicit
	// PR selectors without a session/forge fallback in case the task changed.
	destination := deref(t.ResultDestination)
	if req.PrNumber != nil || req.PullRequest != nil || req.PrURL != "" || len(explicitPRRefs(destination)) > 0 {
		req.Branch = "" // A matching branch cannot substitute for an explicitly selected PR.
		candidate := db.TaskDeliveryCandidatesRow{
			CompletionRequirements: jsonBytes(req), ResultDestination: destination,
		}
		match, ok := matchTaskDeliveredPR(candidate, policy, nil, nil, []deliveryMergedPR{pr})
		return ok && match.Stage == pr.Stage
	}
	return true
}

func withdrawDeliveredBindingFailureCard(q *Request, t db.Task, run db.TaskAcceptanceExecutionRow, proof db.TaskDeliveryResult) (bool, error) {
	if proof.TaskID == "" || !isNativeBindingPreparationFailure(run) ||
		(t.State != db.TaskStateInProgress && t.State != db.TaskStateWaiting) {
		return false, nil
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil || !installedDeliveryBeforeBindingFailure(t, run, proof, pr, deliveryPolicyForProject(q, deref(t.ProjectID))) {
		return false, err
	}
	pending, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &t.ID})
	if err != nil || pending {
		return false, err
	}
	reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: run.SessionID})
	if err != nil || reply {
		return reply, err
	}
	ids, err := q.db().TaskBindingFailureQuestions(q.ctx(), db.TaskBindingFailureQuestionsParams{TaskID: &t.ID, ExecutionID: &run.ID})
	if err != nil {
		return false, err
	}
	reason := fmt.Sprintf("The exact task delivery in PR #%d was verified installed before the native binding failure.", pr.Number)
	withdrawal := jsonBytes(struct {
		Reason string `json:"reason"`
		Actor  string `json:"actor"`
		At     int64  `json:"at"`
	}{reason, "fleet", nowMs()})
	for _, id := range ids {
		moved, err := questionTransition(q, id, questionEvent{To: "withdrawn", Withdrawal: withdrawal})
		if err != nil {
			return false, err
		}
		if moved {
			if err := audit(q, "question:"+id, "state", "open", "withdrawn", auditExtra{ProjectID: t.ProjectID, Reason: reason}); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func reportDeliveredBindingFailure(q *Request, t db.Task, run db.TaskAcceptanceExecutionRow, proof db.TaskDeliveryResult) error {
	blocked, err := waitReason(q, t.ID)
	if err != nil || blocked != "" {
		return err
	}
	reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: run.SessionID})
	if err != nil || reply {
		return err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return err
	}
	requirement, err := taskLiveCheck(t)
	if err != nil {
		return err
	}
	verified, err := taskDeliveryVerified(q, t, requirement, pr)
	if err != nil {
		return err
	}
	reason := fmt.Sprintf("PR #%d was verified installed in %s. A later turn stopped during preparation because its native account and session binding did not match.", pr.Number, pr.Release)
	if verified {
		offered, err := earlierDeliveryOffer(q, t, pr)
		var conflict *HTTPError
		if err != nil && (!errors.As(err, &conflict) || conflict.Code != 409) {
			return err
		}
		if offered {
			return problemClose(q, taskRecoveryCause(t.ID, "delivery"))
		}
	} else {
		reason += " The required live check is still open."
	}
	return taskRecoveryProblem(q, t, run.ID, deref(run.SessionID), reason, "delivery")
}

// eligibleTaskResult selects the task's result; every path then passes the
// shared installed-evidence guards (see guardInstalledSelection).
func eligibleTaskResult(q *Request, taskID string, earlier, pending, requireReport bool, delivery *deliveryMergedPR) (taskAcceptanceResult, error) {
	return eligibleTaskResultWithLatest(q, taskID, earlier, pending, requireReport, delivery, nil)
}

func eligibleTaskResultWithLatest(q *Request, taskID string, earlier, pending, requireReport bool, delivery *deliveryMergedPR, latest *db.TaskAcceptanceExecutionRow) (taskAcceptanceResult, error) {
	result, err := selectTaskResult(q, taskID, earlier, pending, requireReport, delivery, latest)
	var refusal *HTTPError
	if !earlier && errors.As(err, &refusal) && refusal.Code == 409 {
		// A purge or contradiction on the turn that would have been selected still blocks the fallback.
		if selected, lerr := acceptanceExecution(q, taskID, false, latest); lerr == nil {
			if gerr := guardInstalledSelectionWithLatest(q, taskID, selected.ID, latest); selectionBlocked(gerr) {
				return taskAcceptanceResult{}, gerr
			}
		}
	}
	if err == nil && !earlier {
		if err := guardOwedResult(q, taskID); err != nil {
			return taskAcceptanceResult{}, err
		}
	}
	if err != nil || result.id == "" {
		return result, err
	}
	if err := guardInstalledSelectionWithLatest(q, taskID, result.id, latest); err != nil || earlier {
		return result, err
	}
	return guardMergedSelection(q, taskID, result)
}

// guardOwedResult: a lost required file stays owed whatever later runs report, so it takes the existing result
// reconciliation route (task-lifecycle.md#owed-results). An explicitly selected earlier result is the requester's decision.
func guardOwedResult(q *Request, taskID string) error {
	if b := q.waitingBatch; b != nil && b.eligibleTasks[taskID] && !b.linkedExecution[taskID] {
		// TaskOwedResult requires a visible prior execution in this snapshot.
		return nil
	}
	owed, err := q.db().TaskOwedResult(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if owed.Pending {
		return fail(409, fmt.Sprintf("Required result %s of run %s is still uploading", owed.Name, owed.ExecutionID))
	}
	return &HTTPError{Code: 409, kind: errRetainedResultReconciliation, Msg: fmt.Sprintf(
		"Required result %s of run %s was never stored. Another result does not replace it; save that file on this task.",
		owed.Name, owed.ExecutionID)}
}

// guardMergedSelection applies to every selection at a delivery that ends at the merge, whichever path chose the
// result: no refused artifact, and no original the exact publisher still owes. An explicitly requested earlier result
// is the requester's own decision and skips it.
func guardMergedSelection(q *Request, taskID string, result taskAcceptanceResult) (taskAcceptanceResult, error) {
	t, err := taskLoad(q, taskID)
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	pr, err := requestedAcceptanceDelivery(q, t, req, deliveryPolicyForProject(q, deref(t.ProjectID)))
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	if pr == nil || !taskDeliveryEndsAtMerge(*pr) {
		return result, nil
	}
	if err := guardMergedPublisher(q, t, *pr, result); err != nil {
		return taskAcceptanceResult{}, err
	}
	return checkDeliveredArtifactRefusals(q, t, result)
}

// guardMergedPublisher blocks another run's result while a required original of the exact publisher is not stored. A
// stored original of the same name replaces it, and so does a separate conversation's own required evidence.
func guardMergedPublisher(q *Request, t db.Task, pr deliveryMergedPR, result taskAcceptanceResult) error {
	host := urlHost(pr.URL)
	if t.ProjectID == nil || host == "" || pr.Branch == "" {
		return nil
	}
	publisher, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: *t.ProjectID, TaskID: t.ID, Repo: pr.Repo, Host: host,
		Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && publisher.ExecutionID == result.id {
		return nil
	}
	if err != nil {
		return err
	}
	if len(result.required) > 0 {
		published, err := q.db().ExecutionByID(q.ctx(), publisher.ExecutionID)
		if err != nil {
			return err
		}
		selected, err := q.db().ExecutionByID(q.ctx(), result.id)
		if err != nil {
			return err
		}
		if deref(published.SessionID) != deref(selected.SessionID) {
			return nil
		}
	}
	deleted, err := q.db().TaskExecutionHasDeletedRequiredOriginal(q.ctx(), db.TaskExecutionHasDeletedRequiredOriginalParams{
		ExecutionID: &publisher.ExecutionID, TaskID: &t.ID, ProjectID: t.ProjectID,
	})
	if err != nil {
		return err
	}
	if deleted {
		return errPurgedPublisherOriginal
	}
	// An upload can be reserved before its artifact row exists.
	var stalled stalledInstalledOriginal
	if err := checkInstalledOriginalUpload(q, t, pr); errors.Is(err, errPendingInstalledOriginal) || errors.As(err, &stalled) {
		return errUnstoredPublisherOriginal
	} else if err != nil {
		return err
	}
	owed, err := q.db().ArtOfExecution(q.ctx(), db.ArtOfExecutionParams{ExecutionID: &publisher.ExecutionID})
	if err != nil {
		return err
	}
	replacements, err := q.db().ArtOfExecution(q.ctx(), db.ArtOfExecutionParams{ExecutionID: &result.id, StoredOnly: true})
	if err != nil {
		return err
	}
	if unstoredOriginal(owed, replacements) {
		return errUnstoredPublisherOriginal
	}
	return nil
}

// unstoredOriginal: a required original that is not stored, without a stored replacement of the same name.
func unstoredOriginal(owed, replacements []db.Artifact) bool {
	return slices.ContainsFunc(owed, func(a db.Artifact) bool {
		return a.Required && a.State != "stored" && a.TombstonedAt == nil && !strings.HasPrefix(a.Name, "mcp-lifecycle-") &&
			!slices.ContainsFunc(replacements, func(b db.Artifact) bool { return b.Name == a.Name && b.TombstonedAt == nil })
	})
}

// originalsStoredAgain: every required original has a stored one of the same name among the later ones.
func originalsStoredAgain(owed, again []db.Artifact) bool {
	return !slices.ContainsFunc(owed, func(a db.Artifact) bool {
		return a.Required && a.TombstonedAt == nil && !strings.HasPrefix(a.Name, "mcp-lifecycle-") &&
			!slices.ContainsFunc(again, func(b db.Artifact) bool { return b.Name == a.Name && b.TombstonedAt == nil })
	})
}

func selectTaskResult(q *Request, taskID string, earlier, pending, requireReport bool, delivery *deliveryMergedPR, latest *db.TaskAcceptanceExecutionRow) (taskAcceptanceResult, error) {
	t, err := taskLoad(q, taskID)
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	if !openTask[string(t.State)] || t.State == db.TaskStatePaused {
		return taskAcceptanceResult{}, fail(409, "Task does not allow acceptance in its current state")
	}
	if reason, err := waitReason(q, taskID); err != nil || reason != "" {
		if err == nil {
			err = fail(409, "Task has an unresolved "+reason)
		}
		return taskAcceptanceResult{}, err
	}
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	retained, err := requestedAcceptanceDeliveryWithLatest(q, t, req, deliveryPolicyForProject(q, deref(t.ProjectID)), latest)
	if err != nil {
		return taskAcceptanceResult{}, err
	}
	if delivery != nil && (retained == nil || !sameDeliveryRef(retained, delivery)) {
		return taskAcceptanceResult{}, errAcceptanceDeliveryProof
	}
	visual := needsDesignSelection(t) || minorUITask(t)
	if retained != nil {
		pr := *retained
		if !pending && !visual && !earlier && (taskDeliveryInstalled(pr) || taskDeliveryEndsAtMerge(pr)) && deliveryRequirementsKnown(t) {
			result, err := installedCheckedPublisherResult(q, t, pr, false)
			if err != nil || result.id != "" {
				return result, err
			}
		}
		if delivery != nil && !pending && taskDeliveryInstalled(pr) {
			if err := checkDeliveredImplementationReport(q, t, pr); err != nil {
				return taskAcceptanceResult{}, err
			}
			if !visual && !earlier && deliveryRequirementsKnown(t) {
				result, supplied, err := installedTaskResult(q, t, pr)
				if err != nil || supplied {
					return result, err
				}
			}
		}
		if visual {
			selected, err := visualDeliveredResult(q, t, pr, pending)
			return checkInstalledArtifactRefusals(q, t, &pr, selected, err)
		}
	}
	if delivery != nil {
		if !earlier && !pending && taskRequiresHuman(t) && deliveryRequirementsKnown(t) &&
			prDestinationPattern.MatchString(optionalPRDestinationPattern.ReplaceAllString(deref(t.ResultDestination), "")) {
			selected, err := humanDeliveredPublisherResult(q, t, *delivery)
			if err != nil || selected.id != "" {
				return checkInstalledArtifactRefusals(q, t, delivery, selected, err)
			}
		}
		if !deliverySuppliesResult(t, *delivery) {
			requireReport = true
		}
	}
	requireReport = requireReport && (delivery == nil || !deliverySuppliesResult(t, *delivery))
	result, err := acceptanceResultWithLatest(q, taskID, earlier, pending, requireReport, latest)
	if err == nil && retained != nil && (taskDeliveryInstalled(*retained) || taskDeliveryEndsAtMerge(*retained)) && !earlier && len(result.required) > 0 {
		// A required log from a verification turn is not a replacement for
		// an earlier required implementation original.
		checkTurn, err := q.db().TaskDeliveryVerificationOwnsExecution(q.ctx(), result.id)
		if err != nil {
			return taskAcceptanceResult{}, err
		}
		if checkTurn {
			if err := carryEarlierRequiredOriginals(q, taskID, result.id, &result); err != nil {
				return taskAcceptanceResult{}, err
			}
		}
	}
	return checkInstalledArtifactRefusals(q, t, delivery, result, err)
}

func checkInstalledArtifactRefusals(q *Request, t db.Task, delivery *deliveryMergedPR, result taskAcceptanceResult, err error) (taskAcceptanceResult, error) {
	if err != nil || delivery == nil || !taskDeliveryInstalled(*delivery) || result.id == "" {
		return result, err
	}
	return checkDeliveredArtifactRefusals(q, t, result)
}

func checkDeliveredArtifactRefusals(q *Request, t db.Task, result taskAcceptanceResult) (taskAcceptanceResult, error) {
	refused, err := installedResultArtifactRefused(q, t.ID, result.id, result.liveEvidence)
	if refused {
		return taskAcceptanceResult{}, fail(409, "A required implementation artifact could not be stored")
	}
	return result, err
}

func installedResultArtifactRefused(q *Request, taskID, executionID string, liveEvidence []Artifact) (bool, error) {
	rows, err := q.db().TaskEarlierArtifactRefusals(q.ctx(), db.TaskEarlierArtifactRefusalsParams{
		TaskID: &taskID, ExecutionID: executionID,
	})
	if err != nil || len(rows) == 0 {
		return false, err
	}
	rules, err := q.db().ArtTaskArtifactRules(q.ctx(), taskID)
	if err != nil {
		return false, err
	}
	originals, err := q.db().ArtOfExecution(q.ctx(), db.ArtOfExecutionParams{ExecutionID: &executionID, StoredOnly: true})
	if err != nil {
		return false, err
	}
	patterns := taskArtifactPatterns(rules)
	for _, refused := range rows {
		required := refused.Declared || slices.ContainsFunc(patterns, func(pattern string) bool {
			return glob(pattern).MatchString(refused.Name)
		})
		if required &&
			!slices.ContainsFunc(originals, func(a db.Artifact) bool { return a.Name == refused.Name && a.TombstonedAt == nil }) &&
			!slices.ContainsFunc(liveEvidence, func(a Artifact) bool { return a.Name == refused.Name && a.State == "stored" && a.Role == "original" }) {
			return true, nil
		}
	}
	return false, nil
}

// Installation can establish the abandoned publisher's result or supply the PR
// independently of a superseded run.
func installedTaskResult(q *Request, t db.Task, pr deliveryMergedPR) (taskAcceptanceResult, bool, error) {
	var result taskAcceptanceResult
	run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, Acceptance: true})
	if errors.Is(err, pgx.ErrNoRows) {
		return result, false, nil
	}
	if err != nil || run.Kind != db.ExecutionKindAgentRun {
		return result, false, err
	}
	if run.State == db.ExecutionStateFailed && run.Observation == db.ObservationUnconfirmed &&
		deref(run.Problem) == "unknown:abandoned" && run.Outcome != "failed" &&
		!designStageExecution(run) && deref(run.ProjectID) == deref(t.ProjectID) {
		ref, err := url.Parse(pr.URL)
		if err == nil && ref.Hostname() != "" && pr.Branch != "" {
			publisher, err := q.db().TaskDeliveryReviewPublisher(q.ctx(), db.TaskDeliveryReviewPublisherParams{
				ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo,
				Host: ref.Hostname(), Branch: pr.Branch, HeadSha: pr.HeadSHA,
			})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return result, false, err
			}
			if publisher == run.ID {
				selected, err := installedPublisherArtifacts(q, t, run, pr)
				return selected, err == nil, err
			}
		}
	}
	if !deliverySuppliesResult(t, pr) || !idleExecutionNeedsDecision(run) || !deliverySupersedesExecution(pr, run.EndedAt, run.Outcome) {
		return result, false, nil
	}
	requirements, err := artifactRequirement(withTx(q), q.app, run.ID, nil)
	if err != nil {
		return result, false, err
	}
	if requirements.requiredRefused || len(requirements.Missing)+len(requirements.Failed)+len(requirements.Pending)+len(requirements.storedRequired) > 0 {
		return result, false, nil
	}
	required, err := taskHasEarlierRequiredOriginal(q, t.ID, run.ID)
	if err != nil || required {
		return result, false, err
	}
	refused, err := installedResultArtifactRefused(q, t.ID, run.ID, nil)
	if err != nil || refused {
		return result, false, err
	}
	return taskAcceptanceResult{delivery: &pr}, true, nil
}

func installedPublisherArtifacts(q *Request, t db.Task, run db.TaskAcceptanceExecutionRow, pr deliveryMergedPR) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return none, err
	}
	if !taskSelectsRetainedDelivery(t, req, pr, deliveryPolicyForProject(q, deref(t.ProjectID))) {
		return none, fail(409, "The retained delivery no longer matches the task requirements.")
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, run.ID, pr)
	if err != nil {
		return none, err
	}
	if rejected {
		return none, fail(409, "The delivered result was previously rejected.")
	}
	result, err := acceptanceExecutionArtifacts(q, t, run, "")
	if err != nil {
		return none, err
	}
	if len(result.required) == 0 {
		if err := carryEarlierRequiredOriginals(q, t.ID, run.ID, &result); err != nil {
			return none, err
		}
	}
	result.delivery = &pr
	return checkInstalledArtifactRefusals(q, t, &pr, result, nil)
}

// installedCheckedPublisherResult keeps the exact publisher's originals as the result of a delivery at its last stage:
// installed, or merged where the merge is the last stage. Both stages need the same evidence.
func installedCheckedPublisherResult(q *Request, t db.Task, pr deliveryMergedPR, reportlessTail bool) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	requirement, err := taskLiveCheck(t)
	_, installed := deliveryCheckInstallation(pr)
	endsAtMerge := taskDeliveryEndsAtMerge(pr)
	// Without a live check, a later turn of the publisher's own conversation
	// that reports the result can still not displace the exact publisher's originals.
	noCheck := requirement == ""
	if err != nil || t.HeldBy != nil || !installed && !endsAtMerge || (reportlessTail && !noCheck) {
		return none, err
	}
	ref, parseErr := url.Parse(pr.URL)
	landed, timeErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	if parseErr != nil || timeErr != nil || ref.Hostname() == "" || pr.Branch == "" {
		return none, nil
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, Acceptance: true})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil
	}
	if err == nil && !noCheck {
		latest, err = installedCheckEvidenceOwner(q, t, latest, deliveryCheckKey(t.ID, requirement, pr), tsOf(&landed))
	}
	wantOutcome := "succeeded"
	if reportlessTail {
		wantOutcome = ""
	}
	if err != nil || latest.Kind != db.ExecutionKindAgentRun || latest.State != db.ExecutionStateSucceeded ||
		latest.Observation != db.ObservationConfirmed || latest.Outcome != wantOutcome || designStageExecution(latest) || latest.SessionID == nil {
		return none, err
	}
	if !noCheck {
		checkTurn, err := q.db().TaskDeliveryVerificationOwnsExecution(q.ctx(), latest.ID)
		if err != nil || !checkTurn {
			return none, err
		}
	}
	publisher, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: ref.Hostname(),
		Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) || publisher.ExecutionID == latest.ID {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &publisher.ExecutionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil
	}
	// A publisher ends its turn without a report to wait for the review. Without a live check the latest turn of its
	// conversation reported the finished work; a check turn reports the check only.
	needsReport := reportlessTail || !noCheck && !deliverySuppliesResult(t, pr)
	if err != nil || run.Kind != db.ExecutionKindAgentRun || run.State != db.ExecutionStateSucceeded ||
		run.Observation != db.ObservationConfirmed || (run.Outcome != "" && run.Outcome != "succeeded") || designStageExecution(run) ||
		needsReport && run.Outcome != "succeeded" {
		return none, err
	}
	if run.Outcome == "" && !deliverySuppliesResult(t, pr) { // a last turn that stored its own required file is the result
		own, err := artifactRequirement(withTx(q), q.app, latest.ID, nil)
		if err != nil || len(own.storedRequired) > 0 {
			return none, err
		}
	}
	// A publisher outside the latest turn's conversation cannot block or supply its result.
	var continuation db.TaskInstalledCheckContinuesPublisherRow
	if noCheck {
		if deref(run.SessionID) != deref(latest.SessionID) {
			return none, nil
		}
		// Unrelated intervening work also rules the publisher out before its artifacts are read.
		same, err := q.db().TaskSessionContinuesPublisher(q.ctx(), db.TaskSessionContinuesPublisherParams{
			PublisherID: run.ID, LatestID: latest.ID, PublishedAt: publisher.PublishedAt,
			Repo: pr.Repo, Host: ref.Hostname(), Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
		})
		if err != nil || !same.Continued {
			return none, err
		}
		continuation = db.TaskInstalledCheckContinuesPublisherRow{Continued: same.Continued, InterveningIds: same.InterveningIds}
	}
	// An admitted verifier cannot supply an implementation original the exact
	// publisher still owes, even if a later provenance check rules out the pair.
	deleted, err := q.db().TaskExecutionHasDeletedRequiredOriginal(q.ctx(), db.TaskExecutionHasDeletedRequiredOriginalParams{
		ExecutionID: &run.ID, TaskID: &t.ID, ProjectID: t.ProjectID,
	})
	if err != nil {
		return none, err
	}
	if deleted {
		return none, errPurgedPublisherOriginal
	}
	if endsAtMerge && noCheck {
		// No gap completion exists at the merge, so a later turn may store an unstored original again. When it stored
		// every one the publisher owes, it is the result and ordinary selection takes it.
		owed, err := q.db().ArtOfExecution(q.ctx(), db.ArtOfExecutionParams{ExecutionID: &run.ID})
		if err != nil {
			return none, err
		}
		again, err := q.db().ArtOfExecution(q.ctx(), db.ArtOfExecutionParams{ExecutionID: &latest.ID, StoredOnly: true})
		if err != nil {
			return none, err
		}
		if unstoredOriginal(owed, nil) && originalsStoredAgain(owed, again) {
			return none, nil
		}
	}
	result, err := installedPublisherArtifacts(q, t, run, pr)
	if err != nil || (len(result.required) == 0 && noCheck) {
		return none, err
	}
	if !noCheck {
		continuation, err = q.db().TaskInstalledCheckContinuesPublisher(q.ctx(), db.TaskInstalledCheckContinuesPublisherParams{
			PublisherID: run.ID, VerifierID: latest.ID, VerificationKey: deliveryCheckKey(t.ID, requirement, pr),
			DeliveredAt: tsOf(&landed), PublishedAt: publisher.PublishedAt,
			Repo: pr.Repo, Host: ref.Hostname(), Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
		})
		if err != nil || !continuation.Continued {
			return none, err
		}
	}
	reviewed, err := q.db().TaskDeliveryHasIndependentReview(q.ctx(), db.TaskDeliveryHasIndependentReviewParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: ref.Hostname(),
		Branch: pr.Branch, HeadSha: pr.HeadSHA, SessionID: deref(run.SessionID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil
	}
	if err != nil || !reviewed {
		return none, err
	}
	if err := checkDeliveredImplementationReport(q, t, pr); err != nil {
		return none, err
	}
	for _, executionID := range continuation.InterveningIds {
		required, err := installedContinuationOriginals(q, t, executionID)
		if err != nil {
			return none, err
		}
		if len(required) > 0 {
			return none, fail(409, "Intervening work needs its own required result evidence")
		}
	}
	required, err := installedContinuationOriginals(q, t, latest.ID)
	if err != nil {
		return none, err
	}
	if reportlessTail && len(required) != 0 {
		return none, nil
	}
	// A publisher that owes nothing leaves the admitted check's own originals as the evidence.
	if len(result.required)+len(required) == 0 {
		return none, nil
	}
	result.artifacts = append(result.artifacts, required...)
	result.required = append(result.required, required...)
	if endsAtMerge {
		// guardInstalledSelection reads the installed stage only.
		if err := guardDeliveredSelection(q, t, run.ID, pr); err != nil {
			return none, err
		}
		return checkDeliveredArtifactRefusals(q, t, result)
	}
	return result, nil
}

func installedContinuationOriginals(q *Request, t db.Task, executionID string) ([]string, error) {
	// Task-wide patterns are already satisfied by the publisher. Check every
	// continuation's own required artifacts without treating optional diagnostics
	// or the absence of the publisher's files as work from that continuation.
	requirements, err := artifactRequirement(withTx(q), q.app, executionID, nil)
	if err != nil {
		return nil, err
	}
	deleted, err := q.db().TaskExecutionHasDeletedRequiredOriginal(q.ctx(), db.TaskExecutionHasDeletedRequiredOriginalParams{
		ExecutionID: &executionID, TaskID: &t.ID, ProjectID: t.ProjectID,
	})
	if err != nil {
		return nil, err
	}
	if deleted || requirements.requiredRefused || len(requirements.Pending)+len(requirements.Failed) > 0 {
		return nil, fail(409, "Required artifacts are unavailable for the delivery continuation")
	}
	if len(requirements.storedRequired) == 0 {
		return nil, nil
	}
	stored, err := q.db().TaskAcceptanceArtifacts(q.ctx(), db.TaskAcceptanceArtifactsParams{
		ExecutionID: &executionID, TaskID: &t.ID,
	})
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(requirements.storedRequired, func(id string) bool { return !slices.Contains(stored, id) }) {
		return nil, fail(409, "Required artifacts are unavailable for the delivery continuation")
	}
	return requirements.storedRequired, nil
}

// A tail turn that lacks a report or only confirms delivery without replacing
// required originals cannot displace the exact reviewed publisher on a human acceptance offer.
func humanDeliveredPublisherResult(q *Request, t db.Task, pr deliveryMergedPR) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	ref, err := url.Parse(pr.URL)
	if err != nil || pr.Branch == "" {
		return none, nil
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, Acceptance: true})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil
	}
	if err != nil || latest.Kind != db.ExecutionKindAgentRun || latest.State != db.ExecutionStateSucceeded ||
		latest.Observation != db.ObservationConfirmed || (latest.Outcome != "" && latest.Outcome != "succeeded") || designStageExecution(latest) {
		return none, err
	}
	// A successful installed check can retain an earlier publisher only through
	// the admission and publication checks in installedCheckedPublisherResult.
	if latest.Outcome == "succeeded" && taskDeliveryInstalled(pr) {
		if requirement, err := taskLiveCheck(t); err != nil || requirement != "" {
			return none, err
		}
	}
	publisher, err := q.db().TaskDeliveryReviewPublisher(q.ctx(), db.TaskDeliveryReviewPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: ref.Hostname(), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && publisher == "" {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	if latest.Outcome == "succeeded" {
		if latest.ID == publisher {
			return none, nil
		}
		latestReq, err := artifactRequirement(withTx(q), q.app, latest.ID, nil)
		if err != nil || len(latestReq.storedRequired) > 0 {
			return none, err
		}
	}
	run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &publisher})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, nil
	}
	if err != nil || run.Kind != db.ExecutionKindAgentRun || deref(run.ProjectID) != deref(t.ProjectID) || run.SessionID == nil ||
		deref(run.SessionID) != deref(latest.SessionID) {
		return none, err
	}
	if latest.Outcome == "succeeded" {
		pubReq, err := artifactRequirement(withTx(q), q.app, run.ID, nil)
		if err != nil || len(pubReq.storedRequired) == 0 {
			return none, err
		}
	}
	return acceptanceExecutionResult(q, t, run, false, "")
}

// Select the execution that published the exact delivered head. A later
// verification turn can confirm landing but cannot replace the implementation.
func visualDeliveredResult(q *Request, t db.Task, pr deliveryMergedPR, pending bool) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	if pending {
		return none, fail(409, "Task work or a queued continuation is still pending")
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, Acceptance: true})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if designStageExecution(latest) || idleExecutionNeedsDecision(latest) {
		code := "latest_turn_ineligible"
		if latestEndedFailed(latest) {
			code = "latest_turn_failed"
		}
		return none, deliveryRefusal(code, "The latest turn cannot supply implementation or delivery evidence")
	}
	return visualPublishedResult(q, t, pr, !deliverySuppliesResult(t, pr), true, false)
}

func latestEndedFailed(latest db.TaskAcceptanceExecutionRow) bool {
	return latest.Kind == db.ExecutionKindAgentRun && !designStageExecution(latest) &&
		latest.Observation == db.ObservationConfirmed && latest.EndedAt != nil &&
		(latest.State == db.ExecutionStateFailed ||
			latest.State == db.ExecutionStateSucceeded && latest.Outcome == "failed")
}

// Operator recovery offer on an installed delivery with no typed or registered
// live check when the latest turn ended failed after the exact head's publisher.
func installedDeliveryFailedCheckResult(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, pending bool, expected *deliveryMergedPR) (taskAcceptanceResult, bool, error) {
	var none taskAcceptanceResult
	if !latestEndedFailed(latest) {
		return none, false, nil
	}
	liveCheck, err := taskLiveCheck(t)
	if err != nil || liveCheck != "" {
		return none, false, nil
	}
	if !openTask[string(t.State)] || t.State == db.TaskStatePaused {
		return none, false, fail(409, "Task does not allow acceptance in its current state")
	}
	if pending {
		return none, false, fail(409, "Task work or a queued continuation is still pending")
	}
	if reason, err := waitReason(q, t.ID); err != nil || reason != "" {
		if err == nil {
			err = fail(409, "Task has an unresolved "+reason)
		}
		return none, false, err
	}
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return none, false, err
	}
	policy := deliveryPolicyForProject(q, deref(t.ProjectID))
	proof, err := taskDeliveryProof(q, t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return none, false, nil
	}
	if err != nil {
		return none, false, err
	}
	if deref(proof.ProjectID) != deref(t.ProjectID) {
		return none, false, nil
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return none, false, err
	}
	if !taskDeliveryInstalled(pr) || !deliveryRepositoryAllowed(policy, pr) || !taskSelectsRetainedDelivery(t, req, pr, policy) {
		return none, false, nil
	}
	merged, mergeErr := time.Parse(time.RFC3339, pr.MergedAt)
	landed, landErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	if mergeErr != nil || landErr != nil || landed.Before(merged) {
		return none, false, nil
	}
	if deliverySupersedesExecution(pr, latest.EndedAt, "failed") {
		return none, false, nil
	}
	if expected != nil && !sameDeliveryRef(&pr, expected) {
		return none, false, errAcceptanceDeliveryProof
	}
	if wait, err := scheduledStallObservation(q, t, time.Now()); err != nil {
		return none, false, err
	} else if wait.Reason != "" {
		return none, false, fail(409, wait.Reason)
	}
	var result taskAcceptanceResult
	var pubEndedAt *time.Time
	var earlierRequired bool
	if needsDesignSelection(t) || minorUITask(t) {
		result, err = visualPublishedResult(q, t, pr, !deliverySuppliesResult(t, pr), false, false)
		result, err = checkInstalledArtifactRefusals(q, t, &pr, result, err)
		if err != nil {
			return none, false, err
		}
		if result.id != "" {
			pubRun, findErr := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &result.id})
			if findErr != nil && !errors.Is(findErr, pgx.ErrNoRows) {
				return none, false, findErr
			}
			pubEndedAt = pubRun.EndedAt
		}
	} else {
		ref, parseErr := url.Parse(pr.URL)
		if parseErr != nil || ref.Hostname() == "" || pr.Branch == "" {
			return none, false, fail(409, "No verified publisher execution matches the installed delivery")
		}
		publisher, findErr := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
			ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo,
			Host: ref.Hostname(), Branch: pr.Branch, HeadSha: pr.HeadSHA, Number: fmt.Sprint(pr.Number),
		})
		if errors.Is(findErr, pgx.ErrNoRows) || findErr == nil && publisher.ExecutionID == "" {
			return none, false, fail(409, "No verified publisher execution matches the installed delivery")
		}
		if findErr != nil {
			return none, false, findErr
		}
		reviewed, revErr := q.db().TaskDeliveryReviewPublisher(q.ctx(), db.TaskDeliveryReviewPublisherParams{
			ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo,
			Host: ref.Hostname(), Branch: pr.Branch, HeadSha: pr.HeadSHA,
		})
		if errors.Is(revErr, pgx.ErrNoRows) || revErr == nil && reviewed == "" {
			return none, false, fail(409, "No verified publisher execution matches the installed delivery")
		}
		if revErr != nil {
			return none, false, revErr
		}
		run, findErr := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &publisher.ExecutionID})
		if errors.Is(findErr, pgx.ErrNoRows) {
			return none, false, fail(409, "No verified publisher execution matches the installed delivery")
		}
		if findErr != nil {
			return none, false, findErr
		}
		if run.Kind != db.ExecutionKindAgentRun || designStageExecution(run) || deref(run.ProjectID) != deref(t.ProjectID) {
			return none, false, fail(409, "No verified publisher execution matches the installed delivery")
		}
		result, err = acceptanceExecutionResult(q, t, run, !deliverySuppliesResult(t, pr), "")
		if err != nil {
			return none, false, err
		}
		if len(result.required) == 0 {
			earlierRequired, err = taskHasEarlierRequiredOriginal(q, t.ID, run.ID)
			if err != nil {
				return none, false, err
			}
		}
		result.delivery = &pr
		result, err = checkInstalledArtifactRefusals(q, t, &pr, result, nil)
		if err != nil {
			return none, false, err
		}
		pubEndedAt = run.EndedAt
	}
	if result.id == "" || result.id == latest.ID || pubEndedAt == nil || !latest.EndedAt.After(*pubEndedAt) ||
		latest.StartedAt != nil && latest.StartedAt.Before(*pubEndedAt) {
		return none, false, fail(409, "No verified publisher execution matches the installed delivery")
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, result.id, pr)
	if err != nil {
		return none, false, err
	}
	if rejected {
		return none, false, fail(409, "The delivered result was previously rejected.")
	}
	ref, parseErr := url.Parse(pr.URL)
	if parseErr != nil || ref.Hostname() == "" {
		return none, false, fail(409, "No verified publisher execution matches the installed delivery")
	}
	rules, err := q.db().ArtTaskArtifactRules(q.ctx(), t.ID)
	if err != nil {
		return none, false, err
	}
	newer, err := q.db().TaskDeliveryGapHasNewerWork(q.ctx(), db.TaskDeliveryGapHasNewerWorkParams{
		TaskID: &t.ID, ResultID: result.id, AttemptIds: []string{},
		AllowDiagnostics:   len(taskArtifactPatterns(rules)) == 0,
		OrdinaryFollowups:  !minorUITask(t) && !needsDesignSelection(t),
		AllowFailedChecks:  true,
		AllowMergeFollowup: false, Repo: pr.Repo, Host: ref.Hostname(), Number: fmt.Sprint(pr.Number), Branch: pr.Branch, Head: pr.HeadSHA,
		InstalledAt: tsOf(&landed), MergedAt: tsOf(&merged),
	})
	if err != nil {
		return none, false, err
	}
	if newer {
		return none, false, fail(409, "Newer work needs its own result evidence")
	}
	if earlierRequired {
		return none, false, errRetainedResultReconciliation
	}
	return result, true, nil
}

func failedTurnSummary(q *Request, latest db.TaskAcceptanceExecutionRow) (string, error) {
	e, err := executionMaybe(q, latest.ID)
	if err != nil {
		return "", err
	}
	if e != nil && e.Report != nil {
		if summary := strings.TrimSpace(deref(e.Report.Summary)); summary != "" {
			return summary, nil
		}
	}
	if problem := strings.TrimSpace(deref(latest.Problem)); problem != "" {
		if failure := contract.PlainCause(problem, ""); failure != nil {
			return failure.Text, nil
		}
		return problem, nil
	}
	return "The latest turn ended failed without a summary.", nil
}

func visualPublishedResult(q *Request, t db.Task, pr deliveryMergedPR, requireReport, allowLiveEvidence, allowAbandonedPublisher bool) (taskAcceptanceResult, error) {
	var none taskAcceptanceResult
	if !strings.EqualFold(pr.Repo, githubPublicRepo) || pr.Branch == "" || !validCommitSHA(pr.HeadSHA) {
		return none, deliveryRefusal("visual_head_mismatch", "The visual delivery has no exact Fleet repository head")
	}
	publication, err := q.db().TaskLatestVisualPublication(q.ctx(), &t.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil &&
		(publication.Number != fmt.Sprint(pr.Number) || publication.Branch != pr.Branch || publication.Head != pr.HeadSHA) {
		return none, deliveryRefusal("visual_head_mismatch", "The retained delivery is not the task's current published head")
	}
	if err != nil {
		return none, err
	}
	run, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &publication.Execution})
	if errors.Is(err, pgx.ErrNoRows) {
		if needsDesignSelection(t) && taskDeliveryInstalled(pr) {
			return reopenedVisualPublishedResult(q, t, pr, publication.Execution)
		}
		return none, fail(409, "No eligible implementation published the exact delivered head")
	}
	if err != nil {
		return none, err
	}
	if allowAbandonedPublisher && run.Kind == db.ExecutionKindAgentRun && !designStageExecution(run) &&
		run.State == db.ExecutionStateFailed && run.Observation == db.ObservationUnconfirmed &&
		deref(run.Problem) == "unknown:abandoned" && run.Outcome == "" &&
		deliverySupersedesExecution(pr, run.EndedAt, "failed") {
		reviewed, err := q.db().TaskDeliveryReviewPublisher(q.ctx(), db.TaskDeliveryReviewPublisherParams{
			ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo,
			Host: "github.com", Branch: pr.Branch, HeadSha: pr.HeadSHA,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
		if reviewed == run.ID {
			return acceptanceExecutionArtifacts(q, t, run, pr.HeadSHA)
		}
	}
	var liveEvidence []Artifact
	if allowLiveEvidence && abandonedVisualPublisher(t, pr, run) {
		reconciled, ok, err := visualAbandonedPublisherContinuation(q, t, pr, run)
		if err != nil || ok {
			return reconciled, err
		}
	}
	if allowLiveEvidence && latestEndedFailed(run) && run.Outcome == "" {
		reported, ok, err := visualReportingContinuation(q, t, pr, run)
		if err != nil || ok {
			return reported, err
		}
	}
	if allowLiveEvidence && (requireReport || needsDesignSelection(t)) && run.Outcome == "" && run.Kind == db.ExecutionKindAgentRun &&
		run.State == db.ExecutionStateSucceeded && run.Observation == db.ObservationConfirmed {
		liveEvidence, err = visualInstalledEvidence(q, t, pr, run)
		if err != nil {
			return none, err
		}
		if requireReport && len(liveEvidence) == 0 && taskDeliveryInstalled(pr) {
			reported, ok, err := visualReportingContinuation(q, t, pr, run)
			if err != nil || ok {
				return reported, err
			}
		}
	}
	result, err := acceptanceExecutionResult(q, t, run, requireReport && len(liveEvidence) == 0, pr.HeadSHA, liveEvidence...)
	if err == nil {
		result.delivery = &pr
		result.requireHuman = result.requireHuman || len(liveEvidence) > 0
	}
	return result, err
}

// latestTaskWork is the task's latest primary run without the looks at its installed change: a look that somebody starts by
// hand neither hides the result nor takes the work over from the conversation that built it (T-FLT-1672).
func latestTaskWork(q *Request, t db.Task, pr deliveryMergedPR, acceptance bool) (db.TaskAcceptanceExecutionRow, []string, error) {
	var observed []string
	if landed, err := time.Parse(time.RFC3339, pr.DeliveredAt); err == nil && taskDeliveryInstalled(pr) {
		observed, err = q.db().TaskInstalledObservations(q.ctx(), db.TaskInstalledObservationsParams{TaskID: &t.ID, DeliveredAt: tsOf(&landed)})
		if err != nil {
			return db.TaskAcceptanceExecutionRow{}, nil, err
		}
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, Without: observed, Acceptance: acceptance})
	return latest, observed, err
}

// visualReportingContinuation selects a later successful turn of the publisher's conversation, or the publisher itself
// when the live check passed in a conversation of its own.
// A failed publisher can supply originals only for a verified, independently reviewed installation.
// That turn supplies the result; the originals of the publisher and of the turns between stay part of it.
func visualReportingContinuation(q *Request, t db.Task, pr deliveryMergedPR, publisher db.TaskAcceptanceExecutionRow) (taskAcceptanceResult, bool, error) {
	var none taskAcceptanceResult
	latest, observed, err := latestTaskWork(q, t, pr, true)
	if err != nil {
		return none, false, err
	}
	key, _ := installedCheckKeys(t, pr)
	ownCheck := false // the latest result is a check in a conversation of its own; the query below decides whether it counts
	if latest.SessionID != nil && *latest.SessionID != deref(publisher.SessionID) {
		s, err := sessionMaybe(q, *latest.SessionID)
		if err != nil {
			return none, false, err
		}
		ownCheck = s != nil && deliveryCheckOf(s.rest) != nil
	}
	if latest.ID == publisher.ID || latest.Kind != db.ExecutionKindAgentRun || designStageExecution(latest) ||
		latest.State != db.ExecutionStateSucceeded || latest.Observation != db.ObservationConfirmed || latest.Outcome != "succeeded" ||
		publisher.SessionID == nil || !ownCheck && deref(latest.SessionID) != *publisher.SessionID {
		return none, false, nil
	}
	failedPublisher := publisher.State == db.ExecutionStateFailed
	if failedPublisher {
		ok, err := visualInstalledContinuation(q, t, pr, publisher, latest)
		if err != nil || !ok {
			return none, false, err
		}
	}
	published, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: "github.com",
		Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && published.ExecutionID != publisher.ID {
		return none, false, nil
	}
	if err != nil {
		return none, false, err
	}
	same, err := q.db().TaskSessionContinuesPublisher(q.ctx(), db.TaskSessionContinuesPublisherParams{
		PublisherID: publisher.ID, LatestID: latest.ID, PublishedAt: published.PublishedAt,
		Repo: pr.Repo, Host: "github.com", Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA, VerificationKey: key,
		Observations: observed,
	})
	if err != nil || !same.Continued {
		return none, false, err
	}
	var result taskAcceptanceResult
	other := publisher.ID
	if ownCheck { // it implements nothing: the publisher stays the result, and the passed check is its report
		result, err = acceptanceExecutionArtifacts(q, t, publisher, pr.HeadSHA)
		other = latest.ID
	} else {
		result, err = acceptanceExecutionResult(q, t, latest, true, pr.HeadSHA)
	}
	if err != nil {
		return none, false, err
	}
	for _, id := range append(same.InterveningIds, other) {
		originals, err := installedContinuationOriginals(q, t, id)
		if err != nil {
			return none, false, err
		}
		result.artifacts = append(result.artifacts, originals...)
		result.required = append(result.required, originals...)
	}
	result.delivery = &pr
	result.requireHuman = failedPublisher
	return result, true, nil
}

func visualInstalledContinuation(q *Request, t db.Task, pr deliveryMergedPR, publisher, latest db.TaskAcceptanceExecutionRow) (bool, error) {
	requirement, err := taskLiveCheck(t)
	_, installed := deliveryCheckInstallation(pr)
	if err != nil || !installed || requirement == "" || t.HeldBy != nil {
		return false, err
	}
	landed, _ := time.Parse(time.RFC3339, pr.DeliveredAt) // validated by deliveryCheckInstallation
	if latest.StartedAt == nil || latest.StartedAt.Before(landed) || latest.EndedAt == nil || latest.EndedAt.Before(*latest.StartedAt) {
		return false, nil
	}
	// This recovery requires the check of this exact installation. The proof
	// can come from a turn before the current result.
	verified, err := taskDeliveryMilestoneRecord(q, t, requirement, pr)
	if err != nil || verified.VerifiedAt == nil {
		return false, err
	}
	if err := guardDeliveredSelection(q, t, publisher.ID, pr); err != nil {
		return false, err
	}
	reviewed, err := q.db().TaskDeliveryHasIndependentReview(q.ctx(), db.TaskDeliveryHasIndependentReviewParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: "github.com",
		Branch: pr.Branch, HeadSha: pr.HeadSHA, SessionID: *publisher.SessionID,
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !reviewed {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if needsDesignSelection(t) {
		if _, err := visualResultAdmissions(q, t, publisher.ID); err != nil {
			return false, err
		}
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, publisher.ID, pr)
	if rejected {
		return false, fail(409, "The delivered result was previously rejected.")
	}
	return !rejected, err
}

func abandonedVisualPublisher(t db.Task, pr deliveryMergedPR, run db.TaskAcceptanceExecutionRow) bool {
	return t.HeldBy == nil &&
		run.Kind == db.ExecutionKindAgentRun && !designStageExecution(run) &&
		deref(run.ProjectID) == deref(t.ProjectID) &&
		run.State == db.ExecutionStateFailed && run.Observation == db.ObservationUnconfirmed &&
		deref(run.Problem) == "unknown:abandoned" && run.Outcome == "" &&
		run.SessionID != nil && *run.SessionID != "" &&
		deliverySupersedesExecution(pr, run.EndedAt, "failed")
}

// Reconcile an abandoned visual publisher turn with a later confirmed successful
// primary continuation in the same task and conversation after verified installation.
func visualAbandonedPublisherContinuation(q *Request, t db.Task, pr deliveryMergedPR, run db.TaskAcceptanceExecutionRow) (taskAcceptanceResult, bool, error) {
	var none taskAcceptanceResult
	if !taskDeliveryInstalled(pr) || !pr.ReleaseCovered || len(pr.InstalledOn) == 0 || !validCommitSHA(pr.ReleaseTarget) {
		return none, false, nil
	}
	merged, mergeErr := time.Parse(time.RFC3339, pr.MergedAt)
	published, publishErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	if mergeErr != nil || publishErr != nil || published.Before(merged) {
		return none, false, nil
	}
	reviewed, err := q.db().TaskDeliveryHasIndependentReview(q.ctx(), db.TaskDeliveryHasIndependentReviewParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: "github.com",
		Branch: pr.Branch, HeadSha: pr.HeadSHA, SessionID: *run.SessionID,
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !reviewed {
		return none, false, nil
	}
	if err != nil {
		return none, false, err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, Acceptance: true})
	if errors.Is(err, pgx.ErrNoRows) {
		return none, false, nil
	}
	if err != nil {
		return none, false, err
	}
	if latest.ID == run.ID || latest.Kind != db.ExecutionKindAgentRun || designStageExecution(latest) ||
		deref(latest.ProjectID) != deref(t.ProjectID) || latest.SessionID == nil || *latest.SessionID != *run.SessionID ||
		latest.State != db.ExecutionStateSucceeded || latest.Observation != db.ObservationConfirmed || latest.Outcome != "succeeded" ||
		latest.StartedAt == nil || run.EndedAt == nil || latest.StartedAt.Before(*run.EndedAt) ||
		latest.EndedAt == nil || latest.EndedAt.Before(published) {
		return none, false, nil
	}
	rejected, err := deliveryRejectedEarlier(q, t.ID, run.ID, pr)
	if err != nil {
		return none, false, err
	}
	if rejected {
		return none, false, fail(409, "The delivered result was previously rejected.")
	}
	if needsDesignSelection(t) {
		if _, err := visualResultAdmissions(q, t, run.ID); err != nil {
			return none, false, err
		}
	}
	result, err := acceptanceExecutionResult(q, t, latest, true, pr.HeadSHA)
	if err != nil {
		return none, false, err
	}
	verified, err := q.db().TaskVisualRecoveryInstalledEvidence(q.ctx(), db.TaskVisualRecoveryInstalledEvidenceParams{
		TaskID: t.ID, ExecutionID: latest.ID, Url: pr.URL, HeadSha: pr.HeadSHA,
		MergeSha: pr.MergeSHA, ReleaseTag: pr.Release, ReleaseTarget: pr.ReleaseTarget,
	})
	if err != nil {
		return none, false, err
	}
	if !verified {
		return none, false, fail(409, "The recovery continuation has no required original confirming the exact release after verified installation")
	}
	result.delivery = &pr
	result.requireHuman = true
	return result, true, nil
}

func visualInstalledEvidence(q *Request, t db.Task, pr deliveryMergedPR, run db.TaskAcceptanceExecutionRow) ([]Artifact, error) {
	destination := "Fleet task and merged PR on " + pr.Repo + ", with exact installed-release live check retained on the task"
	if !needsDesignSelection(t) || t.HeldBy != nil ||
		(!deliverySuppliesResult(t, pr) && !strings.EqualFold(strings.TrimSpace(deref(t.ResultDestination)), destination)) ||
		!pr.Delivered || pr.Stage != string(contract.DeliveryStageInstalled) || pr.RollbackConfirmed ||
		!pr.ReleaseCovered || len(pr.InstalledOn) == 0 || !validCommitSHA(pr.ReleaseTarget) || !validCommitSHA(pr.MergeSHA) {
		return nil, nil
	}
	deliveryOnly := t
	deliveryOnly.ResultDestination = &pr.URL
	if !deliverySuppliesResult(deliveryOnly, pr) {
		return nil, nil
	}
	requirement, err := taskLiveCheck(t)
	if err != nil || requirement == "" {
		return nil, err
	}
	landed, err := time.Parse(time.RFC3339, pr.DeliveredAt)
	if err != nil {
		return nil, nil
	}
	admissions, err := visualResultAdmissions(q, t, run.ID)
	if err != nil {
		return nil, err
	}
	rows, err := q.db().TaskVisualInstalledEvidence(q.ctx(), db.TaskVisualInstalledEvidenceParams{
		TaskID: &t.ID, SessionID: run.SessionID, Publisher: run.ID, Admissions: admissions,
		VerificationKey: deliveryCheckKey(t.ID, requirement, pr), DeliveredAt: pgtype.Timestamptz{Time: landed, Valid: true},
	})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	executions := map[string]bool{rows[0].VerificationID: true}
	originals := make([]Artifact, 0, len(rows))
	for _, row := range rows {
		originals = append(originals, artifactOf(row.Artifact))
		if row.Artifact.ExecutionID != nil {
			executions[*row.Artifact.ExecutionID] = true
		}
	}
	for executionID := range executions {
		requirements, err := artifactRequirement(withTx(q), q.app, executionID, nil)
		if err != nil {
			return nil, err
		}
		if requirements.requiredRefused {
			return nil, fail(409, "A required verification artifact could not be stored")
		}
	}
	return originals, nil
}

// Revisit retained delivery at startup even if an earlier wake ended in recovery.
// The lifecycle reducer rechecks acceptance and owns any resulting transition.
func wakeRetainedTaskDelivery(q *Request, id string) error {
	t, err := taskLoad(q, id)
	if err != nil || t.State != db.TaskStateWaiting || t.HeldBy != nil || t.AcceptedAt != nil {
		return err
	}
	pending, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &id})
	if err != nil || pending {
		return err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil || !pr.Delivered {
		return err
	}
	return wakeTask(q, id)
}

func deliveryRequirementsKnown(t db.Task) bool {
	// Independent deliverables must remain with their own acceptance evidence. The current typed policy covers
	// PR identity, verification, human approval and stored artifacts. Unknown requirements require the worker report.
	var requirements rawObject
	if len(t.CompletionRequirements) > 0 {
		cr, err := normalizeCompletionRequirements(t.CompletionRequirements)
		if err != nil || json.Unmarshal(cr, &requirements) != nil {
			return false
		}
	}
	for key := range requirements {
		switch key {
		case "autoAccept", "acceptance", "prNumber",
			"pullRequest", "prUrl", "branch", "liveCheck", "liveCheckRegistration", "artifacts",
			"requiredCapabilities": // what a host must have, not something the task delivers
		case "visualImpact":
			if designImpactOf(t.CompletionRequirements) != "nonvisual" && !needsDesignSelection(t) && !minorUITask(t) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isGitLabDelivery(pr deliveryMergedPR) bool {
	return pr.GitLab != nil || pr.gitLabExactMerge || pr.gitLabTarget != "" || pr.gitLabSource > 0 ||
		strings.Contains(pr.URL, "/-/merge_requests/")
}

func standalonePRRef(dest string) (deliveryPRRef, bool) {
	trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(dest), "."))
	if m := ghPRRefPattern.FindStringSubmatch(trimmed); m != nil && m[0] == trimmed {
		if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
			return deliveryPRRef{repo: m[1], number: n}, true
		}
	}
	if m := ghShortRefPattern.FindStringSubmatch(trimmed); m != nil && m[0] == trimmed {
		if n, err := strconv.ParseInt(m[2], 10, 64); err == nil {
			return deliveryPRRef{repo: m[1], number: n}, true
		}
	}
	return deliveryPRRef{}, false
}

func githubPRDestinationMatches(dest, repo string) bool {
	normalized := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(dest, ".")))
	m := githubPRDestinationPattern.FindStringSubmatch(normalized)
	if m == nil {
		return false
	}
	if m[1] == "" {
		return true
	}
	return repo != "" && strings.EqualFold(repo, strings.Trim(m[1], "`"))
}

func deliverySuppliesResult(t db.Task, pr deliveryMergedPR) bool {
	if !deliveryRequirementsKnown(t) {
		return false
	}
	dest := strings.TrimSpace(deref(t.ResultDestination))
	if dest == "" || dest == pr.URL {
		return true
	}
	if isGitLabDelivery(pr) {
		normalized := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(dest, ".")))
		match := gitlabMRDestinationPattern.FindStringSubmatch(normalized)
		return len(match) != 0 && (match[1] == "" || strings.EqualFold(match[1], pr.Repo))
	}
	if githubPRDestinationMatches(dest, pr.Repo) {
		return true
	}
	ref, ok := standalonePRRef(dest)
	return ok && strings.EqualFold(ref.repo, pr.Repo) && ref.number == pr.Number
}

const retiredRecoveryOfferActor = "fleet:recovery"

var errRetiredRecoveryOffer = fail(409, "The automatic recovery offer needs a successful work report.")

func checkRetiredRecoveryOffer(q *Request, offerID, askedBy string) error {
	if askedBy != retiredRecoveryOfferActor {
		return nil
	}
	retired, err := q.db().TaskRecoveryOfferRetired(q.ctx(), offerID)
	if retired {
		return errRetiredRecoveryOffer
	}
	return err
}

// offeredDelivery reads the current retained proof of the delivery an offer names. A stored offer only refers to the
// delivery: its JSON leaves out whether the change is delivered (deliveryMergedPR).
func offeredDelivery(q *Request, t db.Task, ref *deliveryMergedPR) (*deliveryMergedPR, error) {
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return nil, err
	}
	current, err := requestedAcceptanceDelivery(q, t, req, deliveryPolicyForProject(q, deref(t.ProjectID)))
	if err != nil {
		return nil, err
	}
	if current == nil || !sameDeliveryRef(current, ref) {
		return nil, errAcceptanceDeliveryProof
	}
	return current, nil
}

func eligibleOfferedTaskResult(q *Request, taskID, offerID string, data questionData, pending bool, askedBy string) (taskAcceptanceResult, error) {
	if data.MergeOriginals || data.RepresentOriginals != nil {
		t, err := taskLoad(q, taskID)
		if err != nil {
			return taskAcceptanceResult{}, err
		}
		if data.Delivery == nil {
			return taskAcceptanceResult{}, errAcceptanceDeliveryProof
		}
		result, err := mergeOriginalsResult(q, t, data.ArtifactIds, pending, data.Delivery, data.RepresentOriginals)
		if err == nil && result.id == "" {
			err = errRetainedResultReconciliation
		}
		return result, err
	}
	if data.HumanOnly {
		t, err := taskLoad(q, taskID)
		if err != nil {
			return taskAcceptanceResult{}, err
		}
		pr, gap, err := installedHumanOffer(q, t, pending)
		if err != nil {
			return taskAcceptanceResult{}, err
		}
		if data.Delivery == nil || gap == "" || gap != data.InstalledGap || !sameDeliveryRef(data.Delivery, &pr) ||
			data.Delivery.ReleaseTarget != pr.ReleaseTarget || data.Delivery.DeliveredAt != pr.DeliveredAt ||
			installedChangeLabel(*data.Delivery) != installedChangeLabel(pr) {
			return taskAcceptanceResult{}, fail(409, "The installation or missing evidence changed. Request a fresh offer.")
		}
		return taskAcceptanceResult{delivery: &pr, requireHuman: true}, nil
	}
	if data.FailedCheckExecutionID != "" && data.Delivery != nil {
		t, err := taskLoad(q, taskID)
		if err != nil {
			return taskAcceptanceResult{}, err
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return taskAcceptanceResult{}, err
		}
		if latest.ID != data.FailedCheckExecutionID {
			return taskAcceptanceResult{}, fail(409, "The offer no longer matches the eligible result")
		}
		selected, ok, err := installedDeliveryFailedCheckResult(q, t, latest, pending, data.Delivery)
		if err != nil {
			return taskAcceptanceResult{}, err
		}
		if !ok {
			return taskAcceptanceResult{}, fail(409, "The offer no longer matches the eligible result")
		}
		return selected, nil
	}
	if err := checkRetiredRecoveryOffer(q, offerID, askedBy); err != nil {
		return taskAcceptanceResult{}, err
	}
	delivery := data.Delivery
	if delivery != nil {
		t, err := taskLoad(q, taskID)
		if err != nil {
			return taskAcceptanceResult{}, err
		}
		if delivery, err = offeredDelivery(q, t, delivery); err != nil {
			return taskAcceptanceResult{}, err
		}
		if data.EarlierResult && askedBy == deliveryActor {
			selected, earlier, err := selectDeliveredResult(q, t, *delivery, pending)
			if err == nil && !earlier {
				err = fail(409, "The offer no longer matches the eligible result")
			}
			return selected, err
		}
	}
	selected, err := eligibleTaskResult(q, taskID, data.EarlierResult, pending, askedBy == "fleet", delivery)
	if err == nil && selected.delivery != nil && data.Delivery == nil {
		return taskAcceptanceResult{}, fail(409, "The offer predates the task's verified delivery")
	}
	return selected, err
}

func decideDeliveredTask(q *Request, now time.Time, t db.Task, e *agentExecution, proof db.TaskDeliveryResult, pr deliveryMergedPR, latest db.TaskAcceptanceExecutionRow, bindingFailure bool) (string, time.Time, error) {
	if deref(proof.ProjectID) != deref(t.ProjectID) {
		return "delivery project mismatch", time.Time{}, deliveredTaskDecision(q, t, e, "The retained delivery evidence belongs to a different project.")
	}
	if bindingFailure {
		return "native binding recovery", time.Time{}, reportDeliveredBindingFailure(q, t, latest, proof)
	}
	if !pr.Delivered {
		if pr.RollbackConfirmed {
			return "delivery rolled back", time.Time{}, deliveredTaskDecision(q, t, e,
				"The observed rollout no longer meets the verified release requirement for the linked pull request.")
		}
		if deliveryHeadInFlight(contract.DeliveryStage(pr.Stage)) {
			fresh, err := currentHeadObservationFresh(q, t, proof, pr, now)
			if err != nil {
				return "", time.Time{}, err
			}
			if !fresh {
				return "delivery observation stale", time.Time{}, deliveredTaskDecision(q, t, e, "The delivery observation is stale; its current status is unknown. Inspect the current linked change before continuing.")
			}
		}
		switch pr.Stage {
		case "ambiguous", "closed", string(contract.DeliveryStagePrFailed), string(contract.DeliveryStageMqFailed):
			return "blocked delivery decision", time.Time{}, deliveredTaskDecision(q, t, e,
				"The task has an ambiguous or blocked delivery. Inspect the linked changes before continuing.")
		}
		if !taskDeliveryPending(contract.DeliveryStage(pr.Stage)) {
			return "blocked delivery decision", time.Time{}, deliveredTaskDecision(q, t, e,
				"Fleet could not verify delivery for the linked changes. Inspect the pull request and installation evidence.")
		}
		if pr.Stage == string(contract.DeliveryStageInstalling) && gitLabMerge(pr) {
			if pr.GitLabFailedJob != "" {
				return "GitLab deployment failed", time.Time{}, deliveredTaskDecision(q, t, e,
					"The GitLab deploy job for the merged commit failed: "+pr.GitLabFailedJob)
			}
			return "waiting for GitLab CI installation", time.Time{}, errors.Join(
				closeTaskRecoveryKind(q, t.ID, "delivery"), closeTaskRecoveryKind(q, t.ID, "stalled"),
			)
		}
		if err := problemClose(q, taskRecoveryCause(t.ID, "delivery")); err != nil {
			return "", time.Time{}, err
		}
		return "", now.Add(time.Minute), nil
	}
	req, policyErr := taskAcceptancePolicy(t)
	if policyErr == nil && !taskSelectsRetainedDelivery(t, req, pr, deliveryPolicyForProject(q, deref(t.ProjectID))) {
		return "delivery selection changed", time.Time{}, deliveredTaskDecision(q, t, e, "The retained delivery no longer matches the task requirements.")
	}
	requirement, err := taskLiveCheck(t)
	if errors.Is(err, errUnconfiguredObservation) {
		if _, err := settleIdleTask(q, t.ID); err != nil {
			return "", time.Time{}, err
		}
		return awaitingObservationPolicy, time.Time{}, deliveredTaskDecision(q, t, e, awaitingObservationPolicy)
	}
	if err != nil {
		return awaitingAcceptancePolicy, time.Time{}, deliveredTaskDecision(q, t, e, awaitingAcceptancePolicy)
	}
	if reply, err := q.db().TaskWakePendingReply(q.ctx(), db.TaskWakePendingReplyParams{TaskID: &t.ID, SessionID: latest.SessionID}); err != nil || reply {
		return "pending owner answer", now.Add(5 * time.Second), err
	}
	if taskDeliveryInstalled(pr) {
		d, err := evaluateInstalledDisposition(q, t, nil, now)
		if err != nil || d.blocked != "" {
			return d.blocked, now.Add(time.Minute), err
		}
		work, _, err := latestTaskWork(q, t, pr, false)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", time.Time{}, err
		}
		if err == nil && work.ID != latest.ID { // the check and its recovery go on where the work was done
			if e, err = executionMaybe(q, work.ID); err != nil {
				return "", time.Time{}, err
			}
			if e != nil {
				e.DirectedBy, e.Problem = deref(work.DirectedBy), deref(work.Problem)
			}
		}
	}
	if needsDesignSelection(t) && proof.VerificationKey != deliveryCheckKey(t.ID, requirement, pr) {
		return reconcileDeliveryCheck(q, now, t, e, proof, pr, requirement)
	}
	verified, attempt, err := taskDeliveryVerification(q, t, requirement, pr)
	if err != nil {
		return "", time.Time{}, err
	}
	if !verified {
		return reconcileDeliveryCheck(q, now, t, e, proof, pr, requirement)
	}
	span := deliveryWakeSpan(q)
	span.Set("fleet.delivery_verify.gap", "none")
	span.Set("fleet.delivery_verify.attempt", attempt)
	span.Set("fleet.delivery_verify.decision", "verified")
	accepted, err := reconcileTaskDelivery(q, t.ID, pr)
	var conflict *HTTPError
	missing := errors.Is(err, errRetainedResultReconciliation) && taskDeliveryInstalled(pr)
	if errors.As(err, &conflict) && conflict.Code == 409 && (missing || taskDeliveryEndsAtMerge(pr)) {
		// An unfinished upload waits. A failed or missing original stays a visible gap in the delivery Problem below.
		uploadErr := checkInstalledOriginalUpload(q, t, pr)
		var stalled stalledInstalledOriginal
		switch {
		case errors.Is(uploadErr, errPendingInstalledOriginal):
			return pendingInstalledOriginal, now.Add(taskLifecycleAuditPeriod), nil
		case errors.As(uploadErr, &stalled):
			return stalled.Error(), time.Time{}, nil
		case uploadErr != nil:
			return "", time.Time{}, uploadErr
		case missing: // the file can be stored between the selection and the upload check
			accepted, err = reconcileTaskDelivery(q, t.ID, pr)
		}
	}
	if errors.As(err, &conflict) && conflict.Code == 409 {
		deliveryWakeSpan(q).Set("fleet.delivery_verify.decision", "result_refused")
		return "delivery requires recovery", time.Time{}, deliveredTaskDecision(q, t, e, conflict.Msg,
			deliveryRecoveryTelemetry{ReasonCode: deliveryRefusalCode(conflict)})
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if accepted {
		return "delivered result settled", time.Time{}, errors.Join(closeTaskRecoveryKind(q, t.ID, "stalled"), problemsClose(q, []string{
			taskRecoveryCause(t.ID, "delivery"), taskRecoveryCause(t.ID, recoveryContinuationBlocked), taskRecoveryCause(t.ID, "result"),
		}))
	}
	return "delivery rejected", time.Time{}, deliveredTaskDecision(q, t, e, "The delivered result was previously rejected.")
}

const (
	deliveryCheckWindow      = 45 * time.Minute
	deliveryCheckMaxAttempts = 2
	deliveryCheckBudgetSpent = "budget_exhausted"

	deliveryBlockedRetryAfter = 5 * time.Minute // a short fault of a tool or a host has passed by then
)

func deliveryCheckInstallation(pr deliveryMergedPR) (native, installed bool) {
	_, landedAtErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	native = strings.EqualFold(pr.Repo, githubPublicRepo) && pr.ReleaseCovered &&
		!pr.RollbackConfirmed && len(pr.InstalledOn) > 0 && validCommitSHA(pr.ReleaseTarget)
	installed = (native || pr.GitLab != nil) && pr.Stage == string(contract.DeliveryStageInstalled) &&
		pr.Number > 0 && landedAtErr == nil && validCommitSHA(pr.MergeSHA) && validCommitSHA(pr.HeadSHA)
	return native, installed
}

func deliveryCheckBudget(now time.Time, installed bool, attempts []db.TaskDeliveryVerification) (time.Time, bool) {
	windowEnd := now.Add(recoveryWindow)
	if installed && len(attempts) > 0 {
		// The first admission's deadline anchors the remaining time for an eligible retry.
		windowEnd = attempts[0].Deadline.Add(deliveryCheckWindow)
	}
	return windowEnd, !now.Before(windowEnd) || len(attempts) >= deliveryCheckMaxAttempts
}

func deliveryCheckRetryUnavailable(installed bool, attempts []db.TaskDeliveryVerification, latestID string) bool {
	return len(attempts) == 1 && (!installed || latestID != attempts[0].ExecutionID)
}

func reconcileDeliveryCheck(q *Request, now time.Time, t db.Task, e *agentExecution, proof db.TaskDeliveryResult, pr deliveryMergedPR, requirement string) (string, time.Time, error) {
	var recoveryBlocked string
	if e != nil {
		refused, err := taskRetryRefused(q, t.ID, e.ID)
		if err != nil {
			return "", time.Time{}, err
		}
		if refused {
			recoveryBlocked = "retry prerequisite"
		}
	}
	key := deliveryCheckKey(t.ID, requirement, pr)
	policy := deliveryPolicyForProject(q, deref(t.ProjectID))
	repositoryAllowed := deliveryRepositoryAllowed(policy, pr)
	switch {
	case recoveryBlocked != "" && (proof.VerificationKey != key || !repositoryAllowed):
		return recoveryBlocked, time.Time{}, nil
	case proof.VerificationKey != key:
		return "live check policy changed", time.Time{}, deliveredTaskDecision(q, t, e, "The required live check changed after the delivery was recorded.")
	case !repositoryAllowed:
		return "delivery repository changed", time.Time{}, deliveredTaskDecision(q, t, e, "The retained delivery repository is no longer allowed for the project.")
	}
	if taskDeliveryInstalled(pr) {
		if wait, err := scheduledStallObservation(q, t, now); err != nil || wait.Reason != "" {
			return wait.Reason, wait.ScheduledAt, err
		}
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), key)
	if err != nil {
		return "", time.Time{}, err
	}
	span := deliveryWakeSpan(q)
	span.Set("fleet.delivery_verify.attempt", deliveryVerifyAttempt(len(attempts)))
	span.Set("fleet.delivery_verify.gap", "none")
	span.Set("fleet.delivery_verify.decision", "waiting")
	_, installed := deliveryCheckInstallation(pr)
	superseded, err := q.db().TaskDeliveryVerificationSuperseded(q.ctx(), db.TaskDeliveryVerificationSupersededParams{
		VerificationKey: key, Attempt: int32(len(attempts) + 1),
	})
	if err != nil {
		return "", time.Time{}, err
	}
	fresh := installed && len(attempts) == 0 && e != nil && e.Problem == "unknown:abandoned"
	if fresh {
		// A refusal to replay the abandoned run does not authorize or block
		// the first isolated check of the newly installed target.
		recoveryBlocked = ""
	}
	var gapRefusal string
	recover := func(reason, code string) (string, time.Time, error) {
		if gapRefusal == "" {
			span.Set("fleet.delivery_verify.decision", "recovery_required")
		}
		return "live check requires recovery", time.Time{}, deliveredTaskDecision(q, t, e, reason,
			deliveryRecoveryTelemetry{ReasonCode: firstString(gapRefusal, code), GapRefusalReason: gapRefusal})
	}
	var sessionID *string
	var latestID string
	if e != nil {
		sessionID = strPtr(e.SessionID)
		latestID = e.ID
	}
	unavailable, err := deliveryBlockedCheck(q, t, e, key, attempts)
	if err != nil {
		return "", time.Time{}, err
	}
	if unavailable != nil {
		input, err := deliveryCheckInput(q, t, pr, requirement, key)
		if err != nil {
			return "", time.Time{}, err
		}
		return reconcileUnavailableDeliveryCheck(q, now, t, unavailable, key, requirement, input, superseded, attempts, recoveryBlocked)
	}
	if e != nil && e.terminal() && hasDeliveryGapReport(e, key) {
		span.Set("fleet.delivery_verify.gap", string(*e.Report.LiveCheckGap))
		recorded, refusal, err := retainDeliveredGap(q, t, pr, requirement, key, policy, attempts)
		gapRefusal = refusal
		if err != nil || recorded {
			return "delivered, not observed", time.Time{}, err
		}
		return recover("The required result was not observed, so the task stays open: "+strings.TrimRight(strings.TrimSpace(deref(e.Report.Summary)), "."), "live_check_unverified")
	}
	if recoveryBlocked == "" && installed && len(attempts) == 0 && latestID != "" {
		landedAt, _ := time.Parse(time.RFC3339, pr.DeliveredAt) // Checked by deliveryCheckInstallation.
		stale, err := q.db().TaskSupersededDeliveryReplyProblems(q.ctx(), db.TaskSupersededDeliveryReplyProblemsParams{
			Followup: latestID, InstalledAt: tsOf(&landedAt),
		})
		if err != nil {
			return "", time.Time{}, err
		}
		if err := problemsCloseIDs(q, stale, "cleared"); err != nil {
			return "", time.Time{}, err
		}
	}
	if recoveryBlocked == "" {
		blocked, err := taskRecoveryReplayBlocked(q, t.ID, sessionID)
		if err != nil {
			return "", time.Time{}, err
		}
		if blocked {
			recoveryBlocked = "technical recovery blocked"
		}
	}
	windowEnd, exhausted := deliveryCheckBudget(now, installed, attempts)
	if exhausted && installed {
		// Replay fences still prevent new turns. The record uses only retained installation and check reports.
		recorded, refusal, err := retainDeliveredGap(q, t, pr, requirement, key, policy, attempts)
		gapRefusal = refusal
		if err != nil || recorded {
			return "delivered with verification gap", time.Time{}, err
		}
	}
	if recoveryBlocked != "" {
		if gapRefusal == "" {
			span.Set("fleet.delivery_verify.decision", "replay_blocked")
		}
		return recoveryBlocked, time.Time{}, nil
	}
	failedCheck := false
	if e != nil && e.terminal() && e.Report != nil && e.Report.Outcome == "failed" {
		failedCheck = slices.ContainsFunc(attempts, func(a db.TaskDeliveryVerification) bool { return a.ExecutionID == e.ID })
		if !failedCheck && e.Report.LiveCheckGap == nil {
			if failedCheck, err = observedDelivery(q, e, pr); err != nil {
				return "", time.Time{}, err
			}
		}
	}
	if failedCheck {
		run, err := returnFailedDeliveryCheck(q, t, e, pr, requirement, key)
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return recover("The delivery check failed and no conversation can take the repair: "+refusal.Msg, "latest_turn_failed")
		}
		if err == nil && run != nil {
			span.Set("fleet.delivery_verify.decision", "admitted")
		}
		return "", now.Add(5 * time.Second), err
	}
	if exhausted || superseded == "" && deliveryCheckRetryUnavailable(installed, attempts, latestID) {
		return recover("The delivery verification window or retry budget ended without an affirmative live check for the delivered target.", deliveryCheckBudgetSpent)
	}
	deadline := windowEnd
	if installed {
		if attemptDeadline := now.Add(deliveryCheckWindow); attemptDeadline.Before(deadline) {
			deadline = attemptDeadline
		}
	}
	input, err := deliveryCheckInput(q, t, pr, requirement, key)
	if err != nil {
		return "", time.Time{}, err
	}
	requestID := "verify-delivery:" + key
	if len(attempts) == 1 {
		requestID += ":retry"
	}
	if superseded != "" {
		requestID += ":after:" + superseded
	}
	var continued *agentExecution
	if fresh {
		continued, err = admitFreshDeliveryCheck(q, t, e, requestID, input, nil)
	} else {
		continued, err = admitTaskContinuation(q, t, e, requestID, input, fleetFor(q, fleetDelivery))
	}
	if err != nil {
		var conflict *HTTPError
		if errors.As(err, &conflict) && conflict.Code < 500 {
			return recover(conflict.Msg, deliveryRefusalCode(conflict))
		}
		return "", time.Time{}, err
	}
	if continued == nil {
		return "", now.Add(5 * time.Second), nil
	}
	err = q.db().TaskDeliveryVerificationAdmit(q.ctx(), db.TaskDeliveryVerificationAdmitParams{
		VerificationKey: key, TaskID: t.ID, ProjectID: t.ProjectID, ExecutionID: continued.ID,
		Deadline: deadline, Attempt: int32(len(attempts) + 1),
	})
	if err == nil {
		span.Set("fleet.delivery_verify.attempt", deliveryVerifyAttempt(len(attempts)+1))
		span.Set("fleet.delivery_verify.decision", "admitted")
	}
	return "", now.Add(5 * time.Second), err
}

func deliveryVerifyAttempt(count int) string {
	if count > 2 {
		return "3+"
	}
	return strconv.Itoa(count)
}

func deliveryCheckInput(q *Request, t db.Task, pr deliveryMergedPR, requirement, key string) (string, error) {
	input := fmt.Sprintf("Fleet delivery verification for task %s. Delivery %s landed at stage %s, release %s (head %s, merge %s). Perform only the required check: %s. Report an affirmative result with worker_done outcome succeeded, liveCheck %q and a summary of what was observed.",
		firstString(deref(t.Code), t.Title), pr.URL, pr.Stage, pr.Release, pr.HeadSHA, pr.MergeSHA, requirement, key)
	decisions, err := deliveryCheckDecisions(q, t.ID)
	if err != nil {
		return "", err
	}
	input += decisions
	return input + " If this run lacks an access or a tool for the check, use outcome failed, the same liveCheck key, liveCheckGap unavailable_evidence, and name what is missing; keep the confirmed parts in the summary. A test role or runtime this run may not use is unavailable_evidence, never missing_fixture: do not ask for wider permissions or simulate it. For an OS mismatch put Required platform: linux, win32, or darwin on its own line in the summary. For a missing capability put Missing capability: followed by its stable name on its own line. Use tool:<name> for a host tool. A site screenshot refused with capture-denied is a rule, not a fault: do not retry it or use another browser. Report what you measured on the site, the installed version it showed and the missing PNG, put Missing capability: tool:project-browser-site-screenshot on its own line, and name any other missing item on such a line of its own. If only the picture is missing and the project allows it, Fleet starts a read-only run that takes it and finishes the check. If the check needs a rare event that cannot be caused on purpose and it was not seen, use liveCheckGap missing_fixture and say why: the task stays open until the result is seen or somebody accepts the named gap. Report regressions and other failures with outcome failed and a summary, omitting liveCheck and liveCheckGap.", nil
}

// deliveryCheckDecisions quotes what was already decided for this task, for a check that may run in a new session
// (task-lifecycle.md, Previous decisions).
func deliveryCheckDecisions(q *Request, taskID string) (string, error) {
	rows, err := q.db().TaskDeliveryCheckDecisions(q.ctx(), taskID)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	var b strings.Builder
	b.WriteString("\nAnswers already given on this task, oldest first; where two conflict the later one applies. The required check above stays in force: no answer removes, narrows or proves a part of it, and none grants access. A decision to publish with a limitation leaves that observation unconfirmed. Name in the summary the question codes you applied and which parts of the check they affect.\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "%s question: %s\n%s answer: %s\n", r.Code, contract.RedactSecrets(r.Text), r.Code, contract.RedactSecrets(r.Answer))
		if r.Effect != "" {
			fmt.Fprintf(&b, "%s chosen option: %s\n", r.Code, contract.RedactSecrets(r.Effect))
		}
	}
	return b.String(), nil
}

// shape, when given, makes the new session another role's (task_delivery_verifier.go).
func admitFreshDeliveryCheck(q *Request, t db.Task, e *agentExecution, requestID, input string, shape func(*agentSession)) (*agentExecution, error) {
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil {
		return nil, err
	}
	if s == nil || !taskContinuationScope(t, e, s) {
		return nil, fail(409, "The prior execution has no scoped task session for verification")
	}
	// Keep the scoped director and profile, while isolating the new check from
	// the previous native thread and worktree whose ownership is uncertain.
	check := agentSession{
		ID: newID(), CreatedAt: nowMs(), ProjectID: s.ProjectID, TaskID: t.ID,
		DirectedBy: firstString(deref(t.DirectedBy), s.DirectedBy),
		Role:       s.Role, AgentConfig: s.AgentConfig, ModelBinding: s.ModelBinding,
		Access: "read", Branch: ptr(false), SiteTargetID: s.SiteTargetID,
	}
	authorized, err := taskSessionAuthorized(q, &check)
	if err != nil {
		return nil, err
	}
	if !authorized {
		return nil, fail(409, "The current task director lacks authority for delivery verification")
	}
	if check.DirectedBy == s.DirectedBy {
		check.Account = s.Account
	}
	if shape != nil {
		shape(&check)
	}
	if check.Access == "read" {
		site := agentView[siteAccessProject](projectSettingsOf(q, check.ProjectID)).target(check.SiteTargetID)
		if site != nil && site.Scope == contract.AgentSiteAccessScopeOperator {
			check.SiteTargetID = "" // a read-only check cannot hold it
		}
	}
	if err := exec(q, "SAVEPOINT fresh_delivery_check"); err != nil {
		return nil, err
	}
	if err := sessionPut(q, &check); err != nil {
		return nil, err
	}
	continued, err := submitTaskContinuation(q, &check, requestID, input, fleetFor(q, fleetDelivery))
	if err != nil || continued == nil {
		if rollbackErr := exec(q, "ROLLBACK TO SAVEPOINT fresh_delivery_check"); rollbackErr != nil {
			return nil, rollbackErr
		}
	}
	if releaseErr := exec(q, "RELEASE SAVEPOINT fresh_delivery_check"); releaseErr != nil {
		return nil, releaseErr
	}
	return continued, err
}

func deliveryGapCause(taskID string) string { return "delivery-verification-gap:" + taskID }

func reportedDeliveryGap(e *agentExecution, key string) bool {
	return e.Observation == "confirmed" && e.terminal() && hasDeliveryGapReport(e, key)
}

func deliveredTaskDecision(q *Request, t db.Task, e *agentExecution, reason string, telemetry ...deliveryRecoveryTelemetry) error {
	view := acceptancePolicyView(t)
	if view.visual || view.minorUI {
		pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
		if err != nil {
			return err
		}
		pr, gap, err := installedHumanOffer(q, t, pending)
		var refusal *HTTPError
		if err != nil && (!errors.As(err, &refusal) || refusal.Code != 409) {
			return err
		}
		if gap != "" {
			return retainInstalledHumanOffer(q, t, pr, gap, deliveryActor)
		}
	}

	if e == nil {
		return taskRecoveryProblem(q, t, "", "", reason, "delivery", telemetry...)
	}
	return taskRecoveryProblem(q, t, e.ID, e.SessionID, reason, "delivery", telemetry...)
}

// Idle settlement also runs at startup, before a delivery wake can clear a
// superseded recovery decision that would otherwise invalidate the offer.
func withdrawEarlierDeliveryConflict(q *Request, taskID string) error {
	decisions, err := q.db().TaskGeneratedRecoveryDecisions(q.ctx(), &taskID)
	if err != nil {
		return err
	}
	var conflicts []string
	for _, decision := range decisions {
		if decision.Cause == "delivery" {
			conflicts = append(conflicts, decision.ID)
		}
	}
	if len(conflicts) == 0 {
		return nil
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil || !pr.Delivered {
		return err
	}
	t, err := taskLoad(q, taskID)
	if err != nil || !openTask[string(t.State)] || t.State == db.TaskStatePaused {
		return err
	}
	requirement, err := taskLiveCheck(t)
	if err != nil {
		return nil // Keep the decision when policy needs correction.
	}
	verified, err := taskDeliveryVerified(q, t, requirement, pr)
	if err != nil || !verified {
		return err
	}
	offered, err := earlierDeliveryOffer(q, t, pr)
	var conflict *HTTPError
	if errors.As(err, &conflict) && conflict.Code == 409 {
		return nil
	}
	if err != nil || !offered {
		return err
	}
	return questionsWithdraw(q, conflicts)
}

// earlierDeliveryOffer checks the explicitly offered result against the current,
// verified delivery. Callers check delivery and live evidence before using it.
func earlierDeliveryOffer(q *Request, t db.Task, pr deliveryMergedPR) (bool, error) {
	if offer, ok := deliveredTaskResultOf(t); ok && offer.EarlierResult {
		if !deliveryRepositoryAllowed(deliveryPolicyForProject(q, deref(t.ProjectID)), pr) ||
			offer.Delivery != nil && !sameDeliveryRef(offer.Delivery, &pr) {
			return false, fail(409, "The selected delivery no longer matches the verified result")
		}
		pending, err := q.db().TaskHasPendingWork(q.ctx(), &t.ID)
		if err != nil {
			return false, err
		}
		selected, err := eligibleOfferedTaskResult(q, t.ID, "", offer.questionData, pending, offer.OfferedBy)
		if err != nil {
			return false, err
		}
		if selected.id != offer.ExecutionID || !selected.matches(offer.ArtifactIds) {
			return false, fail(409, "The offer no longer matches the eligible result")
		}
		return true, nil
	}

	offers, err := q.db().TaskOpenAcceptances(q.ctx(), &t.ID)
	if err != nil {
		return false, err
	}
	for _, offer := range offers {
		var data questionData
		if json.Unmarshal(offer.Data, &data) != nil || !(data.EarlierResult || taskRequiresHuman(t)) {
			continue
		}
		if !deliveryRepositoryAllowed(deliveryPolicyForProject(q, deref(t.ProjectID)), pr) ||
			data.Delivery != nil && !sameDeliveryRef(data.Delivery, &pr) {
			return false, fail(409, "The selected delivery no longer matches the verified result")
		}
		pending, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &t.ID})
		if err != nil {
			return false, err
		}
		var selected taskAcceptanceResult
		if data.FailedCheckExecutionID != "" && data.Delivery != nil {
			selected, err = eligibleOfferedTaskResult(q, t.ID, offer.ID, data, pending, deref(offer.AskedBy))
		} else if needsDesignSelection(t) || minorUITask(t) && !backendOnlyInstalledChange(pr) {
			if data.Delivery == nil {
				continue
			}
			selected, err = eligibleTaskResult(q, t.ID, data.EarlierResult, pending, false, &pr)
		} else if data.Delivery != nil && deref(offer.AskedBy) == deliveryActor {
			selected, err = eligibleOfferedTaskResult(q, t.ID, offer.ID, data, pending, deliveryActor)
		} else {
			selected, err = guardedAcceptanceResult(q, t.ID, data.EarlierResult, pending, false)
		}
		if err != nil {
			return false, err
		}
		if selected.id != deref(offer.ExecutionID) || !selected.matches(data.ArtifactIds) {
			return false, fail(409, "The offer no longer matches the eligible result")
		}
		return true, nil
	}
	return false, nil
}

func reconcileTaskDelivery(q *Request, taskID string, pr deliveryMergedPR) (bool, error) {
	t, err := taskLoad(q, taskID)
	if err != nil {
		return false, err
	}
	if t.AcceptedAt != nil || t.State == db.TaskStateCompleted {
		return true, nil
	}
	// An explicit offer stays with its selected execution and waits for its answer.
	offered, offerErr := earlierDeliveryOffer(q, t, pr)
	var conflict *HTTPError
	if offerErr != nil && (!errors.As(offerErr, &conflict) || conflict.Code != 409) {
		return false, offerErr
	}
	if offered {
		_, err := settleTask(q, taskID, "")
		return true, err
	}
	pending, err := q.db().TaskPendingWork(q.ctx(), db.TaskPendingWorkParams{TaskID: &taskID})
	if err != nil {
		return false, err
	}
	selected, earlier, err := selectDeliveredResult(q, t, pr, pending)
	if err != nil {
		if offerErr != nil && errors.As(err, &conflict) && conflict.Code == 409 {
			return false, offerErr
		}
		return false, err
	}
	rejected, err := deliveryRejectedEarlier(q, taskID, selected.id, pr)
	if err != nil || rejected {
		return false, err
	}
	if _, err := settleTask(q, taskID, ""); err != nil {
		return false, err
	}
	// A site check without browser-session proof goes to a person here, before offers are withdrawn.
	proofMissing, err := taskSiteProofMissing(q, t, selected.id)
	if err != nil {
		return false, err
	}
	d, err := evaluateInstalledDisposition(q, t, nil, time.Now())
	if err != nil {
		return false, err
	}
	if !earlier && !selected.requireHuman && !proofMissing && d.autoAccept(false) {
		open, err := q.db().TaskOpenAcceptances(q.ctx(), &taskID)
		if err != nil {
			return false, err
		}
		legacy := make([]string, 0, len(open))
		for _, offer := range open {
			legacy = append(legacy, offer.ID)
		}
		if err := questionsWithdraw(q, legacy); err != nil {
			return false, err
		}
		basis, err := checkedAcceptanceBasis(q, t, &pr, "project automatic acceptance", false)
		if err != nil {
			return false, err
		}
		basis.executionID = selected.id
		basis.addNote(selected.carriedNote)
		if err := acceptTaskResult(q, taskID, deliveryActor, selected.artifacts, basis); err != nil {
			return false, err
		}
		return true, audit(q, taskID, "delivery_reconciled", nil, pr, auditExtra{ProjectID: t.ProjectID, Reason: "auto_accepted"})
	}
	offerText := fmt.Sprintf("PR #%d (%s) merged and delivered. %s", pr.Number, pr.Repo, t.Title)
	if taskDeliveryInstalled(pr) {
		offerText = installedChangeLabel(pr) + " " + t.Title
	} else if isGitLabDelivery(pr) {
		offerText = fmt.Sprintf("MR !%d in %s merged. %s", pr.Number, pr.Repo, t.Title)
	}
	_, err = requestAcceptanceWithDelivery(q, acceptTask{ID: taskID, Title: t.Title, ProjectID: t.ProjectID, EarlierResult: earlier}, nil, &offerText, deliveryActor, &pr)
	if err != nil {
		return false, err
	}
	if t.State == db.TaskStateQueued {
		current, err := taskLoad(q, taskID)
		if err != nil {
			return false, err
		}
		if current.State == db.TaskStateQueued {
			_, err = taskTransition(q, taskID, "blocked", awaitingResult)
			return err == nil, err
		}
	}
	_, err = settleTask(q, taskID, "")
	return err == nil, err
}

// A reportless successful tail turn cannot replace an earlier eligible work
// report for a verified delivery. Keep the earlier result tied to its execution.
func selectDeliveredResult(q *Request, t db.Task, pr deliveryMergedPR, pending bool) (taskAcceptanceResult, bool, error) {
	result, resultErr := eligibleTaskResult(q, t.ID, false, pending, false, &pr)
	if needsDesignSelection(t) || minorUITask(t) {
		return result, false, resultErr
	}
	var conflict *HTTPError
	carried := resultErr == nil && result.carriedNote != ""
	if !carried && (!errors.As(resultErr, &conflict) || conflict.Code != 409 ||
		selectionBlocked(resultErr)) {
		return result, false, resultErr
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, Acceptance: true})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return taskAcceptanceResult{}, false, err
	}
	if latest.Kind != db.ExecutionKindAgentRun || designStageExecution(latest) || latest.State != db.ExecutionStateSucceeded ||
		latest.Observation != db.ObservationConfirmed || latest.Outcome != "" {
		return result, false, resultErr
	}
	// Both fallbacks below are Fleet's own choice, not an explicit request: an owed file stops them.
	if err := guardOwedResult(q, t.ID); err != nil {
		return taskAcceptanceResult{}, false, err
	}
	earlier, err := eligibleTaskResult(q, t.ID, true, pending, true, &pr)
	if err == nil {
		run, err := q.db().ExecutionByID(q.ctx(), earlier.id)
		if err != nil {
			return taskAcceptanceResult{}, false, err
		}
		mergedAt, err := time.Parse(time.RFC3339, pr.MergedAt)
		if err == nil && run.EndedAt != nil && !run.EndedAt.Before(mergedAt) && run.TombstonedAt == nil &&
			run.Kind == db.ExecutionKindAgentRun && deref(run.ProjectID) == deref(t.ProjectID) && deref(run.TaskID) == t.ID {
			// Fleet, not a person, chose this earlier result, so the merge guard applies to it too.
			earlier, err := guardMergedSelection(q, t.ID, earlier)
			return earlier, err == nil, err
		}
	} else if !errors.As(err, &conflict) || conflict.Code != 409 {
		return taskAcceptanceResult{}, false, err
	}
	// Keep the ordinary earlier-result offer when it qualifies. A pre-merge
	// publisher can supply its originals through exact installed-head proof.
	missingResult := carried || errors.Is(resultErr, errRetainedResultReconciliation) || errors.Is(resultErr, errMissingSuccessfulWorkReport)
	if missingResult && deliveryRequirementsKnown(t) {
		publisher, err := installedCheckedPublisherResult(q, t, pr, true)
		if err == nil && publisher.id != "" {
			err = guardInstalledSelection(q, t.ID, publisher.id)
			return publisher, true, err
		}
		if err != nil && (selectionBlocked(err) || !errors.As(err, &conflict) || conflict.Code != 409) {
			return taskAcceptanceResult{}, false, err
		}
	}
	return result, false, resultErr
}

// Owed original: a required original of an execution, stored or purged
// (deleted rows count). Contradicting turn: a later same-session turn that did
// not succeed or whose report outcome is not succeeded.
var (
	errPurgedOriginal    = fail(409, "A required original of the selected result is no longer available")
	errContradictingTurn = deliveryRefusal("latest_turn_failed", "A later turn contradicts the selected result")
	// The installed-check path selected a publisher whose owed original is purged.
	errPurgedPublisherOriginal = fail(409, "A required publisher original is no longer available")
	// The delivery ends at the merge and its exact publisher owes an original that is pending or failed.
	errUnstoredPublisherOriginal = fail(409, "A required publisher original is not stored")
)

// selectionBlocked reports a refusal of the shared guards; no fallback may swallow it.
func selectionBlocked(err error) bool {
	return errors.Is(err, errPurgedOriginal) || errors.Is(err, errPurgedPublisherOriginal) ||
		errors.Is(err, errUnstoredPublisherOriginal) || errors.Is(err, errContradictingTurn)
}

func contradictingTurn(r db.TaskTurnsAfterRow) bool {
	if r.NeverStarted {
		return false
	}
	return r.State != string(db.ExecutionStateSucceeded) || r.Observation != string(db.ObservationConfirmed) ||
		(r.Outcome != "" && r.Outcome != "succeeded")
}

// installedCheckEvidenceOwner is the one decision of which execution owns the
// installed delivery's check evidence. A verified check stays the owner when
// only later same-session turns follow it that owe no original; a
// contradicting turn blocks. Any other tail leaves the latest turn selected.
func installedCheckEvidenceOwner(q *Request, t db.Task, latest db.TaskAcceptanceExecutionRow, key string, deliveredAt pgtype.Timestamptz) (db.TaskAcceptanceExecutionRow, error) {
	if latest.SessionID == nil || latest.Kind != db.ExecutionKindAgentRun {
		return latest, nil
	}
	checkTurn, err := q.db().TaskDeliveryVerificationOwnsExecution(q.ctx(), latest.ID)
	if err != nil || checkTurn {
		return latest, err
	}
	owner, err := q.db().TaskInstalledCheckEvidenceOwner(q.ctx(), db.TaskInstalledCheckEvidenceOwnerParams{
		TaskID: &t.ID, SessionID: latest.SessionID, VerificationKey: key, DeliveredAt: deliveredAt,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return latest, nil
	}
	if err != nil {
		return latest, err
	}
	tail, err := q.db().TaskTurnsAfter(q.ctx(), db.TaskTurnsAfterParams{ExecutionID: owner.ID, VerificationKey: key, CheckKeys: []string{key}})
	if err != nil {
		return latest, err
	}
	for _, turn := range tail {
		if turn.SessionID != *latest.SessionID || turn.OwesOriginal {
			return latest, nil
		}
	}
	if contradictedAfterCheck(tail, *latest.SessionID) {
		return latest, errContradictingTurn
	}
	return q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID, ExecutionID: &owner.ID})
}

// guardInstalledSelection applies the two guards every selection path shares
// for an installed delivery: a purged owed original of the selected execution
// gives 409, and a later same-session contradicting turn blocks.
func guardInstalledSelection(q *Request, taskID, executionID string) error {
	return guardInstalledSelectionWithLatest(q, taskID, executionID, nil)
}

func guardInstalledSelectionWithLatest(q *Request, taskID, executionID string, latest *db.TaskAcceptanceExecutionRow) error {
	t, err := taskLoad(q, taskID)
	if err != nil {
		return err
	}
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return err
	}
	retained, err := requestedAcceptanceDeliveryWithLatest(q, t, req, deliveryPolicyForProject(q, deref(t.ProjectID)), latest)
	if err != nil || retained == nil || !taskDeliveryInstalled(*retained) {
		return err
	}
	return guardDeliveredSelection(q, t, executionID, *retained)
}

func guardDeliveredSelection(q *Request, t db.Task, executionID string, retained deliveryMergedPR) error {
	if err := guardInstalledOriginal(q, t, executionID, retained); err != nil {
		return err
	}
	run, err := q.db().ExecutionByID(q.ctx(), executionID)
	if err != nil || run.SessionID == nil {
		return err
	}
	current, keys := installedCheckKeys(t, retained)
	tail, err := q.db().TaskTurnsAfter(q.ctx(), db.TaskTurnsAfterParams{ExecutionID: executionID, VerificationKey: current, CheckKeys: keys})
	if err != nil {
		return err
	}
	if contradictedAfterCheck(tail, *run.SessionID) {
		return errContradictingTurn
	}
	return nil
}

func guardInstalledOriginal(q *Request, t db.Task, executionID string, retained deliveryMergedPR) error {
	deleted, err := q.db().TaskExecutionHasDeletedRequiredOriginal(q.ctx(), db.TaskExecutionHasDeletedRequiredOriginalParams{
		ExecutionID: &executionID, TaskID: &t.ID, ProjectID: t.ProjectID,
	})
	if err != nil {
		return err
	}
	if deleted {
		return errPurgedOriginal
	}
	return guardInstalledPublisher(q, t, retained)
}

// guardInstalledPublisher blocks every selection path, earlier results
// included, when an admitted check verified the installed delivery in the
// conversation of its exact publisher and that publisher owes a purged
// required original: the verifier's originals cannot stand in for it. Without
// such a check, the session-continuation rules decide alone.
func guardInstalledPublisher(q *Request, t db.Task, pr deliveryMergedPR) error {
	key, _ := installedCheckKeys(t, pr)
	ref, err := url.Parse(pr.URL)
	landed, timeErr := time.Parse(time.RFC3339, pr.DeliveredAt)
	if key == "" || err != nil || timeErr != nil || ref.Hostname() == "" || pr.Branch == "" {
		return nil
	}
	publisher, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: ref.Hostname(),
		Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	run, err := q.db().ExecutionByID(q.ctx(), publisher.ExecutionID)
	if err != nil || run.SessionID == nil {
		return err
	}
	_, err = q.db().TaskInstalledCheckEvidenceOwner(q.ctx(), db.TaskInstalledCheckEvidenceOwnerParams{
		TaskID: &t.ID, SessionID: run.SessionID, VerificationKey: key, DeliveredAt: tsOf(&landed),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	deleted, err := q.db().TaskExecutionHasDeletedRequiredOriginal(q.ctx(), db.TaskExecutionHasDeletedRequiredOriginalParams{
		ExecutionID: &publisher.ExecutionID, TaskID: &t.ID, ProjectID: t.ProjectID,
	})
	if err != nil || !deleted {
		return err
	}
	return errPurgedPublisherOriginal
}

// guardedAcceptanceResult is the ordinary selection with the shared installed
// guards, for callers that validate an offer outside eligibleTaskResult.
func guardedAcceptanceResult(q *Request, taskID string, earlier, pending, requireReport bool) (taskAcceptanceResult, error) {
	result, err := acceptanceResult(q, taskID, earlier, pending, requireReport)
	if err == nil && !earlier {
		err = guardOwedResult(q, taskID)
	}
	if err != nil || result.id == "" {
		return result, err
	}
	return result, guardInstalledSelection(q, taskID, result.id)
}

// The one decision whether a later turn of the given session contradicts a
// selected result. A turn that did not succeed stops contradicting once a later
// succeeded turn of that session reports the current check as passed, admitted
// or not: the same report proves the delivery (TaskDeliveryVerifiedAt). A
// verified admitted check of any session of the task supersedes only the failed
// attempts of the check before it. A
// failure after the last such proof always contradicts.
func contradictedAfterCheck(tail []db.TaskTurnsAfterRow, session string) bool {
	verified, passed := 0, 0
	for i, turn := range tail {
		if turn.VerifiedCheck {
			verified = i + 1
		}
		if turn.PassedCheck && turn.SessionID == session {
			passed = i + 1
		}
	}
	for i, turn := range tail[passed:] {
		if turn.SessionID == session && contradictingTurn(turn) && (passed+i >= verified || !turn.Exemptible) {
			return true
		}
	}
	return false
}

// installedCheckKeys returns the key a check of this delivery is admitted and verified under.
func installedCheckKeys(t db.Task, pr deliveryMergedPR) (string, []string) {
	requirement, err := taskLiveCheck(t)
	if err != nil || requirement == "" {
		return "", []string{}
	}
	key := deliveryCheckKey(t.ID, requirement, pr)
	return key, []string{key}
}

// A database write time cannot establish freshness of a source observation.
func deliveryProofObservationFresh(now time.Time, proof db.TaskDeliveryResult) bool {
	return deliveryObservationFresh(now, deliveryProofObservedAt(proof))
}
func deliveryProofObservedAt(proof db.TaskDeliveryResult) time.Time {
	var snap deliverySnapPR
	if json.Unmarshal(proof.Proof, &snap) != nil {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339Nano, snap.SnapObservedAt)
	return at
}

// A legacy retained receipt is not fresh by its write time. A separately read,
// exact-head current provider/publisher observation can independently prove it.
func currentHeadObservationFresh(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR, now time.Time) (bool, error) {
	if deliveryProofObservationFresh(now, proof) {
		return true, nil
	}
	current, err := taskRecoveryDeliveryChangeFor(q, t, proof, pr, true)
	if err != nil {
		return false, err
	}
	if !current.sourceObserved || current.number != pr.Number || current.branch != pr.Branch || current.head != pr.HeadSHA || string(current.stage) != pr.Stage || !deliveryHeadInFlight(current.stage) {
		return false, nil
	}
	return deliveryObservationFresh(now, current.observedAt), nil
}
