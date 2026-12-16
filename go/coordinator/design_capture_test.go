package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The simulator uses actual command, artifact and receipt state with no guest.
func TestDesignCaptureDispatchAuthorizationReplayAndReturn(t *testing.T) {
	e := openTestCoordinator(t, false)
	sql := func(query string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var project projectWriteResult
	e.opInto(t, "project_create", doc{"requestId": "design-capture-fixture", "id": "fleet", "content": doc{
		"settings":     doc{"id": "fleet", "name": "Fleet", "contextFiles": []string{"rules.md"}, "roles": doc{"designer": "codex-designer"}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented renderer fixture."}},
	}}, e.ownerHeaders(), &project)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Synthetic capture", "projectId": "fleet", "completionRequirements": doc{"visualImpact": "nonvisual"}}, e.ownerHeaders(), &task)
	const designerHost = "capture-designer"
	const originTraceID = "11111111111111111111111111111111"
	const originTraceparent = "00-" + originTraceID + "-2222222222222222-01"
	designerSecret := e.registerHost(t, designerHost)
	rendererSecret := e.registerHost(t, contract.DesignCaptureHost)
	var originExecutions []string
	var reportOriginReady func()
	turn := func(role string) (string, string) {
		sid, eid := newID(), newID()
		sql("INSERT INTO session (id,project_id,task_id,directed_by,payload) VALUES ($1,'fleet',$2,$3,$4)", sid, task.Id, testOwnerEmail, jsonBytes(doc{"role": role}))
		sql("INSERT INTO execution (id,kind,state,host_id,project_id,session_id,task_id,harness,started_at,data,observation,config_ref,profile_id,directed_by) VALUES ($1,'agent_run','running',$2,'fleet',$3,$4,'codex',now(),$5,'confirmed','{}','codex-designer',$6)", eid, designerHost, sid, task.Id, jsonBytes(doc{"agentConfig": doc{"id": "codex-designer"}, "traceparent": originTraceparent}), testOwnerEmail)
		if role == "designer" {
			originExecutions = append(originExecutions, eid)
			if reportOriginReady != nil {
				reportOriginReady()
			}
		}
		return sid, eid
	}
	_, eid := turn("designer")
	_, foreign := turn("worker")
	asset := func(owner, name, text string) string {
		id := newID()
		sql("INSERT INTO artifact (id,project_id,scope,content_hash,size,media_type,name,execution_id,state,role) VALUES ($1,'fleet','prod',$2,$3,'application/octet-stream',$4,$5,'stored','original')", id, sha256hex([]byte(text)), len(text), name, strPtr(owner))
		return id
	}
	base := asset("", "base.bundle", "invented bundle")
	overlay := asset(eid, "overlay.json", "invented overlay")
	fixture := asset(eid, "fixture.json", "invented fixture")
	foreignOverlay := asset(foreign, "overlay.json", "foreign overlay")
	runtime := contract.DesignCaptureRuntime{Node: "test", Chromium: "test", Playwright: "test", ImageSHA256: strings.Repeat("1", 64), FontSHA256: strings.Repeat("2", 64), LockSHA256: strings.Repeat("3", 64)}
	producer := contract.DesignCaptureProducer{Commit: strings.Repeat("4", 40), Version: "invented", Target: "linux-amd64"}
	cfg := designCaptureInstallation{Host: contract.DesignCaptureHost, BaseArtifact: base, Producer: producer, Runtime: runtime, LaunchSHA256: strings.Repeat("5", 64)}
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION", string(jsonBytes(cfg)))
	key := filepath.Join(t.TempDir(), "test-signer")
	seed := make([]byte, ed25519.SeedSize)
	if err := os.WriteFile(key, []byte(hex.EncodeToString(seed)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_DESIGN_CAPTURE_SIGNING_KEY_FILE", key)

	call := func(host, execution, action, request string, overlayID, fixtureID *string) (contract.DesignCaptureReply, error) {
		var result contract.DesignCaptureReply
		q := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + execution}
		if host != "" {
			q.host = &authHost{HostID: host, Holder: testOwnerEmail}
		}
		ctx := obs.WithRemote(e.ctx, "00-33333333333333333333333333333333-4444444444444444-01")
		err := e.app.store.Write(ctx, q, []string{GLOBAL}, func(q *Request) error {
			var err error
			result, err = designCapture(q, &contract.DesignCaptureRequest{Action: contract.DesignCaptureAction(action), RequestId: request, OverlayArtifactId: overlayID, FixtureArtifactId: fixtureID})
			return err
		})
		return result, err
	}
	reportOrigin := func(platform contract.Platform, caps []string) {
		t.Helper()
		code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: designerHost, Platform: platform, Version: ptr("signed-test"), Capabilities: caps,
			ActiveExecutions: originExecutions,
		}, map[string]string{"Authorization": "Bearer " + designerSecret})
		if code != 200 {
			t.Fatalf("test origin poll failed: %d %+v", code, reply)
		}
	}
	reportOriginReady = func() {
		var caps []string
		for _, execution := range originExecutions {
			caps = append(caps, contract.DesignCaptureStageCapability(execution))
		}
		reportOrigin(contract.PlatformLinux, caps)
	}
	t.Run("unsupported origin cannot reserve", func(t *testing.T) {
		for _, tc := range []struct {
			platform contract.Platform
			caps     []string
		}{
			{contract.PlatformDarwin, []string{contract.DesignCaptureStageCapability(eid)}},
			{contract.PlatformLinux, []string{"design-capture-stage-linux-v1"}},
			{contract.PlatformLinux, []string{contract.DesignCaptureStageCapability(foreign)}},
		} {
			reportOrigin(tc.platform, tc.caps)
			_, err := call(designerHost, eid, "start", "first", &overlay, &fixture)
			if err == nil || !strings.Contains(err.Error(), "Linux capture staging capability") {
				t.Fatalf("unsupported origin was admitted: %s %v", tc.platform, err)
			}
			var count int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
				(SELECT count(*) FROM execution WHERE id=$1) +
				(SELECT count(*) FROM command WHERE id=$1)`, designCaptureJobID(eid)).Scan(&count); err != nil || count != 0 {
				t.Fatalf("unsupported origin left a job or command: %d %v", count, err)
			}
		}
	})
	t.Run("a different host cannot attest for an incapable designer", func(t *testing.T) {
		reportOrigin(contract.PlatformLinux, []string{"script"})
		caps := []string{contract.DesignCaptureStageCapability(eid)}
		code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
			HostId: contract.DesignCaptureHost, Platform: contract.PlatformLinux, Version: ptr("signed-test"), Capabilities: caps,
		}, map[string]string{"Authorization": "Bearer " + rendererSecret})
		if code != 200 {
			t.Fatalf("renderer test poll: %d %+v", code, reply)
		}
		_, err := call(designerHost, eid, "start", "first", &overlay, &fixture)
		if err == nil || !strings.Contains(err.Error(), "Linux capture staging capability") {
			t.Fatalf("renderer readiness substituted for the incapable origin: %v", err)
		}
		var jobCount int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM command WHERE id=$1", designCaptureJobID(eid)).Scan(&jobCount); err != nil || jobCount != 0 {
			t.Fatalf("incapable origin left a command: %d %v", jobCount, err)
		}
	})

	reportOriginReady()
	for _, bad := range []struct{ host, turn, input string }{
		{"", eid, overlay}, {"wrong-host", eid, overlay}, {designerHost, foreign, overlay}, {designerHost, eid, foreignOverlay},
	} {
		if _, err := call(bad.host, bad.turn, "start", "first", &bad.input, &fixture); err == nil {
			t.Fatalf("accepted unauthorized capture: %+v", bad)
		}
	}
	startCommand := newID()
	sql("INSERT INTO command (id,execution_id,host_id,project_id,kind,status,payload,handed_out) VALUES ($1,$2,$3,'fleet','start','started','{}',true)",
		startCommand, eid, designerHost)
	httpCode, rpc := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
		HostId: designerHost, CommandId: startCommand, ExecutionId: &eid,
		Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
			"name": "design_capture", "arguments": doc{"action": "status", "requestId": "first"},
		}}),
	}, map[string]string{"Authorization": "Bearer " + designerSecret})
	if httpCode != 200 || !strings.Contains(string(jsonBytes(rpc)), "configured") {
		t.Fatalf("authenticated designer MCP status did not reach the fixed operation: %d %+v", httpCode, rpc)
	}

	start, err := call(designerHost, eid, "start", "first", &overlay, &fixture)
	if err != nil || start.State != "preparing" {
		t.Fatalf("start = %+v, %v", start, err)
	}
	replay, err := call(designerHost, eid, "start", "first", &overlay, &fixture)
	if err != nil || replay.JobId != start.JobId {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	if _, err := call(designerHost, eid, "start", "changed", &overlay, &fixture); err == nil {
		t.Fatal("request replay changed identity")
	}
	if _, err := call(designerHost, eid, "start", "first", &fixture, &fixture); err == nil {
		t.Fatal("request replay changed inputs")
	}

	without, _, err := e.app.pollReadyCommands(e.ctx, contract.DesignCaptureHost, []string{"script"})
	if err != nil || len(without) != 0 {
		t.Fatalf("unready broker received work: %v %v", len(without), err)
	}
	caps := []string{"script", contract.DesignCaptureCapability}
	t.Run("withdrawn destination capability keeps the same unclaimed job", func(t *testing.T) {
		reportOrigin(contract.PlatformLinux, []string{"script"})
		reportOrigin(contract.PlatformLinux, []string{"script"})
		commands, _, err := e.app.pollReadyCommands(e.ctx, contract.DesignCaptureHost, caps)
		if err != nil || len(commands) != 0 {
			t.Fatalf("unavailable destination obtained a permit: %d %v", len(commands), err)
		}
		var handed bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE id=$1", start.JobId).Scan(&handed); err != nil || handed {
			t.Fatalf("unavailable destination claimed the durable job: %v %v", handed, err)
		}
		reportOriginReady()
	})
	t.Run("a stale distinct origin report cannot authorize dispatch", func(t *testing.T) {
		sql("UPDATE host_observation SET last_seen_at=now()-interval '2 minutes' WHERE id=$1", designerHost)
		// An authenticated malformed poll updates generic liveness and poll
		// health, but it supplies no new execution-bound capture evidence.
		code, _ := e.callJSON(t, "POST", contract.RoutePoll.Path, doc{"hostId": designerHost, "platform": 123},
			map[string]string{"Authorization": "Bearer " + designerSecret})
		if code != 400 {
			t.Fatalf("malformed liveness poll returned %d", code)
		}
		commands, _, err := e.app.pollReadyCommands(e.ctx, contract.DesignCaptureHost, caps)
		if err != nil || len(commands) != 0 {
			t.Fatalf("stale origin obtained a permit: %d %v", len(commands), err)
		}
		var handed bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE id=$1", start.JobId).Scan(&handed); err != nil || handed {
			t.Fatalf("stale origin claimed the durable job: %v %v", handed, err)
		}
		// A changed poll is persisted immediately even when the heartbeat
		// normally coalesces repeated identical reports.
		reportOrigin(contract.PlatformLinux, []string{"script"})
		reportOriginReady()
	})
	t.Run("delayed ordinary poll cannot undo a newer withdrawal", func(t *testing.T) {
		reportOriginReady()
		t0 := time.Now().Add(-31 * time.Second).Truncate(time.Millisecond)
		sql("UPDATE host_observation SET last_seen_at=$2 WHERE id=$1", designerHost, t0)
		e.app.pollMu.Lock()
		e.app.heartbeatOf(designerHost).lastPersistedAt = t0.UnixMilli()
		e.app.pollMu.Unlock()

		// Pause the older authenticated poll at its browser project lookup,
		// after it takes the observation timestamp and before it locks the host.
		blocked, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		oldPool := e.app.store.readPool
		cfg := oldPool.Config()
		cfg.ConnConfig.Tracer = capturePollReadBarrier{signal: sync.OnceFunc(func() { close(blocked) }), resume: resume}
		pool, err := pgxpool.NewWithConfig(e.ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		e.app.store.readPool = pool
		olderDone := make(chan struct{})
		defer func() {
			release()
			<-olderDone
			e.app.store.readPool = oldPool
			pool.Close()
		}()

		var olderCode int
		go func() {
			defer close(olderDone)
			var activeCaps []string
			for _, execution := range originExecutions {
				activeCaps = append(activeCaps, contract.DesignCaptureStageCapability(execution))
			}
			olderCode, _ = e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
				HostId: designerHost, Platform: contract.PlatformLinux, Version: ptr("signed-test"),
				Capabilities: activeCaps, ActiveExecutions: originExecutions,
			}, map[string]string{"Authorization": "Bearer " + designerSecret})
		}()
		select {
		case <-blocked:
		case <-time.After(3 * time.Second):
			t.Fatal("older positive poll did not reach the pre-lock barrier")
		}
		// Ensure the two observations have distinct millisecond timestamps.
		time.Sleep(time.Millisecond)
		code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path+"?wait=1ms", contract.PollRequest{
			HostId: designerHost, Platform: contract.PlatformLinux, Version: ptr("signed-test"),
			Capabilities: []string{"script"}, ActiveExecutions: originExecutions, BrowserProductionReady: ptr(true),
		}, map[string]string{"Authorization": "Bearer " + designerSecret})
		if code != 200 {
			t.Fatalf("newer withdrawal poll failed: %d %+v", code, reply)
		}
		var withdrawalAt time.Time
		var positive bool
		err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT last_seen_at, payload->'capabilities' ? $2
			FROM host_observation WHERE id=$1`, designerHost, contract.DesignCaptureStageCapability(eid)).Scan(&withdrawalAt, &positive)
		if err != nil || positive || !withdrawalAt.After(t0) {
			t.Fatalf("withdrawal did not commit before releasing older poll: %v %v %v", withdrawalAt, positive, err)
		}
		release()
		select {
		case <-olderDone:
			if olderCode != 200 {
				t.Fatalf("delayed positive poll returned %d", olderCode)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("delayed positive poll did not finish")
		}

		// At t33, both reports are recent. Denial must follow from the
		// persisted withdrawal, rather than expiry of the old report.
		commands, _, err := e.app.pollReadyCommands(e.ctx, contract.DesignCaptureHost, caps)
		if err != nil || len(commands) != 0 {
			t.Fatalf("delayed ordinary poll restored withdrawn capture authority: %d %v", len(commands), err)
		}
		var handed bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT handed_out FROM command WHERE id=$1", start.JobId).Scan(&handed); err != nil || handed {
			t.Fatalf("withdrawn capture was claimed at t33: %v %v", handed, err)
		}
		var persistedAt time.Time
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT last_seen_at FROM host_observation WHERE id=$1", designerHost).Scan(&persistedAt); err != nil || !persistedAt.Equal(withdrawalAt) {
			t.Fatalf("delayed poll replaced the t32 observation: %v instead of %v: %v", persistedAt, withdrawalAt, err)
		}
		reportOriginReady()
	})
	t.Run("identical capture poll stays fresh past the ordinary flush window", func(t *testing.T) {
		ordinaryPoll := func() {
			t.Helper()
			code, reply := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
				HostId: contract.DesignCaptureHost, Platform: contract.PlatformLinux, Version: ptr("signed-test"),
				Capabilities: []string{"script", contract.DesignCaptureStageCapability("not-an-execution")},
			}, map[string]string{"Authorization": "Bearer " + rendererSecret})
			if code != 200 {
				t.Fatalf("ordinary poll: %d %+v", code, reply)
			}
		}
		lastSeen := func(host string) time.Time {
			t.Helper()
			var seen time.Time
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT last_seen_at FROM host_observation WHERE id=$1", host).Scan(&seen); err != nil {
				t.Fatal(err)
			}
			return seen
		}

		// Persist t=0 through the real authenticated poll route. Normalize the
		// test clock by aging both persisted and coalescer timestamps by 25s.
		reportOriginReady()
		ordinaryPoll()
		t0 := time.Now().Add(-25 * time.Second).Truncate(time.Millisecond)
		for _, host := range []string{designerHost, contract.DesignCaptureHost} {
			sql("UPDATE host_observation SET last_seen_at=$2 WHERE id=$1", host, t0)
			e.app.pollMu.Lock()
			e.app.heartbeatOf(host).lastPersistedAt = t0.UnixMilli()
			e.app.pollMu.Unlock()
		}

		// At t=25, both poll bodies are identical. Only the execution-bound
		// capture report must persist before the regular 30s flush deadline.
		reportOriginReady()
		ordinaryPoll()
		reported := lastSeen(designerHost)
		e.app.pollMu.Lock()
		ordinaryFlushAt := e.app.heartbeatOf(designerHost).lastPersistedAt
		e.app.pollMu.Unlock()
		if ordinaryFlushAt != t0.UnixMilli() {
			t.Fatalf("capture-only refresh postponed the ordinary host/store heartbeat: %d", ordinaryFlushAt)
		}
		if ordinary := lastSeen(contract.DesignCaptureHost); !ordinary.Equal(t0) {
			t.Fatalf("ordinary identical poll bypassed coalescing: %v, want %v", ordinary, t0)
		}

		// Advance authorization to t=35 without sleeping by shifting the
		// recorded proof's timestamp another 10s. The cutoff stays real.
		sql("UPDATE host_observation SET last_seen_at=last_seen_at-interval '10 seconds' WHERE id=$1", designerHost)
		commands, _, err := e.app.pollReadyCommands(e.ctx, contract.DesignCaptureHost, caps)
		if err != nil || len(commands) != 1 || commands[0].Script == nil || commands[0].Script.ExecutionId != start.JobId {
			t.Fatalf("fresh t=25 origin report did not authorize the t=35 dispatch: %d %v", len(commands), err)
		}
		if reported.Sub(t0) < 25*time.Second {
			t.Fatalf("identical capture poll did not persist a new timestamp: %v", reported)
		}
		reportOriginReady()
	})
	// Add an extension at each open level of the stored script command.
	sql(`UPDATE command SET payload = payload || '{"testEnvelopeExtension":{"value":"envelope"}}'::jsonb
		|| jsonb_build_object('payload', (payload->'payload') || '{"testPayloadExtension":{"value":"payload"}}'::jsonb)
		WHERE id=$1`, start.JobId)
	stored := func() string {
		t.Helper()
		var raw string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT payload::text FROM command WHERE id=$1", start.JobId).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, `"designCapturePermit"`) {
			t.Fatal("permit was persisted in the command row")
		}
		return raw
	}
	original := stored()
	poll := func() contract.Command {
		t.Helper()
		code, body := e.post(t, contract.RoutePoll.Path, jsonBytes(contract.PollRequest{
			HostId: contract.DesignCaptureHost, Platform: contract.PlatformLinux, Version: ptr("signed-test"), Capabilities: caps,
		}), map[string]string{"Authorization": "Bearer " + rendererSecret, "Content-Type": "application/json"})
		var reply contract.PollReply
		if code != http.StatusOK || json.Unmarshal([]byte(body), &reply) != nil || len(reply.Commands) != 1 ||
			reply.Commands[0].Script == nil || reply.Commands[0].Script.Payload == nil {
			t.Fatalf("invalid fixed host HTTP poll reply: HTTP %d, %d commands", code, len(reply.Commands))
		}
		return reply.Commands[0]
	}
	first := poll()
	if trace, _, ok := obs.ParseTraceparent(deref(first.Traceparent())); !ok || trace != originTraceID {
		t.Fatalf("capture command trace = %q, want originating run trace", trace)
	}
	var p contract.DesignCaptureCommand
	var permit contract.DesignCapturePermit
	raw := first.Script.Payload.Rest
	if json.Unmarshal(raw["designCapture"], &p) != nil {
		t.Fatal("missing job in HTTP poll reply")
	}
	if json.Unmarshal(raw["designCapturePermit"], &permit) != nil {
		t.Fatal("missing or malformed signed permit in HTTP poll reply")
	}
	signature, _ := hex.DecodeString(permit.Signature)
	if permit.ExpiresAt <= time.Now().Unix() || permit.InstallationSHA256 != p.InstallationDigest() ||
		!ed25519.Verify(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey), p.Request.PermitMessage(permit.ExpiresAt, p.InstallationDigest()), signature) {
		t.Fatal("invalid per-job permit")
	}
	if p.OriginHost != designerHost || deref(first.Script.HostId) != contract.DesignCaptureHost || p.Request.Execution != eid || p.Request.Job != start.JobId || p.Request.BaseSHA256 != sha256hex([]byte("invented bundle")) {
		t.Fatalf("invalid job identity: %+v", p.Request)
	}
	cached := func() contract.Command {
		t.Helper()
		pollPrepared.mu.Lock()
		entry := pollPrepared.m[contract.DesignCaptureHost].entries[start.JobId]
		pollPrepared.mu.Unlock()
		cmd := entry.cmd
		if len(cmd.Raw) == 0 || strings.Contains(string(cmd.Raw), `"designCapturePermit"`) || cmd.Script == nil ||
			cmd.Script.Payload == nil || cmd.Script.Payload.Rest["designCapturePermit"] != nil {
			t.Fatal("prepared cache did not retain the original permit-free command")
		}
		return cmd
	}
	cacheOriginal := cached()
	var wire, cache doc
	if json.Unmarshal(first.Raw, &wire) != nil || json.Unmarshal(cacheOriginal.Raw, &cache) != nil {
		t.Fatal("could not decode wire and cached command envelopes")
	}
	delete(mapOf(wire["payload"]), "designCapturePermit")
	if string(jsonBytes(wire)) != string(jsonBytes(cache)) || first.Script.Rest["testEnvelopeExtension"] == nil ||
		first.Script.Payload.Rest["testPayloadExtension"] == nil {
		t.Fatal("HTTP poll changed command fields beyond adding the permit")
	}
	if second := poll(); string(second.Raw) != string(first.Raw) {
		t.Fatal("HTTP poll replay changed the signed command")
	}
	if string(cached().Raw) != string(cacheOriginal.Raw) || stored() != original {
		t.Fatal("HTTP poll replay changed the cached or persisted original")
	}

	receipt := func(status contract.ReceiptStatus, artifacts []string) error {
		q := &Request{app: e.app, host: &authHost{HostID: contract.DesignCaptureHost, Holder: testOwnerEmail}}
		return e.app.store.Write(e.ctx, q, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			_, _, err := e.app.statusReceiptIn(q, &contract.Receipt{HostId: contract.DesignCaptureHost, ExecutionId: start.JobId, CommandId: start.JobId, Status: status, Artifacts: artifacts}, []string{GLOBAL, DISPATCH})
			return err
		})
	}
	if err := receipt(contract.ReceiptStatusStarted, nil); err != nil {
		t.Fatal(err)
	}
	asset(foreign, "receipt.json", "foreign receipt")
	asset(foreign, "capture.tar", "foreign archive")
	if pending, err := call(designerHost, eid, "stage", "first", nil, nil); err != nil || pending.Result != nil {
		t.Fatalf("foreign job artifacts were accepted: %+v %v", pending, err)
	}
	rid := asset(start.JobId, "receipt.json", "invented measured receipt")
	aid := asset(start.JobId, "capture.tar", "invented archive")
	if err := receipt(contract.ReceiptStatusCompleted, []string{"receipt.json", "capture.tar"}); err != nil {
		t.Fatal(err)
	}
	staged, err := call(designerHost, eid, "stage", "first", nil, nil)
	if err != nil || string(staged.Result["receiptArtifact"]) != string(jsonBytes(rid)) || string(staged.Result["captureArtifact"]) != string(jsonBytes(aid)) {
		t.Fatalf("stage grant: %+v %v", staged, err)
	}

	// Use a real presigned store URL in the read ordering checks.
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Amz-Signature") == "" || filepath.Base(r.URL.Path) != sha256hex([]byte("invented archive")) {
			http.Error(w, "missing exact grant", 403)
			return
		}
		_, _ = io.WriteString(w, "invented archive")
	}))
	t.Cleanup(store.Close)
	savedSecrets := storeSecretsDir
	storeSecretsDir = t.TempDir()
	t.Cleanup(func() { storeSecretsDir = savedSecrets })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "capture-store.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0600); err != nil {
		t.Fatal(err)
	}
	sql("INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ('capture-store',$1,'fleet',$2,'reachable')", designerHost, store.URL)
	sql("INSERT INTO artifact_copy (artifact_id,store_id,project_id,state) VALUES ($1,'capture-store','fleet','verified')", aid)
	transportView := func(command *string) (int, contract.ArtifactView) {
		code, reply := e.callJSON(t, "POST", contract.RouteArtifactsGet.Path, contract.HostArtifactGetRequest{
			HostId: designerHost, ExecutionId: &eid, CommandId: command, ArtifactId: aid,
		}, map[string]string{"Authorization": "Bearer " + designerSecret})
		var view contract.ArtifactView
		_ = json.Unmarshal(jsonBytes(reply), &view)
		return code, view
	}
	transport := func(command *string) int {
		code, _ := transportView(command)
		return code
	}
	if code := transport(nil); code != 403 {
		t.Fatalf("generic artifact GET bypassed the capture mediator: %d", code)
	}
	if code, _ := e.callJSON(t, "GET", "/api/results/"+aid, nil, e.ownerHeaders()); code != 403 {
		t.Fatalf("project result view exposed private capture transport: %d", code)
	}
	if code, view := transportView(&startCommand); code != 200 || view.Url == nil {
		t.Fatalf("mediator rejected a current verified execution: %d %+v", code, view)
	}
	t.Run("child stop and membership revoke order the read grant", func(t *testing.T) {
		member := "capture-order-member@example.invalid"
		sql("INSERT INTO person(email,name,roles) VALUES ($1,'Synthetic grant member',ARRAY['operator'])", member)
		people := map[string]*Person{member: {Email: member, Name: "Synthetic grant member", Roles: []string{"operator"}}}
		for _, person := range e.app.peopleSnapshot().list() {
			people[person.Email] = person
		}
		e.app.publishPeople(people)
		// Keep the member's project access entirely in the initial definition row.
		sql("UPDATE execution SET directed_by=$2,data=jsonb_set(data,'{directedBy}',to_jsonb($2::text)) WHERE id=$1", eid, member)
		defer sql("UPDATE execution SET directed_by=$2,data=jsonb_set(data,'{directedBy}',to_jsonb($2::text)) WHERE id=$1", eid, testOwnerEmail)
		revokeMembership := func(q *Request) error {
			row, err := q.db().DefProjectAccess(q.ctx(), "fleet")
			if err != nil {
				return err
			}
			_, err = projectInitialRevokeOf(q, "fleet", row.AccessVersion)
			return err
		}
		stopChild := func(q *Request) error {
			_, err := requestExecutionStop(q, start.JobId, false)
			return err
		}
		for _, tc := range []struct {
			name   string
			revoke func(*Request) error
		}{{"child stop", stopChild}, {"membership revoke", revokeMembership}} {
			t.Run(tc.name, func(t *testing.T) {
				reset := func() {
					sql("UPDATE definition SET initial_member=$1,initial_member_revoked_at=NULL WHERE kind='project' AND id='fleet'", member)
					sql("UPDATE execution SET data=data-'stopRequested' WHERE id=$1", start.JobId)
				}
				reset()
				// Revoke-first: prove the real host GET blocks on this transaction.
				started, revokeCommitted, release := holdCaptureTestTx(t, e, tc.revoke)
				select {
				case <-started:
				case err := <-revokeCommitted:
					t.Fatalf("revoke did not acquire its lock: %v", err)
				}
				revokePID := release.pid
				get := make(chan int, 1)
				go func() { get <- transport(&startCommand) }()
				waitCaptureTestBlocker(t, e, revokePID)
				release.commit()
				if err := <-revokeCommitted; err != nil {
					t.Fatal(err)
				}
				if code := <-get; code != 403 {
					t.Fatalf("revocation committed first, GET = %d", code)
				}
				reset()

				// Grant-first: hold the real authority and presign locks until
				// the competing revocation waits, then consume the granted URL.
				var signed string
				grant := func(q *Request) error {
					a := &Artifact{ID: aid, ExecutionID: &start.JobId, State: "stored"}
					if _, err := captureTransportAuthority(q, designerHost, eid, startCommand, a); err != nil {
						return err
					}
					view, err := artifactView(context.WithValue(withTx(q), captureReadKey{}, aid), q.app, aid, designerHost)
					signed = deref(view.Url)
					return err
				}
				started, grantCommitted, release := holdCaptureTestTx(t, e, grant)
				select {
				case <-started:
				case err := <-grantCommitted:
					t.Fatalf("grant did not acquire its locks: %v", err)
				}
				stopped := make(chan error, 1)
				go func() { stopped <- e.app.store.Write(e.ctx, nil, nil, tc.revoke) }()
				waitCaptureTestBlocker(t, e, release.pid)
				release.commit()
				if err := <-grantCommitted; err != nil {
					t.Fatal(err)
				}
				if err := <-stopped; err != nil {
					t.Fatal(err)
				}
				resp, err := store.Client().Get(signed)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				raw, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != 200 || string(raw) != "invented archive" {
					t.Fatalf("grant committed first, read = %d %q %v", resp.StatusCode, raw, err)
				}
				reset()
			})
		}
	})

	if _, err := call(designerHost, eid, "cancel", "first", nil, nil); err != nil {
		t.Fatal(err)
	}
	if code := transport(&startCommand); code != 403 {
		t.Fatalf("cancellation before mediated download did not fence release: %d", code)
	}
	if revoked, err := call(designerHost, eid, "stage", "first", nil, nil); err != nil || revoked.Result != nil || revoked.State != "cancelled" {
		t.Fatalf("completed job revoke released outputs: %+v %v", revoked, err)
	}
	t.Run("protected capture failure retains safe linked evidence", func(t *testing.T) {
		for _, tc := range []struct{ tail, want, step, detail, diag string }{
			{"executor: fixed Fleet design capture failed: toolchain\n", `"toolchain"`, "", "", ""},
			{"executor: fixed Fleet design capture failed: invented private diagnostic\n", "", "", "", ""},
			{"executor: fixed Fleet design capture broker failed or unavailable\n", "", "", "", ""},
			{"executor: fixed Fleet design capture broker: read_response_header (invented private response)\n", "", "", "", ""},
			{"executor: fixed Fleet design capture broker: read_response_header (eof)\n", "", "read_response_header", "eof", ""},
			{"executor: fixed Fleet design capture broker: broker_result (toolchain)\n", `"toolchain"`, "broker_result", "toolchain", ""},
			{"designer exit 1\nboom: invented designer error line\nexecutor: fixed Fleet design capture broker: broker_result (guest_failed)\n",
				`"guest_failed"`, "broker_result", "guest_failed", "designer exit 1\nboom: invented designer error line"},
		} {
			session, owner := turn("designer")
			overlay := asset(owner, "overlay.json", "fixture overlay")
			fixture := asset(owner, "fixture.json", "fixture response")
			failed, err := call(designerHost, owner, "start", "failure", &overlay, &fixture)
			if err != nil {
				t.Fatal(err)
			}
			headers := map[string]string{"Authorization": "Bearer " + rendererSecret}
			closed := contract.HostEvent{Id: failed.JobId + "-1", Seq: 1, Type: "process.closed",
				Data: jsonBytes(contract.ProcessClosed{ExitCode: ptr(int64(1)), StderrTail: &tc.tail, CleanupUnknown: tc.step == "read_response_header"})}
			receipt := contract.Receipt{
				HostId: contract.DesignCaptureHost, ExecutionId: failed.JobId, CommandId: failed.JobId, Status: contract.ReceiptStatusFailed,
				ProcessClosed: &closed,
			}
			for range 2 {
				code, reply := e.callJSON(t, "POST", contract.RouteReceipts.Path, receipt, headers)
				if code != 200 {
					t.Fatalf("renderer receipt: %d %+v", code, reply)
				}
			}
			if tc.step == "read_response_header" {
				code, reply := e.callJSON(t, "POST", contract.RouteEvents.Path, contract.HostEvents{
					HostId: contract.DesignCaptureHost, ExecutionId: failed.JobId, Events: []contract.HostEvent{{
						Id: "later-cleanup", Seq: 2, Type: string(contract.FleetEventTypeScriptPersonalCleanup),
						Data: jsonBytes(contract.ScriptPersonalCleanup{CollectionFailed: new(true)}),
					}},
				}, headers)
				if code != 200 {
					t.Fatalf("late cleanup event: %d %+v", code, reply)
				}
			}
			cause := "design-capture-broker:" + failed.JobId
			if tc.step != "" {
				var result contract.ProblemGetReply
				e.opInto(t, "problem_get", doc{"cause": cause}, e.ownerHeaders(), &result)
				got := result.Problem
				wantData := map[string]string{"cause": cause, "source": "design-capture-broker", "taskId": task.Id,
					"executionId": owner, "captureExecutionId": failed.JobId, "sessionId": session, "traceId": originTraceID,
					"failureStep": tc.step, "failureDetail": tc.detail}
				wantText := strings.TrimSpace(strings.TrimPrefix(tc.tail, "executor: "))
				if tc.diag != "" {
					wantData["diagnostic"] = tc.diag
					wantText = "fixed Fleet design capture broker: broker_result (guest_failed)\n" + tc.diag
				}
				var data map[string]string
				if json.Unmarshal(got.Data, &data) != nil || !maps.Equal(data, wantData) ||
					deref(got.ProjectId) != "fleet" || got.Code == "" || got.Count != 1 ||
					got.Text != wantText {
					t.Fatalf("wrong linked capture Problem: %+v, data %s", got, got.Data)
				}
			}
			for _, action := range []string{"status", "stage"} {
				got, err := call(designerHost, owner, action, "failure", nil, nil)
				if err != nil || got.State != "failed" || string(got.Result["failurePhase"]) != tc.want || len(got.Result) > map[bool]int{false: 1, true: 2}[tc.diag != ""] ||
					tc.diag != "" && !strings.Contains(string(got.Result["failureDiagnostic"]), "boom: invented designer error line") {
					t.Fatalf("%s returned %+v, %v. Want failed and phase %q", action, got, err, tc.want)
				}
				if _, err := call("wrong-host", owner, action, "failure", nil, nil); err == nil {
					t.Fatalf("unauthorized %s read capture failure", action)
				}
			}
		}
		var count int
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM problem WHERE source = 'design-capture-broker'").Scan(&count); err != nil || count != 3 {
			t.Fatalf("expected Problems only for the three classified failures: count %d, err %v", count, err)
		}
	})
	_, next := turn("designer")
	nextOverlay := asset(next, "overlay.json", "next overlay")
	nextFixture := asset(next, "fixture.json", "next fixture")
	stopping, err := call(designerHost, next, "start", "cancel-test", &nextOverlay, &nextFixture)
	if err != nil {
		t.Fatal(err)
	}
	_, err = call(designerHost, next, "cancel", "cancel-test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	final, err := call(designerHost, next, "stage", "cancel-test", nil, nil)
	if err != nil || final.JobId != stopping.JobId || final.Result != nil || final.State != "cancelled" {
		t.Fatalf("cancel released outputs: %+v %v", final, err)
	}

	_, parent := turn("designer")
	parentOverlay := asset(parent, "overlay.json", "parent overlay")
	parentFixture := asset(parent, "fixture.json", "parent fixture")
	child, err := call(designerHost, parent, "start", "parent-stop", &parentOverlay, &parentFixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Write(e.ctx, &Request{app: e.app}, []string{GLOBAL}, func(q *Request) error {
		if _, err := requestExecutionStop(q, parent, false); err != nil {
			return err
		}
		job, err := getExecution(q, child.JobId)
		if err != nil {
			return err
		}
		if !isTrue(job.StopRequested) {
			t.Fatal("designer stop did not fence its capture")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(designerHost, parent, "stage", "parent-stop", nil, nil); err == nil {
		t.Fatal("stopped parent staged a capture")
	}

	for _, kind := range []string{"paused task", "role revoked", "origin director revoked", "origin host changed", "expired while broker unavailable"} {
		t.Run(kind, func(t *testing.T) {
			sid, execution := turn("designer")
			overlay := asset(execution, "overlay.json", "bound overlay")
			fixture := asset(execution, "fixture.json", "bound fixture")
			job, err := call(designerHost, execution, "start", "handoff-check", &overlay, &fixture)
			if err != nil {
				t.Fatal(err)
			}
			hostCaps := caps
			switch kind {
			case "paused task":
				sql("UPDATE task SET state='paused' WHERE id=$1", task.Id)
				defer sql("UPDATE task SET state='queued' WHERE id=$1", task.Id)
			case "role revoked":
				sql("UPDATE session SET payload=jsonb_set(payload,'{role}','\"worker\"') WHERE id=$1", sid)
			case "origin director revoked":
				sql("UPDATE execution SET directed_by=$2,data=jsonb_set(data,'{directedBy}',to_jsonb($2::text)) WHERE id=$1",
					execution, "former-director@example.invalid")
			case "origin host changed":
				sql("UPDATE execution SET host_id=$2 WHERE id=$1", execution, contract.DesignCaptureHost)
				code, _ := e.callJSON(t, "POST", contract.RoutePoll.Path, contract.PollRequest{
					HostId: contract.DesignCaptureHost, Platform: contract.PlatformLinux, Version: ptr("signed-test"),
					Capabilities: []string{contract.DesignCaptureStageCapability(execution)},
				}, map[string]string{"Authorization": "Bearer " + rendererSecret})
				if code != 200 {
					t.Fatalf("replacement host poll returned %d", code)
				}
			case "expired while broker unavailable":
				sql("UPDATE command SET payload=jsonb_set(payload,'{payload,permitExpiresAt}','0') WHERE id=$1", job.JobId)
				hostCaps = []string{"script"}
			}
			commands, _, err := e.app.pollReadyCommands(e.ctx, contract.DesignCaptureHost, hostCaps)
			if err != nil {
				t.Fatal(err)
			}
			for _, command := range commands {
				if command.Script != nil {
					t.Fatal("stale capture was handed out")
				}
			}
			var state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text FROM execution WHERE id=$1", job.JobId).Scan(&state); err != nil || state != "cancelled" {
				t.Fatalf("stale capture did not settle: %q %v", state, err)
			}
		})
	}

	// Start through native MCP as a non-owner whose only project authority
	// initially comes from the live membership row. Deliberately keep the
	// in-memory snapshot unchanged while committing each database update.
	const member = "capture-member@example.invalid"
	sql("INSERT INTO person(email,name,roles) VALUES ($1,'Synthetic member',ARRAY['operator'])", member)
	people := map[string]*Person{member: {Email: member, Name: "Synthetic member", Roles: []string{"operator"}}}
	for _, person := range e.app.peopleSnapshot().list() {
		people[person.Email] = person
	}
	e.app.publishPeople(people)
	sql("UPDATE definition SET initial_member=$1,initial_member_revoked_at=NULL WHERE kind='project' AND id='fleet'", member)

	startMember := func(label string) string {
		t.Helper()
		_, execution := turn("designer")
		sql("UPDATE execution SET directed_by=$2,data=jsonb_set(data,'{directedBy}',to_jsonb($2::text)) WHERE id=$1", execution, member)
		command := newID()
		sql("INSERT INTO command (id,execution_id,host_id,project_id,kind,status,payload,handed_out) VALUES ($1,$2,$3,'fleet','start','started','{}',true)",
			command, execution, designerHost)
		overlay := asset(execution, "overlay.json", "synthetic member overlay")
		fixture := asset(execution, "fixture.json", "synthetic member fixture")
		code, body := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: designerHost, CommandId: command, ExecutionId: &execution,
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{
				"name": "design_capture", "arguments": doc{"action": "start", "requestId": label, "overlayArtifactId": overlay, "fixtureArtifactId": fixture},
			}}),
		}, map[string]string{"Authorization": "Bearer " + designerSecret})
		job := designCaptureJobID(execution)
		if code != 200 || !strings.Contains(string(jsonBytes(body)), job) {
			t.Fatalf("native MCP member start failed: %d %+v", code, body)
		}
		return job
	}
	pollHas := func(job string) bool {
		t.Helper()
		commands, _, err := e.app.pollReadyCommands(e.ctx, contract.DesignCaptureHost, caps)
		if err != nil {
			t.Fatal(err)
		}
		for _, command := range commands {
			if command.Script != nil && command.Script.ExecutionId == job {
				return true
			}
		}
		return false
	}
	if allowed := startMember("initial-membership"); !pollHas(allowed) {
		t.Fatal("initial project member passed native MCP but was denied at handoff")
	}
	revokedMembership := startMember("membership-revocation")
	sql("UPDATE definition SET initial_member_revoked_at=now(),access_version=access_version+1 WHERE kind='project' AND id='fleet'")
	if pollHas(revokedMembership) {
		t.Fatal("committed initial membership revocation did not fence handoff")
	}
	// Give the member an explicit project grant in both sources, then remove
	// only the live row. A stale published projection must never allow it.
	people[member].Grants = []personGrant{{Kind: "project", ID: "fleet"}}
	e.app.publishPeople(people)
	sql("INSERT INTO person_grant (email,object_kind,object_id) VALUES ($1,'project','fleet')", member)
	revokedGrant := startMember("direct-revocation")
	sql("DELETE FROM person_grant WHERE email=$1 AND object_kind='project' AND object_id='fleet'", member)
	if pollHas(revokedGrant) {
		t.Fatal("stale people projection overrode a committed direct project revocation")
	}

}

// Hold the real write transaction until pg_blocking_pids observes the ordering.
// Cleanup releases the barrier even when an assertion fails.
type captureLockBarrier struct {
	pid    int
	commit func()
}

func holdCaptureTestTx(t *testing.T, e *testCoordEnv, operation func(*Request) error) (<-chan struct{}, <-chan error, *captureLockBarrier) {
	t.Helper()
	acquired := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)
	barrier := &captureLockBarrier{commit: sync.OnceFunc(func() { close(release) })}
	t.Cleanup(barrier.commit)
	go func() {
		ctx, cancel := context.WithTimeout(e.ctx, 8*time.Second)
		defer cancel()
		result <- e.app.store.writeOnce(ctx, nil, nil, func(q *Request) error {
			if err := q.tx.QueryRow(q.ctx(), "SELECT pg_backend_pid()").Scan(&barrier.pid); err != nil {
				return err
			}
			if err := operation(q); err != nil {
				return err
			}
			close(acquired)
			select {
			case <-release:
				return nil
			case <-q.ctx().Done():
				return q.ctx().Err()
			}
		})
	}()
	return acquired, result, barrier
}

func waitCaptureTestBlocker(t *testing.T, e *testCoordEnv, pid int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := e.ownerStore.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("competing transaction did not wait for capture authority")
		}
	}
}

// capturePollReadBarrier pauses the old poll without locking tables the new poll may need.
type capturePollReadBarrier struct {
	signal func()
	resume <-chan struct{}
}

func (b capturePollReadBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: DefRows ") && len(data.Args) > 2 {
		if id, ok := data.Args[2].(*string); ok && id != nil && *id == contract.ProductionBrowserProject {
			b.signal()
			<-b.resume
		}
	}
	return ctx
}

func (capturePollReadBarrier) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Two consecutive releases are pinned by their signed base bundles alone: the coordinator retains each bundle as the
// base artifact on first use and reuses it after; nothing names an artifact by hand. A bundle that differs from its
// pin is never retained.
func TestDesignCaptureBaseBundleIsRetainedPerRelease(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_GATEWAY_DIR", "")
	var objects sync.Map
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			objects.Store(r.URL.Path, body)
			w.Header().Set("ETag", `"fixture"`)
		case http.MethodGet, http.MethodHead:
			body, ok := objects.Load(r.URL.Path)
			if !ok {
				http.NotFound(w, r)
				return
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body.([]byte)))
		}
	}))
	defer store.Close()
	old, locations := storeSecretsDir, defaultLocations
	storeSecretsDir, defaultLocations = t.TempDir(), []string{"base-store-host"}
	t.Cleanup(func() { storeSecretsDir, defaultLocations = old, locations })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "base-store.key"), []byte(`{"accessKeyId":"test","secretAccessKey":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.registerHost(t, "base-store-host")
	if _, err := e.ownerStore.pool.Exec(e.ctx, `INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ('base-store','base-store-host','fleet',$1,'reachable')`, store.URL); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runtime := contract.DesignCaptureRuntime{Node: "test", Chromium: "test", Playwright: "test", ImageSHA256: strings.Repeat("1", 64), FontSHA256: strings.Repeat("2", 64), LockSHA256: strings.Repeat("3", 64)}
	release := func(version, commit, bytes string) designCaptureInstallation {
		path := filepath.Join(dir, version+".bundle")
		if err := os.WriteFile(path, []byte(bytes), 0o644); err != nil {
			t.Fatal(err)
		}
		return designCaptureInstallation{Host: contract.DesignCaptureHost, BaseBundle: &designCaptureBaseBundle{Path: path, SHA256: sha256hex([]byte(bytes))},
			Producer: contract.DesignCaptureProducer{Commit: commit, Version: version, Target: "linux-amd64"}, Runtime: runtime, LaunchSHA256: strings.Repeat("5", 64)}
	}
	resolve := func(cfg designCaptureInstallation, retain bool) (*Artifact, error) {
		t.Helper()
		file := filepath.Join(dir, "capture-installation.json")
		if err := os.WriteFile(file, jsonBytes(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION_FILE", file)
		loaded, err := loadDesignCaptureInstallation()
		if err != nil {
			t.Fatalf("installation with a base bundle refused: %v", err)
		}
		var got *Artifact
		err = e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			var err error
			got, err = designCaptureBase(q, loaded, retain)
			return err
		})
		return got, err
	}
	first := release("1.261216.0", strings.Repeat("a", 40), "invented bundle one")
	if _, err := resolve(first, false); err == nil {
		t.Fatal("a poll retained a bundle")
	}
	a, err := resolve(first, true)
	if err != nil || a.ContentHash != first.BaseBundle.SHA256 || a.Name != "source-base-v1.261216.0.bundle" || !captureArtifactMatches(a, "", "", designCaptureBaseLimit) {
		t.Fatalf("first release bundle not retained: %+v %v", a, err)
	}
	if again, err := resolve(first, false); err != nil || again.ID != a.ID {
		t.Fatalf("retained bundle not reused: %+v %v", again, err)
	}
	if body, err := artifactBytes(e.ctx, e.app, a.ID, 1<<20); err != nil || string(body) != "invented bundle one" {
		t.Fatalf("retained bytes differ: %q %v", body, err)
	}
	second := release("1.261217.0", strings.Repeat("b", 40), "invented bundle two")
	b, err := resolve(second, true)
	if err != nil || b.ID == a.ID || b.ContentHash != second.BaseBundle.SHA256 {
		t.Fatalf("next release bundle not retained: %+v %v", b, err)
	}
	if err := os.WriteFile(second.BaseBundle.Path, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	third := second
	third.Producer.Version = "1.261218.0"
	if _, err := resolve(third, true); err == nil {
		t.Fatal("a bundle that differs from its pin was retained")
	}
	both := first
	both.BaseArtifact = a.ID
	file := filepath.Join(dir, "both.json")
	os.WriteFile(file, jsonBytes(both), 0o644)
	t.Setenv("FLEET_DESIGN_CAPTURE_INSTALLATION_FILE", file)
	if _, err := loadDesignCaptureInstallation(); err == nil {
		t.Fatal("an installation naming both an artifact and a bundle was accepted")
	}
}
