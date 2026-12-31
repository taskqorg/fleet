package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/phaseadmission"
)

// The HTTP transport stands in for the coordinator. The queue, owner,
// SQLite journal, candidate launcher, unit and Chromium are the real code.
func browserZoomAdmissionSmoke(t *testing.T, candidate string) {
	dir := t.TempDir()
	noErr(t, os.Chmod(dir, 0o700))
	journalPath := filepath.Join(dir, "admission.sqlite")
	db, err := openHeavyCommandJournal(journalPath)
	noErr(t, err)
	defer db.Close()
	journal := heavyCommandJournal{path: journalPath, db: db, enabled: true}
	const host, execution = "browser-fixture", "zoom-smoke"
	seedPath := os.Getenv("FLEET_BROWSER_SMOKE_QUESTIONS_SEED")
	rawSeed, err := os.ReadFile(seedPath)
	noErr(t, err)
	seed, err := hex.DecodeString(string(rawSeed))
	noErr(t, err)
	if len(seed) != ed25519.SeedSize {
		t.Fatal("synthetic Questions zoom issuer unavailable")
	}
	signingKey := ed25519.NewKeyFromSeed(seed)
	clear(seed)
	clear(rawSeed)
	defer clear(signingKey)
	q := phaseadmission.Queue{Enabled: true}
	var mu sync.Mutex
	var siteAccess contract.BrowserAccessReply
	queued := make(chan phaseadmission.Key, 2)
	stopped := make(chan phaseadmission.Ticket, 2)
	allow := make(chan struct{}, 2)
	modeOverride := ""
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == contract.RouteBrowserAccess.Path {
			var req contract.BrowserAccessRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				http.Error(w, "bad browser access request", 400)
				return
			}
			access := siteAccess
			if req.Generation != nil {
				if str0(req.Generation) != str0(access.Generation) {
					http.Error(w, "revoked", 403)
					return
				}
				access.Production = nil
			}
			_ = json.NewEncoder(w).Encode(access)
			return
		}
		var req contract.HeavyCommandRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		reply := contract.HeavyCommandReply{Enabled: true, Work: []contract.HeavyCommandWork{}}
		now := time.Now()
		var key phaseadmission.Key
		if req.Ticket != nil {
			key = phaseadmission.Key{ID: req.Ticket.RequestId, Generation: uint64(req.Ticket.Generation)}
		}
		boundExecution := str0(req.ExecutionId)
		if req.ExecutionId == nil {
			boundExecution = "browser-readiness:" + key.ID
		}
		var err error
		switch req.Action {
		case "poll":
			if modeOverride != "" {
				fmt.Fprint(w, modeOverride)
				return
			}
		case "submit":
			if req.HostId != host || req.ExecutionId != nil && boundExecution != execution || len(req.Demands) != 1 ||
				req.Demands[0].HostId != host || req.Demands[0].Bytes != zoomBrowserMemory {
				http.Error(w, "unexpected admission binding", 400)
				return
			}
			err = q.Submit(phaseadmission.Request{Key: key, Execution: boundExecution, OriginHost: host,
				Continuation: str0(req.Continuation), Purpose: str0(req.Purpose),
				Hosts: map[string]phaseadmission.Demand{host: {Bytes: zoomBrowserMemory}}}, now)
			if err == nil {
				queued <- key
			}
		case "status":
			select {
			case <-allow:
				e := q.Next(now)
				if e == nil || e.Key != key {
					http.Error(w, "unexpected continuation", 409)
					return
				}
				ticket := phaseadmission.Ticket{Key: key, Round: e.Round}
				var prepared phaseadmission.HostResult
				prepared, err = journal.prepare(r.Context(), ticket, e.Hosts[host], time.Minute,
					func(map[phaseadmission.Ticket]string) (phaseadmission.Sample, error) {
						return phaseadmission.Sample{At: time.Now(), Free: zoomBrowserMemory, Ceiling: zoomBrowserMemory}, nil
					})
				if err == nil {
					err = q.Report(ticket, host, prepared, time.Now())
				}
			default:
			}
		case "confirm-questions-zoom":
			launch := req.QuestionsZoomLaunch
			if req.Ticket == nil || launch == nil || !launch.ValidBinding() {
				http.Error(w, "missing synthetic launch binding", 409)
				return
			}
			ticket := phaseadmission.Ticket{Key: key, Round: uint64(req.Ticket.Round)}
			if q.ClaimQuestionsZoom(phaseadmission.Ticket{Key: key, Round: ticket.Round + 1}, boundExecution, host, contract.QuestionsZoomPurpose) ||
				q.ClaimQuestionsZoom(ticket, boundExecution, host+"-other", contract.QuestionsZoomPurpose) {
				t.Error("Questions zoom grant accepted the wrong round or host")
			}
			var committed int
			err = db.QueryRow(`SELECT count(*) FROM heavy_command_reservation
				WHERE request_id=? AND generation=? AND round=? AND pid=? AND process_identity=?
				AND instr(scope, ?) = 1 AND state='start-intent' AND closing_at IS NULL`,
				key.ID, key.Generation, ticket.Round, launch.Pid, launch.Birth, zoomJournalPrefix+launch.Cgroup+"\n").Scan(&committed)
			if err != nil || committed != 1 || !q.ClaimQuestionsZoom(ticket, boundExecution, host, contract.QuestionsZoomPurpose) {
				http.Error(w, "synthetic grant or launch commit missing", 409)
				return
			}
			receipt := contract.QuestionsZoomReceipt{Ticket: *req.Ticket, Host: host, Execution: boundExecution,
				Launch: *launch, ExpiresAt: now.Add(contract.QuestionsZoomReceiptTTL).UnixMilli()}
			receipt.Signature = hex.EncodeToString(ed25519.Sign(signingKey, receipt.SigningMessage()))
			if q.ClaimQuestionsZoom(ticket, boundExecution, host, contract.QuestionsZoomPurpose) {
				t.Error("Questions zoom grant accepted a second confirmation")
			}
			public := signingKey.Public().(ed25519.PublicKey)
			other := *launch
			other.Challenge = sha([]byte("unrelated synthetic challenge"))
			deadline := now.Add(contract.QuestionsZoomReceiptTTL)
			slowClock := now.Add(-30 * time.Millisecond)
			if !validQuestionsZoomReceipt(receipt, *launch, public, now, deadline) ||
				!validQuestionsZoomReceipt(receipt, *launch, public, slowClock, deadline) ||
				validQuestionsZoomReceipt(receipt, other, public, now, deadline) ||
				validQuestionsZoomReceipt(receipt, *launch, public, deadline, deadline.Add(time.Millisecond)) ||
				validQuestionsZoomReceipt(receipt, *launch, public, slowClock, slowClock) {
				t.Error("Questions zoom verifier failed its fresh, clock lag, mismatched, expired or old challenge control")
			}
			reply.QuestionsZoomReceipt = &receipt
		case "stop":
			err = q.Stop(key, "fixture completion", now)
			if entry, ok := q.Command(key, boundExecution, host); ok && err == nil {
				stopped <- phaseadmission.Ticket{Key: key, Round: entry.Round}
			}
		default:
			http.Error(w, "unexpected admission action", 400)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		if entry, ok := q.Command(key, boundExecution, host); ok {
			reply.State, reply.Continuation = new(string(entry.State)), &entry.Continuation
			if entry.State == phaseadmission.Granted {
				reply.Work = append(reply.Work, contract.HeavyCommandWork{Action: "start",
					Ticket: contract.HeavyCommandTicket{RequestId: key.ID, Generation: int64(key.Generation), Round: int64(entry.Round)},
					Demand: contract.HeavyCommandDemand{HostId: host, Bytes: zoomBrowserMemory}})
			}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer gateway.Close()

	old := selfPath
	selfPath = candidate
	defer func() { selfPath = old }()
	pid := os.Getpid()
	rootID, err := identity(pid)
	noErr(t, err)
	owner, err := newLocalMCPOwner(&workerMCPStore{
		root: pid, rootID: rootID, groupsFile: filepath.Join(dir, "mcp_groups.jsonl"), groups: map[int]string{},
	}, execution)
	noErr(t, err)
	defer func() { _ = owner.close(); removeMCPOwnerDir(owner.dir) }()
	secret := filepath.Join(dir, "host")
	noErr(t, os.WriteFile(secret, []byte("invented-browser-fixture-not-a-secret"), 0o600))
	slice := os.Getenv("FLEET_BROWSER_SMOKE_SLICE")
	noErr(t, os.Mkdir(filepath.Join(dir, "spool"), 0o700))
	owner.heavyLocal = &heavyLocalBinding{
		Host: host, URL: gateway.URL, SecretFile: secret, Journal: journalPath, Slice: slice, ChromeBytes: zoomBrowserMemory,
		OutboxJournal: filepath.Join(dir, "journal.sqlite"), ReceiptDir: dir,
	}
	owner.readyOnce.Do(func() { close(owner.ready) })
	t.Setenv("FLEET_HEAVY_CONTROL", owner.socket)
	t.Setenv("FLEET_HEAVY_EXECUTOR", candidate)
	t.Setenv("TMPDIR", dir)

	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("X-DAM-Verification-Token") != browserTestToken {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<!doctype html><meta name=viewport content='width=device-width'><title>admitted</title><main>admitted</main>")
	}))
	defer page.Close()
	build, captures := filepath.Join(dir, "build"), filepath.Join(dir, "captures")
	if evidence := os.Getenv("FLEET_BROWSER_SMOKE_EVIDENCE"); evidence != "" {
		root := filepath.Join(evidence, "admitted")
		noErr(t, os.Mkdir(root, 0o700))
		build, captures = filepath.Join(root, "build"), filepath.Join(root, "captures")
	}
	noErr(t, os.Mkdir(build, 0o700))
	noErr(t, os.Mkdir(captures, 0o700))
	noErr(t, os.WriteFile(filepath.Join(build, "index.html"), []byte("<!doctype html><main>admitted</main>"), 0o600))
	cfg := M{"module": os.Getenv("FLEET_BROWSER_SMOKE_PLAYWRIGHT"), "captureDir": captures,
		"previewOrigins": []string{browserTestPreview}, "zoomReplaySocket": zoomReplaySocket(),
		"production": M{"origin": page.URL, "managed": true, "fleetReadOnly": true, "capture": true}}
	cmd := browserCommand(cfg, dir, false)
	access, err := browserPipe(browserTestAccess(page.URL))
	noErr(t, err)
	defer access.Close()
	cmd.ExtraFiles = []*os.File{access}
	in, err := cmd.StdinPipe()
	noErr(t, err)
	out, err := cmd.StdoutPipe()
	noErr(t, err)
	noErr(t, cmd.Start())
	defer func() { _ = in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	reader := bufio.NewReader(out)
	send := func(name string, args M) {
		_, err := fmt.Fprintln(in, enc(M{"id": 1, "method": "tools/call", "params": M{"name": name, "arguments": args}}))
		noErr(t, err)
	}
	read := func() string {
		line, err := reader.ReadString('\n')
		noErr(t, err)
		reply := decM(line)
		content := jArr(reply, "result", "content")
		if len(content) != 1 {
			t.Fatalf("admitted tool failed: %v", reply["error"])
		}
		return jStr(content[0], "text")
	}
	// Comparing active unit lists complements the journal: a premature
	// socket connection could start a unit without writing a launch row.
	activeUnits := func() string {
		cmd := newCmd("/usr/bin/systemctl", "")
		cmd.Args = append(cmd.Args, "list-units", "--state=activating,active", "--no-legend", "--plain", "fleet-browser-zoom-replay@*.service")
		out, err := boundedOutputContext(t.Context(), cmd, probeWait)
		noErr(t, err)
		return string(out)
	}
	initialUnits := activeUnits()
	hasNewActiveUnit := func() bool {
		for _, line := range strings.Split(activeUnits(), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 0 && !strings.Contains(initialUnits, fields[0]) {
				return true
			}
		}
		return false
	}
	grant := func(earlyResult <-chan string, before ...func()) phaseadmission.Key {
		select {
		case key := <-queued:
			var starts int
			noErr(t, db.QueryRow("SELECT count(*) FROM heavy_command_reservation WHERE request_id=? AND pid IS NOT NULL", key.ID).Scan(&starts))
			if starts != 0 || hasNewActiveUnit() {
				t.Fatal("unit started before the grant")
			}
			for _, check := range before {
				check()
			}
			allow <- struct{}{}
			return key
		case <-time.After(15 * time.Second):
			t.Fatal("no admission request from the browser")
			return phaseadmission.Key{}
		case detail := <-earlyResult:
			t.Fatalf("browser readiness returned before admission: %s", detail)
			return phaseadmission.Key{}
		}
	}
	settle := func(family string, key phaseadmission.Key, refused ...bool) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		var ticket phaseadmission.Ticket
		select {
		case ticket = <-stopped:
		case <-ctx.Done():
			t.Fatalf("%s: no stop request", family)
		}
		var scope string
		var pid, starts int
		noErr(t, db.QueryRow("SELECT count(*),coalesce(max(scope),''),coalesce(max(pid),0) FROM heavy_command_reservation WHERE request_id=?", key.ID).Scan(&starts, &scope, &pid))
		if ticket.Key != key || starts != 1 || (pid == 0) != (len(refused) > 0) || scope == "" {
			t.Fatalf("%s: expected one recorded launch on the original ticket", family)
		}
		for {
			ok, err := journal.release(ctx, ticket, func(launch heavyCommandLaunch) (bool, error) {
				if scope, ok := strings.CutPrefix(launch.Scope, "private-zoom:"); ok {
					return cleanZoomUnit(ctx, scope)
				}
				client := heavyCommandClient{slice: slice, journal: journal}
				return client.clean(ctx, ticket, launch.Scope)
			})
			noErr(t, err)
			if ok {
				mu.Lock()
				err := q.Report(ticket, host, phaseadmission.HostResult{Result: phaseadmission.Released}, time.Now())
				mu.Unlock()
				noErr(t, err)
				t.Logf("%s: waited, round %d, recorded launch PID %d (zero means no start), cleanup verified and reservation released", family, ticket.Round, pid)
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%s: cleanup unconfirmed", family)
			case <-time.After(100 * time.Millisecond):
			}
		}
	}

	send("zoom", M{"percent": 125})
	if !strings.Contains(read(), "configured") {
		t.Fatal("live zoom not configured")
	}
	send("navigate", M{"url": page.URL})
	live := grant(nil)
	if !strings.Contains(read(), "admitted") {
		t.Fatal("live page not reached")
	}
	send("evaluate", M{"expression": "[innerWidth, devicePixelRatio, visualViewport.scale]"})
	measurement := read()
	if !strings.Contains(measurement, "[1152,1.25,1]") {
		t.Fatal("live Chromium zoom did not measure 125%")
	}
	t.Logf("live zoom measurement: %s", measurement)
	send("screenshot", M{})
	line, err := reader.ReadString('\n')
	noErr(t, err)
	if !strings.Contains(jStr(decM(line), "error", "message"), "[capture-denied]") {
		t.Fatal("live fixture without a generation fence permitted site capture")
	}
	send("zoom_replay", M{"builds": []string{build}})
	var cancelled phaseadmission.Key
	select {
	case cancelled = <-queued:
	case <-time.After(15 * time.Second):
		t.Fatal("replay did not queue while the live zoom was open")
	}
	_, err = fmt.Fprintln(in, enc(M{"method": "notifications/cancelled", "params": M{"requestId": 1}}))
	noErr(t, err)
	if decM(read())["status"] != "failed" {
		t.Fatal("cancelled replay unexpectedly ran")
	}
	select {
	case ticket := <-stopped:
		if ticket.Key != cancelled || ticket.Round != 0 {
			t.Fatal("cancelled replay started a round")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("cancelled replay did not stop")
	}
	send("read", M{})
	if !strings.Contains(read(), "admitted") {
		t.Fatal("cancelling replay closed the live page")
	}
	t.Log("replay cancelled while queued behind the open live page; page remained readable")
	send("close", M{})
	read()
	settle("live zoom", live)

	send("zoom_replay", M{"builds": []string{build}})
	replay := grant(nil)
	if result := decM(read()); result["status"] != "replayed" ||
		jStr(result, "isolation", "hostLoopback") != "unreachable" ||
		len(jArr(result, "builds")) != 1 || jStr(jArr(result, "builds")[0], "reset") != "verified" {
		t.Fatal("admitted replay measurements or network isolation missing")
	}
	settle("zoom replay", replay)

	for _, raw := range []string{`{"work":[]}`, `{"enabled":true,"Enabled":false,"work":[]}`, `{"enabled":true,"enabled":false,"work":[]}`} {
		mu.Lock()
		modeOverride = raw
		mu.Unlock()
		send("zoom_replay", M{"builds": []string{build}})
		if result := decM(read()); result["status"] != "failed" || hasNewActiveUnit() {
			t.Fatalf("ambiguous or unavailable admission mode allowed replay to start: %s", raw)
		}
	}
	t.Log("unknown admission mode refused replay before creating a unit")

	mu.Lock()
	modeOverride = ""
	mu.Unlock()
	questionsRoot := filepath.Dir(captures)
	positive := browserQuestionsReplayFixture(t, filepath.Join(questionsRoot, "questions-clean"), false)
	negative := browserQuestionsReplayFixture(t, filepath.Join(questionsRoot, "questions-negative"), true)
	for _, args := range []M{
		{"profile": "questions-f3-v1", "builds": positive["builds"], "waitFor": "body"},
		{"profile": "questions-f3-v1", "builds": []string{build, t.TempDir()}},
	} {
		send("zoom_replay", args)
		if report := decM(read()); report["status"] != "refused" || hasNewActiveUnit() {
			t.Fatalf("invalid Questions input reached a unit: %s", enc(report))
		}
	}
	// A complete synthetic Questions request still needs the worker's signed
	// launch receipt. Build the same wire payload used by the normal adapter.
	var pair []M
	for _, directory := range positive["builds"].([]string) {
		files := M{}
		var replies []any
		for _, name := range []string{"index.html", "questions-fixture.json", "questions-pictures.json"} {
			raw, err := os.ReadFile(filepath.Join(directory, name))
			noErr(t, err)
			files[name] = base64.StdEncoding.EncodeToString(raw)
		}
		replies = []any{}
		if len(pair) == 1 {
			raw, err := os.ReadFile(filepath.Join(directory, "replay.json"))
			noErr(t, err)
			replies = jArr(decM(string(raw)), "replies")
		}
		pair = append(pair, M{"files": files, "replies": replies})
	}
	conn, err := net.DialTimeout("unix", zoomReplaySocket(), probeWait)
	noErr(t, err)
	noErr(t, conn.SetDeadline(time.Now().Add(probeWait)))
	_, err = fmt.Fprintln(conn, enc(M{"profile": contract.QuestionsZoomPurpose, "questions": pair, "probePort": 1}))
	noErr(t, err)
	refusal, readErr := bufio.NewReader(conn).ReadString('\n')
	noErr(t, conn.Close())
	noErr(t, readErr)
	if jStr(decM(refusal), "error") != "questions-replay-refused" {
		t.Fatalf("Questions worker failed to refuse an unadmitted client: %s", refusal)
	}
	deadline := time.Now().Add(probeWait)
	for hasNewActiveUnit() {
		if time.Now().After(deadline) {
			t.Fatal("unadmitted Questions unit remained active")
		}
		time.Sleep(100 * time.Millisecond)
	}

	send("zoom_replay", positive)
	clean := grant(nil)
	cleanReport := decM(read())
	settle("clean Questions replay", clean)
	browserCheckQuestionsReplay(t, questionsRoot, cleanReport, false)

	send("zoom_replay", negative)
	bad := grant(nil)
	badReport := decM(read())
	settle("Questions replay with CSP and decision refusals", bad)
	browserCheckQuestionsReplay(t, questionsRoot, badReport, true)

	startQuestions := func() phaseadmission.Key {
		send("zoom_replay", positive)
		ticket := grant(nil)
		deadline := time.Now().Add(probeWait)
		for {
			var launched int
			noErr(t, db.QueryRow("SELECT count(*) FROM heavy_command_reservation WHERE request_id=? AND pid IS NOT NULL", ticket.ID).Scan(&launched))
			if launched == 1 {
				return ticket
			}
			if time.Now().After(deadline) {
				t.Fatal("Questions unit launch was never recorded")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	interrupted := startQuestions()
	_, err = fmt.Fprintln(in, enc(M{"method": "notifications/cancelled", "params": M{"requestId": 1}}))
	noErr(t, err)
	if report := decM(read()); report["status"] != "failed" || report["reason"] != "questions-replay-cancelled" {
		t.Fatalf("cancelled Questions replay did not return its cancellation result: status=%v reason=%v", report["status"], report["reason"])
	}
	settle("Questions replay cancelled after launch", interrupted)
	disconnected := startQuestions()
	noErr(t, in.Close())
	if report := decM(read()); report["status"] != "failed" || report["reason"] != "questions-replay-cancelled" {
		t.Fatalf("disconnected Questions replay did not return its cancellation result: status=%v reason=%v", report["status"], report["reason"])
	}
	settle("Questions replay disconnected after launch", disconnected)
	browserSceneAdmissionSmoke(t, owner, dir, captures, grant, settle)
	t.Setenv("FLEET_HEAVY_CONTROL", "")
	browserPassiveAdmissionSmoke(t, dir, owner.heavyLocal, grant, settle, func(access contract.BrowserAccessReply) {
		mu.Lock()
		defer mu.Unlock()
		siteAccess = access
	})
}
