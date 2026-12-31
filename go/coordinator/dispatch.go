package main

// Dispatch ranks (subscription, host) candidates for queued agent executions.
// With none left the execution waits with the first skip reason. Dispatch passes
// report distinct stall causes to Problems and supply subscription skips to the digest rules.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/harnessrelease"
	"fleet/obs"
	"fleet/projectpublisher"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		startDispatchLoop(ctx, a)
	})
}

func (a *App) currentDispatchReqGen() uint64 {
	if a == nil {
		return 0
	}
	a.ensureRuntime()
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()
	return a.dispatchReqGen
}

func (a *App) currentDispatchDoneGen() uint64 {
	if a == nil {
		return 0
	}
	a.ensureRuntime()
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()
	return a.dispatchDoneGen
}

func (a *App) wakeDispatch() {
	_ = a.triggerDispatch()
}

func (a *App) triggerDispatch() uint64 {
	if a == nil {
		return 0
	}
	a.ensureRuntime()
	a.dispatchMu.Lock()
	a.dispatchReqGen++
	gen := a.dispatchReqGen
	a.dispatchMu.Unlock()
	select {
	case a.dispatchCh <- struct{}{}:
	default:
	}
	return gen
}

// pollDispatchWait is the longest a no-wait poll waits for its dispatch pass. The executor gives such a poll 5 s
// (outboxClient); a slower pass must not fail it. The poll then answers with the commands committed so far, and the
// rest reach a later poll.
const pollDispatchWait = 2 * time.Second

func (a *App) waitDispatchCaughtUp(ctx context.Context, target uint64) error {
	if a == nil {
		return nil
	}
	a.ensureRuntime()
	if !a.dispatchLoopStarted.Load() {
		return a.dispatchPass(ctx, true)
	}
	limit := time.NewTimer(pollDispatchWait)
	defer limit.Stop()
	for {
		a.dispatchMu.Lock()
		done := a.dispatchDoneGen >= target
		ch := a.dispatchDoneCh
		a.dispatchMu.Unlock()
		if done {
			return nil
		}
		select {
		case <-ch:
		case <-limit.C:
			return nil
		case <-a.stoppedCh():
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// startDispatchLoop runs the dispatch pass on every wake (triggerDispatch), at start, and as a fallback every
// FLEET_DISPATCH_FALLBACK_MS. A woken pass sweeps; a fallback pass sweeps only when sessions or stalls wait. Each pass
// completes the request generation it read at its start, which waitDispatchCaughtUp waits on; a request during the
// pass leaves a wake, so the next pass runs at once.
func startDispatchLoop(ctx context.Context, a *App) {
	a.ensureRuntime()
	a.dispatchLoopStarted.Store(true)
	everyWake(ctx, "dispatch", envMs("FLEET_DISPATCH_FALLBACK_MS", 5000), a.dispatchCh, true, func(ctx context.Context, woken bool) error {
		a.dispatchMu.Lock()
		target := a.dispatchReqGen
		doneBefore := a.dispatchDoneGen
		explicit := woken || target > doneBefore
		a.dispatchMu.Unlock()
		span := obs.From(ctx)
		if span != nil {
			span.Set("fleet.dispatch.target_gen", strconv.FormatUint(target, 10))
			span.Set("fleet.dispatch.done_before_gen", strconv.FormatUint(doneBefore, 10))
			span.Set("fleet.dispatch.woken", strconv.FormatBool(woken))
			span.Set("fleet.dispatch.explicit", strconv.FormatBool(explicit))
		}
		a.wakeLost() // a run on a host that just crossed the offline limit is reclaimed within a dispatch cycle
		err := a.dispatchPass(ctx, explicit)
		if err != nil && ctx.Err() == nil {
			log.Printf("dispatch pass: %v", err)
		}
		a.dispatchMu.Lock()
		if target > a.dispatchDoneGen {
			a.dispatchDoneGen = target
		}
		doneAfter := a.dispatchDoneGen
		close(a.dispatchDoneCh)
		a.dispatchDoneCh = make(chan struct{})
		a.dispatchMu.Unlock()
		if span != nil {
			span.Set("fleet.dispatch.done_after_gen", strconv.FormatUint(doneAfter, 10))
		}
		return err
	})
}

func (a *App) dispatchPass(ctx context.Context, explicit bool) (passErr error) {
	reachedPlacement := false
	defer func() {
		if passErr != nil && !reachedPlacement {
			a.subscriptionStalls.Store(nil)
		}
	}()
	// Startup diagnostics are system timings, even if a caller runs the pass inline.
	startupCtx := obs.WithRun(ctx, obs.Run{})
	sweepCtx, sweepRead := obs.Start(startupCtx, "dispatch.startup.sweep-read", obs.KindCheck)
	var sessionIDs []string
	var needsSweep, skipSweepEligibility bool
	err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		_, pending := obs.Start(sweepCtx, "dispatch.startup.pending-sessions", obs.KindCheck)
		sessionIDs, err = walkingIndex(q, func() ([]string, error) { return q.db().DispPendingSessions(q.ctx()) })
		pending.End(err)
		if err != nil {
			return err
		}
		skipSweepEligibility = explicit || len(sessionIDs) > 0
		if skipSweepEligibility {
			needsSweep = true
			return nil
		}
		_, eligibility := obs.Start(sweepCtx, "dispatch.startup.sweep-eligibility", obs.KindCheck)
		needsSweep, err = walkingIndex(q, func() (bool, error) {
			return q.db().DispNeedsSweep(q.ctx(), dispatchStallCauses+"|^"+subscriptionStallPrefix)
		})
		eligibility.End(err)
		return err
	})
	if err == nil {
		sweepRead.Set("fleet.sweep-eligibility-skipped", fmt.Sprint(skipSweepEligibility))
		sweepRead.Set("fleet.needs-sweep", fmt.Sprint(needsSweep))
	}
	sweepRead.End(err)
	if err != nil {
		return err
	}
	if pipelineEvery <= 0 {
		var locks []string
		if explicit {
			// Order the capacity wake after an in-flight script retry parks its work.
			locks = []string{GLOBAL}
		}
		if err := a.store.Write(ctx, nil, locks, func(q *Request) error {
			if explicit {
				if err := wakeWaitingScripts(q); err != nil {
					return err
				}
			}
			now := time.Now()
			runs, err := q.db().PipelineReviewerWaitsDueForWake(q.ctx(), now)
			if err != nil {
				return err
			}
			for _, run := range runs {
				if err := kitWake(q, "pipeline", run, now); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if !needsSweep {
		return nil
	}
	// Steps in transactions of their own, so no step holds DISPATCH (and GLOBAL) while the next one works: reconcile
	// and problems under DISPATCH; promotion of queued messages, one transaction per pending session; each task
	// autostart under GLOBAL and DISPATCH (it creates sessions, serialized with task_create, session_start and project_archive); then
	// the placement of each queued execution (dispatchRun, GLOBAL for a pipeline step). A step sees what the earlier ones committed.
	if err := dispatchStep(ctx, "dispatch.prepare", func(ctx context.Context) error {
		var ids []string
		var envs map[string][]string
		if err := a.store.Read(ctx, nil, func(q *Request) error {
			var err error
			ids, err = hostIDs(q)
			if err != nil {
				return err
			}
			envs, err = a.projectEnvironmentsCached(q)
			return err
		}); err != nil {
			return err
		}
		return a.store.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
			return detectProblems(q, ids, envs)
		})
	}); err != nil {
		return err
	}
	if err := dispatchStep(ctx, "dispatch.promote", func(ctx context.Context) error {
		for _, sid := range sessionIDs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			sctx, span := obs.Start(ctx, "dispatch.promote.session", obs.KindInternal)
			span.Set("fleet.session.id", sid)
			// Without locks first: whether the session can promote at all (no active run) and its queued wakes' board
			// checks, so the transaction under DISPATCH does neither (2026-11-26: promote.terminal-check 28 s there).
			var terminal map[string]bool
			idle := false
			err := a.store.Read(sctx, nil, func(q *Request) error {
				act, err := agentActive(q, sid)
				if err != nil || act != nil {
					return err
				}
				idle = true
				ms, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &sid, State: ptr("queued")})
				if err != nil {
					return err
				}
				terminal = map[string]bool{}
				var parentRead, parentEnded bool
				parent := func(q *Request, sessionID string) (bool, error) {
					if parentRead {
						return parentEnded, nil
					}
					ended, err := boardSessionParentTerminal(q, sessionID)
					parentRead, parentEnded = err == nil, ended
					return ended, err
				}
				for _, m := range ms {
					_, ts := obs.Start(q.ctx(), "promote.terminal-check", obs.KindInternal)
					t, err := boardWakeTerminal(q, m, parent)
					ts.End(err)
					if err != nil {
						return err
					}
					terminal[m.ID] = t
				}
				return nil
			})
			if err == nil && idle {
				err = a.store.Write(sctx, nil, []string{DISPATCH}, func(q *Request) error {
					if busy, err := trySessionLock(q, sid); err != nil || busy {
						return err // busy: its writer wakes dispatch when it commits
					}
					q.wakeTerminal = terminal
					defer func() { q.wakeTerminal = nil }()
					return agentPromoteOnly(q, sid)
				})
			}
			span.End(err)
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := dispatchStep(ctx, "dispatch.autostart", a.taskAutoStart); err != nil {
		return err
	}
	return dispatchStep(ctx, "dispatch.place", func(ctx context.Context) error {
		reachedPlacement = true
		return a.dispatchRun(ctx, "")
	})
}

// trySessionLock takes the session's lock in q's transaction without waiting; busy is true when another transaction
// holds it. Dispatch holds DISPATCH when it calls this, so it never waits there for a session's writer.
func trySessionLock(q *Request, sid string) (busy bool, err error) {
	err = acquireTxLocksMode(q.ctx(), q.tx, true, "session:"+sid)
	if errors.Is(err, errAdvisoryBusy) {
		return true, nil
	}
	return false, err
}

// dispatchStep runs one step of a dispatch pass under a span of its own, a child of the pass's span.
func dispatchStep(ctx context.Context, name string, fn func(context.Context) error) error {
	if ctx.Value(writeOperationKey{}) == nil {
		ctx = withWriteOperation(ctx, name)
	}
	ctx, span := obs.Start(ctx, name, obs.KindInternal)
	err := fn(ctx)
	span.End(err)
	return err
}

const onlineMs = 30000

// defaultInstructions: the developer instructions of a start without profile instructions; only what holds for any start.
const defaultInstructions = "Follow the user request and its scope. Discuss, answer questions, or review existing results when requested."

type candidateSubscription struct {
	ID     string  `json:"id"`
	Name   *string `json:"name"`
	Holder *string `json:"holder"`
}

// candidateLoan: a subscription of another person that this work borrows without a take rule (fleet-people-access.md §6).
type candidateLoan struct {
	Payer    string `json:"payer"`
	Director string `json:"director"`
	Reason   string `json:"reason"`
}

type candidate struct {
	browserNeeded      bool   // the run needs the browser (a site target or its task): its refusal names the wait (T-FLT-1130)
	Reviewer           string `json:"reviewer,omitempty"`
	reviewProfile      json.RawMessage
	Harness            string  `json:"harness,omitempty"`
	Model              string  `json:"model,omitempty"`
	Effort             *string `json:"effort,omitempty"`
	modelProfile       json.RawMessage
	modelClassRef      *contract.DefinitionRef
	continuationSwitch bool // class-backed continuation switching to an alternate harness after durable incompatibility
	drawnKind          string
	reviewWriter       string
	reviewRank         int
	reviewPreference   int
	shareless          bool // its kind has a zero share: a static refusal of it is not the whole answer, the share wait is
	zeroShare          bool // its kind has no share: it waits on the share whatever else holds it
	stopBudget         *budgetStop
	noShare            bool                   // the installation's shares give this agent kind zero
	sharesUntil        int64                  // the end time of the zero share this ranking drew with; a claim at or after it re-ranks
	noRoute            bool                   // placeholder: no host and subscription can serve this model at all
	shareOverride      bool                   // a zero-share route that takes the start because every kind with a share is unusable
	Subscription       *candidateSubscription `json:"subscription"`
	Host               string                 `json:"host"`
	Skipped            string                 `json:"skipped,omitempty"`
	Cause              string                 `json:"cause,omitempty"`
	Refusals           []hostRefusal          `json:"refusals,omitempty"` // every check of the host's room that refused, the first reason first; a later rule may put its own text in Skipped
	Warnings           []string               `json:"warnings"`
	Loan               *candidateLoan         `json:"loan,omitempty"`
	Stop               bool                   `json:"stop,omitempty"`
	binding            *resolvedAccount
	limitAccount       *dispatchAccountRec
	limitReading       *Reading
	quotaResetAt       int64
	quotaPassed        bool
	probeSince         time.Time
	readingOnItsWay    bool          // a probe can still bring that reading (AccountLimitReadingAwaited)
	RunningAgents      *int64        `json:"runningAgents,omitempty"`
	EffectiveSlots     *int64        `json:"effectiveSlots,omitempty"`
	Headroom           *hostHeadroom `json:"headroom,omitempty"`
	subscriptionRank   subscriptionRank
	move               *placementMove
	HoldsHome          bool `json:"holdsHome,omitempty"`
	isHome             bool
	probeWait          bool   // a home whose capability is absent with no failed probe: the execution times this wait
	checkoutScope      string // the resource of this route's checkout defects: host, project and what of its checkouts the run needs
	outsideRoute       bool   // missing environment on a host considered only by automatic placement
	loginRecheck       bool   // refused after one failed login check whose retry is due (loginRecheckPending): no defect yet
	loginNoVerdict     string // what to do after login checks that say nothing about the login: no work for the owner
	loginPaused        bool   // its subscription is paused: nobody needs this login now
	unprobedModel      bool   // skipped because its login reported no model list (classModelRefusal): a probe, not a setting, clears it
	mergeProbe         *forgeMergeProbe
}

type dispatchContext struct {
	accountIntakeOverrides map[string]string // hypothetical intake for balance preview
	projectPlacement       map[string]contract.BalanceOnly
	accountPreferences     map[string]contract.BalancePreferenceSetting
	hostIDs                []string                // the ids of hosts in host order
	hosts                  map[string]dispatchHost // registered execution hosts (roles empty)
	persistedSeen          map[string]float64      // database fallback for live liveness checks
	caps                   map[string][]string
	forgeLogins            map[string]*[]contract.ForgeLogin
	sandboxRefused         map[string]bool   // hosts whose last poll carried a failed Antigravity sandbox write probe
	sandboxWait            map[string]string // hosts whose last poll has no result of that probe, and what it says (sandboxProbeWait)
	sandboxProbeSince      map[string]int64  // since timestamp (ms) of non-quota unmeasured/unknown Antigravity sandbox probes
	sandboxProbeUnknown    map[string]bool   // hosts whose current non-quota Antigravity sandbox probe is in state unknown
	readiness              map[string][]contract.HostReadinessEntry
	reviewHarnesses        map[string][]string
	roots                  map[string][]string
	hostPaths              map[string][]string // the named-path observation per host; absent: unknown
	conns                  map[string][]string // git connection names each host reported; absent: unknown
	diskInventory          map[string]*inventorySummary
	loads                  map[string]*hostLoadObservation // latest reported load/CPU/memory per host
	memory                 placementMemory
	running                map[string]int64 // active executions (preparing/running) per host, updated in-pass
	runningAgents          map[string]int64
	updating               map[string]string // pending executor release by host
	justUpdated            map[string]bool   // hosts whose executor changed its version within hostReportAfterUpdate
	appRouteMissingSince   int64             // the App publisher host's gap (hostPollObservationPayload), 0 while it has its route
	accounts               []dispatchAccountRec
	readings               map[string][]Reading
	localReadings          map[string][]Reading
	quotaAliases           map[string]string
	quotaMembers           map[string]string
	answeredProbes         []string                                            // limits probes that had settled before the readings were read, which hold their answers
	settings               map[string]contract.PersonSettings                  // directors’ placement settings, read once per pass
	mergeReadiness         map[string]map[string]map[string]observedForgeCheck // per project, read once per pass
	shares                 *sharesExpiry                                       // the installation shares' end time, read once per pass
}

// spare: the host takes work only when no other host can (intake spare, fleet-people-access.md §7).
func (k *dispatchContext) spare(id string) bool { return deref(k.hosts[id].Intake) == "spare" }

// hostReportAfterUpdate: an updated executor reports its harnesses, forge logins and tools only after its first checks,
// which its first poll does not wait for. Normally that is under 40 seconds after its start; the latest move a missing
// browser caused came 166 seconds after one (23 to 29 December 2026).
const hostReportAfterUpdate = 3 * time.Minute

// hostUpdatingTarget: the version a host is being drained or updated to, "" when it is not; placement refuses it
// (RefusalHostUpdating) and the Hosts publishing route row reads the same answer.
func hostUpdatingTarget(version *string, drain *contract.DrainReport, update mergedUpdate) string {
	upd := update.executor()
	if drain != nil && drain.Fenced && olderVersion(deref(version), drain.Target) {
		return drain.Target
	}
	if upd != nil && upd.State == contract.UpdateStatePending && olderVersion(deref(version), upd.Version) {
		return upd.Version
	}
	return ""
}

func (k *dispatchContext) hostOnline(a *App, id string, now int64) bool {
	return float64(now)-a.placementHostSeen(k.persistedSeen, id) < onlineMs
}

// claudeQuotaModel resolves the version-dependent alias for quota checks without changing the launch model.
func (k *dispatchContext) claudeQuotaModel(host, model string, trial *contract.HarnessCandidate) string {
	if modelKey(model) != "best" {
		return model
	}
	// Version changes flush the observation immediately. The route checks live liveness separately
	// because unchanged polls can extend it beyond the database write interval.
	usesOpus := k.hosts[host].ClaudeBestUsesOpus
	if trial != nil {
		usesOpus = trial.Name == "claude" && harnessrelease.ClaudeBestUsesOpus(trial.Asset.Version)
	}
	if usesOpus {
		return "opus"
	}
	return model
}

// placementHostSeen refreshes liveness only for hosts whose observation was captured.
func (a *App) placementHostSeen(persistedSeen map[string]float64, id string) float64 {
	seen, observed := persistedSeen[id]
	if !observed {
		return 0
	}
	return a.effectiveHostSeen(id, seen)
}

// dispatchHost: the fields dispatch reads of a live execution host record (hostsLive).
type dispatchHost struct {
	ID                 string
	ProjectID          *string
	Holder             *string
	Intake             *string
	MaxConcurrent      *int64
	RescueTaskID       *string
	FleetMaxBytes      *int64
	ClaudeBestUsesOpus bool
	Platform           string
	Version            string
	Harnesses          map[string]struct {
		Allowed *bool `json:"allowed"`
	}
}

// hostSeen: the fields dispatch reads of a host observation.
type hostSeen struct {
	Inventory       *inventorySummary         `json:"inventory"`
	Platform        string                    `json:"platform"`
	Capabilities    []string                  `json:"capabilities"`
	ForgeLogins     *[]contract.ForgeLogin    `json:"forgeLogins"`
	HarnessVersions []contract.HarnessVersion `json:"harnessVersions"`
	GitConnections  *[]string                 `json:"gitConnections"`
	ProjectRoots    *[]string                 `json:"projectRoots"`
	HostPaths       *[]string                 `json:"hostPaths"`
	Load            *hostLoadObservation      `json:"load"`
	Version         *string                   `json:"version"`
	Drain           *contract.DrainReport     `json:"drain"`
	Update          mergedUpdate              `json:"update"`

	AppRouteMissingSince int64 `json:"appRouteMissingSince"`
	VersionSince         int64 `json:"versionSince"`

	AntigravitySandboxProbe        *contract.AntigravitySandboxProbe `json:"antigravitySandboxProbe"`
	AntigravitySandboxProbeCurrent bool                              `json:"antigravitySandboxProbeCurrent"`
	Readiness                      []contract.HostReadinessEntry     `json:"readiness"`
}

func (o hostSeen) reviewerHarnesses() []string {
	if contract.HasCapability(o.Capabilities, contract.ReviewHarnessCapabilitiesV1) {
		return o.Capabilities
	}
	// Previous executors advertise codex as a protocol capability and report installed CLI versions separately.
	var observed []string
	for _, v := range o.HarnessVersions {
		// Only the previous executor's win32 report proves that its Claude placement check passed.
		if v.Harness == reviewClaude && o.Platform != string(contract.PlatformWin32) {
			continue
		}
		if v.Expected != "" && v.Observed != nil && *v.Observed == v.Expected {
			observed = append(observed, v.Harness)
		}
	}
	return observed
}

// dispatchAccountRec: a subscription (managed_account) decoded once for dispatch.
type dispatchAccountRec struct {
	Preference     *contract.BalancePreferenceSetting `json:"preference"`
	ID             string                             `json:"-"`
	ProjectID      *string                            `json:"-"`
	Intake         *string                            `json:"-"`
	Name           *string                            `json:"-"`
	Holder         *string                            `json:"-"`
	Harness        *string                            `json:"-"`
	SwitchPct      *float64                           `json:"switchPct"`
	Take           json.RawMessage                    `json:"take"`
	Bindings       []json.RawMessage                  `json:"bindings"`
	takeProjects   []string
	parsedBindings []accountBinding
}

func loadDispatchContext(q *Request, traceCtx context.Context) (*dispatchContext, error) {
	return loadDispatchContextWithQuota(q, traceCtx, nil)
}

func loadDispatchContextWithQuota(q *Request, traceCtx context.Context, quota *reviewQuotaSnapshot) (_ *dispatchContext, err error) {
	var phaseCtx context.Context
	var phase *obs.Span
	advance := func(name string) {
		phase.End(nil)
		if obs.From(traceCtx) != nil {
			phaseCtx, phase = obs.Start(traceCtx, name, obs.KindInternal)
		}
	}
	defer func() { phase.End(err) }()

	advance("dispatch.context.host-snapshots")
	hs, err := hostsLive(q)
	if err != nil {
		return nil, err
	}
	k := &dispatchContext{hosts: map[string]dispatchHost{}, caps: map[string][]string{}, reviewHarnesses: map[string][]string{}, persistedSeen: map[string]float64{}, roots: map[string][]string{}, conns: map[string][]string{}, loads: map[string]*hostLoadObservation{}, running: map[string]int64{}, runningAgents: map[string]int64{}, updating: map[string]string{}, justUpdated: map[string]bool{}, settings: map[string]contract.PersonSettings{}}
	k.diskInventory = make(map[string]*inventorySummary)
	intermittent := map[string]bool{}
	for _, h := range hs {
		if !h.executes() {
			continue
		}
		v := dispatchHost{ID: h.ID, ProjectID: h.ProjectID, Holder: h.Holder, Intake: h.Intake, MaxConcurrent: h.MaxConcurrent, RescueTaskID: h.RescueTaskID, FleetMaxBytes: h.FleetMaxBytes}
		_ = lenientDecode(h.Harnesses, &v.Harnesses)
		if h.intermittent() {
			intermittent[h.ID] = true
		}
		k.hostIDs = append(k.hostIDs, v.ID)
		k.hosts[v.ID] = v
	}
	hostObservations, err := q.db().HostObservations(q.ctx())
	if err != nil {
		return nil, err
	}
	var floor string
	if len(intermittent) > 0 {
		floor = intermittentExecutorFloor()
	}
	for _, r := range hostObservations {
		var o hostSeen
		if err := lenientDecode(r.Payload, &o); err != nil {
			return nil, err
		}
		k.caps[r.ID] = nonNilStrings(o.Capabilities)
		k.diskInventory[r.ID] = o.Inventory
		if k.forgeLogins == nil {
			k.forgeLogins = map[string]*[]contract.ForgeLogin{}
		}
		k.forgeLogins[r.ID] = o.ForgeLogins
		if r.ID == projectpublisher.Executor {
			k.appRouteMissingSince = o.AppRouteMissingSince
		}
		k.reviewHarnesses[r.ID] = o.reviewerHarnesses()
		k.persistedSeen[r.ID] = timeMs(r.LastSeenAt)
		if o.AntigravitySandboxProbeCurrent && o.AntigravitySandboxProbe.Failed() {
			if k.sandboxRefused == nil {
				k.sandboxRefused = map[string]bool{}
			}
			k.sandboxRefused[r.ID] = true
		}
		if o.AntigravitySandboxProbeCurrent {
			if k.sandboxWait == nil {
				k.sandboxWait = map[string]string{}
			}
			k.sandboxWait[r.ID] = sandboxProbeWait(r.ID, o.AntigravitySandboxProbe)
			if !sandboxQuotaStop(o.AntigravitySandboxProbe) {
				if o.AntigravitySandboxProbe.Unknown() {
					if k.sandboxProbeUnknown == nil {
						k.sandboxProbeUnknown = map[string]bool{}
					}
					k.sandboxProbeUnknown[r.ID] = true
				}
				if since := o.AntigravitySandboxProbe.SinceMs(); since > 0 {
					if k.sandboxProbeSince == nil {
						k.sandboxProbeSince = map[string]int64{}
					}
					k.sandboxProbeSince[r.ID] = since
				}
			}
		}
		if len(o.Readiness) > 0 {
			if k.readiness == nil {
				k.readiness = map[string][]contract.HostReadinessEntry{}
			}
			k.readiness[r.ID] = o.Readiness
		}
		if h, ok := k.hosts[r.ID]; ok {
			h.Platform, h.Version = o.Platform, deref(o.Version)
			h.ClaudeBestUsesOpus = slices.ContainsFunc(o.HarnessVersions, func(v contract.HarnessVersion) bool {
				return v.Harness == "claude" && deref(v.Observed) == v.Expected && harnessrelease.ClaudeBestUsesOpus(v.Expected)
			})
			k.hosts[r.ID] = h
		}
		if v := hostUpdatingTarget(o.Version, o.Drain, o.Update); v != "" {
			k.updating[r.ID] = v
		} else if intermittent[r.ID] && olderVersion(deref(o.Version), floor) {
			k.updating[r.ID] = floor
		}
		k.justUpdated[r.ID] = time.Since(time.UnixMilli(o.VersionSince)) < hostReportAfterUpdate
		if o.GitConnections != nil {
			k.conns[r.ID] = nonNilStrings(*o.GitConnections)
		}
		if o.ProjectRoots != nil {
			k.roots[r.ID] = nonNilStrings(*o.ProjectRoots)
		}
		if o.HostPaths != nil {
			if k.hostPaths == nil {
				k.hostPaths = map[string][]string{}
			}
			k.hostPaths[r.ID] = *o.HostPaths
		}
		if l := q.app.effectiveHostLoad(r.ID, o.Load); l != nil {
			k.loads[r.ID] = l
		}
	}
	for id := range k.hosts {
		if _, ok := k.loads[id]; !ok {
			if l := q.app.effectiveHostLoad(id, nil); l != nil {
				k.loads[id] = l
			}
		}
	}
	advance("dispatch.context.running-counts")
	if err := k.loadRunning(q); err != nil {
		return nil, err
	}
	advance("dispatch.context.memory")
	if err := k.memory.load(q); err != nil {
		return nil, err
	}
	advance("dispatch.context.accounts")
	accountRows, err := q.db().AccountRows(q.ctx())
	if err != nil {
		return nil, err
	}
	accounts := make([]dispatchAccountRec, 0, len(accountRows))
	for _, r := range accountRows {
		var a dispatchAccountRec
		if err := lenientDecode(r.Payload, &a); err != nil {
			return nil, err
		}
		a.ID, a.Name, a.Holder, a.Harness = r.ID, r.Name, r.Holder, r.Harness
		a.ProjectID, a.Intake = r.ProjectID, r.Intake
		a.takeProjects = takeProjectsOf(a.Take)
		a.parsedBindings = bindingsIn(a.Bindings)
		accounts = append(accounts, a)
	}
	k.accounts = accounts
	k.accountPreferences = map[string]contract.BalancePreferenceSetting{}
	for _, a := range accounts {
		if a.Preference != nil {
			k.accountPreferences[a.ID] = *a.Preference
		}
	}

	// Before the readings, so the readings hold the answer of every probe listed here. A probe older than one refresh
	// interval is never reused (requestLimitProbe).
	k.answeredProbes, err = q.db().AccountLimitProbesSettled(q.ctx(), pgtype.Timestamptz{Time: time.Now().Add(-limitRefreshInterval()), Valid: true})
	if err != nil {
		return nil, err
	}

	if quota != nil {
		k.quotaAliases, k.quotaMembers = quota.aliases, quota.members
		k.readings, k.localReadings = quota.readings, quota.localReadings
		return k, nil
	}

	advance("dispatch.context.quota-readings")
	// Read links, proof, and readings on this transaction's connection and snapshot.
	var linksCtx context.Context
	var linkRead *obs.Span
	if phaseCtx != nil {
		linksCtx, linkRead = obs.Start(phaseCtx, "dispatch.context.quota-links", obs.KindInternal)
	}
	links, err := activeQuotaLinksWithTrace(q, linksCtx)
	linkRead.End(err)
	if err != nil {
		return nil, err
	}
	k.quotaAliases, k.quotaMembers = links.aliases, links.members
	k.readings, k.localReadings, err = latestReadingsWithTrace(withTx(q), q.app, links, phaseCtx)
	if err != nil {
		return nil, err
	}
	return k, nil
}

// boundElsewhere: where the usable subscriptions are bound when none is bound to host ("claude-owner on windows"); ""
// when one is bound to host or there are none.
func boundElsewhere(subs []*dispatchAccountRec, host string) string {
	parts := []string{}
	for _, s := range subs {
		hosts := []string{}
		for _, b := range s.parsedBindings {
			if b.HostID == nil {
				continue
			}
			if *b.HostID == host {
				return ""
			}
			if !slices.Contains(hosts, *b.HostID) {
				hosts = append(hosts, *b.HostID)
			}
		}
		if len(hosts) > 0 {
			parts = append(parts, deref(s.Name)+" on "+strings.Join(hosts, ", "))
		}
	}
	return strings.Join(parts, "; ")
}

func nonNilStrings(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

// projectRepo and projectEnvironment: a project's repository and its environment on a host (project settings).
type projectRepo struct {
	ID            string `json:"id"`
	Connection    string `json:"connection"`
	Remote        string `json:"remote"`
	Forge         string `json:"forge,omitempty"`
	Host          string `json:"host,omitempty"`
	DefaultBranch string `json:"defaultBranch,omitempty"`
}

type projectEnvironment struct {
	HostID       string  `json:"hostId"`
	CheckoutPath string  `json:"checkoutPath"`
	Repo         *string `json:"repo"`
}

// runSettings: the project settings dispatch reads.
type runSettings struct {
	AgentSiteAccess *contract.AgentSiteAccess `json:"agentSiteAccess"`
	Execution       *struct {
		Profiles []string `json:"profiles"`
		Forge    bool     `json:"forge"`
		Tools    []string `json:"tools"`
	} `json:"execution"`
	Environments []projectEnvironment `json:"environments"`
	Integration  *struct {
		Mode               string                            `json:"mode"`
		AutoMerge          bool                              `json:"autoMerge"`
		AutoAccept         *bool                             `json:"autoAccept"`
		MergeMethod        string                            `json:"mergeMethod"`
		CiRerun            *contract.PublishingCIRerunPolicy `json:"ciRerun"`
		StaleBaseDays      *int64                            `json:"staleBaseDays"`
		BranchUpdateMethod string                            `json:"branchUpdateMethod"`
	} `json:"integration"`
	Subscriptions []string      `json:"subscriptions"`
	Repos         []projectRepo `json:"repos"`
}

// repoConnection: the git connection of the repository a project runs on a host (its environment's repo, else the
// first repo), as the executor's gitRepo chooses it; empty when that repo declares none.
func repoConnection(repos []projectRepo, cos []projectEnvironment, host string) string {
	var repo *string
	for _, co := range cos {
		if co.HostID == host {
			repo = co.Repo
			break
		}
	}
	for _, r := range repos {
		if repo == nil || r.ID == *repo {
			return r.Connection
		}
	}
	return ""
}

func accountHarness(a dispatchAccountRec) string {
	if deref(a.Harness) != "" {
		return *a.Harness
	}
	return "codex"
}

// placementDefectCode: a defect-class refusal (placement_causes.go) needs a fix rather than time. Passing causes
// (offline, concurrency, overloaded, subscription limit, budget) and intended settings are not defects.
func placementDefectCode(code RefusalCode) bool {
	def, ok := LookupRefusalCause(code)
	return ok && def.Class == ClassDefect
}

// placementDefectWait: every candidate was refused for a defect-class cause, so the run waits for a fix. Any
// candidate refused for another class, or not refused, can still place it with time: no defect wait. No candidate
// at all also needs a fix (as settingsRefuse and the no-candidate agent gap treat it).
func placementDefectWait(cs []*candidate) bool {
	for _, c := range cs {
		if c.Skipped == "" {
			return false
		}
		if code, _ := ClassifyCauseString(c.Cause); !placementDefectCode(code) {
			return false
		}
	}
	return true
}

// staticPlacementRefusals is deliberately narrow. Temporary overload, unavailable
// subscriptions and browser readiness keep their ordinary wait and retry path.
func staticPlacementRefusals(cs []*candidate) bool {
	static := false
	for _, c := range cs {
		if c.Host == "" || c.Skipped == "" || c.Stop || isBrowserWaitCause(c.Cause) {
			return false
		}
		code, _ := ClassifyCauseString(c.Cause)
		switch code {
		case RefusalPlacementOnlyHost, RefusalPlacementOnlySubscription:
			// A host or subscription the project's placement excludes is no route: the allowed routes decide (T-FLT-1142).
		case RefusalHostPathMissing, RefusalHostRoots, RefusalHostRequiredPlatform, RefusalHostTool, RefusalHostCapabilityVersion, RefusalHostReviewCheckout, RefusalHostStartAccess, RefusalHostWorkspaceVersion:
			if c.shareless {
				return false // a zero-share kind waits on its share, whatever else refuses it
			}
			static = true
		default:
			return false
		}
	}
	return static
}

// waitKindOf: the wait reason of a dispatch stall cause (dispatch causes, causeOf).
func waitKindOf(cause string) string {
	switch {
	case strings.HasSuffix(cause, ":disk_budget"):
		return "disk_budget"
	case strings.HasSuffix(cause, ":trust"), strings.HasSuffix(cause, ":holder"), strings.HasSuffix(cause, ":not-taken"), strings.HasPrefix(cause, "budget:"):
		return "permission" // a holder's grant, a take rule or a raised budget
	case strings.HasPrefix(cause, "director:"), strings.HasSuffix(cause, ":not-ready"):
		return "auth" // no subscription of the director, or a login to complete
	}
	return "placement" // offline, paused, roots, placement, limits: Fleet retries
}

// strPtr: a string value (or *string) as an optional field; nil for anything else or "" (strp keeps "").
func strPtr(v any) *string {
	switch s := v.(type) {
	case string:
		if s != "" {
			return &s
		}
	case *string:
		if s != nil && *s != "" {
			return s
		}
	}
	return nil
}

// rawMap and rawList: Fleet-built JSON values as the contract's open fields. nil and empty stay absent (omitempty);
// a profile (agentConfig) is never empty, and the executor reads an absent list as empty. A []byte is JSON text (a
// jsonb column), not a value to encode: encoding it gives a base64 string, which reads as an empty record.
func rawMap(v any) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if v != nil {
		json.Unmarshal(jsonTextOf(v), &m)
	}
	return m
}

func rawList(v any) []json.RawMessage {
	var l []json.RawMessage
	if v != nil {
		json.Unmarshal(jsonTextOf(v), &l)
	}
	return l
}

// jsonTextOf: the JSON text of v; a []byte already is one.
func jsonTextOf(v any) []byte {
	if b, ok := v.([]byte); ok {
		return b
	}
	return jsonBytes(v)
}

// sandboxQuotaStop: the probe has no result because the login's quota is used up.
func sandboxQuotaStop(p *contract.AntigravitySandboxProbe) bool {
	if p == nil {
		return false
	}
	detail := strings.TrimPrefix(deref(p.Detail), contract.AntigravityLegacySandboxPrefix)
	return detail == contract.AntigravityQuotaStop || detail == "provider rejected the turn because quota was reached"
}

// writesUnproven: since when (ms) the write probe of harness's own sandbox has had no result on the host, so that
// placement starts only its read-only runs there. 0 when writing runs start, when the probe failed and in a quota stop.
func (o hostSeen) writesUnproven(harness string) int64 {
	p := o.AntigravitySandboxProbe
	if harness != "antigravity" || contract.HasCapability(o.Capabilities, string(contract.CapabilityAntigravitySandboxWriteV1)) ||
		!o.AntigravitySandboxProbeCurrent || !p.Measuring() && !p.Unknown() || sandboxQuotaStop(p) {
		return 0
	}
	return p.SinceMs()
}

func antigravityNeedsSandboxWrite(agentConfig json.RawMessage) bool {
	if len(agentConfig) == 0 {
		return false
	}
	var cfg struct {
		Settings struct {
			Mode    string `json:"mode"`
			Sandbox bool   `json:"sandbox"`
		} `json:"settings"`
		HarnessSettings struct {
			Antigravity struct {
				Mode    string `json:"mode"`
				Sandbox bool   `json:"sandbox"`
			} `json:"antigravity"`
		} `json:"harnessSettings"`
	}
	if err := json.Unmarshal(agentConfig, &cfg); err != nil {
		return false
	}
	if cfg.Settings.Mode == "accept-edits" && cfg.Settings.Sandbox {
		return true
	}
	return cfg.HarnessSettings.Antigravity.Mode == "accept-edits" && cfg.HarnessSettings.Antigravity.Sandbox
}

// causeOf: a skip reason's stall cause key.
func causeOf(a dispatchAccountRec, host, message string) (RefusalCode, string) {
	switch {
	case strings.Contains(message, "not allowed on host"):
		return RefusalPlacementHarness, "placement:" + host + ":" + deref(a.Harness)
	case strings.Contains(message, "ready binding"):
		if bindingSignInExpired(bindingOn(&a, host), nowMs()) {
			return RefusalReadinessSignInExpired, "subscription:" + a.ID + ":signin-expired"
		}
		return RefusalSubscriptionNotReady, "subscription:" + a.ID + ":not-ready"
	}
	return RefusalSubscriptionRefused, "subscription:" + a.ID + ":refused"
}

// subscriptionPaused: the subscription, or the one whose quota it shares, is paused (as resolveAccount reads it).
func (k *dispatchContext) subscriptionPaused(s *dispatchAccountRec) bool {
	root := quotaAccountID(s.ID, k.quotaAliases)
	return deref(s.Intake) == "paused" || slices.ContainsFunc(k.accounts, func(a dispatchAccountRec) bool {
		return a.ID == root && deref(a.Intake) == "paused"
	})
}

// bindingOn: the subscription's binding on host (the zero binding, which refuses nothing, when it has none).
func bindingOn(s *dispatchAccountRec, host string) accountBinding {
	for _, b := range s.parsedBindings {
		if deref(b.HostID) == host {
			return b
		}
	}
	return accountBinding{}
}

// subOf: the subscription a candidate names, as route decisions record it.
func subOf(a *dispatchAccountRec) *candidateSubscription {
	if a == nil {
		return nil
	}
	return &candidateSubscription{ID: a.ID, Name: a.Name, Holder: a.Holder}
}

// dispatchSpec: an execution's dispatch record (enqueue): where and how it starts.
type dispatchSpec struct {
	DeliveryCheck        *deliveryCheckPlacement `json:"deliveryCheckPlacement,omitempty"`
	VerifyCheckoutOrigin bool                    `json:"verifyCheckoutOrigin,omitempty"`

	EffortOverride   string                 `json:"effortOverride,omitempty"`
	Reviewer         string                 `json:"reviewer,omitempty"`
	ProjectID        *string                `json:"projectId,omitempty"`
	Harness          string                 `json:"harness,omitempty"`
	Host             *string                `json:"host,omitempty"`
	OOMRetry         *oomRetry              `json:"oomRetry,omitempty"`
	AvoidHost        *string                `json:"avoidHost,omitempty"`
	Last             *string                `json:"last,omitempty"`
	LastAccount      *string                `json:"lastAccount,omitempty"`
	LastBinding      *string                `json:"lastBinding,omitempty"`
	Homes            map[string]harnessHome `json:"homes,omitempty"`
	NativeStale      bool                   `json:"nativeStale,omitempty"`
	Account          *string                `json:"account,omitempty"`
	Access           *string                `json:"access,omitempty"`
	Branch           *bool                  `json:"branch,omitempty"`
	WorkspaceKey     *string                `json:"workspaceKey,omitempty"`
	WorkingDirectory *string                `json:"workingDirectory,omitempty"`
	Input            *string                `json:"input,omitempty"`
	Payload          json.RawMessage        `json:"payload,omitempty"`
	rest             recordRest
	nativeFork       bool   // derived from the session for placement only
	reviewRepoPin    string // admission-time reviewer preflight before the session exists
}

func (d *dispatchSpec) UnmarshalJSON(b []byte) error {
	type plain dispatchSpec
	return restDecode(b, (*plain)(d), &d.rest)
}

func (d dispatchSpec) MarshalJSON() ([]byte, error) {
	type plain dispatchSpec
	return restEncode(plain(d), d.rest)
}

type dispatchPayload struct {
	ReviewBundle bool              `json:"reviewBundle"`
	Inputs       json.RawMessage   `json:"inputs"`
	Attachments  []any             `json:"attachments"`
	WebRoute     *string           `json:"webRoute"`
	Skills       []json.RawMessage `json:"skills"`
}

func (d dispatchSpec) payload() dispatchPayload {
	var p dispatchPayload
	if jsonGiven(d.Payload) {
		_ = lenientDecode(d.Payload, &p)
	}
	return p
}

// projectSnapshot: the project as an execution froze it at enqueue (projectContext).
type projectSnapshot struct {
	Settings json.RawMessage `json:"settings"`
	Context  []struct {
		Path string `json:"path"`
		Text string `json:"text"`
	} `json:"context"`
	Revision   json.RawMessage `json:"revision"`
	ContentSha json.RawMessage `json:"contentSha"`
}

// dispatchAgentProfile: the agentConfig fields dispatch reads.
type dispatchAgentProfile struct {
	ID              string          `json:"id"`
	FleetOperations bool            `json:"fleetOperations"`
	Connections     json.RawMessage `json:"connections"`
}

// dispatchExecution: the execution record fields dispatch reads and writes; other fields stay in rest.
type dispatchExecution struct {
	CreatedAt             int64                `json:"createdAt,omitempty"`
	HandoffPlacedAt       int64                `json:"handoffPlacedAt,omitempty"`
	PausedBeforeHandoff   bool                 `json:"pausedBeforeHandoff,omitempty"`
	BrowserRequired       *bool                `json:"browserRequired,omitempty"` // frozen for the placed start, coordinator only
	HomeUpdateWaitSince   *int64               `json:"homeUpdateWaitSince,omitempty"`
	HomeProbeWaitSince    *int64               `json:"homeProbeWaitSince,omitempty"`
	PauseWaitSince        *int64               `json:"pauseWaitSince,omitempty"`  // since when a pause keeps the run on its harness (harnessOut)
	StartWaitSince        *int64               `json:"startWaitSince,omitempty"`  // since when placement finds no route
	StartWaitTold         *bool                `json:"startWaitTold,omitempty"`   // true in the one decision History shows (fleet_activity), false after it
	PlacementDefect       *bool                `json:"placementDefect,omitempty"` // the wait cause is defect-class
	ID                    string               `json:"id"`
	TaskID                *string              `json:"taskId,omitempty"`
	SiteTargetID          string               `json:"siteTargetId,omitempty"` // frozen at queue time (runSiteTarget)
	SiteBinding           *runSiteBinding      `json:"siteBinding,omitempty"`
	SessionID             string               `json:"sessionId,omitempty"`
	ParentExecutionID     *string              `json:"parentExecutionId,omitempty"`
	HostID                *string              `json:"hostId,omitempty"`
	State                 string               `json:"state,omitempty"`
	StopRequested         *bool                `json:"stopRequested,omitempty"`
	StopDetail            string               `json:"stopDetail,omitempty"`
	WaitReason            *string              `json:"waitReason,omitempty"`
	WaitDetail            *string              `json:"waitDetail,omitempty"`
	QuotaWait             *dispatchQuotaWait   `json:"dispatchQuotaWait,omitempty"`
	PlacementWait         *placementWait       `json:"dispatchPlacementWait,omitempty"`
	HostRefusals          map[string]string    `json:"dispatchHostRefusals,omitempty"` // host -> its refusals while placement waits (hosts_list "refuses starts")
	DeliveryID            string               `json:"deliveryId,omitempty"`
	DirectedBy            *string              `json:"directedBy,omitempty"`
	TakenFrom             json.RawMessage      `json:"takenFrom,omitempty"`
	Model                 string               `json:"model,omitempty"`
	Effort                json.RawMessage      `json:"effort,omitempty"`
	AgentConfig           json.RawMessage      `json:"agentConfig,omitempty"`
	ProjectSnapshot       json.RawMessage      `json:"projectSnapshot,omitempty"`
	WorkspaceSnapshot     json.RawMessage      `json:"workspaceSnapshot,omitempty"`
	Dispatch              *dispatchSpec        `json:"dispatch,omitempty"`
	PipelineRunID         *string              `json:"pipelineRunId,omitempty"`
	PipelineStepID        *string              `json:"pipelineStepId,omitempty"`
	ExperimentID          *string              `json:"experimentId,omitempty"`
	StepPublishes         bool                 `json:"stepPublishes,omitempty"`
	RequestedAccount      json.RawMessage      `json:"requestedAccount,omitempty"`
	EffectiveAccount      json.RawMessage      `json:"effectiveAccount,omitempty"`
	ConnectionsRefused    []string             `json:"connectionsRefused,omitempty"`
	ContinuationKey       string               `json:"continuationKey,omitempty"`
	MessageSender         string               `json:"messageSender,omitempty"`
	MessageSenderProject  string               `json:"messageSenderProject,omitempty"`
	AutomationSource      string               `json:"automationSource,omitempty"`
	LaunchTriggerID       string               `json:"launchTriggerId,omitempty"`
	ForkOfNativeSessionID string               `json:"forkOfNativeSessionId,omitempty"`
	HandoffID             string               `json:"handoffId,omitempty"`
	FreshContext          bool                 `json:"freshReviewContext,omitempty"`
	YieldsToOwnerInput    bool                 `json:"yieldsToOwnerInput,omitempty"`
	AutomaticStart        bool                 `json:"automaticStart,omitempty"`
	NativeResumeOf        string               `json:"nativeResumeOf,omitempty"`
	BotContext            *botExecutionContext `json:"botContext,omitempty"`
	rest                  recordRest
	// requireProbedModels marks a ranking trial of one standard coding tier candidate (rankModelTier), where an unprobed
	// Antigravity login is skipped (classModelRefusal); never stored.
	requireProbedModels bool
	taskPlacement       *contract.TaskPlacement         // read from the task on every ranking, never stored on the run
	environmentBlockers []db.TaskEnvironmentBlockersRow // task-scoped placement evidence, never stored on the queued run
	postgreSQLFixture   bool
	hostTools           []string
	avoidBotHost        string // preferOtherBotHost's second ranking
	switchedFromHost    string // previous host when bindModelCandidate switched a class-backed continuation's harness
	switchedFromHarness string // previous harness when bindModelCandidate switched a class-backed continuation's harness
}

func (e *dispatchExecution) UnmarshalJSON(b []byte) error {
	type plain dispatchExecution
	return restDecode(b, (*plain)(e), &e.rest)
}

func (e dispatchExecution) MarshalJSON() ([]byte, error) {
	type plain dispatchExecution
	return restEncode(plain(e), e.rest)
}

func (e *dispatchExecution) projectID() *string {
	if e.Dispatch == nil {
		return nil
	}
	return e.Dispatch.ProjectID
}

// raisePlacementDefects raises a Problem for each defect a skipped candidate
// has shown for the whole persistence window. The observation is marked opened
// only after the raise commits: a rolled-back pass raises it again next time.
func (a *App) raisePlacementDefects(q *Request, cs []*candidate, projectID string, now time.Time, autoReview ...bool) {
	if a.defectProducer == nil {
		return
	}
	autoSpare := len(autoReview) > 0 && autoReviewSpared(cs, autoReview[0])
	for _, c := range cs {
		if c.Skipped == "" {
			continue
		}
		if code, res := ClassifyCauseString(c.Cause); code != "" {
			if code == RefusalHostReviewCheckout && c.outsideRoute {
				continue
			}
			// One project's checkout: a start of other work on the host is no evidence about it (P-4742).
			if (code == RefusalHostReviewCheckout || code == RefusalHostRoots) && c.checkoutScope != "" {
				res = c.checkoutScope
			}
			if autoSpare && code == RefusalHostReviewHarness || code == RefusalSubscriptionNotReady && c.loginPaused {
				continue
			}
			// Refusals during a login recheck count towards the window, so a second failure is reported without a new wait.
			// A run with no other route is reported by subscription-stall meanwhile.
			if p := a.defectProducer.Observe(now, res, code, c.Skipped, projectID, c.loginNoVerdict); p != nil && !c.loginRecheck {
				if err := problemRaise(q, "placement-defect", *p); err != nil {
					log.Printf("placement defect raise %s: %v", p.Cause, err)
				} else {
					afterCommit(q, func() { a.defectProducer.MarkOpened(*p) })
				}
			}
		}
	}
}

// autoReviewSpared: an Auto review is satisfied by any allowed route, so a harness a host does not offer is not an
// install defect while another candidate is free or waits only on time (a passing cause). A route barred by an intended
// setting (allowlist, trust, authority) cannot place, so it spares nothing. An explicit harness keeps the Problem.
func autoReviewSpared(cs []*candidate, auto bool) bool {
	if !auto {
		return false
	}
	for _, c := range cs {
		if c.Skipped == "" {
			return true
		}
		if code, _ := ClassifyCauseString(c.Cause); code != "" {
			if def, ok := LookupRefusalCause(code); ok && def.Class == ClassPassing {
				return true
			}
		}
	}
	return false
}

// A confirmed App route clears its publishing defect even when another host wins placement.
func (a *App) clearAppPublishingDefect(q *Request, host, projectID string) {
	cause := defectProblemCause("host:"+host, RefusalHostForge)
	if a.defectProducer == nil || !txWrites(q.tx) {
		return
	}
	if !a.defectProducer.observedForProject(cause, projectID) {
		return
	}
	// The Problem can already be committed while its MarkOpened callback is pending.
	problem, err := q.db().ProblemOpenByCause(q.ctx(), cause)
	if err == nil {
		if deref(problem.ProjectID) != projectID {
			return
		}
		err = problemsCloseIDsWithNote(q, []string{problem.ID}, "cleared", "GitHub App publishing route ready on "+host)
	} else if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	if err != nil {
		log.Printf("placement defect close %s: %v", cause, err)
		return
	}
	afterCommit(q, func() { a.defectProducer.forgetCause(cause) })
}

// clearPlacementDefects closes the placement-defect Problems of a resource that
// now passes. Candidate ranking also runs inside read-only views (balance_view),
// which cannot close a Problem: they keep the observation so the next
// write-side dispatch pass closes it. The observation is dropped only after the
// close commits, so a rolled-back pass leaves it for the next one.
func (a *App) clearPlacementDefects(q *Request, resource, reason string) {
	if a.defectProducer == nil || !txWrites(q.tx) {
		return
	}
	causes := a.defectProducer.OpenedCauses(resource)
	// Starts that skip publishing cannot establish recovery of Fleet's App route.
	var excludedCause string
	appForgeCause := defectProblemCause(resource, RefusalHostForge)
	if a.defectProducer.observedForProject(appForgeCause, "fleet") {
		excludedCause = appForgeCause
		causes = slices.DeleteFunc(causes, func(cause string) bool { return cause == excludedCause })
	}
	if len(causes) > 0 {
		if err := problemsCloseOf(q, db.ProblemsOpenOfParams{Causes: causes}, reason); err != nil {
			log.Printf("placement defects close on %s: %v", resource, err)
			return
		}
	}
	afterCommit(q, func() { a.defectProducer.ClearResource(resource, excludedCause) })
}

// rankFixedCandidates applies subscription and host placement for one resolved harness and model.
func (a *App) rankFixedCandidates(q *Request, e *dispatchExecution, k *dispatchContext) ([]*candidate, error) {
	var x dispatchSpec
	if e.Dispatch != nil {
		x = *e.Dispatch
	}
	dir := deref(e.DirectedBy)
	projectID := x.ProjectID
	harness := x.Harness
	x.selectHarness(harness)
	home, spare := botHosts(e)
	if home != "" { // the bot's hosts decide, not a host the run names or its last turn used
		x.Host, x.Last, x.LastAccount, x.LastBinding = nil, nil, nil, nil
	}
	prof, _ := profileOf(e.AgentConfig)
	named := func(v string) func(*dispatchAccountRec) bool {
		return func(s *dispatchAccountRec) bool {
			if s.ID == v || (s.Name != nil && *s.Name == v) {
				return true
			}
			for _, b := range s.parsedBindings {
				if b.Binding != nil && *b.Binding == v {
					return true
				}
			}
			return false
		}
	}
	find := func(list []dispatchAccountRec, f func(*dispatchAccountRec) bool) *dispatchAccountRec {
		for i := range list {
			if f(&list[i]) {
				return &list[i]
			}
		}
		return nil
	}
	var settings runSettings
	var snapSettings json.RawMessage
	if jsonGiven(e.ProjectSnapshot) {
		var snap projectSnapshot
		_ = lenientDecode(e.ProjectSnapshot, &snap)
		snapSettings = snap.Settings
	}
	var queuedSettings rawObject // the effective settings the run was queued under (projectSnapshotOf), else live
	if jsonIsObject(snapSettings) {
		_ = lenientDecode(snapSettings, &settings)
		queuedSettings = withResolvedRoles(q, recOf(snapSettings))
	} else if projectID != nil {
		queuedSettings = projectSettingsOf(q, *projectID)
		_ = lenientDecode(jsonBytes(queuedSettings), &settings)
	}
	startRepo, siteTargetID, sessionRole := x.reviewRepoPin, e.SiteTargetID, ""
	scopedReviewCheckout := startRepo != ""
	writerRequiresOrigin := jsonGiven(x.rest[taskWriterRepositoryField])
	var pinErr error
	x.nativeFork = e.ForkOfNativeSessionID != ""
	// A run without a shell or file tools takes no checkout: no repository or checkout fact refuses it a host.
	noCheckout := contract.RunsWithoutCheckout(harness, e.AgentConfig)
	if noCheckout {
		startRepo, scopedReviewCheckout, writerRequiresOrigin = "", false, false
		x.VerifyCheckoutOrigin, x.WorkingDirectory = false, nil
	}
	needsBrowser := false
	needsProductionCapture := e.SiteBinding != nil && e.SiteBinding.Capture
	diskExempt := e.BotContext != nil && e.BotContext.ProblemsDuty || e.NativeResumeOf != "" ||
		e.AutomationSource == "builtin:wake" || x.OOMRetry != nil
	effectiveAccess, effectiveReviewer := deref(x.Access), x.Reviewer
	reviewSkipsTaskBrowser := reviewSkipsTaskBrowserNeed(x.Reviewer, "", deref(x.Access), x.Branch, "", false)
	if e.SessionID != "" {
		if liveSess, serr := dispatchSessionByID(q, e.SessionID); serr == nil {
			diskExempt = diskExempt || liveSess.ReviewRecovery != nil
			siteTargetID, sessionRole = firstString(e.SiteTargetID, liveSess.SiteTargetID), deref(liveSess.Role)
			effectiveAccess = firstString(deref(x.Access), deref(liveSess.Access))
			effectiveReviewer = firstString(x.Reviewer, liveSess.ReviewChoice)
			reviewSkipsTaskBrowser = reviewSkipsTaskBrowserNeed(
				effectiveReviewer,
				sessionRole,
				effectiveAccess,
				firstBoolPtr(x.Branch, liveSess.Branch),
				liveSess.ReviewHead,
				liveSess.ReviewRecovery != nil,
			)
			// An unresolvable task repository is a placement refusal on every host (and a 409 in startCommand).
			design := fleetDesigner(deref(projectID), prof.ID)
			if !noCheckout {
				startRepo, pinErr = dispatchRepoPin(q, liveSess, design)
			}
			if var409 := (*HTTPError)(nil); pinErr != nil && !(errors.As(pinErr, &var409) && var409.Code == 409) {
				return nil, pinErr // a failed read is the run's error, not a host refusal
			}
			scopedReviewCheckout = startRepo != "" && liveSess.ReviewHead != "" && liveSess.ReviewRecovery == nil
			// A bound writer, or one startCommand binds now, starts only where the executor verifies its origin.
			writerRequiresOrigin = !noCheckout && (writerRequiresOrigin || writerVerifiesOrigin(q, deref(projectID), liveSess, design))
			x.nativeFork = x.nativeFork || liveSess.ForkNativeSessionID != ""
			// An older continuation can carry its home in Host as well as Last.
			// The session's explicit host and step or trial overrides remain pins.
			if !x.nativeFork && e.TaskID != nil && e.PipelineRunID == nil && e.ExperimentID == nil &&
				x.Reviewer == "" && deref(x.WorkspaceKey) == "" && deref(x.WorkingDirectory) == "" &&
				deref(x.Host) != "" && sameText(x.Host, x.Last) && liveSess.row.HostID == nil {
				x.Host = nil
			}
		}
	}
	requiredHost := ""
	if p := e.taskPlacement; p != nil {
		if !taskModelMatches(p, harness, e.Model) {
			return taskPlacementWait(p, fmt.Sprintf("The %s profile runs %q on %q. Use a compatible profile or edit the held task.", firstString(sessionRole, prof.ID), e.Model, harness)), nil
		}
		if p.HostId != nil {
			required := *p.HostId
			if pin := deref(x.Host); pin != "" && pin != required {
				return taskPlacementWait(p, fmt.Sprintf("The session or step pins host %q. Continue from a compatible session or edit the held task.", pin)), nil
			}
			if last := deref(x.Last); last != "" && last != required &&
				(x.nativeFork || deref(x.WorkspaceKey) != "" || deref(x.WorkingDirectory) != "") {
				return taskPlacementWait(p, fmt.Sprintf("The retained workspace or native fork is bound to %q. Continue from a compatible session or edit the held task.", last)), nil
			}
			requiredHost = required
		}
	}
	// A task run whose task declares the browser needs it as much as a session that names a site target (T-FLT-1130).
	// Detached, read-only code reviewers do not inherit the task's browser requirement; an explicit siteTargetId still applies.
	needsBrowser = needsBrowser || siteTargetID != "" || !reviewSkipsTaskBrowser && taskNeedsBrowser(q, e.TaskID, ambientSiteAccess(deref(projectID), settings.AgentSiteAccess))
	needsWebBuild := taskNeedsWebBuild(q, projectID, e.TaskID, noCheckout, effectiveAccess, effectiveReviewer, sessionRole, reviewSkipsTaskBrowser)
	weightHeadroom := prof.ID == "coding-worker" && x.Reviewer == "" && deref(x.Host) == "" &&
		deref(x.Last) == "" && len(x.Homes) == 0 && e.ForkOfNativeSessionID == "" &&
		deref(x.WorkspaceKey) == "" && deref(x.WorkingDirectory) == ""
	effort, _ := jsonText(e.Effort)
	order := []string{}
	pinnedHost := firstString(deref(x.Host), requiredHost)
	if pinnedHost != "" {
		order = []string{pinnedHost}
	} else {
		for _, id := range append([]string{a.hostID}, k.hostIDs...) {
			if _, ok := k.hosts[id]; ok && !inList(order, id) {
				order = append(order, id)
			}
		}
	}
	primaryRepoID := ""
	if len(settings.Repos) > 0 {
		primaryRepoID = settings.Repos[0].ID
	}
	// The project as the run sees it, before a pin narrows it to one repository.
	environments, repoCount := settings.Environments, len(settings.Repos)
	if startRepo != "" {
		// Pin placement to the closed change's exact repository and compatible environments so host checkout,
		// git connection, and forge checks all evaluate the same repository.
		pinRepoSettings(&settings, startRepo, !scopedReviewCheckout || len(settings.Repos) == 1)
	}
	// A start that verifies its checkout origin compares it with exactly one repository (restrictRepoCheckout).
	originRepoMissing := (x.VerifyCheckoutOrigin || writerRequiresOrigin) && len(settings.Repos) != 1
	only, err := k.projectOnly(q, deref(projectID))
	if err != nil {
		return nil, err
	}
	requirements := settings.Execution
	design := fleetDesigner(deref(projectID), prof.ID)
	if design || requirements != nil && len(requirements.Profiles) > 0 && !slices.Contains(requirements.Profiles, prof.ID) {
		requirements = nil
	}
	worker := workerStart(sessionRole, prof.ID, queuedSettings)
	// A start that verifies its checkout origin needs a configured checkout of its repository on the host, the one
	// startCommand restricts the payload to (restrictTaskCheckout): placement never picks a host start then refuses.
	needsCheckout := !noCheckout && len(settings.Repos) != 0 && (x.Reviewer != "" || startRepo != "" || worker || x.VerifyCheckoutOrigin || writerRequiresOrigin)
	devEnvironment := recOf(recOf(snapSettings)["execution"])["environment"]
	if noCheckout { // publishing and the project dev environment both work in a worktree
		devEnvironment = nil
		if requirements != nil {
			r := *requirements
			r.Forge, requirements = false, &r
		}
	}
	needsEnvironment := needsCheckout || requirements != nil && (requirements.Forge && publishes(e) || jsonIsObject(devEnvironment))
	// The start gate holds the first run of work that may write code. Reviews, later runs, read-only runs and bots'
	// own runs (they repair projects) start always.
	var gate readinessGate
	if deref(projectID) != "" {
		if gate, err = storedReadinessGate(q, *projectID); err != nil {
			return nil, err
		}
	}
	gated := gate.ReadyAt > 0 && !noCheckout && deref(x.Access) != "read" && x.Reviewer == "" && sessionRole != "reviewer" &&
		deref(x.Last) == "" && len(x.Homes) == 0 && !botOwnRun(e)
	if gated && deref(e.TaskID) != "" {
		started, err := q.db().DispTaskStarted(q.ctx(), e.TaskID)
		if err != nil {
			return nil, err
		}
		gated = !started
	}
	var projectReadinessWaits map[string]bool
	// A project that was never ready keeps the older hold on a pending or failed check of changed settings.
	if gate.ReadyAt == 0 && deref(projectID) != "" && needsEnvironment && len(settings.Environments) != 0 {
		projectReadinessWaits, err = projectReadinessPlacementWaits(q, *projectID, queuedSettings)
		if err != nil {
			return nil, err
		}
	}

	var permissionProblems map[string]string
	var mergeReadiness map[string]map[string]observedForgeCheck
	needsMergeReadiness := requirements != nil && requirements.Forge && publishes(e) && deref(projectID) != "" &&
		settings.Integration != nil && settings.Integration.Mode == "pr" && settings.Integration.AutoMerge
	if needsMergeReadiness {
		var err error
		permissionProblems, err = projectMergePermissionProblems(q, *projectID)
		if err != nil {
			return nil, err
		}
		var read bool
		if mergeReadiness, read = k.mergeReadiness[*projectID]; !read {
			if mergeReadiness, err = projectMergeReadiness(q, *projectID); err != nil {
				return nil, err
			}
			if k.mergeReadiness == nil {
				k.mergeReadiness = map[string]map[string]map[string]observedForgeCheck{}
			}
			k.mergeReadiness[*projectID] = mergeReadiness
		}
	}
	needsBrowserGrant := !design && requirements != nil && projectNeedsBrowserGrant(deref(projectID), settings)
	var browserRefusals map[string]time.Time
	if needsBrowserGrant {
		if browserRefusals, err = browserGrantRefusals(q, *projectID); err != nil {
			return nil, err
		}
	}
	cos := settings.Environments
	// A run queued before the project's environments changed judges the old ones: no evidence about today's.
	currentEnvironments := sync.OnceValue(func() bool {
		var live runSettings
		_ = lenientDecode(jsonBytes(projectSettingsOf(q, deref(projectID))), &live)
		return reflect.DeepEqual(live.Environments, environments)
	})
	accounts := []dispatchAccountRec{}
	for _, s := range k.accounts {
		if accountHarness(s) == harness {
			accounts = append(accounts, s)
		}
	}
	out := []*candidate{}
	routes, err := routeStates(q)
	if err != nil {
		return nil, err
	}
	var subs []*dispatchAccountRec
	var requested *dispatchAccountRec
	if account := deref(x.Account); account != "" {
		requested = find(k.accounts, named(account))
	}
	// An experiment measures the named subscription; falling back would change its trial cell.
	trialPin := deref(x.Account) != "" && deref(e.ExperimentID) != ""
	ranks := map[*dispatchAccountRec]subscriptionRank{}
	var ranked []*dispatchAccountRec
	if requested != nil && accountHarness(*requested) == harness {
		subs = append(subs, requested)
		ranks[requested] = subscriptionRank{tier: -1}
	}
	if deref(x.Account) != "" && (len(subs) == 0 || !slices.ContainsFunc(order, func(host string) bool {
		return slices.ContainsFunc(requested.parsedBindings, func(b accountBinding) bool { return deref(b.HostID) == host })
	})) {
		host := a.hostID
		if len(order) > 0 {
			host = order[0]
		}
		c := &candidate{Harness: harness, Model: e.Model, Effort: optStr(effort), Host: host, Warnings: []string{},
			subscriptionRank: subscriptionRank{tier: -1}}
		skipCandidate(c, RefusalSubscriptionNotReady, "subscription:"+*x.Account+":not-ready", "Subscription "+*x.Account+" is unavailable")
		if requested != nil {
			c.Subscription, c.loginPaused = subOf(requested), k.subscriptionPaused(requested)
			skipCandidate(c, RefusalSubscriptionNotReady, "subscription:"+requested.ID+":not-ready", "Selected account has no observed ready binding on this host")
			if accountHarness(*requested) != harness {
				skipCandidate(c, RefusalSubscriptionHarness, "subscription:"+requested.ID+":harness", fmt.Sprintf("%s is a %s subscription, not %s", deref(requested.Name), accountHarness(*requested), harness))
			}
		}
		out = append(out, c)
	}
	list := nonNilStrings(settings.Subscriptions)
	position := func(s *dispatchAccountRec) int {
		if i := slices.Index(list, deref(s.Name)); i >= 0 {
			return i
		}
		if i := slices.Index(list, s.ID); i >= 0 {
			return i
		}
		return len(list)
	}
	if !trialPin {
		// Automatic placement includes owner-held subscriptions for full-access directors.
		// Another holder’s subscription needs a take rule for this project.
		p, owner := q.peopleSnapshot().person(dir), ownerEmail(q)
		loanKinds := map[*dispatchAccountRec]int{}
		var borrowed []*dispatchAccountRec
		full := p != nil && fullAccess(p)
		mine := func(s *dispatchAccountRec) bool {
			return sameText(s.Holder, e.DirectedBy) || full && s.Holder != nil && *s.Holder == owner || projectID != nil && inList(s.takeProjects, *projectID)
		}
		weight := func(s *dispatchAccountRec) int {
			w := position(s)
			if !sameText(s.Holder, e.DirectedBy) {
				w += 1000000
			}
			return w
		}
		ranked = []*dispatchAccountRec{}
		for i := range accounts {
			if mine(&accounts[i]) {
				ranked = append(ranked, &accounts[i])
			}
		}
		sort.SliceStable(ranked, func(i, j int) bool { return weight(ranked[i]) < weight(ranked[j]) })
		// Share-based task work borrows a ready subscription of the same kind when the director has none: the project's
		// listed subscriptions first, then the installation owner's. Each ranks after every route the director may use.
		lend, _, err := a.lendingAllowed(q, e, k, deref(x.Host) != "" || x.Reviewer != "")
		if err != nil {
			return nil, err
		}
		if string(e.rest["loanProbedModels"]) == "true" && !e.requireProbedModels {
			probed := *e // a replaced loan keeps the model-list check of the tier it was first placed through
			probed.requireProbedModels = true
			e = &probed
		}
		if lend {
			var loans []*dispatchAccountRec
			for i := range accounts {
				s := &accounts[i]
				if mine(s) || accountHarness(*s) != harness || deref(s.Holder) == "" {
					continue
				}
				switch {
				case position(s) < len(list):
					loanKinds[s] = 1
				case *s.Holder == owner:
					loanKinds[s] = 2
				default:
					continue
				}
				loans = append(loans, s)
			}
			sort.SliceStable(loans, func(i, j int) bool {
				if loanKinds[loans[i]] != loanKinds[loans[j]] {
					return loanKinds[loans[i]] < loanKinds[loans[j]]
				}
				return position(loans[i]) < position(loans[j])
			})
			borrowed = loans
		}
		var def *dispatchAccountRec
		if harness == "codex" && defaultAccountBinding() != "" {
			def = find(accounts, named(defaultAccountBinding()))
		}
		useDef := def != nil && mine(def)
		if useDef && (requested == nil || def.ID != requested.ID) {
			subs = append(subs, def)
			ranks[def] = subscriptionRank{tier: 0}
		}
		for _, s := range append(slices.Clone(ranked), borrowed...) {
			if (!useDef || s.ID != def.ID) && (requested == nil || s.ID != requested.ID) {
				subs = append(subs, s)
				ranks[s] = subscriptionRank{tier: 1, loan: loanKinds[s]}
			}
		}
		if !useDef && !pinsTrial(e) { // a host's own login names no subscription, so it can be one that is paused
			subs = append(subs, nil)
			ranks[nil] = subscriptionRank{tier: 2}
		}
	}
	unmanagedHome := deref(x.Last) != "" && x.LastAccount == nil && !slices.Contains(subs, nil) && !trialPin
	if unmanagedHome {
		subs = append(subs, nil)
	}
	dp := x.payload()
	// Named paths place only a work run's first start: a review and a later turn of a conversation only quote them.
	var taskPaths []string
	if x.Reviewer == "" && deref(x.Last) == "" && len(x.Homes) == 0 {
		granted := grantedFolders(q, deref(x.ProjectID), deref(e.DirectedBy))
		taskPaths = taskNamedPaths(taskPathText(q, e, deref(x.Input)), granted...)
	}
	var shipped []string
	for _, a := range dp.Attachments {
		m, _ := asT[messageAttachment](a)
		shipped = append(shipped, pathBase(m.Name))
	}
	limitNow, limitInterval := nowMs(), limitRefreshInterval()
	anyWebBuildProven := needsWebBuild && anyWebBuildReady(a, k, order, cos, deref(projectID), harness, limitNow)
	var publisherWait RefusalCode
	switch {
	case k.hosts[projectpublisher.Executor].ID == "" || !k.hostOnline(a, projectpublisher.Executor, limitNow):
		publisherWait = RefusalHostOffline
	case k.updating[projectpublisher.Executor] != "":
		publisherWait = RefusalHostUpdating
	case k.appRouteMissingSince != 0 && limitNow-k.appRouteMissingSince < PlacementDefectWindow.Milliseconds():
		// A starting executor reports no App route until its first App check answers (P-4681): a short gap is a passing
		// wait like an update, and only one that lasts is a missing route.
		publisherWait = RefusalHostUpdating
	}
	appReady := publisherWait == "" &&
		publishingAppExecutorReady(k.caps[projectpublisher.Executor]) &&
		publishingAppLoginAvailable(k.forgeLogins[projectpublisher.Executor]) &&
		hostHolderAllowsProject(q, deref(k.hosts[projectpublisher.Executor].Holder), deref(projectID))
	drains, err := blockedHostProjects(q, deref(projectID), order)
	if err != nil {
		return nil, err
	}
	trusted := map[string]bool{}
	for _, s := range subs {
		for _, id := range order {
			if s == nil && unmanagedHome && id != deref(x.Last) {
				continue
			}
			hv, ok := k.hosts[id]
			if s != nil {
				bound := false
				for _, b := range s.parsedBindings {
					if b.HostID != nil && *b.HostID == id {
						bound = true
					}
				}
				if !bound {
					continue
				}
			}
			c := &candidate{Harness: harness, Model: e.Model, Effort: optStr(effort), Subscription: subOf(s), Host: id, Warnings: []string{}}
			c.subscriptionRank = ranks[s]
			c.subscriptionRank.spare = k.spare(id)
			if s != nil && c.subscriptionRank.loan > 0 {
				kind := map[int]string{1: "project", 2: "installation"}[c.subscriptionRank.loan]
				c.Loan = &candidateLoan{Payer: deref(s.Holder), Director: dir, Reason: fmt.Sprintf("%s has no ready %s subscription; borrowed from the %s's %s", dir, harness, kind, deref(s.Holder))}
			}
			out = append(out, c)
			c.browserNeeded = needsBrowser
			if projectID != nil {
				// A run that asks for more than any checkout of the project has its own defect: a run that asks for less
				// passes while it is still refused.
				c.checkoutScope = "host:" + id + ":project:" + *projectID
				dir := deref(x.WorkingDirectory)
				verified := dir != "" && (x.VerifyCheckoutOrigin || writerRequiresOrigin)
				if len(settings.Repos) > 0 && (verified || repoCount > 1 && (x.Reviewer != "" || startRepo != "")) {
					c.checkoutScope += ":repo:" + settings.Repos[0].ID
				}
				if dir != "" {
					c.checkoutScope += ":dir:" + dir
				}
			}
			skip := func(code RefusalCode, reason, cause string) {
				if k.justUpdated[id] && refusalRegistry[code].Reported {
					code, reason, cause = RefusalHostUpdating, id+" was just updated and has not reported yet all that it can do", "host:"+id+":updating"
				}
				skipCandidate(c, code, cause, reason)
			}
			if state := drains[id]; state != "" {
				skip(RefusalHostPreparation, "Project host binding is "+state+" on "+id, "host:"+id+":project-drain")
				continue
			}
			if !placementHostAllowed(only, id) {
				skip(RefusalPlacementOnlyHost, "Project placement excludes "+id, "placement:only:host")
				continue
			}
			if len(list) > 0 && (s == nil || position(s) == len(list)) || !placementSubscriptionAllowed(only, s, k.quotaAliases) {
				skip(RefusalPlacementOnlySubscription, "Project placement excludes this subscription", "placement:only:subscription")
				continue
			}
			if home != "" && id != home && id != spare {
				skip(RefusalPlacementOnlyHost, "This bot runs on "+home+" or its spare", "placement:only:host")
				continue
			}
			if id == deref(x.AvoidHost) {
				skip(RefusalHostAvoided, "This retry avoids "+id, "host:"+id+":avoided")
				continue
			}
			if !ok {
				skip(RefusalHostOffline, id+" is offline", "host:"+id+":offline")
				continue
			}
			if x.DeliveryCheck != nil {
				if code, reason, cause := x.DeliveryCheck.refusal(hv, k.caps[id]); code != "" {
					skip(code, reason, cause)
					continue
				}
			}
			if code, reason, cause := environmentHostRefusal(e.environmentBlockers, id, hv.Platform); code != "" {
				skip(code, reason, cause)
				continue
			}
			if e.postgreSQLFixture {
				if code, reason, cause := postgreSQLFixtureRefusal(id, hv.Platform, k.caps[id]); code != "" {
					skip(code, reason, cause)
					continue
				}
			}
			if design && !fleetDesignPlatformAllowed(hv.Platform) {
				skip(RefusalHostDesignPlatform, "Fleet Design requires a Linux executor", "host:"+id+":design-platform")
				continue
			}
			if p, bad := hostPathSkip(taskPaths, shipped, hv.Platform, k.hostPaths[id]); bad {
				skip(RefusalHostPathMissing, "The task names "+p+", which "+id+" does not have; run it where it exists or attach its data", "host:"+id+":path-missing")
				continue
			}
			if len(permissionProblems) > 0 {
				if problem := mergePermissionBlock(permissionProblems, deref(projectID), settings, id); problem != "" {
					skip(RefusalForgePermissionDenied, contract.ForgePermissionDenied+": see "+problem, contract.ForgePermissionDenied)
					continue
				}
			}
			if len(mergeReadiness) > 0 {
				if reason := mergeReadinessBlock(mergeReadiness, settings, id); reason != "" {
					skip(RefusalForgePermissionDenied, reason+". Recheck project readiness after updating access", contract.ForgePermissionDenied)
					continue
				}
				a.clearPlacementDefects(q, "forge", "forge readiness passed")
			}
			if projectID != nil && needsEnvironment && hostLacksEnvironment(cos, id) {
				// Judge route membership before repository pinning. A declared host missing the requested repo can be a defect.
				c.outsideRoute = pinnedHost == "" && home == "" && len(environments) != 0 && hostLacksEnvironment(environments, id)
				skip(RefusalHostReviewCheckout, id+" has no environment for project "+*projectID, missingProjectEnvironmentCause(id))
				continue
			}
			if reason := gate.holds(id); gated && reason != "" {
				skip(RefusalHostPreparation, reason, "host:"+id+":preparation")
				continue
			}
			if projectReadinessWaits[id] {
				skip(RefusalHostPreparation, "Waiting for project readiness verification on "+id, "host:"+id+":preparation")
				continue
			}

			if requirements != nil && requirements.Forge && publishes(e) {
				ref, _ := forgeSelectedRepoRef(settings, id)
				code, reason, appRouteReady := hostProjectPublishingRefusal(k.caps[id], settings, id, appReady && projectpublisher.Serves(deref(projectID), ref), publisherWait)
				if code != "" {
					cause := "host:" + id + ":forge"
					switch code {
					case RefusalHostOffline:
						cause = "host:" + projectpublisher.Executor + ":offline"
					case RefusalHostUpdating:
						cause = "host:" + projectpublisher.Executor + ":updating"
					}
					skip(code, reason, cause)
					continue
				}
				if appRouteReady {
					a.clearAppPublishingDefect(q, id, deref(projectID))
				}
			}
			if needsMergeReadiness {
				probe := mergeReadinessRoute(settings, id)
				if probe != nil && mergeReadiness[probe.host][probe.target].Target == "" {
					c.mergeProbe = probe
				}
			}
			var tools []string
			if design {
				tools = fleetDesignTools
			} else if requirements != nil {
				tools = requirements.Tools
			}
			tools = slices.Concat(tools, e.hostTools)
			missingTool := ""
			for _, tool := range tools {
				// Agent site access is advisory: a run that needs the browser is checked below (browserPlacementMissing).
				if tool == "browser" && !design && ambientSiteAccess(deref(projectID), settings.AgentSiteAccess) != nil {
					continue
				}
				if !contract.HasCapability(k.caps[id], contract.ToolCapability(tool)) {
					missingTool = tool
					break
				}
			}
			// A capture session needs the browser whatever execution.tools or execution.profiles say.
			// A missing browser outranks another missing tool, so the wait names the capability the task declared.
			hostHasBrowser := browserStartCapable(k.caps[id]) &&
				(!needsProductionCapture || contract.HasCapability(k.caps[id], string(contract.CapabilityFleetProductionCaptureV1)))
			if (missingTool == "" || needsBrowser) && browserPlacementMissing(needsBrowser, settings.Execution, prof.ID, hostHasBrowser) {
				missingTool = "browser"
			}
			if missingTool != "" {
				reason := "coding tool unavailable: " + missingTool + " on " + id
				if missingTool == "browser" && siteBrowserProfileDenied(needsBrowser, settings.Execution, prof.ID) {
					// A setting of the project: no report of the host changes it.
					skipCandidate(c, RefusalHostTool, "host:"+id+":tool:browser", reason+" (profile "+prof.ID+" is not granted the browser)")
					continue
				}
				skip(RefusalHostTool, reason, "host:"+id+":tool:"+missingTool)
				continue
			}
			// Checked after the tools: a tool the host really lacks stays that host's defect.
			if needsBrowserGrant && hostLacksBrowserGrant(k.readiness[id], *projectID,
				hostNeedsBrowserGrant(q, *projectID, settings, id, deref(hv.Holder)), browserRefusals[id], time.Now()) {
				skip(RefusalHostBrowserGrant, "coding tool unavailable: browser on "+id+" (no browser grant for project "+*projectID+
					" on this host; the owner adds it there)", "host:"+id+":"+*projectID+browserGrantCause)
				continue
			}
			// A read-only or branchless start (a preset), a workspace key or message attachments run only where the
			// executor honours them (contract.MissingCapability, the same gate the poll applies).
			if mc, missing := contract.MissingCapability(k.caps[id], contract.StartNeeds{ReadOnly: deref(x.Access) == "read", Branchless: design || x.Branch != nil && !*x.Branch && projectID != nil,
				WorkspaceKey: deref(x.WorkspaceKey) != "", Attachments: len(dp.Attachments) > 0, ReviewBundle: dp.ReviewBundle,
				VerifyCheckoutOrigin: x.VerifyCheckoutOrigin || writerRequiresOrigin, CodexNoNativeTools: harness == "codex" && noCheckout}); missing {
				switch mc {
				case contract.CapabilityStartAccessV1:
					skip(RefusalHostStartAccess, id+" executor lacks start-access-v1 for a read-only or branchless start; update required", "host:"+id+":start-access")
				case contract.CapabilityWorkspaceKeyV1:
					skip(RefusalHostWorkspaceVersion, id+" executor lacks workspace-key-v1; update required", "host:"+id+":workspace-version")
				default:
					skip(RefusalHostCapabilityVersion, id+" executor lacks "+string(mc)+"; update required", "host:"+id+":"+string(mc)+"-version")
				}
				continue
			}
			if pinErr != nil {
				skip(RefusalHostReviewCheckout, pinErr.Error(), "placement:task-repository")
				continue
			}
			if originRepoMissing {
				skip(RefusalHostReviewCheckout, checkoutOriginRepositoryWait, "placement:checkout-origin-repository")
				continue
			}
			holder := deref(hv.Holder)
			allowed, checked := trusted[holder]
			if !checked {
				var err error
				allowed, err = holderMayRun(q, holder, deref(projectID), dir)
				if err != nil {
					return nil, err
				}
				trusted[holder] = allowed
			}
			if !allowed {
				skip(RefusalHostTrust, fmt.Sprintf("%s is held by %s, who has no grant on %v", id, deref(hv.Holder), jsText(projectID)), "host:"+id+":trust")
				continue
			}
			if x.Reviewer != "" {
				if !contract.HasCapability(k.reviewHarnesses[id], harness) {
					skip(RefusalHostReviewHarness, id+" does not advertise the "+harness+" harness", "host:"+id+":review-harness")
					continue
				}
				if !k.hostOnline(a, id, limitNow) {
					skip(RefusalHostOffline, id+" is offline", "host:"+id+":offline")
					continue
				}
			}
			if x.Reviewer == "" && deref(hv.Intake) == "paused" {
				skip(RefusalHostPaused, id+" is Paused", "host:"+id+":paused")
				continue
			}
			roots, haveRoots := k.roots[id]
			checkout := deref(x.WorkingDirectory)
			if scopedReviewCheckout && checkout != "" && !slices.ContainsFunc(cos, func(co projectEnvironment) bool {
				return co.HostID == id && co.CheckoutPath == checkout
			}) {
				skip(RefusalHostReviewCheckout, "No compatible repository checkout on "+id, "host:"+id+":review-checkout")
				continue
			}
			if design {
				checkout = fleetDesignCheckout(settings, id)
				if checkout == "" {
					skip(RefusalHostDesignCheckout, "Fleet Design requires one configured Fleet checkout on "+id, "host:"+id+":design-checkout")
					continue
				}
			} else if checkout == "" && !noCheckout {
				var fallbackCheckout string
				for _, co := range cos {
					if co.HostID != id {
						continue
					}
					if (x.Reviewer != "" || startRepo != "") && (co.CheckoutPath == "" || co.Repo != nil &&
						(len(settings.Repos) == 0 || settings.Repos[0].ID != *co.Repo)) {
						continue
					}
					if startRepo != "" && len(settings.Repos) > 0 && !checkoutServesRepo(co.Repo, settings.Repos[0].ID, primaryRepoID) {
						continue
					}
					if startRepo != "" && co.Repo != nil && len(settings.Repos) > 0 && settings.Repos[0].ID == *co.Repo {
						checkout = co.CheckoutPath
						break
					}
					if fallbackCheckout == "" {
						fallbackCheckout = co.CheckoutPath
					}
				}
				if checkout == "" {
					checkout = fallbackCheckout
				}
			}
			if (startRepo != "" || x.VerifyCheckoutOrigin || writerRequiresOrigin) && deref(x.WorkingDirectory) != "" &&
				len(settings.Repos) > 0 && !design {
				// An explicit working directory must be a checkout of the task's repository on this host, the same
				// rule startCommand applies to every start that verifies its origin (restrictTaskCheckout).
				inRepo := false
				for _, co := range cos {
					if co.HostID == id && explicitDirServesRepo(checkout, co.CheckoutPath, co.Repo, settings.Repos[0].ID, primaryRepoID) {
						inRepo = true
					}
				}
				if !inRepo {
					skip(RefusalHostReviewCheckout, "The working directory is not a checkout of the task's repository on "+id, "host:"+id+":review-checkout")
					continue
				}
			}
			if needsCheckout && checkout == "" {
				skip(RefusalHostReviewCheckout, "No compatible repository checkout on "+id, "host:"+id+":review-checkout")
				continue
			}
			if !noCheckout && deref(x.Access) != "read" && (harness == "codex" || harness == "claude") {
				bindingName := ""
				if s != nil {
					bindingName = deref(bindingOn(s, id).Binding)
				}
				if failed := hostWorktreeFailure(k.readiness[id], deref(projectID), checkout, harness, bindingName); failed != nil {
					if deref(failed.Cause) == readinessCauseCheckoutMissing {
						skip(RefusalHostReviewCheckout, "The checkout directory is missing on "+id, "host:"+id+":review-checkout")
					} else {
						skip(RefusalHostWorktreeReadOnly, id+" worktree root is read-only for "+harness, "host:"+id+":worktree-readonly")
					}
					continue
				}
			}
			if needsWebBuild {
				state, entry := hostWebBuildState(k.readiness[id], deref(projectID), checkout, harness)
				switch {
				case state == contract.ReadinessProbeStateFailed:
					if id == deref(x.Last) && (entry == nil || deref(entry.Cause) != readinessCausePnpmUnavailable) &&
						hostWebBuildWorkspaceReady(k.readiness[id], deref(projectID), e.SessionID, deref(x.WorkspaceKey), harness) {
						break
					}
					reason := "coding tool unavailable: web-build on " + id
					if entry != nil {
						if detail := deref(entry.Detail); detail != "" {
							reason += " (" + detail + ")"
						} else if cause := deref(entry.Cause); cause != "" {
							reason += " (" + cause + ")"
						}
					}
					skip(RefusalHostTool, reason, "host:"+id+":tool:web-build")
					continue
				case state == contract.ReadinessProbeStateNotMeasured:
					skip(RefusalHostTool, "coding tool unavailable: web-build on "+id+" (web-build readiness measuring)", "host:"+id+":tool:web-build")
					continue
				case state != contract.ReadinessProbeStatePassed && anyWebBuildProven:
					skip(RefusalHostTool, "coding tool unavailable: web-build on "+id+" (web-build readiness not proven)", "host:"+id+":tool:web-build")
					continue
				}
			}
			if haveRoots && checkout != "" {
				// The project's environments for this host are an allow-list of their own (the executor's
				// projectRootsFor); FLEET_PROJECT_ROOTS only adds to them.
				inside := false
				for _, co := range cos {
					if co.HostID == id && co.CheckoutPath != "" && (checkout == co.CheckoutPath || strings.HasPrefix(checkout, strings.TrimSuffix(co.CheckoutPath, "/")+"/")) {
						inside = true
					}
				}
				for _, r := range roots {
					if checkout == r || strings.HasPrefix(checkout, strings.TrimSuffix(r, "/")+"/") {
						inside = true
					}
				}
				if !inside {
					of := ""
					if projectID != nil {
						of = " of " + *projectID
					}
					skip(RefusalHostRoots, fmt.Sprintf("checkout %s%s is outside FLEET_PROJECT_ROOTS on %s", checkout, of, id), fmt.Sprintf("host:%s:roots:%v", id, jsText(projectID)))
					continue
				}
			}
			// The run's checkout passed every check, also when another host takes the run: the only evidence that
			// closes its checkout defect.
			if c.checkoutScope != "" && (checkout != "" || needsEnvironment && len(settings.Repos) == 0) && currentEnvironments() {
				a.clearPlacementDefects(q, c.checkoutScope, "checkout of project "+*projectID+" ready on "+id)
			}
			// The repository's git connection must be on the host, else the run fails after setup (2026-11-11).
			if have, known := k.conns[id]; known && !design && !noCheckout {
				if need := repoConnection(settings.Repos, cos, id); need != "" && !slices.Contains(have, need) &&
					!(need == contract.FleetGitConnection && contract.HasCapability(k.caps[id], string(contract.CapabilityGitReadV1))) {
					skip(RefusalHostConnection, fmt.Sprintf("%s has no git connection %s", id, need), fmt.Sprintf("host:%s:connection:%s", id, need))
					continue
				}
			}
			if s != nil {
				name := deref(s.Name)
				if dir != "" && c.Loan == nil && !sameText(s.Holder, e.DirectedBy) && !mayTakeAccount(q, dir, deref(projectID), s.takeProjects) {
					skip(RefusalSubscriptionNotTaken, "Subscription "+name+" does not take this project", "subscription:"+s.ID+":not-taken")
					continue
				}
				b, err := resolveAccount(q, s.ID, harness, id, dir, k)
				if err != nil {
					var he *HTTPError
					if !asHTTP(err, &he) {
						return nil, err
					}
					code, causeKey := causeOf(*s, id, he.Msg)
					if code == RefusalSubscriptionNotReady {
						onHost := bindingOn(s, id)
						c.loginRecheck, c.loginNoVerdict, c.loginPaused = onHost.loginRecheckPending(nowMs()), onHost.loginNoVerdict(), k.subscriptionPaused(s)
					}
					skip(code, he.Msg, causeKey)
					continue
				}
				b.verifyQuotaIdentity = k.quotaMembers[b.AccountID] != ""
				if c.Loan != nil {
					b.Loan, b.ProbedModels = c.Loan.Reason, e.requireProbedModels
				}
				c.binding = b
				onHost := bindingOn(s, id)
				why := onHost.modelRefusal(e.Model)
				if e.requireProbedModels {
					why = onHost.classModelRefusal(harness, e.Model)
				}
				if why != "" {
					skip(RefusalSubscriptionModel, fmt.Sprintf("%s on %s %s", name, id, why), "subscription:"+s.ID+":model:"+e.Model)
					c.unprobedModel = e.requireProbedModels && onHost.modelUnprobed(harness, e.Model)
					continue
				}
				if b.paused {
					skip(RefusalSubscriptionPaused, "Subscription "+b.AccountName+" is Paused", "subscription:"+s.ID+":paused")
					continue
				}
				if x.Reviewer != "" && deref(hv.Intake) == "paused" {
					skip(RefusalHostPaused, id+" is Paused", "host:"+id+":paused")
					continue
				}
				quota := quotaAccountID(s.ID, k.quotaAliases)
				switchPct := s.SwitchPct
				if quota != s.ID {
					if i := slices.IndexFunc(k.accounts, func(a dispatchAccountRec) bool { return a.ID == quota }); i >= 0 {
						switchPct = k.accounts[i].SwitchPct
					}
				}
				readings := placementReadings(k.readings[quota], k.localReadings[s.ID], switchPct)
				var over string
				var since time.Time
				if harness == "antigravity" {
					readings = slices.DeleteFunc(slices.Clone(readings), func(r Reading) bool {
						return !r.antigravityGrouped() || !r.appliesToModel(e.Model)
					})
					over, c.limitReading, since, c.quotaResetAt = placementLimitWithReset(switchPct, readings, limitNow, limitInterval)
					if len(readings) == 0 {
						since = time.UnixMilli(limitNow - limitInterval.Milliseconds())
					}
				} else if x.Reviewer == "" {
					if harness == "claude" {
						model := k.claudeQuotaModel(id, e.Model, prof.HarnessCandidate)
						readings = slices.DeleteFunc(slices.Clone(readings), func(r Reading) bool {
							return !r.appliesToClaudeModel(model)
						})
					}
					over, c.limitReading, since, c.quotaResetAt = placementLimitWithReset(switchPct, readings, limitNow, limitInterval)
				} else {
					over, c.limitReading, since = reviewQuota(switchPct, readings, limitNow, limitInterval, e.Model)
					if c.limitReading != nil && c.limitReading.ResetsAt != nil {
						c.quotaResetAt = int64(*c.limitReading.ResetsAt)
					}
				}
				if !since.IsZero() {
					c.limitAccount, c.probeSince = s, since
				}
				if over != "" {
					skip(RefusalSubscriptionLimit, over, "subscription:"+s.ID+":limit")
					continue
				}
				for _, reading := range readings {
					if limitReadingStale(reading.At, limitNow) {
						c.Warnings = append(c.Warnings, reading.staleLabel(limitNow))
					}
				}
				if deref(s.Harness) == "claude" && !sameText(s.Holder, hv.Holder) {
					c.Warnings = append(c.Warnings, fmt.Sprintf("%s can read this login (Claude on a host held by someone else)", deref(hv.Holder)))
				}
			} else {
				if !unmanagedCodexAllowed(harness, x.Reviewer, id, x.Last, x.LastAccount, hostHasManagedCodex(accounts, id), k.caps[id]) {
					if elsewhere := boundElsewhere(ranked, id); elsewhere != "" {
						skip(RefusalHostSubscriptionHarness, fmt.Sprintf("no %s subscription of %v is bound to %s (%s); run it there or without a host", harness, jsText(e.DirectedBy), id, elsewhere), "host:"+id+":subscription:"+harness)
						continue
					}
					skip(RefusalDirectorSubscription, fmt.Sprintf("no %s subscription of %v applies", harness, jsText(e.DirectedBy)), fmt.Sprintf("director:%v:%s", jsText(e.DirectedBy), harness))
					continue
				}
				if dir != "" && deref(hv.Holder) != dir {
					skip(RefusalHostHolder, fmt.Sprintf("%s login belongs to %s", id, deref(hv.Holder)), "host:"+id+":holder")
					continue
				}
				if hs := hv.Harnesses[harness]; hs.Allowed != nil && !*hs.Allowed {
					skip(RefusalPlacementHarness, fmt.Sprintf("%s is not allowed on host %s", harness, id), "placement:"+id+":"+harness)
					continue
				}
			}
			if harness == "antigravity" && deref(x.Access) != "read" && antigravityNeedsSandboxWrite(e.AgentConfig) &&
				!contract.HasCapability(k.caps[id], string(contract.CapabilityAntigravitySandboxWriteV1)) {
				if k.sandboxRefused[id] {
					skip(RefusalHostAntigravitySandboxWrite, id+" antigravity sandbox lacks write access to worktree and git directory", antigravitySandboxWriteCause(id))
				} else {
					skip(RefusalHostAntigravitySandboxMeasuring, firstString(k.sandboxWait[id], "sandbox write: unknown"), antigravitySandboxMeasuringCause(id))
				}
				continue
			}
			// Host constraints reached here can compete with a quota-blocked route.
			c.quotaPassed = true
			slots := hostConcurrencyLimit(hv, k.loads[id], limitNow)
			if slots > 0 {
				c.RunningAgents, c.EffectiveSlots = ptr(k.runningAgents[id]), &slots
			}
			if !k.hostOnline(a, id, limitNow) {
				skip(RefusalHostOffline, id+" is offline", "host:"+id+":offline")
				continue
			}
			if version := k.updating[id]; version != "" {
				skip(RefusalHostUpdating, id+" is updating to "+version, "host:"+id+":updating")
				continue
			}
			c.Refusals = k.hostRoom(id, limitNow, 0, diskExempt, e.TaskID)
			if x.OOMRetry != nil && !x.OOMRetry.allows(id, k.loads[id], limitNow) {
				c.Refusals = slices.Insert(c.Refusals, 0, x.OOMRetry.refusal(id, k.loads[id]))
			}
			if len(c.Refusals) > 0 {
				first := c.Refusals[0]
				skip(first.code, first.Text, first.cause)
				continue
			}
			if weightHeadroom {
				c.Headroom = observedHostHeadroom(k.loads[id], slots, k.running[id], limitNow)
			}
			if contract.IsACPHarness(harness) {
				c.Warnings = append(c.Warnings, "ACP-driven harness: provider terms note (terms research §2)")
			}
		}
	}
	if len(out) == 0 && e.taskPlacement != nil {
		return taskPlacementWait(e.taskPlacement, "No compatible host and login are available. Check the host and the project's eligible logins."), nil
	}
	rankSubscriptionPreferences(out, k, limitNow)
	// The director's order setting (section 8): soonest_reset uses limit about to reset first, with the terms warning.
	if dir != "" {
		ps, err := k.directorSettings(q, dir)
		if err != nil {
			return nil, err
		}
		if ps.Order == contract.DispatchOrderSoonestReset {
			soonestReset(out, k.readings, k.quotaAliases)
			for _, c := range out {
				c.subscriptionRank.resetAt = candidateResetAt(c, k.readings, k.quotaAliases)
			}
			subs := map[string]bool{}
			for _, c := range out {
				if c.Skipped == "" && c.Subscription != nil {
					subs[quotaAccountID(c.Subscription.ID, k.quotaAliases)] = true
				}
			}
			for _, c := range out {
				if len(subs) > 1 && c.Skipped == "" && c.Subscription != nil {
					c.Warnings = append(c.Warnings, "order soonest_reset: round-robin across accounts may conflict with provider terms")
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if preferredAccount(out[i]) != preferredAccount(out[j]) {
			return preferredAccount(out[i])
		}
		return !k.spare(out[i].Host) && k.spare(out[j].Host)
	})
	ownBeforeLoans(out)
	if deref(x.Host) == "" {
		rankHostLoad(out)
		if weightHeadroom {
			rankHostHeadroom(out)
		}
		rankBusyHostsLast(out, k.loads, limitNow)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Host == home && out[j].Host != home }) // no-op without a bot
	live := []*candidate{}
	for _, c := range out {
		if c.Subscription != nil && c.Skipped == "" {
			live = append(live, c)
		}
	}
	for _, c := range live {
		ids := map[string]bool{}
		for _, o := range live {
			if sameText(o.Subscription.Holder, c.Subscription.Holder) {
				ids[quotaAccountID(o.Subscription.ID, k.quotaAliases)] = true
			}
		}
		if len(ids) > 1 {
			c.Warnings = append(c.Warnings, "two personal subscriptions of one holder in one order list (provider rate-limit terms)")
		}
	}
	// Several hosts can offer the same payer. Read that payer's budgets once in this ranking.
	budgetsByPayer := make(map[string][]reachedBudget)
	for _, c := range out {
		payer := dir
		if c.binding != nil {
			payer = c.binding.Holder
		}
		reached, ok := budgetsByPayer[payer]
		if !ok {
			var err error
			reached, err = budgetsReached(q, deref(projectID), payer)
			if err != nil {
				return nil, err
			}
			budgetsByPayer[payer] = reached
		}
		for _, b := range reached {
			if b.action == "warn" {
				c.Warnings = append(c.Warnings, b.reason)
			} else if c.Skipped == "" {
				skipCandidate(c, RefusalBudgetReached, "budget:"+b.id+":reached", b.reason)
				c.Stop = b.action == "stop"
			} else if b.action == "stop" && isBackpressureCause(c.Cause) && c.stopBudget == nil {
				c.stopBudget = &budgetStop{b.id, b.reason} // a zero share keeps the stop (excludeShare)
			}
		}
	}
	applyRouteHealth(out, routes, harness, deref(projectID), contract.RunsWithoutCheckout(harness, e.AgentConfig), !publishes(e))
	skipAvoidedBotHost(out, e.avoidBotHost)
	moveTemporaryHome, err := temporaryHomeCanMove(q, e, x, out, settings.Environments)
	if err != nil {
		return nil, err
	}
	if !trialPin && !slices.ContainsFunc(out, func(c *candidate) bool { return preferredAccount(c) && c.Skipped == "" }) {
		requested = nil
	}
	return a.placeContinuation(out, k, x, requested, e, limitNow, moveTemporaryHome), nil
}

// jsText: an optional string as a JavaScript template literal prints it ("null" when absent).
func jsText(v *string) string {
	if v == nil {
		return "null"
	}
	return *v
}

func asHTTP(err error, he **HTTPError) bool {
	if c, ok := err.(*codedError); ok {
		*he = &c.HTTPError
		return true
	}
	h, ok := err.(*HTTPError)
	*he = h
	return ok
}

func recordDecision(q *Request, e *dispatchExecution, polling string, cs []*candidate, winner *candidate) error {
	var w []byte
	var span *obs.Span
	if winner != nil {
		var reason, traceID string
		if hostHeadroomWon(winner, cs) {
			reason = "observed-cpu-headroom"
			_, span = obs.Start(q.ctx(), "dispatch.host-headroom", obs.KindCheck)
			span.Set("fleet.execution.id", e.ID)
			span.Set("fleet.host.id", winner.Host)
			traceID = span.TraceID
		}
		w = jsonBytes(struct {
			Subscription *candidateSubscription `json:"subscription"`
			Host         string                 `json:"host"`
			Harness      string                 `json:"harness,omitempty"`
			Model        string                 `json:"model,omitempty"`
			Effort       *string                `json:"effort,omitempty"`
			Move         *placementMove         `json:"move,omitempty"`
			Reason       string                 `json:"reason,omitempty"`
			TraceID      string                 `json:"traceId,omitempty"`
			Draw         *balanceDraw           `json:"draw,omitempty"`
			Review       *reviewIndependence    `json:"review,omitempty"`
			Loan         *candidateLoan         `json:"loan,omitempty"`
		}{winner.Subscription, winner.Host, winner.Harness, winner.Model, winner.Effort, winner.move, reason, traceID, describeBalanceDraw(cs, winner), describeReviewIndependence(cs, winner), winner.Loan})
	}
	err := q.db().DispRouteDecision(q.ctx(), db.DispRouteDecisionParams{ExecutionID: e.ID, ProjectID: e.projectID(), HostID: strPtr(polling), Candidates: jsonBytes(cs), Winner: w})
	span.End(err)
	return err
}

// startWaitShown: how long a start finds no route before History and Live's Just now say so, once, with its cause.
const startWaitShown = 2 * time.Minute

var causeHost = regexp.MustCompile(`^host:([^:]+)`)

// dispatchStall: one stall cause a pass raises, with what its problem text names. fix replaces the default "change the
// setting" advice when something else clears the cause.
type dispatchStall struct{ reason, director, ask, projectID, fix string }

// dispatchStalls: the stall causes of one pass in the order it raised them.
type dispatchStalls struct {
	causes        map[string]dispatchStall
	order         []string
	subscriptions map[string]subscriptionStall
	skipped       bool // a placement was skipped for a busy session: its cause is unknown this pass
}

func (st *dispatchStalls) add(cause string, s dispatchStall) {
	if _, ok := st.causes[cause]; !ok {
		st.causes[cause] = s
		st.order = append(st.order, cause)
	}
}

// dispatchRun places the queued executions, each in a transaction of its own holding DISPATCH, its session's lock and,
// for a pipeline step, GLOBAL: DISPATCH serializes placement (slot counts), and a transaction per execution keeps it
// held for one placement, never for the whole queue, so the writes waiting on GLOBAL and DISPATCH (terminal receipts,
// agent tools, the other passes) interleave with a long queue (incident 2026-11-26: one pass held them about 30 s per
// run of 37 queued sessions). Host context is read once per pass, and liveness also reads the current poll cache.
// A run ending meanwhile only frees a slot this pass does not count yet. polling == "" evaluates and assigns every host.
func (a *App) dispatchRun(ctx context.Context, polling string) error {
	st := &dispatchStalls{causes: map[string]dispatchStall{}, subscriptions: map[string]subscriptionStall{}}
	finished := false
	defer func() {
		st.skipped = st.skipped || !finished
		a.subscriptionStalls.Store(st)
	}()
	if a.updateDrain.Draining() {
		return nil
	}
	var ids, placed []string
	var k *dispatchContext
	balanceEpoch := a.balanceEpoch.Load()
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		_, queued := obs.Start(q.ctx(), "dispatch.queued-ids", obs.KindInternal)
		rows, err := q.db().DispQueuedIDs(q.ctx())
		queued.End(err)
		ids = rows
		if err == nil && polling == "" {
			placed, err = walkingIndex(q, func() ([]string, error) { return q.db().DispPlacedUnhandedIDs(q.ctx()) })
		}
		if err != nil || len(ids)+len(placed) == 0 {
			return err
		}
		traceCtx, contextRead := obs.Start(q.ctx(), "dispatch.context-read", obs.KindInternal)
		k, err = loadDispatchContext(q, traceCtx)
		contextRead.End(err)
		return err
	}); err != nil {
		return err
	}
	ids = a.queueOrder(ctx, ids)
	var passErr error
	// A placed start no host has taken yet is placed again when its subscription went away (dispatch_replace.go).
	for _, id := range placed {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !a.updateDrain.Enter(true) {
			return passErr
		}
		err := a.store.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
			// The pass snapshot, as for queued runs below: a load per placed start would hold DISPATCH for each one.
			if pending, current := a.balancePending.Load(), a.balanceEpoch.Load(); pending != 0 || current != balanceEpoch {
				fresh, err := loadDispatchContext(q, q.ctx())
				if err != nil {
					return err
				}
				k, balanceEpoch = fresh, current
			}
			return a.replaceUnhandedStarts(q, []string{id}, k, polling, st)
		})
		a.updateDrain.Leave()
		if err != nil {
			st.skipped = true
			passErr = errors.Join(passErr, fmt.Errorf("replace start %s: %w", id, err))
		}
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var locks []string
		readCtx, readSpan := obs.Start(ctx, "dispatch.execution-pre-read", obs.KindInternal)
		err := a.store.Read(readCtx, nil, func(q *Request) error {
			e, err := executionGetAs[dispatchExecution](q, id)
			if err != nil {
				return err
			}
			// Generated claims must serialize with owner answer writes. The session
			// lock already serializes them with ordinary chat submissions.
			if e.PipelineRunID != nil || e.AutomationSource != "" || e.LaunchTriggerID != "" {
				locks = append(locks, GLOBAL)
			}
			locks = append(locks, DISPATCH) // the session's lock: tried in dispatchOne, never waited for under DISPATCH
			return nil
		})
		readSpan.End(err)
		if errors.Is(err, errNotFound) {
			continue // the execution disappeared after the queue snapshot
		}
		ectx, span := obs.Start(ctx, "dispatch.execution", obs.KindInternal)
		span.Set("fleet.execution.id", id)
		if !a.updateDrain.Enter(true) {
			span.End(nil)
			return passErr
		}
		executionError := err != nil
		if err == nil {
			err = a.store.Write(ectx, nil, locks, func(q *Request) error {
				executionError = false
				pending, current := a.balancePending.Load(), a.balanceEpoch.Load()
				if pending != 0 || current != balanceEpoch {
					fresh, err := loadDispatchContext(q, q.ctx())
					if err != nil {
						return err
					}
					k, balanceEpoch = fresh, current
				}
				executionError = true
				return a.dispatchOne(q, id, k, polling, st)
			})
		}
		span.End(err)
		if err != nil {
			if executionError && dispatchPermanentError(err) {
				// Placement's transaction has rolled back, including any start command.
				failure := err
				err = a.store.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
					_, err := failDispatchExecution(q, id, failure.Error())
					return err
				})
				if err != nil {
					err = fmt.Errorf("quarantine after %v: %w", failure, err)
				}
			}
			if err != nil {
				st.skipped = true // this execution's stall status is unknown
				if passErr == nil {
					passErr = fmt.Errorf("execution %s: %w", id, err)
				}
			}
		}
		a.updateDrain.Leave()
	}
	finished = true
	err := a.store.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error { return dispatchStallsSet(q, st) })
	return errors.Join(passErr, err)
}

func dispatchPermanentError(err error) bool {
	code := pgCode(err)
	return code == "P0001" || strings.HasPrefix(code, "23") || errors.Is(err, errNotFound)
}

func failDispatchExecution(q *Request, id, reason string) (bool, error) {
	if err := lockExecutionTask(q, id); err != nil {
		return false, err
	}
	e, err := q.db().DispQueuedForFailure(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // a concurrent claim or stop won
	}
	if err != nil {
		return false, err
	}
	if _, err := executionTransition(q, id, executionEvent{To: "failed", Observation: "confirmed", Problem: &reason}); err != nil {
		return false, err
	}
	if err := q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id}); err != nil {
		return false, err
	}
	if e.TaskID != nil {
		if err := wakeTask(q, *e.TaskID); err != nil {
			return false, err
		}
	}
	err = problemRaise(q, "dispatch", Problem{
		Cause: "dispatch-failure:" + id, Text: reason, ProjectID: deref(e.ProjectID),
		Data: map[string]string{"executionId": id},
	})
	return err == nil, err
}

const botPausedWaitReason = "bot-paused"

var errPausedScheduledTurn = errors.New("Scheduled turn skipped while bot was paused")

func discardBotTurn(err error) bool {
	return errors.Is(err, errBotRuleDisabled) || errors.Is(err, errPausedScheduledTurn)
}

func botExecutionAutomation(q *Request, botID, executionID string, createdAt int64) error {
	row, err := q.db().BotTurnMessage(q.ctx(), &executionID)
	if err != nil {
		return err
	}
	message, err := messageOf(row.Message)
	if err != nil {
		return err
	}
	message.Source = recordedBotMessageSource(message.Source, row.TraceActor)
	if message.Source == "" && legacyAutomaticBotTurn(message.RequestID) {
		message.Source = "wake"
	}
	addressed := addressedBotRequest(message.TriggerID, message.RequestID, message.BotWake)
	if addressed {
		createdAt = 0
	}
	err = botTurnAutomation(q, botID, message.TriggerID, message.Source, message.BotWake, createdAt)
	if errors.Is(err, errBotAutomationsPaused) && !addressed {
		return errPausedScheduledTurn
	}
	return err
}

// supersedePreparingWake takes back an unclaimed generated turn so owner input can start in the conversation first.
// The turn's message returns to the queue at its own place, behind the owner input (QueuedActiveMessages), and the
// promotion pass starts it again. Only a turn that yields (yieldsToOwnerInput) is taken back. A turn whose recovery or
// delivery check record owns the next admission is not queued again: that record decides from the task's new state.
func supersedePreparingWake(q *Request, e *dispatchExecution) (bool, error) {
	if e.SessionID == "" || !e.YieldsToOwnerInput {
		return false, nil
	}
	row, err := q.db().BotTurnMessage(q.ctx(), &e.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	session, err := sessionByID(q, e.SessionID)
	if err != nil {
		return false, err
	}
	pending, err := pendingConversationOwnerInput(q, session, false)
	if err != nil || !pending {
		return false, err
	}
	return true, takeBackStart(q, e, row, "earlier owner input")
}

// takenBackTurn: what a turn had beyond its message, kept with the message that starts it again.
type takenBackTurn struct {
	Host         string `json:"host,omitempty"` // the turn was bound to this host
	FreshContext bool   `json:"freshReviewContext,omitempty"`
	Reply        bool   `json:"reply,omitempty"` // admitted as the reply to a decision
}

func (b *takenBackTurn) fields() any {
	return struct {
		FreshContext bool `json:"freshReviewContext,omitempty"`
	}{b.FreshContext}
}

// takeBackStart ends a start that no host has and returns its message to the queue.
func takeBackStart(q *Request, e *dispatchExecution, row db.BotTurnMessageRow, reason string) error {
	m, err := messageOf(row.Message)
	if err != nil {
		return err
	}
	session, err := sessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	// No row: an ordinary turn. An operator's explicit retry carries a reason that no later admission repeats.
	record, err := q.db().TaskAutomaticStartAllowed(q.ctx(), e.ID)
	recorded := err == nil && !record.ExplicitRetry
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if _, err := requestExecutionStopWithPolicy(q, e.ID, false, "superseded"); err != nil {
		return err
	}
	if !recorded {
		if err := queuedMessagePut(q, &agentQueued{ID: newID(), SessionID: m.SessionID, ProjectID: m.ProjectID, TaskID: session.TaskID,
			RequestID: m.RequestID, Text: m.Text, State: "queued", CreatedAt: e.CreatedAt, SentBy: m.SentBy, Source: m.Source,
			StartedBy: goesOnWith(e.ID, fleetWake),
			TriggerID: m.TriggerID, BotWake: m.BotWake, Attachments: m.Attachments, AttachmentRequest: m.AttachmentRequest,
			TurnEffort: m.TurnEffort, TurnProfileID: m.TurnProfileID,
			AuthoritySender: e.MessageSender, SenderProject: e.MessageSenderProject, Automatic: m.Automatic, Error: reason}); err != nil {
			return err
		}
	}
	wakeDispatchAfter(q)
	return nil
}

// dispatchBotTurn fences work already admitted before Pause and preserves it without occupying the conversation.
func dispatchBotTurn(q *Request, e *dispatchExecution) (bool, error) {
	if e.SessionID == "" {
		return false, nil
	}
	botID, err := q.db().SessionBotID(q.ctx(), e.SessionID)
	if err != nil || botID == "" {
		return false, err
	}
	refusal := botExecutionAutomation(q, botID, e.ID, e.CreatedAt)
	if refusal == nil {
		return q.db().BotTurnPlaced(q.ctx(), db.BotTurnPlacedParams{SessionID: &e.SessionID, ID: e.ID})
	}
	if !errors.Is(refusal, errBotAutomationsPaused) && !discardBotTurn(refusal) {
		return false, refusal
	}
	claimed, err := claimRow(q, e.ID)
	if err != nil || claimed == nil {
		return true, err
	}
	if discardBotTurn(refusal) {
		claimed.State, claimed.StopDetail = "cancelled", refusal.Error()
		return true, executionPut(q, claimed)
	}
	if deref(claimed.WaitReason) == botPausedWaitReason {
		return true, nil
	}
	wakeDispatchAfter(q)
	return true, q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{
		ID: e.ID, WaitReason: ptr(botPausedWaitReason), WaitDetail: ptr(refusal.Error()),
	})
}

// reviewParentReady keeps parented reviewer placement behind its successful parent.
func reviewParentReady(q *Request, id string) (bool, error) {
	parent, err := executionGetAs[agentExecution](q, id)
	if err != nil || parent.State != "succeeded" {
		return false, err
	}
	cancelled, err := q.db().ReviewParentTaskCancelled(q.ctx(), parent.ID)
	return !cancelled, err
}

// dispatchOne places one queued execution, or records why it waits, in q's transaction (dispatchRun).
func (a *App) dispatchOne(q *Request, id string, k *dispatchContext, polling string, st *dispatchStalls) error {
	{
		e, err := executionGetAs[dispatchExecution](q, id)
		if err != nil {
			return err
		}
		if e.HostID != nil || e.State != "preparing" || isTrue(e.StopRequested) {
			return nil
		}
		var reviewerSession agentSession
		sessions := []string{e.SessionID}
		if e.Dispatch != nil && e.Dispatch.Reviewer != "" && e.PipelineRunID == nil {
			reviewerSession, err = sessionByID(q, e.SessionID)
			if err != nil {
				return err
			}
			// A refused child review must wake its caller even though no start command will report a receipt.
			sessions = append(sessions, reviewerSession.CreatedBySessionID)
			slices.Sort(sessions)
		}
		locked := false
		for _, sid := range sessions {
			if sid == "" || txHasLock(q.tx, "session:"+sid) {
				continue
			}
			if !canAcquireTxLock(q.tx, "session:"+sid) {
				afterCommit(q, func() {
					st.skipped = true
					a.wakeDispatch()
				})
				return nil
			}
			// Never wait for a session writer while holding DISPATCH.
			if busy, err := trySessionLock(q, sid); err != nil || busy {
				st.skipped = st.skipped || busy
				return err
			}
			locked = true
		}
		if locked {
			// Stops use the execution row lock in claimRow. Re-read to see concurrent session updates.
			e, err = executionGetAs[dispatchExecution](q, id)
			if err != nil {
				return err
			}
		}
		// Placement owns unassigned work. Lock and recheck the owner before
		// settling a row that could never have handed out a command.
		if _, err := q.db().DispLockOrphanedPreparing(q.ctx(), id); err == nil {
			reason := "Unassigned execution lost its pipeline or conversation owner."
			_, err := executionTransition(q, id, executionEvent{To: "failed", Observation: "confirmed", Problem: &reason})
			if err != nil {
				return err
			}
			return q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id})
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !claimable(&e) {
			return nil
		}
		if superseded, err := supersedePreparingWake(q, &e); err != nil || superseded {
			return err
		}
		if held, err := dispatchBotTurn(q, &e); err != nil || held {
			return err
		}
		if blocked, err := taskStartBlocked(q, id); err != nil || blocked {
			return err
		}
		if allowed, _, err := taskAutomaticStartAllowed(q, id); err != nil || !allowed {
			if err != nil {
				return err
			}
			taskID, err := q.db().ExecutionTaskOf(q.ctx(), id)
			if err != nil {
				return err
			}
			reason, err := waitReason(q, firstString(deref(taskID), e.DeliveryID))
			if err != nil {
				return err
			}
			detail := "automatic turn prerequisites"
			switch reason {
			case "question":
				detail = "open task question"
			case "dependency":
				detail = "task dependency"
			}
			if deref(e.WaitDetail) == detail {
				return nil
			}
			return q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{
				ID: id, WaitReason: ptr(firstString(reason, "placement")), WaitDetail: &detail,
			})
		}
		if back, err := takeBackNotice(q, &e); err != nil || back {
			return err
		}
		var permissionErr error
		if e.BotContext != nil {
			permissionErr = verifyQueuedBotAuthority(q, e.BotContext.BotID, deref(e.projectID()), deref(e.DirectedBy))
		} else if project := deref(e.projectID()); project != "" {
			principal := firstString(rawText(e.TakenFrom), deref(e.DirectedBy))
			msg := "Queued work requires current write access to project " + project
			permissionErr = verifyProjectActor(q, principal, project, msg, msg, true)
		}
		if permissionErr != nil {
			var he *HTTPError
			if !asHTTP(permissionErr, &he) || he.Code != 403 {
				return permissionErr
			}
			claimed, err := claimRow(q, id)
			if err != nil {
				return err
			}
			if claimed == nil || (deref(claimed.WaitReason) == "permission" && deref(claimed.WaitDetail) == he.Msg) {
				return nil
			}
			return q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{
				ID: id, WaitReason: ptr("permission"), WaitDetail: &he.Msg,
			})
		}
		if e.Dispatch != nil && e.Dispatch.Reviewer != "" && e.ParentExecutionID != nil {
			if ready, err := reviewParentReady(q, *e.ParentExecutionID); err != nil || !ready {
				return err
			}
		}
		if err := adoptCurrentProject(q, &e); err != nil { // the project as it is now (start_project.go)
			return err
		}
		msg, err := roleMappingRemoved(q, &e)
		if err == nil && msg == "" {
			msg, err = publishingRefused(q, &e)
		}
		if err != nil || msg != "" {
			if err != nil {
				return err
			}
			if deref(e.WaitDetail) == msg {
				return nil
			}
			return q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id, WaitReason: ptr("placement"), WaitDetail: &msg})
		}
		if err := loadDispatchHomes(q, &e); err != nil {
			return err
		}
		if settled, err := reconcileQueuedDeliveryOOM(q, &e); err != nil || settled {
			return err
		}
		// Refresh under DISPATCH to see assignments committed after the pass snapshot, including script jobs.
		if err := k.memory.load(q); err != nil {
			return err
		}
		if err := k.loadRunning(q); err != nil {
			return err
		}
		cs, err := a.executionCandidates(q, &e, k)
		if err != nil {
			return err
		}
		a.raisePlacementDefects(q, cs, deref(e.projectID()), time.Now().UTC(), e.Dispatch != nil && e.Dispatch.Reviewer == reviewAuto)
		var reviewerRefusal string
		if e.Dispatch != nil && e.Dispatch.Reviewer != "" && e.PipelineRunID == nil {
			reviewerRefusal, err = reviewSessionRefusal(q, &e, reviewerSession.CreatedByExecutionID, k, cs)
			if err != nil {
				return err
			}
		}
		if err := refreshPlacementLimits(q, cs, k); err != nil {
			return err
		}
		best, first, held := dispatchChoice(cs)
		if best != nil {
			if e.PipelineRunID != nil && !txHasLock(q.tx, GLOBAL) {
				afterCommit(q, func() {
					a.wakeDispatch()
				})
				return nil
			}
			if polling != "" && best.Host != polling {
				return nil
			}
			if e.PipelineRunID != nil {
				taskID, err := q.db().PipelinePrimaryTaskForRun(q.ctx(), *e.PipelineRunID)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if paused, err := primaryPipelineTaskPaused(q, deref(taskID)); err != nil || paused {
					return err
				}
			}
			if best.mergeProbe != nil {
				waiting, err := ensureForgeMergeProbe(q, deref(e.projectID()), *best.mergeProbe)
				if err != nil {
					return err
				}
				if waiting {
					reason, detail := "permission", "Waiting for forge merge permission check on "+best.mergeProbe.host
					if deref(e.WaitDetail) == detail {
						return nil
					}
					e.WaitReason, e.WaitDetail = &reason, &detail
					e.PlacementDefect, e.HostRefusals = nil, nil // a permission wait is no host refusal
					if err := executionPut(q, &e); err != nil {
						return err
					}
					return q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id, WaitReason: &reason})
				}
			}
			// Lock the row and read it again before the claim: a stop (or any writer) committed since the read above
			// wins, and none commits between here and this claim. Only before a write, never per candidate: a row lock
			// gives the pass a transaction id, which holds back the change stream until it ends (stream.go visible).
			claimed, err := claimRow(q, id)
			if err != nil {
				return err
			}
			if claimed == nil {
				return nil
			}
			if best.sharesUntil != 0 && nowMs() >= best.sharesUntil { // after the row lock: waiting for it can cross the end time
				wakeDispatchAfter(q) // the zero share ended while this pass ranked: rank again with the earlier shares
				return nil
			}
			claimed.WaitReason, claimed.WaitDetail, claimed.HomeUpdateWaitSince, claimed.HomeProbeWaitSince, claimed.PauseWaitSince = nil, nil, nil, nil, nil
			claimed.PlacementDefect, claimed.QuotaWait, claimed.PlacementWait, claimed.HostRefusals = nil, nil, nil, nil
			claimed.StartWaitSince, claimed.StartWaitTold = nil, nil
			claimed.Dispatch = e.Dispatch
			delete(claimed.rest, "waitReason")
			delete(claimed.rest, "waitDetail")
			// A refused start ends this execution only: returning would fail the whole pass, and every later pass,
			// while the execution stays queued (PDS18 outage, 2026-11-12). Its partial writes roll back first.
			queued := *claimed
			queued.rest = maps.Clone(claimed.rest)
			if err := exec(q, "SAVEPOINT start_command"); err != nil {
				return err
			}
			if e.Dispatch != nil && e.Dispatch.Reviewer == reviewAuto && best.Reviewer == reviewCodex {
				if claimed.rest == nil {
					claimed.rest = recordRest{}
				}
				claimed.rest["reviewNote"] = jsonBytes(autoCodexReviewNote(cs))
			}
			if review := describeReviewIndependence(cs, best); review != nil && review.SameHarness {
				if claimed.rest == nil {
					claimed.rest = recordRest{}
				}
				claimed.rest["reviewNote"] = jsonBytes("Review runs on the writer's agent kind in its own conversation and profile. " + review.Reason)
			}
			_, startErr := a.startCandidate(q, claimed, best)
			if best.sharesUntil != 0 && nowMs() >= best.sharesUntil { // the start command's own work can cross the end time, whatever it returned
				if err := exec(q, "ROLLBACK TO SAVEPOINT start_command"); err != nil {
					return err
				}
				wakeDispatchAfter(q)
				return nil
			}
			if err := startErr; err != nil {
				var pending *designBuildWait
				if errors.As(err, &pending) || errors.Is(err, errTaskMessagePermission) {
					reason := err.Error()
					if pending != nil {
						reason = pending.reason
					}
					if err := exec(q, "ROLLBACK TO SAVEPOINT start_command"); err != nil {
						return err
					}
					if pending != nil {
						if retired, err := retireOrphanedDesignWriter(q, &queued, reason); err != nil || retired {
							return err
						}
					}
					if deref(e.WaitReason) == "permission" && deref(e.WaitDetail) == reason {
						return nil
					}
					queued.WaitReason, queued.WaitDetail = ptr("permission"), &reason
					queued.HostRefusals = nil // a permission wait is no host refusal
					if err := executionPut(q, &queued); err != nil {
						return err
					}
					return q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id, WaitReason: queued.WaitReason})
				}
				var he *HTTPError
				if errors.Is(err, errNotFound) || !asHTTP(err, &he) {
					return err // dispatchRun handles missing records and database or transport errors after rollback
				}
				if err := exec(q, "ROLLBACK TO SAVEPOINT start_command"); err != nil {
					return err
				}
				queued.State, queued.StopDetail = "cancelled", "start refused: "+he.Msg
				if deref(queued.ExperimentID) != "" { // a Lab trial reads a failed step with its cause, not a cancel
					queued.State = "failed"
					queued.rest["error"] = jsonBytes(map[string]string{"code": "start-refused", "message": queued.StopDetail})
				}
				if err := executionPut(q, &queued); err != nil {
					return err
				}
				if err := q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id}); err != nil {
					return err
				}
				if best.modelClassRef != nil {
					skipCandidate(best, RefusalPlacementStartRefused, "placement:start-refused", queued.StopDetail)
					return recordDecision(q, &queued, polling, cs, nil)
				}
				return nil
			}
			if err := exec(q, "RELEASE SAVEPOINT start_command"); err != nil {
				return err
			}
			host := best.Host
			afterCommit(q, func() { // a retried or rolled-back attempt takes no slot
				k.running[host]++
				k.runningAgents[host]++
			})
			if a.defectProducer != nil {
				resources := []string{"host:" + host, "forge", "placement"}
				if best.Subscription != nil {
					resources = append(resources, "subscription:"+best.Subscription.ID)
				}
				for _, res := range resources {
					a.clearPlacementDefects(q, res, "placement succeeded on "+host)
				}
			}
			if err := recordDecision(q, claimed, firstString(polling, best.Host), cs, best); err != nil {
				return err
			}
			if err := q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id}); err != nil {
				return err
			}
			if deref(e.TaskID) != "" {
				return closeResolvedTaskBrowserWait(q, *e.TaskID, id)
			}
			return nil
		}
		if e.taskPlacement == nil && e.Dispatch != nil && e.Dispatch.OOMRetry != nil {
			reason := e.Dispatch.OOMRetry.noRouteReason()
			if held != nil && slices.ContainsFunc(cs, func(c *candidate) bool { return c.Skipped == "" }) {
				reason += ". The retained workspace prevents moving this turn"
			}
			settled, err := failDispatchExecution(q, id, reason+hostRefusalDetail(cs, reason))
			if err != nil || !settled {
				return err
			}
			return recordDecision(q, &e, polling, cs, nil)
		}
		reason, cause := "no host can run this work", "execution:"+id+":no-candidate"
		if first != nil {
			if first.Skipped != "" {
				reason = first.Skipped
			}
			if first.Cause != "" {
				cause = first.Cause
			}
		}
		if deref(e.TaskID) != "" {
			// No host and profile the project grants the browser can take the task's run: the task waits on it with its
			// own Problem, whatever host-level Problem the refusal also raises (T-FLT-1130). A candidate ranked first
			// for another reason (a host the project excludes) does not hide it (T-FLT-1142).
			browserReason := ""
			if first != nil && first.browserNeeded && isBrowserWaitCause(cause) {
				browserReason = reason
			} else if i := slices.IndexFunc(cs, func(c *candidate) bool { return c.browserNeeded && isBrowserWaitCause(c.Cause) }); i >= 0 && !slices.ContainsFunc(cs, func(c *candidate) bool { return c.Skipped == "" }) {
				browserReason = cs[i].Skipped
			}
			if browserReason != "" {
				if err := raiseTaskBrowserWait(q, *e.TaskID, deref(e.projectID()), id, browserReason); err != nil {
					return err
				}
			}
		}
		// Failed on the pass after the one that recorded the same reason as the wait: a binding added just after the run
		// was queued is read by then. A Lab trial keeps its own rule and wording.
		pinned := e.taskPlacement == nil && deref(e.ExperimentID) == "" && (deref(e.WaitDetail) == reason || strings.HasPrefix(deref(e.WaitDetail), reason+" · ")) &&
			(e.Dispatch == nil || e.Dispatch.Reviewer == "") && pinnedHostLacks(&e, cs)
		// A run that only static host refusals keep from starting (a missing path, root, platform, tool or capability
		// version) ends after 30 minutes with those reasons instead of waiting forever (T-FLT-1142).
		// A pipeline agent step ends the same way; its step reads the failure from the execution (pipeline_steps.go).
		// A start marked for checkout origin verification is held, never ended, while hosts lack checkout-origin-v1:
		// the compatibility contract keeps it queued until a capable executor polls.
		staticBlocked := e.taskPlacement == nil && deref(e.ExperimentID) == "" && e.CreatedAt > 0 &&
			nowMs()-e.CreatedAt >= int64((30*time.Minute)/time.Millisecond) &&
			(e.Dispatch == nil || e.Dispatch.Reviewer == "") && !checkoutOriginMarked(&e) && staticPlacementRefusals(cs)
		if staticBlocked {
			// A review step is never ended by this rule, whether or not its reviewer choice is still pending: the
			// session's role says so, a fixed profile or account override leaves Dispatch.Reviewer empty.
			if s, err := sessionByID(q, e.SessionID); err != nil {
				return err
			} else if s.Role == "reviewer" {
				staticBlocked = false
			}
		}
		if staticBlocked && !pinned {
			if e.PipelineRunID != nil {
				// A paused primary task holds its pipeline's steps, the failure included.
				taskID, err := q.db().PipelinePrimaryTaskForRun(q.ctx(), *e.PipelineRunID)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if paused, err := primaryPipelineTaskPaused(q, deref(taskID)); err != nil || paused {
					return err
				}
			}
			if e.PipelineRunID != nil && !txHasLock(q.tx, GLOBAL) { // pipeline writes serialize under GLOBAL, as its start does
				afterCommit(q, func() { a.wakeDispatch() })
				return nil
			}
			_, err := failDispatchExecution(q, id, reason+hostRefusalDetail(cs, reason))
			return err
		}
		if deref(e.ExperimentID) != "" && settingsRefuse(cs) || pinned {
			// A Lab trial's step that no setting lets any host or subscription run fails now with the first candidate's
			// reason, so the trial reads why instead of waiting until someone cancels it without a cause (DAM Lab,
			// 2026-11-25: the Claude variants waited on FLEET_PROJECT_ROOTS of owner-mac and ended cancelled).
			claimed, err := claimRow(q, id)
			if err != nil {
				return err
			}
			if claimed == nil {
				return nil
			}
			msg := "no host and subscription the settings allow can run this step: " + reason
			if pinned { // the reason names the host and where the subscription is bound: it is the run's problem as it stands
				msg = reason + hostRefusalDetail(cs, reason)
			}
			claimed.WaitReason, claimed.WaitDetail = nil, nil
			delete(claimed.rest, "waitReason")
			delete(claimed.rest, "waitDetail")
			claimed.State, claimed.StopDetail = "failed", msg
			claimed.rest["error"] = jsonBytes(map[string]string{"code": "unplaceable", "message": msg})
			if pinned {
				if err := recordExecutionProblem(q, id, msg); err != nil {
					return err
				}
			}
			if err := executionPut(q, claimed); err != nil {
				return err
			}
			if err := q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id}); err != nil {
				return err
			}
			if err := recordDecision(q, claimed, polling, cs, nil); err != nil {
				return err
			}
			return nil
		}
		if first != nil && first.Stop {
			// As before a claim: a stop committed since the unlocked read wins.
			claimed, err := claimRow(q, id)
			if err != nil {
				return err
			}
			if claimed == nil {
				return nil
			}
			kind := waitKindOf(cause)
			claimed.State, claimed.StopDetail = "cancelled", reason
			claimed.WaitReason, claimed.WaitDetail = &kind, &reason
			delete(claimed.rest, "waitReason")
			delete(claimed.rest, "waitDetail")
			if err := executionPut(q, claimed); err != nil {
				return err
			}
			if err := recordDecision(q, claimed, polling, cs, nil); err != nil {
				return err
			}
			return nil
		}
		if reviewerRefusal != "" || e.PipelineRunID != nil && e.Dispatch.Reviewer != "" && settingsRefuse(cs) {
			claimed, err := claimRow(q, id)
			if err != nil || claimed == nil {
				return err
			}
			if reviewerRefusal != "" {
				reason = reviewerRefusal
			}
			if e.PipelineRunID != nil {
				if err := raiseReviewerProblem(q, deref(e.projectID()), *e.PipelineRunID, "", reason); err != nil {
					return err
				}
			}
			claimed.State, claimed.StopDetail = "failed", reason
			claimed.WaitReason, claimed.WaitDetail = nil, nil
			delete(claimed.rest, "waitReason")
			delete(claimed.rest, "waitDetail")
			claimed.rest["finishedAt"] = jsonBytes(nowMs())
			if e.PipelineRunID != nil {
				claimed.rest["error"] = jsonBytes(pipelineStepError{Code: "reviewer-setup", Message: reason})
			} else {
				claimed.rest["error"] = jsonBytes(reason)
			}
			if err := executionPut(q, claimed); err != nil {
				return err
			}
			if err := q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id}); err != nil {
				return err
			}
			if reviewerSession.CreatedBySessionID != "" {
				child := &agentExecution{ID: id, SessionID: e.SessionID}
				status := "failed to place the review. " + reason
				if detachedReview(&reviewerSession) {
					// Placement failed before any native turn. The caller gets the reason in this transaction.
					if err := deliverReviewResult(q, &reviewerSession, child, status, nil, "", "Fleet could not place the review"); err != nil {
						if pgCode(err) != "" {
							return err
						}
						if err := queueReviewResult(q, id, status); err != nil {
							return err
						}
					}
				} else if err := wake(q, child, status); err != nil {
					return err
				}
			}
			return recordDecision(q, claimed, polling, cs, nil)
		}
		// Nothing the director and project may use can start: name that, not the first skipped subscription, and raise
		// it as one stall Problem (the subscription digest would blame a paused subscription instead).
		eligibility, eligibilityCause, eligibilityFix := false, "", ""
		if r, fix, c := eligibilityWaitFor(cs, deref(e.DirectedBy), deref(e.projectID()), e.Dispatch != nil && deref(e.Dispatch.Host) != ""); c != "" {
			reason, cause, eligibility, eligibilityCause, eligibilityFix = r+". "+fix, c, true, r, fix
		}
		blocked := stallCandidates(cs, held)
		var quota *dispatchQuotaWait
		if !eligibility {
			quota = observedDispatchQuotaWait(blocked, reason, nowMs())
		}
		code, _ := ClassifyCauseString(cause)
		if code == RefusalSubscriptionLimit && quota == nil && first != nil {
			if hostWait := competingHostWait(blocked, first.Harness); hostWait != "" {
				code = hostWait
			}
		}
		// Every distinct host refusal explains the wait, for a new run without a prior home too (T-FLT-1142).
		details := cs
		if eligibility {
			details = eligibilityDetailCandidates(cs)
		}
		reason += hostRefusalDetail(details, reason)
		if quota != nil {
			quota.Detail = reason
		}
		// Hosts refused this start only when placement reached them: an eligibility wait (no route the director and
		// project may use) is gated before host candidates exist, so it names no refusing host.
		var refused map[string]string
		if !eligibility {
			refused = hostRefusalMap(eligibleRoutes(details))
		}
		var observedPlacement *placementWait
		if placementStallLabel(code, reason) != "" || code == RefusalHostBrowserGrant {
			observedPlacement = &placementWait{Code: code, Detail: reason}
		}
		cur := &e
		// A wait for a home with an unmeasured capability keeps its start, also past the hold when no other route can
		// take the run and while a stopped route is the wait reason. Only that wait keeps it: the wait text is the same
		// when the probe then fails.
		probeHold := probeWaits(cs)
		_, pauseHold := harnessOut(&e, k, cs, nowMs())
		defect := placementDefectWait(blocked)
		tellWait := func(cur *dispatchExecution) bool {
			return cur.StartWaitSince != nil && cur.StartWaitTold == nil && nowMs()-*cur.StartWaitSince >= startWaitShown.Milliseconds()
		}
		waitChanged := func(cur *dispatchExecution) bool {
			return cur.StartWaitSince == nil || tellWait(cur) || deref(cur.WaitDetail) != reason || valueOr(cur.QuotaWait) != valueOr(quota) ||
				valueOr(cur.PlacementWait) != valueOr(observedPlacement) || !maps.Equal(cur.HostRefusals, refused) ||
				probeHold != (cur.HomeProbeWaitSince != nil) || pauseHold != (cur.PauseWaitSince != nil) || defect != isTrue(cur.PlacementDefect)
		}
		if waitChanged(cur) {
			claimed, err := claimRow(q, id)
			if err != nil {
				return err
			}
			if claimed == nil {
				return nil
			}
			cur = claimed
		}
		changed := waitChanged(cur)
		if changed {
			kind := waitKindOf(cause)
			if tellWait(cur) {
				cur.StartWaitTold = new(true)
			} else if cur.StartWaitTold != nil {
				cur.StartWaitTold = new(false)
			}
			if cur.StartWaitSince == nil {
				cur.StartWaitSince = ptr(nowMs())
			}
			cur.WaitReason, cur.WaitDetail = &kind, &reason
			cur.QuotaWait, cur.PlacementWait, cur.HostRefusals = quota, observedPlacement, refused
			cur.PlacementDefect = nil
			if defect {
				cur.PlacementDefect = new(true)
			}
			cur.Dispatch = e.Dispatch
			if !probeHold {
				cur.HomeProbeWaitSince = nil
			} else if cur.HomeProbeWaitSince == nil {
				cur.HomeProbeWaitSince = ptr(nowMs())
			}
			if !pauseHold {
				cur.PauseWaitSince = nil
			} else if cur.PauseWaitSince == nil {
				cur.PauseWaitSince = ptr(nowMs())
			}
			if held != nil && cause == "host:"+held.Host+":updating" {
				if cur.HomeUpdateWaitSince == nil {
					cur.HomeUpdateWaitSince = ptr(nowMs())
				}
			} else {
				cur.HomeUpdateWaitSince = nil
			}
			delete(cur.rest, "waitReason")
			delete(cur.rest, "waitDetail")
			if err := executionPut(q, cur); err != nil {
				return err
			}
			if err := q.db().DispWaitReason(q.ctx(), db.DispWaitReasonParams{ID: id, WaitReason: &kind}); err != nil {
				return err
			}
			if err := recordDecision(q, cur, polling, cs, nil); err != nil {
				return err
			}
			if settingsRefuse(cs) {
				// Only a changed setting lets it start: an agent gap, so System › Agents shows the class and its setting.
				if err := dispatchGap(q, id, cur.projectID(), cause, reason); err != nil {
					return err
				}
			}
		}
		var holder string
		if m := causeHost.FindStringSubmatch(cause); m != nil {
			if hv, ok := k.hosts[m[1]]; ok {
				holder = deref(hv.Holder)
			}
		} else if first != nil && first.Subscription != nil {
			holder = deref(first.Subscription.Holder)
		}
		if proposal, err := pinsProposalTrial(q, cur); err != nil || proposal {
			return err // the proposal's line on the coordinator's list names the wait (pins_proposals.go), never the subscription's Problem
		}
		if !eligibility {
			afterCommit(q, func() {
				st.addSubscriptions(blocked, id, cur.CreatedAt)
				if !changed && quota != nil && code == RefusalSubscriptionLimit {
					if span := obs.From(q.ctx()); span != nil && span.Name == "dispatch.execution" {
						span.Set("fleet.dispatch.quota_wait_unchanged", "true")
					}
				}
			})
		}
		if (eligibility || subscriptionCause(first) == "") && cause != contract.ForgePermissionDenied &&
			!strings.HasSuffix(cause, ":"+antigravitySandboxWrite) && !strings.HasSuffix(cause, ":"+antigravitySandboxMeasuring) && !isBackpressureCause(cause) &&
			!strings.HasPrefix(cause, "route:") { // route health owns that wait and its Problem (routetest.go)
			s := dispatchStall{reason: reason, director: deref(cur.DirectedBy), ask: holder, projectID: deref(cur.projectID())}
			if first != nil && first.unprobedModel {
				s.fix = unprobedModelFix
			}
			if strings.HasSuffix(cause, browserGrantCause) {
				s.ask, s.fix = "", browserGrantFix // the owner acts, not the host's holder
			}
			if strings.HasSuffix(cause, taskCapabilityCause) {
				s.fix = "Fleet starts the task by itself once this is repaired."
			}
			if eligibility {
				s.reason, s.fix = eligibilityCause, eligibilityFix
			}
			afterCommit(q, func() { st.add(cause, s) })
		}
		// A login that reported no model list keeps its candidate out of the work wherever it ranks: name it, with
		// the probe that clears it, even when another candidate's skip is the run's wait reason.
		for _, c := range blocked {
			if c.unprobedModel && c.Subscription != nil {
				s := dispatchStall{reason: c.Skipped, director: deref(cur.DirectedBy), ask: deref(c.Subscription.Holder),
					projectID: deref(cur.projectID()), fix: unprobedModelFix}
				key := c.Cause
				afterCommit(q, func() { st.add(key, s) })
			}
		}
	}
	return nil
}

// dispatchStallsSet sets the stall problems of one pass. Only the stall causes this pass raises: a key, budget-ask or
// other area's question keeps its cause.
func dispatchStallsSet(q *Request, st *dispatchStalls) error {
	stalls := make([]Problem, 0, len(st.order))
	for _, cause := range st.order {
		c := st.causes[cause]
		tail := " Change the setting to let it start."
		switch {
		case c.fix != "" && c.ask != "" && c.ask != c.director:
			tail = fmt.Sprintf(" %s Ask %v.", c.fix, c.ask)
		case c.fix != "":
			tail = " " + c.fix
		case c.ask != "" && c.ask != c.director:
			tail = fmt.Sprintf(" Ask %v, or change the setting.", c.ask)
		}
		stalls = append(stalls, Problem{Cause: cause, Text: fmt.Sprintf("Work is waiting: %v.%s", c.reason, tail), ProjectID: c.projectID})
	}
	held, err := q.db().ProblemsOpenOf(q.ctx(), db.ProblemsOpenOfParams{Pattern: ptr(dispatchStallCauses), Source: ptr("")})
	if err != nil {
		return err
	}
	// A busy session can hide a placement refusal. Such a sweep cannot establish recovery.
	return reconcileProblemSet(q, "", held, stalls, !st.skipped, nil)
}

func runningByHost(q *Request) ([]db.DispRunningByHostRow, error) {
	return walkingIndex(q, func() ([]db.DispRunningByHostRow, error) { return q.db().DispRunningByHost(q.ctx()) })
}

func (k *dispatchContext) loadRunning(q *Request) error {
	rows, err := runningByHost(q)
	if err != nil {
		return err
	}
	k.running = make(map[string]int64, len(rows))
	k.runningAgents = make(map[string]int64, len(rows))
	for _, r := range rows {
		k.running[r.HostID] = int64(r.N)
		k.runningAgents[r.HostID] = int64(r.AgentRuns)
	}
	return nil
}

const defaultHostConcurrencyLimit int64 = 6

// effectiveHostConcurrencyLimit returns the effective concurrent run limit for a host:
// explicit maxConcurrent when configured (> 0), else for a configured executing host with a fresh load
// reading Fleet's default (6) bounded by observed CPUs when lower, else fresh observed CPUs for an
// unconfigured host, else 0 (unknown).
func effectiveHostConcurrencyLimit(maxConcurrent *int64, configured bool, load *hostLoadObservation, now int64) int64 {
	if configured && maxConcurrent != nil && *maxConcurrent > 0 {
		return *maxConcurrent
	}
	if !usableHostLoad(load, now) {
		return 0
	}
	if !configured {
		if load.Cpus != nil && *load.Cpus > 0 {
			return *load.Cpus
		}
		return 0
	}
	if load.Cpus != nil && *load.Cpus > 0 && *load.Cpus < defaultHostConcurrencyLimit {
		return *load.Cpus
	}
	return defaultHostConcurrencyLimit
}

// slotsFull: the host takes no further run of this task. The task its holder approved for recovery
// (hosts_update rescueTaskId) may take one slot over the limit; every other admission check still applies to it.
func slotsFull(running, slots int64, rescueTaskID, taskID *string) bool {
	if slots <= 0 || running < slots {
		return false
	}
	return running > slots || rescueTaskID == nil || taskID == nil || *rescueTaskID != *taskID
}

func hostConcurrencyLimit(hv dispatchHost, load *hostLoadObservation, now int64) int64 {
	return effectiveHostConcurrencyLimit(hv.MaxConcurrent, hv.ID != "", load, now)
}

func isBackpressureCause(cause string) bool {
	return strings.HasSuffix(cause, ":disk_budget") || strings.HasSuffix(cause, ":overloaded") || strings.HasSuffix(cause, ":concurrency") || strings.HasSuffix(cause, ":updating")
}

// publishes: the run may publish to the project's forge (push its branch, open a pull or merge request). It depends
// on what the run does, not where it runs: a pipeline agent step publishes when its profile or step says so
// (stepPublishes: coding-worker in coding-task), any other start when it has write access. A Lab trial measures a method
// and never publishes, nor does a read-only start. A run that does not publish needs no forge login (DAM Lab,
// 2026-11-25: Claude trials failed forge-actor-auth-unready on owner-mac).
func publishes(e *dispatchExecution) bool {
	if p, ok := profileOf(e.AgentConfig); ok && fleetDesigner(deref(e.projectID()), p.ID) {
		return false
	}
	if deref(e.ExperimentID) != "" || e.Dispatch != nil && deref(e.Dispatch.Access) == "read" {
		return false
	}
	if deref(e.PipelineStepID) != "" {
		return e.StepPublishes
	}
	return true
}

// withoutForge: the project settings a run that does not publish receives: execution.forge off, so the executor sets up
// no publishing tools and checks no forge login.
func withoutForge(project map[string]json.RawMessage) {
	ex := map[string]json.RawMessage{}
	if raw, ok := project["execution"]; ok && json.Unmarshal(raw, &ex) != nil {
		return
	}
	if raw, ok := ex["forge"]; !ok || string(raw) != "true" {
		return
	}
	ex["forge"] = json.RawMessage("false")
	project["execution"] = jsonBytes(ex)
}

// withoutCheckout: the start of a run without a checkout names no repository, host checkout, publishing tool or
// project dev environment, so no executor, older ones included, opens one. Declared instruction sources keep their
// repositories and host checkouts in their own binding.
func withoutCheckout(p *contract.StartPayload, host string) error {
	if raw := p.Project["contextSources"]; jsonGiven(raw) && p.ContextSourceBindings == nil {
		sources, err := contract.ParseContextSources(raw)
		if err == nil && len(sources) != 0 { // invalid sources are the executor's to report
			var repos, environments []json.RawMessage
			_ = json.Unmarshal(p.Project["repos"], &repos)
			_ = json.Unmarshal(p.Project["environments"], &environments)
			if p.ContextSourceBindings, err = reviewContextSourceBindings(sources, repos, environments, host); err != nil {
				return err
			}
		}
	}
	for _, field := range []string{"repos", "environments", "worktree"} {
		delete(p.Project, field)
	}
	p.WorkingDirectory = nil
	withoutForge(p.Project)
	ex := map[string]json.RawMessage{}
	if raw, ok := p.Project["execution"]; ok && json.Unmarshal(raw, &ex) == nil && ex["environment"] != nil {
		delete(ex, "environment")
		p.Project["execution"] = jsonBytes(ex)
	}
	return nil
}

// passingCause: a skip that clears without anyone changing a setting: the host comes back, finishes its update or
// load, a subscription limit resets, a budget or a paused host or subscription is resumed.
func passingCause(cause string) bool {
	if code, _ := ClassifyCauseString(cause); code != "" {
		if def, ok := LookupRefusalCause(code); ok {
			return def.Class == ClassPassing
		}
	}
	return false
}

// settingsRefuse: no candidate can run the work and none waits on a passing cause, so only a changed setting
// (environments, host project roots, forge, connections, subscriptions, harness or model) lets it start.
func settingsRefuse(cs []*candidate) bool {
	for _, c := range cs {
		if c.Skipped == "" || passingCause(c.Cause) {
			return false
		}
	}
	return true
}

// pinnedHostLacks: the run names its host and no subscription of its harness is bound to that host at all (the cause
// rankCandidates gives it, host:<id>:subscription:<harness>). No pass can start it there, unlike a subscription that
// exists and is at its limit, an offline host or a design offer still sealed: those pass and the run keeps waiting.
func pinnedHostLacks(e *dispatchExecution, cs []*candidate) bool {
	if e.Dispatch == nil || deref(e.Dispatch.Host) == "" || len(cs) == 0 {
		return false
	}
	lacks := "host:" + *e.Dispatch.Host + ":subscription:" + e.Dispatch.Harness
	for _, c := range cs {
		if c.Cause != lacks {
			return false
		}
	}
	return true
}

// dispatchStallCauses: the causes a dispatch pass raises and closes (problemsSet).
const dispatchStallCauses = `^(subscription|placement|director|execution|route):|^host:(?![^:]+:(` + antigravitySandboxWrite + `|` + antigravitySandboxMeasuring + `)$)|^budget:.*:reached$`

// claimRow locks an execution's row for this transaction and returns it while it is still claimable, nil otherwise.
// executionStop takes the same row lock; every dispatch write of a queued execution goes through here.
func claimRow(q *Request, id string) (*dispatchExecution, error) {
	if err := q.db().DispExecLock(q.ctx(), id); err != nil {
		return nil, err
	}
	e, err := executionGetAs[dispatchExecution](q, id)
	if err != nil {
		return nil, err
	}
	if !claimable(&e) {
		return nil, nil
	}
	return &e, nil
}

// claimable: queued agent work no host has and no stop asked for.
func claimable(e *dispatchExecution) bool {
	return e.Dispatch != nil && e.HostID == nil && e.State == "preparing" && !isTrue(e.StopRequested)
}

// dispatchSession: the session record fields startCommand reads and writes; other fields stay in rest.
type dispatchSession struct {
	ID                  string                     `json:"id"`
	DeliveryID          string                     `json:"deliveryId,omitempty"`
	TaskID              string                     `json:"taskId,omitempty"`
	PipelineRunID       *string                    `json:"pipelineRunId,omitempty"`
	Account             *string                    `json:"account,omitempty"`
	AgentConfig         json.RawMessage            `json:"agentConfig,omitempty"`
	Setup               *string                    `json:"setup,omitempty"`
	NativeSessionID     *string                    `json:"nativeSessionId,omitempty"`
	ForkNativeSessionID string                     `json:"forkNativeSessionId,omitempty"`
	PendingHandoffID    string                     `json:"pendingHandoffId,omitempty"`
	PMRolloverSeq       int64                      `json:"pmRolloverSeq,omitempty"`
	Role                *string                    `json:"role,omitempty"`
	Access              *string                    `json:"access,omitempty"`
	Branch              *bool                      `json:"branch,omitempty"`
	Starter             string                     `json:"starter,omitempty"`
	WorkspaceSnapshots  map[string]json.RawMessage `json:"workspaceSnapshots,omitempty"`
	ReviewChoice        string                     `json:"reviewChoice,omitempty"`
	ReviewHead          string                     `json:"reviewHead,omitempty"`
	ReviewRecovery      *reviewRecoveryBinding     `json:"reviewRecovery,omitempty"`
	StartBaseBranch     string                     `json:"startBaseBranch,omitempty"`
	StartRepo           string                     `json:"startRepo,omitempty"`
	SiteTargetID        string                     `json:"siteTargetId,omitempty"`
	BotID               *string                    `json:"-"`
	row                 db.Session                 `json:"-"`
	rest                recordRest

	ModelBinding *modelClassBinding `json:"modelBinding,omitempty"`
}

type dispatchSessionPayload struct {
	DeliveryID          string                     `json:"deliveryId,omitempty"`
	Account             *string                    `json:"account,omitempty"`
	AgentConfig         json.RawMessage            `json:"agentConfig,omitempty"`
	Setup               *string                    `json:"setup,omitempty"`
	NativeSessionID     *string                    `json:"nativeSessionId,omitempty"`
	ForkNativeSessionID string                     `json:"forkNativeSessionId,omitempty"`
	PendingHandoffID    string                     `json:"pendingHandoffId,omitempty"`
	PMRolloverSeq       int64                      `json:"pmRolloverSeq,omitempty"`
	Role                *string                    `json:"role,omitempty"`
	Access              *string                    `json:"access,omitempty"`
	Branch              *bool                      `json:"branch,omitempty"`
	Starter             string                     `json:"starter,omitempty"`
	WorkspaceSnapshots  map[string]json.RawMessage `json:"workspaceSnapshots,omitempty"`
	ReviewChoice        string                     `json:"reviewChoice,omitempty"`
	ReviewHead          string                     `json:"reviewHead,omitempty"`
	ReviewRecovery      *reviewRecoveryBinding     `json:"reviewRecovery,omitempty"`
	StartBaseBranch     string                     `json:"startBaseBranch,omitempty"`
	StartRepo           string                     `json:"startRepo,omitempty"`
	SiteTargetID        string                     `json:"siteTargetId,omitempty"`

	ModelBinding *modelClassBinding `json:"modelBinding,omitempty"`
}

func (s *dispatchSession) UnmarshalJSON(b []byte) error {
	type plain dispatchSession
	return restDecode(b, (*plain)(s), &s.rest)
}

func (s dispatchSession) MarshalJSON() ([]byte, error) {
	type plain dispatchSession
	return restEncode(plain(s), s.rest)
}

func dispatchSessionByID(q *Request, id string) (dispatchSession, error) {
	var s dispatchSession
	if id == "" {
		return s, errNotFound
	}
	row, err := q.db().SessionByID(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, errNotFound
	}
	if err != nil {
		return s, err
	}
	if len(row.Payload) > 0 {
		if err := json.Unmarshal(row.Payload, &s); err != nil {
			return s, err
		}
	}
	s.ID = row.ID
	s.TaskID = deref(row.TaskID)
	s.PipelineRunID = row.PipelineRunID
	s.BotID = row.BotID
	s.row = row
	return s, nil
}

func dispatchSessionPut(q *Request, s *dispatchSession) error {
	p := dispatchSessionPayload{
		DeliveryID:          s.DeliveryID,
		Account:             s.Account,
		AgentConfig:         s.AgentConfig,
		ModelBinding:        s.ModelBinding,
		Setup:               s.Setup,
		NativeSessionID:     s.NativeSessionID,
		ForkNativeSessionID: s.ForkNativeSessionID,
		PendingHandoffID:    s.PendingHandoffID,
		PMRolloverSeq:       s.PMRolloverSeq,
		Role:                s.Role,
		Access:              s.Access,
		Branch:              s.Branch,
		Starter:             s.Starter,
		WorkspaceSnapshots:  s.WorkspaceSnapshots,
		ReviewChoice:        s.ReviewChoice,
		ReviewHead:          s.ReviewHead,
		ReviewRecovery:      s.ReviewRecovery,
		StartBaseBranch:     s.StartBaseBranch,
		StartRepo:           s.StartRepo,
		SiteTargetID:        s.SiteTargetID,
	}
	payload, err := restEncode(p, s.rest)
	if err != nil {
		return err
	}
	row := s.row
	row.ID = s.ID
	row.TaskID = strPtr(s.TaskID)
	row.PipelineRunID = s.PipelineRunID
	return sessionPutRow(q, row, payload)
}

// dispatchStartCommand: the typed start command record written by startCommand.
type dispatchStartCommand struct {
	ID          string          `json:"id"`
	ExecutionID string          `json:"executionId"`
	SessionID   string          `json:"sessionId"`
	HostID      string          `json:"hostId"`
	Kind        string          `json:"kind"`
	Status      string          `json:"status"`
	HandedOut   bool            `json:"handedOut"`
	Payload     json.RawMessage `json:"payload"`
}

// nativeFor: the session's native id when the run starts on the host of its last run. A native session lives in that
// host's harness home, so on another host the executor refuses to resume it ("native account/session binding
// mismatch") on every run. Omit the ID when starting a fresh native session.
func nativeFor(native, last *string, host string) *string {
	if lastHost := deref(last); lastHost != "" && lastHost != host {
		return nil
	}
	return strPtr(native)
}

// nativeAccount: the subscription the session's native session lives under: the account of the run that last reported
// it, else of the session's last started run (the dispatch record's lastAccount).
func nativeAccount(q *Request, s *dispatchSession, last *string) (string, error) {
	var natives map[string]agentNative
	_ = json.Unmarshal(s.rest["nativeSessions"], &natives)
	for _, n := range natives {
		if n.NativeSessionID != deref(s.NativeSessionID) || n.ExecutionID == "" {
			continue
		}
		run, err := executionMaybe(q, n.ExecutionID)
		if err != nil {
			return "", err
		}
		if run != nil {
			if id := effectiveAccountID(run.EffectiveAccount); id != "" {
				return id, nil
			}
		}
	}
	return deref(last), nil
}

// nativeReporter: the run that last reported the session's native session.
func nativeReporter(s *dispatchSession) string {
	var natives map[string]agentNative
	_ = json.Unmarshal(s.rest["nativeSessions"], &natives)
	var last agentNative
	for _, n := range natives {
		if n.NativeSessionID == deref(s.NativeSessionID) && n.ExecutionID != "" && (last.ExecutionID == "" || n.CapturedAt > last.CapturedAt) {
			last = n
		}
	}
	return last.ExecutionID
}

// accountMoved: the run starts under another subscription than the one its session's native session lives under. That
// session is in the account's harness home, so the executor refuses to resume it under this one, as on another host.
func accountMoved(nativeAccount string, binding *resolvedAccount) bool {
	return nativeAccount != "" && binding != nil && binding.AccountID != "" && binding.AccountID != nativeAccount
}

const checkoutOriginRepositoryWait = "Checkout origin verification needs exactly one repository of the project"

// taskWorkerOperationNames: the Fleet operations a task run without the profile's full set gets. A Fleet reader-watch
// task also reads its linked problems and their delivery, under the run's own grants and RLS (T-FLT-1202).
func taskWorkerOperationNames(q *Request, task string, person *Person) []string {
	names := []string{"questions_withdraw", "analytics_series", "analytics_series_expand", liveIndicesOperation, "analytics_task_time", "live_host_history"}
	t, err := taskLoad(q, task)
	if err != nil {
		return names
	}
	if deref(t.CreatedBy) == "fleet" && problemTaskTitle(t.Title) {
		names = append(names, "problem_get", "delivery_status")
	}
	// Expose the one-time operation and its existing proof probe to its owning worker.
	// Operation authorization uses the live actor and scope, not the task code.
	if person.Owner && deref(t.ProjectID) == tightCleanupProject && deref(t.Code) == "T-FLT-1697" {
		names = append(names, tightCleanupOperation, "subscription_limits_refresh")
	}
	return names
}

// checkoutOriginMarked: the execution's start requires checkout origin verification.
func checkoutOriginMarked(e *dispatchExecution) bool {
	return e.Dispatch != nil && (e.Dispatch.VerifyCheckoutOrigin || jsonGiven(e.Dispatch.rest[taskWriterRepositoryField]))
}

// startCommand: the start command of a claimed execution, from the session as it is now and the chosen binding.
// A marked execution (verifyCheckoutOrigin) or a bound task writer (taskWriterRepo) starts with the flag and its one
// repository.
func (a *App) startCommand(q *Request, e *dispatchExecution, host string, binding *resolvedAccount) (dispatchStartCommand, error) {
	var none dispatchStartCommand
	liveSession, err := dispatchSessionByID(q, e.SessionID)
	if err != nil {
		return none, err
	}
	// The run's model, effort and profile come from one record: a standing conversation still holds the profile revision
	// before a change, and the host refuses a model that differs from the profile's.
	if jsonIsObject(e.AgentConfig) {
		liveSession.AgentConfig = e.AgentConfig
	}
	task := firstString(e.DeliveryID, liveSession.DeliveryID, liveSession.TaskID)
	var d dispatchSpec
	if e.Dispatch != nil {
		d = *e.Dispatch
	}
	dp := d.payload()
	profile, _ := profileOf(liveSession.AgentConfig)
	design := fleetDesigner(deref(d.ProjectID), profile.ID)
	writes := deref(d.ProjectID) == "fleet" && !design && deref(liveSession.Access) != "read" && deref(d.Access) != "read"
	reviewChoice := rawText(liveSession.rest["reviewChoice"])
	if (profile.ID == codexReviewProfile || reviewChoice != "") &&
		(deref(d.ProjectID) == "" || deref(d.Access) != "read" || d.Branch == nil || *d.Branch) {
		return none, fail(403, "Reviewer requires a detached read-only project checkout")
	}
	if project := deref(d.ProjectID); profile.ID == codexReviewProfile && liveSession.PipelineRunID == nil && project != fleetReviewProject {
		mapped := presetSettingsOf(projectSettingsOf(q, project)).Roles["reviewer"]
		picker, _ := jsonBool(liveSession.rest["reviewPicker"])
		if mapped != codexReviewProfile && !(picker && standardReviewChoice(mapped) != "" || reviewChoice != "" && e.ParentExecutionID != nil) {
			return none, fail(403, "Codex reviewer requires the project reviewer role")
		}
	}
	if design {
		if deref(liveSession.Role) != "designer" || presetSettingsOf(projectSettingsOf(q, "fleet")).Roles["designer"] != designProfileID {
			return none, fail(403, "Fleet Design requires the official designer role")
		}
		if task != "" {
			if err := q.db().TaskLifecycleLock(q.ctx(), task); err != nil {
				return none, err
			}
			t, err := taskLoad(q, task)
			if err != nil {
				return none, err
			}
			if err := designStageAllowsStart(t); err != nil {
				return none, err
			}
		}
	}
	if !writes {
		if err := taskAllowsWork(q, task); err != nil {
			return none, err
		}
	}
	e.HostID = &host
	if liveSession.Account != nil || binding != nil {
		e.RequestedAccount = jsonBytes(liveSession.Account)
	}
	if binding != nil {
		e.EffectiveAccount = jsonBytes(binding)
	}
	var cfg map[string]json.RawMessage
	var prof dispatchAgentProfile
	if jsonIsObject(liveSession.AgentConfig) {
		_ = json.Unmarshal(liveSession.AgentConfig, &cfg)
		_ = lenientDecode(liveSession.AgentConfig, &prof)
		for _, key := range contract.ProfileLineKeys {
			delete(cfg, key)
		}
	}
	setup := "run"
	if liveSession.Setup != nil {
		setup = *liveSession.Setup
	}
	effort, _ := jsonText(e.Effort)
	// The start payload is contract.StartPayload, field by field: the enqueue extras (inputs, skills, webRoute) are named
	// fields, never a blind merge over the fields above (C7).
	input := deref(d.Input)
	briefProject := firstString(deref(d.ProjectID), deref(liveSession.row.ProjectID))
	if d.ProjectID != nil && liveSession.row.ProjectID != nil && *d.ProjectID != *liveSession.row.ProjectID {
		return none, fail(403, "Task brief session project mismatch")
	}
	briefTask := task
	if briefTask == "" {
		row, err := q.db().ExecutionByID(q.ctx(), e.ID)
		if err != nil {
			return none, err
		}
		if deref(row.ProjectID) == briefProject {
			briefTask = deref(row.ReviewTaskID)
		}
	}
	if briefTask == "" && liveSession.PipelineRunID != nil {
		raw, err := q.db().PipelineRun(q.ctx(), *liveSession.PipelineRunID)
		if err != nil {
			return none, err
		}
		var run runRecord
		if err := json.Unmarshal(raw, &run); err != nil {
			return none, err
		}
		if run.project() == briefProject {
			briefTask = firstString(run.DeliveryID, run.TaskID)
		}
	}
	workReportOnly := isWorkReportCheck(deliveryCheckOf(liveSession.rest))
	hasAgreement, readsAgreement := false, false
	if briefTask != "" {
		anchors, err := q.db().FplanAnchorsForTask(q.ctx(), db.FplanAnchorsForTaskParams{ProjectID: briefProject, LinkedTask: briefTask})
		if err != nil {
			return none, err
		}
		hasAgreement = len(anchors) > 0
		readsAgreement = hasAgreement
		head, err := taskStartText(q, briefTask, briefProject)
		if err != nil {
			return none, err
		}
		if head != "" {
			if err := takesTaskText(q, e.ID, briefTask); err != nil {
				return none, err
			}
			notice, err := deliveryVerifierNotice(q, briefTask, liveSession.ID)
			if err != nil {
				return none, err
			}
			if notice != "" {
				head += "\n" + notice + "\n"
			}
			sources, err := taskRemainderSources(q, briefTask, strPtr(briefProject))
			if err != nil {
				return none, err
			}
			for _, source := range sources {
				readsAgreement = readsAgreement || len(source.Agreement) != 0
				head += fmt.Sprintf("\nRetained requirement dispositions from %s. Only carried conditions apply to this task.\n%s\n",
					source.Task, jsonBytes(source.Conditions))
			}
			input = head + "\n" + input
		}
	}
	readsAgreement = readsAgreement && !workReportOnly
	if readsAgreement {
		input = "This task has an accepted agreement. Before the first call, load the fplan_get input schema. " +
			"For direct Claude calls, use ToolSearch with query \"select:mcp__fleet__fplan_get\". " +
			"In Code Mode, read the fplan_get entry from fleet.$tools(). " +
			"Call fplan_get with taskId " + briefTask + " (the bound task UUID) for the source outcomes, current revision and verification criteria.\n" + input
	}
	var earlier []contract.EarlierReview
	if liveSession.ReviewHead != "" && briefTask != "" {
		if earlier, err = earlierReviews(q, liveSession.row.ID, briefTask, liveSession.ReviewHead); err != nil {
			return none, err
		}
	}
	p := &contract.StartPayload{EarlierReviews: earlier, Harness: ptr(harnessOfProfile(liveSession.AgentConfig)), Text: strPtr(input), Setup: strPtr(setup),
		WorkspaceKey: strPtr(d.WorkspaceKey), WorkingDirectory: strPtr(d.WorkingDirectory), Model: strPtr(e.Model), Effort: strPtr(effort),
		Instructions: ptr(defaultInstructions), ObserveNativeSpawn: ptr(e.LaunchTriggerID != "")}
	if binding != nil {
		p.Account = strPtr(binding.Binding)
		if binding.verifyQuotaIdentity {
			p.VerifyQuotaIdentity = ptr(true)
		}
	}
	if pid := deref(d.ProjectID); pid != "" {
		if !jsonGiven(e.ProjectSnapshot) { // queued before project snapshots: freeze the project as it is now
			snapObj, err := projectSnapshotOf(q, pid)
			if err != nil {
				return none, err
			}
			e.ProjectSnapshot = jsonBytes(snapObj)
		}
	}
	var snapshot *projectSnapshot
	if jsonGiven(e.ProjectSnapshot) {
		var snap projectSnapshot
		if lenientDecode(e.ProjectSnapshot, &snap) == nil {
			snapshot = &snap
		}
	}
	if pid := deref(d.ProjectID); pid != "" {
		p.ProjectId = &pid
		if snapshot != nil && len(snapshot.Settings) > 0 {
			_ = json.Unmarshal(snapshot.Settings, &p.Project)
		}
		if design {
			if err := restrictFleetDesignStart(p, cfg, host); err != nil {
				return none, err
			}
		} else if !publishes(e) {
			withoutForge(p.Project)
		}
	}
	noCheckout := contract.RunsWithoutCheckout(deref(p.Harness), liveSession.AgentConfig)
	if pid := deref(d.ProjectID); pid != "" && !noCheckout {
		pin, err := dispatchRepoPin(q, liveSession, design)
		if err != nil {
			return none, err
		}
		writer := taskWriterSession(liveSession, design)
		if pin != "" && liveSession.StartRepo == "" && writer {
			// A writer conversation opened before its binding (or by another path than session_start) freezes the
			// task's repository now: a later change of the task's repository applies to its next conversation.
			s, err := sessionByID(q, liveSession.ID)
			if err != nil {
				return none, err
			}
			if err := bindTaskWriter(q, &s); err != nil {
				return none, err
			}
			if err := sessionPut(q, &s); err != nil {
				return none, err
			}
			liveSession.StartRepo, pin = s.StartRepo, s.StartRepo // the later session writes of this start carry it
			if liveSession.rest == nil {
				liveSession.rest = recordRest{}
			}
			liveSession.rest[taskWriterRepositoryField] = s.rest[taskWriterRepositoryField]
		}
		// Every writer start of a project with repositories verifies the checkout origin, bound or not.
		verify := d.VerifyCheckoutOrigin || jsonGiven(d.rest[taskWriterRepositoryField]) || writerVerifiesOrigin(q, pid, liveSession, design)
		if liveSession.ReviewHead != "" {
			if liveSession.StartRepo != "" && liveSession.ReviewRecovery == nil {
				if err := restrictReviewCheckout(q, pid, host, p, liveSession.StartRepo); err != nil {
					return none, err
				}
			}
			reviewCheckoutAt(p, liveSession.ReviewHead)
			if liveSession.ReviewRecovery != nil {
				p.ReviewBundle = &liveSession.ReviewRecovery.Bundle
			}
		} else if liveSession.StartBaseBranch != "" || pin != "" {
			if err := startFreshCheckoutAt(q, pid, p, liveSession.StartBaseBranch, pin); err != nil {
				return none, err
			}
		}
		if verify && liveSession.ReviewHead == "" {
			// The executor compares the checkout's and the worktree's origin with this one repository before it
			// fetches, reuses a worktree or starts the harness (execution-and-dispatch.md readiness and placement).
			if pin == "" {
				// A marked start of a single-repository project verifies that one repository.
				if repos := projectRepoSpecs(q, pid); len(repos) == 1 {
					if ref, ok := contract.ParseRepoRemote(repos[0].Remote, repos[0].Forge, repos[0].Host); ok {
						pin = ref.Provider + ":" + ref.Host + "/" + ref.Slug
					}
				}
				if pin == "" {
					return none, fail(409, checkoutOriginRepositoryWait)
				}
			}
			if err := restrictTaskCheckout(q, pid, host, p, pin); err != nil {
				return none, err
			}
			p.VerifyCheckoutOrigin = ptr(true)
		}
	}
	var snapSettings json.RawMessage
	if snapshot != nil {
		snapSettings = snapshot.Settings
	}
	if !design && !workReportOnly && gitNetworkOf(q, struct {
		AgentConfig     json.RawMessage `json:"agentConfig"`
		ProjectID       *string         `json:"projectId"`
		Role            *string         `json:"role"`
		ProjectSettings json.RawMessage `json:"projectSettings"`
	}{liveSession.AgentConfig, d.ProjectID, liveSession.Role, snapSettings}) {
		p.GitNetwork = ptr(true)
	}
	var opsDirector *Person // an agent with Fleet operations gets the generated capability section (agent_capabilities.go)
	var opsList []agentOperation
	// Match hostAgentPerson: a subscription take keeps the original requester's grants.
	toolPerson := q.peopleSnapshot().person(firstString(rawText(e.TakenFrom), deref(e.DirectedBy), deref(liveSession.row.DirectedBy)))
	if cfg != nil {
		p.AgentConfig, p.Instructions = cfg, ptr("")
		if e.ExperimentID == nil && e.PipelineRunID == nil && liveSession.PipelineRunID == nil &&
			deref(p.ProjectId) == harnessrelease.NativeBunProject && host == harnessrelease.NativeBunHost && profile.ID == "coding-worker" {
			p.NativeBun = ptr(true)
		}
		if design {
			if toolPerson != nil {
				p.FleetOperations = rawList(fleetOperationsFor(toolPerson, true))
			}
		} else if check := deliveryCheckOf(liveSession.rest); check != nil && len(check.Reads) > 0 {
			// Read again at the start: the role or the director may have lost a right since the admission.
			reads := check.Reads
			if readsAgreement { // its start text sends it to the plan, and no gap report names this read
				reads = append(slices.Clone(reads), "fplan_get")
			}
			ops, refusal := deliveryCheckOperations(jsonBytes(cfg), toolPerson, reads)
			p.FleetOperations = rawList(ops)
			if refusal != "" {
				p.Instructions = ptr(refusal)
			}
		} else if prof.FleetOperations && toolPerson != nil {
			opsDirector, opsList = toolPerson, fleetOperationsFor(toolPerson, false)
			p.FleetOperations = rawList(opsList)
		} else if toolPerson != nil && balancingAgent(q, profile.ID, deref(liveSession.Role), e.BotContext) {
			opsDirector = toolPerson
			for _, operation := range fleetOperationsFor(toolPerson, false) {
				if slices.Contains(balancingOperations, operation.Name) || operation.Name == "questions_withdraw" {
					opsList = append(opsList, operation)
				}
			}
			p.FleetOperations = rawList(opsList)
		} else if toolPerson != nil && (task != "" || hasAgreement) && deref(d.ProjectID) != "" {
			var names []string
			if task != "" {
				names = taskWorkerOperationNames(q, task, toolPerson)
				if publishes(e) && deref(liveSession.Access) != "read" {
					asks, err := ownerMergeProject(q, *d.ProjectID)
					if err != nil {
						return none, err
					}
					if asks {
						names = append(names, "approval_ask")
					}
				}
			}
			if readsAgreement {
				names = append(names, "fplan_get")
			}
			if hasAgreement {
				names = append(names, "fplan_apply")
				if task != "" {
					names = append(names, "entity_resolve")
				}
			}
			ops := make([]agentOperation, 0, len(names))
			for _, name := range names {
				op := contract.Operations[name]
				ops = append(ops, agentOperation{Name: name, Description: op.Description, InputSchema: op.AgentSchema()})
			}
			p.FleetOperations = rawList(ops)
		}
		if toolPerson != nil && !design && !workReportOnly && deref(d.ProjectID) != "" && e.ExperimentID == nil && e.PipelineRunID == nil && e.PipelineStepID == nil {
			readOnly := deref(liveSession.Access) == "read" || deref(d.Access) == "read"
			var site []agentOperation
			if err := withSavepoint(q, func(sub *Request) (err error) {
				site, err = runSiteOperations(sub, e.ID, toolPerson.Email, *d.ProjectID, readOnly)
				return err
			}); err != nil { // the run starts without the tool, and its instructions record why
				if q.ctx().Err() != nil {
					return none, err
				}
				log.Printf("execution %s starts without site_call: %v", e.ID, err)
				site = nil
				p.Instructions = ptr(strings.TrimSpace(deref(p.Instructions) + "\n\n" + siteToolMissing))
			}
			p.FleetOperations = append(p.FleetOperations, rawList(site)...)
			if opsDirector != nil {
				opsList = append(opsList, site...)
			}
		}
	}
	if len(dp.Inputs) > 0 {
		if err := json.Unmarshal(dp.Inputs, &p.Inputs); err != nil {
			return none, failf(400, "execution %s: pipeline inputs are not [{artifactId, path}]: %v", e.ID, err)
		}
	}
	if len(dp.Attachments) > 0 {
		inputs, attachments := startAttachments(e.ID, dp.Attachments)
		p.Inputs, p.Attachments = append(p.Inputs, inputs...), attachments
	}
	// Polls replay the stored command. A replacement command gets fresh selected input paths.
	commandID := newID()
	if writes {
		if err := attachDesignSources(q, task, e, host, commandID, p); err != nil {
			return none, err
		}
		if err := taskAllowsWork(q, task); err != nil {
			return none, err
		}
	}
	// Older saved profiles and queued turns may still select fdesign. It is
	// delivered once as inline text without requesting a native skill tool.
	p.Skills = slices.DeleteFunc(dp.Skills, func(raw json.RawMessage) bool {
		return agentView[pipelineSkill](raw).ID == fdesignSkill
	})
	p.WebRoute = strPtr(dp.WebRoute)
	if snapshot != nil {
		instruction := ""
		if p.Instructions != nil {
			instruction = *p.Instructions
		}
		for _, f := range snapshot.Context {
			instruction += "\n\nProject context " + f.Path + ":\n" + f.Text
		}
		p.Instructions = &instruction
		workspaces := liveSession.WorkspaceSnapshots
		if workspaces == nil {
			workspaces = map[string]json.RawMessage{}
		}
		key := host + ":" + deref(d.ProjectID) + ":" + deref(d.WorkspaceKey)
		if ws := workspaces[key]; len(ws) == 0 || string(ws) == "null" {
			workspaces[key] = jsonBytes(struct {
				ExecutionID      string          `json:"executionId"`
				ProjectID        *string         `json:"projectId"`
				WorkspaceKey     *string         `json:"workspaceKey"`
				Project          json.RawMessage `json:"project"`
				Revision         json.RawMessage `json:"revision"`
				ContentSha       json.RawMessage `json:"contentSha"`
				WorkingDirectory *string         `json:"workingDirectory"`
			}{e.ID, d.ProjectID, d.WorkspaceKey, nullRaw(snapshot.Settings), nullRaw(snapshot.Revision), nullRaw(snapshot.ContentSha), d.WorkingDirectory})
			liveSession.WorkspaceSnapshots = workspaces
			if err := dispatchSessionPut(q, &liveSession); err != nil {
				return none, err
			}
		}
		e.WorkspaceSnapshot = workspaces[key]
	}
	// The session's preset (presets.go): read access, no branch and its starter instruction, on every turn.
	if deref(liveSession.Access) == "read" || deref(d.Access) == "read" {
		p.ReadOnly = ptr(true)
	}
	if design || liveSession.Branch != nil && !*liveSession.Branch {
		p.Branch = ptr(false)
	}
	if st := liveSession.Starter; st != "" {
		p.Instructions = ptr(strings.TrimSpace(deref(p.Instructions) + "\n\nThis conversation's preset. " + st))
	}
	if line, err := zoneInstruction(q, deref(e.DirectedBy)); err != nil {
		return none, err
	} else if line != "" {
		p.Instructions = ptr(strings.TrimSpace(deref(p.Instructions) + "\n\n" + line))
	}
	if err := stagePMRollover(q, e, &liveSession, d, profile.ID, p.Project); err != nil {
		return none, err
	}
	if err := checkBotDispatchCompatibility(q, e, &liveSession, host, deref(p.Account), d); err != nil {
		return none, err
	}
	p.NativeSessionId = nativeFor(liveSession.NativeSessionID, d.Last, host)
	accountChange := false
	// A bot conversation's account change is decided above (checkBotDispatchCompatibility), with its own handoff.
	bot := e.BotContext != nil || deref(liveSession.BotID) != ""
	p.BotConversation = ptr(bot)
	if p.NativeSessionId != nil && !d.NativeStale && !bot {
		under, err := nativeAccount(q, &liveSession, d.LastAccount)
		if err != nil {
			return none, err
		}
		accountChange = accountMoved(under, binding) ||
			d.Homes != nil && d.Last != nil && !sameText(d.LastBinding, p.Account) ||
			under != "" && binding == nil && p.Account == nil
	}
	// Removing the working area also removes the native resume binding.
	// The next turn rebuilds the checkout and gets the retained transcript.
	worktreeGone, overfull, leftWorktree := false, false, false
	if reporter := nativeReporter(&liveSession); p.NativeSessionId != nil && reporter != "" {
		// A native session whose first turn, with the handoff, was refused as too long holds nothing else and is refused
		// again. A longer session that fills up is Claude's own to compact.
		row, err := q.db().ExecutionByID(q.ctx(), reporter)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
		if err == nil && row.State == db.ExecutionStateFailed && strings.Contains(deref(row.Problem), "Prompt is too long") {
			x, err := executionAs[dispatchExecution](row)
			if err != nil {
				return none, err
			}
			overfull = x.HandoffID != ""
		}
		if worktreeGone, err = q.db().DispWorktreeRemoved(q.ctx(), db.DispWorktreeRemovedParams{
			SessionID: liveSession.ID, HostID: host, WorkspaceKey: deref(d.WorkspaceKey), ReportedBy: reporter}); err != nil {
			return none, err
		}
		// A harness stores a session by its folder: one that began in a worktree does not resume in the session
		// folder of a run without a checkout. Decided here, so that every executor gets a start it can run.
		if noCheckout {
			if leftWorktree, err = q.db().DispStartNamedCheckout(q.ctx(), &reporter); err != nil {
				return none, err
			}
		}
	}
	nativeReset := e.NativeResumeOf != ""
	if d.NativeStale || accountChange || worktreeGone || leftWorktree || overfull || nativeReset || e.FreshContext {
		p.NativeSessionId = nil
	}
	fromHost := firstString(e.switchedFromHost, deref(d.Last))
	hostMoved := fromHost != "" && fromHost != host
	switchedHarness := e.switchedFromHarness != "" && e.switchedFromHarness != d.Harness
	moved := deref(liveSession.NativeSessionID) != "" && deref(p.NativeSessionId) == ""
	if e.BotContext != nil {
		applyBotContext(p, e.BotContext)
	}
	// agentDecorateStart completes the payload for the session's dispatch project/checkout and clears any pending handoff.
	sess := agentSession{ID: liveSession.ID, AgentConfig: liveSession.AgentConfig, Account: deref(liveSession.Account),
		ProjectID: deref(d.ProjectID), WorkingDirectory: deref(d.WorkingDirectory), WorkspaceKey: deref(d.WorkspaceKey),
		NativeSessionID: deref(p.NativeSessionId), ForkNativeSessionID: liveSession.ForkNativeSessionID, PendingHandoffID: liveSession.PendingHandoffID,
		BotID: deref(liveSession.BotID)}
	if e.FreshContext {
		sess.ForkNativeSessionID, sess.PendingHandoffID = "", ""
	} else if nativeReset {
		sess.ForkNativeSessionID = ""
	} else if sess.ForkNativeSessionID != "" && (liveSession.Account != nil || binding != nil) {
		lineage := agentView[agentForkOf](liveSession.rest["forkOf"])
		source, err := executionMaybeAs[dispatchExecution](q, deref(lineage.ExecutionID))
		if err != nil {
			return none, err
		}
		var prior resolvedAccount
		if source != nil {
			prior = agentView[resolvedAccount](source.EffectiveAccount)
		}
		var accountID string
		if binding != nil {
			accountID = binding.AccountID
		}
		if source == nil || deref(source.HostID) != host || prior.AccountID != accountID || !sameText(prior.Binding, p.Account) {
			sess.ForkNativeSessionID, liveSession.ForkNativeSessionID = "", ""
			delete(liveSession.rest, "forkNativeSessionId")
			if from := deref(lineage.ExecutionID); from != "" {
				turns, err := transcriptScoped(q, lineage.SessionID, &sess.ProjectID, hostMoveTurns, from)
				if err != nil {
					return none, err
				}
				strategy := "account_change"
				if source != nil && deref(source.HostID) != host {
					strategy = "host_move"
				}
				if _, err := makeHandoff(q, &sess, turns, strategy, "session "+lineage.SessionID); err != nil {
					return none, err
				}
			}
			if err := dispatchSessionPut(q, &liveSession); err != nil {
				return none, err
			}
		}
	}
	// A session transition's pending delta holds only the turns since the native session it resumed; this start drops
	// that session, so the fresh one gets the whole handoff below instead.
	if hid := sess.PendingHandoffID; (hostMoved || moved || switchedHarness || nativeReset) && hid != "" {
		h, err := handoffGet(q, hid)
		if err != nil {
			return none, err
		}
		if h.Strategy == "delta_since_target_last_seen" {
			h.State = "superseded"
			if err := handoffPut(q, &h); err != nil {
				return none, err
			}
			sess.PendingHandoffID, liveSession.PendingHandoffID = "", ""
			delete(liveSession.rest, "pendingHandoffId")
			if err := dispatchSessionPut(q, &liveSession); err != nil {
				return none, err
			}
		}
	}
	// A Codex launch or PM rollover can end without a reusable thread. Rebuild a consumed handoff for the next
	// queued request, keeping the earlier request as history.
	noCodexThread := d.Harness == "codex" && deref(d.Last) != "" && sess.NativeSessionID == ""
	rolloverRecovery := liveSession.PMRolloverSeq > 0 && deref(liveSession.NativeSessionID) == ""
	if !e.FreshContext && (hostMoved || moved || switchedHarness || noCodexThread || rolloverRecovery || nativeReset) && sess.PendingHandoffID == "" {
		turns, err := transcriptRecent(q, sess.ID, sess.ProjectID, e.ID, e.NativeResumeOf)
		if err != nil {
			return none, err
		}
		var inherited []*agentHandoff
		if (noCodexThread && !moved) || rolloverRecovery || nativeReset {
			snapshot, err := forkHandoffSnapshot(q, sess.ID, sess.ProjectID, agentView[agentForkOf](liveSession.rest["forkOf"]))
			if err != nil {
				return none, err
			}
			if snapshot != nil {
				inherited = append(inherited, snapshot)
			}
		}
		strategy, source := "host_move", "session "+sess.ID+" on "+fromHost
		if accountChange { // the same host: the worktree is still here, only the native session is not
			strategy, source = "account_change", "session "+sess.ID+" under another account"
		}
		if switchedHarness && !hostMoved {
			strategy, source = "native_reset", fmt.Sprintf("session %s, switched from %s to %s because no compatible %s route was available", sess.ID, e.switchedFromHarness, d.Harness, e.switchedFromHarness)
		} else if nativeReset || !moved && !switchedHarness && deref(d.Last) == host {
			strategy, source = "native_reset", "session "+sess.ID+", which has no reusable Codex thread"
		} else if worktreeGone && !accountChange && !d.NativeStale { // the same host and account, a new worktree
			strategy, source = "native_reset", "session "+sess.ID+", whose worktree was removed after its last run"
		} else if leftWorktree && !hostMoved && !accountChange && !d.NativeStale {
			strategy, source = "native_reset", "session "+sess.ID+", which goes on without its worktree"
		} else if overfull && !hostMoved && !accountChange && !d.NativeStale {
			strategy, source = "native_reset", fmt.Sprintf(`session %s, whose last native session began with more than the model reads (if you have the operation thread_entries, key {"session": %q} reads its older turns)`, sess.ID, sess.ID)
		}
		if rolloverRecovery {
			strategy, source = pmRolloverStrategy, "session "+sess.ID+", after a launch left no reusable native session"
		}
		if _, err := makeHandoff(q, &sess, turns, strategy, source, inherited...); err != nil {
			return none, err
		}
	}
	ex := agentExecution{ID: e.ID}
	if err := agentDecorateStart(q, &sess, &ex, p); err != nil {
		return none, err
	}
	e.ContinuationKey = ex.ContinuationKey
	if ex.ForkOfNativeSessionID != "" {
		e.ForkOfNativeSessionID = ex.ForkOfNativeSessionID
	}
	if ex.HandoffID != "" {
		e.HandoffID = ex.HandoffID
	}
	if sess.PendingHandoffID == "" {
		liveSession.PendingHandoffID = ""
		delete(liveSession.rest, "pendingHandoffId")
	} else {
		liveSession.PendingHandoffID = sess.PendingHandoffID // a handoff made here (host_move) and not delivered stays linked
	}
	var runConns []connSpec
	var subscriptionHolder *string
	if binding != nil {
		subscriptionHolder = strPtr(binding.Holder)
	}
	if deref(d.ProjectID) == "" && liveSession.row.DirectorAccessRevokedAt != nil {
		return none, errTaskMessagePermission
	}
	if e.MessageSender != "" {
		project := deref(d.ProjectID)
		if e.MessageSenderProject != "" && e.MessageSenderProject != project {
			return none, errTaskMessagePermission
		}
		sender, err := taskMessageSender(q, e.MessageSender, e.MessageSenderProject)
		if err != nil {
			return none, err
		}
		holder := deref(subscriptionHolder)
		allowed, err := mayDirectTaskRun(q, sender, agentSession{DirectedBy: deref(e.DirectedBy), ProjectID: project,
			AgentConfig: liveSession.AgentConfig, Role: deref(liveSession.Role), TaskID: liveSession.TaskID}, &holder)
		if err != nil {
			return none, err
		}
		if !allowed {
			return none, errTaskMessagePermission
		}
	}
	if !design && !workReportOnly && e.PipelineRunID == nil {
		granted := runConnections(jsonStrings(prof.Connections))
		minted, err := mintGrantFor(q, mintRun{ExecutionID: &e.ID, DirectedBy: e.DirectedBy, SubscriptionHolder: subscriptionHolder, ProjectID: d.ProjectID,
			ExperimentID: e.ExperimentID, PipelineRunID: liveSession.PipelineRunID,
			SessionRole: deref(liveSession.Role), SessionProfile: prof.ID,
			ReadOnly: deref(liveSession.Access) == "read" || deref(d.Access) == "read"}, granted)
		if err != nil {
			return none, err
		}
		if minted.Token != nil {
			id, err := runTokenForStart(q, *minted.Token)
			if err != nil {
				return none, err
			}
			p.RunToken, p.Connections = &id, rawList(minted.Connections)
			runConns = minted.Connections
		}
		if len(minted.Refused) > 0 {
			e.ConnectionsRefused = minted.Refused
		}
	}
	if opsDirector != nil {
		var gitConns map[string][]string
		gitConns, err = hostGitConnections(q)
		if err != nil {
			return none, err
		}
		p.Instructions = ptr(strings.TrimSpace(deref(p.Instructions) + "\n\n" + capabilityInstruction(opsDirector, opsList, runConns, gitConns)))
	} else if cfg != nil && e.PipelineRunID == nil && e.ExperimentID == nil { // pipeline and Lab runs keep their exact instructions
		p.Instructions = ptr(strings.TrimSpace(deref(p.Instructions) + "\n\n" + sandboxInstruction + "\n\n" + readerInstruction))
	}
	if workReportOnly {
		if err := restrictWorkReportStart(p); err != nil {
			return none, err
		}
	} else {
		p.Instructions = ptr(fdesignInstructions(deref(p.ProjectId)) + "\n\n" + deref(p.Instructions))
	}
	if noCheckout { // last: every step above reads the project as it is
		if err := withoutCheckout(p, host); err != nil {
			return none, err
		}
	}
	command := dispatchStartCommand{
		ID:          commandID,
		ExecutionID: e.ID,
		SessionID:   liveSession.ID,
		HostID:      host,
		Kind:        string(contract.CommandKindStart),
		Status:      "pending",
		HandedOut:   false,
		Payload:     jsonBytes(p), // the payload as completed above
	}
	e.HandoffPlacedAt = nowMs()
	if err := executionPut(q, e); err != nil {
		return none, err
	}
	if err := commandPut(q, &agentCommand{ID: command.ID, ExecutionID: command.ExecutionID, SessionID: command.SessionID, HostID: command.HostID, Kind: command.Kind, Status: command.Status, HandedOut: ptr(command.HandedOut), Payload: command.Payload}); err != nil {
		return none, err
	}
	if err := preparePipelineCommand(q, e, command); err != nil {
		return none, err
	}
	return command, nil
}

// nullRaw: an absent JSON value as null.
func nullRaw(v json.RawMessage) json.RawMessage {
	if len(v) == 0 {
		return json.RawMessage("null")
	}
	return v
}

func loadDispatchHomes(q *Request, e *dispatchExecution) error {
	if d := e.Dispatch; d != nil && d.Last != nil && d.Homes == nil {
		session, err := sessionByID(q, e.SessionID)
		if err != nil {
			return err
		}
		runs, err := q.db().ExecutionTurnsOfSession(q.ctx(), session.ID)
		if err != nil {
			return err
		}
		d.Homes = conversationHomes(&session, runs)
		d.selectHarness(d.Harness)
	}
	return nil
}

// stallCandidates: the routes a waiting run is stalled on. A held continuation home is the only one (dispatchChoice).
func stallCandidates(cs []*candidate, held *candidate) []*candidate {
	if held != nil {
		return []*candidate{held}
	}
	return cs
}

// dispatchChoice returns the first startable route or the reason dispatch would wait.
func dispatchChoice(cs []*candidate) (best, wait, held *candidate) {
	for _, c := range cs {
		if c.isHome && c.Skipped != "" {
			for _, blocked := range cs {
				if blocked.Stop {
					return nil, blocked, c
				}
			}
			return nil, c, c
		}
		if c.Skipped == "" {
			return c, nil, nil
		}
	}
	if len(cs) > 0 {
		wait = cs[0]
		// A host the project's placement excludes is no route: its refusal never hides the browser wait either (T-FLT-1142).
		if wait.browserNeeded && (strings.Contains(wait.Cause, ":tool:") || strings.HasPrefix(wait.Cause, "placement:only:")) && !isBrowserWaitCause(wait.Cause) {
			for _, c := range cs { // a missing browser outranks another missing tool on any host (T-FLT-1130)
				if causeHost.MatchString(c.Cause) && isBrowserWaitCause(c.Cause) {
					wait = c
					break
				}
			}
		}
		for _, c := range cs { // an avoided host names why the work waits, ahead of a higher-ranked pause (hostfault.go)
			if causeHost.MatchString(c.Cause) && strings.HasSuffix(c.Cause, ":avoided") {
				wait = c
				break
			}
		}
		// A subscription for another harness cannot take this route. Let the passing refusal
		// supply the wait reason and the existing Problem handling.
		if code, _ := ClassifyCauseString(wait.Cause); code == RefusalSubscriptionHarness {
			if i := slices.IndexFunc(cs, func(c *candidate) bool { return !c.Stop && passingCause(c.Cause) }); i >= 0 {
				wait = cs[i]
			}
		}
	}
	// A deliberate pause or a route the project or director may not use never names the wait of a run that another
	// route would take.
	if wait != nil {
		switch code, _ := ClassifyCauseString(wait.Cause); code {
		case RefusalSubscriptionPaused, RefusalPlacementOnlyHost, RefusalPlacementOnlySubscription, RefusalDirectorSubscription:
			if other := otherRouteWait(cs); other != nil && !wait.Stop {
				wait = other
			}
		}
	}
	if wait != nil && stopped(cs) && strings.HasSuffix(wait.Cause, ":avoided") {
		wait = cs[slices.IndexFunc(cs, func(c *candidate) bool { return c.Stop })] // a reached stop budget outranks an avoided host
	}
	return nil, wait, nil
}

func stopped(cs []*candidate) bool {
	return slices.ContainsFunc(cs, func(c *candidate) bool { return c.Stop })
}

// budgetStop: a reached stop budget noted on a candidate whose skip it did not replace.
type budgetStop struct{ id, reason string }

// applyRouteHealth gives each live candidate the refusal its route's state calls for (routehealth.go).
func applyRouteHealth(out []*candidate, routes map[routeKey]db.RouteHealth, harness, project string, noCheckout, noLogin bool) {
	for _, c := range out {
		if c.Skipped != "" {
			continue
		}
		k := routeKey{host: c.Host, kind: harness, project: project}
		if c.binding != nil {
			k.account = c.binding.AccountID
		}
		if causeNotMet(routes[k].LastCause, noCheckout, noLogin) {
			continue
		}
		if code, reason, cause := routeSkip(routes[k], k); code != "" {
			skipCandidate(c, code, cause, reason)
		}
	}
}

// preferOtherBotHost: the host where the bot's last run had no Fleet operations is left out while another host can take this
// one; with no other it stays, and its routes say so. The question is asked of the routes of every model (out); without
// ranks them again with that host skipped, so a conversation home there moves by the rules of every other move.
func preferOtherBotHost(q *Request, bot string, out []*candidate, without func(host string) ([]*candidate, error)) ([]*candidate, error) {
	host, err := unscoped(q, func() (string, error) { return q.db().BotHostWithoutOperations(q.ctx(), bot) })
	if err != nil || host == "" {
		return out, err
	}
	if slices.ContainsFunc(out, func(c *candidate) bool { return c.Host != host && c.Skipped == "" }) {
		return without(host)
	}
	for _, c := range out {
		if c.Host == host && c.Skipped == "" {
			c.Warnings = append(c.Warnings, "No other allowed host can take this bot: its last wake on "+host+" had no Fleet operations")
		}
	}
	return out, nil
}

// skipAvoidedBotHost gives the routes on the host that preferOtherBotHost leaves out their refusal.
func skipAvoidedBotHost(out []*candidate, host string) {
	for _, c := range out {
		if host != "" && c.Host == host && c.Skipped == "" {
			skipCandidate(c, RefusalHostBotNoOperations, "host:"+host+":no-operations", "The bot's last wake on "+host+" had no Fleet operations")
		}
	}
}

// browserProfileMissing: the project's execution settings do not give profileID the project-browser tool
// (no browser tool, or the profile is outside execution.profiles). The executor then starts the run without it.
func browserProfileMissing(tools, profiles []string, profileID string) bool {
	return !slices.Contains(tools, "browser") || len(profiles) > 0 && !slices.Contains(profiles, profileID)
}

type browserExecution = *struct {
	Profiles []string `json:"profiles"`
	Forge    bool     `json:"forge"`
	Tools    []string `json:"tools"`
}

// reviewSkipsTaskBrowserNeed: a detached, read-only code reviewer does not inherit the task's
// browser requirement (T-FLT-1692). An explicit siteTargetId still enforces browser placement
// and the profile's existing grants.
func reviewSkipsTaskBrowserNeed(reviewer, role, access string, branch *bool, reviewHead string, reviewRecovery bool) bool {
	if access != "read" || branch == nil || *branch {
		return false
	}
	return reviewer != "" || role == "reviewer" || reviewHead != "" || reviewRecovery
}

func firstBoolPtr(a, b *bool) *bool {
	if a != nil {
		return a
	}
	return b
}

// taskNeedsBrowser: the task's runs need the browser (T-FLT-1130): it declares
// completionRequirements.requiredCapabilities with "browser", or its live check names a declared site target of the project.
func taskNeedsBrowser(q *Request, taskID *string, sites *contract.AgentSiteAccess) bool {
	if deref(taskID) == "" {
		return false
	}
	t, err := taskLoad(q, *taskID)
	return err == nil && taskBrowserNeed(t, sites)
}

func taskBrowserNeed(t db.Task, sites *contract.AgentSiteAccess) bool {
	var r struct {
		RequiredCapabilities []string `json:"requiredCapabilities"`
		LiveCheck            any      `json:"liveCheck"`
	}
	_ = json.Unmarshal(t.CompletionRequirements, &r)
	if slices.Contains(r.RequiredCapabilities, "browser") {
		return true
	}
	// An explicit live check is a check: naming a target there is enough.
	if check, ok := r.LiveCheck.(string); ok && len(siteTargetRanges(check, sites)) != 0 {
		return true
	}
	return briefNeedsBrowser(deref(t.ExpectedOutcome), sites)
}

// taskNeedsWebBuild: a writable Fleet UI task (visualImpact visual or minor-ui) requires
// offline-ready local web-build readiness (sandbox-reachable pnpm + populated offline pnpm store)
// so app:build can run without asking the operator to move hosts (T-FLT-1696).
// Detached read-only code reviewers, read-only runs, non-visual tasks, and checkoutless runs do not.
func taskNeedsWebBuild(q *Request, projectID, taskID *string, noCheckout bool, access, reviewer, sessionRole string, reviewSkipsTaskBrowser bool) bool {
	if deref(projectID) != "fleet" || deref(taskID) == "" || noCheckout {
		return false
	}
	if access == "read" || reviewer != "" || sessionRole == "reviewer" || reviewSkipsTaskBrowser {
		return false
	}
	t, err := taskLoad(q, *taskID)
	return err == nil && taskWebBuildNeed(t)
}

func taskWebBuildNeed(t db.Task) bool {
	var r struct {
		VisualImpact string `json:"visualImpact"`
	}
	_ = json.Unmarshal(t.CompletionRequirements, &r)
	return r.VisualImpact == "visual" || r.VisualImpact == "minor-ui"
}

var (
	// Browser and site words must describe the same action.
	browserWords = regexp.MustCompile(`(?i)\b(signed[ -]in|sign[ -]in|browser|chromium|screenshots?|navigate|click(s|ed|ing)?|visual(ly)?|pixels?|pages?)\b`)
	// An explicit check verb before a site target also describes a check of that site.
	checkWords = regexp.MustCompile(`(?i)\b(verif(y|ies|ied|ication)|check(s|ed)?|confirm(s|ed)?)\b`)
	// nonBrowserSite: a health probe or a deploy job names the target without a page to look at.
	sentenceEnd      = regexp.MustCompile(`[.;!?]\s+`)
	nonBrowserSite   = regexp.MustCompile(`(?i)/api/health\b|\bdeploy(ment)?[ -]jobs?\b`)
	briefURL         = regexp.MustCompile(`(?i)\b(?:https?://[^\s<>"\x60]+|(?:[a-z0-9-]+\.)+[a-z]{2,}(?::[0-9]+)?[/?#][^\s<>"\x60]*)`)
	browserExclusion = regexp.MustCompile(`(?i)\b(?:(?:without|no|never|do not|don't|must not)(?: (?:use|using|open|opening|launch|launching|start|starting))?(?: (?:a|the))? (?:browser|chromium)|(?:browser|chromium)(?: (?:use|access|verification))? (?:is|are) (?:forbidden|prohibited|excluded|not required|out of scope))\b`)
)

// briefNeedsBrowser recognizes a browser request or verification within the
// same sentence as a declared site target.
func briefNeedsBrowser(brief string, sites *contract.AgentSiteAccess) bool {
	for _, line := range strings.Split(brief, "\n") {
		for _, sentence := range sentenceEnd.Split(line, -1) {
			targets := siteTargetRanges(sentence, sites)
			if len(targets) == 0 {
				continue
			}
			prose := []byte(sentence)
			blank := func(start, end int) {
				for i := start; i < end; i++ {
					prose[i] = ' '
				}
			}
			first := len(sentence)
			for _, span := range targets {
				first = min(first, span[0])
				blank(span[0], span[1])
			}
			for _, span := range briefURL.FindAllStringIndex(sentence, -1) {
				blank(span[0], span[1])
			}
			affirmative := browserExclusion.ReplaceAll(prose, nil)
			if browserWords.Match(affirmative) {
				return true
			}
			if len(affirmative) == len(prose) && !nonBrowserSite.MatchString(sentence) && checkWords.Match(prose[:first]) {
				return true
			}
		}
	}
	return false
}

// siteTargetRanges identifies the bytes naming a declared site. Plain-word IDs
// such as next or production count only by their origin's host.
func siteTargetRanges(text string, sites *contract.AgentSiteAccess) [][2]int {
	if sites == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	var matches [][2]int
	add := func(token string) {
		pattern := regexp.MustCompile(`(?i)(?:^|[^\w.-])(` + regexp.QuoteMeta(token) + `)(?:$|[^\w.-]|\.($|[^\w-]))`)
		for offset := 0; offset < len(text); {
			m := pattern.FindStringSubmatchIndex(text[offset:])
			if m == nil {
				break
			}
			matches = append(matches, [2]int{offset + m[2], offset + m[3]})
			offset += m[3] // retain the trailing delimiter for the next match
		}
	}
	for _, target := range sites.Targets {
		if strings.IndexFunc(target.Id, func(c rune) bool { return !unicode.IsLetter(c) }) >= 0 {
			add(target.Id)
		}
		if u, err := url.Parse(target.Origin); err == nil && strings.Contains(u.Hostname(), ".") {
			add(u.Hostname())
		}
	}
	return matches
}

// taskBrowserWaitCause: the Problem cause of a task whose runs need the browser and have no placement that grants it.
func taskBrowserWaitCause(taskID string) string {
	return "problem:task-capability:" + taskID + ":browser"
}

// raiseTaskBrowserWait opens the task's missing-browser Problem once; later passes leave the open row as it is.
func raiseTaskBrowserWait(q *Request, taskID, projectID, executionID, reason string) error {
	cause := taskBrowserWaitCause(taskID)
	if _, err := q.db().ProblemOpenByCause(q.ctx(), cause); err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	name := taskID
	if t, err := taskLoad(q, taskID); err == nil {
		name = firstString(deref(t.Code), t.Title)
	}
	return problemRaise(q, "dispatch", Problem{
		Cause: cause, Rule: "missing-capability", ProjectID: projectID,
		Text: fmt.Sprintf("%s waits for the browser: no host and profile the project grants project-browser can run it (%s). "+
			"Action: bring a host with the browser online, or the owner grants the browser: to the profile in the project settings, or to the project on a host.", name, reason),
		Data: struct {
			TaskID            string `json:"taskId"`
			ExecutionID       string `json:"executionId"`
			MissingCapability string `json:"missingCapability"`
		}{taskID, executionID, "browser"},
	})
}

func closeResolvedTaskBrowserWait(q *Request, taskID, placedExecution string) error {
	cause := taskBrowserWaitCause(taskID)
	p, err := q.db().ProblemOpenByCause(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	waiting, err := q.db().DispHasOtherTaskBrowserWait(q.ctx(), db.DispHasOtherTaskBrowserWaitParams{
		TaskID: taskID, PlacedExecution: placedExecution,
	})
	if err != nil || waiting {
		return err
	}
	return problemsCloseIDs(q, []string{p.ID}, "cleared")
}

func browserStartCapable(caps []string) bool {
	return contract.HasCapability(caps, contract.ToolCapability("browser")) &&
		contract.HasCapability(caps, string(contract.CapabilityAgentSiteAccessV1))
}

// siteBrowserProfileDenied: the run needs the browser (a site target or a task requirement) but the project's execution
// settings do not give this profile the browser, so the executor would start the run without it.
func siteBrowserProfileDenied(needsBrowser bool, x browserExecution, profileID string) bool {
	return needsBrowser && (x == nil || browserProfileMissing(x.Tools, x.Profiles, profileID))
}

// browserPlacementMissing: this host and profile cannot give the run the browser it needs: the host lacks the
// tool or the site-access capability (the handout strips the browser from such a host), or the profile is not granted it.
func browserPlacementMissing(needsBrowser bool, x browserExecution, profileID string, hostHasBrowser bool) bool {
	return needsBrowser && !hostHasBrowser || siteBrowserProfileDenied(needsBrowser, x, profileID)
}

func missingProjectEnvironmentCause(host string) string { return "host:" + host + ":no-environment" }

func hostLacksEnvironment(environments []projectEnvironment, host string) bool {
	return !slices.ContainsFunc(environments, func(env projectEnvironment) bool { return env.HostID == host })
}

// checkoutServesRepo: whether an environment labelled coRepo is a checkout of the pinned repository. An unlabelled
// environment stands for the project's primary repository only.
func checkoutServesRepo(coRepo *string, pinnedID, primaryID string) bool {
	if coRepo == nil {
		return pinnedID == primaryID
	}
	return *coRepo == pinnedID
}

// sameCheckoutPath: placement and start compare checkout paths by this one rule, so a trailing slash never makes
// them disagree.
func sameCheckoutPath(a, b string) bool {
	return strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}

// explicitDirServesRepo: an explicit working directory of a task-pinned start is the pinned repository's checkout
// itself. A path beneath it can be another repository (a nested checkout or a link), so only the exact path counts.
func explicitDirServesRepo(dir, checkoutPath string, coRepo *string, pinnedID, primaryID string) bool {
	return checkoutPath != "" && sameCheckoutPath(dir, checkoutPath) &&
		checkoutServesRepo(coRepo, pinnedID, primaryID)
}
