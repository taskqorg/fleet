package errtrack

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// goroutineOwners: the coordinator files that own background work (DESIGN_RULES.md S6): the periodic passes and the
// work kit, the wake dispatcher, the change stream and the signal handler of main.go.
var goroutineOwners = []string{"coordinator/background.go", "coordinator/main.go", "coordinator/stream.go", "coordinator/wake_outbox.go", "coordinator/work_kit.go"}

// TestGoroutineRule: the one goroutine rule of the four programs (docs/designs/fleet-standard.md S10, DESIGN_RULES.md
// S6). Work started outside the owned loops is lost on shutdown and its crash is not reported. In the executor, the
// gateway and the updater a go statement goes through errtrack.Go; in the coordinator background work runs in the
// owned loops, so a go statement, or time.NewTicker, time.Tick, time.Sleep or time.AfterFunc, appears only in their
// files.
func TestGoroutineRule(t *testing.T) {
	fset := token.NewFileSet()
	for _, program := range []string{"coordinator", "executor", "gateway", "update"} {
		files, err := filepath.Glob(filepath.Join("..", program, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: no Go files (%v)", program, err)
		}
		for _, file := range files {
			name := program + "/" + filepath.Base(file)
			if strings.HasSuffix(file, "_test.go") || program == "coordinator" && contains(goroutineOwners, name) {
				continue
			}
			f, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			if ast.IsGenerated(f) {
				continue
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.GoStmt:
					t.Errorf("%s: a go statement; use errtrack.Go, or in the coordinator the owned loops (goroutine rule)", fset.Position(x.Pos()))
				case *ast.CallExpr:
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok && program == "coordinator" {
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "time" && contains([]string{"NewTicker", "Tick", "Sleep", "AfterFunc"}, sel.Sel.Name) {
							t.Errorf("%s: time.%s schedules work outside the owned loops (goroutine rule, DESIGN_RULES.md S6)", fset.Position(x.Pos()), sel.Sel.Name)
						}
					}
				}
				return true
			})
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
