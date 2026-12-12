package main

import (
	"fmt"
	"strings"
	"testing"
)

// Requirement: the mirror of the application role (owner decision 2026-12-12, docs/designs/fleet-project-access.md
// #mirror-of-the-application-role) on a real PostgreSQL: pg-group copies the application role's table, column, sequence
// and function privileges into the group role minus Closed (excluded tables, their views and hidden columns), pg-member
// makes the grant's login role its only member, and a write through a trigger that calls a function the owner kept from
// PUBLIC works; a migration's new table and function follow on the next mirror; privileges nobody asked for are drift
// and are taken away; the probe updates a real row through its triggers and fails with the database's reason when a
// trigger cannot run; a read group copies SELECT only; revoke drops the group with its last member. Risk: the agent
// inherits the application role's or the owner's rights, a Closed table opens through a view, or a migration breaks
// writes again.
func TestFleetProvisionPGMirror(t *testing.T) {
	psql, recipe := fleetProvisionPG(t)
	psql("app", `CREATE ROLE app_owner NOLOGIN; CREATE ROLE app_rw NOLOGIN; CREATE ROLE app_admin SUPERUSER NOLOGIN;
		ALTER DATABASE app OWNER TO app_owner; GRANT CREATE ON SCHEMA public TO app_owner`)
	migrate := func(sql string) { psql("app", "SET ROLE app_owner; "+sql) }
	migrate(`ALTER DEFAULT PRIVILEGES FOR ROLE app_owner REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
		CREATE TABLE events(id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text, name_len int GENERATED ALWAYS AS (length(name)) STORED) PARTITION BY RANGE (id);
		CREATE TABLE events_first PARTITION OF events FOR VALUES FROM (1) TO (2);
		CREATE TABLE events_rest PARTITION OF events FOR VALUES FROM (2) TO (MAXVALUE);
		CREATE TABLE i18n_audit_log(id serial PRIMARY KEY, event_id int, hash text);
		CREATE FUNCTION i18n_source_hash(t text) RETURNS text LANGUAGE sql AS 'SELECT md5(t)';
		CREATE FUNCTION events_audit() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN
			INSERT INTO i18n_audit_log(event_id, hash) VALUES (NEW.id, i18n_source_hash(NEW.name)); RETURN NEW; END$$;
		CREATE TRIGGER events_audit AFTER UPDATE ON events FOR EACH ROW EXECUTE FUNCTION events_audit();
		CREATE TABLE a_inherited(id int, name text);
		CREATE TABLE a_inherited_child() INHERITS (a_inherited);
		CREATE TRIGGER audit_inherited AFTER UPDATE ON a_inherited FOR EACH ROW EXECUTE FUNCTION events_audit();
		INSERT INTO a_inherited_child VALUES (1, 'a');
		CREATE TABLE a_conditional(id int, name text);
		CREATE TRIGGER audit_conditional AFTER UPDATE ON a_conditional FOR EACH ROW WHEN (OLD.name <> NEW.name) EXECUTE FUNCTION events_audit();
		CREATE TABLE a_replica(id int, name text);
		CREATE TRIGGER audit_replica AFTER UPDATE ON a_replica FOR EACH ROW EXECUTE FUNCTION events_audit();
		ALTER TABLE a_replica ENABLE REPLICA TRIGGER audit_replica;
		INSERT INTO a_conditional VALUES (1, 'a'); INSERT INTO a_replica VALUES (1, 'a');
		CREATE TABLE sessions(id serial, token text); CREATE VIEW session_report AS SELECT token FROM sessions; CREATE VIEW session_count AS SELECT count(*) FROM session_report;
		CREATE TABLE app_users(id int PRIMARY KEY, email text, password_hash text);
		CREATE VIEW user_emails AS SELECT id, email FROM app_users; CREATE VIEW user_secrets AS SELECT id, password_hash FROM app_users;
		CREATE VIEW user_row AS SELECT id, to_jsonb(u) AS row_data FROM app_users u;
		CREATE VIEW user_open_row AS SELECT u.email, to_jsonb(e) AS event_data FROM app_users u CROSS JOIN events e;
		CREATE TABLE profiles(id int, bio text, verified bool);
		CREATE TABLE auth_tokens(id int, t text) PARTITION BY RANGE (id); CREATE TABLE auth_tokens_p1 PARTITION OF auth_tokens FOR VALUES FROM (0) TO (100);
		INSERT INTO events(name) VALUES ('a'), ('b'); INSERT INTO app_users VALUES (1, 'a@x', 'h'); INSERT INTO sessions(token) VALUES ('s');
		GRANT SELECT(name), UPDATE(name) ON events TO app_rw;
		GRANT INSERT, DELETE, TRUNCATE ON events TO app_rw;
		GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE ON a_conditional, a_inherited, a_replica, i18n_audit_log, sessions, app_users, auth_tokens, auth_tokens_p1 TO app_rw;
		GRANT SELECT ON session_report, session_count, user_emails, user_secrets, user_row, user_open_row TO app_rw;
		GRANT SELECT (id, bio), UPDATE (bio) ON profiles TO app_rw;
		GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA public TO app_rw;
		GRANT EXECUTE ON FUNCTION i18n_source_hash(text), events_audit() TO app_rw`)
	const group, login, rules = "fleet_app_app_write", "fleet_app_aaa111", "*,-sessions,-auth_tokens,%app_users:!password_hash"
	out, err := recipe("pg-group " + group + " app app_rw " + rules + " write")
	if err != nil || !strings.Contains(out, "mirror "+group+" of app_rw") || !strings.Contains(out, "0 revoked") || strings.Contains(out, "drift") {
		t.Fatalf("pg-group: %v\n%s", err, out)
	}
	if out, err := recipe("pg-member " + login + " app " + group + " write"); err != nil {
		t.Fatalf("pg-member: %v\n%s", err, out)
	}
	probe := func(role, tables, level, group string) (string, error) {
		return recipe(strings.TrimSpace("probe-pg " + role + " app " + tables + " " + level + " " + group))
	}
	out, err = probe(login, rules, "write", group)
	if err != nil || !strings.Contains(out, "member of "+group) || !strings.Contains(out, "write ok app.events (one row updated, its triggers ran, rolled back)") ||
		!strings.Contains(out, "excluded refused app.sessions") || !strings.Contains(out, "hidden refused app.app_users.password_hash") || strings.Contains(out, "drift") {
		t.Fatalf("probe-pg: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(psql("app", "SELECT count(*) FROM i18n_audit_log")); got != "0" {
		t.Fatalf("the probe's write was not rolled back: %s audit rows", got)
	}
	// The audit sequence advances outside the rollback. Both partitions have a row at the same ctid.
	if got := strings.TrimSpace(psql("app", "SELECT last_value, is_called FROM i18n_audit_log_id_seq")); got != "1|t" {
		t.Fatalf("the probe must fire the trigger for exactly one row: audit sequence = %s", got)
	}
	migrate(`ALTER TABLE ONLY events_first DISABLE TRIGGER events_audit;
		ALTER TABLE ONLY events_rest DISABLE TRIGGER events_audit;
		CREATE TRIGGER leaf_audit AFTER UPDATE ON events_first FOR EACH ROW EXECUTE FUNCTION events_audit();
		CREATE TRIGGER leaf_audit AFTER UPDATE ON events_rest FOR EACH ROW EXECUTE FUNCTION events_audit();`)
	if out, err := probe(login, rules, "write", group); err != nil || !strings.Contains(out, "write ok app.events (one row updated, its triggers ran, rolled back)") {
		t.Fatalf("the probe missed a row trigger owned by the selected leaf: %v\n%s", err, out)
	}
	migrate(`DROP TRIGGER leaf_audit ON events_first; DROP TRIGGER leaf_audit ON events_rest;
		ALTER TABLE ONLY events_first ENABLE TRIGGER events_audit;
		ALTER TABLE ONLY events_rest ENABLE TRIGGER events_audit;`)
	priv := func(sql string) string { return strings.TrimSpace(psql("app", sql)) }
	expect := func(when string, checks map[string]string) {
		t.Helper()
		for sql, want := range checks {
			if got := priv(sql); got != want {
				t.Errorf("%s: %s: %s, want %s", when, sql, got, want)
			}
		}
	}
	expect("after mirror", map[string]string{
		"SELECT has_column_privilege('" + login + "', 'events', 'name', 'SELECT')":                                       "t",
		"SELECT has_column_privilege('" + login + "', 'events', 'name', 'UPDATE')":                                       "t",
		"SELECT has_table_privilege('" + login + "', 'events', 'SELECT, UPDATE')":                                        "f",
		"SELECT has_table_privilege('" + login + "', 'events', 'TRUNCATE')":                                              "f",
		"SELECT has_table_privilege('" + login + "', 'i18n_audit_log', 'INSERT')":                                        "t",
		"SELECT has_sequence_privilege('" + login + "', 'i18n_audit_log_id_seq', 'USAGE')":                               "t",
		"SELECT has_function_privilege('" + login + "', 'i18n_source_hash(text)', 'EXECUTE')":                            "t",
		"SELECT has_table_privilege('" + login + "', 'sessions', 'SELECT')":                                              "f",
		"SELECT has_table_privilege('" + login + "', 'session_report', 'SELECT')":                                        "f",
		"SELECT has_table_privilege('" + login + "', 'session_count', 'SELECT')":                                         "f",
		"SELECT has_table_privilege('" + login + "', 'user_secrets', 'SELECT')":                                          "f",
		"SELECT has_table_privilege('" + login + "', 'user_row', 'SELECT')":                                              "f",
		"SELECT has_sequence_privilege('" + login + "', 'sessions_id_seq', 'USAGE, SELECT, UPDATE')":                     "f",
		"SELECT has_table_privilege('" + login + "', 'user_emails', 'SELECT')":                                           "t",
		"SELECT has_table_privilege('" + login + "', 'auth_tokens_p1', 'SELECT')":                                        "f",
		"SELECT has_column_privilege('" + login + "', 'app_users', 'email', 'SELECT')":                                   "t",
		"SELECT has_column_privilege('" + login + "', 'app_users', 'email', 'UPDATE')":                                   "t",
		"SELECT has_column_privilege('" + login + "', 'app_users', 'password_hash', 'SELECT')":                           "f",
		"SELECT has_column_privilege('" + login + "', 'app_users', 'password_hash', 'UPDATE')":                           "f",
		"SELECT has_table_privilege('" + login + "', 'app_users', 'DELETE')":                                             "t",
		"SELECT has_column_privilege('" + login + "', 'profiles', 'bio', 'UPDATE')":                                      "t",
		"SELECT has_column_privilege('" + login + "', 'profiles', 'verified', 'SELECT')":                                 "f",
		"SELECT pg_has_role('" + login + "', 'app_rw', 'MEMBER') OR pg_has_role('" + login + "', 'app_owner', 'MEMBER')": "f",
		"SELECT pg_has_role('" + group + "', 'app_rw', 'MEMBER')":                                                        "f",
		"SELECT count(*) FROM pg_auth_members WHERE member = '" + login + "'::regrole":                                   "1",
		"SELECT rolcanlogin FROM pg_roles WHERE rolname = '" + group + "'":                                               "f",
		"SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a WHERE a.grantee = '" + login + "'::regrole":             "0",
		"SELECT shobj_description('" + group + "'::regrole, 'pg_authid')":                                                "fleet group: app write mirror of app_rw",
	})
	for name, want := range map[string]string{"user_row": "t", "user_emails": "f", "user_open_row": "f", "auth_tokens_p1": "t", "sessions_id_seq": "t"} {
		if out, err := recipe(fmt.Sprintf("pg-closed app %s %x", rules, name)); err != nil || strings.TrimSpace(out) != want {
			t.Errorf("Closed classification for %s: %v\n%s", name, err, out)
		}
	}
	for _, privilege := range []string{"SELECT ON user_row", "USAGE ON SEQUENCE sessions_id_seq", "SELECT (password_hash) ON app_users"} {
		migrate("GRANT " + privilege + " TO PUBLIC")
		if out, err := recipe("pg-group " + group + " app app_rw " + rules + " write"); err == nil || !strings.Contains(out, "accessible through PUBLIC") {
			t.Errorf("mirror accepted a PUBLIC grant on Closed: %v\n%s", err, out)
		}
		if out, err := probe(login, rules, "write", group); err == nil || !strings.Contains(out, "has privileges on Closed object") {
			t.Errorf("probe accepted a PUBLIC grant on Closed: %v\n%s", err, out)
		}
		migrate("REVOKE " + privilege + " FROM PUBLIC")
	}
	// A second run changes nothing.
	if out, err := recipe("pg-group " + group + " app app_rw " + rules + " write"); err != nil || strings.Contains(out, "drift") || !strings.Contains(out, "0 granted, 0 revoked") {
		t.Fatalf("pg-group again: %v\n%s", err, out)
	}
	// A migration adds a table and a function and grants them to the application role: the next mirror copies them.
	migrate(`CREATE TABLE venues(id serial PRIMARY KEY, name text); CREATE FUNCTION venue_slug(t text) RETURNS text LANGUAGE sql AS 'SELECT lower(t)';
		GRANT SELECT, INSERT, UPDATE, DELETE ON venues TO app_rw; GRANT USAGE ON SEQUENCE venues_id_seq TO app_rw; GRANT EXECUTE ON FUNCTION venue_slug(text) TO app_rw`)
	if got := priv("SELECT has_table_privilege('" + login + "', 'venues', 'INSERT')"); got != "f" {
		t.Fatalf("a new table is open before the mirror: %s", got)
	}
	// Drift: privileges the group should not have, and one on the login role itself.
	psql("app", "GRANT TRUNCATE ON events TO "+group+"; GRANT SELECT ON sessions TO "+group+"; GRANT UPDATE ON profiles TO "+login)
	out, err = recipe("pg-group " + group + " app app_rw " + rules + " write")
	for _, want := range []string{"drift grant INSERT on table public.venues", "drift grant EXECUTE on routine public.venue_slug(text)", "drift grant USAGE on sequence public.venues_id_seq",
		"drift revoke TRUNCATE on table public.events", "drift revoke SELECT on table public.sessions"} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("mirror after a migration lacks %q: %v\n%s", want, err, out)
		}
	}
	expect("after migration", map[string]string{
		"SELECT has_table_privilege('" + login + "', 'venues', 'INSERT')":                "t",
		"SELECT has_function_privilege('" + login + "', 'venue_slug(text)', 'EXECUTE')":  "t",
		"SELECT has_table_privilege('" + login + "', 'sessions', 'SELECT')":              "f",
		"SELECT has_table_privilege('" + group + "', 'events', 'TRUNCATE')":              "f",
		"SELECT has_column_privilege('" + login + "', 'profiles', 'verified', 'UPDATE')": "t", // the hand grant, reported below
	})
	if out, err := probe(login, rules, "write", group); err != nil || !strings.Contains(out, "drift direct UPDATE on profiles") {
		t.Fatalf("probe does not report the hand grant: %v\n%s", err, out)
	}
	psql("app", "REVOKE UPDATE ON profiles FROM "+login)
	// The application role loses a privilege: the next mirror takes it away, and the probe names the trigger's refusal.
	migrate("REVOKE EXECUTE ON FUNCTION i18n_source_hash(text) FROM app_rw")
	if out, err := recipe("pg-group " + group + " app app_rw " + rules + " write"); err != nil || !strings.Contains(out, "drift revoke EXECUTE on routine public.i18n_source_hash(text)") {
		t.Fatalf("mirror after a revoke: %v\n%s", err, out)
	}
	if out, err := probe(login, rules, "write", group); err == nil || !strings.Contains(out, "cannot update app.events through its triggers") || !strings.Contains(out, "permission denied for function i18n_source_hash") {
		t.Fatalf("probe passes with a trigger that cannot run: %v\n%s", err, out)
	}
	migrate("GRANT EXECUTE ON FUNCTION i18n_source_hash(text) TO app_rw")
	// Refused application roles: the owner, a member of it, a superuser; a group of another mirror.
	psql("app", "CREATE ROLE app_ownerish NOLOGIN IN ROLE app_owner")
	for app, want := range map[string]string{"app_owner": "owner of app", "app_ownerish": "owner of app", "app_admin": "superuser", "missing_role": "does not exist"} {
		if out, err := recipe("pg-group fleet_app_app_x_write app " + app + " * write"); err == nil || !strings.Contains(out, want) {
			t.Errorf("pg-group with %s: %v\n%s", app, err, out)
		}
	}
	if out, err := recipe("pg-group " + group + " app app_ownerish * read"); err == nil {
		t.Errorf("an existing group was taken over: %s", out)
	}
	if out, err := recipe("pg-group " + group + " app fleet_x * write"); err == nil || !strings.Contains(out, "bad application role") {
		t.Errorf("a Fleet role as application role: %v\n%s", err, out)
	}
	// A read group copies SELECT only.
	const readGroup, reader = "fleet_app_app_read", "fleet_app_bbb222"
	if out, err := recipe("pg-group " + readGroup + " app app_rw *,-sessions read"); err != nil {
		t.Fatalf("pg-group read: %v\n%s", err, out)
	}
	if out, err := recipe("pg-member " + reader + " app " + readGroup + " read"); err != nil {
		t.Fatalf("pg-member read: %v\n%s", err, out)
	}
	if out, err := probe(reader, "*,-sessions", "read", readGroup); err != nil || !strings.Contains(out, "write refused") {
		t.Fatalf("probe read: %v\n%s", err, out)
	}
	expect("read group", map[string]string{
		"SELECT has_column_privilege('" + reader + "', 'events', 'name', 'SELECT')":             "t",
		"SELECT has_table_privilege('" + reader + "', 'events', 'INSERT')":                      "f",
		"SELECT has_function_privilege('" + reader + "', 'venue_slug(text)', 'EXECUTE')":        "f",
		"SELECT has_column_privilege('" + reader + "', 'app_users', 'password_hash', 'SELECT')": "t", // no columns rule on this read grant
	})
	// Grants whose only write privilege is INSERT prove their permission without claiming a trigger ran.
	psql("app", "CREATE ROLE app_insert NOLOGIN")
	migrate("CREATE TABLE insert_only(value int GENERATED ALWAYS AS IDENTITY); GRANT SELECT(name) ON events TO app_insert; GRANT INSERT(value) ON insert_only TO app_insert")
	const insertGroup, inserter = "fleet_app_insert_write", "fleet_app_ddd444"
	if out, err := recipe("pg-group " + insertGroup + " app app_insert * write"); err != nil {
		t.Fatalf("pg-group insert only: %v\n%s", err, out)
	}
	if out, err := recipe("pg-member " + inserter + " app " + insertGroup + " write"); err != nil {
		t.Fatalf("pg-member insert only: %v\n%s", err, out)
	}
	if out, err := probe(inserter, "*", "write", insertGroup); err != nil || !strings.Contains(out, "write privilege ok app (trigger execution unverified)") {
		t.Fatalf("probe insert only: %v\n%s", err, out)
	}
	if out, err := recipe("revoke-pg " + inserter + " app " + insertGroup); err != nil {
		t.Fatalf("revoke inserter: %v\n%s", err, out)
	}
	// Revoke: the group stays while a member is left, and goes with its last member.
	if out, err := recipe("pg-member fleet_app_ccc333 app " + group + " write"); err != nil {
		t.Fatalf("second member: %v\n%s", err, out)
	}
	if out, err := recipe("revoke-pg " + login + " app " + group); err != nil || !strings.Contains(out, "group "+group+" kept (1 members)") {
		t.Fatalf("revoke one member: %v\n%s", err, out)
	}
	if out, err := recipe("revoke-pg fleet_app_ccc333 app " + group); err != nil || !strings.Contains(out, "group "+group+" dropped") {
		t.Fatalf("revoke the last member: %v\n%s", err, out)
	}
	if out, err := recipe("pg-group " + group + " app app_rw " + rules + " write fleet_app_ccc333"); err == nil || !strings.Contains(out, "no longer belongs to group") {
		t.Fatalf("a pending self-heal recreated a revoked group: %v\n%s", err, out)
	}
	if out, err := recipe("revoke-pg " + reader + " app " + readGroup); err != nil || !strings.Contains(out, "dropped") {
		t.Fatalf("revoke reader: %v\n%s", err, out)
	}
	expect("after revoke", map[string]string{
		"SELECT count(*) FROM pg_roles WHERE rolname LIKE 'fleet_%'":                                                                            "0",
		"SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a WHERE a.grantee::regrole::text LIKE 'fleet_%'":                                 "0",
		"SELECT has_column_privilege('app_rw', 'events', 'name', 'UPDATE') AND has_function_privilege('app_rw', 'venue_slug(text)', 'EXECUTE')": "t",
	})
}
