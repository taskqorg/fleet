package main

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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
		 ('connection:cz-postgres', 'cz-postgres', 'project-postgres', 'owner@trial.test', '{"access":{"projects":["cz"]},"intake":"paused","tools":["sql_schema","sql_query"]}'),
		 ('connection:cz-pds20-postgres', 'cz-pds20-postgres', 'project-postgres', 'owner@trial.test', '{"access":{"projects":["cz"]},"intake":"paused","tools":["sql_execute","sql_schema","sql_query"]}');
		INSERT INTO access_grant (id, project_id, server_id, kind, level, request_id, asked_by, state, payload, created_at) VALUES
		 ('g0', 'cz', 'pds18', 'postgres', 'read', 'g0', 'owner@trial.test', 'ready', '{"connection":"cz-postgres","scope":{"database":"cz","tables":["*"]}}', now() - interval '4 day'),
		 ('rd', 'cz', 'pds20', 'postgres', 'read', 'rd', 'owner@trial.test', 'ready', '{"connection":"cz-pds20-postgres","scope":{"database":"cyprusbz_dev","tables":["*"]}}', now() - interval '1 day'),
		 ('w1', 'cz', 'pds20', 'postgres', 'write', 'w1', 'owner@trial.test', 'revoked', '{"connection":"cz-pds20-postgres","people":["simon@trial.test"],"scope":{"database":"cyprusbz","tables":["*"]}}', now() - interval '2 day'),
		 ('w2', 'cz', 'pds20', 'postgres', 'write', 'w2', 'owner@trial.test', 'ready', '{"connection":"cz-pds20-postgres","people":["simon@trial.test"],"scope":{"database":"cyprusbz","tables":["*"]}}', now() - interval '3 day'),
		 ('failed', 'cz', 'pds20', 'postgres', 'read', 'failed', 'owner@trial.test', 'failed', '{"connection":"cz-pds20-postgres","scope":{"database":"extra"}}', now() - interval '5 day'),
		 ('missing', 'cz', 'pds20', 'postgres', 'read', 'missing', 'owner@trial.test', 'ready', '{"scope":{"database":"extra"}}', now())`)
	state := func() (names map[string]string, intake map[string]string) {
		t.Helper()
		names, intake = map[string]string{}, map[string]string{}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			for _, id := range []string{"g0", "rd", "w1", "w2", "failed", "missing", "w3"} {
				row, err := q.db().AccessGrantGet(q.ctx(), id)
				if errors.Is(err, pgx.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				names[id] = deref(accessGrantOf(row).connection())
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
	// Revoke settlement sees a legacy shared name before startup has had a chance to split it.
	revoke := func(id string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE access_grant SET state = 'revoking' WHERE id = $1`, id)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			g, _, err := accessGrantGet(q, id)
			if err != nil {
				return err
			}
			return accessWorkRecord(q, time.Now(), g, "revoke", accessOutcome{})
		}); err != nil {
			t.Fatal(err)
		}
	}
	lifecycleSQL(t, e, `UPDATE api_connection SET payload = jsonb_set(payload, '{intake}', '"all"')
		WHERE name = 'cz-pds20-postgres'`)
	revoke("w1")
	if _, intake := state(); intake["cz-pds20-postgres"] != "all" {
		t.Fatalf("revoking w1 paused the read grant's connection: %v", intake)
	}

	// Make the read grant the current route even though the write grant is older. The open name must keep
	// serving the same database when repaired. The first, separate connection is paused and must reopen.
	lifecycleSQL(t, e, `UPDATE access_grant SET updated_at = now() WHERE id = 'rd'`)
	readRoute := func() {
		t.Helper()
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			snapshot, err := connSnapshot(q)
			if err != nil {
				return err
			}
			c := snapshot.Connections["cz-pds20-postgres"]
			if c.Intake != "all" || c.Access == nil || c.Access.Grant != "rd" || deref(c.Access.Database) != "cyprusbz_dev" {
				t.Error("the existing connection must serve the dev read grant")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	readRoute()
	repair()
	names, intake := state()
	if names["rd"] != "cz-pds20-postgres" || names["w2"] != "cz-pds20-postgres-write" || names["g0"] != "cz-postgres" ||
		names["missing"] != "cz-pds20-postgres-read" || names["failed"] != "" ||
		intake[names["rd"]] != "all" || intake[names["w2"]] != "all" || intake[names["g0"]] != "all" || intake[names["missing"]] != "all" {
		t.Fatalf("after repair: %v %v", names, intake)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		snapshot, err := connSnapshot(q)
		if err != nil {
			return err
		}
		for _, id := range []string{"rd", "w2", "missing"} {
			c := snapshot.Connections[names[id]]
			if c.Access == nil || c.Access.Grant != id || c.Intake != "all" || slices.Contains(c.Tools, "sql_execute") != (id == "w2") {
				t.Errorf("snapshot did not serve grant %s on %s", id, names[id])
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repair()
	if again, _ := state(); !maps.Equal(names, again) {
		t.Fatalf("second repair renamed a grant: %v", again)
	}

	readRoute()

	// Normal provisioning settlement allocates the next free name even when it races a startup repair
	// retry and has a legacy reservation for the open read route.
	lifecycleSQL(t, e, `INSERT INTO access_grant (id, project_id, server_id, kind, level, request_id, asked_by, state, payload)
		VALUES ('w3', 'cz', 'pds20', 'postgres', 'write', 'w3', 'owner@trial.test', 'provisioning', '{"connection":"cz-pds20-postgres","scope":{"database":"third"}}')`)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		g, _, err := accessGrantGet(q, "w3")
		if err != nil {
			return err
		}
		return accessWorkRecord(q, time.Now(), g, "provision", accessOutcome{})
	}); err != nil {
		t.Fatal(err)
	}
	if names, intake := state(); names["w3"] != "cz-pds20-postgres-write-2" || intake[names["w3"]] != "all" {
		t.Fatalf("new grant's connection: %v %v", names, intake)
	}
	readRoute()
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		g, _, err := accessGrantGet(q, "w3")
		if err != nil {
			return err
		}
		g.ServerID = strings.Repeat("a", 80)
		name, err := accessConnName(q, g)
		if err == nil && !connName.MatchString(name) {
			t.Errorf("operator tools reject the allocated connection name %q", name)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Restore the write tool set even when intake was already open. Leave another provider's connection alone.
	lifecycleSQL(t, e, `UPDATE api_connection SET payload = jsonb_set(payload, '{tools}', '["sql_query","sql_schema"]')
		WHERE name = 'cz-pds20-postgres-write';
		INSERT INTO api_connection (id, name, provider, payload)
		VALUES ('connection:cz-files', 'cz-files', 'project-files', '{"intake":"all"}');
		UPDATE access_grant SET payload = jsonb_set(payload, '{connection}', '"cz-files"') WHERE id = 'missing'`)
	repair()
	if names, intake := state(); names["missing"] != "cz-pds20-postgres-read-2" || intake[names["missing"]] != "all" {
		t.Fatalf("repair of mismatched connection: %v %v", names, intake)
	}
	revoke("rd")
	if _, intake := state(); intake["cz-pds20-postgres"] != "paused" || intake["cz-pds20-postgres-write"] != "all" {
		t.Fatalf("after the last holder's revoke: %v", intake)
	}
}
