package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// External live-check proof (docs/contracts/task-lifecycle.md, External live-check proof).
// The row keeps the submitted evidence and the version qualification made for its exact delivery.
type liveCheckSubject struct {
	taskID, projectID, key string
	delivery               deliveryMergedPR
	installedAt, now       time.Time
}

func externalCheckBinding(key string, pr deliveryMergedPR) string {
	parts := []string{key, installedCheckTarget(pr)}
	if pr.GitLab != nil {
		parts = append(parts, pr.GitLab.SHA, pr.GitLab.Branch)
	}
	return frameHash(parts)
}

func liveCheckEvidenceRefusal(a db.TaskLiveCheckAttestation, s liveCheckSubject) string {
	switch {
	case a.Outcome != "affirmative":
		return "The check outcome is not affirmative."
	case !a.Complete || strings.TrimSpace(a.RecordedBy) == "" ||
		strings.TrimSpace(a.Observed) == "" || strings.TrimSpace(a.InstalledVersion) == "":
		return "The check evidence is incomplete."
	case a.CheckedAt == nil || a.CheckedAt.After(s.now):
		return "The check time is missing, invalid or in the future."
	case s.key == "" || s.installedAt.IsZero():
		return "The task has no verified current installation and live-check key."
	case a.TaskID != s.taskID || deref(a.ProjectID) != s.projectID:
		return "The check belongs to a different task or project."
	case a.CheckedAt.Before(s.installedAt):
		return "The check predates installation."
	}
	return ""
}

// liveCheckAttestationRefusal is the shared eligibility predicate. An empty reason means the row counts.
func liveCheckAttestationRefusal(a db.TaskLiveCheckAttestation, s liveCheckSubject) string {
	if reason := liveCheckEvidenceRefusal(a, s); reason != "" {
		return reason
	}
	switch {
	case a.DeliveryKey == "":
		return "This check was recorded without a delivery binding."
	case a.DeliveryKey != s.key:
		return "The check belongs to a different installation or live-check requirement."
	case a.VersionRefusal != "":
		return a.VersionRefusal
	case a.EvidenceArtifactID == "":
		return "The check has no original evidence report."
	case !validCommitSHA(a.VersionTarget):
		return "The installed revision was not verified."
	}
	return ""
}

func liveCheckSubjectFor(q *Request, t db.Task) (liveCheckSubject, error) {
	s := liveCheckSubject{taskID: t.ID, projectID: deref(t.ProjectID), now: time.Now()}
	retained, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	if err != nil || deref(retained.ProjectID) != s.projectID {
		return s, err
	}
	state, pr, installed, err := taskOutcomeInstallation(q, t, retained)
	if err != nil || state != "installed" || !taskDeliveryInstalled(pr) {
		return s, err
	}
	s.delivery, s.installedAt = pr, installed
	check, err := taskLiveCheck(t)
	if err == nil && check != "" && retained.VerificationKey == deliveryCheckKey(t.ID, check, pr) {
		s.key = externalCheckBinding(retained.VerificationKey, pr)
	}
	return s, nil
}

func fleetAttestationTag(version string) string {
	if releaseVersionRe.MatchString(version) {
		return "v" + version
	}
	return version
}

func externalReleaseMatchesDelivery(tag string, release contract.DeliveryRelease, pr deliveryMergedPR, checkedAt time.Time) bool {
	v, original := releaseVersionOf(tag), releaseVersionOf(pr.Release)
	published, err := time.Parse(time.RFC3339Nano, release.Published)
	return release.Tag == tag && deliveryReleaseTag(tag) && validCommitSHA(release.Target) &&
		releaseVersionRe.MatchString(v) && releaseVersionRe.MatchString(original) && !versionLess(v, original) &&
		(!uiOnlyRelease(tag) || uiOnlyRelease(pr.Release)) && err == nil && !checkedAt.Before(published) &&
		(tag != pr.Release || release.Target == pr.ReleaseTarget)
}

func externalGitLabVersion(s liveCheckSubject, a db.TaskLiveCheckAttestation) (string, string) {
	pr := s.delivery
	key := gitLabDeliveryRepoKey(urlHost(pr.URL), pr.Repo)
	deliveryMu.Lock()
	repo := deliveryLast.repos[key]
	deliveryMu.Unlock()
	if repo == nil || repo.problem != "" || repo.checkedAt.Before(*a.CheckedAt) {
		return "", "Fleet has no GitLab deployment observation covering the check time."
	}
	// The delivery observer qualified the jobs, health and ancestry for this merge and project.
	install := repo.gitLabInstalls[s.projectID][pr.MergeSHA]
	if install == nil || install.Policy != pr.GitLab.Policy || install.Branch != pr.GitLab.Branch {
		return "", "Fleet has no verified current deployment for the delivered merge."
	}
	at, err := time.Parse(time.RFC3339Nano, install.At)
	if err != nil || at.Before(s.installedAt) || at.After(*a.CheckedAt) || !validCommitSHA(install.SHA) || a.InstalledVersion != install.SHA {
		return "", "The reported SHA does not match the verified GitLab deployment at the check time."
	}
	return install.SHA, ""
}

func releaseExecutorInstalledAt(release contract.DeliveryRelease, host string, at time.Time) bool {
	published, _ := time.Parse(time.RFC3339Nano, release.Published) // checked before this call
	installed, err := time.Parse(time.RFC3339Nano, release.Installed[host])
	return release.InstalledVersions[host] == releaseVersionOf(release.Tag) && err == nil &&
		!installed.Before(published) && !installed.After(at)
}

func attestationExecutorInstalled(q *Request, pr deliveryMergedPR, release contract.DeliveryRelease, at time.Time, browser bool) (bool, error) {
	expected := releaseVersionOf(release.Tag)
	for _, host := range pr.InstalledOn {
		if host.Target == "coordinator" || host.Target == "site" || !releaseExecutorInstalledAt(release, host.Target, at) {
			continue
		}
		update, err := q.db().HostUpdateAt(q.ctx(), db.HostUpdateAtParams{HostID: host.Target, CheckedAt: pgtype.Timestamptz{Time: at, Valid: true}})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if update.Version != expected || update.UpdateState != string(contract.UpdateStateOk) {
			continue
		}
		if !browser {
			return true, nil
		}
		observation, err := q.db().HostObservationOf(q.ctx(), host.Target)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		var seen hostSeen
		if err := json.Unmarshal(observation.Payload, &seen); err != nil {
			return false, err
		}
		if seen.Platform == string(contract.PlatformLinux) && fleetCaptureHostCapable(seen.Capabilities) {
			return true, nil
		}
	}
	return false, nil
}

type attestationCoverageNeeded struct{ binding, project, merge, target string }

func (*attestationCoverageNeeded) Error() string {
	return "read release ancestry for external live check"
}

type attestationCoverage struct {
	request attestationCoverageNeeded
	covered bool
	err     error
}

// Version qualification uses retained release history and the ordered site sightings,
// which distinguish what was installed at check time from what a newer release made available.
func qualifyAttestationVersion(q *Request, a db.TaskLiveCheckAttestation, s liveCheckSubject, browser bool) (target, refusal string, err error) {
	pr := s.delivery
	const wrongVersion = "The reported version does not match an installed release for this delivery."
	if pr.GitLab != nil {
		target, refusal := externalGitLabVersion(s, a)
		return target, refusal, nil
	}
	tag := fleetAttestationTag(a.InstalledVersion)
	if !deliveryReleaseTag(tag) || !releaseVersionRe.MatchString(releaseVersionOf(tag)) {
		return "", wrongVersion, nil
	}
	raw, err := q.db().EntDeliveryRelease(q.ctx(), tag)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "The reported version has no retained release record.", nil
	}
	if err != nil {
		return "", "", err
	}
	var release contract.DeliveryRelease
	if err := json.Unmarshal(raw, &release); err != nil {
		return "", "", err
	}
	if !externalReleaseMatchesDelivery(tag, release, pr, *a.CheckedAt) {
		return "", wrongVersion, nil
	}
	site, err := q.db().DeliverySiteAt(q.ctx(), pgtype.Timestamptz{Time: *a.CheckedAt, Valid: true})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "Fleet has no installation sighting covering the check time.", nil
	}
	if err != nil {
		return "", "", err
	}
	installedVersion := site.CoordinatorVersion
	if uiOnlyRelease(pr.Release) {
		installedVersion = site.UiVersion
	}
	if installedVersion != releaseVersionOf(tag) || browser && site.UiVersion != installedVersion {
		return "", wrongVersion, nil
	}
	if !uiOnlyRelease(pr.Release) {
		installed, err := attestationExecutorInstalled(q, pr, release, *a.CheckedAt, browser)
		if err != nil {
			return "", "", err
		}
		if !installed {
			return "", "Fleet has no matching installation of that release on an eligible executor at the check time.", nil
		}
	}
	if release.Target == pr.ReleaseTarget || release.Target == pr.MergeSHA {
		return release.Target, "", nil
	}
	need := attestationCoverageNeeded{s.key, s.projectID, pr.MergeSHA, release.Target}
	switch {
	case q.attestationCoverage == nil:
		return "", "", &need
	case q.attestationCoverage.request != need:
		return "", "", fail(409, "The selected delivery or release changed during verification. Read the current delivery before retrying.")
	case q.attestationCoverage.err != nil:
		return "", "Release ancestry could not be verified for the reported version.", nil
	case !q.attestationCoverage.covered:
		return "", "The reported release does not contain the delivered merge.", nil
	default:
		return release.Target, "", nil
	}
}

// externalLiveChecks returns eligible attestations for this exact installation.
func externalLiveChecks(q *Request, t db.Task, pr deliveryMergedPR, key string) ([]db.TaskLiveCheckAttestation, error) {
	rows, err := q.db().TaskLiveCheckAttestations(q.ctx(), t.ID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	s, err := liveCheckSubjectFor(q, t)
	if err != nil || s.key != externalCheckBinding(key, pr) {
		return nil, err
	}
	var out []db.TaskLiveCheckAttestation
	for _, a := range rows {
		if liveCheckAttestationRefusal(a, s) == "" {
			out = append(out, a)
		}
	}
	return out, nil
}

func externalLiveCheckMilestone(q *Request, t db.Task, requirement string, pr deliveryMergedPR) (*time.Time, error) {
	if !taskDeliveryInstalled(pr) {
		return nil, nil
	}
	key := deliveryCheckKey(t.ID, requirement, pr)
	checks, err := externalLiveChecks(q, t, pr, key)
	if err != nil || len(checks) == 0 {
		return nil, err
	}
	installed, err := time.Parse(time.RFC3339Nano, pr.DeliveredAt)
	if err != nil {
		return nil, nil
	}
	proof, err := latestInstalledTaskProof(q, t, pr, key, installed)
	if err != nil || proof.verdict != "proven" {
		return nil, err
	}
	for _, a := range checks {
		if a.ID == proof.id {
			return a.CheckedAt, nil
		}
	}
	return nil, nil
}

func taskLiveCheckAttestationFacts(q *Request, t db.Task) ([]contract.TaskLiveCheckAttestation, error) {
	rows, err := q.db().TaskLiveCheckAttestations(q.ctx(), t.ID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	s, err := liveCheckSubjectFor(q, t)
	if err != nil {
		return nil, err
	}
	out := make([]contract.TaskLiveCheckAttestation, 0, len(rows))
	for _, a := range rows {
		reason := liveCheckAttestationRefusal(a, s)
		f := contract.TaskLiveCheckAttestation{
			Id: a.ID, RecordedBy: a.RecordedBy, RecordedAt: a.RecordedAt.Format(time.RFC3339Nano),
			Observed: a.Observed, InstalledVersion: a.InstalledVersion, Outcome: a.Outcome, Complete: a.Complete,
			Counted: reason == "", RefusalReason: optStr(reason), EvidenceArtifactId: optStr(a.EvidenceArtifactID),
		}
		if a.CheckedAt != nil {
			f.CheckedAt = strPtr(a.CheckedAt.Format(time.RFC3339Nano))
		}
		out = append(out, f)
	}
	return out, nil
}

func init() {
	op("task_live_check_attach", taskLiveCheckAttach)
}

func externalReportMatches(original db.Artifact, id string, s liveCheckSubject, at time.Time) bool {
	report := strings.HasPrefix(original.MediaType, "text/") || strings.HasPrefix(original.MediaType, "application/json")
	return original.ID == id && deref(original.TaskID) == s.taskID && deref(original.ProjectID) == s.projectID &&
		original.State == "stored" && original.Role == "original" && original.DerivedFromArtifactID == nil &&
		report && original.ExecutionID != nil && !at.After(original.CreatedAt)
}

// Bind to a retained original and its producer. The attacher supplies the
// observation, while Fleet supplies the artifact's task, project and time.
func externalCheckOriginal(q *Request, t db.Task, a *db.TaskLiveCheckAttestation, r *contract.TaskLiveCheckAttachRequest, s liveCheckSubject) (browser bool, refusal string, err error) {
	if deref(r.ExpectedMergeSha) != s.delivery.MergeSHA {
		return false, "The expected merge is missing or does not match the current delivery.", nil
	}
	evidence := deref(r.EvidenceArtifactId)
	if evidence == "" {
		return false, "A stored original report of this check is required.", nil
	}
	original, err := q.db().ArtByID(q.ctx(), evidence)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, "", err
	}
	if !externalReportMatches(original, evidence, s, *a.CheckedAt) {
		return false, "The original report is missing, belongs to different work, or predates the check.", nil
	}
	run, err := getExecution(q, *original.ExecutionID)
	if err != nil && !errors.Is(err, errNotFound) {
		return false, "", err
	}
	if run.TaskID != t.ID || run.ProjectID != s.projectID {
		return false, "The report's producing execution is not bound to this task and project.", nil
	}
	browser = contract.FleetProductionCaptureTarget(run.ProjectID, run.SiteTargetID, contract.ProductionBrowserOrigin)
	if browser {
		start, _ := jsonAs[*int64](run.StartedAt)
		end, _ := jsonAs[*int64](run.FinishedAt)
		started, ended := msTimeOf(start), msTimeOf(end)
		if started == nil || ended == nil || run.State != "succeeded" || run.Observation != "confirmed" ||
			a.CheckedAt.Before(*started) || a.CheckedAt.After(*ended) {
			return false, "The check is outside the confirmed managed-browser execution.", nil
		}
	}
	edited, err := q.db().TaskLiveCheckEditedAfter(q.ctx(), db.TaskLiveCheckEditedAfterParams{
		TaskID: t.ID, ProjectID: t.ProjectID, CheckedAt: pgtype.Timestamptz{Time: *a.CheckedAt, Valid: true},
		BriefCheck: strings.TrimSpace(rawText(recOf(t.CompletionRequirements)["liveCheck"])) == "",
	})
	if err != nil {
		return false, "", err
	}
	if edited {
		return false, "The live-check criterion changed after this observation.", nil
	}
	a.EvidenceArtifactID = original.ID
	return browser, "", nil
}

func taskLiveCheckAttach(q *Request, r *contract.TaskLiveCheckAttachRequest) (contract.TaskDetail, error) {
	var none contract.TaskDetail
	if !idOK(r.TaskId) || strings.TrimSpace(r.Observed) == "" || strings.TrimSpace(r.InstalledVersion) == "" {
		return none, fail(400, "Expected taskId, observed and installedVersion")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), r.TaskId); err != nil {
		return none, err
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return none, err
	}
	if q.person == nil || isViewer(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) {
		return none, fail(403, "This actor cannot attach a live check")
	}
	s, err := liveCheckSubjectFor(q, t)
	if err != nil {
		return none, err
	}
	if s.installedAt.IsZero() {
		return none, fail(409, "The task has no verified installed delivery")
	}
	if q.attestationCoverage != nil && q.attestationCoverage.request.binding != s.key {
		return none, fail(409, "The selected delivery changed during verification. Read the current delivery before retrying.")
	}
	a := db.TaskLiveCheckAttestation{
		ID: newID(), TaskID: t.ID, ProjectID: t.ProjectID, Outcome: string(r.Outcome), Complete: r.Complete,
		Observed: strings.TrimSpace(r.Observed), InstalledVersion: strings.TrimSpace(r.InstalledVersion),
		RecordedBy: actor(q, "operator"), DeliveryKey: s.key,
	}
	// Unparseable checkedAt stays NULL. Use the precision of the stored observation.
	if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(r.CheckedAt)); err == nil {
		at = at.UTC().Truncate(time.Microsecond)
		a.CheckedAt = &at
	}
	prior, err := q.db().TaskLiveCheckAttestations(q.ctx(), t.ID)
	if err != nil {
		return none, err
	}
	if reason := liveCheckEvidenceRefusal(a, s); reason == "" {
		var browser bool
		browser, a.VersionRefusal, err = externalCheckOriginal(q, t, &a, r, s)
		if err != nil {
			return none, err
		}
		if a.VersionRefusal == "" {
			for _, row := range prior {
				if row.EvidenceArtifactID == a.EvidenceArtifactID && validCommitSHA(row.VersionTarget) {
					if sameLiveCheckObservation(row, a) {
						return taskDetail(q, t.ID)
					}
					a.VersionRefusal = "This original report already qualified another observation."
					break
				}
			}
		}
		if a.VersionRefusal == "" {
			a.VersionTarget, a.VersionRefusal, err = qualifyAttestationVersion(q, a, s, browser)
			if err != nil {
				return none, err
			}
		}
	} else {
		a.VersionRefusal = reason
	}
	for _, row := range prior {
		if sameLiveCheckObservation(row, a) && row.VersionTarget == a.VersionTarget && row.VersionRefusal == a.VersionRefusal {
			return taskDetail(q, t.ID)
		}
	}
	if err := q.db().TaskLiveCheckAttestationInsert(q.ctx(), db.TaskLiveCheckAttestationInsertParams{
		ID: a.ID, TaskID: a.TaskID, ProjectID: a.ProjectID, Outcome: a.Outcome, Complete: a.Complete,
		Observed: a.Observed, InstalledVersion: a.InstalledVersion, CheckedAt: a.CheckedAt, RecordedBy: a.RecordedBy,
		DeliveryKey: a.DeliveryKey, EvidenceArtifactID: a.EvidenceArtifactID, VersionTarget: a.VersionTarget, VersionRefusal: a.VersionRefusal,
	}); err != nil {
		return none, err
	}
	reason := liveCheckAttestationRefusal(a, s)
	summary := struct {
		Outcome          string     `json:"outcome"`
		Complete         bool       `json:"complete"`
		Observed         string     `json:"observed"`
		InstalledVersion string     `json:"installedVersion"`
		CheckedAt        *time.Time `json:"checkedAt"`
		RecordedBy       string     `json:"recordedBy"`
		Counted          bool       `json:"counted"`
		RefusalReason    string     `json:"refusalReason,omitempty"`
		VersionTarget    string     `json:"versionTarget,omitempty"`
		EvidenceArtifact string     `json:"evidenceArtifactId,omitempty"`
	}{
		Outcome: a.Outcome, Complete: a.Complete, Observed: truncateRunes(a.Observed, 500),
		InstalledVersion: truncateRunes(a.InstalledVersion, 120), CheckedAt: a.CheckedAt,
		RecordedBy: truncateRunes(a.RecordedBy, 120), Counted: reason == "", RefusalReason: reason, VersionTarget: a.VersionTarget,
		EvidenceArtifact: a.EvidenceArtifactID,
	}
	if err := audit(q, "task:"+t.ID, "live_check_attached", nil, summary, auditExtra{ProjectID: t.ProjectID}); err != nil {
		return none, err
	}
	if err := wakeTask(q, t.ID); err != nil {
		return none, err
	}
	return taskDetail(q, t.ID)
}

func sameLiveCheckObservation(a, b db.TaskLiveCheckAttestation) bool {
	return a.TaskID == b.TaskID && deref(a.ProjectID) == deref(b.ProjectID) &&
		a.CheckedAt != nil && b.CheckedAt != nil && a.CheckedAt.Equal(*b.CheckedAt) &&
		a.EvidenceArtifactID == b.EvidenceArtifactID &&
		a.DeliveryKey == b.DeliveryKey && a.Outcome == b.Outcome && a.Complete == b.Complete &&
		fleetAttestationTag(a.InstalledVersion) == fleetAttestationTag(b.InstalledVersion) && a.Observed == b.Observed
}

// truncateRunes keeps the History summary inside the activity payload limit; the stored row keeps the full text.
func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
