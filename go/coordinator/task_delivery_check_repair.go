package main

import (
	"errors"
	"fmt"
	"hash/crc32"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

var (
	deliveryCapabilityName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./:-]{0,127}$`)
	deliveryLinuxOnly      = regexp.MustCompile(`(?i)\b(linux(?:/systemd)?[- ]only|only on linux|requires? (a )?linux|must run on linux)\b`)
	deliveryLegacyGapCode  = regexp.MustCompile(`\b[a-z][a-z0-9]+(?:[-_][a-z0-9]+){2,}[-_](?:unavailable|unsupported|unqualified|missing)\b`)
	deliveryPictureGap     = regexp.MustCompile(`^missing capability:\s*[\w:./-]*screenshot[\w:./-]*(\s*\(.*\))?$`)
)

func deliveryCheckConstraints(summary, requirement string) (contract.Platform, string) {
	platform, capability := deliveryDeclaredCheckConstraints(summary)
	if platform == "" && (deliveryLinuxOnly.MatchString(requirement) || deliveryLinuxOnly.MatchString(summary)) {
		platform = contract.PlatformLinux
	}
	return platform, capability
}

func deliveryDeclaredCheckConstraints(summary string) (contract.Platform, string) {
	var platform contract.Platform
	var capability string
	for _, line := range strings.Split(summary, "\n") {
		name, value, ok := strings.Cut(strings.ToLower(strings.TrimSpace(line)), ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch name {
		case "required platform":
			if p := contract.Platform(value); p.Valid() {
				platform = p
			}
		case "missing capability":
			if deliveryCapabilityName.MatchString(value) {
				capability = value
			}
		}
	}
	return platform, capability
}

func deliveryCheckSignature(platform contract.Platform, capability string) string {
	return sha256hex(jsonBytes([]string{string(platform), capability}))
}

func deliveryUnavailableCheck(q *Request, latest *agentExecution, key string, attempts []db.TaskDeliveryVerification) (*agentExecution, error) {
	isGap := func(e *agentExecution) bool {
		return e != nil && e.terminal() && hasDeliveryGapReport(e, key) &&
			valueOr(e.Report.LiveCheckGap) == contract.LiveCheckGapUnavailableEvidence
	}
	if isGap(latest) {
		return latest, nil
	}
	if len(attempts) == 0 {
		return nil, nil
	}
	last := attempts[len(attempts)-1]
	if latest != nil && last.ExecutionID == latest.ID {
		return nil, nil
	}
	admitted, err := executionMaybe(q, last.ExecutionID)
	if isGap(admitted) {
		return admitted, err
	}
	return nil, err
}

// returnFailedDeliveryCheck gives a check that ran and failed back to the conversation that published the delivered change,
// once per failed run. Only when that conversation is archived or lost its access does a new one with the same role take over.
func returnFailedDeliveryCheck(q *Request, t db.Task, e *agentExecution, pr deliveryMergedPR, requirement, key string) (*agentExecution, error) {
	s, err := responsibleSession(q, t, pr)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fail(409, "No conversation of this task published the delivered change.")
	}
	runs, err := agentExecutions(q, s.ID)
	if err != nil {
		return nil, err
	}
	last := &runs[len(runs)-1] // at least the run that published
	input := fmt.Sprintf("The delivery check of task %s ran and failed: %s\n\nYou are responsible for this task until its result is proven. Delivery %s is installed as release %s. Required check: %s. Find the cause and repair it. Publish a code repair through the managed route; Fleet then checks the new delivery. If nothing needs publishing, repair it, perform the check again and report worker_done outcome succeeded with liveCheck %q and what you observed. If you cannot repair it, report outcome failed with the cause and the next step.",
		firstString(deref(t.Code), t.Title), clipRunes(deref(e.Report.Summary), deliveryReportShown), pr.URL, pr.Release, requirement, key)
	requestID := "repair-delivery:" + e.ID
	authorized, err := taskSessionAuthorized(q, s)
	if err != nil {
		return nil, err
	}
	if authorized || !last.terminal() || last.unconfirmed() { // an unproven end refuses, so that two writers never run
		return admitTaskContinuation(q, t, last, requestID, input, fleetFor(q, fleetRecovery))
	}
	return admitFreshDeliveryCheck(q, t, last, requestID, "You take this task over from a conversation that cannot continue. "+input,
		func(next *agentSession) { next.Access, next.Branch = s.Access, s.Branch })
}

// observedDelivery: a scheduled observation of this installed change started the run.
func observedDelivery(q *Request, e *agentExecution, pr deliveryMergedPR) (bool, error) {
	landed, err := time.Parse(time.RFC3339, pr.DeliveredAt)
	if err != nil || e.LaunchTriggerID == "" || e.CreatedAt <= landed.UnixMilli() {
		return false, nil
	}
	schedule, err := q.db().TriggerGet(q.ctx(), e.LaunchTriggerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && observationMatchesInstalledChange(schedule, pr), err
}

// responsibleSession: the conversation that published the delivered change, nil when no run of the task did.
func responsibleSession(q *Request, t db.Task, pr deliveryMergedPR) (*agentSession, error) {
	publisher, err := q.db().TaskDeliveryPublisher(q.ctx(), db.TaskDeliveryPublisherParams{
		ProjectID: deref(t.ProjectID), TaskID: t.ID, Repo: pr.Repo, Host: urlHost(pr.URL),
		Number: fmt.Sprint(pr.Number), Branch: pr.Branch, HeadSha: pr.HeadSHA,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	run, err := executionMaybe(q, publisher.ExecutionID)
	if err != nil || run == nil {
		return nil, err
	}
	return sessionMaybe(q, run.SessionID)
}

// deliveryBlockedCheck: the last report of this check when it says that the check could not run. A later turn that did not
// report the check changes nothing; a failed check does, and an earlier failure does not hide the blocked one.
func deliveryBlockedCheck(q *Request, t db.Task, latest *agentExecution, key string, attempts []db.TaskDeliveryVerification) (*agentExecution, error) {
	gap, err := deliveryUnavailableCheck(q, latest, key, attempts)
	if gap != nil || err != nil || latest != nil && latest.Report != nil && latest.Report.Outcome == "failed" {
		return gap, err
	}
	reports, err := q.db().TaskDeliveryGapReports(q.ctx(), db.TaskDeliveryGapReportsParams{TaskID: t.ID, Key: key})
	if err != nil || len(reports) == 0 {
		return nil, err
	}
	if gap, err = executionMaybe(q, reports[len(reports)-1]); err != nil || gap == nil {
		return nil, err
	}
	if len(attempts) > 0 {
		last, err := executionMaybe(q, attempts[len(attempts)-1].ExecutionID)
		if err != nil || last != nil && last.CreatedAt > gap.CreatedAt && (last.Report != nil || !last.terminal()) {
			return nil, err
		}
	}
	return deliveryUnavailableCheck(q, gap, key, nil)
}

func deliveryUnavailableReason(e *agentExecution) string {
	detail := strings.TrimRight(strings.TrimSpace(deref(e.Report.Summary)), ".")
	return "Delivery verification needs repair. Worker report: " + detail
}

// retainedCheckAttempts: the check key of the task's delivered change and its attempts; "" without a current check.
func retainedCheckAttempts(q *Request, t db.Task, cache *recoveryReadinessCache) (string, []db.TaskDeliveryVerification, error) {
	proof, pr, found, err := cache.loadProof(q, t)
	if err != nil || !found || !pr.Delivered || deref(proof.ProjectID) != deref(t.ProjectID) {
		return "", nil, err
	}
	requirement, err := taskLiveCheck(t)
	if err != nil || requirement == "" || proof.VerificationKey != deliveryCheckKey(t.ID, requirement, pr) {
		return "", nil, nil
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), proof.VerificationKey)
	return proof.VerificationKey, attempts, err
}

func recoveryUnavailableEvidence(q *Request, t db.Task, latestID string, cache *recoveryReadinessCache) error {
	key, attempts, err := retainedCheckAttempts(q, t, cache)
	if err != nil || key == "" {
		return err
	}
	return refuseUnavailableDeliveryRetry(q, latestID, key, attempts)
}

func refuseUnavailableDeliveryRetry(q *Request, latestID, key string, attempts []db.TaskDeliveryVerification) error {
	latest, err := executionMaybe(q, latestID)
	if err != nil {
		return err
	}
	gap, err := deliveryUnavailableCheck(q, latest, key, attempts)
	if err != nil || gap == nil {
		return err
	}
	return deliveryRefusal("unavailable_evidence", deliveryUnavailableReason(gap))
}

type deliveryCheckPlacement struct {
	Platform contract.Platform `json:"platform,omitempty"`
	Tool     string            `json:"tool,omitempty"`
	// Versions restrict a repair check to the executors whose installation was verified.
	Versions map[string]string `json:"versions,omitempty"`
}

func (p deliveryCheckPlacement) refusal(host dispatchHost, capabilities []string) (RefusalCode, string, string) {
	if p.Platform != "" && host.Platform != string(p.Platform) {
		return RefusalHostRequiredPlatform, "Delivery verification requires " + string(p.Platform), "host:" + host.ID + ":required-platform"
	}
	if p.Tool != "" && !contract.HasCapability(capabilities, contract.ToolCapability(p.Tool)) {
		return RefusalHostTool, "Delivery verification requires " + p.Tool, "host:" + host.ID + ":tool:" + p.Tool
	}
	if p.Versions != nil {
		required, covered := p.Versions[host.ID]
		if !covered || !releaseVersionRe.MatchString(host.Version) || olderVersion(host.Version, required) {
			return RefusalHostCapabilityVersion, "Repair installation is unproved on " + host.ID, "host:" + host.ID + ":delivery-repair-version"
		}
	}
	return "", "", ""
}

func deliveryRepairWakeJitter(taskID string) time.Duration {
	// Stable across replay. Spread the dependent admissions across several work-kit passes.
	return time.Duration(1000+crc32.ChecksumIEEE([]byte(taskID))%24000) * time.Millisecond
}

// deliveryCheckRepair: whether the linked repair ended after the blocked check. A native rollout also names the hosts that
// can run the check; an accepted repair without one (an access, a site, a machine) restricts no host.
func deliveryCheckRepair(q *Request, t db.Task, repair string, after time.Time) (bool, map[string]string, error) {
	if repair == "" {
		return false, nil, nil
	}
	proof, err := q.db().TaskDeliveryCheckRepairProof(q.ctx(), db.TaskDeliveryCheckRepairProofParams{TaskID: t.ID, DependsOnTaskID: repair})
	if errors.Is(err, pgx.ErrNoRows) {
		done, err := unscoped(q, func() (db.Task, error) { return taskLoad(q, repair) })
		if errors.Is(err, errNotFound) {
			err = nil
		}
		return done.State == db.TaskStateCompleted && done.AcceptedAt != nil && done.AcceptedAt.After(after), nil, err
	}
	if err != nil || !proof.StageSince.After(after) {
		return false, nil, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil || !pr.Delivered {
		return false, nil, err
	}
	native, installed := deliveryCheckInstallation(pr)
	if !native || !installed {
		return !native && !pr.RollbackConfirmed, nil, nil
	}
	var hosts map[string]string
	for _, host := range pr.InstalledOn {
		floor := firstString(host.RequiredVersion, releaseVersionOf(pr.Release))
		if host.Target != "coordinator" && host.Target != "site" && releaseVersionRe.MatchString(floor) &&
			releaseVersionRe.MatchString(host.Version) && !olderVersion(host.Version, floor) {
			if hosts == nil {
				hosts = map[string]string{}
			}
			hosts[host.Target] = floor
		}
	}
	return true, hosts, nil
}

func linkDeliveryCheckRepair(q *Request, taskID, repair string) error {
	n, err := q.db().TaskDeliveryCheckRepairLink(q.ctx(), db.TaskDeliveryCheckRepairLinkParams{TaskID: taskID, RepairTaskID: &repair})
	if err == nil && n == 0 {
		return fail(409, "The dependent task has no open unavailable-evidence check to repair")
	}
	return err
}

// Probe normal placement before committing a corrective turn, and retain the same constraints
// for dispatch. A refused or unconfirmed admission leaves the verification budget untouched.
func admitCorrectedDeliveryCheck(q *Request, t db.Task, e *agentExecution, requestID, input string, placement deliveryCheckPlacement) (*agentExecution, error) {
	return admitPlacedDeliveryCheck(q, placement, func() (*agentExecution, error) {
		return admitTaskContinuation(q, t, e, requestID, input, fleetFor(q, fleetDelivery))
	})
}

func admitPlacedDeliveryCheck(q *Request, placement deliveryCheckPlacement, admit func() (*agentExecution, error)) (*agentExecution, error) {
	if err := exec(q, "SAVEPOINT corrected_delivery_check"); err != nil {
		return nil, err
	}
	run, err := admit()
	if err == nil && run != nil {
		err = qualifyCorrectedDeliveryPlacement(q, run.ID, placement)
	}
	if err != nil || run == nil {
		if rollbackErr := exec(q, "ROLLBACK TO SAVEPOINT corrected_delivery_check"); rollbackErr != nil {
			return nil, rollbackErr
		}
	}
	if releaseErr := exec(q, "RELEASE SAVEPOINT corrected_delivery_check"); releaseErr != nil {
		return nil, releaseErr
	}
	return run, err
}

func qualifyCorrectedDeliveryPlacement(q *Request, id string, placement deliveryCheckPlacement) error {
	run, err := executionGetAs[dispatchExecution](q, id)
	if err != nil {
		return err
	}
	if run.Dispatch == nil || run.HostID != nil || run.State != "preparing" {
		return fail(409, "The corrective check did not produce an unplaced execution.")
	}
	run.Dispatch.DeliveryCheck = &placement
	hosts, err := loadDispatchContext(q, q.ctx())
	if err != nil {
		return err
	}
	candidates, err := q.app.placementProbe(q, &run, hosts, false)
	if err != nil {
		return err
	}
	best, first, _ := dispatchChoice(candidates)
	if best == nil {
		const noRoute = "No eligible host can run the corrected delivery check"
		if first != nil {
			return fail(409, noRoute+". "+first.Skipped)
		}
		return fail(409, noRoute)
	}
	return executionPutSettling(q, &run, false)
}

func reconcileUnavailableDeliveryCheck(q *Request, now time.Time, t db.Task, gap *agentExecution, key, requirement, input, superseded string, attempts []db.TaskDeliveryVerification, recoveryBlocked string) (string, time.Time, error) {
	const unavailable = "unavailable_evidence"
	traceDeliveryGapRefusal(q, unavailable)
	span := deliveryWakeSpan(q)
	span.Set("fleet.delivery_verify.gap", unavailable)
	span.Set("fleet.delivery_verify.decision", "recovery_required")
	reason := deliveryUnavailableReason(gap)
	reasonCode := unavailable
	blocked := blockedCheck{Run: gap.ID, Remover: "Problems duty"}
	stop := func(detail string, due time.Time) (string, time.Time, error) {
		blocked.Resumes = firstString(blocked.Resumes, detail)
		return "live check needs repair", due, taskRecoveryProblem(q, t, gap.ID, gap.SessionID, reason+". "+detail, "delivery",
			deliveryRecoveryTelemetry{ReasonCode: reasonCode, GapRefusalReason: unavailable, Blocked: &blocked})
	}
	if deliveryReplayGap(t, deref(gap.Report.Summary)) {
		// No run can observe this, on the reporting profile or another: a task run reads only its own signals.
		return stop(signalReplayRoute, time.Time{})
	}
	if missing := deliveryWorkReportGap(t, deref(gap.Report.Summary)); missing != "" {
		blocked.Missing = missing
		return stop(deliveryWorkReportUnavailable, time.Time{})
	}
	_, capability := deliveryCheckConstraints(deref(gap.Report.Summary), requirement)
	placement, err := deliveryRolePlacement(q, t, gap, requirement)
	if err != nil {
		return "", time.Time{}, err
	}
	picture, err := deliveryPictureTarget(q, t, gap)
	if err != nil {
		return "", time.Time{}, err
	}
	if tool, ok := strings.CutPrefix(capability, "tool:"); ok && picture == "" { // a refused picture is a right, not a tool of a host
		placement.Tool = tool
	}
	if capability == "" {
		summary := strings.ToLower(deref(gap.Report.Summary))
		codes := deliveryLegacyGapCode.FindAllString(summary, -1)
		if len(codes) > 0 {
			slices.Sort(codes)
			capability = strings.Join(slices.Compact(codes), " ")
		} else {
			line, _, _ := strings.Cut(summary, "\n")
			capability = deliveryFailureVolatile.ReplaceAllString(line, "#")
			capability = strings.Trim(strings.Join(strings.Fields(capability), " "), " .")
		}
	}
	// A Fleet read is a right of a role, not a tool of a host (task_delivery_verifier.go).
	reads := deliveryRoleReads(t, deref(gap.Report.Summary))
	signed := placement.Platform // a right of a role is the same on every platform
	if reads != nil {
		role := deliveryRoleSignature(reads)
		refused, err := q.db().TaskDeliveryCheckRefused(q.ctx(), db.TaskDeliveryCheckRefusedParams{
			TaskID: t.ID, VerificationKey: key, ExecutionID: gap.ID, Signature: role,
		})
		if err != nil {
			return "", time.Time{}, err
		}
		if refused {
			reads = nil
		} else {
			capability, placement.Tool, signed = "role:"+strings.Join(reads, " "), "", ""
		}
	}
	mismatch, err := deliveryCheckHostMismatch(q, gap, placement)
	if err != nil {
		return "", time.Time{}, err
	}
	mismatch = mismatch && picture == ""
	if mismatch && reads == nil {
		// Free-form diagnostics differ by host. The declared constraint identifies the same gap.
		capability = contract.ToolCapability(placement.Tool)
	}
	blocked.Missing = strings.TrimSpace(string(signed) + " " + capability)
	signature := deliveryCheckSignature(signed, capability)
	if err := q.db().TaskDeliveryCheckBreakerOpen(q.ctx(), db.TaskDeliveryCheckBreakerOpenParams{
		TaskID: t.ID, ProjectID: t.ProjectID, Signature: signature, VerificationKey: key, ExecutionID: gap.ID,
	}); err != nil {
		return "", time.Time{}, err
	}
	breaker, err := q.db().TaskDeliveryCheckBreaker(q.ctx(), db.TaskDeliveryCheckBreakerParams{TaskID: t.ID, Signature: signature})
	if err != nil {
		return "", time.Time{}, err
	}
	if breaker.ResumedBy != nil {
		return stop("The same prerequisite already received one corrected verification turn.", time.Time{})
	}
	began, _ := jsonNumber(gap.StartedAt) // a repair that ended while this check ran counts
	repaired, hosts, err := deliveryCheckRepair(q, t, deref(breaker.RepairTaskID), time.UnixMilli(int64(began)))
	if err != nil {
		return "", time.Time{}, err
	}
	// A blocked check is not an attempt: one fresh retry covers a short fault, then the repaired item resumes the check.
	retry := !repaired && !mismatch && reads == nil
	if !repaired && len(attempts) >= deliveryCheckMaxAttempts {
		if shared, err := shareDeliveryCheckRepair(q, t, signature); err != nil {
			return "", time.Time{}, err
		} else if shared != "" {
			blocked.Remover = "task " + shared
			return stop("The check starts again when "+shared+" is accepted.", time.Time{})
		}
		return stop("The check starts again when a repair linked with deliveryRepair: true is accepted.", time.Time{})
	}
	if due := time.UnixMilli(gap.Report.At).Add(deliveryBlockedRetryAfter); retry && picture == "" && now.Before(due) {
		return "waiting to retry a blocked live check", due, nil
	}
	if recoveryBlocked == "" {
		blocked, err := taskRecoveryReplayBlocked(q, t.ID, strPtr(gap.SessionID))
		if err != nil {
			return "", time.Time{}, err
		}
		if blocked {
			recoveryBlocked = "technical recovery blocked"
		}
	}
	if recoveryBlocked != "" {
		return stop("Corrective verification is blocked by "+recoveryBlocked+".", time.Time{})
	}
	if err := checkDeliveryGapReport(q, t, gap, key); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 409 {
			return stop(refusal.Msg, time.Time{})
		}
		return "", time.Time{}, err
	}
	var verifier deliveryVerifier
	if reads != nil {
		var refusal string
		verifier, refusal, err = deliveryCheckVerifier(q, t, gap, reads)
		if err != nil {
			return "", time.Time{}, err
		}
		if refusal != "" {
			reasonCode = deliveryNoVerifier
			// A changed role mapping or grant admits the check at a later pass.
			return stop(refusal, now.Add(taskLifecycleAuditPeriod))
		}
	} else if repaired {
		placement.Versions = hosts
		if reads = deliveryRepairedReads(t, deref(gap.Report.Summary)); reads != nil {
			var refusal string
			verifier, refusal, err = deliveryCheckVerifier(q, t, gap, reads)
			if err != nil {
				return "", time.Time{}, err
			}
			if refusal != "" {
				reasonCode = deliveryNoVerifier
				return stop(refusal, now.Add(taskLifecycleAuditPeriod))
			}
		}
	}
	requestID := "verify-delivery:" + key + ":corrected:" + signature
	if repaired || retry {
		requestID = "verify-delivery:" + key + ":after:" + firstString(superseded, gap.ID)
	}
	if retry {
		signature = "" // the repair keeps its corrected turn
	}
	var run *agentExecution
	if reads != nil {
		run, err = admitRoleDeliveryCheck(q, t, gap, requestID, input, key, reads, verifier, placement)
	} else if picture != "" {
		run, err = admitPictureDeliveryCheck(q, t, gap, requestID, input, key, picture, placement)
	} else {
		run, err = admitCorrectedDeliveryCheck(q, t, gap, requestID, input, placement)
	}
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			var due time.Time
			if !mismatch {
				due = now.Add(taskLifecycleAuditPeriod)
			}
			blocked.Resumes = "The check starts again when an eligible host can run it, or when a repair linked with deliveryRepair: true is accepted."
			return stop(refusal.Msg, due)
		}
		return "", time.Time{}, err
	}
	if run == nil {
		return "waiting to admit corrected live check", now.Add(5 * time.Second), nil
	}
	if err := recordCorrectedDeliveryCheck(q, now, t, key, signature, run.ID, len(attempts)+1); err != nil {
		return "", time.Time{}, err
	}
	span.Set("fleet.delivery_verify.attempt", deliveryVerifyAttempt(len(attempts)+1))
	span.Set("fleet.delivery_verify.decision", "admitted")
	return "", now.Add(5 * time.Second), nil
}

// deliveryPictureTarget: the site target whose picture is all that a check lacks, "" when its report names another gap too,
// the project or the director's rights allow no capture, or the run was already a check of its own.
func deliveryPictureTarget(q *Request, t db.Task, gap *agentExecution) (string, error) {
	named, summary := false, strings.ToLower(deref(gap.Report.Summary))
	for _, line := range strings.Split(summary, "\n") {
		line = strings.TrimSpace(line)
		if deliveryPictureGap.MatchString(line) {
			named = true
		} else if strings.HasPrefix(line, "missing capability:") || strings.HasPrefix(line, "required platform:") {
			return "", nil
		}
	}
	project := deref(t.ProjectID)
	policy := screenshotPolicy(project, agentView[siteAccessProject](projectSettingsOf(q, project)).Config)
	if !named || !policy.Capture || !strings.Contains(summary, "capture-denied") {
		return "", nil
	}
	s, err := sessionMaybe(q, gap.SessionID)
	if err != nil || s == nil || deliveryCheckOf(s.rest) != nil ||
		!fleetCaptureSession(t.ID, "read", false, q.peopleSnapshot().person(firstString(deref(t.DirectedBy), s.DirectedBy))) {
		return "", err
	}
	return policy.Target, nil
}

// admitPictureDeliveryCheck finishes a check that lacks only a picture in a read-only session of its own, which names the
// site target. Who may take a picture is decided where it always is (managedScreenshotRun).
func admitPictureDeliveryCheck(q *Request, t db.Task, gap *agentExecution, requestID, input, key, target string, placement deliveryCheckPlacement) (*agentExecution, error) {
	input += fmt.Sprintf("\nRun %[1]s already made this check and lacks only a picture of the site. This run finishes the check: it is read-only and may take the picture. Read the installed version on the site first. Use a saved picture of this task if it shows what is needed on that same version (artifact_list with the taskId, then artifact_get); take a new one only otherwise. Change nothing on the site. In the summary name the version and each picture, and say plainly what you saw yourself and what you take from run %[1]s. What that run saw counts only if its report names the same installed version and neither a failure nor another part it did not see. Otherwise, unless you see the missing parts yourself, report outcome failed with the same liveCheck key and liveCheckGap unavailable_evidence, and name what must be observed again. The report of run %[1]s:\n%[2]s",
		gap.ID, clipRunes(contract.RedactSecrets(deref(gap.Report.Summary)), deliveryReportShown))
	return admitPlacedDeliveryCheck(q, placement, func() (*agentExecution, error) {
		return admitFreshDeliveryCheck(q, t, gap, requestID, input, func(s *agentSession) {
			s.SiteTargetID = target
			s.rest = recordRest{deliveryCheckField: jsonBytes(deliveryCheckSession{Key: key, Source: gap.SessionID, Reads: []string{}})}
		})
	})
}

// deliveryRolePlacement keeps the platform the gap or the task's environment names.
func deliveryRolePlacement(q *Request, t db.Task, gap *agentExecution, requirement string) (deliveryCheckPlacement, error) {
	platform, _ := deliveryCheckConstraints(deref(gap.Report.Summary), requirement)
	placement := deliveryCheckPlacement{Platform: platform}
	if platform == "" {
		blockers, err := q.db().TaskEnvironmentBlockers(q.ctx(), &t.ID)
		if err != nil {
			return placement, err
		}
		if slices.ContainsFunc(blockers, func(b db.TaskEnvironmentBlockersRow) bool { return b.Linux }) {
			placement.Platform = contract.PlatformLinux
		}
	}
	return placement, nil
}

// shareDeliveryCheckRepair makes t wait for the open repair that another task of the project already has for the item.
func shareDeliveryCheckRepair(q *Request, t db.Task, signature string) (string, error) {
	repair, err := q.db().TaskDeliveryCheckSharedRepair(q.ctx(), db.TaskDeliveryCheckSharedRepairParams{
		TaskID: t.ID, ProjectID: t.ProjectID, Signature: signature})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := editTaskDependency(q, t, "", repair.ID, ""); err != nil {
		if refusal := (*HTTPError)(nil); errors.As(err, &refusal) && refusal.Code < 500 {
			return "", nil // the repair itself waits for this task
		}
		return "", err
	}
	return repair.Code, linkDeliveryCheckRepair(q, t.ID, repair.ID)
}

// recordCorrectedDeliveryCheck admits the check and spends the breaker's one corrected turn; a fresh retry has no signature.
func recordCorrectedDeliveryCheck(q *Request, now time.Time, t db.Task, key, signature, runID string, attempt int) error {
	if err := q.db().TaskDeliveryVerificationAdmit(q.ctx(), db.TaskDeliveryVerificationAdmitParams{
		VerificationKey: key, TaskID: t.ID, ProjectID: t.ProjectID, ExecutionID: runID,
		Deadline: now.Add(deliveryCheckWindow), Attempt: int32(attempt),
	}); err != nil {
		return err
	}
	return q.db().TaskDeliveryCheckBreakerResume(q.ctx(), db.TaskDeliveryCheckBreakerResumeParams{
		TaskID: t.ID, Signature: signature, ResumedBy: &runID,
	})
}

// Use the executor poll's observed platform and capabilities to distinguish a
// placement mismatch from a capability failure within a qualifying executor.
func deliveryCheckHostMismatch(q *Request, gap *agentExecution, placement deliveryCheckPlacement) (bool, error) {
	if (placement.Platform == "" && placement.Tool == "") || deref(gap.HostID) == "" {
		return false, nil
	}
	row, err := q.db().HostObservationOf(q.ctx(), *gap.HostID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var seen hostSeen
	if err := lenientDecode(row.Payload, &seen); err != nil {
		return false, err
	}
	if placement.Platform != "" && contract.Platform(seen.Platform).Valid() && string(placement.Platform) != seen.Platform {
		return true, nil
	}
	return placement.Tool != "" && seen.Capabilities != nil &&
		!contract.HasCapability(seen.Capabilities, contract.ToolCapability(placement.Tool)), nil
}

const deliveryRepairFailed = "delivery_repair_failed"

func reportFailedDeliveryCheckRepair(q *Request, t db.Task) (bool, error) {
	repair, err := unscoped(q, func() (db.TaskDeliveryCheckFailedRepairRow, error) {
		return q.db().TaskDeliveryCheckFailedRepair(q.ctx(), t.ID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	run, err := executionMaybe(q, repair.ExecutionID)
	if err != nil {
		return false, err
	}
	reason := fmt.Sprintf("Delivery verification repair %s %s. Designate a replacement repair or resolve the dependency.", repair.Repair, repair.State)
	var session string
	if run != nil {
		session = run.SessionID
		if run.Report != nil {
			reason += " " + deliveryUnavailableReason(run)
		}
	}
	return true, taskRecoveryProblem(q, t, repair.ExecutionID, session, reason, "delivery",
		deliveryRecoveryTelemetry{ReasonCode: deliveryRepairFailed, GapRefusalReason: "unavailable_evidence"})
}
