package main

// subscriptions and their host bindings (docs/designs/fleet-people-access.md). A subscription is a row of table managed_account (record kind 'managed-account'); logins stay
// on the holder's host, Fleet keeps only what hosts observe.

import (
	"context"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fmt"
	"github.com/jackc/pgx/v5"
	"os"
	"regexp"
	"slices"

	"fleet/coordinator/db"
	"fleet/obs"
	"strings"
	"time"
)

var accountName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,79}$`)

func init() {
	op("account_list", func(q *Request, _ *contract.AccountListRequest) (contract.AccountListReply, error) {
		return replyAs[contract.AccountListReply](accountList(q))
	})
	op("account_create", func(q *Request, r *contract.AccountCreateRequest) (contract.AccountCreateReply, error) {
		return replyAs[contract.AccountCreateReply](accountCreate(q, r))
	})
	op("account_hosts", func(q *Request, r *contract.AccountHostsRequest) (contract.AccountHostsReply, error) {
		reply, err := replyAs[contract.AccountHostsReply](accountHostsOp(q, r))
		if r.AccountId != nil {
			for i := range reply.Hosts {
				h := &reply.Hosts[i]
				if h.Binding == nil {
					// The legacy harness-only reply omits binding; the account read returns null.
					h.Rest = map[string]json.RawMessage{"binding": json.RawMessage("null")}
				}
			}
		}
		return reply, err
	})
	op("account_month", accountMonth)
	op("account_discover", func(q *Request, r *contract.AccountDiscoverRequest) (contract.AccountDiscoverReply, error) {
		return replyAs[contract.AccountDiscoverReply](accountInspect(q, r.AccountId, deref(r.HostId), nil))
	})
	op("account_connect", func(q *Request, r *contract.AccountConnectRequest) (contract.AccountConnectReply, error) {
		return replyAs[contract.AccountConnectReply](accountInspect(q, r.AccountId, deref(r.HostId), &r.Binding))
	})
	op("account_login_handoff", func(q *Request, r *contract.AccountLoginHandoffRequest) (contract.AccountLoginHandoffReply, error) {
		return accountLoginHandoff(q, r)
	})
	op("account_update", func(q *Request, r *contract.AccountUpdateRequest) (contract.AccountUpdateReply, error) {
		return replyAs[contract.AccountUpdateReply](accountUpdate(q, r))
	})
	hostRoute(contract.RouteAccounts, func(q *Request, b *contract.AccountObservation) (any, error) {
		allowed, err := holderMayRun(q, q.host.Holder, "", "")
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, fail(403, "Account observations need an owner-held host")
		}
		return accountReport(q, b, q.hostID(), "", 0, newID())
	})
}

func defaultHostID(q *Request) string { return q.app.hostID }

func defaultAccountBinding() string { return os.Getenv("FLEET_DEFAULT_ACCOUNT_BINDING") }

// account: a managed_account row (record kind managed-account) with the payload fields read here. Writers keep the
// bridge's shape (typed_records.go): the columns, then every other record field in payload under its record name.
type account struct {
	db.ManagedAccount
	accountFields
}

// accountFields: the payload fields of a subscription read in Go; a value of another JSON type reads as absent.
type accountFields struct {
	Bindings   []accountBinding `json:"-"`
	LowPct     json.RawMessage  `json:"lowPct"`
	Plan       json.RawMessage  `json:"plan"`
	PlanWeight json.RawMessage  `json:"planWeight"`
	SwitchPct  json.RawMessage  `json:"switchPct"`
	Take       json.RawMessage  `json:"take"`
}

// accountBinding: one host binding of a subscription (accountReport writes it).
type accountBinding struct {
	accountAuthState
	Binding            *string         `json:"binding"`
	HostID             *string         `json:"hostId"`
	LastCheck          json.RawMessage `json:"lastCheck"`
	ObservedAt         json.RawMessage `json:"observedAt"`
	QuotaIdentityAfter *int64          `json:"quotaIdentityAfter"`
	Platform           *string         `json:"platform"`
	Readiness          *string         `json:"readiness"`
	Roots              json.RawMessage `json:"roots"`
	// J5: the models the host's probe found (nil: not probed) and the models a run proved it rejects (model -> ms).
	Models           []string                     `json:"models"`
	ModelsObservedAt *int64                       `json:"modelsObservedAt"`
	RejectedModels   map[string]int64             `json:"rejectedModels"`
	Login            *contract.AccountLoginPrompt `json:"login"`
	raw              json.RawMessage              // the binding as stored
}

func (b accountBinding) quotaIdentityAfter() int64 {
	if b.QuotaIdentityAfter != nil {
		return *b.QuotaIdentityAfter
	}
	at, _ := jsonAs[int64](b.ObservedAt)
	return at
}

// accountOf decodes a row's payload; a binding that is not an object is left out.
func accountOf(r db.ManagedAccount) account {
	a := account{ManagedAccount: r}
	var p struct {
		accountFields
		Bindings json.RawMessage `json:"bindings"`
	}
	_ = json.Unmarshal(r.Payload, &p)
	a.accountFields = p.accountFields
	if bs, ok := jsonAs[[]json.RawMessage](p.Bindings); ok {
		a.Bindings = bindingsIn(bs)
	}
	return a
}

type quotaLinks struct {
	aliases map[string]string
	members map[string]string // routing account ID to its group's verified native fingerprint
}

func activeQuotaLinks(q *Request) (quotaLinks, error) {
	return activeQuotaLinksWithTrace(q, nil)
}

func activeQuotaLinksWithTrace(q *Request, traceCtx context.Context) (quotaLinks, error) {
	var candidates, accountRows, bindingProof *quotaReadTiming
	if traceCtx != nil {
		span := obs.From(traceCtx)
		candidates, accountRows, bindingProof = &quotaReadTiming{}, &quotaReadTiming{}, &quotaReadTiming{traceCtx: traceCtx}
		defer func() {
			candidates.record(span, "candidates")
			accountRows.record(span, "account_rows")
			bindingProof.record(span, "binding_proof")
		}()
	}
	rows, err := timedQuotaRead(candidates, func() ([]db.AccountQuotaAliasesRow, error) {
		return q.db().AccountQuotaAliases(q.ctx())
	})
	if err != nil {
		return quotaLinks{}, err
	}
	links := quotaLinks{aliases: make(map[string]string, len(rows)), members: make(map[string]string)}
	identities := map[string]string{}
	for _, r := range rows {
		expected := deref(r.QuotaIdentityFingerprint)
		if expected == "" {
			continue
		}
		for _, id := range []string{r.ID, r.QuotaAccountID} {
			if _, read := identities[id]; !read {
				a, err := timedQuotaRead(accountRows, func() (account, error) {
					return quotaLinkAccount(q, id)
				})
				if err != nil {
					return quotaLinks{}, err
				}
				fingerprint, err := quotaIdentity(q, a, bindingProof)
				if err != nil {
					return quotaLinks{}, err
				}
				identities[id] = fingerprint
			}
		}
		if identities[r.ID] == expected && identities[r.QuotaAccountID] == expected {
			links.aliases[r.ID] = r.QuotaAccountID
			links.members[r.ID] = expected
			links.members[r.QuotaAccountID] = expected
		}
	}
	return links, nil
}

func quotaAccountID(id string, aliases map[string]string) string {
	return firstString(aliases[id], id)
}

// takeProjects: the projects of the subscription's take rule.
func (a account) takeProjects() []string {
	t, _ := jsonAs[struct {
		Projects []json.RawMessage `json:"projects"`
	}](a.Take)
	out := []string{}
	for _, p := range t.Projects {
		if s, ok := jsonAs[string](p); ok {
			out = append(out, s)
		}
	}
	return out
}

// accountsAll: every subscription, in insertion order.
func accountsAll(q *Request) ([]account, error) {
	rs, err := q.db().AccountRows(q.ctx())
	out := make([]account, 0, len(rs))
	for _, r := range rs {
		out = append(out, accountOf(r))
	}
	return out, err
}

// harnessesRefused: which of hosts refuse which of harnesses (a host that is not registered refuses none).
func harnessesRefused(q *Request, hosts, harnesses []string) (map[db.AccountHostHarnessRefusedRow]bool, error) {
	rows, err := q.db().AccountHostHarnessRefused(q.ctx(), db.AccountHostHarnessRefusedParams{HostIds: hosts, Harnesses: harnesses})
	out := map[db.AccountHostHarnessRefusedRow]bool{}
	for _, row := range rows {
		out[row] = true
	}
	return out, err
}

// harnessAllowed: whether host allows harness.
func harnessAllowed(q *Request, host, harness string) (bool, error) {
	refused, err := harnessesRefused(q, []string{host}, []string{harness})
	return len(refused) == 0, err
}

// accountJobExecution: the execution record of an inspection's host job, as executionStart writes it.
type accountJobExecution struct {
	ID          string  `json:"id"`
	ExecutionID string  `json:"executionId"`
	HostID      string  `json:"hostId"`
	State       string  `json:"state"`
	CreatedAt   int64   `json:"createdAt"`
	Actor       string  `json:"actor"`
	AccountID   string  `json:"accountId"`
	Trigger     string  `json:"trigger,omitempty"`
	ProjectID   *string `json:"projectId,omitempty"`
	DirectedBy  string  `json:"directedBy,omitempty"`
}

// accountInspectionJob: a program-worker host job on host with a pending account-inspect command (account_discover,
// account_connect, subscription_limits_refresh); the execution's id. A host job is no conversation: it has no session.
func accountInspectionJob(q *Request, host string, p contract.AccountInspectPayload, trigger string) (string, error) {
	return accountInspectionOnProject(q, host, p, trigger, nil)
}

func accountInspectionOnProject(q *Request, host string, p contract.AccountInspectPayload, trigger string, projectID *string) (string, error) {
	eid := newID()
	job := accountJobExecution{ID: eid, ExecutionID: eid, HostID: host, State: "preparing", CreatedAt: nowMs(),
		Actor: "program-worker", AccountID: p.AccountId, Trigger: trigger, ProjectID: projectID}
	if isAccountLoginMode(deref(p.Mode)) && q.person != nil {
		job.DirectedBy = q.person.Email
	}
	if err := executionStart(q, fleetFor(q, fleetHostJob), &job); err != nil {
		return "", err
	}
	return eid, commandPut(q, &agentCommand{ID: newID(), ExecutionID: eid, HostID: host, Kind: string(contract.CommandKindAccountInspect),
		Status: "pending", ProjectID: deref(projectID), Payload: jsonBytes(p)})
}

// accountPayload: the payload fields of managed_account stored in payload.
type accountPayload struct {
	Preference *contract.BalancePreferenceSetting `json:"preference,omitempty"`
	Kind       *string                            `json:"kind"`
	Plan       *string                            `json:"plan"`
	billingMark
	Comment       *string           `json:"comment"`
	Login         *string           `json:"login"`
	Take          json.RawMessage   `json:"take"`
	SwitchPct     json.RawMessage   `json:"switchPct"`
	PlanWeight    json.RawMessage   `json:"planWeight,omitempty"`
	LowPct        json.RawMessage   `json:"lowPct,omitempty"`
	MonthlyFeeUsd json.RawMessage   `json:"monthlyFeeUsd,omitempty"`
	CreatedAt     json.RawMessage   `json:"createdAt,omitempty"`
	UpdatedAt     *int64            `json:"updatedAt,omitempty"`
	Bindings      []json.RawMessage `json:"bindings"`
}

// accountRec: a subscription (managed_account columns and payload fields). Bindings stay as stored; bindings() reads them.
type accountRec struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Harness   string  `json:"harness"`
	Holder    string  `json:"holder"`
	Intake    string  `json:"intake"`
	Provider  *string `json:"provider,omitempty"`
	ProjectID *string `json:"projectId,omitempty"`
	accountPayload
}

func accountRecOf(r db.ManagedAccount) (accountRec, error) {
	a := accountRec{
		ID:        r.ID,
		Name:      deref(r.Name),
		Harness:   deref(r.Harness),
		Holder:    deref(r.Holder),
		Intake:    deref(r.Intake),
		Provider:  r.Provider,
		ProjectID: r.ProjectID,
	}
	if err := lenientDecode(r.Payload, &a.accountPayload); err != nil {
		return a, err
	}
	return a, nil
}

func accountGet(q *Request, id string) (accountRec, error) {
	if id == "" {
		return accountRec{}, errNotFound
	}
	r, err := q.db().AccountRowOf(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return accountRec{}, errNotFound
	}
	if err != nil {
		return accountRec{}, err
	}
	return accountRecOf(r)
}

func accountGetForUpdate(q *Request, id string) (accountRec, error) {
	r, err := q.db().AccountRowOfForUpdate(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return accountRec{}, errNotFound
	}
	if err != nil {
		return accountRec{}, err
	}
	return accountRecOf(r)
}

func accountRecs(q *Request) ([]accountRec, error) {
	rs, err := q.db().AccountRows(q.ctx())
	if err != nil {
		return nil, err
	}
	out := make([]accountRec, 0, len(rs))
	for _, r := range rs {
		a, err := accountRecOf(r)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func accountPut(q *Request, a accountRec) error {
	if a.ID == "" {
		return fmt.Errorf("managed-account record without an id")
	}
	if err := q.db().AccountPut(q.ctx(), db.AccountPutParams{
		ID:        a.ID,
		Name:      &a.Name,
		Holder:    &a.Holder,
		Intake:    &a.Intake,
		Harness:   &a.Harness,
		Provider:  a.Provider,
		ProjectID: a.ProjectID,
		Payload:   jsonBytes(a.accountPayload),
	}); err != nil {
		return err
	}
	wakeDispatchAfter(q)
	return nil
}

// bindings: the host bindings that are objects, in order.
func (a accountRec) bindings() []accountBinding { return bindingsIn(a.Bindings) }

// binding: the first binding on host (named name when byName); nil when none.
func (a accountRec) binding(host string, name *string, byName bool) *accountBinding {
	for _, b := range a.bindings() {
		if deref(b.HostID) == host && (!byName || sameText(b.Binding, name)) {
			return &b
		}
	}
	return nil
}

func bindingsIn(raw []json.RawMessage) []accountBinding {
	out := []accountBinding{}
	for _, r := range raw {
		if b, ok := jsonAs[accountBinding](r); ok {
			b.raw = r
			out = append(out, b)
		}
	}
	return out
}

// sameText: both absent, or the same text.
func sameText(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// takeProjectsOf: the projects of a take rule; an entry that is not text is left out.
func takeProjectsOf(take json.RawMessage) []string {
	t, _ := jsonAs[struct {
		Projects []json.RawMessage `json:"projects"`
	}](take)
	out := []string{}
	for _, p := range t.Projects {
		if s, ok := jsonAs[string](p); ok {
			out = append(out, s)
		}
	}
	return out
}

// hostBeat: a host's observation as accounts read it.
type hostBeat struct {
	ID           string  `json:"id"`
	Holder       *string `json:"holder"`
	LastSeenAt   float64 `json:"lastSeenAt"`
	Platform     *string `json:"platform"`
	Capabilities []string
}

// accountHostBeat only trusts an observation of the currently configured holder.
func accountHostBeat(q *Request, id string) (*hostBeat, error) {
	h, err := liveHost(q, id)
	if err != nil || h == nil {
		return nil, err
	}
	r, err := q.db().HostObservationOf(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p struct {
		Platform     *string  `json:"platform"`
		Capabilities []string `json:"capabilities"`
	}
	if err := lenientDecode(r.Payload, &p); err != nil {
		return nil, err
	}
	b := &hostBeat{ID: r.ID, Holder: r.Holder, LastSeenAt: timeMs(r.LastSeenAt), Platform: p.Platform, Capabilities: p.Capabilities}
	if h.holder() == "" || deref(b.Holder) != h.holder() {
		return nil, nil
	}
	return b, nil
}

func accountBeatOnline(q *Request, b *hostBeat) bool {
	if b == nil {
		return false
	}
	seen := q.app.effectiveHostSeen(b.ID, b.LastSeenAt)
	return seen > 0 && float64(nowMs())-seen < hostStaleMs
}

// accountHost: a host a subscription may bind to (account_hosts).
type accountHost struct {
	ID                  string   `json:"id"`
	Inspector           *string  `json:"inspector"`
	Platform            string   `json:"platform"`
	LastSeenAt          *float64 `json:"lastSeenAt"`
	Connectivity        string   `json:"connectivity"`
	Eligible            bool     `json:"eligible"`
	OnboardingSupported bool     `json:"onboardingSupported"`
	CanPrepare          bool     `json:"canPrepare,omitempty"`
	*accountHostLogin
	Reason string `json:"reason"`
}

type accountHostLogin struct {
	State     string  `json:"state"`
	Binding   *string `json:"binding"`
	Readiness string  `json:"readiness"`
	FreeSlot  bool    `json:"freeSlot"`
}

// accountHostCandidates returns registered login candidates and the subset that runs agent work.
func accountHostCandidates(q *Request) (ids, exec []string, err error) {
	hosts, err := hostsLive(q)
	if err != nil {
		return nil, nil, err
	}
	var local, pub string
	for _, host := range hosts {
		if host.ID == defaultHostID(q) {
			local = host.ID
		}
		if pub == "" && slices.Contains(host.Roles, "publication") {
			pub = host.ID
		}
		if host.executes() {
			exec = append(exec, host.ID)
		}
	}
	for _, id := range append([]string{local, pub}, exec...) {
		if id != "" && !inList(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, exec, nil
}

// accountHosts: the hosts a subscription of this harness may bind to, with their inspector and readiness.
func accountHosts(q *Request, harness string) ([]accountHost, error) {
	ids, exec, err := accountHostCandidates(q)
	if err != nil {
		return nil, err
	}
	// Account onboarding can discover the configured local inspector before host registration.
	if local := defaultHostID(q); local != "" && !inList(ids, local) {
		ids = append([]string{local}, ids...)
	}
	accounts, err := accountRecs(q)
	if err != nil {
		return nil, err
	}
	out := []accountHost{}
	for _, id := range ids {
		inspector, err := hostWithRole(q, "inspector-for:"+id)
		if err != nil {
			return nil, err
		}
		allowed, err := harnessAllowed(q, id, harness)
		if err != nil {
			return nil, err
		}
		beat, err := accountHostBeat(q, id)
		if err != nil {
			return nil, err
		}
		native := inList(exec, id)
		// Prefer a fresh eligible native host. A configured inspector remains a fallback,
		// but its heartbeat and provider policy must describe the route actually dispatched.
		if inspector != "" {
			ib, err := accountHostBeat(q, inspector)
			if err != nil {
				return nil, err
			}
			ia, err := harnessAllowed(q, inspector, harness)
			if err != nil {
				return nil, err
			}
			if !(native && allowed && accountBeatOnline(q, beat)) && allowed && ia && (!native || accountBeatOnline(q, ib)) {
				beat = ib
			} else {
				inspector = ""
			}
		}
		look := id
		if inspector != "" {
			look = inspector
		}
		var previous *accountBinding
		for _, a := range accounts {
			if previous == nil {
				previous = a.binding(id, nil, false)
			}
		}
		platform := "unknown"
		if beat != nil && beat.Platform != nil {
			platform = *beat.Platform
		} else if previous != nil && previous.Platform != nil {
			platform = *previous.Platform
		}
		h := accountHost{ID: id, Platform: platform, Connectivity: "unknown", Eligible: allowed}
		if beat != nil {
			eff := q.app.effectiveHostSeen(look, beat.LastSeenAt)
			if eff > 0 {
				h.LastSeenAt = &eff
			} else if beat.LastSeenAt != 0 {
				h.LastSeenAt = &beat.LastSeenAt
			}
			h.Connectivity = "offline"
			if float64(nowMs())-eff < 30000 {
				h.Connectivity = "online"
			}
		}
		h.Reason = "Local Mac inspector; connectivity is not authentication"
		switch {
		case !allowed:
			h.Reason = fmt.Sprintf("%s is not allowed on this host (host setting harnesses.%s.allowed)", harness, harness)
		case native && inspector == "":
			h.Reason = "Native executor host; accounts bound by host observation, login on the host"
		case inspector == "":
			h.Reason = "Remote native executable/account not provisioned for onboarding"
		case platform != "darwin":
			h.Reason = "Await host platform/readiness metadata"
		}
		if inspector != "" {
			h.Inspector = &inspector
		}
		h.OnboardingSupported = native || (inspector != "" && platform == "darwin")
		h.CanPrepare = harness == "codex" && native && inspector == "" && allowed && h.Connectivity == "online" &&
			beat != nil && contract.HasCapability(beat.Capabilities, string(contract.CapabilityCodexHomeProvisionV1))
		out = append(out, h)
	}
	return out, nil
}

// accountHostOf: the host id of hosts (the last listed); nil when it is not one of them.
func accountHostOf(hs []accountHost, id string) *accountHost {
	var out *accountHost
	for i := range hs {
		if hs[i].ID == id {
			out = &hs[i]
		}
	}
	return out
}

func accountHostsOp(q *Request, r *contract.AccountHostsRequest) (any, error) {
	harness := "codex"
	if r.Harness != nil {
		harness = *r.Harness
	}
	var account *accountRec
	if r.AccountId == nil && !fullAccess(q.person) && !hasRole(q.person, "architect") {
		return nil, errNotFound
	}
	if r.AccountId != nil {
		a, err := accountGet(q, *r.AccountId)
		if err != nil {
			return nil, err
		}
		account, harness = &a, a.Harness
	}
	hs, err := accountHosts(q, harness)
	if err == nil && account != nil {
		err = accountHostLogins(q, *account, hs)
	}
	return struct {
		Hosts []accountHost `json:"hosts"`
	}{hs}, err
}

// accountMonth: what one subscription did since the month began. The fee stands beside it and is never divided among runs.
func accountMonth(q *Request, r *contract.AccountMonthRequest) (contract.AccountMonthReply, error) {
	var out contract.AccountMonthReply
	a, err := accountGet(q, r.AccountId)
	if err != nil {
		return out, err
	}
	if err := showDeleted(q); err != nil {
		return out, err
	}
	ids, err := q.db().AccountRetired(q.ctx(), a.ID)
	if err := errors.Join(err, hideDeleted(q)); err != nil {
		return out, err
	}
	now := time.Now().UTC()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	m, err := q.db().AccountMonth(q.ctx(), db.AccountMonthParams{AccountIds: append(ids, a.ID), Since: from})
	return contract.AccountMonthReply{From: from.UnixMilli(), Runs: m.Runs, SubscriptionUsd: m.SubscriptionUsd, Partial: m.Partial, TokensInput: m.TokensInput,
		TokensOutput: m.TokensOutput, TokensCacheRead: m.TokensCacheRead, TokensCacheWrite: m.TokensCacheWrite}, err
}

func accountHostLogins(q *Request, a accountRec, hosts []accountHost) error {
	claimed, err := claimedAccountBindings(q, a.ID)
	if err != nil {
		return err
	}
	catalogues, err := unscoped(q, func() ([]db.AccountCatalogue, error) {
		// Only hosts already visible to the caller receive catalogue-derived state below.
		return q.db().AccountCatalogues(q.ctx(), db.AccountCataloguesParams{Harness: &a.Harness})
	})
	if err != nil {
		return err
	}
	free := map[string]*string{}
	for _, catalogue := range catalogues {
		host := deref(catalogue.HostID)
		// Use the same first catalogue per host as accountLoginHandoff.
		if _, seen := free[host]; seen {
			continue
		}
		free[host] = nil
		bindings, err := loginCatalogueBindings(catalogue.Payload)
		if err != nil {
			return err
		}
		for _, b := range bindings {
			if (b.OwnerAccountID == nil || *b.OwnerAccountID == a.ID) && !claimed[host][deref(b.Name)] && a.binding(host, b.Name, true) == nil {
				free[host] = b.Name
				break
			}
		}
	}
	oauth := contract.HasAccountAuthProbe(a.Harness)
	for i := range hosts {
		h := &hosts[i]
		login := &accountHostLogin{State: "not-signed-in", Readiness: "unknown"}
		h.accountHostLogin = login
		b := a.binding(h.ID, nil, false)
		if b != nil {
			observation := accessSubscriptionHost(*b, oauth)
			login.Binding, login.Readiness = b.Binding, observation.Readiness
			h.Reason = deref(observation.StateText)
			switch {
			case observation.Readiness == "ready":
				login.State, h.Reason = "signed-in", ""
			case b.Login != nil && b.Login.State == "waiting" &&
				q.app.loginDeliveryLost(loginBindingKey{h.ID, a.ID, deref(b.Binding)}, b.Login.StartedAt):
				login.State, h.Reason = "failed", loginDeliveryLostText
			case deref(observation.Reason) == "auth-expired":
				login.State, h.Reason = "failed", "Authorization expired"
			case observation.Login != nil && observation.Login.State == "failed":
				login.State = "failed"
				h.Reason = firstString(deref(observation.Login.Text), "Sign-in failed")
			case deref(observation.Reason) == "auth-failed" || deref(observation.Reason) == "configuration-error":
				login.State = "failed"
			}
		}
		if !h.Eligible {
			login.State, h.Reason = "excluded", "Disallowed for this account"
			if a.Harness == "codex" {
				h.Reason = "Codex isn’t allowed on this host."
			}
			continue
		}
		h.OnboardingSupported = loginHostSupported(*h, a.Harness)
		login.FreeSlot = free[h.ID] != nil
		if login.State == "not-signed-in" {
			if accountLoginWaiting(b) {
				h.Reason = "Sign-in is already in progress on " + h.ID
				continue
			}
			if login.FreeSlot {
				login.Binding = free[h.ID]
			}
			switch {
			case !login.FreeSlot && !h.CanPrepare:
				h.Reason = "No free login slot yet"
			case !h.OnboardingSupported:
				h.Reason = "Sign-in needs a supported executor on " + h.ID
			case h.Connectivity != "online":
				h.Reason = h.ID + " is not online"
			default:
				h.Reason = ""
			}
		}
	}
	return nil
}

type accountInspectionPayload struct {
	Binding         *string         `json:"binding"`
	CreatedAt       json.RawMessage `json:"createdAt,omitempty"`
	LoginAction     *string         `json:"loginAction,omitempty"`
	Mode            string          `json:"mode,omitempty"`
	ReplacesLoginAt *int64          `json:"replacesLoginAt,omitempty"`
}

// accountInspectionRec: an inspection as stored (account_inspection); accountInspectionView adds its execution's state.
type accountInspectionRec struct {
	ID          string  `json:"id"`
	AccountID   string  `json:"accountId"`
	HostID      string  `json:"hostId"`
	ExecutionID string  `json:"executionId"`
	ProjectID   *string `json:"projectId,omitempty"`
	accountInspectionPayload
}

func accountInspectionOf(r db.AccountInspection) (accountInspectionRec, error) {
	v := accountInspectionRec{
		ID:          r.ID,
		AccountID:   deref(r.AccountID),
		HostID:      deref(r.HostID),
		ExecutionID: deref(r.ExecutionID),
		ProjectID:   r.ProjectID,
	}
	err := lenientDecode(r.Payload, &v.accountInspectionPayload)
	return v, err
}

func accountInspections(q *Request, accountID string) ([]accountInspectionRec, error) {
	rows, err := q.db().AccountInspections(q.ctx(), &accountID)
	if err != nil {
		return nil, err
	}
	out := make([]accountInspectionRec, 0, len(rows))
	for _, r := range rows {
		v, err := accountInspectionOf(r)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

type accountInspectionView struct {
	accountInspectionRec
	State *string         `json:"state"`
	Error json.RawMessage `json:"error"`
}

// accountInspectionExec: the fields of an inspection's execution read here.
type accountInspectionExec struct {
	State       *string         `json:"state"`
	Observation string          `json:"observation"`
	Error       json.RawMessage `json:"error"`
}

// Retained inspections predate host_job and may still be tool_run; the general execution reader excludes those.
func accountInspectionExecution(q *Request, inspectionID string) (accountInspectionExec, error) {
	var e accountInspectionExec
	raw, err := q.db().AccountInspectionExecution(q.ctx(), inspectionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, errNotFound
	}
	if err != nil {
		return e, err
	}
	return e, json.Unmarshal(raw, &e)
}

func accountListInspections(q *Request, accounts []accountRec) (map[string][]accountInspectionView, error) {
	out := make(map[string][]accountInspectionView, len(accounts))
	if len(accounts) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.ID)
		out[a.ID] = []accountInspectionView{}
	}
	rows, err := q.db().AccountListInspections(q.ctx(), ids)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		i, err := accountInspectionOf(r.AccountInspection)
		if err != nil {
			return nil, err
		}
		if r.Record == nil {
			return nil, errNotFound
		}
		var e accountInspectionExec
		if err := json.Unmarshal(r.Record, &e); err != nil {
			return nil, err
		}
		out[i.AccountID] = append(out[i.AccountID], accountInspectionView{
			accountInspectionRec: i, State: e.State, Error: orNull(e.Error),
		})
	}
	return out, nil
}

// accountView: a subscription as account_list shows it.
type accountView struct {
	accountRec
	Inspections []accountInspectionView `json:"inspections"`
	Checks      []json.RawMessage       `json:"checks"`
	History     []json.RawMessage       `json:"history"`
}

type accountCataloguePayload struct {
	ObservedAt json.RawMessage   `json:"observedAt,omitempty"`
	Bindings   []json.RawMessage `json:"bindings"`
}

type accountCatalogueRec struct {
	ID        string  `json:"id"`
	HostID    *string `json:"hostId,omitempty"`
	Harness   *string `json:"harness,omitempty"`
	ProjectID *string `json:"projectId,omitempty"`
	accountCataloguePayload
}

func accountList(q *Request) (any, error) {
	catRows, err := q.db().AccountCatalogues(q.ctx(), db.AccountCataloguesParams{})
	if err != nil {
		return nil, err
	}
	cats := make([]json.RawMessage, 0, len(catRows))
	for _, cr := range catRows {
		c := accountCatalogueRec{ID: cr.ID, HostID: cr.HostID, Harness: cr.Harness, ProjectID: cr.ProjectID}
		if err := lenientDecode(cr.Payload, &c.accountCataloguePayload); err != nil {
			return nil, err
		}
		cats = append(cats, jsonBytes(c))
	}
	as, err := accountRecs(q)
	if err != nil {
		return nil, err
	}
	changes, err := q.db().AuditOfKind(q.ctx(), "account")
	if err != nil {
		return nil, err
	}
	inspections, err := accountListInspections(q, as)
	if err != nil {
		return nil, err
	}
	out := []accountView{}
	for _, a := range as {
		v := accountView{accountRec: a, Inspections: inspections[a.ID], History: []json.RawMessage{}}
		chks, err := accountChecks(q, a.ID, nil, nil)
		if err != nil {
			return nil, err
		}
		v.Checks = make([]json.RawMessage, 0, len(chks))
		for _, chk := range chks {
			v.Checks = append(v.Checks, jsonBytes(chk))
		}
		for _, h := range changes {
			if h.Target == "account:"+a.ID {
				v.History = append(v.History, json.RawMessage(h.Data))
			}
		}
		out = append(out, v)
	}
	return struct {
		Catalogues []json.RawMessage `json:"catalogues"`
		Accounts   []accountView     `json:"accounts"`
	}{cats, out}, nil
}

// loginCommands: each harness's native login, as accounts tell the owner (contracts/vocabulary.json).
var loginCommands = func() map[string]string {
	out := map[string]string{}
	for _, h := range contract.Vocabulary.Harnesses {
		out[h.ID] = h.Login
	}
	return out
}()

func accountCreate(q *Request, r *contract.AccountCreateRequest) (any, error) {
	harness := r.Harness
	if !accountName.MatchString(r.Name) || !inList(contract.HarnessIDs(), harness) {
		return nil, fail(400, "Expected account name and harness")
	}
	same, err := q.db().AccountNameTaken(q.ctx(), &r.Name)
	if err != nil {
		return nil, err
	}
	if same {
		return nil, fail(409, "Account name exists")
	}
	director := q.person.Email
	holder := director
	if r.Holder != nil {
		holder = strings.ToLower(*r.Holder)
	}
	if holder != director && !fullAccess(q.person) {
		return nil, fail(403, "Only the owner creates a subscription for another person")
	}
	kind, plan, comment := "personal", deref(r.Plan), deref(r.Comment)
	login := "Sign in from System › Access. Fleet starts " + loginCommands[harness] + " under the protected binding on the selected host. Creating the account does not sign it in."
	a := accountRec{ID: newID(), Name: r.Name, Harness: harness, Holder: holder, Intake: "all",
		accountPayload: accountPayload{Kind: &kind, Plan: &plan, billingMark: billingFrom(contract.BillingSubscription), Comment: &comment, Login: &login,
			Take: json.RawMessage(`{"projects":[]}`), SwitchPct: json.RawMessage("null"), CreatedAt: jsonBytes(nowMs()), Bindings: []json.RawMessage{}}}
	return a, accountPut(q, a)
}

// billingMark: how a subscription or API key is paid, stored on its record; fleet_billing_basis gives it to each run once.
type billingMark struct {
	Billing      *contract.Billing `json:"billing,omitempty"`
	BillingSince *int64            `json:"billingSince,omitempty"`
}

// billingFrom: how a subscription or API key is paid from now on. The runs before keep the basis they had.
func billingFrom(b contract.Billing) billingMark {
	return billingMark{Billing: &b, BillingSince: ptr(nowMs())}
}

func integrationHost(q *Request) (string, error) {
	return hostWithRole(q, "inspector-for:"+defaultHostID(q))
}

// Include inspections in flight so a discovered slot stays reserved until the host reports ownership
// or the inspection ends. The queue and account receipts both take GLOBAL.
func claimedAccountBindings(q *Request, accountID string) (map[string]map[string]bool, error) {
	return unscoped(q, func() (map[string]map[string]bool, error) {
		return readClaimedAccountBindings(q, accountID)
	})
}

func readClaimedAccountBindings(q *Request, accountID string) (map[string]map[string]bool, error) {
	others, err := accountRecs(q)
	if err != nil {
		return nil, err
	}
	claimed := map[string]map[string]bool{}
	add := func(host, name string) {
		if claimed[host] == nil {
			claimed[host] = map[string]bool{}
		}
		claimed[host][name] = true
	}
	for _, o := range others {
		if o.ID != accountID {
			for _, b := range o.bindings() {
				add(deref(b.HostID), deref(b.Binding))
			}
		}
	}
	pending, err := q.db().AccountPendingBindings(q.ctx(), accountID)
	if err != nil {
		return nil, err
	}
	for _, b := range pending {
		add(deref(b.HostID), b.Binding)
	}
	return claimed, nil
}

func accountBound(q *Request, a accountRec, host string, name *string) error {
	claimed, err := claimedAccountBindings(q, a.ID)
	if err != nil {
		return err
	}
	if claimed[host][deref(name)] {
		return fail(409, "Host binding already belongs to another managed account")
	}
	bindings, err := unscoped(q, func() ([]catalogueBinding, error) {
		return accountHostCatalogue(q, host, a.Harness)
	})
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if sameText(b.Name, name) && b.OwnerAccountID != nil && *b.OwnerAccountID != a.ID {
			return fail(409, "Host binding already belongs to another managed account")
		}
	}
	return nil
}

// accountInspect: a read-only inspection command to the selected host or its inspector; the native catalogue when
// binding is nil (account_discover), else the status of that binding (account_connect). host "" is the default host.
func accountInspect(q *Request, accountID, host string, wanted *string) (any, error) {
	return accountInspectMode(q, accountID, host, wanted, "", nil)
}

// accountInspectMode: accountInspect, or with mode "login" the start of the binding's login on the host (the owner's
// Sign in on System › Access): the host reports the CLI's sign-in link and code.
func accountInspectMode(q *Request, accountID, host string, wanted *string, login string, start *accountLoginStart) (any, error) {
	catalogue := wanted == nil
	a, err := accountGet(q, accountID)
	if err != nil {
		return nil, err
	}
	if host == "" {
		host = defaultHostID(q)
	}
	hs, err := accountHosts(q, a.Harness)
	if err != nil {
		return nil, err
	}
	h := accountHostOf(hs, host)
	switch {
	case h == nil:
		return nil, fail(404, "Unknown host")
	case !h.Eligible:
		return nil, fail(409, h.Reason)
	case h.Connectivity != "online":
		return nil, fail(409, "Host "+h.Connectivity+"; native login/readiness unknown")
	case !h.OnboardingSupported:
		return nil, fail(409, h.Reason)
	}
	var binding *string
	if !catalogue {
		if !contract.AccountBindingName.MatchString(*wanted) {
			return nil, fail(400, "Expected host-owned binding identifier")
		}
		binding = wanted
		if err := accountBound(q, a, host, binding); err != nil {
			return nil, err
		}
		if h.Inspector != nil && *h.Inspector != host && contract.HasAccountAuthProbe(a.Harness) {
			return nil, fail(409, "This binding needs its own online executor")
		}
	}
	mode := "status"
	if catalogue {
		mode = "catalogue"
	}
	if login != "" {
		mode = login
	}
	return queueAccountInspection(q, a, *h, binding, mode, "", start)
}

// accountLoginStart distinguishes the host action's retry from an ordinary Access login.
type accountLoginStart struct {
	replaces *int64
}

func queueAccountInspection(q *Request, a accountRec, h accountHost, binding *string, mode, trigger string, start *accountLoginStart) (accountInspectionRec, error) {
	host, integ := h.ID, h.ID
	if h.Inspector != nil && *h.Inspector != "" {
		integ = *h.Inspector
	}
	olds, err := accountInspections(q, a.ID)
	if err != nil {
		return accountInspectionRec{}, err
	}
	if isAccountLoginMode(mode) {
		current := a.binding(host, nil, false)
		if accountLoginWaiting(current) && !sameText(current.Binding, binding) {
			return accountInspectionRec{}, fail(409, "Another sign-in is already in progress on "+host)
		}
	}
	for _, x := range olds {
		if x.HostID != host {
			continue
		}
		if isAccountLoginMode(mode) {
			// An inspection can be queued before the host publishes its waiting prompt.
			if isAccountLoginMode(x.Mode) && (!sameText(x.Binding, binding) ||
				x.Mode == contract.AccountProvisionLoginMode || mode == contract.AccountProvisionLoginMode || start != nil) {
				e, err := accountInspectionExecution(q, x.ID)
				if err != nil {
					return accountInspectionRec{}, err
				}
				if !executionEnds(deref(e.State)) && e.Observation != "unconfirmed" {
					if !sameText(x.Binding, binding) {
						return accountInspectionRec{}, fail(409, "Another sign-in is already in progress on "+host)
					}
					if start == nil || start.replaces == nil || (x.ReplacesLoginAt != nil && *x.ReplacesLoginAt == *start.replaces) {
						return x, nil
					}
				}
			}
			continue
		}
		if !sameText(x.Binding, binding) {
			continue
		}
		if x.Mode != mode && (trigger != accountAuthWatchdog || !isAccountLoginMode(x.Mode)) {
			continue
		}
		e, err := accountInspectionExecution(q, x.ID)
		if err != nil {
			return accountInspectionRec{}, err
		}
		if !executionEnds(deref(e.State)) && e.Observation != "unconfirmed" {
			return x, nil
		}
		if trigger == accountAuthWatchdog && x.Mode == "status" {
			// Suppress requeue while the executor has not reported the observation. A reported failure sets a retry time
			// after the inspection; the pass has already waited for it.
			at, _ := jsonAs[int64](x.CreatedAt)
			b := a.binding(host, binding, true)
			if reported := b != nil && b.AuthRetryAt > at; !reported && nowMs()-at < accountAuthInterval.Milliseconds() {
				return x, nil
			}
		}
	}
	var projectID *string
	if isAccountLoginMode(mode) {
		projectID = a.ProjectID
	}
	id, err := accountInspectionOnProject(q, integ, contract.AccountInspectPayload{AccountId: a.ID, Harness: a.Harness, Binding: binding, NativeHostId: &host, Mode: &mode}, trigger, projectID)
	if err != nil {
		return accountInspectionRec{}, err
	}
	action := "Read-only inspection; no authentication changes. Await host result, then explicit login handoff only if needed."
	r := accountInspectionRec{ID: newID(), AccountID: a.ID, HostID: host, ExecutionID: id, ProjectID: projectID,
		accountInspectionPayload: accountInspectionPayload{Binding: binding, CreatedAt: jsonBytes(nowMs()), LoginAction: &action, Mode: mode}}
	if start != nil {
		r.ReplacesLoginAt = start.replaces
	}
	return r, q.db().AccountInspectionPut(q.ctx(), db.AccountInspectionPutParams{
		ID:          r.ID,
		AccountID:   &r.AccountID,
		ExecutionID: &r.ExecutionID,
		HostID:      &r.HostID,
		ProjectID:   r.ProjectID,
		Payload:     jsonBytes(r.accountInspectionPayload),
	})
}

// loginArgv: the login arguments of each harness's binary; nil where the bound agent logs in on its own.
var loginArgv = func() map[string][]string {
	out := map[string][]string{}
	for _, h := range contract.Vocabulary.Harnesses {
		out[h.ID] = h.LoginArgv
	}
	return out
}()

// catalogueBinding: one binding of a host's catalogue (account-catalogue), as accountCatalogue writes it.
type catalogueBinding struct {
	OwnerAccountID   *string         `json:"ownerAccountId,omitempty"`
	Name             *string         `json:"name"`
	Executable       json.RawMessage `json:"executable"`
	Environment      json.RawMessage `json:"environment"`
	BehaviorApproved json.RawMessage `json:"behaviorApproved,omitempty"`
}

func isAccountLoginMode(mode string) bool {
	return mode == "login" || mode == contract.AccountProvisionLoginMode
}

func accountHostCatalogue(q *Request, host, harness string) ([]catalogueBinding, error) {
	rows, err := q.db().AccountCatalogues(q.ctx(), db.AccountCataloguesParams{HostID: &host, Harness: &harness})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return loginCatalogueBindings(rows[0].Payload)
}

func loginHostSupported(host accountHost, harness string) bool {
	return host.OnboardingSupported && len(loginArgv[harness]) != 0 &&
		(host.Inspector == nil || *host.Inspector == host.ID || !contract.HasAccountAuthProbe(harness))
}

func loginCatalogueBindings(payload json.RawMessage) ([]catalogueBinding, error) {
	var catalogue accountCataloguePayload
	if err := lenientDecode(payload, &catalogue); err != nil {
		return nil, err
	}
	var out []catalogueBinding
	for _, raw := range catalogue.Bindings {
		b, ok := jsonAs[catalogueBinding](raw)
		executable, _ := jsonAs[string](b.Executable)
		if ok && contract.AccountBindingName.MatchString(deref(b.Name)) && absoluteAccountPath(executable) {
			out = append(out, b)
		}
	}
	return out, nil
}

// bindingLoginMetadata uses only the roots retained for the selected subscription binding.
func bindingLoginMetadata(b *accountBinding, harness string) *catalogueBinding {
	if b == nil {
		return nil
	}
	roots, ok := jsonAs[contract.AccountRoots](b.Roots)
	if !ok || !absoluteAccountPath(deref(roots.Executable)) || !absoluteAccountPath(deref(roots.Home)) {
		return nil
	}
	env := contract.AccountEnvironment{HOME: roots.Home}
	switch harness {
	case "codex":
		env.CODEXHOME = roots.NativeHome
	case "claude":
		env.CLAUDECONFIGDIR = roots.NativeHome
	case "antigravity":
		env.GEMINIHOME = roots.NativeHome
	}
	if harness != "acp" && !absoluteAccountPath(deref(roots.NativeHome)) {
		return nil
	}
	if authority := deref(roots.CredentialAuthority); authority != "" {
		if authority != "native-current" || !absoluteAccountPath(deref(roots.CredentialHome)) {
			return nil
		}
		if harness == "claude" || harness == "antigravity" {
			env.HOME = roots.CredentialHome
		}
	}
	return &catalogueBinding{Name: b.Binding, Executable: jsonBytes(roots.Executable), Environment: jsonBytes(env)}
}

// Native executors and the Mac inspector report paths in Unix form, including WSL.
func absoluteAccountPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.ContainsAny(p, "\x00\r\n")
}

type accountCheckPayload struct {
	Readiness           string          `json:"readiness"`
	Roots               json.RawMessage `json:"roots"`
	Reason              json.RawMessage `json:"reason"`
	NativeLoginObserved *bool           `json:"nativeLoginObserved"`
	Quota               string          `json:"quota"`
	ObservedAt          json.RawMessage `json:"observedAt"`
}

// accountCheckRec: an observation of one binding (account-check), as accountReport writes it.
type accountCheckRec struct {
	ID        string  `json:"id"`
	AccountID string  `json:"accountId"`
	HostID    string  `json:"hostId"`
	Binding   string  `json:"binding"`
	ProjectID *string `json:"projectId,omitempty"`
	accountCheckPayload
}

func accountChecks(q *Request, accountID string, hostID, binding *string) ([]accountCheckRec, error) {
	rows, err := q.db().AccountChecks(q.ctx(), db.AccountChecksParams{AccountID: accountID, HostID: hostID, Binding: binding})
	if err != nil {
		return nil, err
	}
	out := make([]accountCheckRec, 0, len(rows))
	for _, r := range rows {
		c := accountCheckRec{
			ID:        r.ID,
			AccountID: deref(r.AccountID),
			HostID:    deref(r.HostID),
			Binding:   deref(r.Binding),
			ProjectID: r.ProjectID,
		}
		if err := lenientDecode(r.Payload, &c.accountCheckPayload); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// isNull: an absent or JSON null value.
func isNull(v json.RawMessage) bool { return len(v) == 0 || string(v) == "null" }

// orNull: an absent value as JSON null.
func orNull(v json.RawMessage) json.RawMessage {
	if len(v) == 0 {
		return json.RawMessage("null")
	}
	return v
}

func accountLoginHandoff(q *Request, r *contract.AccountLoginHandoffRequest) (contract.AccountLoginHandoffReply, error) {
	var no contract.AccountLoginHandoffReply
	a, err := accountGet(q, r.AccountId)
	if err != nil {
		return no, err
	}
	hs, err := accountHosts(q, a.Harness)
	if err != nil {
		return no, err
	}
	host := accountHostOf(hs, r.HostId)
	if host == nil || !host.Eligible || !host.OnboardingSupported || host.Connectivity != "online" {
		return no, fail(409, "No eligible supported online native login host")
	}
	name := r.Binding
	existing := a.binding(host.ID, name, name != nil)
	if name == nil && existing != nil {
		name = existing.Binding
	}
	if !contract.AccountBindingName.MatchString(deref(name)) {
		return no, fail(409, "Choose a protected host binding first")
	}
	bindings, err := accountHostCatalogue(q, host.ID, a.Harness)
	if err != nil {
		return no, err
	}
	var binding *catalogueBinding
	for _, b := range bindings {
		if sameText(b.Name, name) && (b.OwnerAccountID == nil || *b.OwnerAccountID == a.ID) {
			binding = &b
			break
		}
	}
	if binding == nil {
		binding = bindingLoginMetadata(existing, a.Harness)
	}
	if binding == nil {
		return no, fail(409, "Discover a protected host binding first; browser cannot supply roots")
	}
	checks, err := accountChecks(q, a.ID, &host.ID, name)
	if err != nil {
		return no, err
	}
	var reason, basedOn json.RawMessage
	if len(checks) > 0 {
		latest := checks[len(checks)-1]
		reason, basedOn = latest.Reason, latest.ObservedAt
	}
	if existing != nil {
		if isNull(reason) {
			if lc, ok := jsonAs[struct {
				Reason json.RawMessage `json:"reason"`
			}](existing.LastCheck); ok {
				reason = lc.Reason
			}
		}
		if isNull(basedOn) {
			basedOn = existing.ObservedAt
		}
	}
	reasonText, _ := jsonAs[string](reason)
	var command []string
	var warning *string
	interaction := "Login need is not established: inspect status first; missing executable/config requires host provisioning."
	if existing != nil && existing.AuthFailedAt > 0 {
		reasonText = "auth-expired"
	}
	if (reasonText == "login-absent" || reasonText == "auth-expired") && len(loginArgv[a.Harness]) > 0 {
		command = loginArgv[a.Harness]
		interaction = "Open System › Access and sign in on the selected host. Enter your password only on the provider page. If Fleet requests the provider's authorization code, submit it in the sign-in form."
	} else if existing != nil && deref(existing.Readiness) == "ready" {
		interaction = "Existing ready binding: no login needed; recheck metadata only."
	}
	if a.Harness == "antigravity" {
		w := "Native-current login may replace the shared principal; explicit operator review before any login."
		warning = &w
	}
	return contract.AccountLoginHandoffReply{ObservedAt: nowMs(), BasedOnCheckAt: orNull(basedOn), HostId: host.ID, Binding: jsonBytes(name),
		Environment: orNull(binding.Environment), Executable: orNull(binding.Executable), Command: jsonBytes(command), RequiredUserInteraction: jsonBytes(interaction),
		Warning: jsonBytes(warning), Quota: "unknown", AuthChanged: false}, nil
}

// accountUpdate: the request as typed; whether switchPct, planWeight and lowPct were sent (null clears them) is read
// from the body as sent.
func validateTakeProjects(q *Request, email string, value json.RawMessage) (json.RawMessage, error) {
	t, ok := jsonAs[struct {
		Projects *[]json.RawMessage `json:"projects"`
	}](value)
	if !ok || t.Projects == nil {
		return nil, fail(400, "take: {projects: [ids]}")
	}
	holder := q.peopleSnapshot().person(email)
	uniq := []string{}
	for _, x := range *t.Projects {
		s, isStr := jsonAs[string](x)
		if !isStr {
			return nil, fail(400, "take: {projects: [ids]}")
		}
		if !mayAccessProjectID(holder, s) {
			return nil, fail(400, fmt.Sprintf("%s has no grant on %s; a take needs one", email, s))
		}
		if !inList(uniq, s) {
			uniq = append(uniq, s)
		}
	}
	return jsonBytes(struct {
		Projects []string `json:"projects"`
	}{uniq}), nil
}

func accountUpdate(q *Request, r *contract.AccountUpdateRequest) (any, error) {
	var sent struct {
		SwitchPct     json.RawMessage `json:"switchPct"`
		PlanWeight    json.RawMessage `json:"planWeight"`
		LowPct        json.RawMessage `json:"lowPct"`
		MonthlyFeeUsd json.RawMessage `json:"monthlyFeeUsd"`
	}
	_ = json.Unmarshal(q.body, &sent)
	for field := range recOf(q.body) {
		if byAgent(q) && !slices.Contains(agentAccountFields, field) {
			return nil, closed("change " + field + " of a subscription; it may write plan and monthlyFeeUsd")
		}
	}
	a, err := accountGetForUpdate(q, r.AccountId)
	if err != nil {
		return nil, err
	}
	// Stricter than the declared holder:account rule, which an architect passes: only the holder or the owner changes it.
	p := q.person
	if p != nil && !fullAccess(p) && p.Email != a.Holder {
		return nil, fail(403, "Only the holder or the owner changes this subscription")
	}
	// Each change: its field, the stored and the new value, and how the record takes it.
	type change struct {
		field      string
		prev, next any
		apply      func(*accountRec)
	}
	changes := []change{}
	if r.Intake != nil {
		in := string(*r.Intake)
		if in != "all" && in != "paused" {
			return nil, fail(400, "intake: all or paused")
		}
		changes = append(changes, change{"intake", a.Intake, in, func(x *accountRec) { x.Intake = in }})
	}
	for _, f := range []struct {
		name string
		v    *string
		at   func(*accountRec) **string
	}{{"plan", r.Plan, func(x *accountRec) **string { return &x.Plan }}, {"comment", r.Comment, func(x *accountRec) **string { return &x.Comment }}} {
		if f.v == nil {
			continue
		}
		if len(*f.v) > 2000 {
			return nil, fail(400, f.name+": text")
		}
		v, at := *f.v, f.at
		changes = append(changes, change{f.name, *at(&a), v, func(x *accountRec) { *at(x) = &v }})
	}
	// fleet-people-access.md section 8: planWeight (default 1) weights the pool; lowPct (default off) marks Low.
	// planWeight is bounded so the weighted pool sums stay finite numbers; no plan is a trillion base plans.
	for _, f := range []struct {
		name, msg string
		sent      json.RawMessage
		v         *float64
		max       float64
		at        func(*accountRec) *json.RawMessage
	}{
		{"switchPct", "switchPct: 1-100 or null", sent.SwitchPct, r.SwitchPct, 100, func(x *accountRec) *json.RawMessage { return &x.SwitchPct }},
		{"planWeight", "planWeight: a positive number up to 1e12, or null (1)", sent.PlanWeight, r.PlanWeight, 1e12, func(x *accountRec) *json.RawMessage { return &x.PlanWeight }},
		{"lowPct", "lowPct: 1-100 or null (off)", sent.LowPct, r.LowPct, 100, func(x *accountRec) *json.RawMessage { return &x.LowPct }},
		{"monthlyFeeUsd", "monthlyFeeUsd: a positive number up to 1e6, or null (not known)", sent.MonthlyFeeUsd, r.MonthlyFeeUsd, 1e6, func(x *accountRec) *json.RawMessage { return &x.MonthlyFeeUsd }},
	} {
		if len(f.sent) == 0 {
			continue
		}
		if f.v != nil && !(*f.v > 0 && *f.v <= f.max) {
			return nil, fail(400, f.msg)
		}
		v, at := json.RawMessage(jsonBytes(f.v)), f.at
		changes = append(changes, change{f.name, *at(&a), v, func(x *accountRec) { *at(x) = v }})
	}
	if !isNull(r.Take) {
		take, err := validateTakeProjects(q, a.Holder, r.Take)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change{"take", a.Take, take, func(x *accountRec) { x.Take = take }})
	}
	if r.Billing != nil && *r.Billing != valueOr(a.Billing) {
		mark := billingFrom(*r.Billing)
		changes = append(changes, change{"billing", a.Billing, mark.Billing, func(x *accountRec) { x.billingMark = mark }})
	}
	newHolder := ""
	if r.Holder != nil {
		if p != nil && !fullAccess(p) {
			return nil, fail(403, "Only the owner changes the holder")
		}
		newHolder = strings.ToLower(*r.Holder)
		if q.peopleSnapshot().person(newHolder) == nil {
			return nil, fail(400, "Holder is not a person")
		}
		h := newHolder
		changes = append(changes, change{"holder", a.Holder, h, func(x *accountRec) { x.Holder = h }})
	}
	auditHolder := a.Holder
	if newHolder != "" {
		auditHolder = newHolder
	}
	changed := []string{}
	for _, c := range changes {
		if js(c.prev) == js(c.next) {
			continue
		}
		changed = append(changed, c.field)
		if err := audit(q, "account:"+a.ID, c.field, c.prev, c.next, auditExtra{Holder: auditHolder}); err != nil {
			return nil, err
		}
	}
	for _, c := range changes {
		c.apply(&a)
	}
	now := nowMs()
	a.UpdatedAt = &now
	return a, accountPut(q, a)
}

var checkReasons = []string{"ready", "auth-verified", "auth-expired", "auth-failed", "login-started", "login-failed", "login-absent", "executable-missing", "binding-unprovisioned", "binding-absent", "status-unknown", "catalogue-only", "configuration-error"}

// accountLastCheck: a binding's last check as accountReport writes it.
type accountLastCheck struct {
	AuthCause           string `json:"authCause,omitempty"`
	Readiness           string `json:"readiness"`
	Reason              string `json:"reason"`
	NativeLoginObserved *bool  `json:"nativeLoginObserved"`
	Quota               string `json:"quota"`
	ObservedAt          int64  `json:"observedAt"`
}

// accountBindingOut: a binding as accountReport writes it.
type accountBindingOut struct {
	accountAuthState
	HostID         string            `json:"hostId"`
	Binding        string            `json:"binding"`
	Platform       contract.Platform `json:"platform"`
	Readiness      string            `json:"readiness"`
	ObservedAt     int64             `json:"observedAt"`
	Roots          json.RawMessage   `json:"roots"`
	LastCheck      accountLastCheck  `json:"lastCheck"`
	ReadinessBasis string            `json:"readinessBasis"`
	Authority      string            `json:"authority"`
	// J5 (docs/designs/fleet-ia-and-journeys.md section 3): models probed at inspection; rejectedModels are models a run on
	// this binding failed with as not found. A fresh probe clears what runs learned.
	Models           []string         `json:"models,omitempty"`
	ModelsObservedAt *int64           `json:"modelsObservedAt,omitempty"`
	RejectedModels   map[string]int64 `json:"rejectedModels,omitempty"`
	// The latest sign-in prompt and outcome. Status inspections update readiness independently.
	Login              *contract.AccountLoginPrompt `json:"login,omitempty"`
	QuotaIdentityAfter *int64                       `json:"quotaIdentityAfter,omitempty"`
}

// accountReport: a host's observation of one binding of a subscription.
func accountReport(q *Request, b *contract.AccountObservation, host, loginExecutor string, sentAt int64, checkID string) (any, error) {
	a, err := accountGetForUpdate(q, b.AccountId)
	if err != nil {
		return nil, err
	}
	if b.Reason == "binding-absent" && b.Login == nil {
		held, err := tightCleanupProbeHeld(q, a, host, b.Binding)
		if err != nil {
			return nil, err
		}
		if held {
			return a, nil
		}
	}
	integ, err := integrationHost(q)
	if err != nil {
		return nil, err
	}
	pub, err := hostWithRole(q, "publication")
	if err != nil {
		return nil, err
	}
	exec, err := executionHostIDs(q)
	if err != nil {
		return nil, err
	}
	known := append([]string{defaultHostID(q), integ, pub}, exec...)
	if host == "" || !inList(known, host) || !contract.AccountBindingName.MatchString(b.Binding) || !inList([]string{"ready", "unavailable", "unknown"}, b.Readiness) {
		return nil, fail(400, "Invalid host account observation")
	}
	if ok, err := harnessAllowed(q, host, a.Harness); err != nil || !ok {
		if err == nil {
			err = fail(409, fmt.Sprintf("%s is not allowed on host %s", a.Harness, host))
		}
		return nil, err
	}
	if err := accountBound(q, a, host, &b.Binding); err != nil {
		return nil, err
	}
	checks, err := q.db().AccountChecks(q.ctx(), db.AccountChecksParams{AccountID: a.ID, HostID: &host, Binding: &b.Binding})
	if err != nil {
		return nil, err
	}
	for _, c := range checks {
		if c.ID == checkID {
			return a, nil
		}
	}
	var previous *accountBinding
	for _, x := range a.bindings() {
		if deref(x.HostID) == host && deref(x.Binding) == b.Binding {
			previous = &x
		}
	}
	if b.Login != nil && previous != nil && previous.Login != nil {
		prior := previous.Login
		if b.Login.StartedAt < prior.StartedAt ||
			(b.Login.StartedAt == prior.StartedAt && b.Login.State == "waiting" && prior.State != "waiting") {
			return a, nil
		}
	}
	observedAt := nowMs()
	reason := "legacy-observation"
	if inList(checkReasons, b.Reason) {
		reason = b.Reason
	}
	var authCause string
	if reason == "auth-expired" && contract.ValidAccountAuthCause(deref(b.AuthCause)) {
		authCause = *b.AuthCause
	}
	var roots json.RawMessage
	if r := b.Roots; r != nil {
		kept := *r
		for _, s := range []**string{&kept.Home, &kept.NativeHome, &kept.CredentialHome, &kept.CredentialAuthority, &kept.Executable} {
			if *s != nil && len(**s) >= 2000 {
				*s = nil
			}
		}
		roots = jsonBytes(kept)
	} else if previous != nil {
		roots = previous.Roots
	}
	roots = orNull(roots)
	retained := reason == "catalogue-only" && previous != nil && deref(previous.Readiness) == "ready"
	readiness, basis := b.Readiness, "Latest host status and behavior approval"
	if retained {
		readiness, basis = "ready", "Prior qualified ready binding retained; catalogue is not new authentication proof"
	}
	identityAfter := observedAt
	if retained {
		identityAfter = previous.quotaIdentityAfter()
	}
	last := accountLastCheck{Readiness: b.Readiness, Reason: reason, AuthCause: authCause, NativeLoginObserved: b.NativeLoginObserved, Quota: "unknown", ObservedAt: observedAt}
	binding := accountBindingOut{HostID: host, Binding: b.Binding, Platform: b.Platform, Readiness: readiness, ObservedAt: observedAt, Roots: roots,
		QuotaIdentityAfter: &identityAfter, LastCheck: last, ReadinessBasis: basis, Authority: "host-owned native registry; no credentials transferred", Login: b.Login}
	if !applyAccountAuthObservation(&binding, previous, a.Harness, sentAt) {
		return a, nil
	}
	if b.Login == nil && previous != nil {
		binding.Login = previous.Login
	}
	if b.ModelsEmpty != nil && *b.ModelsEmpty {
		b.Models = []string{} // stored as absent, so placement reads it as not probed
	}
	switch {
	case b.Models != nil:
		// A malformed name is dropped, never the observation: readiness still counts.
		kept := []string{}
		for _, m := range b.Models {
			if m != "" && len(m) <= 200 && len(kept) < 200 {
				kept = append(kept, m)
			}
		}
		binding.Models, binding.ModelsObservedAt = kept, &observedAt
	case previous != nil:
		binding.Models, binding.ModelsObservedAt, binding.RejectedModels = previous.Models, previous.ModelsObservedAt, previous.RejectedModels
	}
	if b.Models != nil {
		before := previous
		if before == nil { // a new slot takes over the host's login
			before = a.binding(host, nil, false)
		}
		offered := binding.Models
		if before != nil && before.Models != nil {
			offered = before.Models
		}
		modelOffersChanged(q, contract.ProfileHarness(a.Harness), offered, binding.Models)
	}
	check := accountCheckRec{ID: checkID, AccountID: a.ID, HostID: host, Binding: b.Binding,
		accountCheckPayload: accountCheckPayload{Readiness: b.Readiness, Roots: roots, Reason: jsonBytes(reason), NativeLoginObserved: b.NativeLoginObserved,
			Quota: "unknown", ObservedAt: jsonBytes(observedAt)}}
	if err := q.db().AccountCheckPut(q.ctx(), db.AccountCheckPutParams{
		ID:        check.ID,
		AccountID: &check.AccountID,
		HostID:    &check.HostID,
		Binding:   &check.Binding,
		ProjectID: check.ProjectID,
		Payload:   jsonBytes(check.accountCheckPayload),
	}); err != nil {
		return nil, err
	}
	current := a.binding(host, nil, false)
	if current == nil || deref(current.Binding) == b.Binding || replaceAccountBinding(a.Harness, *current, binding) {
		encoded := jsonBytes(binding)
		kept := make([]json.RawMessage, 0, len(a.Bindings)+1)
		inserted := false
		for _, x := range a.bindings() {
			if deref(x.HostID) != host {
				kept = append(kept, x.raw)
			} else if !inserted {
				kept = append(kept, encoded)
				inserted = true
			}
		}
		if !inserted {
			kept = append(kept, encoded)
		}
		a.Bindings = kept
		if loginExecutor != "" && b.Login != nil {
			key := loginBindingKey{host, b.AccountId, b.Binding}
			afterCommit(q, func() { q.app.observeLoginPrompt(key, loginExecutor, *b.Login) })
		}
	}
	if a.Bindings == nil {
		a.Bindings = []json.RawMessage{}
	}
	return a, accountPut(q, a)
}

func accountLoginWaiting(b *accountBinding) bool {
	return b != nil && b.Login != nil && b.Login.State == "waiting" &&
		nowMs()-b.Login.StartedAt < contract.AccountLoginWindow.Milliseconds()
}

// A discovered slot can take over an unsigned host. While that login is waiting, a
// late status receipt for a different slot must not remove its prompt.
func replaceAccountBinding(harness string, current accountBinding, incoming accountBindingOut) bool {
	if accountLoginWaiting(&current) {
		return false
	}
	observed := accessSubscriptionHost(current, contract.HasAccountAuthProbe(harness))
	return incoming.Readiness == "ready" || (incoming.Login != nil && observed.Readiness != "ready")
}

// accountCatalogue stores metadata under the native host from the matched inspection command.
func accountCatalogue(q *Request, b *contract.AccountCatalogue, host string, provision bool) (any, error) {
	a, err := accountGet(q, b.AccountId)
	if err != nil {
		return nil, err
	}
	if host == "" || len(b.Bindings) > 100 {
		return nil, fail(400, "Invalid host catalogue")
	}
	existing, err := accountHostCatalogue(q, host, a.Harness)
	if err != nil {
		return nil, err
	}
	out := []catalogueBinding{}
	seen := map[string]int{}
	for _, entry := range existing {
		// An ordinary discovery snapshot can predate the acknowledged preparation.
		// Keep the protected binding's subscription reservation across snapshots.
		if provision || entry.OwnerAccountID != nil {
			seen[deref(entry.Name)] = len(out)
			out = append(out, entry)
		}
	}
	if provision {
		if len(b.Bindings) != 1 || b.Bindings[0].Name != deref(b.Binding) || deref(b.Bindings[0].OwnerAccountId) != a.ID ||
			b.Bindings[0].Environment.HOME == nil || b.Bindings[0].Environment.CODEXHOME == nil {
			return nil, fail(400, "Expected the protected binding prepared for this subscription")
		}
		if err := accountBound(q, a, host, b.Binding); err != nil {
			return nil, err
		}
		if i, found := seen[deref(b.Binding)]; found && deref(out[i].OwnerAccountID) != a.ID {
			return nil, fail(409, "Protected binding name is already configured")
		}
	}
	legacy, _ := contract.TightCleanupBindings(host)
	for _, m := range b.Bindings {
		if a.Harness == "codex" && legacy != "" && m.Name == legacy {
			// An old durable catalogue receipt may arrive after CLEAN committed.
			settled, err := readTightCleanupStep(q, "commit", "")
			if err != nil {
				return nil, err
			}
			if settled.Ready {
				continue
			}
		}
		env := map[string]string{}
		for k, v := range map[string]*string{"HOME": m.Environment.HOME, "CODEX_HOME": m.Environment.CODEXHOME, "CLAUDE_CONFIG_DIR": m.Environment.CLAUDECONFIGDIR, "GEMINI_HOME": m.Environment.GEMINIHOME} {
			if v == nil {
				continue
			}
			if !absoluteAccountPath(*v) {
				return nil, fail(400, "Invalid safe host binding metadata")
			}
			env[k] = *v
		}
		if !contract.AccountBindingName.MatchString(m.Name) || !absoluteAccountPath(m.Executable) {
			return nil, fail(400, "Invalid safe host binding metadata")
		}
		name := m.Name
		entry := catalogueBinding{Name: &name, OwnerAccountID: m.OwnerAccountId, Executable: jsonBytes(m.Executable), Environment: jsonBytes(env), BehaviorApproved: jsonBytes(m.BehaviorApproved)}
		if i, found := seen[name]; found {
			if sameText(out[i].OwnerAccountID, m.OwnerAccountId) {
				out[i] = entry
			}
		} else {
			seen[name] = len(out)
			out = append(out, entry)
		}
	}
	err = q.db().AccountCataloguePut(q.ctx(), db.AccountCataloguePutParams{
		ID:      "catalogue:" + host + ":" + a.Harness,
		HostID:  &host,
		Harness: &a.Harness,
		Payload: jsonBytes(struct {
			ObservedAt int64              `json:"observedAt"`
			Bindings   []catalogueBinding `json:"bindings"`
		}{nowMs(), out}),
	})
	return struct {
		OK bool `json:"ok"`
	}{true}, err
}

// resolvedAccount: the binding resolveAccount chose (dispatch.go reads it as startBinding).
type resolvedAccount struct {
	AccountID           string          `json:"accountId"`
	AccountName         string          `json:"accountName"`
	Binding             *string         `json:"binding"`
	HostID              string          `json:"hostId"`
	ObservedAt          json.RawMessage `json:"observedAt"`
	Holder              string          `json:"holder"`
	Taken               bool            `json:"taken"`
	ProbedModels        bool            `json:"probedModels,omitempty"` // a loan placed through a tier that needs a probed model list
	Loan                string          `json:"loan,omitempty"`         // why this work borrowed the subscription without a take rule
	paused              bool
	verifyQuotaIdentity bool
}

// pausedSubscription: the pause on a subscription, by id or name (or one aliased to a paused root), read without the
// reader's visibility so a scoped reader still gets the resume time. "" when it is not paused.
// Reporting only: it reads, and changes no pause.
func pausedSubscription(q *Request, pin string) string {
	if pin == "" {
		return ""
	}
	out, _ := unscoped(q, func() (string, error) {
		as, err := accountRecs(q)
		if err != nil {
			return "", nil
		}
		links, err := activeQuotaLinksWithTrace(q, nil)
		if err != nil {
			return "", nil
		}
		for _, a := range as {
			if a.ID != pin && a.Name != pin {
				continue
			}
			// The pinned record's own pause wins over its quota root's.
			pausedID := ""
			root := quotaAccountID(a.ID, links.aliases)
			for _, r := range as {
				if r.Intake == "paused" && (r.ID == a.ID || r.ID == root && pausedID == "") {
					pausedID = r.ID
				}
			}
			if pausedID == "" {
				return "", nil
			}
			change, err := q.db().BalanceLatestChange(q.ctx(), db.BalanceLatestChangeParams{Target: "account:" + pausedID, Field: "intake"})
			if err == nil {
				if expiry, _ := jsonAs[balanceExpiry](change.Payload); expiry.Until != nil && *expiry.Until > nowMs() {
					return "Subscription " + a.Name + " is Paused until " + time.UnixMilli(*expiry.Until).UTC().Format("Jan 2, 15:04 UTC"), nil
				}
			}
			return "Subscription " + a.Name + " is Paused", nil
		}
		return "", nil
	})
	return out
}

// mayTakeAccount reports whether the take settings or full-access exception cover this work.
func mayTakeAccount(q *Request, director, project string, takeProjects []string) bool {
	p := q.peopleSnapshot().person(director)
	return project != "" && inList(takeProjects, project) || p != nil && fullAccess(p)
}

// resolveAccount returns the selected subscription's ready binding on this host.
func resolveAccount(q *Request, accountID, harness, host, director string, k *dispatchContext) (*resolvedAccount, error) {
	as, err := accountRecs(q)
	if err != nil {
		return nil, err
	}
	var a *accountRec
	for i, x := range as {
		if x.ID == accountID {
			a = &as[i]
			break
		}
	}
	if a == nil {
		return nil, fail(409, "Selected account has no observed ready binding on this host")
	}
	if a.Harness != harness {
		return nil, fail(409, "Selected account harness mismatch")
	}
	intake := func(account accountRec) string {
		return firstString(k.accountIntakeOverrides[account.ID], account.Intake)
	}
	root := k.quotaAliases[a.ID]
	taken := director != "" && a.Holder != director
	if ok, err := harnessAllowed(q, host, harness); err != nil || !ok {
		if err == nil {
			err = fail(409, fmt.Sprintf("%s is not allowed on host %s", harness, host))
		}
		return nil, err
	}
	b := a.binding(host, nil, false)
	if b == nil || b.AuthFailedAt > 0 || deref(b.Readiness) != "ready" {
		return nil, fail(409, "Selected account has no observed ready binding on this host")
	}
	paused := intake(*a) == "paused" || root != "" && slices.ContainsFunc(as, func(account accountRec) bool {
		return account.ID == root && intake(account) == "paused"
	})
	return &resolvedAccount{AccountID: a.ID, AccountName: a.Name, Binding: b.Binding, HostID: host, ObservedAt: orNull(b.ObservedAt), Holder: a.Holder, Taken: taken, paused: paused}, nil
}
