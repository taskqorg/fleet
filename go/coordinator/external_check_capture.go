package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

var captureDigest = regexp.MustCompile("^[0-9a-f]{64}$")
var captureID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
var captureChromium = regexp.MustCompile(`^(?:HeadlessChrome|Chrome|Chromium)/[0-9]{1,4}(?:\.[0-9]{1,6}){3}$`)

type externalCaptureFacts struct {
	CheckKey         string              `json:"checkKey,omitempty"`
	MergeSHA         string              `json:"mergeSha,omitempty"`
	HeadSHA          string              `json:"headSha,omitempty"`
	Change           string              `json:"change,omitempty"`
	DeliveryAt       string              `json:"deliveryAt,omitempty"`
	InstalledVersion string              `json:"installedVersion,omitempty"`
	InstalledSHA     string              `json:"installedSha,omitempty"`
	BackendVersion   string              `json:"backendVersion,omitempty"`
	UIVersion        string              `json:"uiVersion,omitempty"`
	DocumentRelease  string              `json:"documentRelease,omitempty"`
	CoordinatorStart *time.Time          `json:"coordinatorStartedAt,omitempty"`
	GitLab           *gitLabInstallation `json:"gitLab,omitempty"`
	HealthSHA        string              `json:"healthSha,omitempty"`
	ExecutorPlatform string              `json:"executorPlatform,omitempty"`
	ExecutorVersion  string              `json:"executorVersion,omitempty"`
	Chromium         string              `json:"chromium,omitempty"`
	ChromiumPlatform string              `json:"chromiumPlatform,omitempty"`
	LinuxExecutor    bool                `json:"linuxExecutor"`
	ExecutorGap      string              `json:"executorGap,omitempty"`
	InstallationGap  string              `json:"installationGap,omitempty"`
	CapturedAt       *time.Time          `json:"capturedAt,omitempty"`
}

type externalCapture struct {
	request   contract.BrowserCaptureObservation
	row       db.ExternalCheckCaptureInsertParams
	facts     externalCaptureFacts
	start     db.ExternalCheckCapture
	retained  *db.ExternalCheckCapture
	healthURL string
}

func capturePlatform(s string) string {
	switch s {
	case "linux", "win32", "darwin":
		return s
	}
	return ""
}

func documentRelease(backendVersion, backendSHA, uiVersion, uiSHA string) string {
	if !validCommitSHA(backendSHA) || !validCommitSHA(uiSHA) ||
		!releaseVersionRe.MatchString(backendVersion) || !releaseVersionRe.MatchString(uiVersion) {
		return ""
	}
	return strings.Join([]string{backendVersion, backendSHA, uiVersion, uiSHA}, ":")
}

func prepareExternalCapture(q *Request, e agentExecution, target contract.AgentSiteTarget, r *contract.BrowserAccessRequest) (*externalCapture, error) {
	o := *r.CaptureObservation
	finished := o.Sha256 != nil
	if !captureID.MatchString(o.Id) || finished && !captureDigest.MatchString(*o.Sha256) {
		return nil, fail(400, "Invalid capture observation identity")
	}
	c := &externalCapture{request: o, row: db.ExternalCheckCaptureInsertParams{
		ExecutionID: e.ID, ID: o.Id, Finished: finished, ProjectID: e.ProjectID, TaskID: e.TaskID,
		TargetID: target.Id, GrantGeneration: *r.Generation, HostID: q.hostID(), ContentHash: o.Sha256,
	}}
	if prior, err := q.db().ExternalCheckCaptureSample(q.ctx(), c.sampleKey(finished)); err == nil {
		if !c.sameBinding(prior) || deref(prior.ContentHash) != deref(o.Sha256) {
			return nil, fail(409, "Capture observation already has a different binding")
		}
		c.retained = &prior
		return c, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	t, err := taskLoad(q, e.TaskID)
	if err != nil || deref(t.ProjectID) != e.ProjectID {
		return nil, err
	}
	if finished {
		start, err := q.db().ExternalCheckCaptureSample(q.ctx(), c.sampleKey(false))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if c.sameBinding(start) {
			c.start = start
		}
	}
	c.facts.ExecutorPlatform = capturePlatform(o.ExecutorPlatform)
	if releaseVersionRe.MatchString(o.ExecutorVersion) {
		c.facts.ExecutorVersion = o.ExecutorVersion
	}
	if captureChromium.MatchString(deref(o.Chromium)) {
		c.facts.Chromium = *o.Chromium
	}
	c.facts.ChromiumPlatform = capturePlatform(deref(o.ChromiumPlatform))
	return c, c.prepareInstallation(q, t, target.Origin)
}

func (c *externalCapture) sampleKey(finished bool) db.ExternalCheckCaptureSampleParams {
	return db.ExternalCheckCaptureSampleParams{ExecutionID: c.row.ExecutionID, ID: c.row.ID, Finished: finished}
}

func (c *externalCapture) sameBinding(row db.ExternalCheckCapture) bool {
	return row.ProjectID == c.row.ProjectID && row.TaskID == c.row.TaskID && row.TargetID == c.row.TargetID &&
		row.GrantGeneration == c.row.GrantGeneration && row.HostID == c.row.HostID
}

func (c *externalCapture) prepareInstallation(q *Request, t db.Task, origin string) error {
	f := &c.facts
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && deref(proof.ProjectID) != c.row.ProjectID {
		f.InstallationGap = "delivery_unavailable"
		return nil
	}
	if err != nil {
		return err
	}
	state, pr, _, err := taskOutcomeInstallation(q, t, proof)
	if err != nil {
		return err
	}
	if state != "installed" {
		f.InstallationGap = "delivery_unverified"
		return nil
	}
	f.MergeSHA, f.HeadSHA, f.Change = pr.MergeSHA, pr.HeadSHA, pr.URL
	requirement, _ := taskLiveCheck(t)
	if requirement == "" {
		f.InstallationGap = "check_unconfigured"
		return nil
	}
	f.CheckKey = deliveryCheckKey(t.ID, requirement, pr)
	if pr.GitLab != nil {
		return c.prepareGitLab(q, pr, origin)
	}
	if !contract.FleetProductionCaptureTarget(c.row.ProjectID, c.row.TargetID, origin) {
		f.InstallationGap = "installation_source_unavailable"
		return nil
	}
	ui := uiRelease()
	backendSHA := ownReleaseCommit()
	uiSHA := deref(ui.Commit)
	if ui.Kind == contract.UiKindBundled {
		uiSHA = backendSHA
	}
	f.DocumentRelease = documentRelease(version, backendSHA, ui.Version, uiSHA)
	f.CoordinatorStart = &coordinatorStarted
	f.BackendVersion, f.UIVersion = version, ui.Version
	f.DeliveryAt, f.InstalledVersion, f.InstalledSHA = pr.DeliveredAt, version, backendSHA
	if uiOnlyRelease(pr.Release) {
		f.InstalledVersion, f.InstalledSHA = ui.Version, uiSHA
	}
	if f.DocumentRelease == "" || versionLess(f.InstalledVersion, releaseVersionOf(pr.Release)) {
		f.InstallationGap = "site_release_unverified"
	}
	return nil
}

func (c *externalCapture) prepareGitLab(q *Request, pr deliveryMergedPR, origin string) error {
	f := &c.facts
	settings, err := parseGitLabDeployment(projectSettingsOf(q, c.row.ProjectID)["delivery"])
	if err != nil {
		return err
	}
	var health *url.URL
	if settings != nil {
		health, _ = url.Parse(settings.HealthURL)
	}
	if health == nil || health.Scheme+"://"+health.Host != origin {
		f.InstallationGap = "gitlab_target_health_unavailable"
		return nil
	}
	key := "gitlab:" + strings.ToLower(urlHost(pr.URL)+"/"+pr.Repo)
	raw, err := q.db().ExternalCheckGitLabInstallation(q.ctx(), db.ExternalCheckGitLabInstallationParams{
		RepositoryKey: key, ProjectID: c.row.ProjectID, MergeSha: pr.MergeSHA,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var installation *gitLabInstallation
	if len(raw) > 0 && json.Unmarshal(raw, &installation) != nil {
		f.InstallationGap = "gitlab_deployment_unavailable"
		return nil
	}
	observed := applyGitLabInstallation(settings, pr, installation)
	if observed.GitLab == nil {
		f.InstallationGap = "gitlab_deployment_unavailable"
		return nil
	}
	f.GitLab = observed.GitLab
	f.DeliveryAt = observed.DeliveredAt
	c.healthURL = settings.HealthURL
	return nil
}

func (c *externalCapture) record(q *Request) error {
	if c.retained != nil {
		return nil
	}
	f := &c.facts
	if c.healthURL != "" {
		sha, err := gitLabHealthSHA(q.ctx(), c.healthURL)
		if validCommitSHA(sha) {
			f.HealthSHA = sha
		}
		switch {
		case err != nil:
			f.InstallationGap = "gitlab_health_unavailable"
		case sha != f.GitLab.SHA:
			f.InstallationGap = "gitlab_installation_changed"
		}
	}
	at := time.Now().UTC()
	if f.InstallationGap == "" && f.DocumentRelease != "" {
		covered, err := fleetReleaseContains(q.ctx(), q.app, c.row.ProjectID, f.MergeSHA, f.InstalledSHA)
		switch {
		case err != nil:
			f.InstallationGap = "site_release_coverage_unavailable"
		case !covered:
			f.InstallationGap = "site_release_missing_merge"
		}
	}
	f.finish(c, at)
	c.row.ObservedAt = at
	c.row.Facts = jsonBytes(f)
	var stored db.ExternalCheckCapture
	err := q.app.store.Write(q.ctx(), q, nil, func(q *Request) error {
		if err := q.db().ExternalCheckCaptureInsert(q.ctx(), c.row); err != nil {
			return err
		}
		row, err := q.db().ExternalCheckCaptureSample(q.ctx(), c.sampleKey(c.row.Finished))
		if err == nil && (!c.sameBinding(row) || deref(row.ContentHash) != deref(c.row.ContentHash)) {
			return fail(409, "Capture observation already has a different binding")
		}
		stored = row
		return err
	})
	if err == nil {
		c.retained = &stored
	}
	return err
}

func (c *externalCapture) receipt() *contract.BrowserCaptureReceipt {
	if c.retained == nil || !c.retained.Finished {
		return nil
	}
	row := c.retained
	var f externalCaptureFacts
	if json.Unmarshal(row.Facts, &f) != nil {
		return nil
	}
	out := &contract.BrowserCaptureReceipt{
		Id: row.ID, Sha256: deref(row.ContentHash), ObservedAt: row.ObservedAt.UTC().Format(time.RFC3339Nano),
		MergeSha: strPtr(f.MergeSHA), InstalledSha: strPtr(f.InstalledSHA), InstalledVersion: strPtr(f.InstalledVersion),
		InstallationGap: strPtr(f.InstallationGap), ExecutorGap: strPtr(f.ExecutorGap),
		ExecutorVersion: strPtr(f.ExecutorVersion), ExecutorPlatform: strPtr(f.ExecutorPlatform),
		Chromium: strPtr(f.Chromium), ChromiumPlatform: strPtr(f.ChromiumPlatform),
	}
	if f.CapturedAt != nil {
		out.CapturedAt = ptr(f.CapturedAt.Format(time.RFC3339Nano))
	}
	return out
}

func (f *externalCaptureFacts) finish(c *externalCapture, at time.Time) {
	if !c.row.Finished {
		return
	}
	var before externalCaptureFacts
	hasStart := !c.start.ObservedAt.IsZero() && json.Unmarshal(c.start.Facts, &before) == nil
	captured := time.UnixMilli(valueOr(c.request.CapturedAt)).UTC()
	timeKnown := hasStart && !captured.Before(c.start.ObservedAt.Truncate(time.Millisecond)) && !captured.After(at)
	delivered, deliveryTimeErr := time.Parse(time.RFC3339Nano, f.DeliveryAt)
	if timeKnown {
		f.CapturedAt = &captured
	}
	switch {
	case !hasStart:
		f.InstallationGap = "capture_start_unavailable"
	case !timeKnown:
		f.InstallationGap = "capture_time_unverified"
	case before.InstallationGap != "":
		f.InstallationGap = before.InstallationGap
	case f.InstallationGap != "":
	case deliveryTimeErr != nil || captured.Before(delivered):
		f.InstallationGap = "capture_precedes_delivery"
	case before.CheckKey != f.CheckKey || before.InstalledSHA != f.InstalledSHA ||
		before.InstalledVersion != f.InstalledVersion || before.DeliveryAt != f.DeliveryAt ||
		before.DocumentRelease != f.DocumentRelease || !valueOr(before.CoordinatorStart).Equal(valueOr(f.CoordinatorStart)) ||
		!bytes.Equal(jsonBytes(before.GitLab), jsonBytes(f.GitLab)):
		f.InstallationGap = "installation_changed_during_capture"
	case f.DocumentRelease == "" || f.DocumentRelease != deref(c.request.DocumentRelease):
		f.InstallationGap = "document_release_unverified"
	}
	switch {
	case f.ExecutorPlatform == "":
		f.ExecutorGap = "executor_platform_unavailable"
	case f.ExecutorPlatform != "linux":
		f.ExecutorGap = "executor_not_native_linux"
	case f.ExecutorVersion == "" || !hasStart || before.ExecutorVersion != f.ExecutorVersion || before.ExecutorPlatform != f.ExecutorPlatform:
		f.ExecutorGap = "executor_version_unverified"
	case f.Chromium == "" || f.ChromiumPlatform != "linux":
		f.ExecutorGap = "linux_chromium_unverified"
	default:
		f.LinuxExecutor = true
	}
}

// captureReadback is the saved receipt of one protected original, as artifact_get reads it back.
type captureReadback struct {
	State        string               `json:"state"` // recorded or unknown
	Reason       string               `json:"reason,omitempty"`
	Scope        string               `json:"scope,omitempty"`
	ProjectID    string               `json:"projectId,omitempty"`
	TaskID       string               `json:"taskId,omitempty"`
	ExecutionID  string               `json:"executionId,omitempty"`
	TargetID     string               `json:"targetId,omitempty"`
	CaptureID    string               `json:"captureId,omitempty"`
	CaptureKey   string               `json:"captureKey,omitempty"`
	Sha256       string               `json:"sha256,omitempty"`
	StartedAt    string               `json:"startedAt,omitempty"`
	ObservedAt   string               `json:"observedAt,omitempty"`
	CapturedAt   string               `json:"capturedAt,omitempty"`
	Installation *captureInstallation `json:"installation,omitempty"`
	Executor     *captureExecutor     `json:"executor,omitempty"`
	Browser      *captureBrowser      `json:"browser,omitempty"`
}

type captureInstallation struct {
	State   string `json:"state"` // verified or unknown
	Reason  string `json:"reason,omitempty"`
	Version string `json:"version,omitempty"`
	Sha     string `json:"sha,omitempty"`
}

type captureExecutor struct {
	State    string `json:"state"` // verified (native Linux) or unknown
	Reason   string `json:"reason,omitempty"`
	Platform string `json:"platform,omitempty"`
	Version  string `json:"version,omitempty"`
}

type captureBrowser struct {
	Product  string `json:"product,omitempty"`
	Platform string `json:"platform,omitempty"`
}

// readCaptureReceipt only reads. The caller has authorized the original x for this reader.
func readCaptureReceipt(q *Request, x *Artifact) (*captureReadback, error) {
	unknown := func(reason string) (*captureReadback, error) {
		return &captureReadback{State: "unknown", Reason: reason}, nil
	}
	rows, err := q.db().ExternalCheckCaptureForOriginal(q.ctx(), db.ExternalCheckCaptureForOriginalParams{
		ArtifactID: x.ID, ProjectID: x.ProjectID, TaskID: x.TaskID,
	})
	switch {
	case err != nil:
		return nil, err
	case len(rows) == 0:
		return unknown("observation_unavailable")
	case len(rows) > 1:
		return unknown("observation_ambiguous")
	}
	row := rows[0]
	var f externalCaptureFacts
	if json.Unmarshal(row.Facts, &f) != nil {
		return unknown("observation_unreadable")
	}
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
	out := &captureReadback{
		State: "recorded", Scope: x.Scope, ProjectID: row.ProjectID, TaskID: row.TaskID, ExecutionID: row.ExecutionID,
		TargetID: row.TargetID, CaptureID: row.ID, CaptureKey: frameHash([]string{row.ExecutionID, row.ID}),
		Sha256: deref(row.ContentHash), ObservedAt: stamp(row.ObservedAt),
		Installation: &captureInstallation{State: "unknown", Reason: f.InstallationGap},
		Executor:     &captureExecutor{State: "unknown", Reason: f.ExecutorGap, Platform: f.ExecutorPlatform, Version: f.ExecutorVersion},
		Browser:      &captureBrowser{Product: f.Chromium, Platform: f.ChromiumPlatform},
	}
	start, err := q.db().ExternalCheckCaptureSample(q.ctx(), db.ExternalCheckCaptureSampleParams{ExecutionID: row.ExecutionID, ID: row.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	bound := &externalCapture{row: db.ExternalCheckCaptureInsertParams{ProjectID: row.ProjectID, TaskID: row.TaskID,
		TargetID: row.TargetID, GrantGeneration: row.GrantGeneration, HostID: row.HostID}}
	if err == nil && bound.sameBinding(start) {
		out.StartedAt = stamp(start.ObservedAt)
	}
	if f.CapturedAt != nil {
		out.CapturedAt = stamp(*f.CapturedAt)
	}
	// A version beside a gap was never verified for the captured document.
	switch i := out.Installation; {
	case i.Reason != "":
	case f.InstalledVersion == "" || !validCommitSHA(f.InstalledSHA):
		i.Reason = "installed_revision_unavailable"
	default:
		i.State, i.Version, i.Sha = "verified", f.InstalledVersion, f.InstalledSHA
	}
	switch e := out.Executor; {
	case e.Reason == "executor_version_unverified":
		e.Version = ""
	case e.Reason == "" && f.LinuxExecutor:
		e.State = "verified"
	case e.Reason == "":
		e.Reason = "executor_unverified"
	}
	return out, nil
}
