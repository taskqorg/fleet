package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

// Requirement: one broken run or command is refused or retried alone. Risk: it fails the whole dispatch pass or every
// poll of its host, and the queue stops. The dispatch half raises a database invariant after the placement writes, so
// only the broken run may roll back; a healthy run of another host still gets its start in the same pass.
func TestOneBadItemStopsNothingElse(t *testing.T) {
	for _, c := range []struct {
		name    string
		err     error
		reason  string
		outcome pollCommandOutcome
	}{
		{"refused", fail(403, "No longer granted"), "refused: No longer granted", pollStopsCommand},
		{"its row is gone", fail(404, "Not found"), "handoff failed: Not found", pollStopsCommand},
		{"conflict", fail(409, "Plan changed"), "", pollRetriesCommand},
		{"coordinator error", fail(500, "Not found"), "", pollRetriesCommand},
		{"database rule", &pgconn.PgError{Code: "23503"}, "", pollRetriesCommand},
		{"broken statement", &pgconn.PgError{Code: "42703"}, "", pollRetriesCommand},
		{"serialization failure", &pgconn.PgError{Code: "40001"}, "", pollFails}, // the poll itself is repeated
		{"the host hung up", fmt.Errorf("wrapped: %w", context.Canceled), "", pollFails},
	} {
		if reason, outcome := pollCommandRefusal(c.err); reason != c.reason || outcome != c.outcome {
			t.Errorf("poll command, %s: %q %v, want %q %v", c.name, reason, outcome, c.reason, c.outcome)
		}
	}

	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_DEFAULT_ACCOUNT_BINDING", "")
	secrets := map[string]string{}
	for _, host := range []string{"poison-host", "healthy-host"} {
		secrets[host] = e.registerHost(t, host)
		headers := map[string]string{"Authorization": "Bearer " + secrets[host]}
		code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: host, Platform: contract.PlatformLinux, Load: &contract.HostLoad{MemTotal: ptr(30e9), MemFree: ptr(15e9)},
			Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		}, headers)
		if code != 200 {
			t.Fatalf("poll %s: %d %v", host, code, reply)
		}
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
			VALUES ($1,$1,'codex',$2,'all',$3)`, "account-"+host, testOwnerEmail,
			jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": host + "-login", "readiness": "ready"}}}))
	}
	queue := func(host string) string {
		t.Helper()
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"hostId": host, "profileId": "codex-researcher",
			"requestId": host, "text": "Run the invented dispatch fixture."}, e.ownerHeaders(), &session)
		id, _ := jsonText(session.ExecutionId)
		if id == "" {
			t.Fatal("no execution returned")
		}
		return id
	}
	lifecycleSQL(t, e, `INSERT INTO api_connection(id,name,provider,holder,payload) VALUES ('connection:tavily','tavily','tavily',$1,$2)`,
		testOwnerEmail, jsonBytes(doc{"access": doc{"projects": []string{"*"}}, "intake": "all", "tools": []string{"web_search"}}))
	poison := queue("poison-host")
	healthy := queue("healthy-host")
	lifecycleSQL(t, e, `CREATE FUNCTION reject_test_dispatch() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.host_id='poison-host' THEN RAISE EXCEPTION 'invented dispatch invariant'; END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER reject_test_dispatch BEFORE INSERT ON command
		FOR EACH ROW EXECUTE FUNCTION reject_test_dispatch()`)

	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatalf("dispatch pass: %v", err)
	}
	const reason = "ERROR: invented dispatch invariant (SQLSTATE P0001)"
	var state, failure string
	var assigned bool
	var commands int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, problem, host_id IS NOT NULL,
		(SELECT count(*) FROM command WHERE execution_id=$1) FROM execution WHERE id=$1`, poison).
		Scan(&state, &failure, &assigned, &commands); err != nil || state != "failed" || failure != reason || assigned || commands != 0 {
		t.Fatalf("poison execution: state=%q reason=%q assigned=%t commands=%d err=%v", state, failure, assigned, commands, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command
		WHERE execution_id=$1 AND host_id='healthy-host' AND kind='start' AND status='pending'`, healthy).
		Scan(&commands); err != nil || commands != 1 {
		t.Fatalf("healthy start commands=%d err=%v", commands, err)
	}
	if err := e.app.dispatchPass(e.ctx, true); err != nil {
		t.Fatalf("second dispatch pass: %v", err)
	}
	var problems int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem
		WHERE cause=$1 AND state='open' AND text=$2`, "dispatch-failure:"+poison, reason).
		Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("dispatch Problems=%d err=%v", problems, err)
	}

	// The start command names its run token; the host gets the token on every poll until its receipt.
	token := func() (command, stored string, waits bool) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT c.id, c.payload->'payload'->>'runToken', t.payload ? 'value' FROM command c
			JOIN run_token t ON t.execution_id=c.execution_id WHERE c.execution_id=$1 AND c.kind='start'`, healthy).Scan(&command, &stored, &waits); err != nil {
			t.Fatal(err)
		}
		return
	}
	bearer := map[string]string{"Authorization": "Bearer " + secrets["healthy-host"]}
	start, stored, waits := token()
	for range 2 {
		code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: "healthy-host", Platform: contract.PlatformLinux,
			Load: &contract.HostLoad{MemTotal: ptr(30e9), MemFree: ptr(15e9)}, Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"}}, bearer)
		var got struct {
			Commands []struct {
				ID      string                `json:"id"`
				Payload contract.StartPayload `json:"payload"`
			} `json:"commands"`
		}
		if err := json.Unmarshal(jsonBytes(reply), &got); code != 200 || err != nil || len(got.Commands) != 1 || got.Commands[0].ID != start ||
			!waits || stored != "run-token:"+sha256hex([]byte(deref(got.Commands[0].Payload.RunToken))) {
			t.Fatalf("start with its run token: %d, %d commands, stored name %q, value waits %t, err %v", code, len(got.Commands), stored, waits, err)
		}
	}
	// The meter names what the dispatch ran, shows a statement while it runs, and dates a rise by its first minute.
	func() {
		var rows []*obs.Span
		obs.SetSink(func(s *obs.Span) {
			if strings.HasPrefix(s.Name, "db.") {
				rows = append(rows, s)
			}
		})
		defer obs.SetSink(nil)
		meter, row := e.app.store.meter, func(name, operation string) *obs.Span {
			for _, s := range rows {
				if s.Name == name && s.Attrs["fleet.operation"] == operation {
					return s
				}
			}
			return nil
		}
		meter.writeOut()
		if s := row("db.statement.CommandUpsert", "dispatch.place"); s == nil || *s.Items != 2 || s.DurationNs == 0 || s.Attrs["db.statement.errors"] != "1" || len(s.Attrs["db.statement.hash"]) != 12 {
			t.Errorf("the start commands of the dispatch: %+v", s)
		}
		if err := e.app.store.Read(withDBPoolOperation(e.ctx, "invented"), nil, func(q *Request) error {
			open, err := q.tx.Query(q.ctx(), "SELECT 1")
			if err != nil {
				return err
			}
			defer open.Close()
			if now := meter.now(); len(now) == 0 || now[len(now)-1].operation != "invented" || now[len(now)-1].since.IsZero() {
				t.Errorf("running statements: %+v", now)
			}
			rows = nil
			meter.writeOut()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if s := row("db.statement.sql.select", "invented"); s == nil || s.DurationNs == 0 {
			t.Errorf("a statement that still runs: %+v", s)
		}

		// Two quiet hours, then 40 s of each minute from the minute that release v2 started; two days
		// before are quiet, and on the first of them the statement took 2 s, so a rise has to exceed 1 s a minute.
		until := time.Now().UTC().Truncate(time.Minute)
		rise, from, risen := until.Add(-90*time.Minute), until.Add(-time.Hour), atomic.Int64{}
		var nightly atomic.Bool // a job of 90 s in the last three minutes of each day
		risen.Store(int64(40 * time.Second))
		store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			micro := func(name string) time.Time {
				n, _ := strconv.ParseInt(r.URL.Query().Get("param_"+name), 10, 64)
				return time.UnixMicro(n)
			}
			ns, metered, job := time.Duration(0), time.Duration(0), time.Duration(0)
			for at := until.Add(-51 * time.Hour); at.Before(until); at = at.Add(time.Minute) {
				use, version := time.Second, "v1"
				if at.Before(until.Add(-47 * time.Hour)) {
					use = 2 * time.Second
				}
				if !at.Before(rise) {
					use, version = time.Duration(risen.Load()), "v2"
				}
				if at.Before(micro("from")) || !at.Before(micro("until")) {
					continue
				}
				ns, metered = ns+use, metered+time.Minute
				if nightly.Load() && until.Add(-time.Minute).Sub(at)%(24*time.Hour) < 3*time.Minute {
					job += 30 * time.Second
				}
				if strings.Contains(string(body), "GROUP BY start") {
					fmt.Fprintln(w, string(jsonBytes(doc{"At": at.UnixMicro(), "Version": version, "Hash": version, "Ns": use, "Metered": time.Minute, "Runs": 1})))
				}
			}
			if metered > 0 && !strings.Contains(string(body), "GROUP BY start") {
				fmt.Fprintln(w, string(jsonBytes(doc{"Name": "db.meter", "Ns": metered})))
				fmt.Fprintln(w, string(jsonBytes(doc{"Name": "db.statement.Invented", "Operation": "pass.invented", "Ns": ns, "Calls": 60, "Us": 5})))
				if job > 0 {
					fmt.Fprintln(w, string(jsonBytes(doc{"Name": "db.statement.Nightly", "Operation": "pass.nightly", "Ns": job, "Calls": 3, "Us": 5})))
				}
			}
		}))
		defer store.Close()
		oldStore, oldWriter := spanStore, spanWriter
		defer func() { spanStore, spanWriter = oldStore, oldWriter }()
		spanStore, spanWriter = &obs.ClickHouse{URL: store.URL}, &obs.Writer{CH: &obs.ClickHouse{URL: store.URL}, Path: filepath.Join(t.TempDir(), "spans.sqlite"), Every: time.Millisecond}
		ctx, stop := context.WithCancel(e.ctx)
		defer func() { stop(); spanWriter.Wait(10 * time.Second) }()
		spanWriter.Run(ctx)
		for _, err := spanWriter.Waiting(); err != nil && ctx.Err() == nil; _, err = spanWriter.Waiting() {
			time.Sleep(time.Millisecond)
		}
		days, err := statementDays(ctx, from, until)
		if err != nil {
			t.Fatal(err)
		}
		got, err := risingStatements(ctx, from, until, days, 3)
		if err != nil || len(got) != 1 || got[0].Operation != "pass.invented" || got[0].Total != 40*time.Minute || !got[0].Rose || *got[0].OverDays != 38*time.Minute ||
			got[0].OverHour == nil || got[0].OverHour.Round(time.Second) != 19*time.Minute+30*time.Second ||
			got[0].Since == nil || !got[0].Since.Equal(rise) || got[0].Release != "v2" || got[0].TextSince == nil || !got[0].TextSince.Equal(rise) {
			t.Errorf("rising statements: %s, %v", jsonBytes(got), err)
		}

		// telemetry_findings gives them in plain words, and says so when the store does not answer.
		// Its rows end at until, so each read is dated by them and not by the clock: a minute later the rows would be missing.
		read := until
		findings := func(want ...string) {
			t.Helper()
			read = read.Add(time.Second)
			err := meter.readRises(ctx, read)
			_, reply := e.callJSON(t, "POST", "/api/ops/telemetry_findings", doc{}, e.ownerHeaders())
			text, _ := reply["databaseTime"].(string)
			for _, w := range want {
				if !strings.Contains(text, w) {
					t.Errorf("database time %q (%v), want %q", text, err, w)
				}
			}
		}
		began := rise.Format("2006-01-02 15:04") + " UTC"
		findings("compared with the same time on 2 earlier days. These statements rose, by up to 38s of each minute:\nInvented took 40 s of each minute, mostly for pass.invented: ",
			"highest earlier day: 2 s; hour before: ", "Began "+began+" in v2, which was installed less than a minute before. Its SQL text first ran "+began+".")
		risen.Store(int64(2500 * time.Millisecond)) // above both days, by less than they differ
		findings("No statement rose by more than those days differ. The most time:\nInvented took 2.5 s of each minute", "highest earlier day: 2 s; hour before: 2.5 s.")
		nightly.Store(true) // it runs now, and the earlier days were read before its time
		if meter.days, err = statementDays(ctx, until.Add(-14*time.Minute), until.Add(-4*time.Minute)); err != nil || meter.days[0]["db.statement.Nightly"] != 0 {
			t.Fatalf("days before the job: %v, %v", meter.days, err)
		}
		findings("No statement rose by more than those days differ. The most time:\nNightly took ")
		nightly.Store(false)
		meter.days = meter.days[:1]
		findings("Whether a statement rose is unknown: the meter has 1 earlier day ", "The most time:\nInvented took 2.5 s")
		store.Close()
		meter.risesAt = time.Now().Add(-9 * time.Minute)
		findings("Reading the telemetry store failed: ", "\nOLD, the last good read was 9 minutes ago. ", "\nInvented took 2.5 s")
	}()
	if code, reply := e.callJSON(t, "POST", contract.RouteReceipts.Path, contract.Receipt{HostId: "healthy-host", ExecutionId: healthy, CommandId: start,
		Status: contract.ReceiptStatusAccepted}, bearer); code != 200 {
		t.Fatalf("receipt: %d %v", code, reply)
	}
	if _, after, waits := token(); after != stored || waits {
		t.Errorf("after the receipt: name %q, want %q, value waits %t", after, stored, waits)
	}

	// A refusal that depends on a project's browser grant is not repeated (T-FCNR-92: six starts in one minute), also
	// when the coordinator holds a binding this host does not get. The report keeps the run waiting before any start, a
	// refused start does it for a host that has not reported, and a grant lets the run start by itself. The missing
	// grant is no defect of the host and hides none: node, really missing, is still reported.
	const project, host = "browser-project", "healthy-host"
	secretRoot := t.TempDir()
	t.Setenv("FLEET_SECRET_DIR", secretRoot)
	if err := errors.Join(os.Mkdir(filepath.Join(secretRoot, "project-browser"), 0o700),
		os.WriteFile(filepath.Join(secretRoot, "project-browser", project+".binding.json"), []byte("{}"), 0o600)); err != nil {
		t.Fatal(err)
	}
	e.app.defectProducer = NewPlacementDefectProducer(PlacementDefectWindow)
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": "Browser fixture", "contextFiles": []string{"rules.md"},
			"execution":    doc{"tools": []string{"node", "browser"}, "profiles": []string{"codex-researcher"}},
			"environments": []doc{{"hostId": host, "checkoutPath": "/invented/checkout"}}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented rules."}}}}, e.ownerHeaders(), &doc{})
	lifecycleSQL(t, e, `UPDATE host SET holder='agents@trial.test' WHERE host_id=$1`, host) // no owner: gets no binding
	headers := map[string]string{"Authorization": "Bearer " + secrets[host]}
	version := "99.0.0"
	freeMemory := float64(150e9)
	report := func(state contract.ReadinessProbeState, tools ...string) {
		t.Helper()
		var readiness []contract.HostReadinessEntry
		if state != "" {
			readiness = []contract.HostReadinessEntry{{Project: ptr(project), Check: contract.ReadinessCheckBrowserGrant, State: state, Since: ptr(nowMs() + 1)}}
		}
		caps := []string{string(contract.CapabilityStartAccessV1), string(contract.CapabilityAgentSiteAccessV1), "codex"}
		for _, tool := range tools {
			caps = append(caps, contract.ToolCapability(tool))
		}
		if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{HostId: host, Platform: contract.PlatformLinux,
			Load: &contract.HostLoad{MemTotal: ptr(300e9), MemFree: &freeMemory}, Readiness: readiness, Capabilities: caps, Version: &version}, headers); code != 200 {
			t.Fatalf("poll: %d %v", code, reply)
		}
	}
	// An updated host reports what it can do after its first checks: a passing wait without a Problem, for a short time only.
	report("", "node")
	version = "99.0.1"
	report("", "node")
	var session contract.SessionStartReply
	e.opInto(t, "session_start", doc{"hostId": host, "projectId": project, "profileId": "codex-researcher",
		"requestId": "browser", "text": "Run the invented browser fixture."}, e.ownerHeaders(), &session)
	run, _ := jsonText(session.ExecutionId)
	// Each step runs two passes a defect window apart: a defect opens on the second one.
	step := func(name string, starts int, wait, defect string) {
		t.Helper()
		for range 2 {
			if err := e.app.dispatchPass(e.ctx, true); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, o := range e.app.defectProducer.obs {
				o.firstSeen = o.firstSeen.Add(-PlacementDefectWindow)
			}
		}
		var got int
		var detail, defects string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start'),
			coalesce(data->>'waitDetail', ''), (SELECT coalesce(string_agg(text, ' '), '') FROM problem WHERE state='open' AND cause LIKE 'placement-defect:%')
			FROM execution WHERE id=$1`, run).Scan(&got, &detail, &defects); err != nil || got != starts || !strings.Contains(detail, wait) ||
			(defect == "") != (defects == "") || !strings.Contains(defects, defect) {
			t.Fatalf("%s: %d starts, want %d; wait %q, want %q; defects %q, want %q; err %v", name, got, starts, detail, wait, defects, defect, err)
		}
	}
	// refuses: hosts_list says that the host refuses starts. One project's missing grant is no such refusal.
	refuses := func(want bool) {
		t.Helper()
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			hosts, err := hostsRefusingStarts(q)
			if _, got := hosts[host]; got != want {
				t.Errorf("the host refuses starts: %t, want %t (%v)", got, want, hosts)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The start of a review, new or already accepted, waits as well: a host that lacks the reviewer's harness only for now
	// is no refusal, and one that lacks it for good is named.
	refusedReview := func(want string) {
		t.Helper()
		undo := errors.New("undo")
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			ex, err := executionMaybeAs[dispatchExecution](q, run)
			if err != nil {
				return err
			}
			k, err := loadDispatchContextWithQuota(q, q.ctx(), q.reviewQuota)
			if err != nil {
				return err
			}
			k.caps[host] = append(slices.Clone(k.caps[host]), contract.ToolCapability("browser"))
			spec := *ex.Dispatch
			spec.Reviewer, ex.Dispatch = reviewCodex, &spec
			cs, err := q.app.rankCandidates(q, ex, k)
			if err != nil {
				return err
			}
			if got, err := reviewSessionRefusal(q, ex, "", k, cs); err != nil || (want == "") != (got == "") || !strings.Contains(got, want) {
				t.Errorf("the refusal of a review: %q, want %q, %v", got, want, err)
			}
			return undo
		}); !errors.Is(err, undo) {
			t.Fatal(err)
		}
	}
	step("the browser is not checked since the update", 0, "has not reported yet all that it can do", "")
	refusedReview("")
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause LIKE 'host:'||$1||':%'`, host).
		Scan(&problems); err != nil || problems != 0 {
		t.Fatalf("an update opened %d Problems of its host, err %v", problems, err)
	}
	lifecycleSQL(t, e, `UPDATE host_observation SET payload=jsonb_set(payload, '{versionSince}', to_jsonb((payload->>'versionSince')::bigint-$2::bigint)) WHERE id=$1`,
		host, hostReportAfterUpdate.Milliseconds())
	refusedReview("First ruled out, " + host + ": " + host + " does not advertise the codex harness")
	report(contract.ReadinessProbeStateFailed, "node", "browser")
	const noGrant = "no browser grant for project " + project
	step("the host reports no grant", 0, noGrant, "")
	var waitCode string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data #>> '{dispatchPlacementWait,code}','') FROM execution WHERE id=$1`, run).
		Scan(&waitCode); err != nil || waitCode != string(RefusalHostBrowserGrant) {
		t.Errorf("the wait records code %q, want %q; err %v", waitCode, RefusalHostBrowserGrant, err)
	}
	refuses(false)
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1 AND text LIKE '%'||$2`,
		"host:"+host+":"+project+browserGrantCause, browserGrantFix).Scan(&problems); err != nil || problems != 1 {
		t.Fatalf("the general wait names who acts: %d Problems, err %v", problems, err)
	}
	report(contract.ReadinessProbeStateFailed, "browser")
	step("the host lacks node too", 0, "node on "+host, "coding tool unavailable: node")
	refuses(true)
	// Once the start has waited two minutes, History says so, one time and with the cause.
	lifecycleSQL(t, e, `UPDATE execution SET data=data||'{"startWaitSince":1}' WHERE id=$1`, run)
	step("the start waits over two minutes", 0, "node on "+host, "coding tool unavailable: node")
	var told int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM activity WHERE subject='execution:'||$1 AND verb='not placed' AND outcome='waiting' AND detail->>'reason' LIKE '%node on %'`, run).
		Scan(&told); err != nil || told != 1 {
		t.Errorf("History tells a start's wait %d times, want once; err %v", told, err)
	}
	// A reader with a grant for this project only gets the text of the task page, not the hosts' own reasons.
	for _, person := range []*Person{nil, {Email: "agents@trial.test", Roles: []string{"operator"}, Grants: []personGrant{{Kind: "project", ID: project}}}} {
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			q.person = person
			record, err := sessionGet(q, session.SessionId)
			if err != nil {
				return err
			}
			s, err := sessionByID(q, session.SessionId)
			if err != nil {
				return err
			}
			routes, err := routeDecisions(q, &contract.RouteDecisionsRequest{ExecutionId: &run})
			if err != nil {
				return err
			}
			if named := strings.Contains(string(jsonBytes(routes)), host); len(routes.Decisions) == 0 || named == (person != nil) {
				t.Errorf("route_decisions for a scoped reader (%t): %s", person != nil, jsonBytes(routes))
			}
			// The person holds the host, so host_diagnosis answers with the runs that skipped it.
			diagnosis, err := diagnoseHost(q, host, 0, false)
			if err != nil {
				return err
			}
			if len(diagnosis.Waiting) != 1 || strings.Contains(deref(diagnosis.Waiting[0].SkippedHere), "node") == (person != nil) || deref(diagnosis.Waiting[0].SkippedHere) == "" {
				t.Errorf("host_diagnosis for a scoped reader (%t): %s", person != nil, jsonBytes(diagnosis.Waiting))
			}
			composer, err := composerTarget(q, &s)
			for name, reply := range map[string]string{"session_get": string(jsonBytes(record)), "thread": string(jsonBytes(composer))} {
				short := strings.Contains(reply, "Waiting for an eligible host")
				if full := strings.Contains(reply, "node on "+host); full == (person != nil) || short != (person != nil) {
					t.Errorf("%s for a scoped reader (%t): %s", name, person != nil, reply)
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	report("", "node")
	step("the browser stays away after an update", 0, "browser on "+host, "coding tool unavailable")
	report("", "node", "browser")
	step("the host does not report", 1, "", "")
	var command string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM command WHERE execution_id=$1 AND kind='start'`, run).Scan(&command); err != nil {
		t.Fatal(err)
	}
	if code, reply := e.callJSON(t, "POST", contract.RouteReceipts.Path, contract.Receipt{HostId: host, ExecutionId: run, CommandId: command,
		Status: contract.ReceiptStatusFailed, Error: ptr(browserGrantRefusal)}, headers); code != 200 {
		t.Fatalf("receipt: %d %v", code, reply)
	}
	step("the host refused the start", 0, noGrant, "")
	report(contract.ReadinessProbeStatePassed, "node", "browser")
	step("the host reports the grant", 1, "", "")

	// A task names what its live check needs. A missing item is said at creation, holds the first start with a Problem
	// that says who repairs it, and the repair alone lets the task start. A name nothing can answer is refused.
	declare := func(want int, names ...string) (string, string) {
		t.Helper()
		code, reply := e.callJSON(t, "POST", "/api/ops/task_create", doc{"title": "Invented check of " + strings.Join(names, " "), "projectId": project,
			"completionRequirements": doc{"visualImpact": "nonvisual", "liveCheck": "Run the invented check.", "requiredCapabilities": names}}, e.ownerHeaders())
		if code != want {
			t.Fatalf("task_create with %v: %d %v, want %d", names, code, reply, want)
		}
		id, _ := reply["id"].(string)
		said, _ := reply["waitReason"].(string)
		return id, said
	}
	declare(400, "tool:git")        // no executor reports it, so installing it would change nothing
	declare(400, "delivery_status") // no check run can get it
	if _, said := declare(200, "problem_get"); strings.Contains(said, "Missing capability") {
		t.Errorf("a role can run the check, yet the task says %q", said)
	}
	probed, said := declare(200, "tool:podman")
	const lacksProbe = "Missing capability tool:podman: no host has this tool. Problems duty installs it"
	if !strings.Contains(said, lacksProbe) {
		t.Errorf("at creation the task says %q, want %q", said, lacksProbe)
	}
	// An outside session starts it: its message names the session, and what rights read keeps the person.
	lifecycleSQL(t, e, `INSERT INTO oauth_client(client_id,client_name,redirect_uris) VALUES ('starts-client','fixture',ARRAY['http://localhost/callback'])`)
	lifecycleSQL(t, e, `INSERT INTO agent_connection(id,person_email,label,client_id,client_claim,run_token_id) VALUES ('invented',$1,'Invented agent','starts-client','fixture','')`, testOwnerEmail)
	owner := e.app.peopleSnapshot().person(testOwnerEmail)
	outside := &Request{app: e.app, r: httptest.NewRequest("POST", "/mcp", nil), person: owner, hubFleet: &hubFleetCall{auth: &hubAuthContext{person: owner, connID: "invented"}, sessionID: "ms_starts.signature"}}
	started, err := e.app.runOp(outside, "session_start", jsonBytes(doc{"hostId": host, "projectId": project, "profileId": "codex-researcher", "taskId": probed,
		"requestId": "probed", "text": "Run the invented check."}), nil)
	if err != nil || json.Unmarshal(jsonBytes(started), &session) != nil {
		t.Fatal(started, err)
	}
	run, _ = jsonText(session.ExecutionId)
	gapProblem := func(want int) {
		t.Helper()
		var open int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE state='open' AND cause=$1 AND text LIKE '%'||$2||'%'`,
			"placement:task:"+probed+taskCapabilityCause, lacksProbe).Scan(&open); err != nil || open != want {
			t.Fatalf("%d open Problems name the missing tool, want %d; err %v", open, want, err)
		}
	}
	checkCapabilityOutcome := func(label, state, reason, active string) {
		t.Helper()
		var detail contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": probed}, e.ownerHeaders(), &detail)
		var live contract.LiveTasksReply
		e.opInto(t, "live_tasks", doc{"projectIds": []string{project}}, e.ownerHeaders(), &live)
		index := slices.IndexFunc(live.Open, func(row contract.TaskRow) bool { return row.Id == probed })
		if index < 0 {
			t.Fatalf("%s: the task is absent from Live", label)
		}
		row := live.Open[index]
		t.Logf("%s: task_get outcome %s, Live outcome %s, Live activeState %s", label, jsonBytes(detail.Outcome), jsonBytes(row.Outcome), deref(row.ActiveState))
		if detail.Outcome == nil || row.Outcome == nil || !bytes.Equal(jsonBytes(detail.Outcome), jsonBytes(row.Outcome)) ||
			detail.Outcome.State != state || deref(detail.Outcome.Reason) != reason || deref(row.ActiveState) != active {
			t.Errorf("%s: want %s with reason %q and activeState %s in the shared projection", label, state, reason, active)
		}
	}
	step("no host has the declared tool", 0, lacksProbe, "")
	gapProblem(1)
	capabilityReason := lacksProbe + " on a host. Fleet starts the task by itself once this is repaired."
	checkCapabilityOutcome("missing capability", "waiting", capabilityReason, "preparing")
	// Use the same real refusal with a task created before the outcome rollout.
	lifecycleSQL(t, e, "UPDATE task SET created_at=$2 WHERE id=$1", probed, taskOutcomeSince.Add(-time.Hour))
	checkCapabilityOutcome("missing capability before outcome rollout", "waiting", capabilityReason, "preparing")
	lifecycleSQL(t, e, "UPDATE task SET created_at=now() WHERE id=$1", probed)
	freeMemory = 1e9
	report(contract.ReadinessProbeStatePassed, "node", "browser", "podman")
	step("tool installed, eligible host lacks free memory", 0, "free", "")
	checkCapabilityOutcome("ordinary queueing", "moving", "", "preparing")
	// Age the enqueue clock before dispatch writes a fresh placement time.
	lifecycleSQL(t, e, "UPDATE execution SET data=data||jsonb_build_object('createdAt',$2::bigint) WHERE id=$1",
		run, time.Now().Add(-2*executionDispatchWaitLimit).UnixMilli())
	freeMemory = 150e9
	report(contract.ReadinessProbeStatePassed, "node", "browser", "podman")
	step("a host has the declared tool and memory", 1, "", "")
	checkCapabilityOutcome("placed", "moving", "", "preparing")
	var stalls contract.WorkStallsViewReply
	e.opInto(t, "work_stalls_view", doc{"projectIds": []string{project}}, e.ownerHeaders(), &stalls)
	for _, stall := range stalls.Stalls {
		if stall.TaskId == probed {
			t.Errorf("fresh placement after an aged queue wait is still stalled: %s, %s", stall.Cause, stall.Reason)
		}
	}
	t.Logf("fresh placement after an aged queue wait: stalls %s", jsonBytes(stalls.Stalls))
	var rights string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT data->>'traceActor' FROM execution WHERE id=$1", run).Scan(&rights); err != nil || rights != testOwnerEmail {
		t.Errorf("the run of an outside session has the rights of %q, %v", rights, err)
	}
	if _, thread := e.callJSON(t, "POST", "/api/ops/thread_entries", doc{"key": doc{"task": probed}, "limit": 20}, e.ownerHeaders()); !strings.Contains(string(jsonBytes(thread)), `"by":"Session for Owner"`) {
		t.Errorf("the message of an outside session: %s", jsonBytes(thread))
	}
	// The record that agents read names the same sender, and the person beside it as whose rights the message has. A first
	// start by Fleet reads Fleet; an answer names the session that gave it.
	senders := func(q *Request) (out []string) {
		record, err := sessionGet(q, session.SessionId)
		var got struct {
			Messages, Questions []struct{ SentBy, AnsweredBy, RightsOf string }
		}
		if err := errors.Join(err, json.Unmarshal(jsonBytes(record), &got)); err != nil {
			t.Error(err)
		}
		for _, m := range append(got.Messages, got.Questions...) {
			out = append(out, m.SentBy+m.AnsweredBy+"/"+m.RightsOf)
		}
		return out
	}
	_ = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { // rolled back
		signed := "Session for Owner/" + testOwnerEmail
		if got := senders(q); !slices.Equal(got, []string{signed}) {
			t.Errorf("session_get names the sender %q", got)
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE execution SET data=(data-'actingSession') || '{"startedBy":["fleet:task"]}'::jsonb WHERE id=$1`, run)
		if err == nil {
			_, err = q.tx.Exec(q.ctx(), `INSERT INTO question(id,kind,project_id,session_id,text,asked_by,state,answer,answered_by,answered_at)
				VALUES ('session-answer','agent_question',$1,$2,'Invented','fleet','answered','Yes',$3,now())`, project, session.SessionId, testOwnerEmail)
		}
		if err == nil {
			q.person, q.hubFleet = owner, outside.hubFleet
			err = audit(q, "question:session-answer", "state", nil, "answered", auditExtra{})
			q.person, q.hubFleet = nil, nil
		}
		if got := senders(q); err != nil || !slices.Equal(got, []string{"Fleet/" + testOwnerEmail, signed}) {
			t.Errorf("session_get names the sender of a first start and who answered %q, %v", got, err)
		}
		// So do the replies that carry a decision: an answer that an agent gave never reads as the person's own word.
		scope := approvalScope{RequestID: "record", Action: "live-deploy", What: "Invented"}
		_, err = q.tx.Exec(q.ctx(), `INSERT INTO question(id,kind,project_id,session_id,request_id,text,asked_by,state,answer,answered_by,answered_at,data)
			VALUES ('record-answer','operator_decision',$1,$2,'record','Invented',$3,'answered',$4,$3,now(),$5::text::jsonb)`,
			project, session.SessionId, testOwnerEmail, approvalYes, string(jsonBytes(doc{"approval": scope})))
		q.person, q.hubFleet = owner, outside.hubFleet
		err = errors.Join(err, audit(q, "question:record-answer", "state", nil, "asked", auditExtra{}),
			audit(q, "question:record-answer", "state", nil, "answered", auditExtra{}))
		q.hubFleet = nil
		row, err2 := q.db().TaskQuestion(q.ctx(), "record-answer")
		approval, err3 := requestApproval(q, agentExecution{SessionID: session.SessionId}, project, scope)
		sealed, err4 := (&designSeal{}).reply(q, row)
		chosen, err5 := (&unsealedDesign{}).reply(q, row, true)
		q.body = jsonBytes(doc{"projectId": project, "requestId": "record", "text": "Invented"})
		asked, err6 := operations["question_ask"].h(q)
		q.body = jsonBytes(doc{"projectId": project})
		history, err7 := operations["question_history"].h(q)
		q.person, q.body = nil, nil
		if err := errors.Join(err, err2, err3, err4, err5, err6, err7); err != nil {
			t.Error(err)
			return err
		}
		questions := history.(contract.QuestionHistoryReply).Questions
		at := slices.IndexFunc(questions, func(v contract.ProjectQuestion) bool { return v.Id == "record-answer" })
		if at < 0 {
			t.Fatal("question_history lacks the question")
		}
		for i, v := range []contract.ProjectQuestion{asked.(contract.QuestionAskReply), questions[at]} {
			if got := v.Actor + "/" + deref(v.AnsweredBy) + "/" + deref(v.RightsOf); got != "Session for Owner/"+signed {
				t.Errorf("question reply %d names %q", i, got)
			}
		}
		for name, got := range map[string]string{"approval_ask": deref(approval.AnsweredBy) + "/" + deref(approval.RightsOf),
			"design_review_get": deref(sealed.Owner) + "/" + deref(sealed.RightsOf), "design_unsealed_get": chosen.Owner + "/" + deref(chosen.RightsOf)} {
			if got != signed {
				t.Errorf("%s names %q, want %q", name, got, signed)
			}
		}
		// A run that answers with its person's authority is named too; the row keeps the person.
		q.person, q.agent = owner, "execution:"+run
		err = audit(q, "question:record-answer", "state", "open", "answered", auditExtra{})
		byRun, err2 := actingAs(q)
		q.agent = ""
		chosen, err3 = (&unsealedDesign{}).reply(q, row, true)
		q.person = nil
		if err := errors.Join(err, err2, err3); err != nil || byRun == "Owner" || chosen.Owner != byRun || deref(chosen.RightsOf) != testOwnerEmail {
			t.Errorf("a design that run %q chose names %q with the rights of %q, %v", byRun, chosen.Owner, deref(chosen.RightsOf), err)
		}
		return errors.New("rolled back")
	})
	// A message of it that waits behind that run keeps the session for the run it starts later.
	_ = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { // rolled back
		q.person, q.hubFleet = owner, outside.hubFleet
		sent, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &session.SessionId, RequestId: ptr("waits"), Text: ptr("Invented.")}, "", asks(q, fleetWake))
		q.person, q.hubFleet = nil, nil
		if sent.execution != nil {
			t.Error("the message did not wait behind the run")
		} else if err == nil {
			if by := rawText(sent.view["sentBy"]) + "/" + rawText(sent.view["rightsOf"]); by != "Session for Owner/"+testOwnerEmail {
				t.Errorf("the waiting message names the sender %q", by)
			}
			if _, err = q.tx.Exec(q.ctx(), "UPDATE execution SET state='cancelled', ended_at=now() WHERE id=$1", run); err == nil {
				err = agentPromoteOnly(q, session.SessionId)
			}
		}
		var by string
		if err = errors.Join(err, q.tx.QueryRow(q.ctx(), "SELECT coalesce(data->>'actingSession','') FROM execution WHERE session_id=$1 AND id<>$2", session.SessionId, run).Scan(&by)); err != nil || by != outside.hubFleet.session() {
			t.Errorf("the run of a message that waited names %q, %v", by, err)
		}
		return errors.New("rolled back")
	})
	gapProblem(0)
	// A delivery check of the verifier role gets the reads its gap report named and, behind an accepted agreement, the
	// plan that its start text sends it to.
	_ = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { // rolled back
		_, err := q.tx.Exec(q.ctx(), "UPDATE session SET payload=payload || $2::text::jsonb WHERE id=$1", session.SessionId, string(jsonBytes(doc{
			deliveryCheckField: deliveryCheckSession{Key: "invented", Source: session.SessionId, Reads: []string{"telemetry_trace"}}})))
		if err != nil {
			t.Fatal(err)
		}
		// Why no role can run a check is said as the last role with Fleet operations gave it.
		row, err := taskLoad(q, probed)
		if err != nil {
			t.Fatal(err)
		}
		last, err := getExecution(q, run)
		if err != nil {
			t.Fatal(err)
		}
		if _, why, err := deliveryCheckVerifier(q, row, &last, []string{"invented_read"}); err != nil || !strings.Contains(why, "The task director may not call invented_read.") {
			t.Errorf("no role can run the check, and the reason is %q (%v)", why, err)
		}
		// A command for a host without site access keeps its other tools when its project declares a site.
		start := contract.Command{Start: &contract.StartCommand{Payload: &contract.StartPayload{ProjectId: ptr(project), Project: recOf(jsonBytes(doc{
			"execution": doc{"tools": []string{"node", "browser"}}, "agentSiteAccess": doc{"mode": "web", "targets": []doc{{"id": "invented", "origin": "https://site.example"}}}}))}}}
		if sent, err := fenceLegacySiteCommand(q, start, project); err != nil || string(recOf(sent.Start.Payload.Project["execution"])["tools"]) != `["node"]` {
			t.Errorf("the command of a project with a declared site: %s (%v)", jsonBytes(sent), err)
		}
		for _, want := range []string{"telemetry_trace", "fplan_get telemetry_trace"} {
			x, err := executionGetAs[dispatchExecution](q, run)
			if err != nil {
				t.Fatal(err)
			}
			x.AgentConfig = jsonBytes(roleProfile(q, "pm"))
			start, err := e.app.startCommand(q, &x, host, nil)
			var p contract.StartPayload
			if err := errors.Join(err, lenientDecode(start.Payload, &p)); err != nil {
				t.Fatal(err)
			}
			var tools []string
			for _, raw := range p.FleetOperations {
				tools = append(tools, agentView[agentOperation](raw).Name)
			}
			slices.Sort(tools)
			told := strings.Contains(deref(p.Text), "Call fplan_get with taskId "+probed)
			if got := strings.Join(tools, " "); got != want || told != strings.Contains(want, "fplan_get") {
				t.Errorf("a delivery check has the tools %q, want %q; told to read the plan: %t", got, want, told)
			}
			if _, err := q.tx.Exec(q.ctx(), `INSERT INTO fplan_revision(task_id,project_id,revision,request_id,request,snapshot,recorded_by)
				VALUES($1,$2,1,'invented','{}','{"items":[]}','invented') ON CONFLICT DO NOTHING`, probed, project); err != nil {
				t.Fatal(err)
			}
		}
		// A work-report-only check has no provider or browser authorization, even with a grant-capable PM profile.
		check := deliveryCheckSession{Key: "invented-work-report", Source: session.SessionId, Reads: []string{workReportOperation}}
		if _, err := q.tx.Exec(q.ctx(), `UPDATE session SET payload=payload || $2::text::jsonb WHERE id=$1`, session.SessionId,
			string(jsonBytes(doc{deliveryCheckField: check, "access": "read", "branch": false, "setup": "run"}))); err != nil {
			t.Fatal(err)
		}
		x, err := executionGetAs[dispatchExecution](q, run)
		if err != nil {
			t.Fatal(err)
		}
		profile := roleProfile(q, "pm")
		profile["connections"] = jsonBytes([]string{"tavily"})
		profile["mcpServers"] = jsonBytes([]doc{{"id": "design-rules"}})
		x.AgentConfig = jsonBytes(profile)
		x.Dispatch.Payload = jsonBytes(doc{"webRoute": "builtin", "skills": []doc{{"id": "invented", "text": "Unused."}}})
		var frozen projectSnapshot
		if err := lenientDecode(x.ProjectSnapshot, &frozen); err != nil {
			t.Fatal(err)
		}
		settings := recOf(frozen.Settings)
		settings["execution"] = jsonBytes(doc{"tools": []string{"node", "browser"}, "forge": true, "environment": doc{"kind": "fixture"}})
		frozen.Settings = jsonBytes(settings)
		x.ProjectSnapshot = jsonBytes(frozen)
		specs, err := mintSpecs(q, mintRun{ExecutionID: &run, DirectedBy: x.DirectedBy, ProjectID: ptr(project), SessionRole: "pm", SessionProfile: "pm", ReadOnly: true}, []string{"tavily"})
		if err != nil || !slices.Contains(specs.names, "tavily") {
			t.Fatalf("the fixture did not expose a mintable connection: %v, %v", specs.names, err)
		}
		var beforeTokens, afterTokens int
		if err := q.tx.QueryRow(q.ctx(), `SELECT count(*) FROM run_token WHERE execution_id=$1`, run).Scan(&beforeTokens); err != nil {
			t.Fatal(err)
		}
		reportStart, err := e.app.startCommand(q, &x, host, nil)
		var reportPayload contract.StartPayload
		if err := errors.Join(err, lenientDecode(reportStart.Payload, &reportPayload)); err != nil {
			t.Fatal(err)
		}
		if err := q.tx.QueryRow(q.ctx(), `SELECT count(*) FROM run_token WHERE execution_id=$1`, run).Scan(&afterTokens); err != nil {
			t.Fatal(err)
		}
		tools := reportPayload.FleetOperations
		if len(tools) != 1 || agentView[agentOperation](tools[0]).Name != workReportOperation ||
			reportPayload.RunToken != nil || len(reportPayload.Connections) != 0 || afterTokens != beforeTokens {
			t.Errorf("work-report start operations=%d, run token=%t, connections=%d, stored tokens=%d→%d", len(tools),
				reportPayload.RunToken != nil, len(reportPayload.Connections), beforeTokens, afterTokens)
		}
		execution := recOf(reportPayload.Project["execution"])
		if deref(reportPayload.WebRoute) != "connections" || deref(reportPayload.Setup) != "skip" {
			t.Errorf("work-report start must disable native web search and skip project setup: web route %q, setup %q",
				deref(reportPayload.WebRoute), deref(reportPayload.Setup))
		}
		if reportPayload.GitNetwork != nil || jsonGiven(reportPayload.Project["agentSiteAccess"]) ||
			jsonGiven(reportPayload.AgentConfig["mcpServers"]) || jsonGiven(reportPayload.AgentConfig["connections"]) || len(reportPayload.Skills) != 0 ||
			slices.Contains(jsonStrings(execution["tools"]), "browser") || jsonGiven(execution["forge"]) || jsonGiven(execution["environment"]) {
			t.Error("work-report start retains an unrelated tool, route or profile grant")
		}
		q.checkProject = "another project"
		if _, err := fplanGet(q, &contract.FplanGetRequest{TaskId: probed}); !errors.Is(err, errNotFound) {
			t.Errorf("a delivery check of another project reads the plan: %v", err)
		}
		return errors.New("rolled back")
	})
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now() WHERE id=$1`, run) // frees the slot

	// P-4742: a project without a checkout on the host stays one open Problem while other work starts there; only
	// that project's checkout closes it.
	const bare = "bare-project"
	bareSettings := func(hostID string) doc {
		return doc{"id": bare, "name": "No checkout fixture", "contextFiles": []string{"rules.md"},
			"repos":        []doc{{"id": "main", "remote": "https://github.com/invented/bare.git", "forge": "github", "defaultBranch": "main"}},
			"environments": []doc{{"hostId": hostID, "checkoutPath": "/invented/bare"}}}
	}
	var created struct {
		Revision int64 `json:"revision"`
	}
	e.opInto(t, "project_create", doc{"id": bare, "requestId": bare, "content": doc{"settings": bareSettings("poison-host"),
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented rules."}}}}, e.ownerHeaders(), &created)
	report(contract.ReadinessProbeStatePassed, "node", "browser")
	var bareSession contract.SessionStartReply
	e.opInto(t, "session_start", doc{"projectId": bare, "profileId": "coding-worker", "hostId": host,
		"requestId": "bare", "text": "Run the invented checkout fixture."}, e.ownerHeaders(), &bareSession)
	bareRun, _ := jsonText(bareSession.ExecutionId)
	missing := func(name string, want bool) {
		t.Helper()
		for range 2 {
			if err := e.app.dispatchPass(e.ctx, true); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, o := range e.app.defectProducer.obs {
				o.firstSeen = o.firstSeen.Add(-PlacementDefectWindow)
			}
		}
		var open bool
		var detail string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM problem WHERE state='open' AND cause=$1),
			(SELECT coalesce(data->>'waitDetail','') FROM execution WHERE id=$2)`,
			"placement-defect:host:"+host+":project:"+bare+":host_review_checkout", bareRun).Scan(&open, &detail); err != nil || open != want {
			t.Fatalf("%s: checkout Problem open=%t, want %t; wait %q; err %v", name, open, want, detail, err)
		}
	}
	missing("no environment on the host", true)
	var other contract.SessionStartReply
	e.opInto(t, "session_start", doc{"hostId": host, "projectId": project, "profileId": "codex-researcher",
		"requestId": "other", "text": "Run the invented browser fixture."}, e.ownerHeaders(), &other)
	missing("another project starts on the host", true)
	var otherStarts int
	otherRun, _ := jsonText(other.ExecutionId)
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE execution_id=$1 AND kind='start'`, otherRun).Scan(&otherStarts); err != nil || otherStarts != 1 {
		t.Fatalf("the other project's start: %d, err %v", otherStarts, err)
	}
	e.opInto(t, "project_update", doc{"projectId": bare, "requestId": "bare-env", "baseRevision": created.Revision,
		"content": doc{"settings": bareSettings(host), "contextFiles": []doc{{"path": "rules.md", "text": "Invented rules."}}}}, e.ownerHeaders(), &doc{})
	// T-FLT-1293: a placement check that ended only on an unknown forge result is repeated after the pause of host
	// rechecks, which grows with each further one, not in the next pass. The host reports as its executor does.
	latest := func() (command, execution string, before, checks int) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, execution_id, coalesce((payload::jsonb->>'forgeUnknownBefore')::int,
			(payload::jsonb->'payload'->>'forgeUnknownBefore')::int, 0), count(*) OVER () FROM command
			WHERE project_id=$1 AND host_id=$2 AND kind='readiness' ORDER BY seq DESC LIMIT 1`, bare, host).Scan(&command, &execution, &before, &checks); err != nil {
			t.Fatal(err)
		}
		return
	}
	unknownForge := func() {
		t.Helper()
		command, execution, _, _ := latest()
		data := jsonBytes(contract.Readiness{HostId: host, Checks: []contract.ReadinessCheck{{Check: "forge-merge", Target: "invented",
			Status: contract.CheckStatusUnknown, Reason: ptr("unknown: API read timed out")}}})
		if code, reply := e.callJSON(t, "POST", contract.RouteEvents.Path, contract.HostEvents{HostId: host, ExecutionId: execution,
			Events: []contract.HostEvent{{Id: command + "-0", Type: string(contract.FleetEventTypeReadiness), Timestamp: nowMs(), Data: data}}}, headers); code != 200 {
			t.Fatalf("events: %d %v", code, reply)
		}
		if code, reply := e.callJSON(t, "POST", contract.RouteReceipts.Path, contract.Receipt{HostId: host, ExecutionId: execution, CommandId: command,
			Status: contract.ReceiptStatusFailed}, headers); code != 200 {
			t.Fatalf("receipt: %d %v", code, reply)
		}
	}
	for n, pause := range []time.Duration{accountAuthPassInterval, 4 * accountAuthInterval} {
		unknownForge()
		_, execution, _, checks := latest()
		for _, step := range []struct {
			age    time.Duration
			queued int
		}{{0, 0}, {pause - time.Minute, 0}, {time.Minute, 1}} {
			lifecycleSQL(t, e, `UPDATE execution SET ended_at=ended_at-$2*interval '1 millisecond' WHERE id=$1`, execution, step.age.Milliseconds())
			if err := e.app.retryUnknownForgeReadiness(e.ctx); err != nil {
				t.Fatal(err)
			}
			if _, _, before, got := latest(); got != checks+step.queued || step.queued == 1 && before != n+1 {
				t.Fatalf("unknown forge check %d, %s later: %d new checks, want %d (%d before)", n+1, step.age, got-checks, step.queued, before)
			}
		}
	}
	// Of the three kept checks the newest is still open: it is the latest, and the one before it the last finished.
	_, open, _, _ := latest()
	var finished string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT execution_id FROM command WHERE project_id=$1 AND host_id=$2 AND kind='readiness'
		ORDER BY seq DESC OFFSET 1 LIMIT 1`, bare, host).Scan(&finished); err != nil {
		t.Fatal(err)
	}
	typed := db.New(e.ownerStore.pool)
	jobs, err := typed.ProjectHostPreparationLatest(e.ctx, []string{bare, bare, "no-such-project"})
	if err != nil || len(jobs) != 1 || deref(jobs[0].ExecutionID) != open {
		t.Fatalf("latest check of the host: %+v, want %s, err %v", jobs, open, err)
	}
	done, err := typed.ProjectHostReadinessDone(e.ctx, db.ProjectHostReadinessDoneParams{ProjectIds: []string{bare}, HostIds: []string{host}})
	if err != nil || len(done) != 1 || deref(done[0].ExecutionID) != finished {
		t.Fatalf("last finished check of the host: %+v, want %s, err %v", done, finished, err)
	}
	last := db.ProjectHostPreparationLatestRow(done[0])
	timedOut := last
	timedOut.ReadinessData = []byte(`{"checks":[{"check":"project-readiness","target":"","status":"failed"}]}`)
	if !readinessFinished(last) || readinessFinished(jobs[0]) || readinessFinished(timedOut) {
		t.Fatal("only the finished check spares the read of an older one")
	}
	// The open check holds the answer for the settings it was queued with, and for no others.
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		in, err := readReadinessInputs(q, nowMs())
		for _, changed := range []bool{false, true} {
			settings := projectSettingsOf(q, bare)
			if changed {
				settings["cleanup"] = json.RawMessage(`{"invented":"other"}`)
			}
			r, readErr := projectReadinessOf(q, in, bare, settings)
			if err = errors.Join(err, readErr); err != nil {
				return err
			}
			if r.wave == changed {
				t.Errorf("settings changed %t: the open check counts %t", changed, r.wave)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The projects list shows what the pass stored to a caller who sees every row, while the pass runs; else it judges now.
	_ = e.app.store.Write(e.ctx, nil, nil, func(q *Request) error { // rolled back
		if err := errors.Join(syncReadinessProblems(q, nowMs()), syncReadinessProblems(q, nowMs())); err != nil { // the second knows each since
			t.Fatal(err)
		}
		owner := &Person{Email: testOwnerEmail, Owner: true}
		member := &Person{Email: "member@example.test", Grants: []personGrant{{Kind: "project", ID: bare}}}
		for _, c := range []struct {
			name, change string
			person       *Person
			passAge      time.Duration
			stored       bool
		}{
			{"the same words", `SELECT 1`, owner, 0, false},
			{"a project without a stored answer", `UPDATE system_setting SET value=value #- ARRAY['','missing'] WHERE key='project_readiness_since:` + bare + `'`, owner, 0, false},
			{"another stored answer", `UPDATE system_setting SET value=jsonb_set(value, ARRAY['','missing'], '[]') WHERE key LIKE 'project_readiness_since:%'`, owner, 0, true},
			{"a member of one project", `SELECT 1`, member, 0, false},
			{"a pass that stopped", `SELECT 1`, owner, 6 * time.Minute, false},
		} {
			if _, err := q.tx.Exec(q.ctx(), c.change); err != nil {
				t.Fatal(err)
			}
			q.app.readinessPassAt.Store(nowMs() - c.passAge.Milliseconds())
			var words [2]string // judged now, listed
			for n, read := range []func(*Request) ([]contract.ProjectReadinessSummary, error){visibleReadiness, listedReadiness} {
				sub := *q
				sub.person = c.person
				all, err := read(&sub)
				at := slices.IndexFunc(all, func(s contract.ProjectReadinessSummary) bool { return s.ProjectId == bare })
				if err != nil || at < 0 {
					t.Fatalf("%s: %d answers (%v)", c.name, len(all), err)
				}
				words[n] = string(jsonBytes(all[at]))
			}
			if (words[0] != words[1]) != c.stored {
				t.Errorf("%s: judged now and listed: %s", c.name, words)
			}
		}
		return errors.New("rolled back")
	})
	// A held host is checked daily while nothing waits, whatever another host could do; a waiting start finds its
	// 31 minutes old check due at once. The gate calls the other host free, yet no start gets there.
	_ = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { // rolled back
		mark, err := readinessAccessMarks(q)
		if err == nil {
			err = saveReadinessAccessMarks(q, []string{bare}, []json.RawMessage{mark(bare, projectSettingsOf(q, bare))})
		}
		if err != nil {
			t.Fatal(err)
		}
		change := func(sql string, args ...any) {
			t.Helper()
			if _, err := q.tx.Exec(q.ctx(), sql, args...); err != nil {
				t.Fatal(err)
			}
		}
		change(`UPDATE definition SET retired_at=now() WHERE kind='project' AND id<>$1`, bare) // one check per host: only this project's
		change(`UPDATE execution SET state='failed', started_at=now()-interval '31 minutes', ended_at=now() WHERE id=$1`, open)
		if err := q.db().SystemSettingPut(q.ctx(), db.SystemSettingPutParams{Key: readinessGateKey + bare, UpdatedBy: "test",
			Value: jsonBytes(readinessGate{ReadyAt: 1, Hosts: map[string]string{host: "no podman", "excluded-host": ""}})}); err != nil {
			t.Fatal(err)
		}
		for _, want := range []int{1, 0} {
			due, err := dueProjectReadiness(q, nowMs())
			if err != nil || len(due) != want {
				t.Errorf("a held host with a check 31 minutes old: %+v due, want %d (%v)", due, want, err)
			}
			change(`UPDATE execution SET state='cancelled', ended_at=now() WHERE project_id=$1 AND kind='agent_run' AND state='preparing'`, bare)
		}
		return errors.New("rolled back")
	})
	// Replay the existing readiness job against observations persisted by the real poll endpoint.
	pollStart := time.Now().Add(-time.Hour).UnixMicro()
	pollReadiness := func(start int64) {
		t.Helper()
		if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path+"?report=1", doc{
			"hostId": host, "platform": "linux", "version": version,
			"capabilities": []string{"codex"}, "executorStartedAt": start,
		}, headers); code != 200 {
			t.Fatalf("readiness poll: %d %v", code, reply)
		}
	}
	pollReadiness(pollStart)
	var anchor time.Time
	var observation json.RawMessage
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT last_seen_at, payload FROM host_observation WHERE id=$1`, host).
		Scan(&anchor, &observation); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name         string
		gap          time.Duration
		start        int64
		accessChange bool
		want         bool
	}{
		{"40s gap, same executor", 40 * time.Second, pollStart, false, false},
		{"new executor start", 5 * time.Second, pollStart + 1, false, true},
		{"long absence", 10 * time.Minute, pollStart, false, true},
		{"changed access", 5 * time.Second, pollStart, true, true},
	} {
		lifecycleSQL(t, e, `UPDATE host_observation SET payload=$2, last_seen_at=$3 WHERE id=$1`, host, observation, time.Now().Add(-c.gap))
		e.app.clearHostCache(host)
		pollReadiness(c.start)
		_ = e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			if _, err := q.tx.Exec(q.ctx(), `UPDATE definition SET retired_at=now() WHERE kind='project' AND id<>$1`, bare); err != nil {
				t.Fatal(err)
			}
			if _, err := q.tx.Exec(q.ctx(), `UPDATE execution SET state='failed', ended_at=$2 WHERE id=$1`, open, anchor); err != nil {
				t.Fatal(err)
			}
			mark, err := readinessAccessMarks(q)
			if err == nil {
				err = saveReadinessAccessMarks(q, []string{bare}, []json.RawMessage{mark(bare, projectSettingsOf(q, bare))})
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.accessChange {
				_, err := q.tx.Exec(q.ctx(), `WITH server AS (
					INSERT INTO access_server(id,address,host_key) VALUES('readiness-fixture','127.0.0.1','ssh-ed25519 invented') RETURNING id
				)
				INSERT INTO access_grant(id,project_id,server_id,kind,level,state,request_id,asked_by,payload)
				SELECT 'invented-readiness-grant',$1,id,'server','read','ready','invented-readiness-grant',$2,$3 FROM server`,
					bare, testOwnerEmail, jsonBytes(doc{"people": []string{testOwnerEmail}, "scope": doc{"services": []string{"invented"}}}))
				if err != nil {
					t.Fatal(err)
				}
			}
			due, err := dueProjectReadiness(q, nowMs())
			got := slices.Contains(due, dueReadiness{project: bare, host: host})
			t.Logf("%s: readiness due=%t, want %t", c.name, got, c.want)
			if err != nil || got != c.want {
				t.Errorf("%s: due=%v (%v)", c.name, due, err)
			}
			return errors.New("rolled back")
		})
	}
	// Restore the preceding poll's capabilities for placement checks below.
	report(contract.ReadinessProbeStatePassed, "node", "browser")
	// A queued run keeps the settings it was queued under; new work sees the checkout, once it is verified.
	lifecycleSQL(t, e, `UPDATE command SET payload=replace(payload::text, '"verifyBeforePlacement": true', '"verifyBeforePlacement": false')::jsonb`)
	var fixed contract.SessionStartReply
	var docsTask struct{ ID string }
	e.opInto(t, "task_create", doc{"title": "Docs: invented checkout note", "projectId": bare}, e.ownerHeaders(), &docsTask)
	e.opInto(t, "session_start", doc{"projectId": bare, "profileId": "coding-worker", "hostId": host, "taskId": docsTask.ID,
		"requestId": "bare-fixed", "text": "Run the invented checkout fixture."}, e.ownerHeaders(), &fixed)
	missing("the project's checkout is configured", false)
	// A "Docs:" task takes the ordinary coding order: no other model class is pinned to its run.
	var classes string
	fixedRun, _ := jsonText(fixed.ExecutionId)
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(d->>'id', ',') FROM execution, jsonb_array_elements(definitions) d
		WHERE execution.id=$1 AND d->>'kind'='model-class'`, fixedRun).Scan(&classes); err != nil || classes != "coding" {
		t.Fatalf("model classes of a Docs: task: %q, err %v", classes, err)
	}

	// P-4663: one failed login check without a verdict is no defect while its retry is due, however many runs pass the
	// login on their way to another subscription. The watchdog asks again after 5 minutes. A second failure, a retry
	// that never came and a rejected login open the Problem; it closes when the login passes again, although a removed
	// host still has a login entry. Only a rejected or missing login is work for the owner, and none is while he has paused the
	// subscription. Checks go through the pass and the host's report.
	lifecycleSQL(t, e, `DROP TRIGGER reject_test_dispatch ON command`) // the pass may also check the login of that host
	lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES ('checked','checked','codex',$1,'all',$2)`,
		testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": host, "binding": "checked-login", "readiness": "ready"},
			{"hostId": "removed-host", "binding": "old-login", "readiness": "unknown"}}}))
	age := func(d time.Duration) { // the clock moves by making everything recorded older
		t.Helper()
		lifecycleSQL(t, e, `UPDATE managed_account SET payload=jsonb_set(payload, '{bindings,0}', (SELECT jsonb_object_agg(k,
			CASE WHEN k IN ('authVerifiedAt','authCheckedAt','authFailedAt','authRetryAt','observedAt') AND v::text<>'0' THEN to_jsonb(v::text::bigint-$1::bigint) ELSE v END)
			FROM jsonb_each(payload->'bindings'->0) b(k,v))) WHERE id='checked'`, d.Milliseconds())
		lifecycleSQL(t, e, `UPDATE account_inspection SET payload=jsonb_set(payload, '{createdAt}', to_jsonb((payload->>'createdAt')::bigint-$1::bigint))`, d.Milliseconds())
		for _, o := range e.app.defectProducer.obs {
			o.firstSeen, o.lastSeen = o.firstSeen.Add(-d), o.lastSeen.Add(-d)
		}
	}
	for i, c := range []struct {
		name    string
		minutes int
		checks  int    // inspections queued so far
		reason  string // the host's answer to the newest one
		open    bool
		owner   bool   // the Problem is work for the owner
		intake  string // a change of the subscription before the pass
	}{
		{"rejected login", 0, 1, "auth-expired", false, false, ""},
		{"rejected, 3 minutes", 3, 1, "", false, false, ""},
		{"rejected, 5 minutes", 2, 1, "", true, true, ""},
		{"paused", 1, 1, "", false, false, "paused"},
		{"paused, 4 minutes", 3, 1, "", false, false, ""},
		{"paused, 7 minutes", 3, 1, "", false, false, ""},
		{"resumed", 1, 1, "", false, false, "all"},
		{"resumed, 3 minutes", 3, 1, "", false, false, ""},
		{"resumed, 5 minutes", 2, 1, "", true, true, ""},
		{"signed in again", 50, 2, "auth-verified", true, true, ""},
		{"the next pass", 5, 2, "", false, false, ""},
		{"one failure", 50, 3, "auth-failed", false, false, ""},
		{"before the retry", 3, 3, "", false, false, ""},
		{"the retry passes", 2, 4, "auth-verified", false, false, ""},
		{"a failure again", 50, 5, "auth-failed", false, false, ""},
		{"3 minutes after it", 3, 5, "", false, false, ""},
		{"the second failure", 2, 6, "auth-failed", true, false, ""},
		{"the login is rejected after all", 200, 7, "auth-expired", true, true, ""},
		{"the login passes", 50, 8, "auth-verified", true, true, ""},
		{"closed", 5, 8, "", false, false, ""},
		{"the host cannot run the check", 50, 9, "configuration-error", false, false, ""},
		{"3 minutes after that", 3, 9, "", false, false, ""},
		{"nor the retry", 2, 10, "configuration-error", true, false, ""},
		{"rejected after it", 200, 11, "auth-expired", true, true, ""},
		{"rejected, then the host cannot run the check", 50, 12, "configuration-error", true, true, ""},
		{"paused once more", 1, 12, "", false, false, "paused"},
		{"resumed, still rejected", 1, 12, "", false, false, "all"},
		{"nor can the retry run", 3, 13, "configuration-error", false, false, ""},
		{"still rejected, 5 minutes", 2, 13, "", true, true, ""},
		{"signed in once more", 200, 14, "auth-verified", true, true, ""},
		{"closed once more", 5, 14, "", false, false, ""},
		{"no login on the host", 50, 15, "binding-absent", false, false, ""},
		{"no login, 3 minutes", 3, 15, "", false, false, ""},
		{"still no login", 2, 16, "binding-absent", true, true, ""},
		{"set up on the host", 200, 17, "auth-verified", true, true, ""},
		{"closed after it", 5, 17, "", false, false, ""},
		{"failure without an answer to the retry", 50, 18, "auth-failed", false, false, ""},
		{"the retry is asked", 5, 19, "", false, false, ""},
		{"no answer, not asked twice", 4, 19, "", false, false, ""},
		{"no answer, 13 minutes", 4, 19, "", false, false, ""},
		{"no answer, over 15 minutes", 3, 19, "", true, false, ""},
	} {
		age(time.Duration(c.minutes) * time.Minute)
		lifecycleSQL(t, e, `UPDATE managed_account SET intake=coalesce(nullif($1,''),intake) WHERE id='checked'`, c.intake)
		report(contract.ReadinessProbeStatePassed, "node", "browser") // online, also on a slow machine
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return accountAuthPass(e.app, q) }); err != nil {
			t.Fatal(err)
		}
		var checks int
		var execution, command string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) OVER (), i.execution_id, c.id FROM account_inspection i JOIN command c ON c.execution_id=i.execution_id
			WHERE i.account_id='checked' ORDER BY (i.payload->>'createdAt')::bigint DESC LIMIT 1`).Scan(&checks, &execution, &command); err != nil || checks != c.checks {
			t.Fatalf("%s: %d login checks queued, want %d (err %v)", c.name, checks, c.checks, err)
		}
		if c.reason != "" {
			readiness := map[string]string{"auth-verified": "ready", "auth-expired": "unavailable", "binding-absent": "unavailable"}[c.reason]
			if code, reply := e.callJSON(t, "POST", contract.RouteAccountsReport.Path, contract.AccountReceipt{HostId: host, ExecutionId: execution, CommandId: command,
				AccountObservation: &contract.AccountObservation{AccountId: "checked", Binding: "checked-login", Platform: contract.PlatformLinux, Quota: "unknown",
					Readiness: firstString(readiness, "unknown"), Reason: c.reason}}, headers); code != 200 {
				t.Fatalf("%s: report %d %v", c.name, code, reply)
			}
			if code, reply := e.callJSON(t, "POST", contract.RouteReceipts.Path, contract.Receipt{HostId: host, ExecutionId: execution, CommandId: command,
				Status: contract.ReceiptStatusCompleted}, headers); code != 200 {
				t.Fatalf("%s: receipt %d %v", c.name, code, reply)
			}
		}
		var session contract.SessionStartReply
		e.opInto(t, "session_start", doc{"hostId": host, "profileId": "codex-researcher",
			"requestId": fmt.Sprintf("login-%d", i), "text": "Run the invented login fixture."}, e.ownerHeaders(), &session)
		id, _ := jsonText(session.ExecutionId)
		if err := e.app.dispatchPass(e.ctx, true); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var elsewhere, open bool
		var p db.Problem
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (SELECT 1 FROM route_decision WHERE execution_id=$1 AND winner->'subscription'->>'id'<>'checked'),
			p.id IS NOT NULL, coalesce(p.rule,''), coalesce(p.severity,''), coalesce(p.text,'')
			FROM (SELECT 1) one LEFT JOIN problem p ON p.cause='placement-defect:subscription:checked:subscription_not_ready' AND p.state='open'`, id).
			Scan(&elsewhere, &open, &p.Rule, &p.Severity, &p.Text); err != nil || !elsewhere || open != c.open || (ownerAlert(p) != "") != c.owner ||
			open && strings.Contains(p.Text, "Complete or refresh the subscription login") != c.owner {
			t.Fatalf("%s: started elsewhere=%t, Problem open=%t, want %t; for the owner %q, want %t; text %q (err %v)", c.name, elsewhere, open, c.open, ownerAlert(p), c.owner, p.Text, err)
		}
		if c.reason == "configuration-error" && open && !c.owner && !strings.Contains(p.Text, "could not read its login registry") {
			t.Fatalf("%s: the Problem does not say what the host could not read or run: %q", c.name, p.Text)
		}
		lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now() WHERE id=$1`, id) // frees the slot
	}

	checked := func(at int64) string {
		return hostStateSignature(hostPollObservation{hostPollObservationPayload: hostPollObservationPayload{
			Readiness: &[]contract.HostReadinessEntry{{Check: contract.ReadinessCheckBrowserGrant, CheckedAt: &at}}}})
	}
	if checked(1) != checked(2) {
		t.Error("a check that only ran again is a new state of the host")
	}

	t.Run("antigravity login chain", func(t *testing.T) {
		agHost := "pds18-native"
		agSecret := e.registerHost(t, agHost)
		hostHdrs := map[string]string{"Authorization": "Bearer " + agSecret}
		pollHost := func(query string, seq *int64, active []contract.AccountLoginAttempt) contract.PollReply {
			t.Helper()
			code, raw := e.callJSON(t, "POST", contract.RoutePoll.Path+query, contract.PollRequest{
				HostId: agHost, Platform: contract.PlatformLinux,
				AccountLoginPoll: seq, ActiveAccountLogins: active,
				Capabilities: []string{string(contract.CapabilityStartAccessV1)},
			}, hostHdrs)
			if code != 200 {
				t.Fatalf("poll %s: %d %v", query, code, raw)
			}
			var out contract.PollReply
			if err := json.Unmarshal(jsonBytes(raw), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}
		pollHost("", nil, nil)

		// Accounts: one owner Antigravity account, one secondary Antigravity account occupying a binding.
		lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload) VALUES
			('ag-main','antigravity-current','antigravity',$1,'all','{"bindings":[]}'),
			('ag-other','antigravity-other','antigravity',$1,'all',$2)`,
			testOwnerEmail, jsonBytes(doc{"bindings": []doc{{"hostId": agHost, "binding": "occupied-slot", "readiness": "ready"}}}))
		lifecycleSQL(t, e, `INSERT INTO account_catalogue(id,host_id,harness,payload) VALUES
			('cat-ag-pds',$1,'antigravity',$2)`, agHost, jsonBytes(doc{
			"bindings": []doc{
				{"name": "occupied-slot", "executable": "/opt/agy", "environment": doc{"HOME": "/h", "GEMINI_HOME": "/g"}},
				{"name": "free-slot", "executable": "/opt/agy", "environment": doc{"HOME": "/h2", "GEMINI_HOME": "/g2"}},
			},
		}))

		// 1. Permission refusals (403): other person and machine identity cannot start or submit codes.
		headersFor := func(person string) map[string]string {
			return map[string]string{"Authorization": "Bearer " + e.browserSecret, "X-Fleet-Person": person}
		}
		otherHdrs := headersFor("other@example.test")
		machineHdrs := headersFor("site-agents")
		for _, tc := range []struct {
			name string
			hdrs map[string]string
			body doc
		}{
			{"other person start", otherHdrs, doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "start": true}},
			{"machine start", machineHdrs, doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "start": true}},
			{"machine code submit", machineHdrs, doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "code": "invented-code"}},
			{"other person code submit", otherHdrs, doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "code": "invented-code"}},
		} {
			if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard", tc.body, tc.hdrs); code != 403 {
				t.Fatalf("%s: status %d %v, want 403", tc.name, code, reply)
			}
		}

		// 2. Host harness disallowance (403) on BOTH branches (new login without binding & existing with binding).
		lifecycleSQL(t, e, `UPDATE host SET payload = jsonb_set(coalesce(payload,'{}'::jsonb), '{harnesses}', '{"antigravity":{"allowed":false}}'::jsonb) WHERE host_id=$1`, agHost)
		for _, body := range []doc{
			{"kind": "login", "accountId": "ag-main", "hostId": agHost, "start": true},
			{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "start": true},
		} {
			if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard", body, e.ownerHeaders()); code != 403 {
				t.Fatalf("disallowed host %v: status %d %v, want 403", body, code, reply)
			}
		}
		lifecycleSQL(t, e, `UPDATE host SET payload = payload - 'harnesses' WHERE host_id=$1`, agHost)

		// 3. Occupied binding conflict (409) when attempting to sign in on another account's binding.
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "occupied-slot", "start": true}, e.ownerHeaders()); code != 409 {
			t.Fatalf("occupied binding: status %d %v, want 409", code, reply)
		}

		// 4. New-login branch (binding omitted -> selects free-slot) + concurrent existing-binding start deduplication before waiting prompt.
		code, startReply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "start": true}, e.ownerHeaders())
		if code != 200 || startReply["binding"] != "free-slot" {
			t.Fatalf("new-login start: %d %v", code, startReply)
		}
		// Second start on the same binding before the waiting prompt arrives must reuse the queued command (no duplicate).
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "start": true}, e.ownerHeaders()); code != 200 {
			t.Fatalf("concurrent existing-binding start before waiting: %d %v", code, reply)
		}
		pr := pollHost("", ptr(int64(1)), nil)
		var loginCmdID, loginExecID string
		var initialCount int
		for _, c := range pr.Commands {
			if c.Kind() == string(contract.CommandKindAccountInspect) {
				initialCount++
				loginCmdID, loginExecID = c.Id(), c.ExecutionId()
			}
		}
		if initialCount != 1 || loginCmdID == "" {
			t.Fatalf("expected 1 queued account-inspect command before waiting, got %d in %+v", initialCount, pr.Commands)
		}
		startedAt := nowMs()
		u := "https://accounts.google.com/o/oauth2/v2/auth?redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback"
		if code, reply := e.callJSON(t, "POST", contract.RouteAccountsReport.Path, contract.AccountReceipt{
			HostId: agHost, ExecutionId: loginExecID, CommandId: loginCmdID,
			AccountObservation: &contract.AccountObservation{
				AccountId: "ag-main", Binding: "free-slot", Platform: contract.PlatformLinux,
				Quota: "unknown", Readiness: "unknown", Reason: "login-started",
				Login: &contract.AccountLoginPrompt{State: "waiting", StartedAt: startedAt, Url: &u, NeedsCode: ptr(true)},
			},
		}, hostHdrs); code != 200 {
			t.Fatalf("report waiting: %d %v", code, reply)
		}
		attempt := contract.AccountLoginAttempt{AccountId: "ag-main", Binding: "free-slot", StartedAt: startedAt}

		// Code errors: malformed (400), stale startedAt (409).
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "code": "bad code\n", "startedAt": startedAt}, e.ownerHeaders()); code != 400 {
			t.Fatalf("malformed code: %d %v, want 400", code, reply)
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "code": "invented-code", "startedAt": startedAt - 1000}, e.ownerHeaders()); code != 409 {
			t.Fatalf("stale startedAt: %d %v, want 409", code, reply)
		}

		// Keepalive ?report=1 poll with higher sequence must NOT advance lastSequence or block code pickup on command poll.
		pollHost("?report=1", ptr(int64(99)), []contract.AccountLoginAttempt{attempt})
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "code": "invented-valid-code", "startedAt": startedAt}, e.ownerHeaders()); code != 200 {
			t.Fatalf("submit code: %d %v", code, reply)
		}
		// Duplicate code submit while queued -> 409 login-code-in-progress.
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "code": "invented-dup-code", "startedAt": startedAt}, e.ownerHeaders()); code != 409 || reply["reason"] != "login-code-in-progress" {
			t.Fatalf("duplicate code while queued: %d %v", code, reply)
		}
		// Command poll with seq=2 (< keepalive's 99) still picks up the code.
		gotCode := pollHost("", ptr(int64(2)), []contract.AccountLoginAttempt{attempt})
		if len(gotCode.AccountLoginCodes) != 1 || gotCode.AccountLoginCodes[0].Code != "invented-valid-code" {
			t.Fatalf("command poll after keepalive did not receive code: %+v", gotCode.AccountLoginCodes)
		}
		// Keepalive ?report=1 after pickup must NOT falsely trigger deliveryLost.
		pollHost("?report=1", ptr(int64(100)), []contract.AccountLoginAttempt{attempt})
		if e.app.loginDeliveryLost(loginBindingKey{agHost, "ag-main", "free-slot"}, startedAt) {
			t.Fatalf("keepalive ?report=1 falsely marked deliveryLost")
		}
		// Duplicate code submit while picked up -> 409 login-code-in-progress.
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "code": "invented-dup2", "startedAt": startedAt}, e.ownerHeaders()); code != 409 || reply["reason"] != "login-code-in-progress" {
			t.Fatalf("duplicate code while picked up: %d %v", code, reply)
		}

		// 5. Real delivery loss: next command poll (seq=3 > offeredOn=2) STILL lists attempt as waiting.
		pollHost("", ptr(int64(3)), []contract.AccountLoginAttempt{attempt})
		if !e.app.loginDeliveryLost(loginBindingKey{agHost, "ag-main", "free-slot"}, startedAt) {
			t.Fatalf("expected deliveryLost after next command poll still waited for code")
		}
		// Code submit after delivery loss -> 409.
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "code": "invented-late", "startedAt": startedAt}, e.ownerHeaders()); code != 409 {
			t.Fatalf("code submit after delivery loss: %d %v, want 409", code, reply)
		}

		// 6. Retry via existing-binding branch (binding != nil, start: true) succeeds and queues replacement with replacesLoginAt,
		// and a second click deduplicates cleanly.
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "start": true}, e.ownerHeaders()); code != 200 {
			t.Fatalf("retry existing-binding login: %d %v", code, reply)
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/access_onboard",
			doc{"kind": "login", "accountId": "ag-main", "hostId": agHost, "binding": "free-slot", "start": true}, e.ownerHeaders()); code != 200 {
			t.Fatalf("deduplicated retry existing-binding login: %d %v", code, reply)
		}
		prRetry := pollHost("", ptr(int64(4)), nil)
		var retryCmdID, retryExecID string
		var retryCount int
		for _, c := range prRetry.Commands {
			if c.Kind() == string(contract.CommandKindAccountInspect) && c.Id() != loginCmdID {
				retryCount++
				retryCmdID, retryExecID = c.Id(), c.ExecutionId()
			}
		}
		if retryCount != 1 {
			t.Fatalf("expected exactly 1 replacement login command after deduplicated retry, got %d", retryCount)
		}
		// Finish the retried login with signed-in + auth-verified -> Access shows works.
		startedAt2 := startedAt + 5000
		if code, reply := e.callJSON(t, "POST", contract.RouteAccountsReport.Path, contract.AccountReceipt{
			HostId: agHost, ExecutionId: retryExecID, CommandId: retryCmdID,
			AccountObservation: &contract.AccountObservation{
				AccountId: "ag-main", Binding: "free-slot", Platform: contract.PlatformLinux,
				Quota: "unknown", Readiness: "ready", Reason: "auth-verified",
				Models: []string{"gemini-4-neon-medium"},
				Login:  &contract.AccountLoginPrompt{State: "signed-in", StartedAt: startedAt2},
			},
		}, hostHdrs); code != 200 {
			t.Fatalf("report signed-in: %d %v", code, reply)
		}
		var status contract.AccessStatusReply
		e.opInto(t, "access_status", doc{}, e.ownerHeaders(), &status)
		var found bool
		for _, it := range status.Items {
			if it.Id == "account:ag-main" {
				found = true
				if it.State != contract.AccessStateWorks {
					t.Fatalf("access_status ag-main state = %q (%s), want works", it.State, it.StateText)
				}
			}
		}
		if !found {
			t.Fatalf("account:ag-main missing from access_status")
		}
	})

	t.Run("default host concurrency", func(t *testing.T) {
		// 8-CPU and 24-CPU hosts without explicit maxConcurrent default to 6 across dispatch, hosts_list, balance_view and preview.
		for _, tc := range []struct {
			id   string
			cpus int64
		}{
			{"cap-8cpu", 8},
			{"cap-24cpu", 24},
		} {
			sec := e.registerHost(t, tc.id)
			code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
				HostId: tc.id, Platform: contract.PlatformLinux,
				Load:         &contract.HostLoad{Cpus: ptr(tc.cpus), Load1: ptr(0.5), MemTotal: ptr(64e9), MemFree: ptr(48e9), DiskTotal: ptr(1000e9), DiskFree: ptr(500e9)},
				Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
			}, map[string]string{"Authorization": "Bearer " + sec})
			if code != 200 {
				t.Fatalf("poll %s: %d %v", tc.id, code, reply)
			}
			lifecycleSQL(t, e, `INSERT INTO managed_account(id,name,harness,holder,intake,payload)
				VALUES ($1,$1,'codex',$2,'all',$3)`, "account-"+tc.id, testOwnerEmail,
				jsonBytes(doc{"bindings": []doc{{"hostId": tc.id, "binding": tc.id + "-login", "readiness": "ready"}}}))
		}
		checkLimits := func(hostID string, wantCap *int64, wantEffective int64) {
			t.Helper()
			var list contract.HostsListReply
			e.opInto(t, "hosts_list", doc{}, e.ownerHeaders(), &list)
			foundHost := false
			for _, h := range list.Hosts {
				if h.Id != hostID {
					continue
				}
				foundHost = true
				if valueOr(h.SlotLimit) != wantEffective {
					t.Fatalf("hosts_list %s slotLimit=%v, want %d", hostID, h.SlotLimit, wantEffective)
				}
				if (h.ConcurrencyCap == nil) != (wantCap == nil) || (wantCap != nil && *h.ConcurrencyCap != *wantCap) {
					t.Fatalf("hosts_list %s concurrencyCap=%v, want %v", hostID, h.ConcurrencyCap, wantCap)
				}
			}
			if !foundHost {
				t.Fatalf("hosts_list missing %s", hostID)
			}
			var bv contract.BalanceViewReply
			e.opInto(t, "balance_view", doc{}, e.ownerHeaders(), &bv)
			foundBal := false
			for _, h := range bv.Hosts {
				if h.Id != hostID {
					continue
				}
				foundBal = true
				if valueOr(h.Slots) != wantEffective {
					t.Fatalf("balance_view %s slots=%v, want %d", hostID, h.Slots, wantEffective)
				}
				if (h.Cap == nil) != (wantCap == nil) || (wantCap != nil && *h.Cap != *wantCap) {
					t.Fatalf("balance_view %s cap=%v, want %v", hostID, h.Cap, wantCap)
				}
			}
			if !foundBal {
				t.Fatalf("balance_view missing %s", hostID)
			}
		}
		checkLimits("cap-8cpu", nil, 6)
		checkLimits("cap-24cpu", nil, 6)

		// Explicit cap < 6, > 6, and reset to null.
		e.opInto(t, "hosts_update", doc{"id": "cap-24cpu", "maxConcurrent": 3}, e.ownerHeaders(), &doc{})
		checkLimits("cap-24cpu", ptr(int64(3)), 3)
		e.opInto(t, "hosts_update", doc{"id": "cap-24cpu", "maxConcurrent": 10}, e.ownerHeaders(), &doc{})
		checkLimits("cap-24cpu", ptr(int64(10)), 10)
		e.opInto(t, "hosts_update", doc{"id": "cap-24cpu", "maxConcurrent": nil}, e.ownerHeaders(), &doc{})
		checkLimits("cap-24cpu", nil, 6)

		// 5 agent_runs + 1 running script host_job = 6 active slots on cap-8cpu; a queued preparing host_job takes 0 slots.
		// The 7th run waits on host:cap-8cpu:concurrency (6/6 active), and starts once one slot frees.
		const host = "cap-8cpu"
		var activeIDs []string
		for i := 0; i < 5; i++ {
			var session contract.SessionStartReply
			e.opInto(t, "session_start", doc{"hostId": host, "profileId": "codex-researcher",
				"requestId": fmt.Sprintf("cap-agent-%d", i), "text": "Run the invented concurrency fixture."}, e.ownerHeaders(), &session)
			id, _ := jsonText(session.ExecutionId)
			activeIDs = append(activeIDs, id)
		}
		if err := e.app.dispatchPass(e.ctx, true); err != nil {
			t.Fatalf("dispatch 5 agents: %v", err)
		}
		// Add 1 running script host_job (counts as 6th active slot) and 1 preparing host_job (takes 0 slots).
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,host_id,started_at,updated_at,data)
			VALUES ('exec-script-running','host_job','running','confirmed',$1,now(),now(),'{}'::jsonb),
			       ('exec-script-preparing','host_job','preparing','confirmed',$1,NULL,now(),'{}'::jsonb)`, host)

		var seventh contract.SessionStartReply
		e.opInto(t, "session_start", doc{"hostId": host, "profileId": "codex-researcher",
			"requestId": "cap-agent-7", "text": "Run the seventh invented concurrency fixture."}, e.ownerHeaders(), &seventh)
		seventhID, _ := jsonText(seventh.ExecutionId)
		if err := e.app.dispatchPass(e.ctx, true); err != nil {
			t.Fatalf("dispatch 7th: %v", err)
		}
		var hostAssigned, waitDetail string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''), coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, seventhID).Scan(&hostAssigned, &waitDetail); err != nil {
			t.Fatal(err)
		}
		if hostAssigned != "" || !strings.Contains(waitDetail, "6/6 active") {
			t.Fatalf("7th run host=%q waitDetail=%q, want unassigned waiting on 6/6 active", hostAssigned, waitDetail)
		}

		// Both script preparation (planScriptPlacement) and script handoff (checkScriptHost) wait at 6/6 active (F1, F4).
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			if _, perr := (&runRecord{}).planScriptPlacement(q, host); perr == nil || !strings.Contains(perr.Error(), "6/6 active") {
				return fmt.Errorf("pinned script at 6/6: err=%v, want concurrency wait (6/6 active)", perr)
			}
			if herr := (&runRecord{}).checkScriptHost(q, host); herr == nil || !strings.Contains(herr.Error(), "6/6 active") {
				return fmt.Errorf("script handoff check at 6/6: err=%v, want concurrency wait (6/6 active)", herr)
			}
			// A script without a host counts the preparing one as well: it skips the host at 5 running, for the default host.
			// A review waits when its caller holds the only slot.
			k := &dispatchContext{hostIDs: []string{host}, caps: map[string][]string{host: {"script"}},
				hosts:         map[string]dispatchHost{host: {ID: host, Holder: ptr(testOwnerEmail)}},
				persistedSeen: map[string]float64{host: float64(nowMs())},
				loads:         map[string]*hostLoadObservation{host: {UpdatedAt: nowMs(), MemFree: ptr(48e9), MemTotal: ptr(64e9)}}}
			for running, want := range map[int64]string{4: host, 5: q.app.hostID} {
				k.running = map[string]int64{host: running}
				if got, err := scriptHost(q, k, "", testOwnerEmail); err != nil || got != want {
					return fmt.Errorf("script without a host beside %d running and 1 preparing: %q, %v; want %q", running, got, err, want)
				}
			}
			// Too little memory matters only when the project names its hosts; a full disk always does.
			k.running, k.projectPlacement = nil, map[string]contract.BalanceOnly{"named": {Hosts: []string{host}}}
			for _, c := range []struct {
				project    string
				free, disk float64
				want       string
			}{
				{"named", 0, 500e9, host + " has 0.0 GB free, a start needs "}, {"", 0, 500e9, ""},
				{"named", 48e9, 0, "disk_budget: free disk 0.0 GB"}, {"", 0, 0, "disk_budget: free disk 0.0 GB"},
			} {
				k.loads[host] = &hostLoadObservation{UpdatedAt: nowMs(), MemFree: &c.free, MemTotal: ptr(64e9), DiskFree: &c.disk, DiskTotal: ptr(1000e9)}
				got, err := scriptHost(q, k, c.project, testOwnerEmail)
				if c.want == "" && (err != nil || got != q.app.hostID) || c.want != "" && (err == nil || !strings.HasPrefix(err.Error(), c.want)) {
					return fmt.Errorf("script of project %q beside %.0f bytes of memory and %.0f of disk: %q, %v; want %q", c.project, c.free, c.disk, got, err, c.want)
				}
			}
			k.hosts[host] = dispatchHost{ID: host, MaxConcurrent: ptr(int64(1))}
			for running, want := range map[int64]bool{0: false, 1: true} {
				k.running = map[string]int64{host: running}
				if got, err := reviewSlotsBlocked(q, k, "caller", host, []string{host}, nowMs()); err != nil || got != want {
					return fmt.Errorf("review whose caller runs on its only host, %d of 1 slots taken: blocked %t, %v; want %t", running, got, err, want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// A 4-CPU uncapped host past the 30s polling cutoff (45s) still agrees across hosts_list, balance_view and liveHostCapacity (F3).
		sec4 := e.registerHost(t, "cap-4cpu")
		if code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: "cap-4cpu", Platform: contract.PlatformLinux,
			Load:         &contract.HostLoad{Cpus: ptr(int64(4)), Load1: ptr(0.5), MemTotal: ptr(32e9), MemFree: ptr(24e9), DiskTotal: ptr(1000e9), DiskFree: ptr(500e9)},
			Capabilities: []string{string(contract.CapabilityStartAccessV1), "codex"},
		}, map[string]string{"Authorization": "Bearer " + sec4}); code != 200 {
			t.Fatalf("poll cap-4cpu: %d %v", code, reply)
		}
		aged := nowMs() - 45_000
		e.app.pollMu.Lock()
		if hb := e.app.heartbeats["cap-4cpu"]; hb != nil {
			hb.lastSeenAt = aged
			if hb.load != nil {
				hb.load.UpdatedAt = aged
			}
		}
		e.app.pollMu.Unlock()
		lifecycleSQL(t, e, `UPDATE host_observation SET payload = jsonb_set(jsonb_set(payload, '{lastSeenAt}', to_jsonb($1::bigint)), '{load,updatedAt}', to_jsonb($1::bigint)) WHERE id='cap-4cpu'`, aged)
		checkLimits("cap-4cpu", nil, 4)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			recs, err := hostRecords(q)
			if err != nil {
				return err
			}
			obs, err := hostObservations(q)
			if err != nil {
				return err
			}
			capView, err := liveHostCapacity(q, "cap-4cpu", recs, obs)
			if err != nil {
				return err
			}
			if valueOr(capView.SlotLimit) != 4 {
				return fmt.Errorf("liveHostCapacity cap-4cpu slotLimit=%v, want 4", capView.SlotLimit)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Preview: raising cap to 7 on cap-8cpu unblocks the 7th queued run without mutating the host.
		var preview contract.BalanceSetReply
		e.opInto(t, "balance_set", doc{"item": doc{"kind": "host", "id": host}, "field": "cap", "value": 7, "dryRun": true}, e.ownerHeaders(), &preview)
		foundPreview := false
		for _, p := range preview.Preview {
			if p.ExecutionId == seventhID && p.Before == nil && p.After != nil && deref(p.After.HostId) == host {
				foundPreview = true
			}
		}
		if !foundPreview {
			t.Fatalf("balance_set dryRun cap=7 did not preview unblocking 7th run: %+v", preview.Preview)
		}
		checkLimits(host, nil, 6) // dryRun did not mutate stored setting

		// The capacity numbers: a run that the owner directs changes one, the journal names both, the next placement
		// uses it, and the change can be taken back.
		as := func(body doc, who func(*Request)) (contract.BalanceCapacitySetReply, error) {
			q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
			who(q)
			out, err := e.app.runOp(q, capacitySet, jsonBytes(body), nil)
			reply, _ := out.(contract.BalanceCapacitySetReply)
			return reply, err
		}
		capacity := func(body doc) (contract.BalanceCapacitySetReply, error) {
			return as(body, func(q *Request) { q.agent = "execution:" + activeIDs[0] })
		}
		inForce := func(want admissionNumbers) {
			t.Helper()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				k, err := loadDispatchContext(q, e.ctx)
				if err == nil && (k.memory.admission() != want || *e.app.admission.Load() != want) {
					err = fmt.Errorf("numbers in force %+v, want %+v", k.memory.admission(), want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		for _, body := range []doc{{}, {"capacity": doc{"loadPerCpu": 0}}, {"capacity": doc{"weights": 1}}, {"undo": "unknown"}, {"undo": "unknown", "dryRun": true}} {
			if _, err := capacity(body); err == nil {
				t.Errorf("capacity numbers accepted %v", body)
			}
		}
		changed := defaultAdmission
		changed.FreeMemoryGiB = 1000
		tried, err := capacity(doc{"capacity": doc{"freeMemoryGiB": 1000}, "dryRun": true})
		if err != nil || tried.Capacity != contract.BalanceCapacity(changed) || tried.Before != contract.BalanceCapacity(defaultAdmission) || tried.ChangeId != nil {
			t.Fatalf("capacity preview: %+v, %v", tried, err)
		}
		inForce(defaultAdmission)
		// The queued run waits for another reason then. An outside agent sees only the runs of the project it named.
		previews := func(p contract.BalancePreview) bool { return p.ExecutionId == seventhID }
		e.opInto(t, "project_create", doc{"id": "outside-project", "requestId": "outside-project", "content": doc{"contextFiles": []doc{},
			"settings": doc{"id": "outside-project", "name": "Open to outside agents", "contextFiles": []string{}, "outsideAgents": true}}}, e.ownerHeaders(), &doc{})
		outside, err := as(doc{"capacity": doc{"freeMemoryGiB": 1000}, "dryRun": true}, func(q *Request) {
			q.hubFleet, q.hubProject = &hubFleetCall{auth: &hubAuthContext{person: q.person}}, "outside-project"
		})
		if err != nil || !slices.ContainsFunc(tried.Preview, previews) || slices.ContainsFunc(outside.Preview, previews) {
			t.Fatalf("capacity preview of a run %+v, of an outside agent %+v, %v", tried.Preview, outside.Preview, err)
		}
		if _, err := as(doc{"capacity": doc{"freeMemoryGiB": 1000}}, func(q *Request) { q.agent, q.botHome = "execution:"+activeIDs[0], "invented" }); err == nil || !strings.Contains(err.Error(), "This bot changes nothing outside") {
			t.Errorf("a bot of one project changed the capacity numbers: %v", err)
		}
		set, err := capacity(doc{"capacity": doc{"freeMemoryGiB": 1000}, "reason": "invented"})
		if err != nil || set.ChangeId == nil {
			t.Fatalf("capacity change: %+v, %v", set, err)
		}
		inForce(changed)
		var actor, director string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT actor, coalesce(on_behalf_of, '') FROM audit_log WHERE id = $1`, *set.ChangeId).Scan(&actor, &director); err != nil || actor != "execution:"+activeIDs[0] || director != testOwnerEmail {
			t.Fatalf("journal of the capacity change: %q for %q, %v", actor, director, err)
		}
		if undone, err := capacity(doc{"undo": *set.ChangeId}); err != nil || undone.Capacity != contract.BalanceCapacity(defaultAdmission) {
			t.Fatalf("capacity undo: %+v, %v", undone, err)
		}
		if _, err := capacity(doc{"undo": *set.ChangeId}); err == nil || !strings.Contains(err.Error(), "newer setting change") {
			t.Errorf("undo of a change that is not the latest: %v", err)
		}
		inForce(defaultAdmission)

		// Changing cap to 2 does not stop already-running work.
		e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": 2}, e.ownerHeaders(), &doc{})
		var stillActive int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE id = ANY($1) AND state IN ('preparing','running')`, activeIDs).Scan(&stillActive); err != nil {
			t.Fatal(err)
		}
		if stillActive != 5 {
			t.Fatalf("lowering cap stopped running work: %d/5 still active", stillActive)
		}
		e.opInto(t, "hosts_update", doc{"id": host, "maxConcurrent": nil}, e.ownerHeaders(), &doc{})

		// Free the running script job -> 5/6 active. With a handed-out preparing script, BOTH script handoff and agent dispatch see 6/6 in one atomic count (F4).
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now() WHERE id='exec-script-running'`)
		lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,handed_out,payload)
			VALUES ('cmd-script-handed-out','exec-script-preparing',$1,'script','pending',true,'{}'::jsonb)`, host)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			if herr := (&runRecord{}).checkScriptHost(q, host); herr == nil || !strings.Contains(herr.Error(), "6/6 active") {
				return fmt.Errorf("second script handoff with 5 active + 1 handed-out script: err=%v, want 6/6 active", herr)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.app.dispatchPass(e.ctx, true); err != nil {
			t.Fatalf("dispatch with handed-out script: %v", err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,''), coalesce(data->>'waitDetail','') FROM execution WHERE id=$1`, seventhID).Scan(&hostAssigned, &waitDetail); err != nil {
			t.Fatal(err)
		}
		if hostAssigned != "" || !strings.Contains(waitDetail, "6/6 active") {
			t.Fatalf("7th agent with 5 active + 1 handed-out script: host=%q waitDetail=%q, want unassigned waiting on 6/6 active", hostAssigned, waitDetail)
		}
		// F5: a handed-out preparing script is counted only in DispRunningByHost, never double-counted in DispQueuedHostJobsByHost.
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			rows, err := q.db().DispQueuedHostJobsByHost(q.ctx())
			if err != nil {
				return err
			}
			for _, r := range rows {
				if r.HostID == host && r.N != 0 {
					return fmt.Errorf("handed-out script double-counted in DispQueuedHostJobsByHost: %d", r.N)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleSQL(t, e, `UPDATE command SET status='stopped' WHERE id='cmd-script-handed-out'`)
		// Stale uncapped host refuses script handoff when its concurrency limit is unknown (F4).
		staleAt := nowMs() - hostLoadStaleMs - 1000
		e.app.pollMu.Lock()
		if hb := e.app.heartbeats["cap-4cpu"]; hb != nil && hb.load != nil {
			hb.load.UpdatedAt = staleAt
		}
		e.app.pollMu.Unlock()
		lifecycleSQL(t, e, `UPDATE host_observation SET payload = jsonb_set(payload, '{load,updatedAt}', to_jsonb($1::bigint)) WHERE id='cap-4cpu'`, staleAt)
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			if herr := (&runRecord{}).checkScriptHost(q, "cap-4cpu"); herr == nil || !strings.Contains(herr.Error(), "concurrency limit is unknown") {
				return fmt.Errorf("stale uncapped script handoff: err=%v, want concurrency limit is unknown", herr)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		// Now 5/6 active -> 7th run can start!
		if err := e.app.dispatchPass(e.ctx, true); err != nil {
			t.Fatalf("dispatch after free: %v", err)
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(host_id,'') FROM execution WHERE id=$1`, seventhID).Scan(&hostAssigned); err != nil {
			t.Fatal(err)
		}
		if hostAssigned != host {
			t.Fatalf("7th run host=%q after freeing slot, want %q", hostAssigned, host)
		}
	})
}
