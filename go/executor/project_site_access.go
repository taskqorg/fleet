package main

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
)

type siteAccessHealth struct {
	mu        sync.Mutex
	last      time.Time
	busy      bool
	proof     map[siteObservationKey]contract.BrowserTargetObservation
	calls     map[siteCallKey][]string // pages each run's browser loaded, by target, kept until the run leaves
	requested []contract.BrowserTargetRef
}

type siteCallKey struct{ execution, target string }

type siteObservationKey struct {
	project, target, execution string
}

// siteBrowserFence stays with the trusted worker. The browser gets a boolean via its owner socket.
type siteBrowserFence struct {
	Coordinator string                        `json:"coordinator"`
	Token       string                        `json:"token"`
	Request     contract.BrowserAccessRequest `json:"request"`
	Capture     bool                          `json:"capture,omitempty"`
}

func (f *siteBrowserFence) current() bool {
	return f.currentContext(context.Background())
}

func (f *siteBrowserFence) currentContext(ctx context.Context) bool {
	reply, status := requestBrowserAccess(ctx, f.Coordinator, f.Token, f.Request)
	return status == http.StatusOK && siteManaged(reply.Managed) &&
		reply.Generation != nil && *reply.Generation == str0(f.Request.Generation) && (!f.Capture || siteManaged(reply.Capture))
}

func (f *siteBrowserFence) recordCapture(capture contract.BrowserCaptureObservation) (bool, *contract.BrowserCaptureReceipt) {
	if !f.Capture {
		return false, nil
	}
	capture.ExecutorPlatform, capture.ExecutorVersion = captureExecutorPlatform(), version
	request := f.Request
	request.CaptureObservation = &capture
	reply, status := requestBrowserAccess(context.Background(), f.Coordinator, f.Token, request)
	return status == http.StatusOK && siteManaged(reply.ObservationRecorded), reply.CaptureReceipt
}

func captureExecutorPlatform() string {
	if runtime.GOOS != "linux" {
		return runtime.GOOS
	}
	release, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	if _, err := claudePlacement("windows-wsl", runtime.GOOS, string(release)); err == nil {
		return "win32"
	}
	return "linux"
}

func siteManaged(b *bool) bool { return b != nil && *b }

func (e *executor) recordSiteProbe(project, execution string, reply contract.BrowserAccessReply, reason string, elapsed time.Duration) {
	if reply.TargetId == nil || reply.Generation == nil || reply.IssuedAt == nil {
		return
	}
	observation := contract.BrowserTargetObservation{ProjectId: project, TargetId: *reply.TargetId, Generation: *reply.Generation,
		StartedAt: *reply.IssuedAt, CheckedAt: *reply.IssuedAt + elapsed.Milliseconds(), ReasonCode: reason}
	if execution != "" {
		observation.ExecutionId = &execution
	}
	key := siteObservationKey{project, *reply.TargetId, execution}
	health := &e.siteHealth
	health.mu.Lock()
	defer health.mu.Unlock()
	if health.proof == nil {
		health.proof = map[siteObservationKey]contract.BrowserTargetObservation{}
	}
	if prior, ok := health.proof[key]; !ok || observation.StartedAt >= prior.StartedAt {
		// A run's pages loaded before this probe was stored (or before a re-probe) stay its proof.
		if reason == "verified" && execution != "" {
			observation.VerifiedPaths = slices.Clone(health.calls[siteCallKey{execution, *reply.TargetId}])
		}
		health.proof[key] = observation
	}
}

// maxVerifiedPaths bounds the pages one run reports per target.
const maxVerifiedPaths = 64

// validBrowserCallPath: a URL path as the browser reports it, absolute and bounded.
func validBrowserCallPath(path string) bool {
	return strings.HasPrefix(path, "/") && len(path) <= 512 && !strings.ContainsAny(path, "?#\x00\n\r")
}

// recordSiteCall: the run's browser loaded path on target, with a successful document response. The page is kept
// for the run even when its launch probe is not stored yet; a verified observation of that run carries it. Acceptance
// matches these paths against the pages the task requested, so the launch probe alone or an unrelated or failed
// page proves nothing.
func (e *executor) recordSiteCall(execution, target, path string) {
	if execution == "" || !validBrowserCallPath(path) {
		return
	}
	health := &e.siteHealth
	health.mu.Lock()
	defer health.mu.Unlock()
	key := siteCallKey{execution, target}
	if slices.Contains(health.calls[key], path) || len(health.calls[key]) >= maxVerifiedPaths {
		return
	}
	if health.calls == nil {
		health.calls = map[siteCallKey][]string{}
	}
	health.calls[key] = append(health.calls[key], path)
	for k, proof := range health.proof {
		if k.execution != execution || k.target != target || proof.ReasonCode != "verified" {
			continue
		}
		// CheckedAt stays in the coordinator's clock; the coordinator keeps the report with more paths.
		proof.VerifiedPaths = slices.Clone(health.calls[key])
		health.proof[k] = proof
	}
}

func (e *executor) probeSiteTarget(ref contract.BrowserTargetRef) {
	request := contract.BrowserAccessRequest{Managed: new(true), ProjectId: ref.ProjectId, TargetId: &ref.TargetId}
	reply, status := requestBrowserAccess(e.baseCtx(), e.url, e.token, request)
	if status != http.StatusOK || reply.TargetId == nil || *reply.TargetId != ref.TargetId {
		return
	}
	started := time.Now()
	reason := "runtime_unavailable"
	request.Generation = reply.Generation
	fence := siteBrowserFence{Coordinator: e.url, Token: e.token, Request: request}
	record := func() {
		if e.baseCtx().Err() == nil && request.Generation != nil && fence.current() {
			e.recordSiteProbe(ref.ProjectId, "", reply, reason, time.Since(started))
		}
	}
	if reply.ReasonCode != nil {
		// The coordinator signed in and keeps the credential; this host adds that its browser starts.
		if reason = *reply.ReasonCode; reason == "verified" && e.probeLocalBrowser(e.baseCtx(), configuredLocalBrowser()) != nil {
			reason = "runtime_unavailable"
		}
		record()
		return
	}
	if reply.Production == nil || reply.Generation == nil {
		return
	}
	authority, err := newBrowserAuthority(M{"projectId": ref.ProjectId}, reply)
	if err == nil {
		authority.Fence = &fence
		home, err := os.MkdirTemp("", "fleet-site-access-check-")
		if err == nil {
			defer os.RemoveAll(home)
			reason = managedSiteProbeReason(e.browserProbe(authority.Config, home, authority))
		}
	}
	record()
}

func managedSiteProbeReason(err error) string {
	if err == nil {
		return "verified"
	}
	var failure browserProbeError
	if errors.As(err, &failure) {
		return string(failure)
	}
	return "probe_failed"
}

// Triggered both by normal host observations and by explicit project environment checks.
func (e *executor) projectSiteStatus(active []string) []contract.BrowserTargetObservation {
	health := &e.siteHealth
	health.mu.Lock()
	defer health.mu.Unlock()
	refresh := time.Since(health.last) >= contract.SiteAccessRefresh
	if !health.busy && (refresh || len(health.requested) > 0) {
		health.busy = true
		requested := health.requested
		health.requested = nil
		errtrack.Go("browser.site-access.check", func() {
			defer func() {
				health.mu.Lock()
				health.busy = false
				if refresh {
					health.last = time.Now()
				}
				health.mu.Unlock()
			}()
			if refresh {
				plan, status := requestBrowserAccess(e.baseCtx(), e.url, e.token, contract.BrowserAccessRequest{Managed: new(true)})
				if status == http.StatusOK && siteManaged(plan.Managed) {
					requested = append(requested, plan.Targets...)
				}
			}
			seen := map[contract.BrowserTargetRef]bool{}
			for _, ref := range requested {
				if e.baseCtx().Err() != nil {
					return
				}
				if !seen[ref] {
					seen[ref] = true
					e.probeSiteTarget(ref)
				}
			}
		})
	}
	if active != nil {
		for key := range health.calls {
			if !slices.Contains(active, key.execution) {
				delete(health.calls, key)
			}
		}
	}
	if len(health.proof) == 0 {
		return nil
	}
	cutoff := time.Now().Add(-contract.SiteAccessEvidenceAge).UnixMilli()
	out := make([]contract.BrowserTargetObservation, 0, len(health.proof))
	for key, proof := range health.proof {
		if active != nil && proof.StartedAt < cutoff && (key.execution == "" || !slices.Contains(active, key.execution)) {
			delete(health.proof, key)
			continue
		}
		out = append(out, proof)
	}
	slices.SortFunc(out, func(a, b contract.BrowserTargetObservation) int {
		return cmp.Or(cmp.Compare(a.ProjectId, b.ProjectId), cmp.Compare(a.TargetId, b.TargetId),
			cmp.Compare(str0(a.ExecutionId), str0(b.ExecutionId)))
	})
	return out
}

// Request a fresh independent host observation. The legacy readiness job can finish or
// be cancelled without handing off a partial browser result.
func (e *executor) recheckProjectSites(payload any, project *contract.AgentSiteAccess) {
	if project == nil || project.Mode != contract.AgentSiteAccessModeWeb {
		return
	}
	e.siteHealth.mu.Lock()
	defer e.siteHealth.mu.Unlock()
	for _, target := range project.Targets {
		ref := contract.BrowserTargetRef{ProjectId: browserProject(payload), TargetId: target.Id}
		if !slices.Contains(e.siteHealth.requested, ref) {
			e.siteHealth.requested = append(e.siteHealth.requested, ref)
		}
	}
}

// siteAccessDeclared: the project's declaration replaces the legacy browser. Fleet's added explicit targets do not
// (contract.FleetBuiltinSiteKept); whether a run holds such a target is the coordinator's answer.
func siteAccessDeclared(projectID string, config *contract.AgentSiteAccess) bool {
	return config != nil && !contract.FleetBuiltinSiteKept(projectID, config)
}

func (e *executor) prepareExecutionBrowser(payload any, execution, home string, declared bool) (M, *browserAuthority, error) {
	project := browserProject(payload)
	request := contract.BrowserAccessRequest{Managed: new(true), ProjectId: project, ExecutionId: &execution}
	reply, status := requestBrowserAccess(e.baseCtx(), e.url, e.token, request)
	if !declared && status == http.StatusOK && reply.Managed != nil && !*reply.Managed {
		// The coordinator confirmed that this project still uses the legacy binding.
		return e.prepareBrowser(payload, home)
	}
	if reply.Production != nil && siteManaged(reply.Managed) && reply.Generation != nil && reply.TargetId != nil {
		started := time.Now()
		reason := "runtime_unavailable"
		authority, err := newBrowserAuthority(payload, reply)
		if err == nil {
			admitted, err := e.browserAdmissionEnabled(e.baseCtx())
			if err == nil {
				if !admitted {
					reason = managedSiteProbeReason(e.browserProbe(authority.Config, home, authority))
				}
				if admitted || reason == "verified" {
					request.Generation, request.TargetId = reply.Generation, reply.TargetId
					fence := &siteBrowserFence{Coordinator: e.url, Token: e.token, Request: request, Capture: siteManaged(reply.Capture)}
					if !fence.current() {
						return e.siteBrowserPreview(payload, home)
					}
					if admitted {
						// The worker has not started yet. Its first admitted
						// production browser must check identity before any action.
						authority.Config["checkManagedIdentityOnOpen"] = true
					} else {
						e.recordSiteProbe(project, execution, reply, reason, time.Since(started))
					}
					authority.Fence = fence
					return authority.Config, authority, nil
				}
			}
		}
		e.recordSiteProbe(project, execution, reply, reason, time.Since(started))
	}
	if declared || siteManaged(reply.Managed) {
		return e.siteBrowserPreview(payload, home)
	}
	cfg, authority, err := e.siteBrowserPreview(payload, home)
	if cfg == nil && err == nil {
		err = errors.New("browser-production-authority-unavailable")
	}
	return cfg, authority, err
}

func (e *executor) siteBrowserPreview(payload any, home string) (M, *browserAuthority, error) {
	config, err := browserConfig(payload, "")
	if err != nil {
		// Setup findings stay advisory when this project has declared its site access intent.
		return nil, nil, nil
	}
	return config, nil, e.previewBrowserReady(config, home)
}
