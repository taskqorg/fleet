// Fleet coordinator: the HTTP API, the SSE stream and the built app over Postgres. Environment: docs/coordinator-build.md.
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/coordinator/db"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/errtrack"
	"fleet/obs"
	"fleet/updatedrain"
)

type Person struct {
	Groups          []contract.PersonGroupSummary `json:"-"`
	GroupProjects   map[string][]string           `json:"-"`
	DirectProjects  []string                      `json:"-"`
	AccessVersion   string                        `json:"-"`
	MachineProjects []string                      `json:"-"` // resolved from the approved managed grant
	ProjectScope    []string                      `json:"-"` // explicit project boundary for a wildcard grant or outside-agent read
	Email           string                        `json:"email"`
	Name            string                        `json:"name"`
	Roles           []string                      `json:"roles"`
	Owner           bool                          `json:"owner"`
	// A Cloudflare Access service token's common_name (the guard's X-Fleet-Person for it); empty for people.
	AccessCommonName string `json:"accessCommonName,omitempty"`
	Grants           []struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	} `json:"grants"`
}

type App struct {
	store          *Store
	people         atomic.Pointer[peopleSnapshot]
	machinePeople  atomic.Pointer[peopleSnapshot]
	peopleFile     string
	browserSecret  string
	agentHubOrigin string
	agentHub       *agentHubState
	siteRuns       sync.Map // a run's site_call by its journaled key: a resent call joins the first (run_site_call.go)
	hostID         string
	stream         *Broadcast

	peopleCloudflare            *peopleCloudflare
	peopleCloudflareConfigError error

	runtimeOnce         sync.Once
	dispatchLoopStarted atomic.Bool
	dispatchMu          sync.Mutex
	dispatchCh          chan struct{}
	dispatchDoneCh      chan struct{}
	dispatchReqGen      uint64
	balanceEpoch        atomic.Uint64
	balancePending      atomic.Int64
	dispatchDoneGen     uint64
	subscriptionStalls  atomic.Pointer[dispatchStalls]
	admission           atomic.Pointer[admissionNumbers] // the capacity numbers of the last placement; nil before the first
	defectProducer      *PlacementDefectProducer
	lostCh              chan struct{}
	artifactWaitsCh     chan struct{}
	botWakeCh           chan struct{}
	routeTestCh         chan struct{}
	taskStallWake       chan struct{}
	triggerCoverage     atomic.Pointer[triggerPassCoverage]
	readinessPassAt     atomic.Int64 // unix ms of the last committed readiness pass; 0: none since the start

	hostPollListener *hostPollListener
	sitePasses       sitePasses

	fenceTaskPublishing func(context.Context, string) error

	// Each cursor belongs to its single-flight pass.
	reservationScanMu          sync.Mutex
	reservationScanAt          time.Time
	reservationScanID          string
	reservationScanEndAt       time.Time
	reservationScanEndID       string
	staleDecisionCursor        passCursor
	staleDeliveryProblemCursor passCursor
	acceptedReviewCursor       passCursor
	archiveCursor              passCursor
	lostCursor                 passCursor
	stalledTurnCursor          passCursor
	strandedCommandCursor      passCursor
	tokenCleanupCursor         passCursor
	usageReconcileCursor       passCursor

	envCacheGen      atomic.Uint64
	envMu            sync.RWMutex
	envCacheData     map[string][]string
	envCacheOK       bool
	readinessTargets map[string][]contract.HostReadinessTarget

	pollMu     sync.Mutex
	hostWake   map[string]*hostWakeEntry
	heartbeats map[string]*hostHeartbeat
	loginCodes map[loginBindingKey]*loginCodeSlot // guarded by pollMu

	ingestQueue    transactionQueue         // one gateway import at a time
	connSpool      map[string]spoolPosition // accessed only while holding ingestQueue; nil until loaded (connSpoolLoad)
	connSpoolSaved time.Time                // when connSpool was last saved; same guard
	importOldest   atomic.Int64             // unix ms when the gateway wrote the call that the import works on or failed at; 0: none

	stopOnce    sync.Once
	stopCh      chan struct{}
	updateDrain updatedrain.Gate
}

func (a *App) ensureRuntime() {
	a.runtimeOnce.Do(func() {
		if a.store != nil && a.store.app == nil {
			a.store.app = a
		}
		a.dispatchCh = make(chan struct{}, 1)
		a.dispatchDoneCh = make(chan struct{})
		a.lostCh = make(chan struct{}, 1)
		a.artifactWaitsCh = make(chan struct{}, 1)
		a.botWakeCh = make(chan struct{}, 1)
		a.routeTestCh = make(chan struct{}, 1)
		a.taskStallWake = make(chan struct{}, 1)
		a.hostWake = map[string]*hostWakeEntry{}
		a.heartbeats = map[string]*hostHeartbeat{}
		a.stopCh = make(chan struct{})
	})
}

func (a *App) stoppedCh() <-chan struct{} {
	a.ensureRuntime()
	return a.stopCh
}

func (a *App) closeLongPolls() {
	a.ensureRuntime()
	a.stopOnce.Do(func() { close(a.stopCh) })
}

type shutdownTimeouts struct {
	http       time.Duration
	background time.Duration
	store      time.Duration
}

// The three add up to under fleet.service's TimeoutStopSec (30 s): requests in flight (an agent's tool call, a host's
// poll) get 20 s to finish across a release, so a restart drops none that answers within that.
var defaultShutdownTimeouts = shutdownTimeouts{
	http:       20 * time.Second,
	background: 5 * time.Second,
	store:      3 * time.Second,
}

func (a *App) shutdown(srv *http.Server, bgCancel context.CancelFunc, bg *bgTracker, reqCancel context.CancelFunc, timeouts shutdownTimeouts) {
	a.closeLongPolls()
	if a.stream != nil {
		a.stream.close()
	}
	if bgCancel != nil {
		bgCancel()
	}
	if srv != nil {
		c, cancel := context.WithTimeout(context.Background(), timeouts.http)
		if err := srv.Shutdown(c); err != nil {
			log.Printf("http shutdown: %v", err)
			if reqCancel != nil {
				reqCancel()
			}
			_ = srv.Close()
		}
		cancel()
	}
	if reqCancel != nil {
		reqCancel()
	}
	if bg != nil && !waitBackground(bg, timeouts.background) {
		log.Printf("shutdown: timed out waiting for background workers")
	}
	stopTelemetry() // the queued spans get their last flush
	if a.store != nil && !closeStoreWithTimeout(a.store, timeouts.store) {
		log.Printf("shutdown: timed out closing store")
	}
}

func waitBackground(bg *bgTracker, timeout time.Duration) bool {
	bg.close()
	done := make(chan struct{})
	go func() {
		bg.wait()
		close(done)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

func closeStoreWithTimeout(s *Store, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		s.Close()
		close(done)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

func main() {
	obs.Main("coordinator", version)
	// The migration ids this build carries: fleet-update dumps the database before a release only when one of them is
	// not applied yet (docs/designs/fleet-self-update.md, step 8).
	if len(os.Args) == 2 && os.Args[1] == "migrations" {
		ids, err := migrationIDs(os.Getenv("FLEET_MIGRATION_BACKUP"), os.Getenv("FLEET_APPLIED_MIGRATIONS"),
			os.Getenv("FLEET_BACKUP_PINNED_INDEX_TYPED") == "1")
		if err != nil {
			log.Fatal("migrations: ", err)
		}
		fmt.Println(ids)
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "selftest" {
		if err := selftest(); err != nil {
			log.Fatal("selftest: ", err)
		}
		fmt.Printf("fleet-coordinator %s: selftest ok\n", version)
		return
	}
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stopSignals()
	need := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			log.Fatalf("%s required", k)
		}
		return v
	}
	peopleFile, database := need("FLEET_PEOPLE_FILE"), need("FLEET_DATABASE_URL")
	migration := os.Getenv("FLEET_MIGRATION_DATABASE_URL")
	if migration == "" {
		migration = database
	}
	if err := migrate(sigCtx, migration); err != nil {
		log.Fatal(err)
	}
	store, err := openStore(sigCtx, database)
	if err != nil {
		log.Fatal(err)
	}
	var storeClosed atomic.Bool
	defer func() {
		if !storeClosed.Load() {
			store.Close()
		}
	}()
	a := &App{store: store, browserSecret: os.Getenv("FLEET_BROWSER_SECRET"), agentHubOrigin: strings.TrimRight(os.Getenv("FLEET_AGENT_HUB_ORIGIN"), "/"), agentHub: newAgentHubState(), hostID: os.Getenv("FLEET_HOST_ID")}
	a.peopleCloudflare, a.peopleCloudflareConfigError = cloudflarePeopleFromEnv()
	a.ensureRuntime()
	if a.hostID == "" {
		a.hostID = "owner-mac"
	}
	if err := a.loadPeople(sigCtx, peopleFile); err != nil {
		log.Fatal(err)
	}
	if err := a.restorePlacementDefects(sigCtx); err != nil {
		log.Fatal("restore placement defects: ", err)
	}
	bgCtx, bgCancel := context.WithCancel(sigCtx)
	defer bgCancel()
	var bg bgTracker
	bgCtx = withBackgroundTracker(bgCtx, &bg)
	restoreCoalesced := setCoalescedScope(bgCtx, &bg)
	defer restoreCoalesced()

	reqCtx, reqCancel := context.WithCancel(context.Background())
	defer reqCancel()

	a.stream = listen(bgCtx, database, store)
	a.stream.setOnWake(a.wakeBots)
	startTelemetry(bgCtx, a)
	port := os.Getenv("PORT")
	if port == "" {
		port = "8787"
	}
	srv := &http.Server{
		Addr:              "127.0.0.1:" + port,
		Handler:           obs.Handler(observeBrowserRequestArrival(a.trackUpdateRequests(a.routes())), spanName),
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-sigCtx.Done()
		stopSignals()
		storeClosed.Store(true)
		a.shutdown(srv, bgCancel, &bg, reqCancel, defaultShutdownTimeouts)
	}()
	ln, err := activatedListener(srv.Addr)
	if err != nil {
		log.Fatal(err)
	}
	if version != "dev" && runtime.GOOS != "windows" {
		if err := updatedrain.Listen(reqCtx, "coordinator", &a.updateDrain, a.updateIdle, nil); err != nil {
			log.Printf("coordinator: update drain listener: %v", err)
		}
	}
	a.hostPollListener = &hostPollListener{Listener: ln}
	startAll(bgCtx, a)
	startDeliverySiteObservations(bgCtx, a.recordDeliverySite)
	if err := srv.Serve(a.hostPollListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-drained // Serve returns when Shutdown starts; in-flight requests and background workers finish first
}

// loadPeople loads people.json at start (docs/designs/fleet-people-access.md); refreshPeople (browser_checks.go) re-reads it
// when it changes.
func (a *App) loadPeople(ctx context.Context, file string) error {
	a.peopleFile = file
	if err := a.refreshPeople(ctx); err != nil {
		return err
	}
	return a.loadMachinePeople(ctx)
}

var personEmail = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)

// personRow: one people.json entry checked as strictly as the old parsePeople: an e-mail (a bare name for a
// service-token person with accessCommonName), roles a non-empty list of
// operator/architect, owner true or false, grants a list of {kind, id} strings, no other keys. A stored {lab, personal}
// grant of the removed personal Lab still loads and grants nothing.
func personRow(raw json.RawMessage) (*Person, error) {
	var p Person
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, errors.New("a person is not {email, name, roles, owner, grants, accessCommonName}: " + err.Error())
	}
	if !personEmail.MatchString(p.Email) && (p.AccessCommonName == "" || p.Email == "" || strings.ContainsAny(p.Email, "@ \t\n")) {
		return nil, errors.New("each person needs an e-mail (a service-token person: a name such as site-agents)")
	}
	if len(p.Roles) == 0 {
		return nil, errors.New("roles of " + p.Email + " must be operator and/or architect, or viewer alone")
	}
	for _, r := range p.Roles {
		if r != "operator" && r != "architect" && (r != "viewer" || len(p.Roles) > 1) {
			return nil, errors.New("roles of " + p.Email + " must be operator and/or architect, or viewer alone")
		}
	}
	if slices.Contains(p.Roles, "viewer") && (p.Owner || viewerGrantsWider(&p)) {
		return nil, errors.New("a viewer (" + p.Email + ") has project grants only and is not the owner")
	}
	for _, g := range p.Grants {
		if !((g.Kind == "project" && g.ID != "" && !strings.ContainsAny(g.ID, ",\r\n\t ")) ||
			(g.Kind == "lab" && g.ID == "personal") || g.Kind == "*") {
			return nil, errors.New("grants of " + p.Email + " must be [{kind, id}]")
		}
	}
	return &p, nil
}

// setPeople parses and checks a people list, mirrors it into person and person_grant, then makes it current. Strict
// (people_set) refuses any malformed entry; otherwise (the file) a malformed entry is left out and named in skipped, so
// one bad row never locks out everyone else (site-agents included).
func (a *App) setPeople(ctx context.Context, raw []byte, strict bool, change func(*Request) error) (skipped []string, err error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, errors.New("people.json must be a list")
	}
	var list []*Person
	for i, r := range rows {
		p, err := personRow(r)
		if err != nil {
			err = fmt.Errorf("entry %d: %w", i+1, err)
		}
		if err != nil && strict {
			return nil, err
		}
		if err != nil {
			skipped = append(skipped, err.Error())
			continue
		}
		list = append(list, p)
	}
	people := map[string]*Person{}
	owners := 0
	for _, p := range list {
		p.Email = strings.ToLower(p.Email)
		if people[p.Email] != nil {
			return nil, errors.New("person " + p.Email + " is listed twice")
		}
		if p.Name == "" {
			p.Name = p.Email
		}
		if p.Owner {
			owners++
		}
		people[p.Email] = p
	}
	// A common name is a second key in the same X-Fleet-Person namespace: unique, never an e-mail key.
	names := map[string]bool{}
	for _, p := range list {
		cn := strings.ToLower(p.AccessCommonName)
		if cn != "" && (names[cn] || people[cn] != nil || strings.Contains(cn, "@")) {
			return nil, errors.New("accessCommonName " + p.Email + " is not unique or collides with an e-mail")
		}
		names[cn] = true
	}
	if owners != 1 {
		return nil, errors.New("exactly one person must have owner: true" + strings.Join(append([]string{""}, skipped...), "; left out: "))
	}
	err = a.store.Write(ctx, nil, []string{GLOBAL}, func(req *Request) error {
		emails := []string{}
		for _, p := range list {
			emails = append(emails, p.Email)
		}
		q := req.db()
		managed, err := q.ServiceGrantManagedNames(ctx)
		if err != nil {
			return err
		}
		for _, name := range managed {
			if people[name] != nil {
				return fmt.Errorf("person %s conflicts with a managed machine grant", name)
			}
		}
		emails = append(emails, managed...)
		for _, revoke := range []func(context.Context, []string) error{q.PeopleRevokeInitialMembers, q.PeopleRevokeSessionDirectors,
			q.PeopleRevokeExecutionDirectors, q.PeopleRevokeRunTokens, q.PeopleRevokeAgentConnections, q.PeopleRevokeOAuthTokens, q.PeopleMarkRemovedRequesters} {
			if err := revoke(ctx, emails); err != nil {
				return err
			}
		}
		pruned, err := q.PersonGroupPrunedMembers(ctx, emails)
		if err != nil {
			return err
		}
		for _, row := range pruned {
			if err := audit(req, "person-group:"+row.GroupID, "member:"+row.Email, true, false, auditExtra{}); err != nil {
				return err
			}
		}
		if err := q.PeoplePruneRemoved(ctx, emails); err != nil {
			return err
		}
		// Upsert non-owners before the owner so transferring owner: true between existing people never violates person_one_owner.
		for _, isOwner := range []bool{false, true} {
			for _, p := range list {
				if p.Owner != isOwner {
					continue
				}
				if err := q.PersonUpsert(ctx, db.PersonUpsertParams{Email: p.Email, Name: p.Name, Roles: p.Roles, Owner: p.Owner}); err != nil {
					return err
				}
			}
		}
		if err := q.PersonGrantsClear(ctx, managed); err != nil {
			return err
		}
		for _, p := range list {
			for _, g := range p.Grants {
				if err := q.PersonGrantInsert(ctx, db.PersonGrantInsertParams{Email: p.Email, ObjectKind: g.Kind, ObjectID: g.ID}); err != nil {
					return err
				}
			}
		}
		if change != nil {
			if err := change(req); err != nil {
				return err
			}
		}
		return q.PeopleChanged(ctx)
	})
	if err == nil {
		a.invalidateEnvCache()
		a.wakeDispatch()
		a.publishPeople(people)
		schedulePublish(ctx, "people-sync")
	}
	return skipped, err
}

// scopeOf: the owner works in '*' (nil); anyone else in the projects of their grants, plus null-project rows for architects.
func scopeOf(p *Person) *Scope {
	if p == nil || fullAccess(p) {
		return nil
	}
	if p.ProjectScope != nil {
		return &Scope{ProjectIDs: strings.Join(p.ProjectScope, ","), Person: p.Email}
	}
	if hasAllProjects(p) && (hasRole(p, "architect") || isViewer(p)) {
		return &Scope{ProjectIDs: "*", Person: p.Email}
	}
	ids := []string{}
	for _, g := range p.Grants {
		if g.Kind == "project" && g.ID != "*" {
			ids = append(ids, g.ID)
		}
	}
	prefix := ""
	for _, r := range p.Roles {
		if r == "architect" {
			prefix = ","
		}
	}
	return &Scope{ProjectIDs: prefix + strings.Join(ids, ","), Person: p.Email}
}

func secretHash(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

// authHost: the host a host request's secret names (hostFromSecret): the fields of its record the handlers read.
type authHost struct {
	HostID        string `json:"hostId"`
	Holder        string `json:"holder"`
	Registration  string
	TelemetryOnly bool
	AutoUpdate    string `json:"autoUpdate"` // on, off or a hold until an RFC 3339 time (validAutoUpdate)
}

// errorBody: the JSON body of an error answer; an HTTPError's Extra fields join it (writeError).
type errorBody struct {
	StatusCode int    `json:"statusCode"`
	Error      string `json:"error"`
	Message    string `json:"message"`
}

// Request: the credential check's outcome and the route's transaction.
type Request struct {
	telegramQuestionAnswer bool // set only after verifying the linked Telegram person
	keepTools              bool // a background access check that must not add its check tool to the connection
	// limitBudget: the deadline hand-offs this pass may still make (nil: no cap).
	limitBudget      *int
	app              *App
	r                *http.Request
	person           *Person
	peopleView       *peopleSnapshot
	host             *authHost
	agent            string    // execution:<id> when a host agent calls on behalf of its director
	entrySlot        string    // the day (YYYY-MM-DD) a daily Schedule entry serves with this call; empty otherwise
	toolKey          string    // the host agent call's journaled identity: a resent call carries the same one
	agentRunProject  string    // set only after proving the project execution and its conversation match
	agentRunTask     string    // the task of that proven execution, set with agentRunProject
	checkProject     string    // a delivery check run reads this project only
	checkWorkReport  bool      // the installed check was admitted with the named work-report read
	seriesProjects   []string  // optional agent boundary for analytics Focus reads
	taskWakeEvidence *kitClaim // external evidence for the current task wake
	oomRetry         *oomRetry // placement constraint for one automatically recovered OOM run
	avoidHost        string    // task_retry: the host the next run skips (a start-request property, never stored on the task)
	personDecision   bool      // the message sent now carries a person's own decision (sendsPersonDecision)
	decided          bool      // Fleet carries out what somebody else decided, a machine login or an outside agent too (fleetFor)
	borrowedPerson   bool      // person is a name Fleet acts in, not the one who asks (borrowsPerson)
	asker            string    // the actor whose act Fleet carries out here, when it is not the caller (asks)
	hubFleet         *hubFleetCall
	hubProject       string                   // outside agent hub single-project RLS boundary (refreshRequestAccess)
	hubReader        *Person                  // the person of an outside agent's read before that boundary narrows them (refreshRequestAccess)
	hubRows          bool                     // an outside agent's read of the project's rows only (refreshRequestAccess)
	hubFleetOwn      bool                     // an outside agent's call for Fleet's own Problems, for a person with full access only (refreshRequestAccess)
	bots             map[string]botFull       // the bots a list read has read already (readBotFull); nil: no reuse
	sessions         map[string]*watchSession // the conversations a list read has read already (watchSessionOf); nil: no reuse
	hubSpanProjects  []string                 // an outside agent's span reads: the projects the hub allows it (spanFilter)
	botHome          string                   // a general bot's write: the one project whose rows it reaches (requestDatabaseScope)
	botReads         bool                     // a general bot's read, or one past the focus (readsPastFocus): any project of its director, whatever project the run is in
	// wakeTerminal: the board checks of queued messages (id -> terminal), read before the promoting transaction took
	// its locks (dispatch.promote); nil checks inside the transaction (boardWakeTerminal).
	wakeTerminal map[string]bool
	caller       *appCaller // a project app on /api/apps (apps.go): person is its approver narrowed to the app's project
	// unknownEmail: the email Access signed in for a person Fleet does not know, set only for boot (bootUnknownAllowed).
	unknownEmail string
	body         json.RawMessage
	bodyReadAt   time.Time             // a host span batch: its body is here (timeSpanBody)
	accessSplit  bool                  // live gateway confirmation sampled before the Access read transaction
	taskYoutrack *taskYoutrackLink     // verified before the task_create write transaction
	waitingBatch *waitingRecoveryBatch // set-based read snapshot for problems_list.waiting
	reviewLive   *reviewLiveHead       // provider observation of an unreceipted review head, taken before the lock (forge_review.go)
	reviewQuota  *reviewQuotaSnapshot  // quota links and readings loaded before session_start takes GLOBAL (reviewer_placement.go)
	tx           pgx.Tx
	streams      map[string]streamResult // read-only memo of streamText, set by thread_blocks only
	accessTx     pgx.Tx                  // tx on which refreshRequestAccess already ran
	stallsRead   *workStallsRead

	workReportRead *workReportCheckRead // metadata staged by the report before the host read transaction ends

	representedAcceptance *representedAcceptanceRead // verified before task_accept takes its write lock

	questionPublication    *questionPublicationRead // Scoped to one read-only eligibility calculation.
	questionListTiming     *questionListTiming      // Owned by a traced questions_list request.
	ownerStallRetryPreview bool                     // Generic work-stall card eligibility projection.

	// later: a trigger pass's bot wakes over several subjects, sent each in its own transaction after the pass, and the
	// trigger's state, committed after them (triggerPass); nil elsewhere, where they go in the caller's transaction.
	later *laterPass

	// Delivery supersession observations are local to the write being admitted.
	deliveryPublications map[db.DeliveryTaskNewerChangeParams]deliveryPublication
	forgeStops           map[forgeChange][]forgeStopEvent // who stopped a change on the forge, read before this write (human_stop.go)
	forgeReads           map[forgeChange]forgeChangeRead  // changes read on the forge before this write (confirmNoOpenChange)
}

func (q *Request) baseCtx() context.Context {
	if q != nil && q.r != nil {
		return q.r.Context()
	}
	return context.Background()
}

// ctx returns the request context, carrying q.tx via withTx whenever a transaction is active so helpers using
// conn/txCtx stay on the same connection instead of taking a second pool connection.
func (q *Request) ctx() context.Context {
	if q != nil && q.tx != nil {
		return withTx(q)
	}
	return q.baseCtx()
}

type handler func(*Request) (any, error)

// errorAnswer: the status and message an error answers with (writeError, and the host poll's failure record).
func errorAnswer(err error) (code int, msg string, he *HTTPError) {
	if errors.As(err, &he) {
		return he.Code, err.Error(), he
	}
	if pgCode(err) == "42501" { // a write outside the person's scope (row-level security): 403, not 500
		return 403, "Not in your scope", nil
	}
	return 500, err.Error(), nil
}

func httpErrorRefused(code int, he *HTTPError) bool {
	return code == http.StatusForbidden || he != nil && he.Refused
}

func writeError(w http.ResponseWriter, err error) {
	code, msg, he := errorAnswer(err)
	cause := err
	if he != nil && he.decisionCause != nil {
		cause = he.decisionCause
	}
	obs.MarkDecision(w, obs.HTTPDecision(code, cause))
	if httpErrorRefused(code, he) {
		obs.MarkRefused(w) // a missing role or grant, a removed host: a decision, not an error (fleet-telemetry.md §1)
	} else if he == nil {
		log.Printf("error: %v", err)
	}
	if code == 500 {
		errtrack.Capture(err, map[string]string{"status": "500"}) // an unexpected server error (fleet-error-tracking.md)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	body := jsonBytes(errorBody{StatusCode: code, Error: http.StatusText(code), Message: msg})
	if he != nil && he.Extra != nil {
		// Extra is a struct: its fields join the body's object, over a field of the same name.
		var fields, extra rawObject
		if json.Unmarshal(body, &fields) == nil && json.Unmarshal(jsonBytes(he.Extra), &extra) == nil {
			maps.Copy(fields, extra)
			body = jsonBytes(fields)
		}
	}
	w.Write(append(body, '\n'))
}

// readBody keeps the JSON body and applies the host preHandler: a body hostId of another host is 403, a missing one is the
// host the secret names.
func (a *App) readBody(q *Request) error {
	if q.r.Method == "GET" || q.r.Body == nil {
		return nil
	}
	var body io.Reader = http.MaxBytesReader(nil, q.r.Body, 1<<20)
	if span := storeReportServerSpan(q); span != nil && q.host != nil {
		start := time.Now()
		t := &timedReader{r: body}
		body = t
		span.Set("fleet.sender_host", q.host.HostID)
		defer func() {
			parse := time.Since(start) - t.wait
			span.Set("fleet.store_report.body_read_us", strconv.FormatInt(t.wait.Microseconds(), 10))
			span.Set("fleet.store_report.body_parse_us", strconv.FormatInt(parse.Microseconds(), 10))
		}()
	}
	if q.host != nil && q.r.URL.Path == contract.RouteSpans.Path {
		var done func()
		body, done = timeSpanBody(q, body)
		defer done() // a refused or stalled upload says its time too
		if q.r.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(body)
			if err != nil {
				return &HTTPError{Code: 504, Msg: "Body not received", decisionCause: err} // the header stalled or is cut: the host sends the batch again
			}
			body = http.MaxBytesReader(nil, zr, 1<<20) // the same cap on what it unpacks to
		}
	}
	dec := json.NewDecoder(body)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		if err.Error() == "EOF" {
			return nil
		}
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			// Not "Invalid JSON": a valid body over the cap is a size the sender can fix (executor outbox_size.go).
			return fail(413, "Body over 1 MiB")
		}
		var syntax *json.SyntaxError
		if !errors.As(err, &syntax) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return &HTTPError{Code: 504, Msg: "Body not received", decisionCause: err} // the upload stalled: the JSON may be good. 503 would stop all lanes of a host
		}
		return fail(400, "Invalid JSON body")
	}
	if t := strings.TrimSpace(string(raw)); t != "null" && !strings.HasPrefix(t, "{") { // every route takes an object
		return fail(400, "Invalid body")
	}
	q.body = raw
	if q.host == nil {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil
	}
	id := q.host.HostID
	if h, ok := obj["hostId"]; ok {
		var s string
		if json.Unmarshal(h, &s) != nil || s != id {
			return fail(403, "Host rejected")
		}
	}
	obj["hostId"], _ = json.Marshal(id)
	q.body, _ = json.Marshal(obj)
	return nil
}

// authorize is the onRequest credential check (SL1, SL2): a host request is the host its own secret names and carries no
// person; a browser request carries exactly `Bearer <browser secret>` and a known person.
func (a *App) authorize(q *Request) error {
	h := q.r.Header
	supplied := strings.TrimPrefix(h.Get("Authorization"), "Bearer ")
	_, named := h["X-Fleet-Person"]
	rosterDone := timeStoreReportStage(q, "roster")
	err := a.refreshPeople(q.ctx())
	rosterDone()
	if err != nil {
		return err
	}
	if strings.HasPrefix(q.r.URL.Path, "/api/hosts/") {
		host, err := a.hostFromSecret(q.ctx(), supplied)
		if err != nil {
			return err
		}
		if host == nil {
			if removed, err := a.removedHostSecret(q.ctx(), supplied); err != nil {
				return err
			} else if removed {
				return &HTTPError{Code: 410, Msg: "host-removed", Refused: true} // the executor stops polling and exits 0
			}
			return fail(401, "Unauthorized")
		}
		if named {
			return fail(403, "Host requests carry no person")
		}
		if host.TelemetryOnly && q.r.URL.Path != contract.RouteSpans.Path {
			return fail(403, "Host credential permits telemetry only")
		}
		q.host = host
		if deletedHostRoutes[q.r.URL.Path] {
			q.r = q.r.WithContext(context.WithValue(q.ctx(), showDeletedKey{}, true))
		}
		return nil
	}
	if a.browserSecret == "" || subtle.ConstantTimeCompare([]byte(supplied), []byte(a.browserSecret)) != 1 {
		return fail(401, "Unauthorized")
	}
	if strings.HasPrefix(q.r.URL.Path, "/api/apps/") {
		return a.authorizeApp(q, h.Get("X-Fleet-Person"), h.Get("X-Fleet-App-Key"))
	}
	email := h.Get("X-Fleet-Person")
	if email == "" {
		return fail(401, "Person required")
	}
	var p *Person
	normalized := strings.ToLower(email)
	if serviceGrantClientID.MatchString(normalized) {
		var name string
		err := a.store.Read(q.ctx(), nil, func(r *Request) error {
			var err error
			name, err = r.db().ServiceGrantManagedClient(r.ctx(), &normalized)
			return err
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if name != "" {
			p = &Person{Email: name}
		}
	}
	if p == nil {
		p = q.peopleSnapshot().person(normalized)
		for _, c := range q.peopleSnapshot().list() { // ponytail: linear scan of the file roster for legacy common names
			if p == nil && c.AccessCommonName != "" && strings.EqualFold(c.AccessCommonName, email) {
				p = c
				break
			}
		}
	}
	if p == nil {
		if bootUnknownAllowed(q.r.URL.Path) {
			q.unknownEmail = strings.ToLower(email)
			return checkOrigin(q)
		}
		return fail(403, "Unknown person")
	}
	// The credential of the removed design verifier admits nothing while its roster entry still exists.
	if p.Email == "fleet-design-verifier" {
		return fail(403, "This machine identity is retired")
	}
	q.person, err = a.resolveAccess(q.ctx(), p.Email)
	if err != nil {
		return err
	}
	if p.AccessCommonName != "" && strings.EqualFold(p.AccessCommonName, email) {
		setHTTPSpanAttr(q.ctx(), "fleet.site_pass", a.sitePasses.known(h.Get("Cf-Access-Jwt-Assertion")))
	}
	if q.person.MachineProjects != nil {
		if !strings.EqualFold(q.person.AccessCommonName, email) {
			return fail(403, "The machine must authenticate with its Fleet service credential")
		}
		operation := q.r.Method == http.MethodPost && strings.HasPrefix(q.r.URL.Path, "/api/ops/")
		result := (q.r.Method == http.MethodGet || q.r.Method == http.MethodHead) &&
			strings.HasPrefix(q.r.URL.Path, "/api/results/") && q.r.PathValue("id") != ""
		if !operation && !result {
			return fail(403, "This machine uses Fleet task, conversation and result operations")
		}
	} else if isViewer(q.person) && !viewerMay(q.r) {
		return fail(403, "A viewer may only read")
	}
	return checkOrigin(q)
}

// viewerGrantsWider: the person has a grant a viewer may not hold (anything but a project).
func viewerGrantsWider(p *Person) bool {
	for _, g := range p.Grants {
		if g.Kind != "project" {
			return true
		}
	}
	return false
}

// viewerMay: the requests a viewer (the Live wall screen) may make: GET requests (pages, the change stream, downloads)
// and the read operations (contract read: true). Every write, long-running or not, is refused before it runs.
func viewerMay(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	name, ok := strings.CutPrefix(r.URL.Path, "/api/ops/")
	return ok && r.Method == http.MethodPost && (contract.Operations[name].Read || name == projectReadinessTool)
}

// removedHostSecret: the secret belongs to a removed host.
func (a *App) removedHostSecret(ctx context.Context, secret string) (bool, error) {
	if secret == "" {
		return false, nil
	}
	h := secretHash(secret)
	n, err := db.New(a.store.readPool).HostRemovedSecretCount(ctx, &h)
	return n > 0, err
}

// hostFromSecret: the host credentials whose secretHash matches, if its holder is still a person.
func (a *App) hostFromSecret(ctx context.Context, secret string) (*authHost, error) {
	if secret == "" {
		return nil, nil
	}
	s := a.store
	key := secretHash(secret)
	s.authMu.Lock()
	generation := s.authGeneration
	var cached *authHost
	if s.authWrites == 0 {
		if h, ok := s.authHosts[key]; ok {
			cached = &h
		}
	}
	s.authMu.Unlock()
	if cached == nil {
		row, err := db.New(s.readPool).HostBySecret(ctx, &key)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var payload struct {
			AutoUpdate   json.RawMessage `json:"autoUpdate"`
			Roles        []string        `json:"roles"`
			Registration string          `json:"registration"`
		}
		_ = json.Unmarshal(row.Payload, &payload)
		var autoUpdate string
		_ = json.Unmarshal(payload.AutoUpdate, &autoUpdate)
		h := authHost{HostID: row.HostID, Holder: deref(row.Holder), Registration: payload.Registration,
			AutoUpdate: autoUpdate, TelemetryOnly: telemetryOnlyHost(payload.Roles)}
		s.authMu.Lock()
		if s.authWrites == 0 && s.authGeneration == generation {
			if len(s.authHosts) >= 1024 {
				s.authHosts = nil
			}
			if s.authHosts == nil {
				s.authHosts = map[string]authHost{}
			}
			s.authHosts[key] = h
		}
		s.authMu.Unlock()
		cached = &h
	}
	if a.peopleSnapshot().person(cached.Holder) == nil {
		return nil, nil
	}
	return cached, nil
}

func pgCode(err error) string {
	var pe interface{ SQLState() string }
	if errors.As(err, &pe) {
		return pe.SQLState()
	}
	return ""
}

var _ = fmt.Sprint

// hostPollListener starts the silence clock when Serve first enters Accept.
// A systemd socket can already be listening while startup work is still running.
type hostPollListener struct {
	net.Listener
	acceptingSince atomic.Pointer[time.Time]
}

func (l *hostPollListener) Accept() (net.Conn, error) {
	if l.acceptingSince.Load() == nil {
		started := time.Now()
		l.acceptingSince.CompareAndSwap(nil, &started)
	}
	return l.Listener.Accept()
}

// activatedListener takes the systemd socket (fleet.socket, held open across restarts so a release is no refused
// connection) or binds addr for tests and manual runs.
func activatedListener(addr string) (net.Listener, error) {
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) && os.Getenv("LISTEN_FDS") == "1" {
		ln, err := net.FileListener(os.NewFile(3, "systemd-socket"))
		if err != nil {
			return nil, err
		}
		if tcp, ok := ln.Addr().(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
			ln.Close()
			return nil, fmt.Errorf("the coordinator binds only to loopback, not %s", ln.Addr())
		}
		log.Printf("serving on activated socket %s", ln.Addr())
		return ln, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		// PORT=0 binds a free port; tests read it from this line (tests/harness.ts).
		log.Printf("serving on %s", ln.Addr())
	}
	return ln, err
}

// hostOf: the authenticated host's id.
func hostOf(q *Request) string { return q.host.HostID }
