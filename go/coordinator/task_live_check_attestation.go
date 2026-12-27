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
func qualifyAttestationVersion(q *Request, a db.TaskLiveCheckAttestation, s liveCheckSubject) (target, refusal string, err error) {
	pr := s.delivery
	const wrongVersion = "The reported version does not match an installed release for this delivery."
	if pr.GitLab != nil {
		if a.InstalledVersion == pr.GitLab.SHA {
			return pr.GitLab.SHA, "", nil
		}
		return "", wrongVersion, nil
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
	if installedVersion != releaseVersionOf(tag) {
		return "", wrongVersion, nil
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
			Counted: reason == "", RefusalReason: optStr(reason),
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
	for _, row := range prior {
		if sameLiveCheckObservation(row, a) && liveCheckAttestationRefusal(row, s) == "" {
			return taskDetail(q, t.ID)
		}
	}
	if reason := liveCheckEvidenceRefusal(a, s); reason == "" {
		a.VersionTarget, a.VersionRefusal, err = qualifyAttestationVersion(q, a, s)
		if err != nil {
			return none, err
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
		DeliveryKey: a.DeliveryKey, VersionTarget: a.VersionTarget, VersionRefusal: a.VersionRefusal,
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
	}{
		Outcome: a.Outcome, Complete: a.Complete, Observed: truncateRunes(a.Observed, 500),
		InstalledVersion: truncateRunes(a.InstalledVersion, 120), CheckedAt: a.CheckedAt,
		RecordedBy: truncateRunes(a.RecordedBy, 120), Counted: reason == "", RefusalReason: reason, VersionTarget: a.VersionTarget,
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
