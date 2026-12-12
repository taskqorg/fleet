package main

import (
	"slices"
	"testing"
)

// Requirement: every live grant serves its own connection. The 2026-12-12 case: cz-postgres was taken, so a read grant,
// write v1 and write v2 on pds20 all fell back to cz-pds20-postgres; revoking v1 paused it and ready v2 stopped serving
// Simon. Repair at start gives each ready grant its own open connection without running a recipe; a revoke leaves a
// connection open while another grant holds it; a new grant never takes a held name. Risk: a revoke that cuts off
// another grant, or a repair that re-provisions on the server.
func TestAccessConnectionNamesUnique(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.opInto(t, "project_create", map[string]any{"id": "cz", "requestId": "req-cz",
		"content": map[string]any{"settings": map[string]any{"id": "cz", "name": "CZ", "outsideAgents": true, "contextFiles": []string{}}, "contextFiles": []any{}}},
		e.ownerHeaders(), &map[string]any{})
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at) VALUES ('pds20', '10.0.0.20', 'ssh-ed25519 AAAA', now()), ('pds18', '127.0.0.1', 'ssh-ed25519 AAAA', now());
		INSERT INTO api_connection (id, name, provider, holder, payload) VALUES
		 ('connection:cz-postgres', 'cz-postgres', 'project-postgres', 'owner@trial.test', '{"access":{"projects":["cz"]},"intake":"all","tools":["sql_schema","sql_query"]}'),
		 ('connection:cz-pds20-postgres', 'cz-pds20-postgres', 'project-postgres', 'owner@trial.test', '{"access":{"projects":["cz"]},"intake":"paused","tools":["sql_execute","sql_schema","sql_query"]}');
		INSERT INTO access_grant (id, project_id, server_id, kind, level, request_id, asked_by, state, payload, created_at) VALUES
		 ('g0', 'cz', 'pds18', 'postgres', 'read', 'g0', 'owner@trial.test', 'ready', '{"connection":"cz-postgres","scope":{"database":"cz","tables":["*"]}}', now() - interval '4 day'),
		 ('rd', 'cz', 'pds20', 'postgres', 'read', 'rd', 'owner@trial.test', 'ready', '{"connection":"cz-pds20-postgres","scope":{"database":"cyprusbz_dev","tables":["*"]}}', now() - interval '3 day'),
		 ('w1', 'cz', 'pds20', 'postgres', 'write', 'w1', 'owner@trial.test', 'revoked', '{"connection":"cz-pds20-postgres","people":["simon@trial.test"],"scope":{"database":"cyprusbz","tables":["*"]}}', now() - interval '2 day'),
		 ('w2', 'cz', 'pds20', 'postgres', 'write', 'w2', 'owner@trial.test', 'ready', '{"connection":"cz-pds20-postgres","people":["simon@trial.test"],"scope":{"database":"cyprusbz","tables":["*"]}}', now() - interval '1 day')`)
	state := func() (names map[string]string, intake map[string]string) {
		t.Helper()
		names, intake = map[string]string{}, map[string]string{}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			for _, id := range []string{"g0", "rd", "w1", "w2"} {
				g, _, err := accessGrantGet(q, id)
				if err != nil {
					return err
				}
				names[id] = deref(g.connection())
				c, err := apiConnectionMaybe(q, "connection:"+names[id])
				if err != nil {
					return err
				}
				if c != nil {
					intake[names[id]] = c.Intake
					if id == "w2" && !slices.Contains(c.Tools, "sql_execute") {
						t.Errorf("w2's connection lacks sql_execute: %v", c.Tools)
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	repair := func() {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, accessConnectionsRepair); err != nil {
			t.Fatal(err)
		}
	}
	repair()
	names, intake := state()
	if names["rd"] != "cz-pds20-postgres" || names["w2"] != "cz-pds20-postgres-write" || names["g0"] != "cz-postgres" ||
		intake["cz-pds20-postgres"] != "all" || intake["cz-pds20-postgres-write"] != "all" || intake["cz-postgres"] != "all" {
		t.Fatalf("after repair: %v %v", names, intake)
	}
	repair() // idempotent
	if again, _ := state(); again["w2"] != "cz-pds20-postgres-write" {
		t.Fatalf("second repair renamed: %v", again)
	}
	// A revoke of a grant whose name another grant holds leaves the connection open; the last holder's revoke pauses it.
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		w1, _, err := accessGrantGet(q, "w1")
		if err != nil {
			return err
		}
		if err := accessConnectionDown(q, w1); err != nil {
			return err
		}
		// A new write grant on pds20 never takes a held name.
		n := accessGrant{}
		n.ID, n.ProjectID, n.ServerID, n.Kind, n.Level = "w3", "cz", "pds20", "postgres", "write"
		name, err := accessConnName(q, n)
		if err != nil || name != "cz-pds20-postgres-write-2" {
			t.Errorf("new grant's name %q %v", name, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, intake := state(); intake["cz-pds20-postgres"] != "all" {
		t.Fatalf("revoking w1 paused the read grant's connection: %v", intake)
	}
	lifecycleSQL(t, e, `UPDATE access_grant SET state = 'revoked' WHERE id = 'rd'`)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		rd, _, err := accessGrantGet(q, "rd")
		if err != nil {
			return err
		}
		return accessConnectionDown(q, rd)
	}); err != nil {
		t.Fatal(err)
	}
	if _, intake := state(); intake["cz-pds20-postgres"] != "paused" || intake["cz-pds20-postgres-write"] != "all" {
		t.Fatalf("after the last holder's revoke: %v", intake)
	}

	// The older writer keeps the shared name, but a newer reader populated the active connection's settings.
	lifecycleSQL(t, e, `UPDATE access_grant SET state = 'ready', created_at = now() WHERE id = 'rd';
		UPDATE access_grant SET payload = jsonb_set(payload, '{connection}', '"cz-pds20-postgres"') WHERE id = 'w2';
		UPDATE api_connection SET payload = '{"access":{"projects":["elsewhere"]},"intake":"all","tools":["sql_query","sql_schema"]}'
		WHERE name = 'cz-pds20-postgres';`)
	repair()
	names, _ = state() // also checks the writer's sql_execute tool
	if names["w2"] != "cz-pds20-postgres" || names["rd"] == names["w2"] {
		t.Fatalf("repair with an older writer: %v", names)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		c, err := apiConnectionMaybe(q, "connection:"+names["w2"])
		if err == nil && (c == nil || !slices.Equal(c.Access.Projects, []string{"cz"})) {
			t.Errorf("writer connection project scope: %+v", c)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
