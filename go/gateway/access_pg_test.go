package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"fleet/contract"
)

// testPGBin: the directory with initdb, pg_ctl and psql, or "" (the test then skips, or fails with FLEET_REQUIRE_PG=1).
func testPGBin() string {
	dirs := []string{}
	if p, err := osexec.LookPath("pg_ctl"); err == nil {
		dirs = append(dirs, filepath.Dir(p))
	}
	matches, _ := filepath.Glob("/usr/lib/postgresql/*/bin")
	dirs = append(append(dirs, matches...), "/opt/homebrew/bin", "/usr/local/bin")
	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(d, "initdb")); err == nil {
			return d
		}
	}
	return ""
}

// testPGCluster answers the socket of a throwaway PostgreSQL on a Unix socket only, shared by the package's tests and
// stopped by TestMain: starting a cluster per test was most of this package's time. Each test makes its own database.
func testPGCluster(t *testing.T) (sock string, psql func(db, sql string)) {
	t.Helper()
	bin := testPGBin()
	if bin == "" || os.Geteuid() == 0 {
		if os.Getenv("FLEET_REQUIRE_PG") == "1" {
			t.Fatal("postgres binaries missing or running as root (FLEET_REQUIRE_PG=1)")
		}
		t.Skip("postgres unavailable (FLEET_REQUIRE_PG=1 fails instead)")
	}
	sharedPG.once.Do(func() { sharedPG.dir, sharedPG.err = startTestPG(bin) })
	if sharedPG.err != nil {
		t.Fatal(sharedPG.err)
	}
	dir := sharedPG.dir
	return filepath.Join(dir, ".s.PGSQL.5432"), func(db, sql string) {
		t.Helper()
		if out, err := testPGRun(bin, "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", dir, "-p", "5432", "-U", "postgres", "-d", db, "-c", sql); err != nil {
			t.Fatalf("psql: %v: %s", err, out)
		}
	}
}

var sharedPG struct {
	once sync.Once
	dir  string
	err  error
}

func testPGRun(bin, name string, args ...string) ([]byte, error) {
	cmd := osexec.Command(filepath.Join(bin, name), args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8", "LANG=C.UTF-8")
	return cmd.CombinedOutput()
}

func startTestPG(bin string) (string, error) {
	dir, err := os.MkdirTemp("/tmp", "fgw-pg-") // a Unix socket path must stay short
	if err != nil {
		return "", err
	}
	data := filepath.Join(dir, "d")
	if out, err := testPGRun(bin, "initdb", "-D", data, "-U", "postgres", "-A", "trust", "-E", "UTF8", "--no-instructions", "--no-sync"); err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("initdb: %v: %s", err, out)
	}
	if out, err := testPGRun(bin, "pg_ctl", "-D", data, "-l", filepath.Join(dir, "log"), "-w", "-o", fmt.Sprintf("-k %s -p 5432 -c listen_addresses= -c fsync=off", dir), "start"); err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("pg_ctl start: %v: %s", err, out)
	}
	return dir, nil
}

// parserWarm closes when TestMain's first parse has compiled the parser. Tests that parse wait for it: a first
// compile racing another one is a data race inside wazero (internal/version).
var parserWarm = make(chan struct{})

// TestMain starts the shared cluster and compiles the SQL parser (a WebAssembly module, about a second) while the
// other tests run; the tests that need them run in parallel at the end.
func TestMain(m *testing.M) {
	if bin := testPGBin(); bin != "" && os.Geteuid() != 0 {
		go sharedPG.once.Do(func() { sharedPG.dir, sharedPG.err = startTestPG(bin) })
	}
	go func() { _, _ = writeStatement("select 1", nil); close(parserWarm) }()
	code := m.Run()
	// Wait for a start still under way, so its cluster is stopped too. A panicking test exits before this line and
	// leaves the cluster running, as a -timeout panic always did.
	sharedPG.once.Do(func() {})
	if sharedPG.dir != "" {
		_, _ = testPGRun(testPGBin(), "pg_ctl", "-D", filepath.Join(sharedPG.dir, "d"), "-m", "immediate", "stop")
		_ = os.RemoveAll(sharedPG.dir)
	}
	os.Exit(code)
}

// testSSHForwarder: an SSH server that accepts key and forwards every direct-tcpip channel to the Unix socket sock,
// as the grant's OS user's forwarding to 127.0.0.1:5432 does.
func testSSHForwarder(t *testing.T, key ssh.PublicKey, sock string) (addr, hostKey string) {
	t.Helper()
	_, hpriv, _ := ed25519.GenerateKey(rand.Reader)
	hs, _ := ssh.NewSignerFromKey(hpriv)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if string(k.Marshal()) != string(key.Marshal()) {
			return nil, fmt.Errorf("unknown key")
		}
		return nil, nil
	}}
	cfg.AddHostKey(hs)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "direct-tcpip" {
						_ = nc.Reject(ssh.UnknownChannelType, "forwarding only")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go ssh.DiscardRequests(creqs)
					up, err := net.Dial("unix", sock)
					if err != nil {
						ch.Close()
						continue
					}
					go func() { _, _ = io.Copy(up, ch); up.Close() }()
					go func() { _, _ = io.Copy(ch, up); ch.Close() }()
				}
			}()
		}
	}()
	return l.Addr().String(), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hs.PublicKey())))
}

// Requirement: a project-postgres read grant answers sql_query and sql_schema through the grant's SSH login; an
// excluded table and a write are refused by the database, and every call carries its SQL as the audit detail.
func TestAccessPostgresReadGrant(t *testing.T) {
	t.Parallel() // after the serial tests, when TestMain has the cluster and the parser ready
	<-parserWarm
	sock, psql := testPGCluster(t)
	psql("postgres", "DROP DATABASE IF EXISTS fleet WITH (FORCE)") // the cluster outlives one run under -count
	psql("postgres", "CREATE DATABASE fleet")
	psql("fleet", `CREATE TABLE schema_migration(id text); INSERT INTO schema_migration VALUES ('a'), ('b');
		CREATE TABLE run_token(sha256 text); ALTER TABLE schema_migration ENABLE ROW LEVEL SECURITY; ALTER TABLE schema_migration FORCE ROW LEVEL SECURITY;
		CREATE POLICY none ON schema_migration USING (false);
		DO $r$ BEGIN CREATE ROLE fleet_fleet_abc123 LOGIN BYPASSRLS PASSWORD 'pw0123456789abcdefghijkl';
			EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $r$; -- the fixtures share the cluster
		ALTER ROLE fleet_fleet_abc123 SET default_transaction_read_only = on;
		GRANT USAGE ON SCHEMA public TO fleet_fleet_abc123; GRANT SELECT ON schema_migration TO fleet_fleet_abc123`)

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, _ := ssh.MarshalPrivateKey(priv, "")
	spub, _ := ssh.NewPublicKey(pub)
	addr, hostKey := testSSHForwarder(t, spub, sock)
	root := t.TempDir()
	access := filepath.Join(root, "access", "fleet@pds18")
	if err := os.MkdirAll(access, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(access, "id_ed25519"), pem.EncodeToMemory(block), 0o600)
	_ = os.WriteFile(filepath.Join(access, "u.pw"), []byte("pw0123456789abcdefghijkl\n"), 0o600)

	g := &gateway{config: &config{KeysDir: filepath.Join(root, "keys"), requestTimeout: time.Second}}
	tr := contract.GatewayTransportPostgres
	q := &request{connection: "fleet-postgres", p: provider{Transport: &tr}, c: connection{Access: &contract.GatewayAccess{
		Grant: "grant:1", Level: contract.GatewayAccessLevelRead, User: "fleet-fleet", Key: "fleet@pds18/id_ed25519",
		Hops: []contract.GatewayHop{{Address: addr, HostKey: hostKey}}, DbUser: new("fleet_fleet_abc123"), Password: new("fleet@pds18/u.pw"),
		Database: new("fleet")}}}
	call := func(tool, sql string) *answer {
		q.tool = tool
		args := map[string]json.RawMessage{}
		if sql != "" {
			args["sql"], _ = json.Marshal(sql)
		}
		return g.serveAccess(nil, context.Background(), q, args, "application/json")
	}

	a := call("sql_query", "SELECT id FROM schema_migration ORDER BY id DESC LIMIT 3")
	var rows sqlReply
	_ = json.Unmarshal(a.body, &rows)
	if a.status != 200 || rows.RowCount != 2 || rows.Rows[0][0] != "b" {
		t.Fatalf("read: %d %s", a.status, a.body)
	}
	if !strings.Contains(a.detail, "schema_migration") || !strings.Contains(a.detail, "rows: 2") {
		t.Fatalf("detail: %q", a.detail)
	}
	if a := call("sql_schema", ""); a.status != 200 || !strings.Contains(string(a.body), "schema_migration") || strings.Contains(string(a.body), "run_token") {
		t.Fatalf("schema: %d %s", a.status, a.body)
	}
	a = call("sql_query", "SELECT sha256 FROM run_token")
	if a.err != "query-refused" {
		t.Fatalf("excluded table: %+v", a)
	}
	if stamp := g.line(q, a).CallFailureClasses; stamp == nil || *stamp != contract.CallFailureClassesVersion {
		t.Fatalf("split query refusal lacks its capability stamp: %v", stamp)
	}
	rec := httptest.NewRecorder()
	q.id = "c1"
	replyCall(rec, q, a)
	if rec.Header().Get(contract.CallSQLStateHeader) != "42501" {
		t.Fatalf("reply header lacks the state: %v", rec.Header())
	}
	if a.sqlState != "42501" || g.line(q, a).SqlState == nil || *g.line(q, a).SqlState != "42501" {
		t.Fatalf("privilege refusal state %q", a.sqlState)
	}
	for sql, want := range map[string]string{
		"SELECT id FROM schema_migrations": "42P01", // missing object
		"SELECT id FROM":                   "42601", // syntax
		"SELECT 1/0":                       "22012", // data
	} {
		if a := call("sql_query", sql); a.err != "query-refused" || a.sqlState != want || strings.Contains(string(a.body), "sqlState") {
			t.Fatalf("%s: err %q state %q, want %s", sql, a.err, a.sqlState, want)
		}
	}
	if a := call("sql_query", "SELECT id FROM schema_migration LIMIT 1"); a.sqlState != "" || g.line(q, a).SqlState != nil {
		t.Fatalf("success carries a state: %q", a.sqlState)
	}
	if a := call("sql_query", "INSERT INTO schema_migration VALUES ('x')"); a.err != "bad-query" || a.sqlState != "" {
		t.Fatalf("write statement: %+v", a)
	}
	// A write hidden in a read statement reaches the server and is refused there (read-only transaction, no privilege).
	if a := call("sql_query", "WITH x AS (INSERT INTO schema_migration VALUES ('x') RETURNING id) SELECT * FROM x"); a.err != "bad-query" {
		t.Fatalf("write in WITH: %+v", a)
	}
	g.config.requestTimeout = 50 * time.Millisecond // the call's time (four of these) stops the statement; no need to wait seconds
	if a := call("sql_query", "SELECT pg_sleep(30)"); a.status == 200 {
		t.Fatalf("statement past the call's time ran: %+v", a)
	}
}

var writeGatewayDBs atomic.Int32

// testPGWriteGateway: a fresh application database on the shared cluster, shaped like a deny-list write grant (a role with
// the privileges fleet-provision's pg-user write recipe gives for tables ["*"] with exclude, readOnly and columns), and
// a gateway request for its write connection. actor is the token's person ("" for none).
func testPGWriteGateway(t *testing.T) (call func(tool, sql, actor string) *answer, psqlApp func(sql string)) {
	t.Helper()
	sock, psql := testPGCluster(t)
	db := fmt.Sprintf("app%d", writeGatewayDBs.Add(1)) // the cluster is shared: one database per fixture
	psql("postgres", "CREATE DATABASE "+db)
	psql(db, `CREATE TABLE events(id serial PRIMARY KEY, name text NOT NULL, actor text);
		CREATE FUNCTION stamp() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.actor := current_setting('app.actor_email', true); RETURN NEW; END $$;
		CREATE TRIGGER stamp BEFORE INSERT OR UPDATE ON events FOR EACH ROW EXECUTE FUNCTION stamp();
		CREATE TABLE sessions(token text); INSERT INTO sessions VALUES ('secret');
		CREATE TABLE email_sends(id int); INSERT INTO email_sends VALUES (1);
		CREATE TABLE app_users(id int PRIMARY KEY, email text, banned_until text, password_hash text);
		INSERT INTO app_users VALUES (1, 'a@x', NULL, 'hash');
		DO $r$ BEGIN CREATE ROLE fleet_app_abc123 LOGIN NOINHERIT BYPASSRLS PASSWORD 'pw0123456789abcdefghijkl';
			ALTER ROLE fleet_app_abc123 SET default_transaction_read_only = off;
			ALTER ROLE fleet_app_abc123 SET standard_conforming_strings = off;
			EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $r$; -- parallel fixtures share the role: one creates and sets it
		REVOKE CREATE ON SCHEMA public FROM PUBLIC;
		GRANT USAGE ON SCHEMA public TO fleet_app_abc123;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO fleet_app_abc123;
		GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO fleet_app_abc123;
		REVOKE ALL ON TABLE public."sessions" FROM fleet_app_abc123;
		REVOKE ALL ON TABLE public."email_sends" FROM fleet_app_abc123; GRANT SELECT ON TABLE public."email_sends" TO fleet_app_abc123;
		REVOKE ALL ON TABLE public."app_users" FROM fleet_app_abc123;
		GRANT SELECT (id, email, banned_until) ON TABLE public."app_users" TO fleet_app_abc123;
		GRANT UPDATE ("banned_until") ON TABLE public."app_users" TO fleet_app_abc123`)

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, _ := ssh.MarshalPrivateKey(priv, "")
	spub, _ := ssh.NewPublicKey(pub)
	addr, hostKey := testSSHForwarder(t, spub, sock)
	root := t.TempDir()
	access := filepath.Join(root, "access", "app@pds20")
	if err := os.MkdirAll(access, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(access, "id_ed25519"), pem.EncodeToMemory(block), 0o600)
	_ = os.WriteFile(filepath.Join(access, "u.pw"), []byte("pw0123456789abcdefghijkl\n"), 0o600)
	g := &gateway{config: &config{KeysDir: filepath.Join(root, "keys"), requestTimeout: time.Second}}
	tr := contract.GatewayTransportPostgres
	q := &request{connection: "app-postgres", p: provider{Transport: &tr}, c: connection{Access: &contract.GatewayAccess{
		Grant: "grant:w", Level: contract.GatewayAccessLevelWrite, User: "fleet-app", Key: "app@pds20/id_ed25519",
		Hops: []contract.GatewayHop{{Address: addr, HostKey: hostKey}}, DbUser: new("fleet_app_abc123"), Password: new("app@pds20/u.pw"),
		Database: new(db), ActorSettings: []string{"app.actor_email"}, DenyFunctions: []string{"merge_events"}}}}
	return func(tool, sql, actor string) *answer {
		q.tool, q.run = tool, nil
		if actor != "" {
			q.run = &token{GatewayRunToken: contract.GatewayRunToken{DirectedBy: actor}}
		}
		args := map[string]json.RawMessage{}
		args["sql"], _ = json.Marshal(sql)
		return g.serveAccess(nil, context.Background(), q, args, "application/json")
	}, func(sql string) { psql(db, sql) }
}

// Requirement: a PostgreSQL write grant's sql_execute commits one allowed DML statement for the caller's Fleet person
// (the application's actor setting and fleet.actor carry the person), answers the rows it changed, and records the
// statement, count and person as the call's audit detail; sql_query on the same grant stays read-only.
func TestAccessPostgresWriteCommits(t *testing.T) {
	t.Parallel() // after the serial tests, when TestMain has the cluster and the parser ready
	<-parserWarm
	call, _ := testPGWriteGateway(t)
	a := call("sql_execute", "INSERT INTO events(name) VALUES ('concert') RETURNING id, actor, current_setting('fleet.actor'), current_setting('standard_conforming_strings')", "simon@x")
	var out sqlReply
	_ = json.Unmarshal(a.body, &out)
	if a.status != 200 || out.RowsAffected != 1 || !out.Committed || len(out.Rows) != 1 || len(out.Rows[0]) != 4 ||
		out.Rows[0][1] != "simon@x" || out.Rows[0][2] != "simon@x" || out.Rows[0][3] != "on" {
		t.Fatalf("insert: %d %s", a.status, a.body)
	}
	if !strings.Contains(a.detail, "INSERT INTO events") || !strings.Contains(a.detail, "rows: 1") || !strings.Contains(a.detail, "actor: simon@x") {
		t.Fatalf("detail: %q", a.detail)
	}
	// Committed: a later read sees the row.
	a = call("sql_query", "SELECT name, actor FROM events", "simon@x")
	_ = json.Unmarshal(a.body, &out)
	if a.status != 200 || out.RowCount != 1 || out.Rows[0][0] != "concert" {
		t.Fatalf("read after write: %d %s", a.status, a.body)
	}
	a = call("sql_execute", "UPDATE events SET name = 'gig' WHERE id > 0", "simon@x")
	_ = json.Unmarshal(a.body, &out)
	if a.status != 200 || out.RowsAffected != 1 || len(out.Columns) != 0 {
		t.Fatalf("update without RETURNING: %d %s", a.status, a.body)
	}
	// sql_query never writes, whatever the grant's level.
	if a := call("sql_query", "INSERT INTO events(name) VALUES ('x')", "simon@x"); a.err != "bad-query" {
		t.Fatalf("sql_query wrote on a write grant: %+v", a)
	}
	if a := call("sql_query", "WITH x AS (DELETE FROM events RETURNING id) SELECT * FROM x", "simon@x"); a.err != "bad-query" {
		t.Fatalf("sql_query ran a write in WITH: %+v", a)
	}
	// A failing statement is rolled back.
	if a := call("sql_execute", "UPDATE events SET name = (1/0)::text", "simon@x"); a.status == 200 || !strings.Contains(a.detail, "rolled back") {
		t.Fatalf("division by zero: %+v", a)
	}
	a = call("sql_query", "SELECT name FROM events", "simon@x")
	_ = json.Unmarshal(a.body, &out)
	if out.Rows[0][0] != "gig" {
		t.Fatalf("a failed write changed data: %s", a.body)
	}
	// No person, no write.
	if a := call("sql_execute", "DELETE FROM events", ""); a.err != "not-granted" {
		t.Fatalf("write without a person: %+v", a)
	}
}

// Requirement: sql_execute refuses DDL, role and setting changes, COPY, SELECT INTO and refused functions before the
// database; the role's privileges refuse the deny list's tables (no access, read only) and enforce the column grant.
func TestAccessPostgresWriteRefusals(t *testing.T) {
	t.Parallel() // after the serial tests, when TestMain has the cluster and the parser ready
	<-parserWarm
	call, psql := testPGWriteGateway(t)
	for _, sql := range []string{
		"CREATE TABLE x(id int)", "DROP TABLE events", "ALTER TABLE events ADD COLUMN y int", "TRUNCATE events",
		"GRANT ALL ON events TO PUBLIC", "REVOKE SELECT ON events FROM fleet_app_abc123", "SET ROLE postgres", "RESET ALL",
		"SET app.actor_email = 'x'", "COPY events TO PROGRAM 'id'", "DO $$ BEGIN END $$", "CALL p()", "LOCK events",
		"SELECT * INTO events_copy FROM events", "SELECT set_config('app.actor_email', 'other@x', true)",
		"SELECT pg_catalog.set_config('fleet.actor', 'x', false)", `SELECT "set_config"('a.b', 'c', false)`,
		"SELECT merge_events(1, 2)", "SELECT set_config/**/('fleet.actor', 'x', true)", "SELECT set_config--x\n('fleet.actor', 'x', true)",
		"SELECT set_config\f('fleet.actor', 'x', true)", `SELECT "set_config"/* */('a.b', 'c', false)`, "SELECT query_to_xml('DROP TABLE events', true, true, '')", "SELECT pg_advisory_lock(1)",
		"DELETE FROM events; DROP TABLE events", "/* only a comment */",
	} {
		if a := call("sql_execute", sql, "simon@x"); a.status == 200 || a.err != "bad-query" {
			t.Errorf("%s: %d %s %s", sql, a.status, a.err, a.body)
		}
	}
	// Keywords inside values do not count.
	if a := call("sql_execute", "INSERT INTO events(name) VALUES ('create table; set role -- into') RETURNING id", "simon@x"); a.status != 200 {
		t.Errorf("literal with keywords: %d %s", a.status, a.body)
	}
	for _, sql := range []string{
		"DELETE FROM sessions", "SELECT token FROM sessions", // no access
		"INSERT INTO email_sends VALUES (2)", "DELETE FROM email_sends", // read only
		"UPDATE app_users SET email = 'b@x' WHERE id = 1", "SELECT password_hash FROM app_users", "DELETE FROM app_users", // by column
		"INSERT INTO app_users(id) VALUES (2)",
	} {
		if a := call("sql_execute", sql, "simon@x"); a.err != "query-refused" {
			t.Errorf("%s: %d %s %s", sql, a.status, a.err, a.body)
		}
	}
	if a := call("sql_execute", "SELECT id FROM email_sends", "simon@x"); a.status != 200 {
		t.Errorf("read-only table read: %d %s", a.status, a.body)
	}
	a := call("sql_execute", "UPDATE app_users SET banned_until = '2027-01-01' WHERE id = 1 RETURNING id, banned_until", "simon@x")
	var out sqlReply
	_ = json.Unmarshal(a.body, &out)
	if a.status != 200 || out.RowsAffected != 1 || out.Rows[0][1] != "2027-01-01" {
		t.Fatalf("column update: %d %s", a.status, a.body)
	}
	psql("SELECT 1 FROM app_users WHERE banned_until = '2027-01-01'") // committed
}

// Requirement: the write guard reads literals, quoted identifiers, dollar quotes and comments as the database does.
func TestWriteStatementGuard(t *testing.T) {
	t.Parallel() // after the serial tests, when TestMain has the cluster and the parser ready
	<-parserWarm
	ok := []string{
		"insert into t(a) values ('x')", "UPDATE t SET a = 1 WHERE b = 'select into'", "with x as (delete from t returning *) select * from x",
		"DELETE FROM t WHERE a = $$set_config($$", "select e'it\\'s into' as v", "INSERT INTO t SELECT * FROM u", "select 1 -- set role\n",
		"INSERT INTO t(a) VALUES (1) ON CONFLICT (a) DO UPDATE SET a = excluded.a",
	}
	for _, s := range ok {
		if _, err := writeStatement(s, nil); err != nil {
			t.Errorf("%q refused: %v", s, err)
		}
	}
	bad := []string{"merge into t using u on true when matched then delete", "vacuum t", "select 'unclosed", "select $a$ x", "explain analyze delete from t",
		"select x from t into y", `"insert" into t values (1)`, "select my_fn(1)", `select name'\' , set_config('a.b','c',false) --'`}
	for _, s := range bad {
		if _, err := writeStatement(s, []string{"my_fn"}); err == nil {
			t.Errorf("%q passed", s)
		}
	}
}

func TestWriteCommitError(t *testing.T) {
	if err := writeCommitError(io.ErrUnexpectedEOF); !errors.Is(err, errWriteCommitUnknown) {
		t.Fatalf("lost acknowledgement must be unknown: %v", err)
	}
	if err := writeCommitError(pgx.ErrTxCommitRollback); !errors.Is(err, pgx.ErrTxCommitRollback) || errors.Is(err, errWriteCommitUnknown) {
		t.Fatalf("explicit rollback must stay known: %v", err)
	}
}
