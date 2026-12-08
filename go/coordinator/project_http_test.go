package main

import (
	"bytes"
	"slices"
	"testing"

	"fleet/contract"
)

// Enrollment through the real operations must persist the policy and scope it
// to the granted project. Removing the grant must fence a token already minted.
func TestProjectHTTPEnrollment(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	h := e.ownerHeaders()
	const name = "test-reports-http"
	const key = "invented-http-key-for-enrollment"
	const retiringKey = "invented-http-key-to-retire"
	project := "fleet"

	cfg := contract.ProjectHTTPConfig{
		BaseUrl: "https://reports.example.test/api", Auth: "bearer",
		Allow: []contract.ProjectHTTPRule{{Method: "GET", Path: "/reports/**"}},
	}
	create := contract.ConnectionsCreateRequest{Name: name, Provider: contract.ProjectHTTPProvider, Http: &cfg}
	var c contract.ConnectionView
	e.opInto(t, "connections_create", create, h, &c)
	if c.Http == nil || c.Http.BaseUrl != cfg.BaseUrl || !slices.Contains(c.Tools, "http_request") {
		t.Fatalf("create reply: %+v", c)
	}
	setAccess := func(projects []string) {
		t.Helper()
		e.opInto(t, "connections_set_access", contract.ConnectionsSetAccessRequest{
			Connection: name, Access: contract.ConnectionAccess{Projects: projects},
		}, h, &c)
	}
	if code, _ := e.callJSON(t, "POST", "/api/ops/connections_set_access", contract.ConnectionsSetAccessRequest{
		Connection: name, Access: contract.ConnectionAccess{Projects: []string{"*"}},
	}, h); code != 400 {
		t.Fatalf("wildcard project grant: %d", code)
	}
	setAccess([]string{project})
	var keyReply, retiredKeyReply connKey
	e.opInto(t, "connections_key_add", contract.ConnectionsKeyAddRequest{Connection: name, Value: key}, h, &keyReply)

	e.opInto(t, "connections_key_add", contract.ConnectionsKeyAddRequest{Connection: name, Value: retiringKey}, h, &retiredKeyReply)
	e.opInto(t, "connections_key_state", contract.ConnectionsKeyStateRequest{KeyId: retiredKeyReply.Fingerprint, State: contract.KeyStateRetired}, h, &retiredKeyReply)

	other := create
	other.Name = "test-other-http"
	e.opInto(t, "connections_create", other, h, &c)
	if code, _ := e.callJSON(t, "POST", "/api/ops/connections_key_move", contract.ConnectionsKeyMoveRequest{
		Connection: name, Key: keyReply.Fingerprint, To: other.Name,
	}, h); code != 409 {
		t.Fatalf("project HTTP key move: %d", code)
	}

	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		// A system-created connection cannot bind the HTTP name and its key to a different provider.
		return apiConnectionPut(q, apiConnection{ID: "connection:" + name, Name: name, Provider: "github"})
	}); err == nil {
		t.Fatal("another provider took over the connection name")
	}

	var granted mintGrant
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var err error
		granted, err = mintGrantFor(q, mintRun{ExecutionID: new("http-test-execution"), ProjectID: &project},
			runConnections(nil))
		if err != nil {
			return err
		}
		for _, projectID := range []*string{nil, new("other-project")} {
			refused, err := mintGrantFor(q, mintRun{ExecutionID: new("other-execution"), ProjectID: projectID,
				DirectedBy: new(testOwnerEmail)}, []string{name})
			if err != nil {
				return err
			}
			if refused.Token != nil {
				t.Error("a personal or other-project token received the HTTP connection")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if granted.Token == nil || len(granted.Connections) != 1 || granted.Connections[0].Name != name ||
		len(granted.Connections[0].Tools) != 1 || granted.Connections[0].Tools[0].Name != "http_request" {
		t.Fatalf("project run did not discover the HTTP connection")
	}
	cfg.Allow = []contract.ProjectHTTPRule{{Method: "HEAD", Path: "/reports"}}
	e.opInto(t, "connections_set_http", contract.ConnectionsSetHttpRequest{Connection: name, Http: cfg}, h, &c)

	snapshot := func() contract.GatewaySnapshot {
		t.Helper()
		var s contract.GatewaySnapshot
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			var err error
			s, err = connSnapshot(q)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		raw := jsonBytes(s)
		if bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte(retiringKey)) {
			t.Fatal("gateway snapshot contains a key value")
		}
		return s
	}
	hasGrant := func(s contract.GatewaySnapshot) bool {
		for _, tok := range s.Tokens {
			if tok.Sha256 == sha256hex([]byte(*granted.Token)) {
				return slices.Contains(tok.Connections, name)
			}
		}
		t.Fatal("minted run token missing from snapshot")
		return false
	}
	s := snapshot()
	gc := s.Connections[name]
	hasKey := func(fp, state string) bool {
		return slices.ContainsFunc(gc.Keys, func(key contract.GatewayKey) bool { return key.Id == fp && key.State == state })
	}
	if gc.Http == nil || !slices.Equal(gc.Http.Allow, cfg.Allow) || !hasKey(keyReply.Fingerprint, "active") ||
		!hasKey(retiredKeyReply.Fingerprint, "retired") || !hasGrant(s) {
		t.Fatal("updated policy, fingerprint or scoped token missing from snapshot")
	}
	setAccess([]string{})
	if hasGrant(snapshot()) {
		t.Fatal("previously minted token retained the removed project grant")
	}
}

// A borrowed subscription keeps the holder's implicit connections. Explicit
// grants still use the director, project and experiment recorded on the run.
func TestSubscriptionConnectionHolder(t *testing.T) {
	holder, director, project := "holder@trial.test", "director@trial.test", "invented-project"
	run := mintRun{DirectedBy: &director, ProjectID: &project, SubscriptionHolder: &holder}
	connection := apiConnection{Holder: holder}
	if !connAllowedFor(connection, run) {
		t.Fatal("serving holder lost the holder-only connection")
	}
	connection.Access.People = []string{holder}
	if connAllowedFor(connection, run) {
		t.Fatal("serving holder bypassed an explicit people list")
	}
	connection.Access.People = []string{director}
	if !connAllowedFor(connection, run) {
		t.Fatal("director lost the explicit people grant")
	}
	connection.Access.People = nil
	run.SubscriptionHolder = nil
	if connAllowedFor(connection, run) {
		t.Fatal("run without a subscription acquired someone else's connection")
	}
	connection.Holder = director
	if !connAllowedFor(connection, run) {
		t.Fatal("run without a subscription lost its director's implicit grant")
	}
}
