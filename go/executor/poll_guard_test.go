package main

import (
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// pollForbidden: calls that touch the file system or start a process. A denied or hung one (a macOS privacy prompt, a
// hung mount) would hold the host report, so none may run on the poll or the heartbeat (fleet-system-management.md#hosts).
// Every function and method of the packages in pollForbiddenPackages counts, and these functions of other packages.
var pollForbidden = map[string]bool{
	"path/filepath.EvalSymlinks": true, "path/filepath.Walk": true, "path/filepath.WalkDir": true, "path/filepath.Glob": true,
	"path/filepath.Abs": true,
}

var pollForbiddenPackages = map[string]bool{"os": true, "os/exec": true, "os/user": true, "io/ioutil": true}

// pollAllowed: functions of those packages that touch no file: signalling a process the executor already holds.
var pollAllowed = map[string]bool{"(*os.Process).Signal": true, "(*os.Process).Kill": true}

// TestPollPathReachesNoFileAccess walks the static call graph (golang.org/x/tools/go/callgraph/static over SSA) from
// the poll and heartbeat entry functions and fails on any path to a forbidden call. Work handed to another goroutine
// (a go statement, or a function value such as errtrack.Go's or a bounded probe's) is off the poll and not followed;
// interface method calls are not followed either (static analysis). Only Fleet's own packages are built from source:
// a call into the standard library or a dependency is judged where it leaves Fleet's code, which is why whole packages
// (os, os/exec) are forbidden rather than the few file calls inside them. Building the standard library and the
// generated SQLite translation from source cost this rule ten seconds of every run.
func TestPollPathReachesNoFileAccess(t *testing.T) {
	if testing.Short() {
		t.Skip("loads and builds SSA for the executor package")
	}
	deps, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedImports | packages.NeedDeps}, "fleet/executor")
	if err != nil || packages.PrintErrors(deps) > 0 {
		t.Fatalf("list: %v", err)
	}
	var fleet []string
	packages.Visit(deps, nil, func(p *packages.Package) {
		if strings.HasPrefix(p.PkgPath, "fleet/") {
			fleet = append(fleet, p.PkgPath)
		}
	})
	pkgs, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax}, fleet...)
	if err != nil || packages.PrintErrors(pkgs) > 0 {
		t.Fatalf("load: %v", err)
	}
	prog, ssaPkgs := ssautil.Packages(pkgs, ssa.InstantiateGenerics)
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
		for _, block := range cur.fn.Blocks {
			for _, instr := range block.Instrs {
				site, ok := instr.(ssa.CallInstruction)
				if !ok {
					continue
				}
				if _, isGo := site.(*ssa.Go); isGo {
					continue // runs on its own goroutine
				}
				callee := site.Common().StaticCallee()
				if callee == nil {
					continue // an interface or function-value call: not followed (static analysis)
				}
				name := calleeName(callee)
				where := ""
				if pos := site.Pos(); pos != token.NoPos {
					where = " at " + prog.Fset.Position(pos).String()
				}
				path := append(append([]string{}, cur.path...), name+where)
				if pollForbidden[name] || forbiddenPackage(callee) && !pollAllowed[name] {
					t.Errorf("the poll reaches %s:\n  %s", name, strings.Join(path, "\n  -> "))
					continue
				}
				queue = append(queue, step{callee, path})
			}
		}
	}
}

// forbiddenPackage: whether f is a function or method of a package in pollForbiddenPackages. Such functions come from
// export data, without a body, so the walk ends at them either way.
func forbiddenPackage(f *ssa.Function) bool {
	if o := f.Object(); o != nil && o.Pkg() != nil {
		return pollForbiddenPackages[o.Pkg().Path()]
	}
	return f.Pkg != nil && pollForbiddenPackages[f.Pkg.Pkg.Path()]
}

func calleeName(f *ssa.Function) string {
	if f.Pkg != nil && f.Signature.Recv() == nil && f.Parent() == nil {
		return f.Pkg.Pkg.Path() + "." + f.Name()
	}
	return f.String()
}
