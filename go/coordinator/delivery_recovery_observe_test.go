package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

func TestDeliveryCIRecoveryPullGetTrace(t *testing.T) {
	t.Setenv("FLEET_GATEWAY_URL", "")
	e := openTestCoordinator(t, false)
	project := installedRecoveryTestProject(t, e)
	id, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, id, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET state='paused', project_id=$2 WHERE id=$1`, id, project)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	t.Setenv("FLEET_GATEWAY_DIR", t.TempDir())
	var ignored doc
	e.opInto(t, "connections_create", doc{"name": "github", "provider": "github"}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_set_access", doc{"connection": "github", "access": doc{"projects": []string{project}}}, e.ownerHeaders(), &ignored)
	e.opInto(t, "connections_key_add", doc{"connection": "github", "value": "invented-token"}, e.ownerHeaders(), &ignored)

	const (
		repo      = "example/fixture"
		branch    = "fleet/test"
		head      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		attribute = "fleet.delivery.ci_recovery_pull_get"
	)
	tokenKey := "github " + project + " coordinator"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/call/github/pull_get":
			_, _ = io.WriteString(w, `{"number":42,"state":"closed","head":{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","ref":"fleet/test","repo":{"full_name":"example/fixture"}},"base":{"ref":"main"}}`)
		case "/v1/call/github/delivery_required_branch":
			_, _ = io.WriteString(w, `{"name":"fleet/test"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("FLEET_GATEWAY_URL", server.URL)
	readTokMu.Lock()
	readToks[tokenKey] = &readToken{token: "fixture", until: time.Now().Add(time.Minute)}
	readTokMu.Unlock()
	t.Cleanup(func() {
		readTokMu.Lock()
		delete(readToks, tokenKey)
		readTokMu.Unlock()
	})
	ctx, root := obs.Start(e.ctx, "pass.delivery", obs.KindPass)
	var requests []*obs.Span
	obs.SetSink(func(s *obs.Span) {
		if s.TraceID == root.TraceID && s.Name == "delivery.forge-request" {
			requests = append(requests, s)
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })

	read := func(ctx context.Context, project, tool string, args map[string]string) ([]byte, error) {
		args["owner"], args["repo"] = "example", "fixture"
		return readGitHubKeyed(ctx, e.app, project, tool, args, 0)
	}
	target := deliveryRecoveryTarget{
		ref:    contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo},
		worker: db.DeliveryCIWorkersRow{Number: "42", Branch: branch, BaseBranch: "main", ProjectID: &project, TaskID: &id, SessionID: &sid, ExecutionID: run},
	}
	if err := deliveryCIWorkerPoll(ctx, e.app, target, nil, read); err != nil {
		t.Fatalf("CI recovery poll failed: %v", err)
	}
	confirmation := confirmRecoveryHead(ctx, e.app, recoveryHeadBinding{
		Project: project, Task: id, Provider: "github", Host: "github.com", Repo: repo,
		Number: 42, Branch: branch, Base: "main", Head: head,
	})
	if confirmation.Matches || len(confirmation.UsedTools) != 2 || confirmation.UsedTools[0] != "pull_get" {
		t.Fatal("head confirmation must read the closed PR and its branch without confirming an open head")
	}
	if _, err := read(ctx, project, "pull_get", map[string]string{"number": "42"}); err != nil {
		t.Fatalf("ordinary pull_get failed: %v", err)
	}
	if len(requests) != 5 {
		t.Fatalf("got %d forge requests, want five", len(requests))
	}
	if len(requests[0].Attrs) != 1 || requests[0].Attrs[attribute] != "true" {
		t.Fatal("the initial CI recovery pull_get must carry only the fixed observation marker")
	}
	for _, request := range requests[1:] {
		if _, marked := request.Attrs[attribute]; marked {
			t.Fatal("branch reads, head confirmation and ordinary pull_get must omit the recovery marker")
		}
	}
}
