package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// stateEnums: the state enums and CHECK columns whose every value needs a
// stateLimits entry or a stateTerminal listing, with the entity they map to.
var stateEnums = map[string]string{
	"execution_state": "execution",
	"task_state":      "task",
	"question_state":  "question",
	"command_status":  "command",
	"observation":     "observation",
}

var stateChecks = map[string]string{
	"problem.phase":       "problem",
	"problem.stall_stage": "problem-stall",
}

// TestStateLimitsCoverEveryState is the guard of the state deadlines registry:
// a new non-terminal state without a limit, action and actor fails here.
func TestStateLimitsCoverEveryState(t *testing.T) {
	e := openTestDB(t)
	values := map[string][]string{}
	rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT t.typname, en.enumlabel FROM pg_type t
		JOIN pg_enum en ON en.enumtypid=t.oid JOIN pg_namespace n ON n.oid=t.typnamespace
		WHERE n.nspname='public' AND t.typname = ANY($1) ORDER BY t.typname, en.enumsortorder`, slices.Collect(mapKeys(stateEnums)))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var typ, label string
		if err := rows.Scan(&typ, &label); err != nil {
			t.Fatal(err)
		}
		values[stateEnums[typ]] = append(values[stateEnums[typ]], label)
	}
	rows.Close()
	for column, entity := range stateChecks {
		table, col, _ := strings.Cut(column, ".")
		var defs []string
		crow, err := e.ownerStore.pool.Query(e.ctx, `SELECT pg_get_constraintdef(c.oid) FROM pg_constraint c
			JOIN pg_class r ON r.oid=c.conrelid WHERE r.relname=$1 AND c.contype='c'`, table)
		if err != nil {
			t.Fatal(err)
		}
		for crow.Next() {
			var def string
			if err := crow.Scan(&def); err != nil {
				t.Fatal(err)
			}
			// The current CHECK reads ((col = ANY (ARRAY['a'::text, ...]))).
			if _, list, ok := strings.Cut(def, "("+col+" = ANY (ARRAY["); ok {
				list, _, _ = strings.Cut(list, "])")
				defs = append(defs, list)
			}
		}
		crow.Close()
		if len(defs) == 0 {
			t.Fatalf("no CHECK constraint lists %s", column)
		}
		for _, def := range defs {
			for _, item := range strings.Split(def, ",") {
				v, _, _ := strings.Cut(strings.Trim(strings.TrimSpace(item), "'"), "'::")
				if v != "" && !slices.Contains(values[entity], v) {
					values[entity] = append(values[entity], v)
				}
			}
		}
	}
	for entity := range stateTerminal {
		if len(values[entity]) == 0 {
			t.Fatalf("read no values for %s", entity)
		}
	}
	for _, gap := range stateLimitGaps(values, stateLimits) {
		t.Error(gap)
	}
}

// stateLimitGaps lists the state values with no entry and the terminal values with one.
func stateLimitGaps(values map[string][]string, limits map[stateKey]stateLimit) []string {
	var gaps []string
	for entity, states := range values {
		for _, v := range states {
			_, limited := limits[stateKey{entity, v}]
			terminal := slices.Contains(stateTerminal[entity], v)
			switch {
			case terminal && limited:
				gaps = append(gaps, entity+" "+strconv.Quote(v)+" is terminal but has a stateLimits entry")
			case !terminal && !limited:
				gaps = append(gaps, entity+" "+strconv.Quote(v)+" has no limit: add stateLimits[{"+strconv.Quote(entity)+", "+strconv.Quote(v)+
					"}] in state_limits.go with its limit, action, actor chain and the owner function that enforces it, or list it in stateTerminal")
			}
		}
	}
	return gaps
}

// The guard itself: a state that loses its entry, or a new enum value, fails.
func TestStateLimitsGuardCatchesMissingState(t *testing.T) {
	limits := maps.Clone(stateLimits)
	delete(limits, stateKey{"execution", "running"})
	values := map[string][]string{"execution": {"preparing", "running", "succeeded"}, "task": {"queued", "blocked_forever"}}
	gaps := stateLimitGaps(values, limits)
	if len(gaps) != 2 || !slices.ContainsFunc(gaps, func(g string) bool { return strings.HasPrefix(g, `execution "running" has no limit`) }) ||
		!slices.ContainsFunc(gaps, func(g string) bool { return strings.HasPrefix(g, `task "blocked_forever" has no limit`) }) {
		t.Fatalf("guard gaps = %q", gaps)
	}
}

// TestStateLimitsEntriesAreComplete: every entry has a closed action, a limit
// unless it is a hold or declared, an actor chain ending in the owner, an owner
// function that exists in this package, and one sentence with all four fields.
func TestStateLimitsEntriesAreComplete(t *testing.T) {
	funcs := packageFuncs(t)
	closed := []limitAction{limitAbandonRetryOnce, limitWithdraw, limitEscalate, limitRaiseProblem, limitShow, limitAskOwner, limitHold, limitDeclared}
	for k, l := range stateLimits {
		name := k.Entity + " " + k.State
		if !slices.Contains(closed, l.Action) {
			t.Errorf("%s: action %q is outside the closed list", name, l.Action)
		}
		timed := l.Action != limitHold && l.Action != limitDeclared
		if timed != (l.Limit > 0) {
			t.Errorf("%s: action %q with limit %s; only hold and declared entries have no limit", name, l.Action, l.Limit)
		}
		if len(l.Actors) == 0 || l.Actors[len(l.Actors)-1] != "the owner" {
			t.Errorf("%s: actor chain %v must end in the owner", name, l.Actors)
		}
		limitReader := firstString(l.SetBy, l.Owner)
		if _, ok := funcs[l.Owner]; !ok {
			t.Errorf("%s: owner function %q is not defined in package main", name, l.Owner)
		} else if refs, ok := funcs[limitReader]; !ok {
			t.Errorf("%s: limit setter %q is not defined in package main", name, limitReader)
		} else if timed && !readsLimit(funcs, refs, l.LimitName) {
			t.Errorf("%s: function %q does not read its limit constant %q (directly or through at most %d helpers or variables)", name, limitReader, l.LimitName, readsLimitDepth)
		}
		if l.Class == "" || l.Clock == "" || l.Then == "" {
			t.Errorf("%s: class, clock and outcome are required", name)
		}
		s := l.sentence(k)
		for _, want := range []string{l.Clock, l.Then, l.Actors[0]} {
			if !strings.Contains(s, want) {
				t.Errorf("%s: sentence %q lacks %q", name, s, want)
			}
		}
		if timed && !strings.Contains(s, l.Limit.String()) {
			t.Errorf("%s: sentence %q lacks its limit", name, s)
		}
		if strings.Count(s, ". ") != 0 && !strings.HasSuffix(s, ".") {
			t.Errorf("%s: sentence %q", name, s)
		}
	}
}

// The approved limits (brief table, Q4). A change here is a decision change.
func TestStateLimitsNumbers(t *testing.T) {
	for name, got := range map[string][2]time.Duration{
		"handoff":         {executionHandoffLimit, 15 * time.Minute},
		"dispatch wait":   {executionDispatchWaitLimit, 10 * time.Minute},
		"silent run":      {executionSilentLimit, time.Hour},
		"task idle":       {taskIdleLimit, 2 * time.Hour},
		"stall stage":     {workStallPassWindow, 25 * time.Minute},
		"recovery":        {recoveryWindow, 90 * time.Minute},
		"question":        {questionStallLimit, 30 * time.Minute},
		"delivery proof":  {deliveryProofStallLimit, 30 * time.Minute},
		"problem owner":   {problemOwnerLimit, 30 * time.Minute},
		"problem working": {problemStuckLimit, 48 * time.Hour},
		"problem watch":   {problemWatchTTL, 7 * 24 * time.Hour},
		"replan stop":     {reviewReplanStopGrace, 15 * time.Minute},
		"lost run":        {lostRunLimit, time.Hour},
	} {
		if got[0] != got[1] {
			t.Errorf("%s limit = %s, want %s", name, got[0], got[1])
		}
	}
}

// packageFuncs maps top-level declarations to the identifiers they read.
// Exclude stateLimits so its inventory cannot prove that an owner uses a limit.
func packageFuncs(t *testing.T) map[string]map[string]bool {
	t.Helper()
	out, err := parsedPackageFuncs()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// parsedPackageFuncs parses the package once per test binary; the guards share the result.
var parsedPackageFuncs = sync.OnceValues(func() (map[string]map[string]bool, error) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]bool{}
	idents := func(n ast.Node) map[string]bool {
		seen := map[string]bool{}
		ast.Inspect(n, func(x ast.Node) bool {
			if id, ok := x.(*ast.Ident); ok {
				seen[id.Name] = true
			}
			return true
		})
		return seen
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		n := entry.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Body != nil {
					out[d.Name.Name] = idents(d.Body)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if v, ok := spec.(*ast.ValueSpec); ok {
						for _, name := range v.Names {
							if name.Name == "stateLimits" {
								continue
							}
							out[name.Name] = map[string]bool{}
							for _, value := range v.Values {
								maps.Copy(out[name.Name], idents(value))
							}
						}
					}
				}
			}
		}
	}
	return out, nil
})

// readsLimitDepth: how many helper or variable hops the guard follows from
// the owner function to its limit constant.
const readsLimitDepth = 3

// readsLimit: refs name the constant, or reach it through at most
// readsLimitDepth package functions or variables.
func readsLimit(decls map[string]map[string]bool, refs map[string]bool, limit string) bool {
	if limit == "" {
		return false
	}
	seen := map[string]bool{}
	frontier := refs
	for range readsLimitDepth + 1 {
		if frontier[limit] {
			return true
		}
		next := map[string]bool{}
		for ref := range frontier {
			if seen[ref] {
				continue
			}
			seen[ref] = true
			maps.Copy(next, decls[ref])
		}
		frontier = next
	}
	return false
}

func mapKeys(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// The constant-reference check fails for a function that never reads the constant.
func TestStateLimitsGuardCatchesWrongConstant(t *testing.T) {
	funcs := packageFuncs(t)
	if !readsLimit(funcs, funcs["assignDueProblemOwners"], "problemOwnerLimit") {
		t.Fatal("guard misses a direct read")
	}
	if readsLimit(funcs, funcs["assignDueProblemOwners"], "problemWatchTTL") {
		t.Fatal("guard accepts a constant the owner never reads")
	}
	if readsLimit(funcs, map[string]bool{"stateLimits": true}, "problemWatchTTL") {
		t.Fatal("guard accepts a reference through the registry")
	}
}
