package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/obs"
)

// The capture read grant and its revocations (a stop of the capture job, a revoke of the project membership) take
// the same execution and definition locks: whichever commits first decides, and the other waits for it. The
// fixture reaches a stored capture through the real reserve, poll, receipt and stage path.
func TestDesignCaptureReadGrantLockOrder(t *testing.T) {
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
	startCommand := newID()
	sql("INSERT INTO command (id,execution_id,host_id,project_id,kind,status,payload,handed_out) VALUES ($1,$2,$3,'fleet','start','started','{}',true)",
		startCommand, eid, designerHost)
	reportOriginReady()
	start, err := call(designerHost, eid, "start", "first", &overlay, &fixture)
	if err != nil || start.State != "preparing" {
		t.Fatalf("start = %+v, %v", start, err)
	}
	caps := []string{"script", contract.DesignCaptureCapability}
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
	poll()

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
}
