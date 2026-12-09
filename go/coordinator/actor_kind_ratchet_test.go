package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const actorKindInventory = "../../docs/designs/actor-kind-inventory.md"

func TestActorKindRefusalRatchet(t *testing.T) {
	inventory, err := os.ReadFile(actorKindInventory)
	if err != nil {
		t.Fatal(err)
	}
	prefix, table, found := strings.Cut(string(inventory), "```tsv\n")
	table, _, closed := strings.Cut(table, "\n```")
	if !found || !closed {
		t.Fatalf("%s: expected a fenced TSV inventory", actorKindInventory)
	}

	type entry struct {
		ground string
		line   int
	}
	listed := make(map[string]entry)
	firstLine := strings.Count(prefix, "\n") + 2
	for index, row := range strings.Split(table, "\n") {
		if row == "" || strings.HasPrefix(row, "#") {
			continue
		}
		line := firstLine + index
		fields := strings.Split(row, "\t")
		if len(fields) != 5 || strings.TrimSpace(fields[3]) == "" || strings.TrimSpace(fields[4]) == "" {
			t.Fatalf("%s:%d: expected kind, key, ground, resource and reason", actorKindInventory, line)
		}
		kind, key, ground := fields[0], fields[1], fields[2]
		if (kind != "site" && kind != "operation") || key == "" ||
			!slices.Contains([]string{"1", "2", "3", "4", "legacy", "non-refusal"}, ground) ||
			(kind == "operation" && ground == "non-refusal") {
			t.Fatalf("%s:%d: invalid kind, key or ground", actorKindInventory, line)
		}
		key = kind + "\t" + key
		if _, exists := listed[key]; exists {
			t.Fatalf("%s:%d: duplicate entry %s", actorKindInventory, line, key)
		}
		listed[key] = entry{ground: ground, line: line}
	}
	refusals, operations := 0, 0
	check := func(kind, key, where string) {
		id := kind + "\t" + key
		e, ok := listed[id]
		if !ok {
			t.Errorf("%s: unlisted actor-kind inventory entry: %s (see %s)", where, id, actorKindInventory)
		}
		delete(listed, id)
		if kind == "operation" {
			operations++
		} else if ok && e.ground != "non-refusal" {
			refusals++
		}
	}
	scanActorKindSites(t, check)
	scanAgentNoOperations(t, check)
	for _, key := range slices.Sorted(maps.Keys(listed)) {
		e := listed[key]
		t.Errorf("%s:%d: remove stale entry %s", actorKindInventory, e.line, key)
	}
	t.Logf("%d inventoried refusal sites, %d operations declared agent: no", refusals, operations)
}

func scanActorKindSites(t *testing.T, check func(kind, key, where string)) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		positions := token.NewFileSet()
		f, err := parser.ParseFile(positions, path, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if ast.IsGenerated(f) {
			continue
		}
		seen := make(map[ast.Node]bool)
		repeats := make(map[string]int)
		ast.PreorderStack(f, nil, func(n ast.Node, stack []ast.Node) bool {
			if !isActorKindPredicate(n) {
				return true
			}
			site := n
			owner := "<package>"
			for _, parent := range slices.Backward(stack) {
				if fn, ok := parent.(*ast.FuncDecl); ok {
					owner = fn.Name.Name
				}
				if site == n {
					switch parent.(type) {
					case ast.Stmt, *ast.KeyValueExpr:
						site = parent
					}
				}
			}
			if seen[site] {
				return true
			}
			seen[site] = true
			var parts []ast.Node
			switch stmt := site.(type) {
			case *ast.IfStmt:
				parts = []ast.Node{stmt.Init, stmt.Cond}
			case *ast.CaseClause:
				for _, expr := range stmt.List {
					parts = append(parts, expr)
				}
			case *ast.SwitchStmt:
				parts = []ast.Node{stmt.Init, stmt.Tag}
			default:
				parts = []ast.Node{site}
			}
			var source []string
			for _, part := range parts {
				if part == nil {
					continue
				}
				var buf bytes.Buffer
				if err := printer.Fprint(&buf, token.NewFileSet(), part); err != nil {
					t.Fatal(err)
				}
				source = append(source, strings.Join(strings.Fields(buf.String()), " "))
			}
			key := path + " " + owner + " " + strings.Join(source, " / ")
			// Include the controlled code so an existing routing branch cannot become a
			// refusal without changing its inventory entry.
			switch site.(type) {
			case *ast.IfStmt, *ast.CaseClause, *ast.SwitchStmt:
				var buf bytes.Buffer
				if err := printer.Fprint(&buf, token.NewFileSet(), site); err != nil {
					t.Fatal(err)
				}
				digest := sha256.Sum256(buf.Bytes())
				key = fmt.Sprintf("%s [%x]", key, digest[:8])
			}
			repeats[key]++
			if repeats[key] > 1 {
				key = fmt.Sprintf("%s #%d", key, repeats[key])
			}
			check("site", key, positions.Position(n.Pos()).String())
			return true
		})
	}
}

func isActorKindPredicate(n ast.Node) bool {
	switch x := n.(type) {
	case *ast.CallExpr:
		switch designCalleeName(x.Fun) {
		case "machine", "humanFleetOwner", "personChoosesConversationAccount", "designVerifierCaller":
			return true
		}
		switch designCallExprName(x.Fun) {
		case "personEmail.MatchString", "serviceGrantName.MatchString":
			return true
		}
	case *ast.BinaryExpr:
		if x.Op != token.EQL && x.Op != token.NEQ {
			return false
		}
		left, right := ast.Unparen(x.X), ast.Unparen(x.Y)
		sel, ok := left.(*ast.SelectorExpr)
		if !ok {
			sel, ok = right.(*ast.SelectorExpr)
			right = left
		}
		if !ok {
			return false
		}
		switch sel.Sel.Name {
		case "caller", "MachineProjects":
			id, ok := right.(*ast.Ident)
			return ok && id.Name == "nil"
		case "agent", "AccessCommonName":
			lit, ok := right.(*ast.BasicLit)
			return ok && (lit.Value == `""` || lit.Value == "``")
		}
	}
	return false
}

func scanAgentNoOperations(t *testing.T, check func(kind, key, where string)) {
	t.Helper()
	files, err := filepath.Glob("../../contracts/ops*.schema.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("read operation schemas: %v (%d files)", err, len(files))
	}
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		type declaration struct{ Agent string }
		var schema struct {
			Operations map[string]declaration
			Planned    map[string]declaration
		}
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for _, group := range []map[string]declaration{schema.Operations, schema.Planned} {
			for _, name := range slices.Sorted(maps.Keys(group)) {
				op := group[name]
				if op.Agent == "no" {
					check("operation", name, path)
				}
			}
		}
	}
}
