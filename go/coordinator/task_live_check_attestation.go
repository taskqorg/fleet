package main

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// External live-check proof (docs/contracts/task-lifecycle.md, External live-check proof).
// The row keeps the submitted evidence and the version qualification made for its exact delivery.
type liveCheckSubject struct {
	taskID, projectID, key, checkKey string
	delivery                         deliveryMergedPR
	installedAt, now                 time.Time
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
	case a.CaptureKey == "":
		return "The check has no verified observation of the original."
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
		s.checkKey = retained.VerificationKey
		s.key = externalCheckBinding(s.checkKey, pr)
	}
	return s, nil
}

func fleetAttestationTag(version string) string {
	if releaseVersionRe.MatchString(version) {
		return "v" + version
	}
	return version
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
		if a.EvidenceArtifactID != "" {
			ctx := fleetScreenshotReadContext(withTx(q), fleetScreenshotReader(q.person))
			if _, err := readableArtifactRow(ctx, q.app, a.EvidenceArtifactID); err == nil {
				f.EvidenceArtifactId = &a.EvidenceArtifactID
			}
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

// externalCaptureRefusal evaluates only the observation saved at capture time.
// Its successful installation status includes the producer's release ancestry check.
func externalCaptureRefusal(a db.TaskLiveCheckAttestation, s liveCheckSubject, r *contract.TaskLiveCheckAttachRequest, f externalCaptureFacts) string {
	pr := s.delivery
	switch {
	case deref(r.ExpectedMergeSha) != pr.MergeSHA || f.MergeSHA != pr.MergeSHA || f.HeadSHA != pr.HeadSHA || f.Change != pr.URL:
		return "The original observation belongs to a different delivery."
	case f.CheckKey == "" || f.CheckKey != s.checkKey:
		return "The original observation belongs to a different live-check requirement."
	case f.InstallationGap != "":
		return "The original observation could not verify installation: " + f.InstallationGap
	case f.CapturedAt == nil || a.CheckedAt == nil || !a.CheckedAt.Truncate(time.Second).Equal(f.CapturedAt.Truncate(time.Second)):
		return "The reported check time does not match the original observation."
	case !validCommitSHA(f.InstalledSHA) || f.InstalledVersion == "":
		return "The original observation has no verified installed revision."
	}
	if pr.GitLab != nil {
		// The pipeline and both health samples belong to the observation, not the latest deployment.
		if f.GitLab == nil || f.GitLab.Policy != pr.GitLab.Policy || f.GitLab.Branch != pr.GitLab.Branch ||
			f.GitLab.SHA != f.InstalledSHA || f.HealthSHA != f.InstalledSHA || a.InstalledVersion != f.InstalledVersion {
			return "The reported version does not match the original GitLab installation observation."
		}
	} else {
		if f.GitLab != nil || f.DeliveryAt != pr.DeliveredAt || fleetAttestationTag(a.InstalledVersion) != fleetAttestationTag(f.InstalledVersion) {
			return "The reported version does not match the original Fleet installation observation."
		}
		if !uiOnlyRelease(pr.Release) {
			if !f.LinuxExecutor || f.ExecutorGap != "" {
				return firstString(f.ExecutorGap, "The original observation did not verify an eligible Linux executor.")
			}
			if fleetAttestationTag(f.ExecutorVersion) != fleetAttestationTag(f.InstalledVersion) {
				return "The Linux executor version at capture did not match the verified Fleet installation."
			}
		}
	}
	installed, err := time.Parse(time.RFC3339Nano, f.DeliveryAt)
	if err != nil || installed.Before(s.installedAt) || f.CapturedAt.Before(installed) {
		return "The original observation has no matching installation before capture."
	}
	return ""
}

func qualifyExternalCapture(q *Request, a *db.TaskLiveCheckAttestation, s liveCheckSubject, r *contract.TaskLiveCheckAttachRequest) error {
	id := deref(r.EvidenceArtifactId)
	if id == "" {
		a.VersionRefusal = "The live check has no original with a retained observation."
		return nil
	}
	ctx := fleetScreenshotReadContext(withTx(q), fleetScreenshotReader(q.person))
	original, err := readableArtifactRow(ctx, q.app, id)
	var denied *HTTPError
	if errors.Is(err, errNotFound) || errors.As(err, &denied) && (denied.Code == 403 || denied.Code == 404) {
		a.VersionRefusal = "The original evidence is unavailable to this actor."
		return nil
	}
	if err != nil {
		return err
	}
	if deref(original.TaskID) != s.taskID || deref(original.ProjectID) != s.projectID {
		a.VersionRefusal = "The original evidence does not belong to this task and project."
		return nil
	}
	a.EvidenceArtifactID = original.ID
	observations, err := q.db().ExternalCheckCaptureForOriginal(q.ctx(), db.ExternalCheckCaptureForOriginalParams{
		ArtifactID: original.ID, ProjectID: original.ProjectID, TaskID: original.TaskID,
	})
	if err != nil {
		return err
	}
	switch len(observations) {
	case 0:
		a.VersionRefusal = "The original evidence has no retained capture observation."
		return nil
	case 1:
	default:
		a.VersionRefusal = "The original evidence matches multiple retained capture observations."
		return nil
	}
	row := observations[0]
	var f externalCaptureFacts
	if err := json.Unmarshal(row.Facts, &f); err != nil {
		return err
	}
	a.VersionRefusal = externalCaptureRefusal(*a, s, r, f)
	if a.VersionRefusal == "" {
		a.CaptureKey = frameHash([]string{row.ExecutionID, row.ID})
		a.VersionTarget = f.InstalledSHA
	}
	return nil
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
	var composite compositeQualification
	if r.Composite != nil {
		if composite, err = qualifyCompositeCheck(q, t, a, s, r); err != nil {
			return none, err
		}
		// The submitted references stay readable with the row, also when they do not qualify.
		a.Observed += "\nComposite record: " + composite.record
		a.EvidenceArtifactID = composite.evidenceArtifactID
	}
	if reason := liveCheckEvidenceRefusal(a, s); reason != "" {
		a.VersionRefusal = reason
	} else if r.Composite != nil {
		a.VersionRefusal = composite.refusal
		if composite.refusal == "" {
			a.CaptureKey, a.VersionTarget = composite.captureKey, composite.target
		}
	} else if err := qualifyExternalCapture(q, &a, s, r); err != nil {
		return none, err
	}
	// The task lifecycle lock serializes claims, including aliases of the same original.
	if a.CaptureKey != "" {
		for _, row := range prior {
			if row.CaptureKey != a.CaptureKey || row.VersionRefusal != "" {
				continue
			}
			if sameLiveCheckObservation(row, a) {
				return taskDetail(q, t.ID)
			}
			a.VersionRefusal = "This capture already qualified a live check."
			a.VersionTarget = ""
			break
		}
	}
	for _, row := range prior {
		if sameLiveCheckObservation(row, a) && row.VersionTarget == a.VersionTarget && row.VersionRefusal == a.VersionRefusal {
			return taskDetail(q, t.ID)
		}
	}
	if err := q.db().TaskLiveCheckAttestationInsert(q.ctx(), db.TaskLiveCheckAttestationInsertParams{
		ID: a.ID, TaskID: a.TaskID, ProjectID: a.ProjectID, Outcome: a.Outcome, Complete: a.Complete,
		Observed: a.Observed, InstalledVersion: a.InstalledVersion, CheckedAt: a.CheckedAt, RecordedBy: a.RecordedBy,
		DeliveryKey: a.DeliveryKey, CaptureKey: a.CaptureKey, EvidenceArtifactID: a.EvidenceArtifactID, VersionTarget: a.VersionTarget, VersionRefusal: a.VersionRefusal,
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
		Composite        string     `json:"composite,omitempty"` // the bundle of a composite check that qualified
	}{
		Outcome: a.Outcome, Complete: a.Complete, Observed: truncateRunes(a.Observed, 500),
		InstalledVersion: truncateRunes(a.InstalledVersion, 120), CheckedAt: a.CheckedAt,
		RecordedBy: truncateRunes(a.RecordedBy, 120), Counted: reason == "", RefusalReason: reason, VersionTarget: a.VersionTarget,
	}
	if r.Composite != nil {
		summary.Composite = a.CaptureKey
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
	evidenceA := firstString(a.CaptureKey, a.EvidenceArtifactID)
	evidenceB := firstString(b.CaptureKey, b.EvidenceArtifactID)
	return a.TaskID == b.TaskID && deref(a.ProjectID) == deref(b.ProjectID) &&
		a.CheckedAt != nil && b.CheckedAt != nil && a.CheckedAt.Equal(*b.CheckedAt) &&
		evidenceA == evidenceB &&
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
