package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Owner-installed, independent of the editable project settings. Changing either the approval
// or the credential bytes changes the evidence generation. The seed stays in the private store.
type siteAccessGrant struct {
	Target       contract.AgentSiteTarget `json:"target"`
	Profiles     map[string]string        `json:"profiles"`
	Seed         string                   `json:"generation"`
	ExpiresAt    *int64                   `json:"expiresAt,omitempty"`
	SiteReadOnly bool                     `json:"siteReadOnly,omitempty"`
	AccessFile   string                   `json:"accessFile,omitempty"`
	Headers      map[string]string        `json:"headers,omitempty"`
}

type siteGrantStatus struct {
	generation string
	expiresAt  *int64
	production *contract.BrowserProductionAccess
	reason     string
}

func readSiteAccessGrant(root, projectID string, target contract.AgentSiteTarget, roles rawObject, now int64) siteGrantStatus {
	var out siteGrantStatus
	out.reason = "grant_missing"
	if root == "" || !idPattern.MatchString(projectID) || !idPattern.MatchString(target.Id) {
		return out
	}
	dir := filepath.Join(root, "project-browser")
	if !filepath.IsAbs(dir) {
		out.reason = "grant_invalid"
		return out
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return out
	}
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		out.reason = "grant_invalid"
		return out
	}
	raw, err := readPrivateBrowserFile(siteGrantPath(root, projectID, target.Id))
	if errors.Is(err, os.ErrNotExist) {
		return out
	}
	out.reason = "grant_invalid"
	var grant siteAccessGrant
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err != nil || d.Decode(&grant) != nil || !json.Valid(raw) || !validBrowserCredential(grant.Seed) || len(grant.Seed) < 32 {
		return out
	}
	if !siteGrantMatches(grant, target, roles) {
		out.reason = "grant_does_not_match"
		return out
	}
	out.expiresAt = grant.ExpiresAt
	if out.expiresAt != nil && *out.expiresAt <= now {
		out.reason = "credential_expired"
		return out
	}
	var credential []byte
	if target.AuthKind != contract.AgentSiteAuthKindNone {
		out.reason = "credential_unavailable"
		if !filepath.IsLocal(grant.AccessFile) || strings.ContainsAny(grant.AccessFile, `/\`) || grant.AccessFile == "." {
			return out
		}
		if credential, err = readPrivateBrowserFile(filepath.Join(dir, grant.AccessFile)); err != nil {
			return out
		}
	} else if grant.AccessFile != "" {
		return out
	}
	return siteGrantReady(target, grant.Headers, string(raw), credential, grant.ExpiresAt)
}

// siteGrantReady: the grant in force with its credential, or grant_invalid when they do not fit the target. grant is the
// approval as stored.
func siteGrantReady(target contract.AgentSiteTarget, headers map[string]string, grant string, credential []byte, expiresAt *int64) siteGrantStatus {
	out := siteGrantStatus{reason: "grant_invalid", expiresAt: expiresAt}
	binding := contract.BrowserBindingProduction{Origin: target.Origin, Headers: headers,
		ReadinessProbe: contract.BrowserProductionProbe{Path: target.Probe.Path, Method: string(target.Probe.Method),
			Status: &target.Probe.ExpectedStatus, IdentityField: target.Probe.IdentityField, ExpectedIdentity: target.ExpectedIdentity}}
	production, err := binding.ResolveSite(string(credential))
	if err != nil || !siteProviderMatches(target.AuthKind, production) || len(jsonBytes(production)) >= contract.BrowserAccessBytes {
		return out
	}
	// Hash only in trusted code. The private random generation prevents guessing a low-entropy header
	// from the digest even if a host observation is exported.
	target = siteCredentialTarget(target)
	target.Roles = slices.Clone(target.Roles)
	slices.Sort(target.Roles)
	out.generation = sha256Text(grant + "\x00" + string(credential) + "\x00" + canonical(target))
	out.production, out.reason = production, ""
	return out
}

func siteGrantPath(root, projectID, targetID string) string {
	return filepath.Join(root, "project-browser", projectID+"."+targetID+".grant.json")
}

// siteAccessGrantOf: the target's grant. A file the owner installed decides alone; without one, the access grant that the
// owner approved in Fleet and has not revoked, for exactly these settings.
func siteAccessGrantOf(q *Request, projectID string, target contract.AgentSiteTarget, roles rawObject, now int64) siteGrantStatus {
	out := readSiteAccessGrant(secretDir(), projectID, target, roles, now)
	if out.reason != "grant_missing" {
		return out
	}
	row, err := q.db().AccessGrantOfSite(q.ctx(), db.AccessGrantOfSiteParams{ProjectID: projectID, Target: target.Id})
	if err != nil {
		return out
	}
	if key, _ := siteAccessGrantRecipe(projectID, target, roles); key != row.SiteKey {
		return siteGrantStatus{reason: "grant_does_not_match"}
	}
	if target.AuthKind != contract.AgentSiteAuthKindCloudflareAccess {
		return siteGrantReady(target, nil, row.ID, nil, nil)
	}
	token, missing := siteAccessToken(secretDir(), projectID, target)
	if missing != "" {
		return siteGrantStatus{reason: "credential_unavailable"}
	}
	return siteGrantReady(target, map[string]string{"CF-Access-Client-Id": "ID", "CF-Access-Client-Secret": "SECRET"}, row.ID,
		[]byte("ID="+token.ClientId+"\nSECRET="+token.ClientSecret), nil)
}

// siteAccessToken reads the Access service token that belongs to one site. missing says in words what the owner must
// provide. The Fleet account is reserved for the exact Fleet verification target.
func siteAccessToken(root, projectID string, target contract.AgentSiteTarget) (token contract.BrowserAccessReply, missing string) {
	if fleetCaptureSite(projectID, target) {
		token, err := readProductionBrowserAccess(root)
		if err != nil {
			return token, "Fleet's site-agents grant is unavailable in the private browser store"
		}
		return token, ""
	}
	name := projectID + "." + target.Id + ".access.json"
	token, err := readBrowserToken(root, name)
	if err != nil {
		return token, "It needs its own Cloudflare Access service token: a private file (mode 0600) in the coordinator's store that holds clientId and clientSecret, project-browser/" + name
	}
	own, err := readProductionBrowserAccess(root)
	switch {
	case err != nil:
		return contract.BrowserAccessReply{}, "Fleet cannot check that the token is the site's own: project-browser/site-agents.json is missing or unreadable"
	case own.ClientId == token.ClientId:
		return contract.BrowserAccessReply{}, "project-browser/" + name + " holds the account that opens Fleet. The site needs a service token of its own"
	}
	return token, ""
}

// siteTokenShared looks for clientID in the token, grant and binding files of every other target. It answers in words which target
// uses it, or which file could not be compared.
func siteTokenShared(root, projectID, targetID, clientID string) string {
	dir := filepath.Join(root, "project-browser")
	files, err := os.ReadDir(dir)
	if err != nil {
		return "Fleet cannot read project-browser in the coordinator's store"
	}
	for _, file := range files {
		used, stem := "", ""
		if name, ok := strings.CutSuffix(file.Name(), ".access.json"); ok {
			token, err := readBrowserToken(root, file.Name())
			if err != nil {
				return "Fleet cannot compare the token with project-browser/" + file.Name() + ", which is unreadable"
			}
			used, stem = token.ClientId, name
		} else if name, ok := strings.CutSuffix(file.Name(), ".grant.json"); ok {
			if used, err = siteGrantClientID(dir, file.Name()); err != nil {
				return "Fleet cannot compare the token with project-browser/" + file.Name() + ", whose credential is unreadable"
			}
			stem = name
		} else if name, ok := strings.CutSuffix(file.Name(), ".binding.json"); ok && name != projectID {
			access, err := readGenericBrowserAccess(root, name)
			if err != nil || access.Production == nil {
				return "Fleet cannot compare the token with project-browser/" + file.Name() + ", whose credential is unreadable"
			}
			used, stem = accessClientID(access.Production), name
		}
		if used == clientID && stem != projectID+"."+targetID {
			return "Its token already opens " + strings.Replace(stem, ".", "/", 1) + ". Each site needs a service token of its own"
		}
	}
	return ""
}

// siteGrantClientID: the Access client ID that an installed grant file signs in with; empty for another kind of grant.
func siteGrantClientID(dir, name string) (string, error) {
	raw, err := readPrivateBrowserFile(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	var grant siteAccessGrant
	if err := json.Unmarshal(raw, &grant); err != nil || grant.Target.AuthKind != contract.AgentSiteAuthKindCloudflareAccess {
		return "", err
	}
	credential, err := readPrivateBrowserFile(filepath.Join(dir, filepath.Base(grant.AccessFile)))
	if err != nil {
		return "", err
	}
	ready := siteGrantReady(grant.Target, grant.Headers, "", credential, nil)
	if ready.reason != "" {
		return "", errors.New(ready.reason)
	}
	return accessClientID(ready.production), nil
}

func accessClientID(production *contract.BrowserProductionAccess) string {
	for _, h := range production.Headers {
		if strings.EqualFold(h.Name, "CF-Access-Client-Id") {
			return h.Value
		}
	}
	return ""
}

// The selection setting does not change the principal, role binding, origin or probe.
func siteCredentialTarget(target contract.AgentSiteTarget) contract.AgentSiteTarget {
	target.ExplicitSessionOnly = nil
	return target
}

func sameSiteTarget(a, b contract.AgentSiteTarget) bool {
	a.Roles, b.Roles = nil, nil
	return reflect.DeepEqual(siteCredentialTarget(a), siteCredentialTarget(b))
}

func siteGrantMatches(grant siteAccessGrant, target contract.AgentSiteTarget, roles rawObject) bool {
	if !sameSiteTarget(grant.Target, target) ||
		(target.Scope == contract.AgentSiteAccessScopeVerifyReadOnly && !grant.SiteReadOnly) {
		return false
	}
	for _, role := range target.Roles {
		if !slices.Contains(grant.Target.Roles, role) || grant.Profiles[role] == "" || grant.Profiles[role] != rawText(roles[role]) {
			return false
		}
	}
	return true
}

func siteProviderMatches(kind contract.AgentSiteAuthKind, production *contract.BrowserProductionAccess) bool {
	switch kind {
	case contract.AgentSiteAuthKindNone:
		return len(production.Headers) == 0
	case contract.AgentSiteAuthKindVerificationHeader:
		return len(production.Headers) == 1 && !strings.HasPrefix(strings.ToLower(production.Headers[0].Name), "cf-access-")
	case contract.AgentSiteAuthKindCloudflareAccess:
		return len(production.Headers) == 2 &&
			slices.ContainsFunc(production.Headers, func(h contract.BrowserSecretHeader) bool {
				return strings.EqualFold(h.Name, "CF-Access-Client-Id")
			}) &&
			slices.ContainsFunc(production.Headers, func(h contract.BrowserSecretHeader) bool {
				return strings.EqualFold(h.Name, "CF-Access-Client-Secret")
			})
	}
	return false
}

type siteAccessProject struct {
	Config       *contract.AgentSiteAccess     `json:"agentSiteAccess"`
	Roles        rawObject                     `json:"roles"`
	Environments []contract.ProjectEnvironment `json:"environments"`
	Execution    *contract.ProjectExecution    `json:"execution"`
}

func (p siteAccessProject) hostEligible(host string) bool {
	return p.Execution != nil && slices.Contains(p.Execution.Tools, "browser") &&
		slices.ContainsFunc(p.Environments, func(env contract.ProjectEnvironment) bool {
			return deref(env.HostId) == host
		})
}

func (p siteAccessProject) profileEligible(profile string) bool {
	return p.Execution != nil && (len(p.Execution.Profiles) == 0 || slices.Contains(p.Execution.Profiles, profile))
}

func (p siteAccessProject) target(id string) *contract.AgentSiteTarget {
	if p.Config != nil && p.Config.Mode == contract.AgentSiteAccessModeWeb {
		for i := range p.Config.Targets {
			if p.Config.Targets[i].Id == id {
				return &p.Config.Targets[i]
			}
		}
	}
	return nil
}

func (p siteAccessProject) runGrant(q *Request, projectID string, target contract.AgentSiteTarget, now int64) siteGrantStatus {
	if ambientSiteAccess(projectID, p.Config) == nil && contract.FleetProductionCaptureTarget(projectID, target.Id, target.Origin) &&
		!legacySiteRetired(secretDir(), projectID) {
		return fleetSiteGrant()
	}
	grant := siteAccessGrantOf(q, projectID, target, p.Roles, now)
	if grant.reason == "" && p.Config != nil {
		if screenshots := p.Config.Screenshots; screenshots != nil && screenshots.TargetId == target.Id {
			grant.generation = sha256Text(grant.generation + "\x00capture:" + canonical(screenshots.Capture))
		}
	}
	return grant
}

func managedSiteHolder(q *Request, email string) bool {
	holder := q.peopleSnapshot().person(email)
	return holder != nil && holder.Owner
}

// frozenSiteProject: the site settings of the project a run was queued under (or adopted, start_project.go), its roles
// read through the one resolver (role_defaults.go), so a snapshot frozen before roles were resolved carries the
// default and blocked roles too.
func frozenSiteProject(q *Request, snapshot json.RawMessage) siteAccessProject {
	snap := agentView[projectSnapshot](snapshot)
	return agentView[siteAccessProject](withResolvedRoles(q, recOf(snap.Settings)))
}

func siteTargetForRun(q *Request, label string, project siteAccessProject, e agentExecution) (*contract.AgentSiteTarget, string, string, bool) {
	if e.ProjectID != label || e.SessionID == "" || e.terminal() || isTrue(e.StopRequested) ||
		isTrue(e.TaskStopRequested) || deref(e.HostID) == "" {
		return nil, "", "run_not_active", false
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil || s.ProjectID != label || s.DirectorAccessRevokedAt != nil {
		return nil, "", "run_not_eligible", false
	}
	people := q.peopleSnapshot()
	dir := people.person(firstString(e.DirectedBy, s.DirectedBy))
	requester := people.person(firstString(e.TakenFrom, e.DirectedBy, s.DirectedBy))
	if dir == nil || requester == nil || isViewer(requester) || !mayAccessProjectID(requester, label) {
		return nil, s.Role, "director_not_eligible", false
	}
	profile, ok := profileOf(e.AgentConfig)
	if !ok || !project.profileEligible(profile.ID) {
		return nil, s.Role, "profile_not_eligible", false
	}
	if _, err := readTrustedProfile(q, profile.ID); err != nil {
		return nil, s.Role, "profile_not_eligible", false
	}
	access := "read"
	if e.Dispatch != nil && deref(e.Dispatch.Access) == "write" && s.Access == "write" {
		access = "write"
	}
	frozen := frozenSiteProject(q, e.ProjectSnapshot)
	targetID := e.SiteTargetID
	var old *contract.AgentSiteTarget
	if e.SiteBinding != nil {
		old = e.SiteBinding.Target
		if old != nil {
			targetID = old.Id
		} else if targetID == "" {
			return nil, s.Role, "run_has_no_site_target", false
		}
	} else {
		// Older runs retain their recorded selection or resolve it against their start snapshot.
		targetID = firstString(targetID, s.SiteTargetID)
		var reason string
		old, reason = selectSiteTarget(frozen.sessionSiteAccess(label, s.SiteTargetID, s.Role), frozen.Roles, label, s.Role, profile.ID, access, targetID)
		if targetID == "" {
			if old == nil {
				return nil, s.Role, reason, false
			}
			targetID = old.Id
		}
	}
	target, reason := selectRequestedSiteTarget(project.sessionSiteAccess(label, s.SiteTargetID, s.Role), project.Roles, label, s.Role, profile.ID, access, targetID)
	if target == nil {
		return nil, s.Role, reason, false
	}
	if explicitSessionSiteTarget(project.Config, label, *target) && (e.SiteTargetFromTask || s.SiteTargetID != target.Id) {
		return nil, s.Role, "scope_not_eligible", false
	}
	policy := screenshotPolicy(label, project.Config)
	mayCapture := policy.Capture == "managed-task" && policy.Target == target.Id && policy.Origin == target.Origin
	eligible := (mayCapture || fleetCaptureSite(label, *target)) && managedScreenshotRun(q, e, s, *target, dir, requester)
	// The site-agents credential of this target is for the verification run only.
	if fleetCaptureSite(label, *target) && !eligible {
		return nil, s.Role, "scope_not_eligible", false
	}
	if old == nil || !sameSiteTarget(*old, *target) || !slices.Contains(old.Roles, s.Role) ||
		rawText(frozen.Roles[s.Role]) != profile.ID || !frozen.profileEligible(profile.ID) {
		return nil, s.Role, "run_binding_changed", false
	}
	if !project.hostEligible(deref(e.HostID)) || !frozen.hostEligible(deref(e.HostID)) {
		return nil, s.Role, "host_not_eligible", false
	}
	return target, s.Role, "", mayCapture && eligible
}

func managedScreenshotRun(q *Request, e agentExecution, s agentSession, target contract.AgentSiteTarget, dir, requester *Person) bool {
	if s.SiteTargetID != target.Id || e.SiteTargetFromTask ||
		e.SiteBinding == nil || !e.SiteBinding.Capture ||
		s.Role == "reviewer" || s.ReviewChoice != "" || e.TaskID != s.TaskID ||
		e.Dispatch == nil || deref(e.Dispatch.Access) != "read" || s.Branch == nil || *s.Branch ||
		!fleetCaptureSession(s.TaskID, s.Access, false, dir) || !fleetCaptureSession(s.TaskID, s.Access, false, requester) {
		return false
	}
	_, err := taskFor(q, e.TaskID, e.ProjectID, true)
	return err == nil
}

// A new run holds one grant generation. A valid replacement is still a different grant.
func siteGrantForRun(e agentExecution, grant siteGrantStatus) siteGrantStatus {
	if grant.reason == "" && e.SiteBinding != nil && grant.generation != e.SiteBinding.Generation {
		return siteGrantStatus{reason: "grant_changed"}
	}
	return grant
}

// Managed requests are made by the trusted executor. Empty project lists the host's check targets.
// A project request with no execution checks one target; the coordinator signs in to an authenticated one itself and
// answers only the outcome. Execution requests resolve the calling run, and a request that already holds a generation
// revalidates it without returning credential values.
func managedSiteAccess(q *Request, r *contract.BrowserAccessRequest) (contract.BrowserAccessReply, error) {
	if isTrue(r.Pass) {
		return sitePass(q, r)
	}
	var out contract.BrowserAccessReply
	var observation *externalCapture
	var check *contract.BrowserProductionAccess
	var kind contract.AgentSiteAuthKind
	read := func(q *Request) error {
		if r.ProjectId == "" && r.TargetId == nil && r.ExecutionId == nil && r.Generation == nil {
			out.Managed = ptr(true)
			if !managedSiteHolder(q, q.host.Holder) {
				return nil
			}
			heads, err := headTexts(q, "project")
			if err != nil {
				return err
			}
			for _, h := range heads {
				p := agentView[siteAccessProject](withResolvedRoles(q, projectHeadSettings(h.id, h.text)))
				if p.Config != nil && p.Config.Mode == contract.AgentSiteAccessModeWeb && p.hostEligible(q.hostID()) {
					for _, t := range p.Config.Targets {
						out.Targets = append(out.Targets, contract.BrowserTargetRef{ProjectId: h.id, TargetId: t.Id})
					}
				}
			}
			return nil
		}
		settings, err := projectSettingsByID(q, r.ProjectId)
		if err != nil {
			return err
		}
		p := agentView[siteAccessProject](settings)
		declared := ambientSiteAccess(r.ProjectId, p.Config) != nil || legacySiteRetired(secretDir(), r.ProjectId)
		// A request that names a declared target, a host's check of it too, is answered as managed.
		managed, builtin := declared || p.target(deref(r.TargetId)) != nil, false
		var run *agentExecution
		if r.ExecutionId != nil {
			if e, err := getExecution(q, *r.ExecutionId); err == nil && deref(e.HostID) == q.hostID() {
				run = &e
				// A run that named a target never falls back to the legacy browser.
				managed = managed || e.SiteTargetID != "" || e.SiteBinding != nil && e.SiteBinding.Target != nil
				builtin = !declared && r.ProjectId == contract.ProductionBrowserProject &&
					e.SiteTargetID == contract.ProductionBrowserTarget && !e.SiteTargetFromTask
			}
		}
		out.Managed = ptr(managed)
		if (!builtin && (p.Config == nil || p.Config.Mode != contract.AgentSiteAccessModeWeb)) ||
			!managedSiteHolder(q, q.host.Holder) || !p.hostEligible(q.hostID()) {
			return nil
		}
		var target *contract.AgentSiteTarget
		var execution *agentExecution
		var capture bool
		if r.ExecutionId == nil && r.Generation == nil {
			target = p.target(deref(r.TargetId))
		} else if r.ExecutionId != nil {
			if run == nil {
				return nil
			}
			execution = run
			target, _, _, capture = siteTargetForRun(q, r.ProjectId, p, *run)
			if target != nil && r.TargetId != nil && *r.TargetId != target.Id {
				target = nil
			}
		}
		if target == nil {
			return nil
		}
		configured := p.Config != nil && p.Config.Screenshots != nil
		if configured && (capture || captureTarget(r.ProjectId, *target)) {
			supported, err := q.db().ObservationHasCapability(q.ctx(), db.ObservationHasCapabilityParams{
				HostID: q.hostID(), Capability: string(contract.CapabilityProjectScreenshotPolicyV1)})
			if err != nil || !supported {
				return err
			}
		}
		if capture && fleetCaptureSite(r.ProjectId, *target) {
			supported, err := q.db().ObservationHasCapability(q.ctx(), db.ObservationHasCapabilityParams{
				HostID: q.hostID(), Capability: string(contract.CapabilityFleetProductionCaptureV1)})
			if err != nil || !supported {
				return err
			}
		}
		at := nowMs()
		grant := p.runGrant(q, r.ProjectId, *target, at)
		if execution != nil {
			grant = siteGrantForRun(*execution, grant)
		}
		if grant.reason != "" {
			return nil
		}
		if r.Generation != nil && *r.Generation != grant.generation {
			return nil
		}
		out.Generation, out.TargetId, out.IssuedAt = &grant.generation, &target.Id, &at
		if capture || configured {
			out.Capture = ptr(capture)
		}
		if capture && execution != nil && execution.TaskID != "" {
			out.CaptureObservations = ptr(true)
		}
		if r.CaptureObservation != nil && isTrue(out.CaptureObservations) {
			observation, err = prepareExternalCapture(q, *execution, *target, r)
			return err
		}
		switch {
		case r.Generation != nil:
		case execution == nil && target.AuthKind != contract.AgentSiteAuthKindNone:
			check, kind = grant.production, target.AuthKind
		default:
			out.Production = grant.production
			if capture && fleetCaptureSite(r.ProjectId, *target) {
				out.Production.ReadinessProbe = fleetSiteProbe()
			}
		}
		if len(jsonBytes(out)) > contract.BrowserAccessBytes {
			return fail(503, "Site browser grant exceeds the private transport size")
		}
		return nil
	}
	err := siteDatabase(q.ctx(), func() error { return q.app.store.Read(q.ctx(), q, read) })
	if err == nil && observation != nil {
		err = observation.record(q)
		out.ObservationRecorded = ptr(err == nil)
		out.CaptureReceipt = observation.receipt()
	}
	if err == nil && check != nil {
		from := time.Now()
		reason := checkSite(q.ctx(), siteSignInClient, kind, check)
		outsideWait(q, from)
		out.ReasonCode = &reason
	}
	return out, err
}

// A managed cutover retires the legacy path independently of later edits to the project setting.
// The owner keeps this marker through revocation. Treat filesystem errors as a retirement.
func legacySiteRetired(root, projectID string) bool {
	if !filepath.IsAbs(root) || !idPattern.MatchString(projectID) {
		return false
	}
	_, err := os.Lstat(filepath.Join(root, "project-browser", projectID+".managed"))
	return !errors.Is(err, os.ErrNotExist)
}

// An old executor can otherwise use its legacy local production file without contacting Fleet.
// Remove only the optional browser tool on its managed-project handoffs. Copy the command
// and leave the coordinator's prepared command cache unchanged.
func fenceLegacySiteCommand(q *Request, cmd contract.Command, projectID string) (*contract.Command, error) {
	var settings rawObject
	switch {
	case cmd.Start != nil && cmd.Start.Payload != nil:
		settings = cmd.Start.Payload.Project
		projectID = firstString(deref(cmd.Start.Payload.ProjectId), projectID)
	case cmd.Readiness != nil && cmd.Readiness.Payload != nil:
		settings = cmd.Readiness.Payload.Project
	default:
		return &cmd, nil
	}
	execution := recOf(settings["execution"])
	tools := jsonStrings(execution["tools"])
	if projectID == "" || !slices.Contains(tools, "browser") {
		return &cmd, nil
	}
	declared := func(settings rawObject) bool {
		p := agentView[siteAccessProject](jsonBytes(settings))
		return ambientSiteAccess(projectID, p.Config) != nil
	}
	if !declared(settings) && !legacySiteRetired(secretDir(), projectID) {
		current, err := projectSettingsByID(q, projectID)
		if err != nil {
			return nil, err
		}
		if !declared(current) {
			return &cmd, nil
		}
	}
	withoutBrowser := make([]string, 0, len(tools)-1)
	for _, tool := range tools {
		if tool != "browser" {
			withoutBrowser = append(withoutBrowser, tool)
		}
	}
	execution["tools"] = jsonBytes(withoutBrowser)
	settings = maps.Clone(settings)
	settings["execution"] = jsonBytes(execution)
	cmd.Raw = nil
	if cmd.Start != nil {
		start, payload := *cmd.Start, *cmd.Start.Payload
		payload.Project = settings
		start.Payload, cmd.Start = &payload, &start
	} else {
		readiness, payload := *cmd.Readiness, *cmd.Readiness.Payload
		payload.Project = settings
		readiness.Payload, cmd.Readiness = &payload, &readiness
	}
	return &cmd, nil
}
