package main

import (
	"fmt"
	"maps"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Requirement: fleet-provision's pg-user and probe-pg recipes give a write grant with a deny list exactly its
// privileges on a real PostgreSQL: full DML on the other tables, nothing on the excluded ones, SELECT only on the
// read-only ones, and column grants (UPDATE on the listed columns, SELECT on all but the hidden ones) on a by-column
// table. A private throwaway cluster stands in for the server; runuser and psql are shims that reach its socket, so
// the script runs unchanged.
func TestFleetProvisionPGWriteRecipe(t *testing.T) {
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	if os.Geteuid() == 0 {
		pgUnavailable(t, "postgres unavailable: initdb cannot run as root")
	}
	bin, err := findPostgresBinDir()
	if err != nil {
		pgUnavailable(t, "postgres unavailable: %v", err)
	}
	dir, err := os.MkdirTemp("/tmp", "fprov-") // a Unix socket path must stay short
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(dir, "d")
	const port = "5433"
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := osexec.Command(filepath.Join(bin, name), args...)
		cmd.Env = pgChildEnv()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() {
		cmd := osexec.Command(filepath.Join(bin, "pg_ctl"), "-D", data, "-m", "immediate", "stop")
		cmd.Env = pgChildEnv()
		_ = cmd.Run()
		_ = os.RemoveAll(dir)
	})
	run("initdb", "-D", data, "-U", "postgres", "-A", "trust", "-E", "UTF8", "--no-instructions", "--no-sync")
	if err := os.WriteFile(filepath.Join(data, "pg_hba.conf"), []byte("local all postgres trust\nlocal all all scram-sha-256\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("pg_ctl", "-D", data, "-l", filepath.Join(dir, "log"), "-w", "-o", fmt.Sprintf("-k %s -p %s -c listen_addresses=", dir, port), "start")
	psql := func(db, sql string) string {
		t.Helper()
		return run("psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-h", dir, "-p", port, "-U", "postgres", "-d", db, "-c", sql)
	}
	psql("postgres", "CREATE DATABASE app")
	psql("app", `CREATE TABLE events(id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text, name_len int GENERATED ALWAYS AS (length(name)) STORED);
		CREATE TABLE sessions(token text); CREATE VIEW session_report AS SELECT token FROM sessions;
		CREATE TABLE notes(id int);
		CREATE TABLE email_sends(id int); CREATE TABLE app_users(id int PRIMARY KEY, email text, banned_until text, password_hash text);
		INSERT INTO app_users VALUES (1, 'a@x', NULL, 'h'); INSERT INTO email_sends VALUES (1); INSERT INTO sessions VALUES ('s');
		REVOKE CREATE ON SCHEMA public FROM PUBLIC`)

	shims := filepath.Join(dir, "bin")
	_ = os.MkdirAll(shims, 0o755)
	// runuser -u postgres -- psql ...: the superuser over the cluster's socket.
	_ = os.WriteFile(filepath.Join(shims, "runuser"), fmt.Appendf(nil, "#!/bin/bash\nshift 3\nexec \"$@\" -h %q -p %q\n", dir, port), 0o755)
	// Route the probe and its passfile entry to the fixture socket, leaving libpq's
	// choice of user and password source to the unmodified client.
	shim := fmt.Sprintf(`#!/bin/bash
set -eu
args=()
for a in "$@"; do case "$a" in 127.0.0.1) args+=(%q) ;; 5432) args+=(%q) ;; *) args+=("$a") ;; esac; done
if [[ -n "${PGPASSFILE:-}" ]]; then
	umask 077
	sed 's/^127\.0\.0\.1:5432:/*:*:/' "$PGPASSFILE" > %q
	export PGPASSFILE=%q
fi
exec %q "${args[@]}"
`, dir, port, filepath.Join(dir, "probe-pass"), filepath.Join(dir, "probe-pass"), filepath.Join(bin, "psql"))
	if err := os.WriteFile(filepath.Join(shims, "psql"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	const fixturePassword = "pw0123456789abcdefghijkl"
	recipe := func(command string, env ...string) (string, error) {
		cmd := osexec.Command("bash", "fleet-provision.sh")
		cmd.Env = append(pgChildEnv(), "PATH="+shims+":"+os.Getenv("PATH"), "PGUSER=postgres",
			"PGPASSFILE=", "HOME="+dir, "SSH_ORIGINAL_COMMAND="+command)
		cmd.Env = append(cmd.Env, env...)
		cmd.Stdin = strings.NewReader(fixturePassword + "\n")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	tables := "*,-sessions,=email_sends,%app_users:banned_until:!password_hash"
	if out, err := recipe("pg-user fleet_app_abc123 app " + tables + " write"); err != nil {
		t.Fatalf("pg-user: %v\n%s", err, out)
	}
	if out, err := recipe("probe-pg fleet_app_abc123 app " + tables + " write"); err != nil || !strings.Contains(out, "write ok") ||
		!strings.Contains(out, "read only app.email_sends") || !strings.Contains(out, "hidden refused app.app_users.password_hash") || !strings.Contains(out, "excluded refused app.sessions") {
		t.Fatalf("probe-pg: %v\n%s", err, out)
	}
	priv := func(sql string) string { return strings.TrimSpace(psql("app", sql)) }
	checks := map[string]string{
		"SELECT has_table_privilege('fleet_app_abc123', 'events', 'INSERT, UPDATE, DELETE')":                                 "t",
		"SELECT has_sequence_privilege('fleet_app_abc123', 'events_id_seq', 'USAGE')":                                        "t",
		"SELECT has_table_privilege('fleet_app_abc123', 'sessions', 'SELECT')":                                               "f",
		"SELECT has_table_privilege('fleet_app_abc123', 'session_report', 'SELECT')":                                         "f",
		"SELECT has_table_privilege('fleet_app_abc123', 'session_report', 'UPDATE')":                                         "f",
		"SELECT has_table_privilege('fleet_app_abc123', 'email_sends', 'SELECT')":                                            "t",
		"SELECT has_table_privilege('fleet_app_abc123', 'email_sends', 'INSERT')":                                            "f",
		"SELECT has_table_privilege('fleet_app_abc123', 'app_users', 'DELETE')":                                              "f",
		"SELECT has_table_privilege('fleet_app_abc123', 'app_users', 'INSERT')":                                              "f",
		"SELECT has_column_privilege('fleet_app_abc123', 'app_users', 'banned_until', 'UPDATE')":                             "t",
		"SELECT has_column_privilege('fleet_app_abc123', 'app_users', 'email', 'UPDATE')":                                    "f",
		"SELECT has_column_privilege('fleet_app_abc123', 'app_users', 'email', 'SELECT')":                                    "t",
		"SELECT has_column_privilege('fleet_app_abc123', 'app_users', 'password_hash', 'SELECT')":                            "f",
		"SELECT rolconfig::text LIKE '%default_transaction_read_only=off%' FROM pg_roles WHERE rolname = 'fleet_app_abc123'": "t",
	}
	checkPrivileges(t, priv, checks, "")
	invalid := "*,-sessions,=email_sends,%app_users:missing_column:!password_hash"
	if out, err := recipe("pg-user fleet_app_abc123 app " + invalid + " write"); err == nil || !strings.Contains(out, "missing_column") {
		t.Fatalf("invalid replacement should fail during privilege update: %v\n%s", err, out)
	}
	checkPrivileges(t, priv, checks, "after failed replacement, ")
	// The read grant's recipe still makes a role that writes nothing.
	if out, err := recipe("pg-user fleet_app_def456 app *,-sessions read", "PGOPTIONS=-c role=missing_fixture_role"); err != nil {
		t.Fatalf("pg-user read: %v\n%s", err, out)
	}
	if got := priv("SELECT has_table_privilege('fleet_app_def456', 'events', 'INSERT')"); got != "f" {
		t.Errorf("read role may insert: %s", got)
	}
	if err := os.WriteFile(filepath.Join(dir, ".pgpass"), []byte("*:*:app:fleet_app_abc123:"+fixturePassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ambient := []string{"PGUSER=fleet_app_abc123", "PGPASSWORD=wrong-fixture-password"}
	for _, table := range []string{"notes", "events"} {
		if out, err := recipe("probe-pg fleet_app_def456 app "+table+" read", ambient...); err != nil || !strings.Contains(out, "write refused app."+table) {
			t.Errorf("probe-pg read %s: %v\n%s", table, err, out)
		}
		if out, err := recipe("probe-pg fleet_app_abc123 app "+table+" read", ambient...); err == nil || !strings.Contains(out, "fleet_app_abc123 may write app."+table) {
			t.Errorf("probe-pg accepted a writable grant on %s as read-only: %v\n%s", table, err, out)
		}
	}
	columnOnly := "*,-sessions,-email_sends,-events,-notes,%app_users:banned_until:!password_hash"
	if out, err := recipe("pg-user fleet_app_ghi789 app " + columnOnly + " write"); err != nil {
		t.Fatalf("pg-user column-only writer: %v\n%s", err, out)
	}
	if out, err := recipe("probe-pg fleet_app_ghi789 app " + columnOnly + " write"); err != nil || !strings.Contains(out, "write ok app.app_users") {
		t.Fatalf("probe-pg column-only writer: %v\n%s", err, out)
	}
}

// checkPrivileges reads every privilege check in one psql call: a process per check costs more than the checks.
func checkPrivileges(t *testing.T, priv func(string) string, checks map[string]string, prefix string) {
	t.Helper()
	sqls := slices.Sorted(maps.Keys(checks))
	parts := make([]string, len(sqls))
	for i, sql := range sqls {
		parts[i] = "(" + sql + ")::text"
	}
	got := strings.Split(priv("SELECT concat_ws('|', "+strings.Join(parts, ", ")+")"), "|")
	if len(got) != len(sqls) {
		t.Fatalf("%sprivilege checks answered %d values, want %d: %q", prefix, len(got), len(sqls), got)
	}
	for i, sql := range sqls {
		if want := map[string]string{"t": "true", "f": "false"}[checks[sql]]; got[i] != want {
			t.Errorf("%s%s: %s, want %s", prefix, sql, got[i], want)
		}
	}
}
