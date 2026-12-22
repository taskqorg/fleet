package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"fleet/contract"
)

// An ordinary run neither uses nor sees a connection reserved for the coordinator.
func coordinatorOnlyConnection(t *testing.T) {
	const site, plain, dual = "invented-site-only", "invented-plain-http", "invented-both-http"
	const requestTool = "http_request"
	siteTool := contract.ProjectHTTPSiteTool
	project := "invented"
	names := []string{site, plain, dual}
	makeToken := func(value, execution, actor, director, project string) *token {
		t := &token{GatewayRunToken: contract.GatewayRunToken{Sha256: sha(value), ExecutionId: execution,
			SystemActor: new(actor), DirectedBy: director, ProjectId: project, Connections: names}}
		return t
	}
	// Keep a stale connection grant in both ordinary credentials to verify enforcement at the gateway itself.
	service := makeToken("invented-site-service", site+"-read:fixture", "coordinator", "", project)
	run := makeToken("invented-site-run", "ordinary-run", "", "fixture@example.invalid", project)
	personal := makeToken("invented-site-local", "token:local", "", "fixture@example.invalid", "")
	unscoped := makeToken("invented-site-unscoped", site+"-read:fixture", "coordinator", "", "")
	otherActor := makeToken("invented-other-service", site+"-read:fixture", "other", "", project)
	wrongPurpose := makeToken("invented-site-wrong-purpose", "separate-read:fixture", "coordinator", "", project)
	cfg := contract.ProjectHTTPConfig{BaseUrl: "https://site.example.invalid", Auth: "bearer", Allow: []contract.ProjectHTTPRule{
		{Method: "GET", Path: "/api/admin/catalog"},
	}}
	g := &gateway{}
	tokens := map[string]*token{}
	for _, token := range []*token{service, run, personal, unscoped, otherActor, wrongPurpose} {
		tokens[token.Sha256] = token
	}
	makeConnection := func(tools ...string) connection {
		return connection{Provider: contract.ProjectHTTPProvider, Tools: tools, Intake: "all", Http: &cfg}
	}
	g.snapshot.Store(&snapshot{GatewaySnapshot: contract.GatewaySnapshot{
		Providers: map[string]provider{contract.ProjectHTTPProvider: {Tools: map[string]tool{
			requestTool: {Path: "/", Unit: "calls"},
			siteTool: {Path: "/api/admin/catalog", Unit: "calls",
				CoordinatorRequires: new(requestTool), ServiceActor: new("coordinator")},
		}}},
		Connections: map[string]connection{site: makeConnection(siteTool), plain: makeConnection(requestTool),
			dual: makeConnection(siteTool, requestTool)},
	}, tokens: tokens})

	for _, test := range []struct {
		name, connection, tool string
		credential             *token
		admitted               bool
	}{
		{"site service", site, siteTool, service, true},
		{"site service cannot use generic HTTP", site, requestTool, service, false},
		{"old run grant cannot use generic HTTP", site, requestTool, run, false},
		{"old personal grant cannot use generic HTTP", site, requestTool, personal, false},
		{"run cannot call the site tool", site, siteTool, run, false},
		{"personal cannot call the site tool", site, siteTool, personal, false},
		{"no project", site, siteTool, unscoped, false},
		{"different service actor", site, siteTool, otherActor, false},
		{"different service purpose", site, siteTool, wrongPurpose, false},
		{"ordinary HTTP", plain, requestTool, run, true},
		{"ordinary site grant", plain, siteTool, service, true},
		{"dual HTTP grant", dual, requestTool, run, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := &request{connection: test.connection, tool: test.tool, run: test.credential}
			g.resolve(q)
			if got := admit(q) == nil; got != test.admitted {
				t.Fatalf("admitted=%t, want %t", got, test.admitted)
			}
		})
	}
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest("POST", tokenSpecsPath, nil)
	req.Header.Set("Authorization", "Bearer invented-site-run")
	g.serveTokenSpecs(recorder, req)
	var discovered struct{ Connections []connectionSpec }
	if err := json.Unmarshal(recorder.Body.Bytes(), &discovered); err != nil || recorder.Code != 200 {
		t.Fatalf("unexpected discovery reply HTTP %d: %v", recorder.Code, err)
	}
	if len(discovered.Connections) != 2 || discovered.Connections[0].Name != plain || discovered.Connections[1].Name != dual {
		t.Fatal("site-only connection must be absent from ordinary gateway discovery")
	}
	for _, conn := range discovered.Connections {
		if len(conn.Tools) != 1 || conn.Tools[0].Name != requestTool {
			t.Fatal("ordinary HTTP discovery changed")
		}
	}
}
