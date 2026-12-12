package main

import (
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
		CREATE TABLE events(id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text, name_len int GENERATED ALWAYS AS (length(name)) STORED);
		CREATE TABLE i18n_audit_log(id serial PRIMARY KEY, event_id int, hash text);
		CREATE FUNCTION i18n_source_hash(t text) RETURNS text LANGUAGE sql AS 'SELECT md5(t)';
		CREATE FUNCTION events_audit() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN
			INSERT INTO i18n_audit_log(event_id, hash) VALUES (NEW.id, i18n_source_hash(NEW.name)); RETURN NEW; END$$;
		CREATE CONSTRAINT TRIGGER events_audit AFTER UPDATE ON events DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION events_audit();
		CREATE TABLE sessions(token text); CREATE VIEW session_report AS SELECT token FROM sessions; CREATE VIEW session_count AS SELECT count(*) FROM session_report;
		CREATE TABLE app_users(id int PRIMARY KEY, email text, password_hash text);
		CREATE VIEW user_emails AS SELECT id, email FROM app_users; CREATE VIEW user_secrets AS SELECT id, password_hash FROM app_users;
		CREATE TABLE profiles(id int, bio text, verified bool);
		CREATE TABLE auth_tokens(id int, t text) PARTITION BY RANGE (id); CREATE TABLE auth_tokens_p1 PARTITION OF auth_tokens FOR VALUES FROM (0) TO (100);
		INSERT INTO events(name) VALUES ('a'), ('b'); INSERT INTO app_users VALUES (1, 'a@x', 'h'); INSERT INTO sessions VALUES ('s');
		GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE ON events, i18n_audit_log, sessions, app_users, auth_tokens, auth_tokens_p1 TO app_rw;
		GRANT SELECT ON session_report, session_count, user_emails, user_secrets TO app_rw;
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
	if err != nil || !strings.Contains(out, "member of "+group) || !strings.Contains(out, "write ok app.events (one row updated, a trigger ran, rolled back)") ||
		!strings.Contains(out, "excluded refused app.sessions") || !strings.Contains(out, "hidden refused app.app_users.password_hash") || strings.Contains(out, "drift") {
		t.Fatalf("probe-pg: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(psql("app", "SELECT count(*) FROM i18n_audit_log")); got != "0" {
		t.Fatalf("the probe's write was not rolled back: %s audit rows", got)
	}
	migrate("GRANT SELECT ON session_report TO PUBLIC")
	if out, err := recipe("pg-group " + group + " app app_rw " + rules + " write " + login); err == nil ||
		!strings.Contains(out, "Closed object public.session_report is accessible to PUBLIC") {
		t.Fatalf("PUBLIC exposes a Closed view: %v\n%s", err, out)
	}
	migrate("REVOKE SELECT ON session_report FROM PUBLIC")
	if out, err := recipe("pg-group " + group + " app app_rw " + rules + " write " + login + " ?session_report"); err == nil ||
		!strings.Contains(out, "FL002: Denied relation is Closed") {
		t.Fatalf("classify a denied Closed-derived view: %v\n%s", err, out)
	}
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
		"SELECT has_table_privilege('" + login + "', 'events', 'SELECT, INSERT, UPDATE, DELETE')":                        "t",
		"SELECT has_table_privilege('" + login + "', 'events', 'TRUNCATE')":                                              "f",
		"SELECT has_table_privilege('" + login + "', 'i18n_audit_log', 'INSERT')":                                        "t",
		"SELECT has_sequence_privilege('" + login + "', 'i18n_audit_log_id_seq', 'USAGE')":                               "t",
		"SELECT has_function_privilege('" + login + "', 'i18n_source_hash(text)', 'EXECUTE')":                            "t",
		"SELECT has_table_privilege('" + login + "', 'sessions', 'SELECT')":                                              "f",
		"SELECT has_table_privilege('" + login + "', 'session_report', 'SELECT')":                                        "f",
		"SELECT has_table_privilege('" + login + "', 'session_count', 'SELECT')":                                         "f",
		"SELECT has_table_privilege('" + login + "', 'user_secrets', 'SELECT')":                                          "f",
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
	migrate(`DROP TRIGGER events_audit ON events;
		CREATE TRIGGER events_audit AFTER UPDATE ON events FOR EACH ROW WHEN (OLD.name IS DISTINCT FROM NEW.name) EXECUTE FUNCTION events_audit()`)
	if out, err := probe(login, rules, "write", group); err == nil || !strings.Contains(out, "updated a row but no UPDATE trigger was observed") {
		t.Fatalf("probe claimed the conditional trigger ran: %v\n%s", err, out)
	}
	migrate(`DROP TRIGGER events_audit ON events;
		CREATE TABLE part_events (id int, data text) PARTITION BY RANGE (id);
		CREATE TABLE part_events_a PARTITION OF part_events FOR VALUES FROM (0) TO (10);
		CREATE TABLE part_events_b PARTITION OF part_events FOR VALUES FROM (10) TO (20);
		INSERT INTO part_events VALUES (1, 'a'), (11, 'b');
		CREATE FUNCTION part_audit() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN
			IF EXISTS (SELECT FROM i18n_audit_log) THEN RAISE EXCEPTION 'probe touched more than one row'; END IF;
			INSERT INTO i18n_audit_log(event_id) VALUES (NEW.id); RETURN NEW; END$$;
		CREATE TRIGGER part_audit AFTER UPDATE ON part_events FOR EACH ROW EXECUTE FUNCTION part_audit();
		GRANT SELECT (data), UPDATE (data) ON part_events TO app_rw; GRANT EXECUTE ON FUNCTION part_audit() TO app_rw`)
	if out, err := recipe("pg-group " + group + " app app_rw " + rules + " write " + login); err != nil {
		t.Fatalf("mirror the partitioned table: %v\n%s", err, out)
	}
	if out, err := probe(login, rules, "write", group); err != nil || !strings.Contains(out, "write ok app.part_events (one row updated, a trigger ran, rolled back)") {
		t.Fatalf("probe across partitions: %v\n%s", err, out)
	}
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
		"SELECT has_table_privilege('" + reader + "', 'events', 'SELECT')":                      "t",
		"SELECT has_table_privilege('" + reader + "', 'events', 'INSERT')":                      "f",
		"SELECT has_function_privilege('" + reader + "', 'venue_slug(text)', 'EXECUTE')":        "f",
		"SELECT has_column_privilege('" + reader + "', 'app_users', 'password_hash', 'SELECT')": "t", // no columns rule on this read grant
	})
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
	if out, err := recipe("revoke-pg " + reader + " app " + readGroup); err != nil || !strings.Contains(out, "dropped") {
		t.Fatalf("revoke reader: %v\n%s", err, out)
	}
	if out, err := recipe("pg-group " + group + " app app_rw " + rules + " write " + login); err == nil ||
		!strings.Contains(out, "is no longer a member of "+group) {
		t.Fatalf("stale mirror after last member's revoke: %v\n%s", err, out)
	}
	psql("app", "CREATE ROLE app_insert NOLOGIN")
	migrate("CREATE TABLE anchor (id int); GRANT SELECT ON anchor TO app_insert; " +
		"CREATE TABLE insert_only (id int GENERATED ALWAYS AS IDENTITY); GRANT INSERT ON insert_only TO app_insert")
	if out, err := recipe("pg-group " + group + " app app_insert * write"); err != nil {
		t.Fatalf("mirror INSERT without DELETE: %v\n%s", err, out)
	}
	if out, err := recipe("pg-member " + login + " app " + group + " write"); err != nil {
		t.Fatalf("login for INSERT without DELETE: %v\n%s", err, out)
	}
	if out, err := probe(login, "*", "write", group); err != nil || !strings.Contains(out, "write ok app.insert_only (empty write:") {
		t.Fatalf("probe for INSERT without DELETE: %v\n%s", err, out)
	}
	migrate("ALTER TABLE insert_only RENAME TO \"write\tsegment\"")
	if out, err := probe(login, "*", "write", group); err != nil || !strings.Contains(out, "write ok app.\"write\tsegment\" (empty write:") {
		t.Fatalf("probe with a delimiter in an identifier: %v\n%s", err, out)
	}
	if out, err := recipe("revoke-pg " + login + " app " + group); err != nil {
		t.Fatalf("revoke INSERT grant: %v\n%s", err, out)
	}
	expect("after revoke", map[string]string{
		"SELECT count(*) FROM pg_roles WHERE rolname LIKE 'fleet_%'":                                                                   "0",
		"SELECT count(*) FROM pg_class c, aclexplode(c.relacl) a WHERE a.grantee::regrole::text LIKE 'fleet_%'":                        "0",
		"SELECT has_table_privilege('app_rw', 'events', 'UPDATE') AND has_function_privilege('app_rw', 'venue_slug(text)', 'EXECUTE')": "t",
	})
}
