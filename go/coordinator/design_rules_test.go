package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"fleet/contract"
)

var designSQLStarts = []string{"select", "insert", "update", "delete", "with"}

var designTxCalls = map[string]bool{"runTx": true, "runTxLocks": true, "runTxLocksOnce": true, "Tx": true, "TxLocks": true, "TxLocksOnce": true, "txLocks": true, "readOnce": true, "writeOnce": true, "onEnd": true, "Begin": true, "BeginTx": true, "BeginFunc": true, "BeginTxFunc": true}

// designCallExprName returns the called identifier or pkg.Name of fun, unwrapping generic type arguments.
func designCallExprName(fun ast.Expr) string {
	switch g := fun.(type) {
	case *ast.IndexExpr:
		fun = g.X
	case *ast.IndexListExpr:
		fun = g.X
	}
	switch x := fun.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			return id.Name + "." + x.Sel.Name
		}
	}
	return ""
}

// designCalleeName returns the final function or method name of fun, unwrapping generic type arguments.
func designCalleeName(fun ast.Expr) string {
	switch g := fun.(type) {
	case *ast.IndexExpr:
		fun = g.X
	case *ast.IndexListExpr:
		fun = g.X
	}
	switch x := fun.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

// designRuleHits returns rule ID -> positions of its violations in one file.
func designRuleHits(f *ast.File) map[string][]token.Pos {
	hits := map[string][]token.Pos{}
	add := func(rule string, n ast.Node) { hits[rule] = append(hits[rule], n.Pos()) }
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BasicLit:
			if x.Kind != token.STRING {
				break
			}
			s, err := strconv.Unquote(x.Value)
			if err != nil {
				break
			}
			// A keyword followed by more text ("select ... from"), or an upper-case keyword and a space
			// ("SELECT " + cols); a lone word such as "update" or the HTTP method "DELETE" is not SQL.
			if fields := strings.Fields(strings.TrimLeft(strings.TrimSpace(s), "(")); len(fields) > 0 {
				for _, kw := range designSQLStarts {
					if strings.EqualFold(fields[0], kw) && (len(fields) > 1 || fields[0] == strings.ToUpper(kw) && strings.HasSuffix(s, " ")) {
						add("R-SQL", x)
					}
				}
			}
		case *ast.CallExpr:
			if designTxCalls[designCalleeName(x.Fun)] {
				add("R-TX", x)
			}
		}
		return true
	})
	return hits
}

func TestDesignRules(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	found := map[string]map[string][]token.Pos{} // file -> rule -> positions
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, p, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if ast.IsGenerated(f) {
			continue
		}
		if hits := designRuleHits(f); len(hits) > 0 {
			found[p] = hits
		}
	}
	for file, rules := range found {
		for rule, pos := range rules {
			if !slices.Contains(designRulesOwned[file], rule) {
				t.Errorf("%s: breaks %s (DESIGN_RULES.md, %d places in the file); move it onto the standard", fset.Position(pos[0]), rule, len(pos))
			}
		}
	}
	designCheckTestLimits(t, designSources(t, true))
	designCheckWakeCauses(t, designSources(t, false))
}

// S13: every wake cause of a bot has a row in the table of docs/contracts/persistent-bots.md: the causes that the code
// gives a botWakeReq and those of the run records (contract.BotRunCauseValues).
func designCheckWakeCauses(t *testing.T, files []designFile) {
	t.Helper()
	causes := map[string]bool{}
	for _, c := range contract.BotRunCauseValues {
		causes[string(c)] = true
	}
	literal := func(e ast.Expr) (string, bool) {
		l, ok := e.(*ast.BasicLit)
		if !ok || l.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(l.Value)
		return s, err == nil
	}
	for _, file := range files {
		for _, decl := range file.ast.Decls {
			ast.Inspect(decl, func(n ast.Node) bool {
				x, ok := n.(*ast.CompositeLit)
				if !ok || designCalleeName(x.Type) != "botWakeReq" {
					return true
				}
				found := false
				for _, el := range x.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok || designCalleeName(kv.Key) != "Cause" {
						continue
					}
					if s, ok := literal(kv.Value); ok {
						causes[s], found = true, true
						continue
					}
					name := designCalleeName(kv.Value) // a variable: every string that its function assigns to it
					ast.Inspect(decl, func(n ast.Node) bool {
						if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == len(a.Rhs) {
							for i := range a.Lhs {
								if s, ok := literal(a.Rhs[i]); ok && name != "" && designCalleeName(a.Lhs[i]) == name {
									causes[s], found = true, true
								}
							}
						}
						return true
					})
				}
				if !found {
					t.Errorf("%s: S13: give botWakeReq.Cause as a string, or as a variable assigned from strings here", file.name)
				}
				return true
			})
		}
	}
	doc, err := os.ReadFile("../../docs/contracts/persistent-bots.md")
	if err != nil {
		t.Fatal(err)
	}
	_, table, ok := strings.Cut(string(doc), "\n## What a bot does\n")
	if !ok {
		t.Fatal("S13: docs/contracts/persistent-bots.md has no section \"What a bot does\"")
	}
	table, _, _ = strings.Cut(table, "\n## ")
	var rows []string
	for _, line := range strings.Split(table, "\n") {
		if strings.HasPrefix(line, "|") {
			rows = append(rows, line)
		}
	}
	all := strings.Join(rows, "\n")
	for _, c := range slices.Sorted(maps.Keys(causes)) {
		if !strings.Contains(all, "wake `"+c+"`") {
			t.Errorf("S13: wake cause %q has no row: add \"wake `%s`\" to the table in docs/contracts/persistent-bots.md", c, c)
		}
	}
}

// designPGSeeds: the test helpers that reach the test PostgreSQL (pg_fixture_test.go, lock_poll_concurrency_test.go).
var designPGSeeds = []string{"openTestCoordinator", "cloneTestDB", "ensureTestPostgres"}

// designLimitsFile: the most tests CI accepts, one number per kind (fleet.md#tests, DESIGN_RULES.md S12).
const designLimitsFile = "../../tests/limits.txt"

// designLimitLine: an entry, a kind and its number and, on a number above the base, the Fleet question the owner answered.
var designLimitLine = regexp.MustCompile(`^([a-z-]+)\s+(\d+)(?:\s+#\s+(Q-FLT-\d+))?$`)

type designLimit struct {
	n        int
	question string
}

// designLimits: kind -> limit, and the lines that are not an entry.
func designLimits(src string) (map[string]designLimit, []string) {
	limits, bad := map[string]designLimit{}, []string{}
	for _, l := range strings.Split(src, "\n") {
		if l = strings.TrimSpace(l); l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		m := designLimitLine.FindStringSubmatch(l)
		if m == nil {
			bad = append(bad, l)
			continue
		}
		n, _ := strconv.Atoi(m[2])
		limits[m[1]] = designLimit{n, m[3]}
	}
	return limits, bad
}

// designLimitsBase: the limits file on the base of this change (changeBase). On GitHub Actions an unreadable base fails
// the check. Elsewhere it is "" with the reason: only the comparison is skipped, CI makes it.
func designLimitsBase(t *testing.T) (src, skipped string) {
	t.Helper()
	base, err := changeBase()
	if err == nil {
		src, err = testGit("show", base+":./"+designLimitsFile)
	}
	if err != nil && strings.Contains(err.Error(), "exists on disk, but not in") {
		return "", "the base has no " + designLimitsFile
	}
	if err != nil && os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatalf("cannot read the base version of %s, so S12 cannot tell whether a limit grew: %v", designLimitsFile, err)
	}
	if err != nil {
		return "", err.Error()
	}
	return src, ""
}

// designGoTestRe: a top-level Go test function name (go test runs TestX and Test_x, not Testx; TestMain is the harness).
var designGoTestRe = regexp.MustCompile(`^Test([A-Z0-9_]|$)`)

// designCountGoTests: the top-level test functions in the _test.go files of the Go module (../ from go/coordinator),
// testdata excluded. The files are parsed, never run.
func designCountGoTests(t *testing.T) int {
	t.Helper()
	n := 0
	fset := token.NewFileSet()
	err := filepath.WalkDir("..", func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name != "TestMain" &&
				designGoTestRe.MatchString(fn.Name.Name) && fn.Type.Params.NumFields() == 1 {
				n++
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// designUITestCall: a node:test case in a tests/ui test file (test( or it( at the start of a statement or line); a case
// built in a loop counts once. designPyTestDef: a Python test function. designSmokeStep: a step of the smoke tests/trial/run.ts.
var (
	designUITestCall = regexp.MustCompile(`(?m)(?:^|[\s;)\]}])(?:test|it)\(`)
	designPyTestDef  = regexp.MustCompile(`(?m)^\s*def test_`)
	designSmokeStep  = regexp.MustCompile(`(?m)^\s*await step\(`)
)

// designCountUITests: the test cases of tests/ui/*.test.ts, *.test.mjs, *.test.py (scripts/check.sh app) and of the
// smoke (tests/trial/*.test.ts and each step of tests/trial/run.ts, scripts/check.sh smoke), counted in their source, and
// one per tests/ui/*.check.ts.
func designCountUITests(t *testing.T) int {
	t.Helper()
	n := 0
	for _, glob := range []string{"ui/*.test.ts", "ui/*.test.mjs", "ui/*.test.py", "trial/*.test.ts", "trial/run.ts", "ui/*.check.ts"} {
		paths, err := filepath.Glob(filepath.Join("..", "..", "tests", glob))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			src, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			re := designUITestCall
			if strings.HasSuffix(p, ".check.ts") {
				n++
				continue
			}
			if strings.HasSuffix(p, ".py") {
				re = designPyTestDef
			}
			if filepath.Base(p) == "run.ts" {
				re = designSmokeStep
			}
			n += len(re.FindAllIndex(src, -1))
		}
	}
	return n
}

// designBelowFails: a count below its number fails in a pull request and locally, where the change that removed the
// tests lowers the number. In the merge queue, on main and in the release gate it is a notice: two pull requests that
// each remove tests, checked apart, must not turn main red.
func designBelowFails() bool {
	return os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("GITHUB_EVENT_NAME") == "pull_request"
}

// S12: the tests stay within tests/limits.txt. Each count equals its number: a change that removes tests lowers the
// number in the same change, and a number above the base version needs the owner's answer in Fleet on its line.
func designCheckTestLimits(t *testing.T, files []designFile) {
	t.Helper()
	src, err := os.ReadFile(designLimitsFile)
	if err != nil {
		t.Fatal(err)
	}
	limits, bad := designLimits(string(src))
	for _, l := range bad {
		t.Errorf("tests/limits.txt: %q is not an entry: write <kind> <number>, or <kind> <number> # Q-FLT-<n> for a raised number (fleet.md#tests)", l)
	}
	counts := map[string]struct {
		n    int
		what string
	}{
		"go-tests":         {designCountGoTests(t), "top-level Go test functions"},
		"go-pg-test-files": {len(designPGTestFiles(files)), "go/coordinator test files that reach the test PostgreSQL (" + strings.Join(designPGSeeds, ", ") + ")"},
		"ui-tests":         {designCountUITests(t), "test cases in tests/ui/*.test.ts, *.test.mjs, *.test.py and tests/trial/*.test.ts, steps of tests/trial/run.ts, and tests/ui/*.check.ts files"},
	}
	for kind, c := range counts {
		limit, ok := limits[kind]
		switch {
		case !ok:
			t.Errorf("tests/limits.txt has no %s line (%d %s)", kind, c.n, c.what)
		case c.n > limit.n:
			t.Errorf("%d %s, over the limit of %d in tests/limits.txt. Replace an old test instead of adding one, or get the owner's answer in Fleet and raise the number with the question code on its line: %s %d # Q-FLT-<n> (fleet.md#tests)", c.n, c.what, limit.n, kind, c.n)
		case c.n < limit.n && designBelowFails():
			t.Errorf("%d %s, below the limit of %d: lower the number in tests/limits.txt to %s %d in this change", c.n, c.what, limit.n, kind, c.n)
		case c.n < limit.n:
			t.Logf("notice: %d %s, below the limit of %d: the next change lowers tests/limits.txt to %s %d", c.n, c.what, limit.n, kind, c.n)
		}
	}
	for kind := range limits {
		if _, ok := counts[kind]; !ok {
			t.Errorf("tests/limits.txt: %s is not a counted kind", kind)
		}
	}
	baseSrc, skipped := designLimitsBase(t)
	if skipped != "" {
		t.Logf("tests/limits.txt is not compared with its base (CI does): %s", skipped)
		return
	}
	base, _ := designLimits(baseSrc)
	for kind, limit := range limits {
		// A raise names a new answer: the code of an earlier raise does not cover another one.
		if b, ok := base[kind]; ok && limit.n > b.n && (limit.question == "" || limit.question == b.question) {
			t.Errorf("tests/limits.txt: %s %d is above the base's %d without a new owner's answer. Replace an old test instead, or get the owner's answer to a new Fleet question and name it on the line: %s %d # Q-FLT-<n> (fleet.md#tests)", kind, limit.n, b.n, kind, limit.n)
		}
	}
}

// designPGTestFiles: the test files that reach a seed, directly or through a function, method or package-level
// variable declared in a test file of the package. A method is matched by its name on any receiver (x.name), so the
// graph needs no type checking; the files are parsed, never run.
func designPGTestFiles(files []designFile) []string {
	type decl struct {
		key  string // "name" for a function or variable, ".name" for a method
		refs map[string]bool
	}
	refsOf := func(nodes ...ast.Node) map[string]bool {
		refs := map[string]bool{}
		var visit func(n ast.Node) bool
		visit = func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				refs["."+x.Sel.Name] = true
				ast.Inspect(x.X, visit)
				return false
			case *ast.Ident:
				refs[x.Name] = true
			}
			return true
		}
		for _, n := range nodes {
			ast.Inspect(n, visit)
		}
		return refs
	}
	byFile := map[string][]decl{}
	for _, f := range files {
		for _, d := range f.ast.Decls {
			switch x := d.(type) {
			case *ast.FuncDecl:
				key := x.Name.Name
				if x.Recv != nil {
					key = "." + key
				}
				nodes := []ast.Node{x.Type}
				if x.Body != nil {
					nodes = append(nodes, x.Body)
				}
				byFile[f.name] = append(byFile[f.name], decl{key, refsOf(nodes...)})
			case *ast.GenDecl:
				for _, s := range x.Specs {
					if v, ok := s.(*ast.ValueSpec); ok {
						nodes := []ast.Node{}
						for _, e := range v.Values {
							nodes = append(nodes, e)
						}
						refs := refsOf(nodes...)
						for _, n := range v.Names {
							byFile[f.name] = append(byFile[f.name], decl{n.Name, refs})
						}
					}
				}
			}
		}
	}
	reach := map[string]bool{}
	for _, s := range designPGSeeds {
		reach[s] = true
	}
	reaches := func(d decl) bool {
		for r := range d.refs {
			if reach[r] {
				return true
			}
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		for _, ds := range byFile {
			for _, d := range ds {
				if !reach[d.key] && reaches(d) {
					reach[d.key], changed = true, true
				}
			}
		}
	}
	var out []string
	for name, ds := range byFile {
		if slices.ContainsFunc(ds, reaches) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// The S5/S6 checks of the work kit and its queues (DESIGN_RULES.md). designKitAreas: the file-name prefixes of the
// areas whose item work runs on the kit; an area moving onto the kit adds its prefix.
var designKitAreas = []string{"resource_", "pipeline_work", "delegation_work", "upload_work", "artifact_verify_work", "access_work", "review_results"}

func designKitArea(name string) bool {
	for _, p := range designKitAreas {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

type designFile struct {
	name string
	ast  *ast.File
}

// designSources: the package's Go files, parsed; tests true gives the test files instead.
func designSources(t *testing.T, tests bool) []designFile {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	fset := token.NewFileSet()
	var out []designFile
	for _, n := range names {
		if strings.HasSuffix(n, "_test.go") != tests {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if !tests && ast.IsGenerated(f) {
			continue
		}
		out = append(out, designFile{n, f})
	}
	return out
}

// designLiterals: every string expression of f, constant-folded: literal parts concatenated, any other operand "?".
func designLiterals(f *ast.File) []string {
	var fold func(e ast.Expr) (string, bool)
	fold = func(e ast.Expr) (string, bool) {
		switch x := e.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				s, _ := strconv.Unquote(x.Value)
				return s, true
			}
		case *ast.BinaryExpr:
			if x.Op == token.ADD {
				a, okA := fold(x.X)
				b, okB := fold(x.Y)
				return a + b, okA || okB
			}
		case *ast.ParenExpr:
			return fold(x.X)
		}
		return "?", false
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BinaryExpr:
			if s, ok := fold(x); ok && x.Op == token.ADD {
				out = append(out, s)
				return false
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				s, _ := strconv.Unquote(x.Value)
				out = append(out, s)
			}
		}
		return true
	})
	return out
}

var (
	designAssign    = regexp.MustCompile(`(?:^|,)\s*([a-z_]+)\s*=`)
	designClauseEnd = regexp.MustCompile(`(?i)\b(WHERE|FROM|RETURNING)\b`)
	designDoUpdate  = regexp.MustCompile(`(?is)\bDO\s+UPDATE\s+SET\s+(.*)`)
	designTableRes  sync.Map // table -> [3]*regexp.Regexp
)

// designWrites: the columns of table that sql writes (UPDATE ... SET, INSERT column lists, ON CONFLICT DO UPDATE SET),
// and "DELETE" when it deletes rows of table.
func designWrites(sql, table string) []string {
	if !strings.Contains(sql, table) {
		return nil
	}
	v, ok := designTableRes.Load(table)
	if !ok {
		t := regexp.QuoteMeta(table)
		v, _ = designTableRes.LoadOrStore(table, [3]*regexp.Regexp{
			regexp.MustCompile(`(?is)\bUPDATE\s+` + t + `\b(?:\s+[a-z]+)?\s+SET\s+(.*)`),
			regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+` + t + `\s*\(([^)]*)\)(.*)`),
			regexp.MustCompile(`(?is)\bDELETE\s+FROM\s+` + t + `\b`)})
	}
	res := v.([3]*regexp.Regexp)
	var cols []string
	set := func(clause string) {
		if i := designClauseEnd.FindStringIndex(clause); i != nil {
			clause = clause[:i[0]]
		}
		for _, m := range designAssign.FindAllStringSubmatch(clause, -1) {
			cols = append(cols, m[1])
		}
	}
	for _, m := range res[0].FindAllStringSubmatch(sql, -1) {
		set(m[1])
	}
	for _, m := range res[1].FindAllStringSubmatch(sql, -1) {
		for _, c := range strings.Split(m[1], ",") {
			cols = append(cols, strings.TrimSpace(c))
		}
		if u := designDoUpdate.FindStringSubmatch(m[2]); u != nil {
			set(u[1])
		}
	}
	if res[2].MatchString(sql) {
		cols = append(cols, "DELETE")
	}
	return cols
}

type designOwner struct {
	table, owner string
	columns      []string
}

// designStateOwners: each state column of a machine and the one file that may write it (S5). The retry columns of
// every registered kit queue's table belong to the kit (S6).
func designStateOwners() []designOwner {
	out := []designOwner{
		{"resource_build", "resource_states.go", []string{"phase", "scan_done", "after_execution_id", "generation", "DELETE"}},
		{"resource_project_summary", "resource_states.go", []string{"ready", "epoch"}},
		{"resource_metadata_repair", "resource_states.go", []string{"done", "after_execution_id", "DELETE"}},
		{"command", "commands.go", []string{"status", "stop_detail"}},
		{"execution", "execution_states.go", []string{"state"}},
		{"task", "tasks.go", []string{"state"}},
		{"question", "question_states.go", []string{"state"}},
		{"question", "problems.go", []string{"cause"}},
		{"experiment", "experiment_states.go", []string{"state"}},
		{"host", "host_states.go", []string{"state"}},
		{"connection_key", "key_states.go", []string{"state"}},
		{"agent_gap_finding", "agent_gap_findings.go", []string{"state"}},
		{"access_grant", "access_states.go", []string{"state"}},
		{"artifact_copy", "artifact_states.go", []string{"state"}},
		{"store", "artifact_states.go", []string{"state"}},
		{"audit_log", "audit.go", []string{"target"}}, // S4: the audit is written only through audit()
	}
	for _, q := range kitQueues {
		out = append(out, designOwner{q.Retry.Table, "work_kit.go", []string{"attempts", "next_attempt_at", "last_error"}})
	}
	return out
}

// S5: a machine's state columns and a kit queue's retry columns are written only by their owner file.
func TestDesignStateWrites(t *testing.T) {
	if got := strings.Join(designWrites(`INSERT INTO resource_build(project_id,phase) VALUES($1,'x') ON CONFLICT(project_id) DO UPDATE SET attempts=1 WHERE resource_build.phase='y'`, "resource_build"), ","); got != "project_id,phase,attempts" {
		t.Fatal("the write scanner is broken:", got)
	}
	if len(kitQueues) == 0 {
		t.Fatal("no work kit queue is registered")
	}
	// Typed queries (queries/*.sql) that write an owned column may be called only from its owner file.
	owned := map[string]designOwner{} // query name -> owner
	sqlFiles, err := filepath.Glob("queries/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range sqlFiles {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range strings.Split(string(raw), "-- name: ")[1:] {
			name, body, _ := strings.Cut(part, "\n")
			name = strings.Fields(name)[0]
			for _, o := range designStateOwners() {
				for _, c := range designWrites(body, o.table) {
					if slices.Contains(o.columns, c) {
						owned[name] = o
					}
				}
			}
		}
	}
	if len(owned) == 0 {
		t.Fatal("the query scanner found no owned write in queries/*.sql")
	}
	for _, f := range designSources(t, false) {
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if o, ok := owned[sel.Sel.Name]; ok && f.name != o.owner {
					t.Errorf("%s uses query %s, which writes %s state only %s may write (DESIGN_RULES.md S5)", f.name, sel.Sel.Name, o.table, o.owner)
				}
			}
			return true
		})
		for _, sql := range designLiterals(f.ast) {
			for _, o := range designStateOwners() {
				if f.name == o.owner {
					continue
				}
				for _, c := range designWrites(sql, o.table) {
					if slices.Contains(o.columns, c) {
						t.Errorf("%s writes %s.%s, which only %s may write (DESIGN_RULES.md S5): %.120s", f.name, o.table, c, o.owner, strings.Join(strings.Fields(sql), " "))
					}
				}
			}
		}
	}
}

var (
	designBackgroundHelpers    = map[string]bool{"every": true, "everyWake": true, "coalesced": true, "untilDone": true, "parallel": true, "retryCall": true, "boundedCall": true}
	designBackgroundOwnedFuncs = map[string]bool{"everyWake": true, "coalesced": true, "untilDone": true, "parallel": true, "retryCall": true, "boundedCall": true}
	designBackgroundStartCalls = map[string]bool{"every": true, "everyWake": true, "untilDone": true}
	designSchedulingBanned     = map[string]bool{
		"time.NewTicker": true, "time.After": true, "time.NewTimer": true,
		"time.Sleep": true, "time.Tick": true, "time.AfterFunc": true,
		"pgx.Connect": true, "go": true,
		"every": true, "everyWake": true, "coalesced": true, "untilDone": true,
	}
)

func designSchedulingHit(n ast.Node, includeRand bool) string {
	switch x := n.(type) {
	case *ast.GoStmt:
		return "go"
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok {
			name := id.Name + "." + x.Sel.Name
			if (includeRand && id.Name == "rand") || designSchedulingBanned[name] {
				return name
			}
		}
	case *ast.CallExpr:
		if name := designCallExprName(x.Fun); designBackgroundHelpers[name] {
			return name
		}
	}
	return ""
}

func designCheckBackgroundFile(t *testing.T, f *ast.File) {
	t.Helper()
	defined := map[string]bool{}
	bgHits := map[string]int{}
	everyDelegates := false
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			ast.Inspect(decl, func(n ast.Node) bool {
				if name := designSchedulingHit(n, false); name != "" && !designBackgroundHelpers[name] {
					t.Errorf("background.go uses %s outside its owned helpers (DESIGN_RULES.md S6)", name)
				}
				return true
			})
			continue
		}
		fnName := fn.Name.Name
		defined[fnName] = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if fnName == "every" {
				if call, ok := n.(*ast.CallExpr); ok && designCallExprName(call.Fun) == "everyWake" {
					everyDelegates = true
				}
			}
			if name := designSchedulingHit(n, false); name != "" && !designBackgroundHelpers[name] {
				if designBackgroundOwnedFuncs[fnName] {
					bgHits[fnName]++
				} else {
					t.Errorf("background.go (%s) uses %s outside its owned helpers (DESIGN_RULES.md S6)", fnName, name)
				}
			}
			return true
		})
	}
	for name := range designBackgroundHelpers {
		if !defined[name] {
			t.Errorf("background.go must define %s (DESIGN_RULES.md S6)", name)
		}
	}
	if !everyDelegates {
		t.Error("background.go: every() must delegate to everyWake() (DESIGN_RULES.md S6)")
	}
	for name := range designBackgroundOwnedFuncs {
		if bgHits[name] == 0 {
			t.Errorf("background.go: owned helper %s has no scheduling hit (stale exemption)", name)
		}
	}
}

// designStartupFuncs returns the package-level functions registered via onStart(...) or called solely from main()
// or an onStart(...) callback, excluding general helpers used elsewhere and callbacks passed into background helpers.
func designStartupFuncs(sources []designFile) map[string]bool {
	startup := map[string]bool{"main": true}
	calledInStartup := map[string]bool{}
	usedOutside := map[string]bool{}
	var walkStartup func(n ast.Node)
	var walkOther func(n ast.Node, inInit bool)
	handleOnStart := func(call *ast.CallExpr, inInit bool) bool {
		if !inInit || designCallExprName(call.Fun) != "onStart" || len(call.Args) != 1 {
			return false
		}
		switch a := call.Args[0].(type) {
		case *ast.Ident:
			startup[a.Name] = true
		case *ast.FuncLit:
			walkStartup(a.Body)
		default:
			walkOther(a, false)
		}
		return true
	}
	walkStartup = func(n ast.Node) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			switch x := cur.(type) {
			case *ast.GoStmt:
				walkOther(x, false)
				return false
			case *ast.FuncLit:
				walkOther(x.Body, false)
				return false
			case *ast.CallExpr:
				name := designCallExprName(x.Fun)
				if name != "" && !strings.Contains(name, ".") && !designBackgroundHelpers[name] {
					calledInStartup[name] = true
				} else if name == "" || strings.Contains(name, ".") {
					walkOther(x.Fun, false)
				}
				for _, arg := range x.Args {
					if designBackgroundHelpers[name] {
						if fl, ok := arg.(*ast.FuncLit); ok {
							walkOther(fl.Body, false)
							continue
						}
					}
					walkStartup(arg)
				}
				return false
			}
			return true
		})
	}
	walkOther = func(n ast.Node, inInit bool) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			switch x := cur.(type) {
			case *ast.FuncLit:
				walkOther(x.Body, false)
				return false
			case *ast.CallExpr:
				if handleOnStart(x, inInit) {
					return false
				}
			case *ast.Ident:
				usedOutside[x.Name] = true
			case *ast.SelectorExpr:
				walkOther(x.X, false)
				return false
			}
			return true
		})
	}
	for _, src := range sources {
		for _, decl := range src.ast.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				walkOther(decl, false)
				continue
			}
			if fn.Recv == nil && fn.Name.Name == "main" {
				walkStartup(fn.Body)
				continue
			}
			walkOther(fn.Body, fn.Recv == nil && fn.Name.Name == "init")
		}
	}
	for name := range calledInStartup {
		if !usedOutside[name] {
			startup[name] = true
		}
	}
	return startup
}

func designCheckNonKitFile(t *testing.T, f designFile, startup map[string]bool) {
	t.Helper()
	for _, decl := range f.ast.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			ast.Inspect(decl, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if name := designCallExprName(call.Fun); designBackgroundStartCalls[name] {
						t.Errorf("%s calls %s in a package variable initializer instead of onStart/main (DESIGN_RULES.md S6)", f.name, name)
					}
				}
				return true
			})
			continue
		}
		inInit := fn.Recv == nil && fn.Name.Name == "init"
		inStartup := fn.Recv == nil && startup[fn.Name.Name]
		var walk func(n ast.Node, okStartup, allowOnStart bool)
		walk = func(n ast.Node, okStartup, allowOnStart bool) {
			if n == nil {
				return
			}
			ast.Inspect(n, func(cur ast.Node) bool {
				switch x := cur.(type) {
				case *ast.FuncLit:
					walk(x.Body, false, false)
					return false
				case *ast.CallExpr:
					name := designCallExprName(x.Fun)
					if allowOnStart && name == "onStart" && len(x.Args) == 1 {
						if fl, ok := x.Args[0].(*ast.FuncLit); ok {
							walk(fl.Body, true, false)
							return false
						}
					}
					if designBackgroundStartCalls[name] && !okStartup {
						t.Errorf("%s (%s) calls %s outside startup (onStart/main) (DESIGN_RULES.md S6)", f.name, fn.Name.Name, name)
					}
					if name == "coalesced" && !okStartup {
						t.Errorf("%s (%s) calls coalesced outside package init/startup (DESIGN_RULES.md S6)", f.name, fn.Name.Name)
					}
				}
				return true
			})
		}
		walk(fn.Body, inStartup, inInit)
	}
}

// designCheckScheduling (S6): background.go owns periodic passes (every/everyWake) and background helpers in its named
// functions; non-kit files schedule periodic passes only at startup; in the kit's areas only the kit schedules (no
// goroutines, tickers, timers, sleeps, own connections, randomness, background helpers or statement clock).
func designCheckScheduling(t *testing.T) {
	sources := designSources(t, false)
	startup := designStartupFuncs(sources)
	seenKit := 0
	seenBg := false
	for _, f := range sources {
		if f.name == "background.go" {
			seenBg = true
			designCheckBackgroundFile(t, f.ast)
			continue
		}
		for _, decl := range f.ast.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && designBackgroundHelpers[fn.Name.Name] {
				t.Errorf("%s defines %s; background helpers belong only in background.go (DESIGN_RULES.md S6)", f.name, fn.Name.Name)
			}
		}
		if !designKitArea(f.name) && f.name != "work_kit.go" {
			designCheckNonKitFile(t, f, startup)
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			if name := designSchedulingHit(n, true); name != "" {
				if f.name == "work_kit.go" {
					seenKit++
				} else {
					t.Errorf("%s uses %s; only the work kit schedules (DESIGN_RULES.md S6)", f.name, name)
				}
			}
			return true
		})
		for _, sql := range designLiterals(f.ast) {
			if strings.Contains(sql, "statement_timestamp()") && f.name != "work_kit.go" {
				t.Errorf("%s reads the statement clock; queue SQL gets the kit's $now (DESIGN_RULES.md S6): %.80s", f.name, sql)
			}
		}
	}
	if !seenBg {
		t.Fatal("background.go was not scanned")
	}
	if seenKit == 0 {
		t.Fatal("the scheduling scanner found nothing in work_kit.go")
	}
}

// S5: the transition tables (resource build and repair, execution, question, experiment) cover the schema's states: every
// state has a row or is declared terminal, every target is a state, every state is reachable and reaches a terminal one,
// and buildTransition moves only to declared phases.
func TestDesignTransitions(t *testing.T) {
	schema := []byte(migrationsText())
	m := regexp.MustCompile(`phase text NOT NULL DEFAULT '(\w+)' CHECK\(phase IN \(([^)]*)\)\)`).FindSubmatch(schema)
	if m == nil {
		t.Fatal("resource_build.phase check not found in schema.sql")
	}
	var phases []string
	for _, p := range strings.Split(string(m[2]), ",") {
		phases = append(phases, strings.Trim(strings.TrimSpace(p), "'"))
	}
	if !strings.Contains(string(schema), `ADD COLUMN ready boolean GENERATED ALWAYS AS (phase = 'ready') STORED`) {
		t.Error("resource_build.ready must be generated from phase (migration 76)")
	}
	check := func(name string, table map[string][]string, states []string, ends func(string) bool, starts ...string) {
		if ends == nil {
			ends = func(s string) bool { return len(table[s]) == 0 }
		}
		for _, s := range states {
			if _, ok := table[s]; !ok {
				t.Errorf("%s: state %s has no transition row (declare it terminal with nil)", name, s)
			}
		}
		for s, targets := range table {
			if !slices.Contains(states, s) {
				t.Errorf("%s: row %s is no state", name, s)
			}
			for _, to := range targets {
				if !slices.Contains(states, to) {
					t.Errorf("%s: %s -> %s is no state", name, s, to)
				}
			}
		}
		reach := map[string]bool{}
		var walk func(string)
		walk = func(s string) {
			if !reach[s] {
				reach[s] = true
				for _, to := range table[s] {
					walk(to)
				}
			}
		}
		for _, s := range starts {
			walk(s)
		}
		for _, s := range states {
			if !reach[s] {
				t.Errorf("%s: state %s is unreachable", name, s)
			}
			seen := map[string]bool{}
			var down func(string) bool
			down = func(x string) bool {
				if ends(x) {
					return true
				}
				if seen[x] {
					return false
				}
				seen[x] = true
				for _, to := range table[x] {
					if to != x && down(to) {
						return true
					}
				}
				return false
			}
			if !down(s) {
				t.Errorf("%s: state %s never reaches a terminal state", name, s)
			}
		}
	}
	check("build", buildTransitions, phases, nil, string(m[1]), "clearing")
	check("repair", repairTransitions, []string{"enumerating", "done", "deleted"}, nil, "enumerating")
	cm := regexp.MustCompile(`CREATE TYPE command_status AS ENUM \(([^)]*)\)`).FindSubmatch(schema)
	if cm == nil {
		t.Fatal("command_status enum not found in schema.sql")
	}
	var statuses []string
	for _, p := range strings.Split(string(cm[1]), ",") {
		statuses = append(statuses, strings.Trim(strings.TrimSpace(p), "'"))
	}
	check("command", commandTransitions, statuses, nil, "pending")
	enum := func(re string) []string {
		m := regexp.MustCompile(re).FindSubmatch(schema)
		if m == nil {
			t.Fatalf("%s not found in schema.sql", re)
		}
		var out []string
		for _, v := range strings.Split(string(m[1]), ",") {
			out = append(out, strings.Trim(strings.TrimSpace(v), "'"))
		}
		return out
	}
	executionStates := enum(`CREATE TYPE execution_state AS ENUM \(([^)]*)\)`)
	check("execution", executionTransitions, executionStates, nil, "preparing")
	check("pipeline step", pipelineStepTransitions, executionStates, executionEnds, "preparing")
	check("task", taskTransitions, enum(`CREATE TYPE task_state AS ENUM \(([^)]*)\)`), nil, "queued", "paused")
	check("question", questionTransitions, enum(`CREATE TYPE question_state AS ENUM \(([^)]*)\)`), nil, "open")
	check("experiment", experimentTransitions, enum(`state text NOT NULL DEFAULT 'draft' CHECK \(state IN \(([^)]*)\)\)`), nil, "draft")
	check("host", hostTransitions, enum(`state text NOT NULL DEFAULT 'active' CHECK \(state IN \(('active', 'removed')\)\)`), func(s string) bool { return s == "removed" }, "active")
	check("agent gap finding", agentGapFindingTransitions, enum(`ADD CONSTRAINT agent_gap_finding_state_check CHECK \(state IN \(([^)]*)\)\)`), nil, "open")
	check("connection key", connectionKeyTransitions, enum(`ADD CONSTRAINT connection_key_state_check CHECK \(state IN \(([^)]*)\)\)`), nil, "active")
	for _, move := range [][2]string{{"active", "draining"}, {"draining", "active"}, {"draining", "retired"}} {
		if !slices.Contains(connectionKeyTransitions[move[0]], move[1]) {
			t.Errorf("connection key: required rotation path %s -> %s is missing", move[0], move[1])
		}
	}
	check("artifact copy", artifactCopyTransitions, enum(`CREATE TABLE artifact_copy\([\s\S]*?CHECK \(state IN \(([^)]*)\)\)`), func(s string) bool { return s == "deleted" }, "pending", "copying", "verified")
	check("store", storeTransitions, enum(`CREATE TABLE store\([\s\S]*?CHECK \(state IN \(([^)]*)\)\)`), func(s string) bool { return s == "unreachable" }, "reachable", "unreachable")
	check("access grant", accessGrantTransitions, enum(`CREATE TABLE access_grant \([\s\S]*?CHECK \(state IN \(([^)]*)\)\)`), nil, "asked")
	src, err := os.ReadFile("resource_states.go")
	if err != nil {
		t.Fatal(err)
	}
	targets := regexp.MustCompile(`\bto\("(\w+)"`).FindAllSubmatch(src, -1)
	if len(targets) == 0 {
		t.Fatal("no buildTransition targets found")
	}
	for _, x := range targets {
		if !slices.Contains(phases, string(x[1])) {
			t.Errorf("buildTransition moves to %s, which is no phase", x[1])
		}
	}
}

// S6, the work kit rule: only the kit schedules (designCheckScheduling), and code of the kit's areas never opens a
// transaction; the kit gives each step, selection, failure and restart one.
func TestDesignTransactions(t *testing.T) {
	designCheckScheduling(t)
	opens := map[string]bool{"runTx": true, "runTxLocks": true, "runTxLocksOnce": true, "Tx": true, "TxLocks": true, "TxLocksOnce": true, "txLocks": true, "readOnce": true, "writeOnce": true, "Read": true, "Write": true, "Begin": true, "BeginTx": true, "BeginFunc": true, "BeginTxFunc": true}
	for _, f := range designSources(t, false) {
		if !designKitArea(f.name) {
			continue
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := ""
			switch x := call.Fun.(type) {
			case *ast.Ident:
				name = x.Name
			case *ast.SelectorExpr:
				name = x.Sel.Name
				if r, ok := x.X.(*ast.SelectorExpr); (name == "Read" || name == "Write") && (!ok || r.Sel.Name != "store") {
					name = "" // an io.Writer, not store.Read/Write
				}
			}
			if opens[name] {
				t.Errorf("%s: %s opens a transaction; work runs in the kit's (DESIGN_RULES.md S6)", f.name, name)
			}
			return true
		})
	}
}

// designRulesOwned: the files that own what a rule keeps out of every other file (DESIGN_RULES.md S2, S3): the
// database boundary, the work kit, the run-time SQL builder and the ClickHouse queries, which sqlc cannot generate.
var designRulesOwned = map[string][]string{
	"db_explain.go":    {"R-TX"},
	"db_meter.go":      {"R-SQL"},
	"store.go":         {"R-TX"},
	"tx.go":            {"R-TX"},
	"wake_outbox.go":   {"R-TX"},
	"work_kit.go":      {"R-SQL", "R-TX"},
	"host_metrics.go":  {"R-SQL"},
	"telemetry.go":     {"R-SQL"},
	"rules.go":         {"R-SQL"},
	"rules_cleanup.go": {"R-SQL"},
	"sql_builder.go":   {"R-SQL"},
}
