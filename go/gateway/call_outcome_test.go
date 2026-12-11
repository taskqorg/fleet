package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: a gateway refusal must have a deliberate class before Access consumes it.
func TestGatewayRefusalClasses(t *testing.T) {
	src, err := filepath.Glob("*.go")
	if err != nil || len(src) == 0 {
		t.Fatalf("gateway source: %v (%d files)", err, len(src))
	}
	fset := gotoken.NewFileSet()
	check := func(expr ast.Expr) {
		if call, ok := expr.(*ast.CallExpr); ok && astName(call.Fun) == "Sprintf" && len(call.Args) != 0 {
			// The status-derived provider and key families are exercised across the HTTP status space.
			expr = call.Args[0]
		}
		if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == gotoken.STRING {
			code, _ := strconv.Unquote(lit.Value)
			code = strings.ReplaceAll(code, "%d", "503")
			if code != "" && contract.CallErrorClass(code) == contract.CallUnknown {
				t.Errorf("%s: gateway refusal %q has no call outcome class", fset.Position(lit.Pos()), code)
			}
		}
	}
	for _, path := range src {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.FuncDecl:
				if n.Name.Name == "accessQueryError" || n.Name.Name == "accessFileError" {
					ast.Inspect(n.Body, func(child ast.Node) bool {
						if ret, ok := child.(*ast.ReturnStmt); ok {
							check(ret.Results[0])
						}
						return true
					})
				}
			case *ast.CallExpr:
				name := astName(n.Fun)
				switch {
				case name == "refusal", name == "fail" && path == "proxy.go":
					check(n.Args[2])
				case name == "failed" && path == "access.go":
					check(n.Args[0])
				case name == "fail" && path == "sftp.go", name == "refuse" && path == "upload_resume.go":
					check(n.Args[1])
				case name == "Set" && len(n.Args) == 2:
					if lit, ok := n.Args[0].(*ast.BasicLit); ok && strings.EqualFold(lit.Value, `"X-Fleet-Error"`) {
						check(n.Args[1])
					}
				}
			case *ast.KeyValueExpr:
				if astName(n.Key) == "err" {
					check(n.Value)
				}
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					if i < len(n.Rhs) && (astName(lhs) == "code" || astName(lhs) == "err") {
						check(n.Rhs[i])
					}
				}
			}
			return true
		})
	}
}

func astName(expr ast.Expr) string {
	switch n := expr.(type) {
	case *ast.Ident:
		return n.Name
	case *ast.SelectorExpr:
		return n.Sel.Name
	default:
		return ""
	}
}

func TestCallErrorHTTPStatusClasses(t *testing.T) {
	for status := 100; status <= 599; status++ {
		provider := contract.CallErrorClass(fmt.Sprintf("provider-%d", status))
		http := contract.CallErrorClass(fmt.Sprintf("http-%d", status))
		want := contract.CallNotEvidence
		switch {
		case status == 401 || status == 403 || status == 432 || status == 433:
			want = contract.CallKey
		case status == 429 || status >= 500:
			want = contract.CallService
		case status >= 400:
			want = contract.CallCaller
		}
		if provider != want || http != want {
			t.Errorf("HTTP %d: provider=%s http=%s, want %s", status, provider, http, want)
		}
	}
}
