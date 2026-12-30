package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
	"fleet/phaseadmission"

	"github.com/jackc/pgx/v5"
)

var captureRequestKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,79}$`)

type designCaptureInstallation struct {
	Host         string                         `json:"host"`
	BaseArtifact string                         `json:"baseArtifact,omitempty"`
	BaseBundle   *designCaptureBaseBundle       `json:"baseBundle,omitempty"`
	Producer     contract.DesignCaptureProducer `json:"producer"`
	Runtime      contract.DesignCaptureRuntime  `json:"runtime"`
	LaunchSHA256 string                         `json:"launchSha256"`
}

// designCaptureBaseBundle is the depth-one source bundle the signed release carries at the producer commit. host-capture-admin.py
// names it; the coordinator retains it as the base artifact on first use, so no
// release needs a hand-made artifact.
type designCaptureBaseBundle struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

const designCaptureBaseLimit = 60 << 20
const designCapturePermitWindow = 15 * time.Minute
const designCaptureAdmissionBytes = 2 << 30 // deploy/design-verifier/fleet-design-host-capture.service

type designCapturePayload struct {
	Command         string                        `json:"command"`
	PermitExpiresAt int64                         `json:"permitExpiresAt"`
	TimeoutMs       int                           `json:"timeout_ms"`
	Inputs          []contract.InputArtifact      `json:"inputs"`
	DesignCapture   contract.DesignCaptureCommand `json:"designCapture"`
	HeavyAdmission  bool                          `json:"heavyAdmission,omitempty"`
	HeavyTicket     *contract.HeavyCommandTicket  `json:"heavyCaptureTicket,omitempty"`
}

func designCaptureJobID(execution string) string {
	b := sha256.Sum256([]byte("fleet:design-capture:v1:" + execution))
	b[6] = b[6]&15 | 0x50
	b[8] = b[8]&63 | 0x80
	id := hex.EncodeToString(b[:16])
	return id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
}

// designCaptureInstallationFile is written by deploy/design-verifier/host-capture-admin.py. It is read on every use, so a
// new pin applies without restarting the coordinator. A present file replaces the environment value; an unreadable
// present file is unconfigured, never a fallback to a stale pin.
const designCaptureInstallationFile = "/etc/fleet-design-capture/capture-installation.json"

func designCaptureInstallationJSON() (string, error) {
	path := os.Getenv("FLEET_DESIGN_CAPTURE_INSTALLATION_FILE")
	if path == "" {
		path = designCaptureInstallationFile
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return os.Getenv("FLEET_DESIGN_CAPTURE_INSTALLATION"), nil
	}
	return string(raw), err
}

func loadDesignCaptureInstallation() (designCaptureInstallation, error) {
	var cfg designCaptureInstallation
	raw, err := designCaptureInstallationJSON()
	if err != nil {
		return cfg, fail(503, "An approved PDS18 designer renderer is unconfigured")
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&cfg) != nil || d.Decode(new(json.RawMessage)) != io.EOF || cfg.Host != contract.DesignCaptureHost ||
		(cfg.BaseArtifact == "") == (cfg.BaseBundle == nil) || (cfg.BaseBundle != nil && (!filepath.IsAbs(cfg.BaseBundle.Path) || !validDesignHash(cfg.BaseBundle.SHA256))) ||
		!cfg.Producer.Valid() || !cfg.Runtime.Valid() || !validDesignHash(cfg.LaunchSHA256) {
		return cfg, fail(503, "An approved PDS18 designer renderer is unconfigured")
	}
	return cfg, nil
}

func captureArtifactMatches(x *Artifact, execution, name string, limit int64) bool {
	return x != nil && x.State == "stored" && x.Scope == "prod" && x.Role == "original" &&
		deref(x.ProjectID) == "fleet" && (execution == "" || deref(x.ExecutionID) == execution) &&
		(name == "" || x.Name == name) && x.Size > 0 && x.Size <= limit && validDesignHash(x.ContentHash)
}

func loadCaptureArtifact(q *Request, id, owner, name string, limit int64) (*Artifact, error) {
	x, err := q.db().ArtByID(q.ctx(), id)
	if err != nil {
		return nil, fail(409, "Capture artifact is missing or outside its required execution")
	}
	a := artifactOf(x)
	if x.DeletedAt != nil || !captureArtifactMatches(&a, owner, name, limit) {
		return nil, fail(409, "Capture artifact is missing, changed, or outside its required execution")
	}
	return &a, nil
}

// designCaptureBase resolves the installation's base artifact. A named artifact is loaded as before. A base bundle is
// found by its digest among the retained Fleet originals; when none exists and retain is set, the bundle file is read,
// checked against the pinned digest and retained. Without retain (a poll) a missing artifact is an unresolved base.
func designCaptureBase(q *Request, cfg designCaptureInstallation, retain bool) (*Artifact, error) {
	if cfg.BaseBundle == nil {
		return loadCaptureArtifact(q, cfg.BaseArtifact, "", "", designCaptureBaseLimit)
	}
	name := "source-base-v" + cfg.Producer.Version + ".bundle"
	id, err := q.db().ArtDesignCaptureBase(q.ctx(), db.ArtDesignCaptureBaseParams{ContentHash: cfg.BaseBundle.SHA256, Name: name})
	if err == nil {
		return loadCaptureArtifact(q, id, "", "", designCaptureBaseLimit)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if !retain {
		return nil, fail(503, "The approved base bundle is not retained yet")
	}
	f, err := os.Open(cfg.BaseBundle.Path)
	if err != nil {
		return nil, fail(503, "The approved base bundle is unreadable")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, designCaptureBaseLimit+1))
	if err != nil || len(data) == 0 || len(data) > designCaptureBaseLimit || sha256hex(data) != cfg.BaseBundle.SHA256 {
		return nil, fail(503, "The approved base bundle differs from its pin")
	}
	project := "fleet"
	target, hash, err := writeObject(withTx(q), q.app, &project, "prod", data, "application/octet-stream")
	if err != nil {
		return nil, err
	}
	id = newID()
	d := q.db()
	if err := d.ArtInsertStored(q.ctx(), db.ArtInsertStoredParams{ID: id, ProjectID: &project, Scope: "prod", ContentHash: hash,
		Size: int64(len(data)), MediaType: "application/octet-stream", Name: name, Summary: outputSummary(name, data)}); err != nil {
		return nil, err
	}
	if err := artifactCopyInsertVerified(q.ctx(), d, id, target.ID, &project); err != nil {
		return nil, err
	}
	return loadCaptureArtifact(q, id, "", "", designCaptureBaseLimit)
}

func designCaptureCaller(q *Request) (contract.DesignCaptureScope, error) {
	var scope contract.DesignCaptureScope
	id, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok || id == "" || q.host == nil {
		return scope, fail(403, "Capture requires an authenticated Fleet designer turn")
	}
	return designCaptureAuthority(q, id, q.hostID())
}

func lockCaptureExecution(q *Request, id string) error {
	if err := lockExecutionTask(q, id); err != nil {
		return err
	}
	return q.db().DispExecLock(q.ctx(), id)
}

// Authenticated host callers resolve the originating director against the
// same live grants as native MCP. MCP already carries its authenticated person.
func designCaptureAuthority(q *Request, id, expectedHost string) (contract.DesignCaptureScope, error) {
	var scope contract.DesignCaptureScope
	if err := lockCaptureExecution(q, id); err != nil {
		return scope, err
	}
	e, err := getExecution(q, id)
	if err != nil {
		return scope, err
	}
	link, err := q.db().TaskExecutionLink(q.ctx(), id)
	if err != nil {
		return scope, err
	}
	profile, _ := profileOf(e.AgentConfig)
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil {
		return scope, err
	}
	if s == nil || s.Role != "designer" || s.ProjectID != "fleet" || (expectedHost != "" && deref(e.HostID) != expectedHost) ||
		!fleetDesigner(deref(link.ProjectID), profile.ID) || e.State != "running" || e.unconfirmed() ||
		isTrue(e.StopRequested) || isTrue(e.TaskStopRequested) || deref(link.TaskID) == "" {
		return scope, fail(403, "Capture requires the active Fleet Design execution")
	}
	// Match execution_stop's task/row locks and project membership revocation's
	// definition lock. Parent and child precede the membership read or grant.
	if err := lockCaptureExecution(q, designCaptureJobID(id)); err != nil {
		return scope, err
	}
	if _, err := q.db().DefProjectAccessShare(q.ctx(), "fleet"); err != nil {
		return scope, err
	}
	project, err := projectContext(q, "fleet")
	if err != nil {
		return scope, err
	}
	if presetSettingsOf(withResolvedRoles(q, project.object("settings"))).Roles["designer"] != designProfileID {
		return scope, fail(403, "The official Fleet designer role is unavailable")
	}
	if q.person == nil {
		origin, err := hostRecordByID(q, deref(e.HostID))
		if err != nil {
			return scope, err
		}
		if origin == nil || origin.removed() {
			return scope, fail(403, "The originating designer host is unavailable")
		}
		sub := *q
		sub.host = &authHost{HostID: origin.ID, Holder: deref(origin.Holder)}
		person, err := hostAgentPerson(&sub, firstString(e.DirectedBy, s.DirectedBy, sub.host.Holder), e.TakenFrom, e.EffectiveAccount)
		if err != nil {
			return scope, err
		}
		// Mirror the native MCP proof followed by its live database refresh.
		// Keep the outer host poll unscoped for its other commands.
		person, err = resolveAccessShareTx(q.ctx(), q.tx, person.Email)
		if err != nil {
			return scope, err
		}
		sub.person = person
		q = &sub
	}
	task := deref(link.TaskID)
	if err := activeDesignTask(q, task, "fleet"); err != nil {
		return scope, err
	}
	es, err := agentExecutions(q, e.SessionID)
	if err != nil {
		return scope, err
	}
	if len(es) == 0 || es[len(es)-1].ID != id {
		return scope, fail(409, "The designer execution has been superseded")
	}
	return contract.DesignCaptureScope{Project: "fleet", Task: task, Session: e.SessionID, Execution: id}, nil
}

// This pilot can return captures only to an origin running the signed native
// Linux staging implementation. Read the authenticated poll, not host setup.
func requireDesignCaptureOrigin(q *Request, host, execution string) error {
	observed, err := unscoped(q, func() (db.HostObservationOfRow, error) {
		return q.db().HostObservationOf(q.ctx(), host)
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var payload hostObservationPayload
	if err != nil || observed.LastSeenAt == nil || nowMs()-observed.LastSeenAt.UnixMilli() >= hostStaleMs ||
		json.Unmarshal(observed.Payload, &payload) != nil || deref(payload.Platform) != string(contract.PlatformLinux) ||
		deref(payload.Version) == "" || !contract.HasCapability(payload.Capabilities, contract.DesignCaptureStageCapability(execution)) {
		return fail(403, "The designer origin needs the current signed Linux capture staging capability")
	}
	return nil
}

func captureCommandPayload(c agentCommand) (designCapturePayload, bool) {
	var p designCapturePayload
	ok := c.Kind == "script" && c.HostID == contract.DesignCaptureHost && c.ProjectID == "fleet" &&
		json.Unmarshal(c.Payload, &p) == nil && p.Command == contract.DesignCaptureScript &&
		p.DesignCapture.Request.Valid() && p.DesignCapture.Request.Job == c.ExecutionID && c.ID == c.ExecutionID &&
		p.DesignCapture.Producer.Valid() && p.DesignCapture.Producer.Commit == p.DesignCapture.Request.Base &&
		p.DesignCapture.InstallationDigest() != ""
	return p, ok
}

func designCapture(q *Request, r *contract.DesignCaptureRequest) (contract.DesignCaptureReply, error) {
	var out contract.DesignCaptureReply
	scope, err := designCaptureCaller(q)
	if err != nil {
		return out, err
	}
	if r.Action != contract.DesignCaptureActionStart && (r.OverlayArtifactId != nil || r.FixtureArtifactId != nil) {
		return out, fail(400, "Only capture start takes input artifact IDs")
	}
	if !captureRequestKey.MatchString(r.RequestId) {
		return out, fail(400, "Expected a stable capture requestId")
	}
	job := designCaptureJobID(scope.Execution)
	out.JobId = job
	c, err := commandGet(q, job)
	if errors.Is(err, errNotFound) && r.Action == contract.DesignCaptureActionStatus {
		if err := requireDesignCaptureOrigin(q, q.hostID(), scope.Execution); err != nil {
			return out, err
		}
		cfg, err := loadDesignCaptureInstallation()
		if err != nil {
			return out, err
		}
		out.State = "configured"
		out.Result = map[string]json.RawMessage{"base": jsonBytes(cfg.Producer.Commit), "producer": jsonBytes(cfg.Producer)}
		return out, nil
	}
	if errors.Is(err, errNotFound) && string(r.Action) == "start" {
		return startDesignCapture(q, scope, r, out)
	}
	if err != nil {
		if errors.Is(err, errNotFound) {
			return out, fail(404, "No capture for this designer execution")
		}
		return out, err
	}
	p, ok := captureCommandPayload(c)
	if !ok || p.DesignCapture.Request.DesignCaptureScope != scope || p.DesignCapture.RequestID != r.RequestId || p.DesignCapture.OriginHost != q.hostID() {
		return out, fail(409, "Capture request identity differs")
	}
	if string(r.Action) == "start" && (len(p.Inputs) != 3 || p.Inputs[1].ArtifactId != deref(r.OverlayArtifactId) ||
		p.Inputs[2].ArtifactId != deref(r.FixtureArtifactId)) {
		return out, fail(409, "Capture request already has different immutable inputs")
	}
	row, err := q.db().ExecutionByID(q.ctx(), job)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, errNotFound
	}
	if err != nil {
		return out, err
	}
	e, err := executionAs[agentExecution](row)
	if err != nil {
		return out, err
	}
	out.State = e.State
	if e.State == "preparing" && !isTrue(e.StopRequested) && capturePermitExpired(p, time.Now()) {
		if err := stopDesignerCapture(q, scope.Execution, "design-capture-permit-expired"); err != nil {
			return out, err
		}
		out.State = "cancelled"
		return out, nil
	}
	if string(r.Action) == "cancel" {
		if !isTrue(e.StopRequested) && e.terminal() {
			e.StopRequested = ptr(true)
			if err := executionPut(q, &e); err != nil {
				return out, err
			}
			out.State = "cancelled"
		} else if !isTrue(e.StopRequested) {
			if _, err := requestExecutionStopWithPolicy(q, job, false, "designer-capture-cancelled"); err != nil {
				return out, err
			}
			out.State = "stopping"
		}
		return out, nil
	}
	if isTrue(e.StopRequested) {
		out.State = "cancelled"
		return out, nil
	}
	if e.unconfirmed() {
		out.State = "unconfirmed"
		return out, nil
	}
	if e.State == "failed" {
		if phase, ok := contract.DesignCaptureFailureFromProblem(deref(row.Problem)); ok {
			out.Result = map[string]json.RawMessage{"failurePhase": jsonBytes(phase)}
			if text := contract.DesignCaptureDiagnosticFromProblem(deref(row.Problem)); text != "" {
				out.Result["failureDiagnostic"] = jsonBytes(text)
			}
		}
		return out, nil
	}
	if string(r.Action) == "stage" && e.State == "succeeded" && c.Status == "completed" {
		return captureResult(q, p, out)
	}
	return out, nil
}

func startDesignCapture(q *Request, scope contract.DesignCaptureScope, r *contract.DesignCaptureRequest, out contract.DesignCaptureReply) (contract.DesignCaptureReply, error) {
	if err := requireDesignCaptureOrigin(q, q.hostID(), scope.Execution); err != nil {
		return out, err
	}
	cfg, err := loadDesignCaptureInstallation()
	if err != nil {
		return out, err
	}
	ok, err := knownHost(q, cfg.Host)
	if err != nil {
		return out, err
	}
	if !ok {
		return out, fail(503, "The approved capture host is unregistered")
	}
	base, err := designCaptureBase(q, cfg, true)
	if err != nil {
		return out, err
	}
	overlay, err := loadCaptureArtifact(q, deref(r.OverlayArtifactId), scope.Execution, "", 3<<20)
	if err != nil {
		return out, err
	}
	fixture, err := loadCaptureArtifact(q, deref(r.FixtureArtifactId), scope.Execution, "", 256<<10)
	if err != nil {
		return out, err
	}
	job := out.JobId
	nonce := sha256.Sum256([]byte("fleet:design-capture-nonce:v1:" + job + ":" + r.RequestId))
	request := contract.DesignCaptureJobRequest{DesignCaptureScope: scope, Version: 1, Job: job,
		Nonce: hex.EncodeToString(nonce[:]), Base: cfg.Producer.Commit, BaseSHA256: base.ContentHash,
		OverlaySHA256: overlay.ContentHash, FixtureSHA256: fixture.ContentHash}
	if !request.Valid() {
		return out, fail(409, "Invalid capture job identity")
	}
	expires := time.Now().Add(designCapturePermitWindow).Unix()
	launch := contract.DesignCaptureCommand{RequestID: r.RequestId, OriginHost: q.hostID(), Request: request, Producer: cfg.Producer, Runtime: cfg.Runtime, LaunchSHA256: cfg.LaunchSHA256}
	if _, err := capturePermit(launch, expires); err != nil {
		return out, err
	}
	p := designCapturePayload{Command: contract.DesignCaptureScript, TimeoutMs: contract.DesignCaptureTimeoutMS, PermitExpiresAt: expires,
		Inputs:        []contract.InputArtifact{{ArtifactId: base.ID, Path: "base.bundle"}, {ArtifactId: overlay.ID, Path: "overlay.json"}, {ArtifactId: fixture.ID, Path: "fixture.json"}},
		DesignCapture: launch}
	traceparent, err := q.db().TaskTraceOf(q.ctx(), scope.Execution)
	if err != nil {
		return out, err
	}
	record := struct {
		ID                string   `json:"id"`
		ExecutionID       string   `json:"executionId"`
		HostID            string   `json:"hostId"`
		State             string   `json:"state"`
		CreatedAt         int64    `json:"createdAt"`
		Actor             string   `json:"actor"`
		ProjectID         string   `json:"projectId"`
		ParentExecutionID string   `json:"parentExecutionId"`
		Traceparent       string   `json:"traceparent,omitempty"`
		DirectedBy        string   `json:"directedBy"`
		RequiredArtifacts []string `json:"requiredArtifacts"`
	}{ID: job, ExecutionID: job, HostID: cfg.Host, State: "preparing", CreatedAt: nowMs(),
		Actor: "program-worker", ProjectID: scope.Project, ParentExecutionID: scope.Execution,
		Traceparent: traceparent,
		DirectedBy:  q.person.Email, RequiredArtifacts: []string{"receipt.json", "capture.tar"}}
	if err := executionStart(q, goesOnWith(scope.Execution, fleetHostJob), &record); err != nil {
		return out, err
	}
	out.State = "preparing"
	return out, commandPut(q, &agentCommand{ID: job, ExecutionID: job, HostID: cfg.Host, ProjectID: scope.Project,
		Kind: "script", Payload: jsonBytes(p), Status: "pending", HandedOut: ptr(false)})
}

// The authenticated close event is authoritative for the fixed child. Keep
// one Problem per capture job so replay and later cleanup cannot replace it.
func recordDesignCaptureBrokerFailure(q *Request, job string, failure contract.DesignCaptureBrokerFailure) error {
	c, err := commandGet(q, job)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	p, ok := captureCommandPayload(c)
	if !ok {
		return nil
	}
	const source = "design-capture-broker"
	cause := source + ":" + job
	if _, err := q.db().ProblemLatestSeqForCause(q.ctx(), cause); !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	scope := p.DesignCapture.Request.DesignCaptureScope
	trace, _, _ := obs.ParseTraceparent(deref(c.Traceparent))
	return problemRaise(q, source, Problem{
		Cause: cause, ProjectID: scope.Project, Text: failure.Text(),
		Data: struct {
			contract.DesignCaptureBrokerFailure
			ExecutionID        string `json:"executionId"`
			CaptureExecutionID string `json:"captureExecutionId"`
			TaskID             string `json:"taskId"`
			SessionID          string `json:"sessionId"`
			TraceID            string `json:"traceId,omitempty"`
		}{failure, scope.Execution, job, scope.Task, scope.Session, trace},
	})
}

func captureResult(q *Request, p designCapturePayload, out contract.DesignCaptureReply) (contract.DesignCaptureReply, error) {
	rows, err := artifactsOf(q, out.JobId)
	if err != nil {
		return out, err
	}
	names := map[string]string{}
	for _, row := range rows {
		if row.Path != "capture.tar" && row.Path != "receipt.json" {
			continue
		}
		if names[row.Path] != "" {
			return out, fail(409, "Capture has conflicting stored outputs")
		}
		names[row.Path] = row.ID
	}
	a, err := loadCaptureArtifact(q, names["capture.tar"], out.JobId, "capture.tar", 100<<20)
	if err != nil {
		return out, err
	}
	r, err := loadCaptureArtifact(q, names["receipt.json"], out.JobId, "receipt.json", 8192)
	if err != nil {
		return out, err
	}
	b := p.DesignCapture
	result := contract.DesignCaptureReturn{CaptureArtifact: a.ID, ReceiptArtifact: r.ID, Job: contract.DesignCaptureStoredJob{
		Request: b.Request, RequestSHA256: b.Request.Digest(), ReceiptSHA256: r.ContentHash, Producer: b.Producer, Runtime: b.Runtime,
		Capture: contract.DesignCaptureArchive{Name: a.Name, Bytes: a.Size, SHA256: a.ContentHash}}}
	err = json.Unmarshal(jsonBytes(result), &out.Result)
	return out, err
}

func stopDesignerCapture(q *Request, execution, reason string) error {
	c, err := commandGet(q, designCaptureJobID(execution))
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	p, ok := captureCommandPayload(c)
	if !ok || p.DesignCapture.Request.Execution != execution {
		return nil
	}
	e, err := getExecution(q, c.ExecutionID)
	if err != nil || e.terminal() || isTrue(e.StopRequested) {
		return err
	}
	_, err = requestExecutionStopWithPolicy(q, c.ExecutionID, false, reason)
	return err
}

func init() { op("design_capture", designCapture) }

func capturePermitExpired(p designCapturePayload, now time.Time) bool {
	return (!p.HeavyAdmission || p.HeavyTicket != nil) && p.PermitExpiresAt <= now.Unix()
}

func prepareCaptureAdmission(q *Request, cmd *agentCommand, capture *designCapturePayload, caps []string) (bool, error) {
	job := capture.DesignCapture
	host := cmd.HostID
	group, err := q.db().HeavyCommandGroupForHost(q.ctx(), host)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	now := time.Now()
	active, wait, stopped := false, false, false
	if group != "" {
		err = changeHeavyCommandGroup(q, group, func(tx *Request, queue *phaseadmission.Queue) error {
			active = queue.Enabled
			if !active {
				return nil
			}
			wait = true
			if !contract.HasCapability(caps, contract.DesignCaptureAdmissionCapability) {
				return nil
			}
			key := phaseadmission.Key{ID: job.Request.Job, Generation: 1}
			request := phaseadmission.Request{Key: key, Execution: job.Request.Execution, OriginHost: job.OriginHost,
				Continuation: job.Request.Digest(), Capture: true,
				Hosts: map[string]phaseadmission.Demand{host: {Bytes: designCaptureAdmissionBytes}}}
			if err := queue.Submit(request, now); err != nil {
				return err
			}
			if err := reconcileHeavyCommandOwners(tx, queue, now); err != nil {
				return err
			}
			queue.Next(now)
			entry, _ := queue.Command(key, request.Execution, request.OriginHost)
			stopped = entry.Stop || entry.State == phaseadmission.Settled
			changed := !capture.HeavyAdmission
			if changed {
				capture.HeavyAdmission = true
				capture.PermitExpiresAt = 0
			}
			if entry.State == phaseadmission.Granted && !stopped {
				wait = false
				granted := contract.HeavyCommandTicket{RequestId: key.ID, Generation: int64(key.Generation), Round: int64(entry.Round)}
				if capture.HeavyTicket == nil {
					capture.HeavyTicket = &granted
					capture.PermitExpiresAt = now.Add(designCapturePermitWindow).Unix()
					changed = true
				} else if *capture.HeavyTicket != granted {
					stopped = true
				}
			}
			if changed {
				cmd.Payload = jsonBytes(capture)
				return commandPut(tx, cmd)
			}
			return nil
		})
		if err != nil && !errors.Is(err, phaseadmission.ErrDisabled) {
			return false, err
		}
	}
	if !active && job.OriginHost != host {
		active, err = heavyCommandEnabledOnHost(q, job.OriginHost)
		if err != nil {
			return false, err
		}
		stopped = active
	}
	if stopped || !active && capture.HeavyAdmission {
		return false, stopDesignerCapture(q, job.Request.Execution, "design-capture-heavy-admission-unavailable")
	}
	return !wait, nil
}

// Only the host poll delivers the permit to the executor for broker admission.
// The stored command, executor journal and designer-facing replies omit it.
func capturePermit(job contract.DesignCaptureCommand, expires int64) (contract.DesignCapturePermit, error) {
	var empty contract.DesignCapturePermit
	path := os.Getenv("FLEET_DESIGN_CAPTURE_SIGNING_KEY_FILE")
	fd, err := os.Open(path)
	if err != nil {
		return empty, fail(503, "The PDS18 capture authorization signer is unavailable")
	}
	defer fd.Close()
	info, err := fd.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return empty, fail(503, "The PDS18 capture authorization signer is unavailable")
	}
	raw, err := io.ReadAll(io.LimitReader(fd, 128))
	seed, decode := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || decode != nil || len(seed) != ed25519.SeedSize {
		return empty, fail(503, "The PDS18 capture authorization signer is unavailable")
	}
	installation := job.InstallationDigest()
	if installation == "" {
		return empty, fail(503, "The PDS18 capture installation is invalid")
	}
	signature := ed25519.Sign(ed25519.NewKeyFromSeed(seed), job.Request.PermitMessage(expires, installation))
	return contract.DesignCapturePermit{ExpiresAt: expires, InstallationSHA256: installation, Signature: hex.EncodeToString(signature)}, nil
}

func withCapturePermit(cmd *contract.Command, permit contract.DesignCapturePermit, ticket *contract.HeavyCommandTicket) *contract.Command {
	out, script, payload := *cmd, *cmd.Script, *cmd.Script.Payload
	payload.Rest = maps.Clone(payload.Rest)
	if payload.Rest == nil {
		payload.Rest = make(map[string]json.RawMessage)
	}
	payload.Rest["designCapturePermit"] = jsonBytes(permit)
	if ticket != nil {
		payload.Rest["heavyCaptureTicket"] = jsonBytes(ticket)
	}
	script.Payload, out.Script = &payload, &script
	out.Raw = nil // Serialize the updated script instead of the cached original JSON.
	return &out
}
