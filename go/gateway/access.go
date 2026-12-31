// Project access providers (docs/designs/fleet-project-access.md#how-agents-use-a-grant): a connection whose provider
// names a transport is served here, not over HTTP. The gateway logs in to the project's server as the grant's OS user
// (through the jump server when there is one, every host key pinned), with the key and password files under the access
// directory, and answers mysql and postgres reads (sql_query, sql_schema), file reads (files_list, files_get over SFTP)
// and server commands (server_commands.go). Every call's spool line carries what it read (detail): the audit of each
// query, file and command.
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/stdlib"
	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"

	"fleet/contract"
)

const accessJumpUser = "fleet-jump"

// accessDir: <FLEET_SECRET_DIR>/access, the sibling of the connection keys directory.
func (g *gateway) accessDir() string {
	return filepath.Join(filepath.Dir(filepath.Clean(g.config.KeysDir)), "access")
}

// accessLink: one connection's login on its server, kept while the connection's access stays the same.
type accessLink struct {
	ident  string
	client *ssh.Client
	closer []io.Closer
	db     *sql.DB
}

func (l *accessLink) close() {
	if l.db != nil {
		_ = l.db.Close()
	}
	for i := len(l.closer) - 1; i >= 0; i-- {
		_ = l.closer[i].Close()
	}
}

type accessLinks struct {
	mu    sync.Mutex
	links map[string]*accessLink
}

var accessDialers sync.Map // mysql net name -> registered

func accessIdent(a *contract.GatewayAccess) string {
	b, _ := json.Marshal(a)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// link answers the connection's login, dialing it when missing or when its access changed.
func (g *gateway) link(ctx context.Context, name string, a *contract.GatewayAccess) (*accessLink, error) {
	ident := accessIdent(a)
	g.access.mu.Lock()
	if l := g.access.links[name]; l != nil && l.ident == ident {
		g.access.mu.Unlock()
		return l, nil
	}
	g.access.mu.Unlock()
	// The login runs without the lock: one slow server never holds up another connection's calls.
	l, err := g.dialAccess(ctx, a)
	if err != nil {
		return nil, err
	}
	l.ident = ident
	g.access.mu.Lock()
	defer g.access.mu.Unlock()
	if g.access.links == nil {
		g.access.links = map[string]*accessLink{}
	}
	if cur := g.access.links[name]; cur != nil {
		if cur.ident == ident { // another call logged in meanwhile: keep that one
			l.close()
			return cur, nil
		}
		cur.close()
	}
	g.access.links[name] = l
	return l, nil
}

// drop forgets a login that failed, so the next call dials again.
func (g *gateway) drop(name string, l *accessLink) {
	g.access.mu.Lock()
	defer g.access.mu.Unlock()
	if g.access.links[name] == l {
		delete(g.access.links, name)
	}
	l.close()
}

func (g *gateway) dialAccess(ctx context.Context, a *contract.GatewayAccess) (*accessLink, error) {
	if len(a.Hops) == 0 {
		return nil, errors.New("the access has no server")
	}
	raw, err := os.ReadFile(filepath.Join(g.accessDir(), filepath.Clean("/"+a.Key)))
	if err != nil {
		return nil, fmt.Errorf("the grant's key is missing on the gateway host")
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("the grant's key is unreadable")
	}
	l := &accessLink{}
	var through *ssh.Client
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for i, h := range a.Hops {
		addr := h.Address
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, "22")
		}
		var c net.Conn
		if through == nil {
			c, err = (&net.Dialer{Timeout: 20 * time.Second}).DialContext(dctx, "tcp", addr)
		} else {
			c, err = through.DialContext(dctx, "tcp", addr)
		}
		if err != nil {
			l.close()
			return nil, fmt.Errorf("reach %s: %w", addr, err)
		}
		l.closer = append(l.closer, c)
		user := accessJumpUser
		if i == len(a.Hops)-1 {
			user = a.User
		}
		pinned := strings.TrimSpace(h.HostKey)
		cfg := &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, Timeout: 20 * time.Second,
			HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
				if strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) != pinned {
					return fmt.Errorf("host key of %s is not the pinned one", addr)
				}
				return nil
			}}
		if dl, ok := dctx.Deadline(); ok && through == nil {
			_ = c.SetDeadline(dl)
		}
		conn, chans, reqs, err := ssh.NewClientConn(c, addr, cfg)
		if err != nil {
			l.close()
			return nil, fmt.Errorf("log in to %s as %s: %w", addr, user, err)
		}
		if through == nil {
			_ = c.SetDeadline(time.Time{})
		}
		through = ssh.NewClient(conn, chans, reqs)
		l.closer = append(l.closer, through)
	}
	l.client = through
	return l, nil
}

// accessDB: the grant's MySQL pool over the login's forwarding (the server's 127.0.0.1:3306).
func (g *gateway) accessDB(name string, l *accessLink, a *contract.GatewayAccess) (*sql.DB, error) {
	g.access.mu.Lock() // concurrent calls of one connection share one pool
	defer g.access.mu.Unlock()
	if l.db != nil {
		return l.db, nil
	}
	if a.Password == nil || a.DbUser == nil || a.Database == nil {
		return nil, errors.New("the grant names no database user")
	}
	pw, err := os.ReadFile(filepath.Join(g.accessDir(), filepath.Clean("/"+*a.Password)))
	if err != nil {
		return nil, errors.New("the grant's database password is missing on the gateway host")
	}
	netName := "fleet-ssh-" + name
	if _, loaded := accessDialers.LoadOrStore(netName, true); !loaded {
		mysql.RegisterDialContext(netName, func(ctx context.Context, addr string) (net.Conn, error) {
			g.access.mu.Lock() // the pool dials outside accessDB, so this never runs under the lock
			cur := g.access.links[name]
			g.access.mu.Unlock()
			if cur == nil {
				return nil, errors.New("no login for " + name)
			}
			return cur.client.DialContext(ctx, "tcp", addr)
		})
	}
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = *a.DbUser, strings.TrimSpace(string(pw)), netName, "127.0.0.1:3306", *a.Database
	cfg.ParseTime = false
	cfg.InterpolateParams = false
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	l.db = sql.OpenDB(connector)
	l.db.SetConnMaxIdleTime(5 * time.Minute)
	return l.db, nil
}

// accessPG: the grant's PostgreSQL pool over the login's forwarding (the server's 127.0.0.1:5432).
func (g *gateway) accessPG(name string, l *accessLink, a *contract.GatewayAccess) (*sql.DB, error) {
	g.access.mu.Lock()
	defer g.access.mu.Unlock()
	if l.db != nil {
		return l.db, nil
	}
	if a.Password == nil || a.DbUser == nil || a.Database == nil {
		return nil, errors.New("the grant names no database user")
	}
	pw, err := os.ReadFile(filepath.Join(g.accessDir(), filepath.Clean("/"+*a.Password)))
	if err != nil {
		return nil, errors.New("the grant's database password is missing on the gateway host")
	}
	cfg, err := pgx.ParseConfig("postgres://127.0.0.1:5432/?sslmode=disable")
	if err != nil {
		return nil, err
	}
	cfg.User, cfg.Password, cfg.Database = *a.DbUser, strings.TrimSpace(string(pw)), *a.Database
	cfg.RuntimeParams["application_name"] = "fleet-gateway " + name
	cfg.DialFunc = func(ctx context.Context, _, addr string) (net.Conn, error) {
		g.access.mu.Lock() // the pool dials outside accessPG, so this never runs under the lock
		cur := g.access.links[name]
		g.access.mu.Unlock()
		if cur == nil {
			return nil, errors.New("no login for " + name)
		}
		return cur.client.DialContext(ctx, "tcp", addr)
	}
	cfg.LookupFunc = func(context.Context, string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	boundPostgresReply(cfg)
	l.db = stdlib.OpenDB(*cfg)
	l.db.SetConnMaxIdleTime(5 * time.Minute)
	return l.db, nil
}

func boundPostgresReply(cfg *pgx.ConnConfig) {
	build := cfg.BuildFrontend
	cfg.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend {
		f := build(r, w)
		// The driver reads an entire message before the row budget can be checked.
		// Leave room above the JSON cap for PostgreSQL's field and wire overhead.
		f.SetMaxBodyLen(2 * providerBytes)
		return f
	}
}

// accessArgs: the arguments of a project access tool.
type accessArgs struct {
	SQL     string `json:"sql"`
	Query   string `json:"query"`
	MaxRows int64  `json:"maxRows"`
	Path    string `json:"path"`
	// files_get: only the last bytes of the file.
	TailBytes *int64 `json:"tailBytes"`
}

var (
	readStatement          = regexp.MustCompile(`(?i)^(select|show|describe|desc|explain|with)\b`)
	bracketedReadStatement = regexp.MustCompile(`(?i)^(select|with)\b`)
)

func isReadStatement(s string, pgTokens []*pg.ScanToken, postgres bool) bool {
	if readStatement.MatchString(s) {
		return true
	}
	if !strings.HasPrefix(s, "(") {
		return false
	}
	if postgres {
		for _, t := range pgTokens {
			if t.Token == pg.Token_ASCII_40 || t.Token == pg.Token_SQL_COMMENT || t.Token == pg.Token_C_COMMENT {
				continue
			}
			return t.Token == pg.Token_SELECT || t.Token == pg.Token_WITH
		}
		return false
	}
	rest := s
	for {
		rest = strings.TrimSpace(rest)
		if strings.HasPrefix(rest, "(") {
			rest = rest[1:]
			continue
		}
		if strings.HasPrefix(rest, "/*") {
			end := strings.Index(rest, "*/")
			if end < 0 {
				return false
			}
			rest = rest[end+2:]
			continue
		}
		if strings.HasPrefix(rest, "--") || strings.HasPrefix(rest, "#") {
			nl := strings.IndexByte(rest, '\n')
			if nl < 0 {
				return false
			}
			rest = rest[nl+1:]
			continue
		}
		break
	}
	return bracketedReadStatement.MatchString(rest)
}

func (q *request) isSQLRead() bool {
	return q.p.Transport != nil &&
		(*q.p.Transport == contract.GatewayTransportPostgres || *q.p.Transport == contract.GatewayTransportMysql) &&
		(q.tool == "sql_query" || q.tool == "sql_schema")
}

// go-pgquery compiles and retains a separate WASM runtime for each overlapping parser call.
var pgParserMu sync.Mutex

func scanPostgres(text string) (*pg.ScanResult, error) {
	pgParserMu.Lock()
	defer pgParserMu.Unlock()
	return pgquery.Scan(text)
}

func parsePostgres(text string) (*pg.ParseResult, error) {
	pgParserMu.Lock()
	defer pgParserMu.Unlock()
	return pgquery.Parse(text)
}

// sqlText: one statement without a trailing semicolon; for read, it must start with a read keyword (the database
// user's grants refuse the rest anyway). On PostgreSQL its own parser counts the statements when a ; is left, so one in
// a string, quoted identifier, dollar quote or comment is not a second statement; the server refuses a second one too,
// since runQuery's QueryContext uses the extended protocol. MySQL refuses every ; that is left.
func sqlText(text string, level contract.GatewayAccessLevel, postgres bool) (string, error) {
	s := strings.TrimSpace(text)
	var pgTokens []*pg.ScanToken
	if postgres { // leading comments as PostgreSQL reads them: block comments nest
		scan, err := scanPostgres(s)
		if err != nil {
			return "", err
		}
		start := len(s)
		for i, t := range scan.Tokens {
			if t.Token != pg.Token_SQL_COMMENT && t.Token != pg.Token_C_COMMENT {
				start = int(t.Start)
				pgTokens = scan.Tokens[i:]
				break
			}
		}
		s = s[start:]
	}
	for !postgres && (strings.HasPrefix(s, "--") || strings.HasPrefix(s, "/*") || strings.HasPrefix(s, "#")) {
		if strings.HasPrefix(s, "/*") {
			end := strings.Index(s, "*/")
			if end < 0 {
				return "", errors.New("unclosed comment")
			}
			s = strings.TrimSpace(s[end+2:])
			continue
		}
		nl := strings.IndexByte(s, '\n')
		if nl < 0 {
			return "", errors.New("the query is only a comment")
		}
		s = strings.TrimSpace(s[nl+1:])
	}
	s = strings.TrimSpace(strings.TrimRight(s, "; \n\t"))
	if s == "" {
		return "", errors.New("sql is empty")
	}
	if strings.Contains(s, ";") {
		if !postgres {
			return "", errors.New("one statement per call (a ; inside a string literal counts too)")
		}
		tree, err := parsePostgres(s)
		if err != nil {
			return "", err
		}
		if len(tree.Stmts) != 1 {
			return "", errors.New("one statement per call")
		}
	}
	if level == contract.GatewayAccessLevelRead && !isReadStatement(s, pgTokens, postgres) {
		return "", errors.New("a read grant runs SELECT, SHOW, DESCRIBE, EXPLAIN or WITH only")
	}
	return s, nil
}

// sqlReply: a query's answer: columns, rows as text (NULL is null), and whether rows were left out.
type sqlReply struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"rowCount"`
	Truncated bool     `json:"truncated,omitempty"`
	Note      string   `json:"note,omitempty"`
	// RowsAffected: sql_execute only: the rows the statement inserted, updated, deleted or selected.
	RowsAffected int64 `json:"rowsAffected"`
	Committed    bool  `json:"committed,omitempty"`
}

// runQuery runs a read (sql_query, sql_schema) in a read-only transaction that is always rolled back, for every grant
// level: writes go through sql_execute only.
func (g *gateway) runQuery(ctx context.Context, db *sql.DB, pg bool, text string, maxRows int64, cap int64) (sqlReply, error) {
	out := sqlReply{Columns: []string{}, Rows: [][]any{}}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, fmt.Errorf("%w: %w", errAccessOpen, err)
	}
	defer tx.Rollback()
	if pg {
		// JIT off: these are interactive reads, and a high cost estimate makes PostgreSQL compile first. On Fleet's own
		// database one read spent 2.7 s of 3.3 s compiling. SET LOCAL, not a startup parameter a pooler would refuse.
		if _, err := tx.ExecContext(ctx, "SET LOCAL jit = off"); err != nil {
			return out, err
		}
	}
	if dl, ok := ctx.Deadline(); ok && pg {
		// The server stops the statement when the call's time is up, not only the gateway's wait.
		ms := max(time.Until(dl).Milliseconds(), 1)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", ms)); err != nil {
			return out, err
		}
	}
	queryCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	rows, err := tx.QueryContext(queryCtx, text)
	if err != nil {
		return out, err
	}
	defer func() {
		cancel()
		rows.Close()
	}()
	if out.Columns, err = rows.Columns(); err != nil {
		return out, err
	}
	vals := make([]any, len(out.Columns))
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	size := int64(0)
	for rows.Next() {
		if maxRows > 0 && int64(len(out.Rows)) >= maxRows {
			out.Truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			return out, err
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			switch x := v.(type) {
			case nil:
			case []byte:
				if utf8.Valid(x) {
					row[i] = string(x)
				} else {
					row[i] = "base64:" + b64(x)
				}
			default:
				row[i] = x
			}
		}
		b, _ := json.Marshal(row)
		if size+int64(len(b)) > cap {
			out.Truncated = true
			break
		}
		size += int64(len(b)) + 1
		out.Rows = append(out.Rows, row)
	}
	out.RowCount = len(out.Rows)
	if out.Truncated {
		out.Note = fmt.Sprintf("stopped after %d rows: maxRows or the reply size limit of %d bytes; narrow the query or page with LIMIT/OFFSET", out.RowCount, cap)
		return out, nil
	}
	return out, rows.Err()
}

// queryHint says how to correct a refused read: the columns for an unknown column, the granted tables for an unknown
// table, and for a table outside the grant what to call instead. Empty for any other refusal.
func (g *gateway) queryHint(ctx context.Context, db *sql.DB, a *contract.GatewayAccess, text string, err error) string {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return ""
	}
	switch pe.Code {
	case "42703":
		if columns := g.queryColumns(ctx, db, text); columns != "" {
			return "Columns: " + columns
		}
	case "42P01":
		out, err := g.runQuery(ctx, db, true, "SELECT string_agg(DISTINCT table_name::text, ', ') FROM information_schema.columns WHERE table_schema = current_schema()", 1, 16<<10)
		if err == nil && len(out.Rows) == 1 && out.Rows[0][0] != nil {
			return fmt.Sprint("Granted tables: ", out.Rows[0][0])
		}
	case "42501":
		table, ok := strings.CutPrefix(pe.Message, "permission denied for table ")
		if !ok {
			return ""
		}
		if tool := fleetTableTools[table]; tool != "" && deref(a.Database) == "fleet" {
			return "The grant does not include table " + table + "; use " + tool
		}
		return "The grant does not include table " + table + "; sql_schema lists the granted tables"
	}
	return ""
}

// fleetTableTools names the tools that serve the tables of Fleet's own database that its read grant leaves out.
var fleetTableTools = map[string]string{
	"problem":                    "problem_get or problems_list",
	"task_delivery_result":       "task_get or delivery_status",
	"task_delivery_verification": "task_get or delivery_status",
	"task_site_release":          "delivery_status or publishing_status",
	"youtrack_binding":           "the YouTrack tools",
	"youtrack_task":              "the YouTrack tools",
	"youtrack_comment_work":      "the YouTrack tools",
}

var sqlWord = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// queryColumns names the columns of the tables that a query with an unknown column mentions, so that the next query is
// right: as sql_schema, only what this role may read. Empty when the schema cannot be read.
func (g *gateway) queryColumns(ctx context.Context, db *sql.DB, text string) string {
	words := []string{}
	for _, w := range sqlWord.FindAllString(text, -1) {
		if w = "'" + strings.ToLower(w) + "'"; !slices.Contains(words, w) {
			words = append(words, w)
		}
	}
	out, err := g.runQuery(ctx, db, true, "SELECT table_name || '(' || string_agg(column_name, ', ' ORDER BY ordinal_position) || ')' FROM information_schema.columns"+
		" WHERE table_schema = current_schema() AND table_name IN ("+strings.Join(words, ",")+") GROUP BY table_name ORDER BY table_name", 10, 16<<10)
	if err != nil {
		return ""
	}
	tables := make([]string, 0, len(out.Rows))
	for _, row := range out.Rows {
		tables = append(tables, fmt.Sprint(row[0]))
	}
	return strings.Join(tables, "; ")
}

// errAccessOpen marks an error from before the caller's statement ran.
var errAccessOpen = errors.New("the database did not open")

// accessQueryError classifies driver errors after the request reached the database.
func accessQueryError(err error) string {
	var pe *pgconn.PgError
	var my *mysql.MySQLError
	var tooLarge *pgproto3.ExceededMaxBodyLenErr
	var state string
	switch {
	case errors.Is(err, context.Canceled):
		return "caller-cancelled"
	case errors.As(err, &tooLarge):
		return "reply-too-large"
	case errors.As(err, &pe):
		state = pe.Code
	case errors.As(err, &my):
		switch my.Number {
		case 1040, 1045, 1203, 1226: // too many connections, login refused, the user's connection or resource limit
			return "access-db-unavailable"
		case 1044, 1049: // no right on the database, unknown database: also the answer to a statement that names another one
			if errors.Is(err, errAccessOpen) {
				return "access-db-unavailable"
			}
		case 3024: // MySQL query execution timeout
			return "query-refused"
		}
		state = string(my.SQLState[:])
	default:
		return "access-failed"
	}
	switch {
	case state == "25006": // write attempted inside a read-only transaction
		return "bad-query"
	case state == "57014" || strings.HasPrefix(state, "42") || strings.HasPrefix(state, "22") || strings.HasPrefix(state, "21"):
		return "query-refused"
	case state == "3D000" || strings.HasPrefix(state, "28") || strings.HasPrefix(state, "08") ||
		strings.HasPrefix(state, "53") || strings.HasPrefix(state, "57P0"):
		return "access-db-unavailable"
	default:
		return "access-failed"
	}
}

var sqlStatePattern = regexp.MustCompile(`^[0-9A-Z]{5}$`)

// accessSQLState is the driver error's SQLSTATE, or "" when it has none or is not five characters of [0-9A-Z].
func accessSQLState(err error) string {
	var pe *pgconn.PgError
	var my *mysql.MySQLError
	state := ""
	switch {
	case errors.As(err, &pe):
		state = pe.Code
	case errors.As(err, &my):
		state = string(my.SQLState[:])
	}
	if !sqlStatePattern.MatchString(state) {
		return ""
	}
	return state
}

// accessEnded: the grant is past its end. The coordinator does not rewrite the snapshot at that moment.
func accessEnded(a *contract.GatewayAccess) bool {
	return a.ExpiresAt != nil && *a.ExpiresAt <= time.Now().UnixMilli()
}

// serveAccess answers a call of a transport connection; nil means a download streamed.
func (g *gateway) serveAccess(w httpWriter, callerCtx context.Context, q *request, args map[string]json.RawMessage, accept string) *answer {
	a := q.c.Access
	if a == nil {
		return refusal(503, "error", "access-missing", "the connection has no grant on the gateway")
	}
	if accessEnded(a) {
		return refusal(403, "error", "not-granted", "the grant of this connection ended on "+time.UnixMilli(*a.ExpiresAt).UTC().Format(time.RFC3339)+"; ask for a new one with access_grant_ask")
	}
	var in accessArgs
	raw, _ := json.Marshal(args)
	if err := json.Unmarshal(raw, &in); err != nil {
		return refusal(400, "error", "bad-request", "arguments: "+err.Error())
	}
	ctx, cancel := context.WithTimeout(callerCtx, g.config.requestTimeout*4)
	defer cancel()
	failed := func(status int, code string, err error, detail string) *answer {
		if code == "reply-too-large" {
			status = 413
			err = errors.New("a PostgreSQL reply message exceeds 32 MiB; select fewer fields or smaller values")
		}
		if code == "caller-cancelled" || errors.Is(callerCtx.Err(), context.Canceled) {
			status, code, err = 499, "caller-cancelled", context.Canceled
		}
		a := refusal(status, "error", code, err.Error())
		a.detail = detail
		a.sqlState = accessSQLState(err)
		return a
	}
	l, err := g.link(ctx, q.connection, a)
	if err != nil {
		return failed(502, "access-unreachable", err, "")
	}
	ok := func(v any, detail string) *answer {
		body, _ := json.Marshal(v)
		return &answer{status: 200, body: body, outcome: "ok", detail: detail}
	}
	_, replyCap, _, _ := limits(q.c)
	if replyCap <= 0 || replyCap > providerBytes {
		replyCap = providerBytes
	}
	switch *q.p.Transport {
	case contract.GatewayTransportMysql, contract.GatewayTransportPostgres:
		pg := *q.p.Transport == contract.GatewayTransportPostgres
		open := g.accessDB
		if pg {
			open = g.accessPG
		}
		db, err := open(q.connection, l, a)
		if err != nil {
			return failed(502, "access-unreachable", err, "")
		}
		text := ""
		switch q.tool {
		case "sql_query":
			sqlArg := in.SQL
			if strings.TrimSpace(sqlArg) == "" {
				sqlArg = in.Query
			}
			if text, err = sqlText(sqlArg, contract.GatewayAccessLevelRead, pg); err != nil {
				return failed(400, "bad-query", err, "sql: "+sqlArg)
			}
		case "sql_execute":
			if !pg || a.Level != contract.GatewayAccessLevelWrite {
				return failed(403, "not-granted", errors.New("sql_execute needs a PostgreSQL write grant"), "sql: "+in.SQL)
			}
			actor := ""
			if q.run != nil {
				actor = q.run.DirectedBy
			}
			if actor == "" {
				return failed(403, "not-granted", errors.New("a write needs the caller's Fleet person"), "sql: "+in.SQL)
			}
			if text, err = writeStatement(in.SQL, a.DenyFunctions); err != nil {
				return failed(400, "bad-query", err, "sql: "+in.SQL)
			}
			out, err := g.runWrite(ctx, db, a, actor, text, in.MaxRows, replyCap-1024)
			detail := fmt.Sprintf("sql: %s; rows: %d; actor: %s", in.SQL, out.RowsAffected, actor)
			if errors.Is(err, errWriteCommitUnknown) {
				g.drop(q.connection, l)
				a := refusal(502, "unknown", "commit-unconfirmed", "Database commit outcome is unknown. Verify the write before retrying.")
				a.detail = detail + "; commit unconfirmed"
				return a
			}
			if err != nil {
				code := accessQueryError(err)
				if !errors.Is(callerCtx.Err(), context.Canceled) && contract.CallErrorClass(code) == contract.CallService {
					g.drop(q.connection, l)
				}
				return failed(400, code, err, detail+"; rolled back")
			}
			return ok(out, detail)
		case "sql_schema":
			text = "SELECT table_name, column_name, column_type, column_key, is_nullable FROM information_schema.columns WHERE table_schema = DATABASE() ORDER BY table_name, ordinal_position"
			if pg { // information_schema shows only the columns this role may read
				text = "SELECT table_name, column_name, data_type, is_nullable FROM information_schema.columns WHERE table_schema = current_schema() ORDER BY table_name, ordinal_position"
			}
		default:
			return refusal(404, "error", "unknown-tool", "the connection has no such tool")
		}
		out, err := g.runQuery(ctx, db, pg, text, in.MaxRows, replyCap-1024)
		detail := fmt.Sprintf("sql: %s; rows: %d", text, out.RowCount)
		if err != nil {
			code := accessQueryError(err)
			if !errors.Is(callerCtx.Err(), context.Canceled) && contract.CallErrorClass(code) == contract.CallService {
				g.drop(q.connection, l)
			}
			if pg {
				if hint := g.queryHint(ctx, db, a, text, err); hint != "" {
					err = fmt.Errorf("%w. %s", err, hint)
				}
			}
			return failed(400, code, err, detail)
		}
		return ok(out, detail)
	case contract.GatewayTransportServer:
		return g.serveServerCommand(ctx, q, args, l)
	case contract.GatewayTransportFiles:
		target, err := contract.ChrootPath(a.Paths, in.Path)
		if err != nil {
			return failed(400, "bad-path", err, "path: "+in.Path)
		}
		s, err := openSFTP(l.client)
		if err != nil {
			g.drop(q.connection, l)
			return failed(502, "access-unreachable", err, "")
		}
		defer s.close()
		switch q.tool {
		case "files_list":
			entries, err := s.list(target)
			if err != nil {
				return failed(400, accessFileError(err), err, "list: "+target)
			}
			return ok(struct {
				Path    string      `json:"path"`
				Entries []fileEntry `json:"entries"`
			}{target, entries}, fmt.Sprintf("list: %s; entries: %d", target, len(entries)))
		case "files_get":
			if !strings.Contains(accept, "application/octet-stream") {
				return refusal(400, "error", "file-expected", "a download tool answers file bytes; send Accept: application/octet-stream")
			}
			return g.streamSFTP(callerCtx, w, q, s, target, in.TailBytes)
		}
		return refusal(404, "error", "unknown-tool", "the connection has no such tool")
	}
	return refusal(404, "error", "unknown-tool", "unknown transport")
}

// --- writes (docs/designs/fleet-project-access.md#people-on-a-grant-and-writes) ----------------------------------

// writeDenied: functions sql_execute refuses whatever the database role may do: changing settings (the actor fields),
// reaching server files or programs, other sessions, session-wide locks left on a pooled connection, and running
// SQL text the guard has not seen. A grant's denyFunctions add to this list. The role's privileges stay the first
// line; this guard is the second.
var writeDenied = []string{
	"set_config", "pg_terminate_backend", "pg_cancel_backend", "pg_reload_conf", "pg_rotate_logfile",
	"pg_read_file", "pg_read_binary_file", "pg_ls_dir", "pg_stat_file", "pg_file_write",
	"lo_import", "lo_export", "lo_unlink", "lo_create", "lo_open", "lo_put", "lo_from_bytea",
	"dblink", "dblink_exec", "dblink_connect", "dblink_connect_u", "dblink_send_query",
	"pg_advisory_lock", "pg_advisory_lock_shared", "pg_try_advisory_lock", "pg_try_advisory_lock_shared", "pg_advisory_unlock_all",
	"pg_notify", "query_to_xml", "query_to_xmlschema", "query_to_xml_and_xmlschema", "cursor_to_xml",
	"pg_switch_wal", "pg_create_restore_point", "pg_promote", "pg_logical_emit_message",
}

// writeStatement uses PostgreSQL's parser so quoting and statement boundaries agree with the server.
func writeStatement(text string, deny []string) (string, error) {
	s := strings.TrimSpace(text)
	tree, err := parsePostgres(s)
	if err != nil {
		return "", err
	}
	if len(tree.Stmts) != 1 {
		return "", errors.New("one statement per call")
	}
	stmt := tree.Stmts[0].Stmt
	switch stmt.Node.(type) {
	case *pg.Node_SelectStmt, *pg.Node_InsertStmt, *pg.Node_UpdateStmt, *pg.Node_DeleteStmt:
	default:
		return "", errors.New("sql_execute runs one INSERT, UPDATE, DELETE or SELECT statement (or a WITH of those); schema, role and setting changes go through the project's migrations")
	}
	err = protorange.Range(stmt.ProtoReflect(), func(path protopath.Values) error {
		message, ok := path.Index(-1).Value.Interface().(protoreflect.Message)
		if !ok {
			return nil
		}
		switch node := message.Interface().(type) {
		case *pg.MergeStmt:
			return errors.New("MERGE is not supported by sql_execute")
		case *pg.SelectStmt:
			if node.IntoClause != nil {
				return errors.New("SELECT INTO creates a table: refused")
			}
		case *pg.FuncCall:
			name := strings.ToLower(node.Funcname[len(node.Funcname)-1].GetString_().Sval)
			if slices.Contains(writeDenied, name) || slices.Contains(deny, name) {
				return fmt.Errorf("function %s is refused on this grant", name)
			}
		}
		return nil
	})
	return s, err
}

var errWriteCommitUnknown = errors.New("database commit outcome unknown")

func writeCommitError(err error) error {
	var pgErr *pgconn.PgError
	if errors.Is(err, pgx.ErrTxCommitRollback) || pgconn.SafeToRetry(err) ||
		(errors.As(err, &pgErr) && pgErr.SeverityUnlocalized == "ERROR" && pgErr.Code != "40003") {
		return err
	}
	return fmt.Errorf("%w: %w", errWriteCommitUnknown, err)
}

// runWrite runs one write statement for actor (the caller's Fleet person) and commits it: statement_timeout to the
// call's remaining time, fleet.actor, application_name and the grant's actorSettings set to the person for this
// transaction only, so the application's triggers and logs see who wrote. Values come back as text and the count comes from the command tag.
// A lost commit acknowledgement leaves the write outcome unknown.
func (g *gateway) runWrite(ctx context.Context, db *sql.DB, a *contract.GatewayAccess, actor, text string, maxRows int64, cap int64) (sqlReply, error) {
	out := sqlReply{Columns: []string{}, Rows: [][]any{}}
	if maxRows <= 0 || maxRows > 500 {
		maxRows = 100
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return out, err
	}
	defer conn.Close()
	err = conn.Raw(func(dc any) error {
		pc := dc.(*stdlib.Conn).Conn()
		tx, err := pc.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadWrite})
		if err != nil {
			return err
		}
		defer tx.Rollback(context.Background())
		// The embedded parser uses standard SQL strings. Pin the database parse to the same rule.
		if _, err := tx.Exec(ctx, "SET LOCAL standard_conforming_strings = on"); err != nil {
			return err
		}
		if dl, ok := ctx.Deadline(); ok {
			ms := max(time.Until(dl).Milliseconds(), 1)
			if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", ms)); err != nil {
				return err
			}
		}
		settings := map[string]string{"fleet.actor": actor, "application_name": "fleet:" + actor}
		for _, name := range a.ActorSettings {
			settings[name] = actor
		}
		for name, value := range settings {
			if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", name, value); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, text, pgx.QueryExecModeExec)
		if err != nil {
			return err
		}
		for _, f := range rows.FieldDescriptions() {
			out.Columns = append(out.Columns, f.Name)
		}
		size := int64(0)
		for rows.Next() {
			raw := rows.RawValues()
			row := make([]any, len(raw))
			for i, v := range raw {
				if v != nil {
					if utf8.Valid(v) {
						row[i] = string(v)
					} else {
						row[i] = "base64:" + b64(v)
					}
				}
			}
			b, _ := json.Marshal(row)
			if int64(len(out.Rows)) >= maxRows || size+int64(len(b)) > cap {
				out.Truncated = true
				continue // read every row: the statement runs to its end and its count is complete
			}
			size += int64(len(b)) + 1
			out.Rows = append(out.Rows, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		out.RowsAffected = rows.CommandTag().RowsAffected()
		if err := tx.Commit(ctx); err != nil {
			return writeCommitError(err)
		}
		out.Committed = true
		return nil
	})
	out.RowCount = len(out.Rows)
	if out.Truncated {
		out.Note = fmt.Sprintf("committed; returned %d of %d rows (maxRows or the reply size limit of %d bytes)", len(out.Rows), out.RowsAffected, cap)
	}
	return out, err
}
