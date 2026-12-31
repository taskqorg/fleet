package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"fleet/contract"
)

// A read grant runs one read statement; anything else is refused before it reaches the server.
func readStatements(t *testing.T) {
	read := contract.GatewayAccessLevelRead
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"SELECT id FROM project LIMIT 5;", "SELECT id FROM project LIMIT 5", true},
		{"  -- note\n/* x */ select 1", "select 1", true},
		{"WITH a AS (SELECT 1) SELECT * FROM a", "WITH a AS (SELECT 1) SELECT * FROM a", true},
		{"SHOW TABLES", "SHOW TABLES", true},
		{"(SELECT k, count(*) FROM t GROUP BY k ORDER BY k);", "(SELECT k, count(*) FROM t GROUP BY k ORDER BY k)", true},
		{"((/* note */ SELECT 1) UNION ALL (SELECT 2)) ORDER BY 1", "((/* note */ SELECT 1) UNION ALL (SELECT 2)) ORDER BY 1", true},
		{"(WITH a AS (SELECT 1) SELECT * FROM a) UNION (SELECT 2)", "(WITH a AS (SELECT 1) SELECT * FROM a) UNION (SELECT 2)", true},
		{"SELECT 1; DROP TABLE project", "", false},
		{"(SELECT 1); DROP TABLE project", "", false},
		{"(DELETE FROM project)", "", false},
		{"(INSERT INTO project VALUES (1))", "", false},
		{"(UPDATE project SET a=1)", "", false},
		{"()", "", false},
		{"DELETE FROM project", "", false},
		{"INSERT INTO project SELECT * FROM project", "", false},
		{"selectx 1", "", false},
		{"", "", false},
		{"/* open", "", false},
		{"(/* open", "", false},
	} {
		got, err := sqlText(c.in, read, false)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("mysql %q: %q %v, want %q ok %v", c.in, got, err, c.want, c.ok)
		}
		got, err = sqlText(c.in, read, true)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("postgres %q: %q %v, want %q ok %v", c.in, got, err, c.want, c.ok)
		}
	}
	if _, err := sqlText("UPDATE project SET a=1", contract.GatewayAccessLevelWrite, true); err != nil {
		t.Errorf("a write grant refused an update: %v", err)
	}
	// PostgreSQL: a ; that does not end a statement passes, on sql_query and sql_execute; two statements do not.
	for _, s := range []string{`select string_agg(distinct kind, ';') from t`, `select 1 as "a;b"`, "select $$a;b$$",
		"select '--' as a -- x; y", "select /* a; b */ 1", `select e'\';' as a`} {
		got, readErr := sqlText(s, read, true)
		_, writeErr := writeStatement(s, nil)
		if got != s || readErr != nil || writeErr != nil {
			t.Errorf("%q: %q, sql_query %v, sql_execute %v", s, got, readErr, writeErr)
		}
	}
	if got, err := sqlText("-- a;\n/* outer /* inner */ ; end */ select 1", read, true); got != "select 1" || err != nil {
		t.Errorf("leading nested comment: %q %v", got, err)
	}
	for _, s := range []string{"select ';'; commit", "select 1 -- ;\n; delete from t", "select $$;$$; drop table t",
		`select 'a\'; rollback; --'`, "select /* ; */ 1; set transaction read write",
		"(select 1); drop table t", "(select 1) -- ;\n; delete from t"} {
		_, readErr := sqlText(s, read, true)
		_, writeErr := writeStatement(s, nil)
		if readErr == nil || writeErr == nil {
			t.Errorf("%q passed: sql_query %v, sql_execute %v", s, readErr, writeErr)
		}
	}
	if got, err := sqlText("(/* outer /* inner */ */ SELECT ';') UNION ALL (SELECT 'a')", read, true); err != nil || got != "(/* outer /* inner */ */ SELECT ';') UNION ALL (SELECT 'a')" {
		t.Errorf("bracketed postgres select with nested comment and quoted semicolon: %q %v", got, err)
	}
}

// readOnlyProbe is a database/sql driver that records how a transaction starts and ends and whether its statement ran.
type readOnlyProbe struct{ begun, ran, committed, rolledBack, readOnly bool }

func (p *readOnlyProbe) Connect(context.Context) (driver.Conn, error) { return p, nil }
func (p *readOnlyProbe) Driver() driver.Driver                        { return nil }
func (p *readOnlyProbe) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not expected") }
func (p *readOnlyProbe) Close() error                                 { return nil }
func (p *readOnlyProbe) Begin() (driver.Tx, error)                    { return nil, errors.New("not expected") }
func (p *readOnlyProbe) Commit() error                                { p.committed = true; return nil }
func (p *readOnlyProbe) Rollback() error                              { p.rolledBack = true; return nil }
func (p *readOnlyProbe) Columns() []string                            { return []string{"id"} }
func (p *readOnlyProbe) Next([]driver.Value) error                    { return io.EOF }
func (p *readOnlyProbe) BeginTx(_ context.Context, o driver.TxOptions) (driver.Tx, error) {
	p.begun, p.readOnly = true, o.ReadOnly
	return p, nil
}
func (p *readOnlyProbe) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.ResultNoRows, nil // SET LOCAL statement_timeout
}
func (p *readOnlyProbe) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	p.ran = true
	return p, nil
}

// wrongColumn answers a query for an unknown column as PostgreSQL does, and the schema read after it with one table.
type wrongColumn struct {
	readOnlyProbe
	asked, reply string
	opening      error
	refusal      error
	rows         int
}

func (p *wrongColumn) Connect(context.Context) (driver.Conn, error) { return p, p.opening }
func (p *wrongColumn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "information_schema") {
		return nil, p.refusal
	}
	p.asked, p.rows = query, 1
	return p, nil
}
func (p *wrongColumn) Next(dest []driver.Value) error {
	if p.rows == 0 {
		return io.EOF
	}
	dest[0], p.rows = p.reply, p.rows-1
	return nil
}

// A write hidden in a WITH passes the text check, so sql_query runs every statement in a read-only
// transaction that never commits, on a write grant too; sql_execute needs a write grant and the caller's person.
func readOnlyTransaction(t *testing.T) {
	for _, level := range []contract.GatewayAccessLevel{contract.GatewayAccessLevelRead, contract.GatewayAccessLevelWrite} {
		probe, transport := &readOnlyProbe{}, contract.GatewayTransportPostgres
		a := &contract.GatewayAccess{Level: level}
		g := &gateway{config: &config{requestTimeout: time.Second}}
		g.access.links = map[string]*accessLink{"db": {ident: accessIdent(a), db: sql.OpenDB(probe)}}
		call := func(tool, statement, person string) *answer {
			q := &request{connection: "db", tool: tool, p: provider{Transport: &transport}, c: connection{Access: a},
				run: &token{GatewayRunToken: contract.GatewayRunToken{DirectedBy: person}}}
			text, _ := json.Marshal(statement)
			return g.serveAccess(nil, t.Context(), q, map[string]json.RawMessage{"sql": text}, "application/json")
		}
		person := "person@example.test"
		if level == contract.GatewayAccessLevelWrite {
			person = ""
		}
		if got := call("sql_execute", "DELETE FROM t", person); got.err != "not-granted" || probe.begun {
			t.Errorf("%s grant, person %q: sql_execute answered %q, reached the database: %v", level, person, got.err, probe.begun)
		}
		got := call("sql_query", "WITH x AS (INSERT INTO t VALUES (1) RETURNING id) SELECT * FROM x", "person@example.test")
		if got.status != 200 || !probe.ran || !probe.readOnly || !probe.rolledBack || probe.committed {
			t.Errorf("%s grant: sql_query answered %d %s with transaction %+v", level, got.status, got.body, *probe)
		}
	}

	// sql_query accepts query as an alias when sql is absent, while keeping read-only and single-statement enforcement.
	transport := contract.GatewayTransportPostgres
	a := &contract.GatewayAccess{Level: contract.GatewayAccessLevelRead}
	callRaw := func(args map[string]json.RawMessage) (*answer, *readOnlyProbe) {
		probe := &readOnlyProbe{}
		g := &gateway{config: &config{requestTimeout: time.Second}}
		g.access.links = map[string]*accessLink{"db": {ident: accessIdent(a), db: sql.OpenDB(probe)}}
		q := &request{connection: "db", tool: "sql_query", p: provider{Transport: &transport}, c: connection{Access: a}}
		return g.serveAccess(nil, t.Context(), q, args, "application/json"), probe
	}
	if got, probe := callRaw(map[string]json.RawMessage{"query": json.RawMessage(`"(SELECT 1)"`)}); got.status != 200 || !probe.ran || !probe.readOnly || !probe.rolledBack || probe.committed {
		t.Errorf("query alias bracketed SELECT: status %d %s tx %+v", got.status, got.body, *probe)
	}
	if got, probe := callRaw(map[string]json.RawMessage{"sql": json.RawMessage(`"SELECT 1"`), "query": json.RawMessage(`"DELETE FROM t"`)}); got.status != 200 || !probe.ran {
		t.Errorf("sql takes precedence over query: status %d %s", got.status, got.body)
	}
	for _, bad := range []map[string]json.RawMessage{
		{"query": json.RawMessage(`"DELETE FROM t"`)},
		{"query": json.RawMessage(`"SELECT 1; DROP TABLE t"`)},
		{},
	} {
		if got, probe := callRaw(bad); got.status != 400 || got.err != "bad-query" || probe.begun {
			t.Errorf("query alias refusal %v: status %d err %q begun %v", bad, got.status, got.err, probe.begun)
		}
	}
}

// A query with an unknown column answers with the columns that exist. The names come from the role's own view of the
// schema, and no text of the query but its words reaches the second read.
func unknownColumn(t *testing.T) {
	probe, transport := &wrongColumn{reply: "task(id, title)",
		refusal: &pgconn.PgError{Severity: "ERROR", Code: "42703", Message: `column "titel" does not exist`}}, contract.GatewayTransportPostgres
	a := &contract.GatewayAccess{Level: contract.GatewayAccessLevelRead}
	g := &gateway{config: &config{requestTimeout: time.Second}}
	g.access.links = map[string]*accessLink{"db": {ident: accessIdent(a), db: sql.OpenDB(probe)}}
	got := g.serveAccess(nil, t.Context(), &request{connection: "db", tool: "sql_query", p: provider{Transport: &transport}, c: connection{Access: a}},
		map[string]json.RawMessage{"sql": json.RawMessage(`"SELECT titel FROM Task WHERE id='x'') OR 1=1'"`)}, "application/json")
	if got.err != "query-refused" || got.sqlState != "42703" || !strings.Contains(string(got.body), "Columns: task(id, title)") ||
		!strings.Contains(probe.asked, "IN ('select','titel','from','task','where','id','x','or')") || !probe.readOnly {
		t.Errorf("answered %q %q %s after %s", got.err, got.sqlState, got.body, probe.asked)
	}

	// An unknown table answers the granted tables; a table outside the grant answers what to call, by Fleet's tool names
	// only on Fleet's own database.
	probe.reply = "project, task"
	for _, c := range []struct{ code, message, database, want string }{
		{"42P01", `relation "tasks" does not exist`, "fleet", "Granted tables: project, task"},
		{"42501", "permission denied for table problem", "fleet", "use problem_get or problems_list"},
		{"42501", "permission denied for table problem", "shop", "sql_schema lists the granted tables"},
	} {
		probe.refusal, a.Database = &pgconn.PgError{Severity: "ERROR", Code: c.code, Message: c.message}, &c.database
		g.access.links["db"].ident = accessIdent(a)
		got = g.serveAccess(nil, t.Context(), &request{connection: "db", tool: "sql_query", p: provider{Transport: &transport}, c: connection{Access: a}},
			map[string]json.RawMessage{"sql": json.RawMessage(`"SELECT 1 FROM x"`)}, "application/json")
		if got.sqlState != c.code || !strings.Contains(string(got.body), c.want) {
			t.Errorf("%s on %s: %s, want %q", c.code, c.database, got.body, c.want)
		}
	}

	// MySQL gives SQLSTATE 42000 to a missing right on the grant's database and to a used-up limit too.
	for _, c := range []struct {
		number  uint16
		opening bool
		want    string
	}{{1044, true, "access-db-unavailable"}, {1044, false, "query-refused"}, {1203, true, "access-db-unavailable"}, {1226, false, "access-db-unavailable"}, {1064, false, "query-refused"}} {
		probe := &wrongColumn{refusal: &mysql.MySQLError{Number: c.number, SQLState: [5]byte([]byte("42000"))}}
		if c.opening {
			probe.opening = probe.refusal
		}
		if _, err := g.runQuery(t.Context(), sql.OpenDB(probe), false, "SHOW TABLES FROM shop", 1, 1<<10); accessQueryError(err) != c.want || accessSQLState(err) != "42000" {
			t.Errorf("MySQL %d, while opening %t: %v is %s, want %s", c.number, c.opening, err, accessQueryError(err), c.want)
		}
	}
}

// The write guard reads literals, quoted identifiers, dollar quotes and comments as the database does.
func writeStatements(t *testing.T) {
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
		"CREATE TABLE x(id int)", "DROP TABLE t", "TRUNCATE t", "GRANT ALL ON t TO PUBLIC", "SET ROLE postgres", "RESET ALL",
		"COPY t TO PROGRAM 'id'", "DO $$ BEGIN END $$", "CALL p()", "DELETE FROM t; DROP TABLE t", "/* only a comment */",
		"SELECT pg_catalog.set_config('fleet.actor', 'x', false)", "SELECT set_config/**/('fleet.actor', 'x', true)",
		"SELECT query_to_xml('DROP TABLE t', true, true, '')", "SELECT pg_advisory_lock(1)",
		"select x from t into y", `"insert" into t values (1)`, "select my_fn(1)", `select name'\' , set_config('a.b','c',false) --'`}
	for _, s := range bad {
		if _, err := writeStatement(s, []string{"my_fn"}); err == nil {
			t.Errorf("%q passed", s)
		}
	}
}

func commitOutcome(t *testing.T) {
	if err := writeCommitError(io.ErrUnexpectedEOF); !errors.Is(err, errWriteCommitUnknown) {
		t.Fatalf("lost acknowledgement must be unknown: %v", err)
	}
	if err := writeCommitError(pgx.ErrTxCommitRollback); !errors.Is(err, pgx.ErrTxCommitRollback) || errors.Is(err, errWriteCommitUnknown) {
		t.Fatalf("explicit rollback must stay known: %v", err)
	}
}

// serveOneFile answers SFTP reads of one file: its size by path and by open handle, and the bytes it holds now.
func serveOneFile(in io.Reader, out io.WriteCloser, byPath, opened int64, openedMode uint32, content []byte, sent *int) {
	defer out.Close()
	u32, u64 := binary.BigEndian.AppendUint32, binary.BigEndian.AppendUint64
	for {
		var head [4]byte
		if _, err := io.ReadFull(in, head[:]); err != nil {
			return
		}
		b := make([]byte, binary.BigEndian.Uint32(head[:]))
		if _, err := io.ReadFull(in, b); err != nil {
			return
		}
		kind, reply := b[0], []byte{fxpVersion, 0, 0, 0, 3}
		if kind != fxpInit {
			answer := func(kind byte, body []byte) { reply = append(append([]byte{kind}, b[1:5]...), body...) }
			attrs := func(size int64, mode uint32) {
				answer(fxpAttrs, u32(u64(u32(nil, attrSize|attrPerms), uint64(size)), mode))
			}
			status := func(code uint32) { answer(fxpStatus, append(u32(nil, code), sftpString("")...)) }
			switch kind {
			case fxpStat:
				attrs(byPath, 0o100644)
			case fxpFstat:
				attrs(opened, openedMode)
			case fxpOpen:
				answer(fxpHandle, sftpString("h"))
			case fxpRead:
				r := reader{b: b[5:]}
				r.str()
				at := r.u64()
				if at >= uint64(len(content)) {
					status(fxEOF)
					break
				}
				data := content[at:min(uint64(len(content)), at+uint64(r.u32()))]
				*sent += len(data)
				answer(fxpData, sftpString(string(data)))
			default:
				status(0)
			}
		}
		if _, err := out.Write(append(u32(nil, uint32(len(reply))), reply...)); err != nil {
			return
		}
	}
}

// files_get: tailBytes moves only the end of a file, a log that grows is still read whole, a file cut shorter is never
// saved as a short one, and a file above the limit is refused before a byte is read.
func fileReads(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789abcdef-"), 6000) // 102000 bytes, no multiple of a read
	size := int64(len(content))
	grown := append(bytes.Clone(content), bytes.Repeat([]byte("new line\n"), 9000)...)
	huge := int64(1_561_779_330)
	for _, c := range []struct {
		name, args     string
		byPath, opened int64
		held           []byte
		want           []byte
		file, code     string
	}{
		{"whole", `{}`, size, size, content, content, "run.log", ""},
		{"whole, growing", `{}`, size, size, grown, content, "run.log", ""},
		{"tail", `{"tailBytes":40000}`, size, size, content, content[size-40000:], "tail-run.log", ""},
		{"tail, growing", `{"tailBytes":40000}`, size, size, grown, content[size-40000:], "tail-run.log", ""},
		{"tail of a smaller file", `{"tailBytes":16777216}`, size, size, content, content, "tail-run.log", ""},
		{"tail, rotated before the open", `{"tailBytes":40000}`, huge, size, content, content[size-40000:], "tail-run.log", ""},
		{"tail, cut shorter", `{"tailBytes":40000}`, size, size, content[:size-10], nil, "", "download-cut"},
		{"huge", `{}`, huge, huge, content, nil, "", "reply-too-large"},
		{"another kind once opened", `{"tailBytes":40000}`, size, size, content, nil, "", "file-refused"},
		{"zero", `{"tailBytes":0}`, size, size, content, nil, "", "bad-request"},
		{"negative", `{"tailBytes":-1}`, size, size, content, nil, "", "bad-request"},
		{"above the top", `{"tailBytes":9223372036854775807}`, size, size, content, nil, "", "bad-request"},
	} {
		spool, err := openSpool(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		g, sent := &gateway{config: &config{}, spool: spool}, 0
		served := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var in accessArgs
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			mode := uint32(0o100644)
			if c.code == "file-refused" {
				mode = 0o010644 // a pipe took the path between the look and the open
			}
			go serveOneFile(inR, outW, c.byPath, c.opened, mode, c.held, &sent)
			f, err := newSFTP(inW, outR)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.close()
			q := &request{id: "call", connection: "files", tool: "files_get", begun: time.Now()}
			if a := g.streamSFTP(r.Context(), w, q, f, "/log/run.log", in.TailBytes); a != nil {
				replyCall(w, q, a)
			}
		}))
		line := contract.GatewayDownload(t.Context(), contract.GatewayTarget{URL: served.URL, Token: "invented"}, "files", "files_get",
			[]byte(c.args), contract.Download{Root: t.TempDir()})
		served.Close()
		code := ""
		if line.ErrorCode != nil {
			code = *line.ErrorCode
		}
		var out struct {
			Path, Name string
			Bytes      int64
			WholeBytes *int64
			Partial    *bool
		}
		_ = json.Unmarshal(line.Output, &out)
		if code != c.code {
			t.Errorf("%s: %s %q %s, want %q", c.name, line.Outcome, code, line.Output, c.code)
			continue
		}
		if c.want == nil {
			if code != "download-cut" && sent != 0 {
				t.Errorf("%s: %d bytes left the server", c.name, sent)
			}
			if code == "reply-too-large" && (!strings.Contains(string(line.Output), "1561779330") || !strings.Contains(string(line.Output), "tailBytes")) {
				t.Errorf("%s: the refusal names no size or way: %s", c.name, line.Output)
			}
			continue
		}
		got, err := os.ReadFile(out.Path)
		if err != nil || !bytes.Equal(got, c.want) || sent != len(c.want) || out.Name != c.file || out.Bytes != int64(len(c.want)) {
			t.Errorf("%s: %v, %d bytes saved, %d sent, answer %s", c.name, err, len(got), sent, line.Output)
		}
		if c.args == `{}` && (out.WholeBytes != nil || out.Partial != nil) ||
			c.args != `{}` && (out.WholeBytes == nil || *out.WholeBytes != size || out.Partial == nil || *out.Partial != (int64(len(c.want)) < size)) {
			t.Errorf("%s: answer %s", c.name, line.Output)
		}
	}
}
