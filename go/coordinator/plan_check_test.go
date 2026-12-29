package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// changeBase: the commit this change is compared with. On GitHub Actions it is the first parent of the checked out
// commit: main in a pull request's merge commit, the entry before it in the merge queue, the previous main on a push
// (the go-test job fetches two commits). Elsewhere it is the merge base with origin/main.
func changeBase() (string, error) {
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		return "HEAD^1", nil
	}
	base, err := testGit("merge-base", "HEAD", "origin/main")
	return strings.TrimSpace(base), err
}

func testGit(args ...string) (string, error) {
	out, err := osexec.Command("git", args...).Output()
	var exit *osexec.ExitError
	if errors.As(err, &exit) {
		err = fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(exit.Stderr)))
	}
	return string(out), err
}

// The two-role plan check (docs/designs/fleet-standard.md S2a): a statement that this change adds or alters is planned
// as fleet_app and as a role that bypasses row security. A key used only in the second plan was lost to row security.
// A finding is a CI warning and never fails the test; the test fails when the check itself cannot run.
func checkStatementPlans(t *testing.T, e *testCoordEnv) {
	base, err := changeBase()
	var changed, schema string
	if err == nil {
		changed, err = testGit("diff", "--name-only", "--relative", base, "--", "db")
	}
	if err == nil {
		schema, err = testGit("diff", "--name-only", "--relative", base, "--", "schema.sql", "schema", "migrations")
	}
	if err != nil {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("plan check: cannot read the base of this change: %v", err)
		}
		fmt.Printf("check: plan check skipped, no base to compare with: %v\n", err)
		return
	}
	files, err := filepath.Glob("db/*.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	all, touched, before := map[string]string{}, map[string]string{}, map[string]string{}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		planStatements(string(src), all)
		if slices.Contains(strings.Fields(changed), f) {
			planStatements(string(src), touched)
		}
	}
	if len(all) == 0 {
		t.Fatal("plan check: no statement found in db/*.sql.go")
	}
	for _, f := range strings.Fields(changed) {
		if !strings.HasSuffix(f, ".sql.go") {
			continue
		}
		// A file that this change adds has no base version.
		if listed, err := testGit("ls-tree", "--name-only", base, "--", f); err != nil {
			t.Fatalf("plan check: %v", err)
		} else if listed == "" {
			continue
		}
		src, err := testGit("show", base+":./"+f)
		if err != nil {
			t.Fatalf("plan check: %v", err)
		}
		planStatements(src, before)
	}
	known := map[string]bool{} // a renamed or moved statement is not a new one
	for _, sql := range before {
		known[sql] = true
	}
	fresh := map[string]string{}
	for name, sql := range touched {
		if !known[sql] {
			fresh[name] = sql
		}
	}

	plan := planner(t, e)
	// A page of History reads its messages and tasks by key. The page itself is written in Go, so no file of db/ holds it.
	page, _ := sqlHistoryPage(&contract.HistoryViewRequest{}, 0, 50, true, true, false, nil, nil)
	for name, sql := range map[string]string{"sqlHistoryPage": page, "HistoryExecutionActors": all["HistoryExecutionActors"], "HistoryRunTitles": all["HistoryRunTitles"]} {
		losses, err := plan(sql)
		if err != nil {
			t.Errorf("plan check: %s: %v", name, err)
		}
		for _, l := range losses {
			if l.table == "message" || l.table == "task" {
				t.Errorf("%s reads every %s for each entry: row security takes away %s (%s)", name, l.table, l.index, l.cond)
			}
		}
	}
	var failed []string
	report := func(name, sql string) []planLoss {
		losses, err := plan(sql)
		if err != nil {
			failed = append(failed, name)
		}
		return losses
	}
	found := map[string]bool{}
	var unsure []string // a loss that cannot be told from one before this change
	for _, name := range planNames(fresh) {
		now := report(name, fresh[name])
		if len(now) == 0 {
			continue
		}
		old := map[string]int{}
		if sql, ok := before[name]; ok {
			was, err := plan(sql)
			if err != nil {
				// The base text needs the base schema: sqlc also rewrites a column list for a new column.
				unsure = append(unsure, name)
				continue
			}
			for _, l := range was {
				old[l.table]++
			}
		}
		count := map[string]int{}
		for _, l := range now {
			count[l.table]++
		}
		for _, l := range now {
			if count[l.table] <= old[l.table] {
				continue // lost before this change
			}
			found[name] = true
			fmt.Printf("::warning title=Row security takes a key away::%s reads %s (%s) without its key %s: %s. Compute the value first (a parameter, a scalar subquery or a MATERIALIZED step), then compare the key with it (docs/designs/fleet-standard.md, S2a).\n",
				name, l.table, l.alias, l.index, l.cond)
		}
	}
	planned := len(fresh)
	if schema != "" {
		// A policy, function or index change can take a key from a statement that did not change, and the base schema is not
		// here to compare with: the list also holds the losses from before.
		for _, name := range planNames(all) {
			if _, done := fresh[name]; !done && len(report(name, all[name])) > 0 {
				unsure = append(unsure, name)
			}
		}
		planned = len(all)
	}
	if len(unsure) > 0 {
		slices.Sort(unsure)
		fmt.Printf("::notice title=Row security and a schema change::This change alters the schema or a migration, so every statement was planned. %d read a table without its key because of row security. The list may be old; the log of this job names them.\n", len(unsure))
		// One line each: go test -json cuts a line of over 1 KB, and scripts/go-test-cost.ts prints only lines that start so.
		for _, name := range unsure {
			fmt.Printf("check: row security takes a key from %s\n", name)
		}
	}
	fmt.Printf("check: plan check: %d new or changed statements, %d with a newly lost key; %d planned, %d could not be planned%s\n",
		len(fresh), len(found), planned-len(failed), len(failed), planList(failed))
}

func planList(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return ": " + strings.Join(names, ", ")
}

func planNames(m map[string]string) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// planStatement: one statement as sqlc writes it into db/*.sql.go.
var planStatement = regexp.MustCompile("(?s)= `-- name: (\\w+) :\\w+\n(.*?)`")

func planStatements(src string, into map[string]string) {
	for _, m := range planStatement.FindAllStringSubmatch(src, -1) {
		into[m[1]] = m[2]
	}
}

// planLoss: a table read whose index condition row security took away.
type planLoss struct{ table, alias, index, cond string }

type planNode struct {
	Type      string `json:"Node Type"`
	Relation  string `json:"Relation Name"`
	Alias     string
	Index     string `json:"Index Name"`
	IndexCond string `json:"Index Cond"`
	Plans     []planNode
}

type planReads struct {
	keyed []planLoss
	full  int
}

var planAliasCopy = regexp.MustCompile(`_\d+$`) // PostgreSQL numbers repeated aliases

// reads collects each table read by table and alias. Not "is there a Seq Scan": with sequential scans off, a statement
// without a key becomes an index scan without an Index Cond, which reads the whole table too.
func (n planNode) reads(into map[[2]string]*planReads) {
	if n.Relation != "" && n.Type != "ModifyTable" {
		alias := planAliasCopy.ReplaceAllString(n.Alias, "")
		key := [2]string{n.Relation, alias}
		if into[key] == nil {
			into[key] = &planReads{}
		}
		if index, cond := n.key(); cond != "" {
			into[key].keyed = append(into[key].keyed, planLoss{n.Relation, alias, index, cond})
		} else {
			into[key].full++
		}
	}
	for _, c := range n.Plans {
		c.reads(into)
	}
}

// key: the index condition of a read; a bitmap heap scan has it in the index scans below it.
func (n planNode) key() (index, cond string) {
	if n.IndexCond != "" || !strings.HasPrefix(n.Type, "Bitmap") {
		return n.Index, n.IndexCond
	}
	for _, c := range n.Plans {
		if index, cond = c.key(); cond != "" {
			return index, cond
		}
	}
	return "", ""
}

// planner answers the losses of one statement, or an error when PostgreSQL cannot plan it. GENERIC_PLAN takes $1
// without a value and does not run the statement. With sequential scans off, an empty table still shows whether a key
// can serve the read.
func planner(t *testing.T, e *testCoordEnv) func(sql string) ([]planLoss, error) {
	ctx := context.Background()
	conns := map[string]*pgx.Conn{}
	for _, role := range []string{"fleet_app", "postgres"} {
		conn, err := pgx.Connect(ctx, testPGURL(role, e.dbName, e.sockDir, e.pgPort))
		if err != nil {
			t.Fatalf("plan check: %v", err)
		}
		t.Cleanup(func() { conn.Close(ctx) })
		if _, err := conn.Exec(ctx, "SET enable_seqscan=off; SET jit=off; SET fleet.project_ids='*'"); err != nil {
			t.Fatalf("plan check: %v", err)
		}
		conns[role] = conn
	}
	read := func(role, sql string) (map[[2]string]*planReads, error) {
		results, err := conns[role].PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+sql).ReadAll()
		var refused *pgconn.PgError
		if errors.As(err, &refused) {
			return nil, err
		}
		if err != nil || len(results) != 1 || len(results[0].Rows) != 1 {
			t.Fatalf("plan check: no plan from PostgreSQL as %s: %v", role, err)
		}
		var top []struct{ Plan planNode }
		if err := json.Unmarshal(results[0].Rows[0][0], &top); err != nil || len(top) != 1 {
			t.Fatalf("plan check: unreadable plan: %v", err)
		}
		reads := map[[2]string]*planReads{}
		top[0].Plan.reads(reads)
		return reads, nil
	}
	return func(sql string) ([]planLoss, error) {
		app, err := read("fleet_app", sql)
		if err != nil {
			return nil, err
		}
		bypass, err := read("postgres", sql)
		if err != nil {
			return nil, err
		}
		var losses []planLoss
		for key, with := range bypass {
			// The policies' own reads are only in the app's plan. They add reads and take no key away.
			if under := app[key]; under != nil && len(under.keyed) < len(with.keyed) && under.full > with.full {
				losses = append(losses, with.keyed[0])
			}
		}
		slices.SortFunc(losses, func(a, b planLoss) int { return strings.Compare(a.table+" "+a.alias, b.table+" "+b.alias) })
		return losses, nil
	}
}
