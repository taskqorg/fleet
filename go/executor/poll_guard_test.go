package main

import (
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/callgraph/static"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// pollForbidden: calls that touch the file system or start a process. A denied or hung one (a macOS privacy prompt, a
// hung mount) would hold the host report, so none may run on the poll or the heartbeat (fleet-system-management.md#hosts).
var pollForbidden = map[string]bool{
	"os.Stat": true, "os.Lstat": true, "os.ReadFile": true, "os.ReadDir": true, "os.Open": true, "os.OpenFile": true,
	"path/filepath.EvalSymlinks": true, "path/filepath.Walk": true, "path/filepath.WalkDir": true,
	"os/exec.LookPath": true, "os/exec.Command": true, "os/exec.CommandContext": true,
}

// TestPollPathReachesNoFileAccess walks the static call graph (golang.org/x/tools/go/callgraph/static over SSA) from
// the poll and heartbeat entry functions and fails on any path to a forbidden call. Work handed to another goroutine
// (a go statement, or a function value such as errtrack.Go's or a bounded probe's) is off the poll and not followed;
// interface method calls are not followed either (static analysis).
func TestPollPathReachesNoFileAccess(t *testing.T) {
	if testing.Short() {
		t.Skip("loads and builds SSA for the executor package")
	}
	cfg := &packages.Config{Mode: packages.LoadAllSyntax, Tests: false}
	pkgs, err := packages.Load(cfg, "fleet/executor")
	if err != nil || packages.PrintErrors(pkgs) > 0 {
		t.Fatalf("load: %v", err)
	}
	prog, ssaPkgs := ssautil.AllPackages(pkgs, ssa.InstantiateGenerics)
	prog.Build()
	var exec *ssa.Package
	for _, p := range ssaPkgs {
		if p != nil && p.Pkg.Path() == "fleet/executor" {
			exec = p
		}
	}
	if exec == nil {
		t.Fatal("fleet/executor not loaded")
	}
	method := func(name string) *ssa.Function {
		typ := exec.Members["executor"].(*ssa.Type).Type()
		for _, ptr := range []bool{true, false} {
			var sel = prog.MethodSets.MethodSet(typ)
			if ptr {
				sel = prog.MethodSets.MethodSet(types.NewPointer(typ))
			}
			if m := sel.Lookup(exec.Pkg, name); m != nil {
				return prog.MethodValue(m)
			}
		}
		t.Fatalf("no method %s", name)
		return nil
	}
	roots := []*ssa.Function{method("pollWaitSignal"), method("sendCommandPoll"), method("sendHeartbeatPoll")}
	hb := method("heartbeat")
	roots = append(roots, hb.AnonFuncs...) // the heartbeat loop body
	cg := static.CallGraph(prog)
	cg.DeleteSyntheticNodes()
	type step struct {
		fn   *ssa.Function
		path []string
	}
	seen := map[*ssa.Function]bool{}
	var queue []step
	for _, r := range roots {
		queue = append(queue, step{r, []string{r.String()}})
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur.fn] {
			continue
		}
		seen[cur.fn] = true
		node := cg.Nodes[cur.fn]
		if node == nil {
			continue
		}
		for _, edge := range node.Out {
			if _, isGo := edge.Site.(*ssa.Go); isGo {
				continue // runs on its own goroutine
			}
			callee := edge.Callee.Func
			name := calleeName(callee)
			where := ""
			if pos := edge.Pos(); pos != token.NoPos {
				where = " at " + prog.Fset.Position(pos).String()
			}
			path := append(append([]string{}, cur.path...), name+where)
			if pollForbidden[name] {
				t.Errorf("the poll reaches %s:\n  %s", name, strings.Join(path, "\n  -> "))
				continue
			}
			queue = append(queue, step{callee, path})
		}
	}
}

func calleeName(f *ssa.Function) string {
	if f.Pkg != nil && f.Signature.Recv() == nil && f.Parent() == nil {
		return f.Pkg.Pkg.Path() + "." + f.Name()
	}
	return f.String()
}
