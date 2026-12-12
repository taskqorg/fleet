package delivery

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// branchFormulas are the names that build or read a managed branch outside this package.
var branchFormulas = []string{"publicationExecutionBranch", "WorkspaceSession", "SessionBranch", "appBranchExecution", "branchSession"}

// branchFormulaSites: every use of a branch formula, or of prefix + "/", outside go/delivery, keyed
// "<file> <function> <name>" with its count. Later slices of the delivery-flow brief (2026-12-12) remove
// entries until each formula has its one owner here; a new use fails, and so does a stale entry.
var branchFormulaSites = map[string]int{
	// The shared formulas the executor and the Fleet service still call (S4, S6).
	"contract/contract.go SessionBranch SessionBranch":       1,
	"contract/contract.go SessionBranch prefix+\"/\"":        1,
	"contract/contract.go WorkspaceSession WorkspaceSession": 1,
	// The Fleet service's prefix checks, parsers and unkeyed formulas (S2, S3, S6).
	"coordinator/delivery_links.go branchSession branchSession":             1,
	"coordinator/delivery_links.go branchTasks branchSession":               1,
	"coordinator/delivery_links.go linkDeliveryItems branchSession":         1,
	"coordinator/delivery_links.go selectTaskDeliveryStages branchSession":  3,
	"coordinator/delivery_recovery.go deliveryRecoveryBinding prefix+\"/\"": 1,
	"coordinator/forge_review.go verifyForgeReview prefix+\"/\"":            1,
	"coordinator/publishing.go publishingCloseOwner appBranchExecution":     1,
	"coordinator/publishing.go resolvePublishingTarget prefix+\"/\"":        2,
	"coordinator/publishing_app.go appBranchExecution appBranchExecution":   1,
	"coordinator/publishing_app.go appPublishingScope appBranchExecution":   1,
	"coordinator/publishing_app.go appPublishingScope prefix+\"/\"":         1,
	"coordinator/publishing_ci.go ciSource prefix+\"/\"":                    1,
	"coordinator/publishing_gc.go managed branchSession":                    1,
	"coordinator/sessions.go teardownCommandWith SessionBranch":             2,
	"coordinator/sessions.go teardownCommandWith WorkspaceSession":          2,
	"coordinator/tasks.go latestSequentialGitLabMerge branchSession":        1,
	// The executor and publisher name the worktree's own branch and check it (S4: resolved {number, branch, head}).
	"executor/ci_logs.go ciLogsCall SessionBranch":                  1,
	"executor/ci_rerun.go publishingCIProxy SessionBranch":          1,
	"executor/executor_events.go workspaceSession WorkspaceSession": 1,
	"executor/executor_launch.go start SessionBranch":               2,
	"executor/executor_launch.go start branchSession":               3,
	"executor/forge.go executePublishingAction SessionBranch":       1,
	"executor/forge.go executeRepublishDraft SessionBranch":         1,
	"executor/forge_app.go appPublishing SessionBranch":             1,
	"executor/session_teardown.go teardownSession SessionBranch":    1,
	"executor/worktree.go teardownWithOutcome SessionBranch":        4,
	"executor/worktree.go worktree SessionBranch":                   1,
	"projectpublisher/close.go ManagedCloseBranch prefix+\"/\"":     1,
}

func TestBranchFormulasStayInDelivery(t *testing.T) {
	found := map[string]int{}
	where := map[string]string{}
	positions := token.NewFileSet()
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel("..", path)
		if d.IsDir() {
			if rel != "." && (rel == "delivery" || strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "bin") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(positions, path, nil, 0)
		if err != nil {
			return err
		}
		if ast.IsGenerated(f) {
			return nil
		}
		rel = filepath.ToSlash(rel)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				name := ""
				switch x := n.(type) {
				case *ast.Ident:
					if slices.Contains(branchFormulas, x.Name) {
						name = x.Name
					}
				case *ast.BinaryExpr:
					if id, ok := ast.Unparen(x.X).(*ast.Ident); ok && id.Name == "prefix" && x.Op == token.ADD {
						if lit, ok := ast.Unparen(x.Y).(*ast.BasicLit); ok && lit.Value == `"/"` {
							name = `prefix+"/"`
						}
					}
				case *ast.SelectorExpr:
					if pkg, ok := x.X.(*ast.Ident); ok && pkg.Name == "delivery" && x.Sel.Name == "Own" && rel != "coordinator/delivery_resolve.go" {
						t.Errorf("%s: only resolveWorkspaceDelivery (coordinator/delivery_resolve.go) builds a delivery.Change", positions.Position(x.Pos()))
					}
				}
				if name != "" {
					key := fmt.Sprintf("%s %s %s", rel, fn.Name.Name, name)
					found[key]++
					where[key] = positions.Position(n.Pos()).String()
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if want, ok := branchFormulaSites[key]; !ok || want != found[key] {
			t.Errorf("%s: %q used %d times, inventory %d: resolve the change through resolveDelivery instead", where[key], key, found[key], want)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(branchFormulaSites)) {
		if _, ok := found[key]; !ok {
			t.Errorf("remove stale branchFormulaSites entry %q", key)
		}
	}
}
