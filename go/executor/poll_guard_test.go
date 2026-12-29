package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/ssa"
)

// pollForbidden: calls that touch the file system or start a process. A denied or hung one (a macOS privacy prompt, a
// hung mount) would hold the host report, so none may run on the poll or the heartbeat (fleet-system-management.md#hosts).
// Every function and method of the packages in pollForbiddenPackages counts, and these functions of other packages.
var pollForbidden = map[string]bool{
	"path/filepath.EvalSymlinks": true, "path/filepath.Walk": true, "path/filepath.WalkDir": true, "path/filepath.Glob": true,
	"path/filepath.Abs": true, "time.LoadLocation": true, "net.LookupHost": true, "net.LookupIP": true, "net.LookupAddr": true,
	"(*net.Resolver).LookupHost": true, "(*net.Resolver).LookupIPAddr": true, "(*net.Resolver).LookupIP": true,
}

var pollForbiddenPackages = map[string]bool{"os": true, "os/exec": true, "os/user": true, "io/ioutil": true, "io/fs": true, "syscall": true}

// pollAllowed: functions of those packages that touch no file: signalling a process the executor already holds, and
// reading an error value that a failed call left (obs, systemText).
var pollAllowed = map[string]bool{"(*os.Process).Signal": true, "(*os.Process).Kill": true, "syscall.Kill": true,
	"(*os.ProcessState).ExitCode": true, "(*os.ProcessState).String": true, "(syscall.Errno).Error": true}

// pollReachesNoFileAccess walks the static calls (SSA, golang.org/x/tools/go/ssa) from
// the poll and heartbeat entry functions and fails on any path to a forbidden call. Work handed to another goroutine
// (a go statement, or a function value such as errtrack.Go's or a bounded probe's) is off the poll and not followed;
// interface method calls are not followed either (static analysis). Only Fleet's own packages are built from source:
// a call into the standard library or a dependency is judged where it leaves Fleet's code, which is why whole packages
// (os, os/exec, io/fs, syscall) and the library calls known to read files (DNS lookups read /etc/hosts, time zones
// read zoneinfo) are forbidden rather than the few file calls inside them. File access hidden deeper in another
// library is not seen. Building the standard library and the
// generated SQLite translation from source cost this rule ten seconds of every run.
func pollReachesNoFileAccess(t *testing.T) {
	prog, pkg := loadFleetSSA(t, "fleet/executor")
	method := func(name string) *ssa.Function {
		typ := pkg.Members["executor"].(*ssa.Type).Type()
		for _, ptr := range []bool{true, false} {
			var sel = prog.MethodSets.MethodSet(typ)
			if ptr {
				sel = prog.MethodSets.MethodSet(types.NewPointer(typ))
			}
			if m := sel.Lookup(pkg.Pkg, name); m != nil {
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

type listedPackage struct {
	ImportPath, Dir, Export string
	GoFiles, Imports        []string
}

// goList runs go list -json with the given flags and answers the packages by import path.
func goList(t *testing.T, args ...string) map[string]*listedPackage {
	t.Helper()
	out, err := exec.Command("go", append([]string{"list", "-json=ImportPath,Dir,Export,GoFiles,Imports"}, args...)...).Output()
	if err != nil {
		t.Fatalf("go list %v: %v", args, err)
	}
	pkgs := map[string]*listedPackage{}
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var p listedPackage
		if err := dec.Decode(&p); err != nil {
			t.Fatal(err)
		}
		pkgs[p.ImportPath] = &p
	}
	return pkgs
}

// loadFleetSSA type-checks Fleet's packages that root depends on from source and builds their SSA; every other
// package comes from the export data the test build already compiled. go/packages would also compile root itself
// for its export data (seconds on every change to it), which nothing here reads.
func loadFleetSSA(t *testing.T, root string) (*ssa.Program, *ssa.Package) {
	t.Helper()
	fleet := map[string]*listedPackage{}
	others := map[string]bool{}
	for path, p := range goList(t, "-deps", root) {
		if strings.HasPrefix(path, "fleet/") {
			fleet[path] = p
		}
	}
	for _, p := range fleet {
		for _, imp := range p.Imports {
			if fleet[imp] == nil && imp != "unsafe" && imp != "C" {
				others[imp] = true
			}
		}
	}
	exports := goList(t, append([]string{"-export", "-deps"}, slices.Sorted(maps.Keys(others))...)...)
	fset := token.NewFileSet()
	gc := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		if p := exports[path]; p != nil && p.Export != "" {
			return os.Open(p.Export)
		}
		return nil, fmt.Errorf("no export data for %s", path)
	})
	type checked struct {
		pkg   *types.Package
		files []*ast.File
		info  *types.Info
	}
	done := map[string]*checked{}
	var check func(path string) (*types.Package, error)
	imp := importerFunc(func(path string) (*types.Package, error) {
		if fleet[path] != nil {
			return check(path)
		}
		return gc.Import(path)
	})
	check = func(path string) (*types.Package, error) {
		if c := done[path]; c != nil {
			return c.pkg, nil
		}
		lp := fleet[path]
		var files []*ast.File
		for _, name := range lp.GoFiles {
			f, err := parser.ParseFile(fset, filepath.Join(lp.Dir, name), nil, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			files = append(files, f)
		}
		info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
			Uses: map[*ast.Ident]types.Object{}, Implicits: map[ast.Node]types.Object{}, Instances: map[*ast.Ident]types.Instance{},
			Selections: map[*ast.SelectorExpr]*types.Selection{}, Scopes: map[ast.Node]*types.Scope{}, FileVersions: map[*ast.File]string{}}
		pkg, err := (&types.Config{Importer: imp}).Check(path, fset, files, info)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		done[path] = &checked{pkg, files, info}
		return pkg, nil
	}
	if _, err := check(root); err != nil {
		t.Fatal(err)
	}
	prog := ssa.NewProgram(fset, ssa.InstantiateGenerics)
	created := map[*types.Package]bool{}
	var create func(p *types.Package)
	create = func(p *types.Package) {
		if created[p] {
			return
		}
		created[p] = true
		for _, dep := range p.Imports() {
			create(dep)
		}
		if c := done[p.Path()]; c != nil && c.pkg == p {
			prog.CreatePackage(p, c.files, c.info, true)
		} else {
			prog.CreatePackage(p, nil, nil, true)
		}
	}
	create(done[root].pkg)
	prog.Build()
	return prog, prog.Package(done[root].pkg)
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }
