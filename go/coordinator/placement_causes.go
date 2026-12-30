package main

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// RefusalClass classifies why placement skipped a candidate.
type RefusalClass string

const (
	ClassPassing         RefusalClass = "passing"
	ClassIntendedSetting RefusalClass = "intended_setting"
	ClassDefect          RefusalClass = "defect"
)

// DefectFixer identifies who can resolve a defect-class refusal cause.
type DefectFixer string

const (
	FixerFleet   DefectFixer = "fleet"
	FixerDutyBot DefectFixer = "duty_bot"
	FixerPerson  DefectFixer = "only_person"
)

// RefusalCode is a typed identifier for a placement refusal cause.
type RefusalCode string

const (
	// Passing causes: transient conditions that clear on their own.
	RefusalConnectionService               RefusalCode = "connection_service"
	RefusalConnectionCaller                RefusalCode = "connection_caller"
	RefusalConnectionKey                   RefusalCode = "connection_key"
	RefusalConnectionIntake                RefusalCode = "connection_intake"
	RefusalHostOffline                     RefusalCode = "host_offline"
	RefusalHostUpdating                    RefusalCode = "host_updating"
	RefusalHostOverloaded                  RefusalCode = "host_overloaded"
	RefusalHostDiskBudget                  RefusalCode = "disk_budget"
	RefusalHostConcurrency                 RefusalCode = "host_concurrency"
	RefusalHostPaused                      RefusalCode = "host_paused"
	RefusalHostAvoided                     RefusalCode = "host_avoided"
	RefusalHostPreparation                 RefusalCode = "host_preparation"
	RefusalHostBotNoOperations             RefusalCode = "host_bot_no_operations"
	RefusalRouteDown                       RefusalCode = "route_down"
	RefusalSubscriptionPaused              RefusalCode = "subscription_paused"
	RefusalSubscriptionLimit               RefusalCode = "subscription_limit"
	RefusalBudgetReached                   RefusalCode = "budget_reached"
	RefusalHostAntigravitySandboxMeasuring RefusalCode = "host_antigravity_sandbox_measuring"

	// Intended setting causes: explicit configuration or trust boundaries.
	RefusalPlacementOnlyHost              RefusalCode = "placement_only_host"
	RefusalPlacementOnlySubscription      RefusalCode = "placement_only_subscription"
	RefusalHostRequiredPlatform           RefusalCode = "host_required_platform"
	RefusalHostDesignPlatform             RefusalCode = "host_design_platform"
	RefusalHostPathMissing                RefusalCode = "host_path_missing"
	RefusalHostTrust                      RefusalCode = "host_trust"
	RefusalHostHolder                     RefusalCode = "host_holder"
	RefusalSubscriptionNotTaken           RefusalCode = "subscription_not_taken"
	RefusalSubscriptionModel              RefusalCode = "subscription_model"
	RefusalSubscriptionHarness            RefusalCode = "subscription_harness"
	RefusalPlacementHarness               RefusalCode = "placement_harness"
	RefusalHostSubscriptionHarness        RefusalCode = "host_subscription_harness"
	RefusalDirectorSubscription           RefusalCode = "director_subscription"
	RefusalPlacementHomeLogin             RefusalCode = "placement_home_login"
	RefusalHostRemoved                    RefusalCode = "host_removed"
	RefusalPlacementRequestedSubscription RefusalCode = "placement_requested_subscription"
	RefusalHostRequested                  RefusalCode = "host_requested"
	RefusalPlacementReviewAuthority       RefusalCode = "placement_review_authority"
	RefusalPlacementTaskCapability        RefusalCode = "placement_task_capability"
	RefusalTaskPlacement                  RefusalCode = "task_placement"

	// Defect causes: something is missing or broken on a resource.
	RefusalForgePermissionDenied       RefusalCode = "forge_permission_denied"
	RefusalHostForge                   RefusalCode = "host_forge"
	RefusalHostTool                    RefusalCode = "host_tool"
	RefusalHostBrowserGrant            RefusalCode = "host_browser_grant"
	RefusalHostStartAccess             RefusalCode = "host_start_access"
	RefusalHostWorkspaceVersion        RefusalCode = "host_workspace_version"
	RefusalHostAntigravitySandboxWrite RefusalCode = "host_antigravity_sandbox_write"
	RefusalHostWorktreeReadOnly        RefusalCode = "host_worktree_readonly"
	RefusalReadinessSignInExpired      RefusalCode = "readiness_signin_expired"
	RefusalHostCapabilityVersion       RefusalCode = "host_capability_version"
	RefusalHostReviewHarness           RefusalCode = "host_review_harness"
	RefusalHostDesignCheckout          RefusalCode = "host_design_checkout"
	RefusalHostReviewCheckout          RefusalCode = "host_review_checkout"
	RefusalHostRoots                   RefusalCode = "host_roots"
	RefusalHostConnection              RefusalCode = "host_connection"
	RefusalSubscriptionNotReady        RefusalCode = "subscription_not_ready"
	RefusalSubscriptionRefused         RefusalCode = "subscription_refused"
	RefusalPlacementStartRefused       RefusalCode = "placement_start_refused"
	RefusalPlacementCoordinatorVersion RefusalCode = "placement_coordinator_version"
	RefusalPlacementReviewProfile      RefusalCode = "placement_review_profile"
	RefusalPlacementReviewBinding      RefusalCode = "placement_review_binding"
	RefusalPlacementBalanceShares      RefusalCode = "placement_balance_shares"
)

// RefusalCauseDef describes a registered placement refusal cause.
type RefusalCauseDef struct {
	Code   RefusalCode
	Class  RefusalClass
	Fixer  DefectFixer
	Action string
	// Reported: read from what the host reports it can do. The first reports after an update are incomplete, so for
	// hostReportAfterUpdate this refusal counts as RefusalHostUpdating.
	Reported bool
}

var refusalRegistryList = []RefusalCauseDef{
	{Code: RefusalConnectionService, Class: ClassPassing},
	{Code: RefusalConnectionCaller, Class: ClassIntendedSetting},
	{Code: RefusalConnectionKey, Class: ClassDefect, Fixer: FixerPerson, Action: "Check the connection key"},
	{Code: RefusalConnectionIntake, Class: ClassPassing},
	// Passing
	{Code: RefusalHostOffline, Class: ClassPassing},
	{Code: RefusalHostUpdating, Class: ClassPassing},
	{Code: RefusalHostOverloaded, Class: ClassPassing},
	{Code: RefusalHostDiskBudget, Class: ClassPassing},
	{Code: RefusalHostConcurrency, Class: ClassPassing},
	{Code: RefusalHostPaused, Class: ClassPassing},
	{Code: RefusalHostAvoided, Class: ClassPassing},         // Request- or task-scoped avoidance, never a global host mark
	{Code: RefusalHostPreparation, Class: ClassPassing},     // Fleet retries after a start succeeds on the host, or one probe later
	{Code: RefusalRouteDown, Class: ClassPassing},           // route health: a down route is tested about every 10 minutes
	{Code: RefusalHostBotNoOperations, Class: ClassPassing}, // a preference: the bot runs there when no other host can take it
	{Code: RefusalSubscriptionPaused, Class: ClassPassing},
	{Code: RefusalSubscriptionLimit, Class: ClassPassing},
	{Code: RefusalBudgetReached, Class: ClassPassing},
	{Code: RefusalHostAntigravitySandboxMeasuring, Class: ClassPassing},
	// A zero share is a wait: the owner's shares carry a return time, and the run starts when its kind has a share.
	{Code: RefusalPlacementBalanceShares, Class: ClassPassing},
	{Code: RefusalPlacementCoordinatorVersion, Class: ClassPassing},
	{Code: RefusalTaskPlacement, Class: ClassPassing},

	// Intended settings
	{Code: RefusalPlacementOnlyHost, Class: ClassIntendedSetting},
	{Code: RefusalPlacementOnlySubscription, Class: ClassIntendedSetting},
	{Code: RefusalHostRequiredPlatform, Class: ClassIntendedSetting},
	{Code: RefusalHostDesignPlatform, Class: ClassIntendedSetting},
	{Code: RefusalHostPathMissing, Class: ClassIntendedSetting},
	{Code: RefusalHostTrust, Class: ClassIntendedSetting},
	{Code: RefusalHostHolder, Class: ClassIntendedSetting},
	{Code: RefusalSubscriptionNotTaken, Class: ClassIntendedSetting},
	{Code: RefusalSubscriptionModel, Class: ClassIntendedSetting},
	{Code: RefusalSubscriptionHarness, Class: ClassIntendedSetting},
	{Code: RefusalPlacementHarness, Class: ClassIntendedSetting},
	{Code: RefusalHostSubscriptionHarness, Class: ClassIntendedSetting},
	{Code: RefusalDirectorSubscription, Class: ClassIntendedSetting},
	{Code: RefusalPlacementHomeLogin, Class: ClassIntendedSetting},
	{Code: RefusalHostRemoved, Class: ClassIntendedSetting},
	{Code: RefusalPlacementRequestedSubscription, Class: ClassIntendedSetting},
	{Code: RefusalHostRequested, Class: ClassIntendedSetting},
	{Code: RefusalPlacementReviewAuthority, Class: ClassIntendedSetting},
	{Code: RefusalPlacementTaskCapability, Class: ClassIntendedSetting}, // the dispatch stall Problem of the task names it

	// Defects
	{Code: RefusalForgePermissionDenied, Class: ClassDefect, Fixer: FixerPerson, Action: "Correct the forge token or project access grant and recheck project readiness"},
	{Code: RefusalHostForge, Class: ClassDefect, Reported: true, Fixer: FixerPerson, Action: "Configure or repair the forge connection on the host"},
	{Code: RefusalHostTool, Class: ClassDefect, Reported: true, Fixer: FixerDutyBot, Action: "Install or repair the missing coding tool on the host"},
	{Code: RefusalHostBrowserGrant, Class: ClassDefect, Fixer: FixerPerson, Action: "Add the project's browser grant on the host"},
	{Code: RefusalHostStartAccess, Class: ClassDefect, Reported: true, Fixer: FixerFleet, Action: "Upgrade the host executor to a version with start-access-v1"},
	{Code: RefusalHostWorkspaceVersion, Class: ClassDefect, Reported: true, Fixer: FixerFleet, Action: "Upgrade the host executor to a version with workspace-key-v1"},
	{Code: RefusalHostAntigravitySandboxWrite, Class: ClassDefect, Fixer: FixerPerson, Action: "Grant antigravity sandbox write access to worktree and git directory on the host"},
	{Code: RefusalHostWorktreeReadOnly, Class: ClassDefect, Fixer: FixerPerson, Action: "Grant worktree-root write access to the executor account"},
	{Code: RefusalReadinessSignInExpired, Class: ClassDefect, Fixer: FixerPerson, Action: "Start a new sign-in on the host in System > Access"},
	{Code: RefusalHostCapabilityVersion, Class: ClassDefect, Reported: true, Fixer: FixerFleet, Action: "Upgrade the host executor to support the required capability"},
	{Code: RefusalHostReviewHarness, Class: ClassDefect, Reported: true, Fixer: FixerDutyBot, Action: "Install or enable the review harness on the host"},
	{Code: RefusalHostDesignCheckout, Class: ClassDefect, Fixer: FixerPerson, Action: "Configure one Fleet checkout on the host"},
	{Code: RefusalHostReviewCheckout, Class: ClassDefect, Fixer: FixerDutyBot, Action: "Clone or configure a compatible repository checkout on the host"},
	{Code: RefusalHostRoots, Class: ClassDefect, Fixer: FixerPerson, Action: "Add the checkout path to FLEET_PROJECT_ROOTS on the host"},
	{Code: RefusalHostConnection, Class: ClassDefect, Fixer: FixerPerson, Action: "Add the missing git connection credentials on the host"},
	{Code: RefusalSubscriptionNotReady, Class: ClassDefect, Fixer: FixerPerson, Action: "Complete or refresh the subscription login on the host"},
	{Code: RefusalSubscriptionRefused, Class: ClassDefect, Fixer: FixerPerson, Action: "Check subscription credentials and host binding"},
	{Code: RefusalPlacementStartRefused, Class: ClassDefect, Fixer: FixerDutyBot, Action: "Inspect host start refusal and executor logs"},
	{Code: RefusalPlacementReviewProfile, Class: ClassDefect, Fixer: FixerPerson, Action: "Configure or repair the reviewer profile"},
	{Code: RefusalPlacementReviewBinding, Class: ClassDefect, Fixer: FixerPerson, Action: "Bind a compatible host and subscription for review"},
}

var refusalRegistry = func() map[RefusalCode]RefusalCauseDef {
	m := make(map[RefusalCode]RefusalCauseDef, len(refusalRegistryList))
	for _, d := range refusalRegistryList {
		m[d.Code] = d
	}
	return m
}()

// LookupRefusalCause returns the registered definition for a refusal code.
func LookupRefusalCause(code RefusalCode) (RefusalCauseDef, bool) {
	d, ok := refusalRegistry[code]
	return d, ok
}

// skipCandidate records a placement refusal on a candidate using a registered RefusalCode.
func skipCandidate(c *candidate, code RefusalCode, causeKey, reason string) {
	c.Skipped = reason
	if _, ok := refusalRegistry[code]; !ok {
		c.Cause = "unregistered:" + string(code)
		return
	}
	c.Cause = causeKey
}

// PlacementDefectWindow is the persistence window before a defect-class refusal opens a Problem.
// Chosen from 7-day route_decision data: real defects (e.g. host:windows:connection:gradus-gitlab,
// host:windows:forge) recur across hours/days, while 5 minutes filters single-poll blips.
const PlacementDefectWindow = 5 * time.Minute

const placementDefectNamespace = "placement-defect:"

func (a *App) restorePlacementDefects(ctx context.Context) error {
	var open []db.OpenPlacementDefectCausesRow
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		open, err = q.db().OpenPlacementDefectCauses(q.ctx())
		return err
	}); err != nil {
		return err
	}
	producer := NewPlacementDefectProducer(PlacementDefectWindow)
	for _, row := range open {
		key := strings.TrimPrefix(row.Cause, placementDefectNamespace)
		if i := strings.LastIndexByte(key, ':'); i > 0 && i < len(key)-1 {
			critical := row.Severity == string(contract.ProblemSeverityCritical)
			producer.obs[row.Cause] = &defectObservation{resource: key[:i], opened: true, projectID: deref(row.ProjectID), verdict: critical, critical: critical}
		}
	}
	a.defectProducer = producer
	return nil
}

type defectObservation struct {
	resource  string
	code      RefusalCode
	firstSeen time.Time
	lastSeen  time.Time
	opened    bool
	text      string
	projectID string
	verdict   bool // a refusal said what is wrong, so a person can fix it; false after failed checks without a verdict
	critical  bool // its Problem was raised as critical
}

// PlacementDefectProducer tracks persistent defect-class placement refusals per (resource, cause)
// and opens Problems in the placement-defect: namespace. Problems close only when a start on
// that resource succeeds or a readiness check passes, never when demand stops.
type PlacementDefectProducer struct {
	mu     sync.Mutex
	window time.Duration
	obs    map[string]*defectObservation
}

// NewPlacementDefectProducer creates a producer with the given persistence window.
func NewPlacementDefectProducer(window time.Duration) *PlacementDefectProducer {
	if window <= 0 {
		window = PlacementDefectWindow
	}
	return &PlacementDefectProducer{
		window: window,
		obs:    make(map[string]*defectObservation),
	}
}

func defectProblemCause(resource string, code RefusalCode) string {
	return fmt.Sprintf("%s%s:%s", placementDefectNamespace, resource, code)
}

// Observe records a refusal at `at`. If the code is defect-class and has persisted contiguously
// for at least the producer's window, it returns the Problem to raise. Call MarkOpened after
// problemRaise succeeds so a failed raise does not suppress future attempts. A defect that only a person can fix is
// critical and climbs to the owner, except while no refusal gave a verdict; the first one that does raises it
// again. noVerdict: what to do after a refusal without a verdict, else empty.
func (p *PlacementDefectProducer) Observe(at time.Time, resource string, code RefusalCode, humanText, projectID, noVerdict string) *Problem {
	if code == RefusalHostBrowserGrant {
		return nil // a grant of one project, not a fault of the host: the waiting work says so
	}
	if code == RefusalHostAntigravitySandboxWrite || code == RefusalHostWorktreeReadOnly || code == RefusalReadinessSignInExpired {
		// Owned by the executor probe / measured readiness Problem producers.
		return nil
	}
	def, ok := LookupRefusalCause(code)
	if !ok || def.Class != ClassDefect || resource == "" {
		return nil
	}
	key := defectProblemCause(resource, code)
	p.mu.Lock()
	defer p.mu.Unlock()
	o, exists := p.obs[key]
	if !exists {
		p.obs[key] = &defectObservation{
			resource:  resource,
			code:      code,
			firstSeen: at,
			lastSeen:  at,
			text:      humanText,
			projectID: projectID,
			verdict:   noVerdict == "",
		}
		return nil
	}
	if !o.opened && at.Sub(o.lastSeen) > p.window {
		// Gap longer than the persistence window resets the contiguous observation window.
		o.firstSeen = at
		o.lastSeen = at
		o.verdict = noVerdict == ""
		return nil
	}
	o.verdict = o.verdict || noVerdict == ""
	if at.Before(o.firstSeen) {
		o.firstSeen = at
	}
	if at.After(o.lastSeen) {
		o.lastSeen = at
	}
	critical := def.Fixer == FixerPerson && o.verdict
	if o.opened && (!critical || o.critical) || !o.opened && at.Sub(o.firstSeen) < p.window {
		return nil
	}
	sev, action := contract.ProblemSeverityNormal, def.Action
	if critical {
		sev = contract.ProblemSeverityCritical
	}
	if !o.verdict {
		action = noVerdict
	}
	text := fmt.Sprintf("%s. Action: %s.", strings.TrimSuffix(humanText, "."), action)
	return &Problem{
		Cause:       key,
		Rule:        "placement-defect",
		ProjectID:   projectID,
		Text:        text,
		Severity:    sev,
		RefreshText: true,
	}
}

// MarkOpened marks a Problem cause as opened after problemRaise succeeds.
func (p *PlacementDefectProducer) MarkOpened(raised Problem) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if o, ok := p.obs[raised.Cause]; ok {
		o.opened = true
		o.critical = o.critical || raised.Severity == contract.ProblemSeverityCritical
		o.projectID = raised.ProjectID
	}
}

func (p *PlacementDefectProducer) observedForProject(cause, projectID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	o := p.obs[cause]
	return o != nil && o.projectID == projectID
}

// openedAndQuiet: whether the cause has an open Problem, and whether no refusal came within the window.
func (p *PlacementDefectProducer) openedAndQuiet(cause string, now time.Time) (opened, quiet bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	o := p.obs[cause]
	return o != nil && o.opened, o != nil && now.Sub(o.lastSeen) > p.window
}

func (p *PlacementDefectProducer) forgetCause(cause string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.obs, cause)
}

// OpenedCauses lists the open Problem causes of a resource without clearing it.
func (p *PlacementDefectProducer) OpenedCauses(resource string) []string {
	if resource == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var opened []string
	for key, o := range p.obs {
		if o.resource == resource && o.opened {
			opened = append(opened, key)
		}
	}
	sort.Strings(opened)
	return opened
}

// ClearResource removes observations after recovery and returns the open causes
// that were removed. An excluded cause keeps its own readiness requirement.
func (p *PlacementDefectProducer) ClearResource(resource, excludedCause string) []string {
	if resource == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var toClose []string
	for key, o := range p.obs {
		if o.resource == resource && key != excludedCause {
			if o.opened {
				toClose = append(toClose, key)
			}
			delete(p.obs, key)
		}
	}
	sort.Strings(toClose)
	return toClose
}

// ClassifyCauseString maps a legacy/stored cause string (e.g. from route_decision.candidates)
// to its RefusalCode and resource.
func ClassifyCauseString(cause string) (RefusalCode, string) {
	switch {
	case cause == contract.ForgePermissionDenied:
		return RefusalForgePermissionDenied, "forge"
	case cause == "placement:only:host":
		return RefusalPlacementOnlyHost, "placement"
	case cause == "placement:only:subscription":
		return RefusalPlacementOnlySubscription, "placement"
	case cause == "placement:start-refused":
		return RefusalPlacementStartRefused, "placement"
	case cause == "placement:home-login":
		return RefusalPlacementHomeLogin, "placement"
	case cause == "placement:requested-subscription":
		return RefusalPlacementRequestedSubscription, "placement"
	case cause == "placement:review:authority":
		return RefusalPlacementReviewAuthority, "placement"
	case cause == "placement:review:profile":
		return RefusalPlacementReviewProfile, "placement"
	case cause == "placement:review:binding":
		return RefusalPlacementReviewBinding, "placement"
	case strings.HasPrefix(cause, "placement:task:") && strings.HasSuffix(cause, taskCapabilityCause):
		return RefusalPlacementTaskCapability, "placement"
	case cause == taskPlacementCause:
		return RefusalTaskPlacement, "placement"
	case cause == balanceSharesCause:
		return RefusalPlacementBalanceShares, "placement"
	case strings.HasPrefix(cause, "connection:"):
		name, code, _ := strings.Cut(strings.TrimPrefix(cause, "connection:"), ":")
		return connectionPlacementRefusal(code), "connection:" + name
	case strings.HasPrefix(cause, "director:"):
		return RefusalDirectorSubscription, cause
	case strings.HasPrefix(cause, "budget:") && strings.HasSuffix(cause, ":reached"):
		return RefusalBudgetReached, cause
	case strings.HasPrefix(cause, "subscription:"):
		parts := strings.SplitN(cause, ":", 3)
		subID := ""
		rest := ""
		if len(parts) >= 2 {
			subID = parts[1]
		}
		if len(parts) == 3 {
			rest = parts[2]
		}
		switch {
		case rest == "not-taken":
			return RefusalSubscriptionNotTaken, "subscription:" + subID
		case rest == "paused":
			return RefusalSubscriptionPaused, "subscription:" + subID
		case rest == "limit":
			return RefusalSubscriptionLimit, "subscription:" + subID
		case rest == "not-ready":
			return RefusalSubscriptionNotReady, "subscription:" + subID
		case rest == "signin-expired":
			return RefusalReadinessSignInExpired, "subscription:" + subID
		case rest == "refused":
			return RefusalSubscriptionRefused, "subscription:" + subID
		case rest == "harness":
			return RefusalSubscriptionHarness, "subscription:" + subID
		case strings.HasPrefix(rest, "model:"):
			return RefusalSubscriptionModel, "subscription:" + subID
		}
	case strings.HasPrefix(cause, "route:"):
		return RefusalRouteDown, strings.TrimSuffix(cause, ":down")
	case strings.HasPrefix(cause, "host:"):
		parts := strings.SplitN(cause, ":", 3)
		hostID := ""
		rest := ""
		if len(parts) >= 2 {
			hostID = parts[1]
		}
		if len(parts) == 3 {
			rest = parts[2]
		}
		res := "host:" + hostID
		switch {
		case strings.HasSuffix(rest, browserGrantCause):
			return RefusalHostBrowserGrant, res
		case rest == "offline":
			return RefusalHostOffline, res
		case rest == "updating":
			return RefusalHostUpdating, res
		case rest == "disk_budget":
			return RefusalHostDiskBudget, res
		case rest == "overloaded":
			return RefusalHostOverloaded, res
		case rest == "concurrency":
			return RefusalHostConcurrency, res
		case rest == "paused":
			return RefusalHostPaused, res
		case rest == "avoided":
			return RefusalHostAvoided, res
		case rest == "preparation":
			return RefusalHostPreparation, res
		case rest == "no-operations":
			return RefusalHostBotNoOperations, res
		case rest == "required-platform":
			return RefusalHostRequiredPlatform, res
		case rest == "design-platform":
			return RefusalHostDesignPlatform, res
		case rest == "path-missing":
			return RefusalHostPathMissing, res
		case rest == "trust":
			return RefusalHostTrust, res
		case rest == "holder":
			return RefusalHostHolder, res
		case rest == "forge":
			return RefusalHostForge, res
		case rest == "start-access":
			return RefusalHostStartAccess, res
		case rest == "workspace-version":
			return RefusalHostWorkspaceVersion, res
		case rest == "antigravity-sandbox-write":
			return RefusalHostAntigravitySandboxWrite, res
		case rest == "antigravity-sandbox-measuring":
			return RefusalHostAntigravitySandboxMeasuring, res
		case rest == "worktree-readonly":
			return RefusalHostWorktreeReadOnly, res
		case rest == "review-harness":
			return RefusalHostReviewHarness, res
		case rest == "design-checkout":
			return RefusalHostDesignCheckout, res
		case rest == "review-checkout", rest == "no-environment":
			return RefusalHostReviewCheckout, res
		case rest == "removed":
			return RefusalHostRemoved, res
		case rest == "requested":
			return RefusalHostRequested, res
		case strings.HasPrefix(rest, "tool:"):
			return RefusalHostTool, res
		case strings.HasPrefix(rest, "roots:"):
			return RefusalHostRoots, res
		case strings.HasPrefix(rest, "connection:"):
			_, code, _ := strings.Cut(strings.TrimPrefix(rest, "connection:"), ":")
			return connectionPlacementRefusal(code), res
		case strings.HasPrefix(rest, "subscription:"):
			return RefusalHostSubscriptionHarness, res
		case strings.HasSuffix(rest, "-version"):
			return RefusalHostCapabilityVersion, res
		}
	case strings.HasPrefix(cause, "placement:") && strings.Count(cause, ":") == 2:
		return RefusalPlacementHarness, cause
	}
	return "", ""
}

// connectionPlacementRefusal also reads historical host connection causes
// that carry no gateway code; they still describe a missing connection.
func connectionPlacementRefusal(code string) RefusalCode {
	switch contract.CallErrorClass(code) {
	case contract.CallService:
		return RefusalConnectionService
	case contract.CallCaller:
		return RefusalConnectionCaller
	case contract.CallKey:
		return RefusalConnectionKey
	case contract.CallNotEvidence:
		return RefusalConnectionIntake
	default:
		return RefusalHostConnection
	}
}

// otherRouteWait: the refused route whose end of refusal starts the run: first one that only waits for its host, then
// one with another passing cause, then a defect. A Paused subscription, a setting that rules the route out and a kind
// without a share are none of them; nil when nothing else is refused.
func otherRouteWait(cs []*candidate) (found *candidate) {
	best := 0
	for _, c := range cs {
		code, _ := ClassifyCauseString(c.Cause)
		def, known := LookupRefusalCause(code)
		rank := 1
		switch {
		case !known, c.Skipped == "", c.Stop, c.noShare, def.Class == ClassIntendedSetting,
			code == RefusalSubscriptionPaused, code == RefusalPlacementBalanceShares:
			continue
		case def.Class == ClassPassing && c.quotaPassed:
			rank = 3
		case def.Class == ClassPassing:
			rank = 2
		}
		if rank > best {
			found, best = c, rank
		}
	}
	return found
}

// eligibilityRefusal: the director or project may not use the route at all: no subscription of the director applies,
// a subscription's take rule leaves the project out, the host's own login belongs to someone else, or no subscription
// of the director is bound to the host. No pass clears it without a changed setting.
func eligibilityRefusal(code RefusalCode) bool {
	switch code {
	case RefusalDirectorSubscription, RefusalSubscriptionNotTaken, RefusalHostHolder, RefusalHostSubscriptionHarness:
		return true
	}
	return false
}

// eligibilityDetailCandidates excludes routes removed by the installation's zero share.
// Distinct refusals on the same eligible host still explain the wait.
func eligibilityDetailCandidates(cs []*candidate) []*candidate {
	return slices.DeleteFunc(slices.Clone(cs), func(c *candidate) bool {
		return c.noShare && c.Skipped == balanceSharesReason
	})
}

// eligibilityWaitFor names the real cause when no route is allowed for the director and project: every candidate is
// refused for eligibility, apart from subscriptions the director may use that are Paused. The first skip would name
// such a paused subscription (canary 2026-12-09: "Subscription fleet-secondary is Paused" while no other Codex
// subscription was allowed for site-agents in fleet-canary). It returns the cause sentence, the fix sentence (the wait
// detail is both) and the stall cause
// director:<director>:<project>:<harness> (the harness last, as the agent gap kind reads it), or empty strings when
// some route can still start or clear by itself. A host the project's placement excludes is no route: the allowed hosts
// decide, so a harness none of them offers is named rather than left in an unnamed placement wait (T-FLT-1132).
//
// pinned is a run that names its host. Its candidate list holds only that host, so an excluded pin
// says nothing about the allowed hosts and is never reported as a project-wide harness shortage (T-FLT-1142).
func eligibilityWaitFor(cs []*candidate, director, project string, pinned bool) (reason, fix, cause string) {
	if director == "" || len(cs) == 0 {
		return "", "", ""
	}
	var harnesses, paused, excluded []string
	refused, projectList, hostList := false, false, false
	for _, c := range cs {
		if c.noShare { // a kind the installation gives no share is not a route to wait for
			continue
		}
		if c.Skipped == "" {
			return "", "", ""
		}
		code, _ := ClassifyCauseString(c.Cause)
		switch {
		case code == RefusalPlacementOnlyHost:
			// The project's placement excludes this host: it is no route to wait for. A harness that none of the
			// allowed hosts offers must still be named (T-FLT-1132), so the allowed hosts decide below.
			if c.Harness != "" && !slices.Contains(excluded, c.Harness) {
				excluded = append(excluded, c.Harness)
			}
			continue
		case code == RefusalPlacementOnlySubscription:
			// The project's own subscription list leaves the director no subscription of this kind: for a fixed harness
			// as for a drawn kind, whether or not an excluded host was seen (T-FLT-1132).
			refused, projectList = true, true
		case eligibilityRefusal(code), code == RefusalPlacementHarness:
			// No subscription of this kind is open to the director on an allowed host.
			refused = true
		case code == RefusalSubscriptionPaused && c.Subscription != nil:
			if name := firstString(deref(c.Subscription.Name), c.Subscription.ID); !slices.Contains(paused, name) {
				paused = append(paused, name)
			}
		default:
			return "", "", ""
		}
		if c.Harness != "" && !slices.Contains(harnesses, c.Harness) {
			harnesses = append(harnesses, c.Harness)
		}
	}
	if !pinned && !refused && len(harnesses) == 0 && len(excluded) > 0 {
		// Every route this run could take is on a host the project's placement excludes: name the mismatch rather
		// than leave an unnamed placement wait (T-FLT-1142). The exclusions themselves stay as they are.
		harnesses, refused, hostList = excluded, true, true
	}
	slices.Sort(harnesses) // the draw orders kinds per run; one cause per set of kinds
	if !refused || len(harnesses) == 0 {
		return "", "", ""
	}
	labels := make([]string, len(harnesses))
	for i, h := range harnesses {
		labels[i] = strings.ToUpper(h[:1]) + h[1:]
	}
	harness := strings.Join(labels, " or ")
	where, take := "", "the project"
	if project != "" {
		where, take = " in project "+project, project
	}
	reason = fmt.Sprintf("No %s subscription is allowed for %s%s", harness, director, where)
	ways := []string{"add " + take + " to the take rule of a " + harness + " subscription", "give " + director + " a " + harness + " subscription of its own"}
	if hostList {
		reason = fmt.Sprintf("No host the project's placement allows offers a %s subscription for %s%s", harness, director, where)
		ways = []string{"add a host with a " + harness + " subscription to the hosts " + take + "'s placement allows", "start the work with a profile an allowed host offers"}
	}
	if projectList {
		ways = append([]string{"add a " + harness + " subscription to the subscriptions " + take + "'s placement allows"}, ways...)
	}
	if len(paused) > 0 {
		reason += fmt.Sprintf(" except %s, which is Paused", strings.Join(paused, ", "))
		ways = append(ways, "resume "+strings.Join(paused, ", "))
	}
	fix = "To let it start, " + strings.Join(ways[:len(ways)-1], ", ") + " or " + ways[len(ways)-1] + "."
	return reason, fix, fmt.Sprintf("director:%s:%s:%s", director, project, strings.Join(harnesses, "+"))
}
