package errtrack

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// goroutineOwners: the coordinator files that own background work (DESIGN_RULES.md S6): the periodic passes and the
// work kit, the wake dispatcher, the change stream and the signal handler of main.go.
var goroutineOwners = []string{"coordinator/background.go", "coordinator/main.go", "coordinator/stream.go", "coordinator/wake_outbox.go", "coordinator/work_kit.go"}

// doorPackages hold the doors themselves: the recorder of spans, errtrack.Go and the supervisor of child programs.
var doorPackages = []string{"obs", "errtrack", "executor/supervise"}

// TestGoroutineRule: the one goroutine rule of the programs (docs/designs/fleet-standard.md S10, DESIGN_RULES.md S6)
// and the door rule of telemetry. Work started outside the owned loops is lost on shutdown and its crash is not
// reported, so a go statement goes through errtrack.Go; in the coordinator background work runs in the owned loops, so a
// go statement, or time.NewTicker, time.Tick, time.Sleep or time.AfterFunc, appears only in their files. A child
// program starts through obs.Command and an HTTP client is wrapped by obs.Client, so both are recorded; every program
// enters through obs.Main. There is no list of exceptions: none was left when the door rule came.
func TestGoroutineRule(t *testing.T) {
	fset := token.NewFileSet()
	programs := 0
	entered, sinks := map[string]bool{}, map[string]bool{} // by program folder
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := filepath.ToSlash(strings.TrimPrefix(path, ".."+string(filepath.Separator)))
		if d.IsDir() {
			if name == "gen" || d.Name() == "testdata" || contains(doorPackages, name) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil || ast.IsGenerated(f) {
			return err
		}
		refuse := func(pos token.Pos, use, fix string) {
			t.Errorf("%s: %s; %s", fset.Position(pos), use, fix)
		}
		imports := map[string]string{}
		for _, spec := range f.Imports {
			p := strings.Trim(spec.Path.Value, `"`)
			local := p[strings.LastIndex(p, "/")+1:]
			if spec.Name != nil {
				local = spec.Name.Name
			}
			imports[local] = p
		}
		// selected answers "import/path.Name" for a selector of an imported package.
		selected := func(e ast.Expr) string {
			if sel, ok := e.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && imports[id.Name] != "" {
					return imports[id.Name] + "." + sel.Sel.Name
				}
			}
			return ""
		}
		coordinator := strings.HasPrefix(name, "coordinator/")
		owner := contains(goroutineOwners, name)
		wrapped := map[ast.Node]bool{} // client literals that are obs.Client's argument
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if f.Name.Name == "main" && x.Recv == nil && x.Name.Name == "main" {
					programs++
					ast.Inspect(x, func(n ast.Node) bool {
						if call, ok := n.(*ast.CallExpr); ok && selected(call.Fun) == "fleet/obs.Main" {
							entered[filepath.Dir(path)] = true
						}
						return true
					})
					if !entered[filepath.Dir(path)] {
						t.Errorf("%s: a program without obs.Main records nothing", fset.Position(x.Pos()))
					}
				}
			case *ast.GoStmt:
				if !owner {
					refuse(x.Pos(), "a go statement", "use errtrack.Go, or in the coordinator the owned loops (goroutine rule)")
				}
			case *ast.CallExpr:
				switch called := selected(x.Fun); {
				case called == "fleet/obs.Client":
					for _, arg := range x.Args {
						if u, ok := arg.(*ast.UnaryExpr); ok {
							arg = u.X
						}
						wrapped[arg] = true
					}
				case coordinator && !owner && contains([]string{"time.NewTicker", "time.Tick", "time.Sleep", "time.AfterFunc"}, called):
					t.Errorf("%s: %s schedules work outside the owned loops (goroutine rule, DESIGN_RULES.md S6)", fset.Position(x.Pos()), called)
				}
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "new" && len(x.Args) == 1 && selected(x.Args[0]) == "net/http.Client" {
					refuse(x.Pos(), "an HTTP client outside its door", "wrap it with obs.Client")
				}
			case *ast.CompositeLit:
				if selected(x.Type) == "net/http.Client" && !wrapped[x] {
					refuse(x.Pos(), "an HTTP client outside its door", "wrap it with obs.Client")
				}
			case *ast.SelectorExpr:
				if selected(x) == "fleet/obs.SetSink" {
					sinks[filepath.Dir(path)] = true
				}
				switch selected(x) {
				case "os/exec.Command", "os/exec.CommandContext":
					refuse(x.Pos(), "a child program outside its door", "use obs.Command or obs.CommandContext")
				case "net/http.DefaultClient", "net/http.Get", "net/http.Head", "net/http.Post", "net/http.PostForm":
					refuse(x.Pos(), "an HTTP client outside its door", "use a client wrapped with obs.Client")
				}
			}
			return true
		})
		return nil
	})
	if err != nil || programs == 0 {
		t.Fatalf("no programs read (%v)", err)
	}
	for dir := range entered {
		if !sinks[dir] {
			t.Errorf("%s: the program sets no destination for its spans (obs.SetSink)", dir)
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
