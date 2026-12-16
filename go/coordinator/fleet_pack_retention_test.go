package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestFleetPackRetentionAgentBinding(t *testing.T) {
	const tool = "fleet_pack_retention_preview"
	for _, tc := range []struct {
		person  *Person
		offered bool
	}{
		{&Person{Roles: []string{"operator"}}, false},
		{&Person{Roles: []string{"architect"}}, true},
		{&Person{Owner: true}, true},
	} {
		if got := slices.Contains(agentTools(tc.person, false), tool); got != tc.offered {
			t.Errorf("host tool discovery for %+v: got %v, want %v", tc.person.Roles, got, tc.offered)
		}
		if got := slices.ContainsFunc(fleetOperations(tc.person), func(op agentOperation) bool { return op.Name == tool }); got != tc.offered {
			t.Errorf("executor tool discovery for %+v: got %v, want %v", tc.person.Roles, got, tc.offered)
		}
	}
	env := openTestCoordinator(t, false)
	host, source, command := "fleet-pack-preview-fixture", newID(), newID()
	headers := map[string]string{"Authorization": "Bearer " + env.registerHost(t, host)}
	lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,host_id,project_id,directed_by,data)
		VALUES($1,'agent_run','running',$2,'fleet',$3,'{}')`, source, host, testOwnerEmail)
	lifecycleSQL(t, env, `INSERT INTO command(id,execution_id,host_id,project_id,kind,status,payload)
		VALUES($1,$2,$3,'fleet','start','started','{}')`, command, source, host)
	code, body := env.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
		HostId: host, CommandId: command, ExecutionId: &source,
		Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": tool, "arguments": doc{}}}),
	}, headers)
	// The fixture deliberately has no store. Reaching the store check proves the tool used its bound Fleet execution.
	if code != 503 || !strings.Contains(string(jsonBytes(body)), "PDS18 Garage store unavailable") {
		t.Fatalf("bound preview returned %d %v", code, body)
	}
}

func TestPublishingPackDependencyLongRead(t *testing.T) {
	env := openTestCoordinator(t, false)
	task, session, source := newID(), newID(), newID()
	lifecycleTask(t, env, task, session, source, "succeeded")
	parent, child, unrelated, command := newID(), newID(), newID(), newID()
	host := projectpublisher.Executor
	childHead := strings.Repeat("b", 40)
	err := env.app.store.Write(env.ctx, nil, nil, func(q *Request) error {
		for _, fixture := range []struct {
			id, head string
			base     *string
		}{{parent, strings.Repeat("a", 40), nil}, {child, childHead, &parent}, {unrelated, strings.Repeat("c", 40), nil}} {
			if err := q.db().ArtInsert(q.ctx(), db.ArtInsertParams{
				ID: fixture.id, ProjectID: ptr("fleet"), Scope: "prod", ContentHash: sha256hex([]byte(fixture.id)),
				Size: 23, Name: "publishing-" + fixture.head + ".pack", MediaType: projectpublisher.PackMediaType,
				ExecutionID: &source, TaskID: &task, Role: "diagnostic", State: "stored", DerivedFromArtifactID: fixture.base,
			}); err != nil {
				return err
			}
		}
		return commandPut(q, &agentCommand{ID: command, Kind: "publishing", HostID: host, Status: "started",
			Payload: jsonBytes(contract.PublishingCommandPayload{
				Action: "publish_draft", ProjectId: "fleet", PackArtifactId: &child, ExpectedHeadSha: &childHead,
			})})
	})
	if err != nil {
		t.Fatal(err)
	}
	q := &Request{app: env.app, host: &authHost{HostID: host, Holder: testOwnerEmail}}
	for artifact, allowed := range map[string]bool{child: true, parent: true, unrelated: false} {
		row, err := hostMayRead(q, &contract.HostArtifactGetRequest{HostId: host, ArtifactId: artifact, CommandId: &command})
		if got := err == nil && row != nil && row.ID == artifact; got != allowed {
			t.Errorf("long publishing read of %s = %v (%v), want %v", artifact, got, err, allowed)
		}
	}
}

func TestFleetPackRetentionInventory(t *testing.T) {
	dir := t.TempDir()
	const day = "2026-12-15"
	tree := day + "/garage/fleet"
	for _, path := range []string{tree + "/fleet/prod", "daily", "pre-deploy"} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"daily/fleet-20261215.dump", tree + "/fleet/prod/in-backup"} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte("invented backup"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	backups := readFleetPackBackups(root)
	withoutProof := backups
	withoutProof.confirmGarageRestores(nil)
	backups.confirmGarageRestores([][]byte{[]byte(`{"detail":"tree=2026-12-15/garage/fleet objects=1 bytes=15"}`)})
	before := pgtype.Timestamptz{Time: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), Valid: true}
	after := pgtype.Timestamptz{Time: before.Time.Add(48 * time.Hour), Valid: true}
	rows := map[string]db.FleetPackRetentionRootsRow{
		"retained": {Retained: true, DeletedAt: before}, "in-backup": {DeletedAt: before}, "newly-deleted": {DeletedAt: after}, "candidate": {DeletedAt: before},
	}
	if got := withoutProof.disposition(fleetPackPrefix+"candidate", rows["candidate"]); !strings.HasPrefix(got, "keep:") {
		t.Fatalf("missing restore proof selected deletion candidate: %q", got)
	}
	results := []string{"candidate", "in-backup", "newly-deleted", "retained", "unknown"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/fleet" || r.URL.Query().Get("prefix") != fleetPackPrefix ||
			r.URL.Query().Get("list-type") != "2" {
			t.Errorf("unexpected inventory request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		items, more, next := results[:2], "true", "<NextContinuationToken>opaque</NextContinuationToken>"
		if r.URL.Query().Get("continuation-token") == "opaque" {
			items, more, next = results[2:], "false", ""
		}
		fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%s</IsTruncated>%s", more, next)
		for _, key := range items {
			fmt.Fprintf(w, "<Contents><Key>%s%s</Key><Size>12</Size></Contents>", fleetPackPrefix, key)
		}
		fmt.Fprint(w, "</ListBucketResult>")
	}))
	defer srv.Close()
	s3, err := newS3(srv.URL, "invented", "invented", nil)
	if err != nil {
		t.Fatal(err)
	}
	var report fleetPackInventory
	err = s3.listInventory(t.Context(), "fleet", fleetPackPrefix, func(o s3InventoryObject) {
		report.observe(o, rows, backups)
	})
	if err != nil {
		t.Fatal(err)
	}
	var candidates []string
	for _, row := range report.Packs {
		if strings.HasPrefix(row.Reason, "candidate:") {
			candidates = append(candidates, row.Key)
		}
	}
	if !slices.Equal(candidates, []string{fleetPackPrefix + "candidate"}) ||
		report.CandidateBytes != 12 || report.ListedCount != 5 || report.ListedBytes != 60 || report.UnidentifiedCount != 1 {
		t.Fatalf("wrong preview: %+v", report)
	}
}

func TestFleetPackRetentionKeepsSharedAndRecoveryRoots(t *testing.T) {
	env := openTestCoordinator(t, false)
	task, session, run := newID(), newID(), newID()
	lifecycleTask(t, env, task, session, run, "succeeded")
	for _, name := range []string{"prunable", "shared", "parent", "live", "relay"} {
		state := "deleted"
		if name == "live" {
			state = "stored"
		}
		lifecycleSQL(t, env, `INSERT INTO artifact (id,project_id,scope,content_hash,size,name,media_type,role,state,task_id,execution_id,deleted_at)
			VALUES ($1,'fleet','prod',$2,12,$3,$4,'diagnostic',$5,$6,$7,
			CASE WHEN $5='deleted' THEN now() ELSE NULL END)`,
			name, sha256hex([]byte(name)), "publishing-"+strings.Repeat("a", 40)+".pack", projectpublisher.PackMediaType, state, task, run)
	}
	lifecycleSQL(t, env, `INSERT INTO artifact(id,project_id,scope,content_hash,size,name,media_type,role,state,derived_from_artifact_id)
		VALUES('shared-file','fleet','prod',$1,12,'other-name','text/plain','original','stored','parent')`, sha256hex([]byte("shared")))
	lifecycleSQL(t, env, `INSERT INTO command(id,kind,status,payload) VALUES('retained-relay','publishing','started','{"payload":{"packArtifactId":"relay"}}')`)
	err := env.ownerStore.Write(env.ctx, nil, nil, func(q *Request) error {
		if err := showDeleted(q); err != nil {
			return err
		}
		for _, r := range []struct{ query, id string }{
			{"UPDATE execution SET tombstoned_at=now() WHERE id=$1", run},
			{"UPDATE session SET tombstoned_at=now() WHERE id=$1", session},
			{"UPDATE task SET tombstoned_at=now() WHERE id=$1", task},
		} {
			if _, err := q.tx.Exec(q.ctx(), r.query, r.id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = env.ownerStore.Read(env.ctx, nil, func(q *Request) error {
		if err := showDeleted(q); err != nil {
			return err
		}
		rows, err := q.db().FleetPackRetentionRoots(q.ctx(), projectpublisher.PackMediaType)
		if err != nil {
			return err
		}
		found := map[string]bool{}
		for _, row := range rows {
			found[row.ContentHash] = row.Retained
		}
		for name, want := range map[string]bool{"prunable": false, "shared": true, "parent": true, "live": true, "relay": true} {
			if got, ok := found[sha256hex([]byte(name))]; !ok || got != want {
				t.Errorf("%s retained = %v (found %v), want %v", name, got, ok, want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
