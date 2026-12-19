package main

import (
	"slices"
	"testing"

	"fleet/contract"
)

func TestProjectHTTPSiteOnlyConnectionRoundTrip(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_GATEWAY_DIR", "")
	t.Setenv("FLEET_GATEWAY_URL", "")
	headers := e.ownerHeaders()
	const name, project = "invented-site-connector", "fleet"
	policy := contract.ProjectHTTPConfig{BaseUrl: "https://site.example.invalid", Auth: "bearer",
		Allow: []contract.ProjectHTTPRule{{Method: "GET", Path: "/api/admin/catalog"}}}
	var c contract.ConnectionView
	e.opInto(t, "connections_create", contract.ConnectionsCreateRequest{
		Name: name, Provider: contract.ProjectHTTPProvider, Http: &policy,
	}, headers, &c)
	e.opInto(t, "connections_set_access", contract.ConnectionsSetAccessRequest{
		Connection: name, Access: contract.ConnectionAccess{Projects: []string{project}},
	}, headers, &c)

	var old, service mintGrant
	run := mintRun{ExecutionID: new("invented-project-run"), ProjectID: new(project)}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var err error
		old, err = mintGrantFor(q, run, []string{name})
		return err
	}); err != nil || old.Token == nil || len(old.Connections) != 1 || len(old.Connections[0].Tools) != 1 ||
		old.Connections[0].Tools[0].Name != "http_request" {
		t.Fatalf("ordinary connection was not minted: %v", err)
	}

	tools := []string{contract.ProjectHTTPSiteTool}
	e.opInto(t, "connections_set_tools", contract.ConnectionsSetToolsRequest{Connection: name, Tools: tools}, headers, &c)
	if !slices.Equal(c.Tools, tools) {
		t.Fatalf("configured tool set = %q, want %q", c.Tools, tools)
	}
	invalid := contract.ConnectionsSetToolsRequest{Connection: name, Tools: []string{"unrecognized-site-tool"}}
	if status, _ := e.callJSON(t, "POST", "/api/ops/connections_set_tools", invalid, headers); status != 400 {
		t.Fatalf("unrecognized tool returned HTTP %d", status)
	}

	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		stored, err := apiConnectionMaybe(q, "connection:"+name)
		if err != nil {
			return err
		}
		if stored == nil || !slices.Equal(stored.Tools, tools) || !siteTargetUsable(*stored, project) {
			t.Fatal("site-only tools or project site target did not survive the database round trip")
		}
		personal := mintRun{ExecutionID: new("token:invented-local"), DirectedBy: new(testOwnerEmail), Personal: new("invented-local")}
		other := mintRun{ExecutionID: new(name + "-read:other"), SystemActor: new("coordinator"), ProjectID: new("other")}
		for _, policyRun := range []mintRun{run, personal, other} {
			denied, err := mintSpecs(q, policyRun, []string{name, accessGrantAll})
			if err != nil {
				return err
			}
			if len(denied.names) != 0 || len(denied.Connections) != 0 {
				t.Fatal("ordinary runtime, personal or other-project token discovered the site-only connection")
			}
		}
		service, err = mintGrantFor(q, mintRun{ExecutionID: new(name + "-read:invented"),
			ProjectID: new(project), SystemActor: new("coordinator"), Step: true}, []string{name})
		return err
	}); err != nil || service.Token == nil || len(service.Connections) != 0 {
		t.Fatalf("site service token or discovery restriction missing: %v", err)
	}

	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		snapshot, err := connSnapshot(q)
		if err != nil {
			return err
		}
		if projected := snapshot.Connections[name]; !slices.Equal(projected.Tools, tools) || projected.Http == nil {
			t.Fatal("site-only snapshot does not carry the same explicit tools and HTTP policy")
		}
		seen := make(map[string]bool)
		for _, token := range snapshot.Tokens {
			switch token.ExecutionId {
			case deref(run.ExecutionID), name + "-read:invented":
				seen[token.ExecutionId] = true
				if slices.Contains(token.Connections, name) != (token.ExecutionId != deref(run.ExecutionID)) {
					t.Fatalf("incorrect site-only snapshot grant for %s", token.ExecutionId)
				}
			}
		}
		if len(seen) != 2 {
			t.Fatal("old and service tokens must both be present for comparison")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
