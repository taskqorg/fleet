package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// E-HTTP (docs/designs/fleet-standard.md S10): HTTP clients come from httpclient.go, whose clients do not follow a
// redirect, so the host token and the Access headers never reach another server. An http.Client or a package-level
// http helper anywhere else in non-test executor code fails.
func TestDesignRules(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "httpclient.go" {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if ast.IsGenerated(f) {
			continue
		}
		for _, pos := range executorHTTPHits(f) {
			t.Errorf("%s: an HTTP client outside httpclient.go (E-HTTP, docs/designs/fleet-standard.md S10)", fset.Position(pos))
		}
	}
}

func executorHTTPHits(f *ast.File) []token.Pos {
	names, dot := map[string]bool{}, false
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != "net/http" {
			continue
		}
		switch {
		case imp.Name == nil:
			names[path.Base("net/http")] = true
		case imp.Name.Name == ".":
			dot = true
		case imp.Name.Name != "_":
			names[imp.Name.Name] = true
		}
	}
	is := func(expr ast.Expr, syms ...string) bool {
		switch e := expr.(type) {
		case *ast.SelectorExpr:
			id, ok := e.X.(*ast.Ident)
			return ok && names[id.Name] && slices.Contains(syms, e.Sel.Name)
		case *ast.Ident:
			return dot && slices.Contains(syms, e.Name)
		}
		return false
	}
	var hits []token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			if is(node.Type, "Client") {
				hits = append(hits, node.Pos())
			}
		case *ast.SelectorExpr:
			if is(node, "DefaultClient", "Get", "Post", "PostForm", "Head") {
				hits = append(hits, node.Pos())
			}
		}
		return true
	})
	return hits
}
