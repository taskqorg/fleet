package main

import (
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Requirement: fleet-provision's pg-user and probe-pg recipes give a write grant with a deny list exactly its
// privileges on a real PostgreSQL: full DML on the other tables, nothing on the excluded ones, and column grants (UPDATE
// on the listed columns, SELECT on all but the hidden ones) on a by-column table; the retired read-only rule is refused.
// A private throwaway cluster stands in for the server.
func TestFleetProvisionPGWriteRecipe(t *testing.T) {
	psql, recipe := fleetProvisionPG(t)
	psql("app", `CREATE TABLE events(id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text, name_len int GENERATED ALWAYS AS (length(name)) STORED);
		CREATE TABLE sessions(token text); CREATE VIEW session_report AS SELECT token FROM sessions;
		CREATE TABLE email_sends(id int); CREATE TABLE app_users(id int PRIMARY KEY, email text, banned_until text, password_hash text);
		INSERT INTO app_users VALUES (1, 'a@x', NULL, 'h'); INSERT INTO email_sends VALUES (1); INSERT INTO sessions VALUES ('s');
		REVOKE CREATE ON SCHEMA public FROM PUBLIC`)
	if out, err := recipe("pg-user fleet_app_abc123 app *,-sessions,=email_sends write"); err == nil || !strings.Contains(out, "bad tables") {
		t.Fatalf("the read-only rule is accepted: %v\n%s", err, out)
	}
	tables := "*,-sessions,%app_users:banned_until:!password_hash"
	if out, err := recipe("pg-user fleet_app_abc123 app " + tables + " write"); err != nil {
		t.Fatalf("pg-user: %v\n%s", err, out)
	}
	if out, err := recipe("probe-pg fleet_app_abc123 app " + tables + " write"); err != nil || !strings.Contains(out, "write privilege ok app (trigger execution unverified)") ||
		!strings.Contains(out, "hidden refused app.app_users.password_hash") || !strings.Contains(out, "excluded refused app.sessions") {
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
		"SELECT has_table_privilege('fleet_app_abc123', 'email_sends', 'INSERT')":                                            "t",
		"SELECT has_table_privilege('fleet_app_abc123', 'app_users', 'DELETE')":                                              "f",
		"SELECT has_table_privilege('fleet_app_abc123', 'app_users', 'INSERT')":                                              "f",
		"SELECT has_column_privilege('fleet_app_abc123', 'app_users', 'banned_until', 'UPDATE')":                             "t",
		"SELECT has_column_privilege('fleet_app_abc123', 'app_users', 'email', 'UPDATE')":                                    "f",
		"SELECT has_column_privilege('fleet_app_abc123', 'app_users', 'email', 'SELECT')":                                    "t",
		"SELECT has_column_privilege('fleet_app_abc123', 'app_users', 'password_hash', 'SELECT')":                            "f",
		"SELECT rolconfig::text LIKE '%default_transaction_read_only=off%' FROM pg_roles WHERE rolname = 'fleet_app_abc123'": "t",
	}
	for sql, want := range checks {
		if got := priv(sql); got != want {
			t.Errorf("%s: %s, want %s", sql, got, want)
		}
	}
	invalid := "*,-sessions,%app_users:missing_column:!password_hash"
	if out, err := recipe("pg-user fleet_app_abc123 app " + invalid + " write"); err == nil || !strings.Contains(out, "missing_column") {
		t.Fatalf("invalid replacement should fail during privilege update: %v\n%s", err, out)
	}
	for sql, want := range checks {
		if got := priv(sql); got != want {
			t.Errorf("after failed replacement, %s: %s, want %s", sql, got, want)
		}
	}
	// The read grant's recipe still makes a role that writes nothing.
	if out, err := recipe("pg-user fleet_app_def456 app *,-sessions read"); err != nil {
		t.Fatalf("pg-user read: %v\n%s", err, out)
	}
	if got := priv("SELECT has_table_privilege('fleet_app_def456', 'events', 'INSERT')"); got != "f" {
		t.Errorf("read role may insert: %s", got)
	}
	if out, err := recipe("probe-pg fleet_app_def456 app *,-sessions read"); err != nil || !strings.Contains(out, "write refused") {
		t.Fatalf("probe-pg read: %v\n%s", err, out)
	}
	columnOnly := "*,-sessions,-email_sends,-events,%app_users:banned_until:!password_hash"
	if out, err := recipe("pg-user fleet_app_ghi789 app " + columnOnly + " write"); err != nil {
		t.Fatalf("pg-user column-only writer: %v\n%s", err, out)
	}
	if out, err := recipe("probe-pg fleet_app_ghi789 app " + columnOnly + " write"); err != nil || !strings.Contains(out, "write privilege ok app (trigger execution unverified)") {
		t.Fatalf("probe-pg column-only writer: %v\n%s", err, out)
	}
}

// fleetProvisionPG starts a private throwaway cluster with database app and answers psql as the superuser and a runner
// of fleet-provision recipes (the password on stdin). runuser and psql are shims that reach the cluster's socket, so the
// script runs unchanged.
func fleetProvisionPG(t *testing.T) (psql func(db, sql string) string, recipe func(command string) (string, error)) {
	t.Helper()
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
	port := fmt.Sprint(20000 + os.Getpid()%20000)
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
	run("pg_ctl", "-D", data, "-l", filepath.Join(dir, "log"), "-w", "-o", fmt.Sprintf("-k %s -p %s -c listen_addresses=", dir, port), "start")
	psql = func(db, sql string) string {
		t.Helper()
		return run("psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-h", dir, "-p", port, "-U", "postgres", "-d", db, "-c", sql)
	}
	psql("postgres", "CREATE DATABASE app")
	shims := filepath.Join(dir, "bin")
	_ = os.MkdirAll(shims, 0o755)
	// runuser -u postgres -- psql ...: the superuser over the cluster's socket.
	_ = os.WriteFile(filepath.Join(shims, "runuser"), []byte("#!/bin/bash\nshift 3\nexport PGUSER=postgres\nexec \"$@\"\n"), 0o755)
	// psql -h 127.0.0.1 -p 5432 (the recipes' login as the grant's role): the same socket; trust stands in for scram.
	_ = os.WriteFile(filepath.Join(shims, "psql"), fmt.Appendf(nil, "#!/bin/bash\nargs=()\nfor a in \"$@\"; do case \"$a\" in 127.0.0.1) args+=(%q) ;; 5432) args+=(%q) ;; *) args+=(\"$a\") ;; esac; done\nexec %q \"${args[@]}\"\n",
		dir, port, filepath.Join(bin, "psql")), 0o755)
	recipe = func(command string) (string, error) {
		cmd := osexec.Command("bash", "fleet-provision.sh")
		cmd.Env = append(pgChildEnv(), "PATH="+shims+":"+os.Getenv("PATH"), "PGHOST="+dir, "PGPORT="+port, "SSH_ORIGINAL_COMMAND="+command)
		cmd.Stdin = strings.NewReader("pw0123456789abcdefghijkl\n")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	return psql, recipe
}
