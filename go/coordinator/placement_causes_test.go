package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestRefusalRegistryValidity(t *testing.T) {
	if len(refusalRegistryList) == 0 {
		t.Fatal("refusalRegistryList is empty")
	}
	seen := make(map[RefusalCode]bool, len(refusalRegistryList))
	for _, def := range refusalRegistryList {
		if def.Code == "" {
			t.Fatal("empty RefusalCode in registry")
		}
		if seen[def.Code] {
			t.Fatalf("duplicate RefusalCode %q in refusalRegistryList", def.Code)
		}
		seen[def.Code] = true
		switch def.Class {
		case ClassPassing, ClassIntendedSetting:
			if def.Fixer != FixerNone {
				t.Fatalf("%s (%s) should not have fixer %q", def.Code, def.Class, def.Fixer)
			}
		case ClassDefect:
			if def.Fixer == FixerNone {
				t.Fatalf("defect %s missing Fixer", def.Code)
			}
			if strings.TrimSpace(def.Action) == "" {
				t.Fatalf("defect %s missing Action", def.Code)
			}
		default:
			t.Fatalf("unknown class %q for %s", def.Class, def.Code)
		}
	}

	// Verify every Refusal* constant in placement_causes.go is registered.
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "placement_causes.go", nil, 0)
	if err != nil {
		t.Fatalf("parse placement_causes.go: %v", err)
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if !strings.HasPrefix(name.Name, "Refusal") || i >= len(vs.Values) {
					continue
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					continue
				}
				val := RefusalCode(strings.Trim(lit.Value, `"`))
				if !seen[val] {
					t.Fatalf("constant %s (%q) is not in refusalRegistryList", name.Name, val)
				}
			}
		}
	}
}

func TestPlacementDefectProducerNoFlappingAndCriticality(t *testing.T) {
	p := NewPlacementDefectProducer(5 * time.Minute)
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	// Passing and intended-setting causes never raise anything.
	if got := p.Observe(t0, "host:windows", RefusalHostOffline, "windows is offline", "fleet"); got != nil {
		t.Fatalf("passing cause raised Problem: %+v", got)
	}
	if got := p.Observe(t0.Add(10*time.Minute), "host:windows", RefusalHostOffline, "windows is offline", "fleet"); got != nil {
		t.Fatalf("passing cause raised Problem after window: %+v", got)
	}
	if got := p.Observe(t0, "host:windows", RefusalPlacementOnlyHost, "Project placement excludes windows", "fleet"); got != nil {
		t.Fatalf("intended setting raised Problem: %+v", got)
	}

	// Antigravity sandbox write is owned by the executor probe (PR #1818), excluded here.
	if got := p.Observe(t0, "host:mac", RefusalHostAntigravitySandboxWrite, "mac antigravity sandbox lacks write", "fleet"); got != nil {
		t.Fatalf("antigravity sandbox write should be excluded, got %+v", got)
	}
	if got := p.Observe(t0.Add(6*time.Minute), "host:mac", RefusalHostAntigravitySandboxWrite, "mac antigravity sandbox lacks write", "fleet"); got != nil {
		t.Fatalf("antigravity sandbox write should be excluded after window, got %+v", got)
	}

	// Gap longer than window resets firstSeen (non-contiguous refusals do not open).
	if got := p.Observe(t0, "host:gap", RefusalHostTool, "coding tool unavailable: rg on gap", "fleet"); got != nil {
		t.Fatalf("unexpected open at t0: %+v", got)
	}
	if got := p.Observe(t0.Add(10*time.Minute), "host:gap", RefusalHostTool, "coding tool unavailable: rg on gap", "fleet"); got != nil {
		t.Fatalf("gap > window should have reset firstSeen, but opened: %+v", got)
	}

	// Defect-class cause (only_person) opens critical Problem after 5m contiguous persistence.
	if got := p.Observe(t0, "host:windows", RefusalHostConnection, "windows has no git connection gradus-gitlab", "fleet"); got != nil {
		t.Fatalf("defect opened before window: %+v", got)
	}
	if got := p.Observe(t0.Add(4*time.Minute), "host:windows", RefusalHostConnection, "windows has no git connection gradus-gitlab", "fleet"); got != nil {
		t.Fatalf("defect opened before 5m window: %+v", got)
	}
	prob := p.Observe(t0.Add(5*time.Minute), "host:windows", RefusalHostConnection, "windows has no git connection gradus-gitlab", "fleet")
	if prob == nil {
		t.Fatal("expected Problem to open at 5m")
	}
	if prob.Severity != contract.ProblemSeverityCritical {
		t.Fatalf("expected critical severity for only_person defect, got %q", prob.Severity)
	}
	if !strings.HasPrefix(prob.Cause, placementDefectNamespace) {
		t.Fatalf("expected namespace %q, got %q", placementDefectNamespace, prob.Cause)
	}
	if !strings.Contains(prob.Text, "Action:") {
		t.Fatalf("expected Action in Problem text, got %q", prob.Text)
	}

	// Before MarkOpened, a retry can still produce the Problem; after MarkOpened, it does not duplicate.
	p.MarkOpened(prob.Cause, prob.ProjectID)
	if got := p.Observe(t0.Add(6*time.Minute), "host:windows", RefusalHostConnection, "windows has no git connection gradus-gitlab", "fleet"); got != nil {
		t.Fatalf("duplicate Problem opened after MarkOpened: %+v", got)
	}

	// Stopping demand (no further Observe calls) does NOT close the Problem.
	closed := p.ClearResource("host:other", "")
	if len(closed) != 0 {
		t.Fatalf("unrelated ClearResource closed %v", closed)
	}
	closed = p.ClearResource("host:windows", "")
	if len(closed) != 1 || closed[0] != prob.Cause {
		t.Fatalf("expected [%s] to close, got %v", prob.Cause, closed)
	}

	// The forge readiness observation clears its own resource.
	if got := p.Observe(t0, "forge", RefusalForgePermissionDenied, "forge permission denied", "fleet"); got != nil {
		t.Fatalf("forge opened before window: %+v", got)
	}
	forgeProb := p.Observe(t0.Add(5*time.Minute), "forge", RefusalForgePermissionDenied, "forge permission denied", "fleet")
	if forgeProb == nil {
		t.Fatal("expected forge Problem to open at 5m")
	}
	p.MarkOpened(forgeProb.Cause, forgeProb.ProjectID)
	if closed := p.ClearResource("forge", ""); len(closed) != 1 || closed[0] != forgeProb.Cause {
		t.Fatalf("expected forge Problem [%s] to close, got %v", forgeProb.Cause, closed)
	}
}

func TestPlacementConnectionRefusalClasses(t *testing.T) {
	for code, want := range map[string]RefusalClass{
		"bad-query":        ClassIntendedSetting,
		"provider-timeout": ClassPassing,
		"http-503":         ClassPassing,
		"intake-paused":    ClassPassing,
		"provider-403":     ClassDefect,
	} {
		got, resource := ClassifyCauseString("connection:invented-db:" + code)
		def, ok := LookupRefusalCause(got)
		if !ok || def.Class != want || resource != "connection:invented-db" {
			t.Errorf("%s: code=%s class=%s resource=%s", code, got, def.Class, resource)
		}
	}
}

func TestClassifyCauseString(t *testing.T) {
	if code, _ := ClassifyCauseString("placement:review:binding"); code != RefusalPlacementReviewBinding {
		t.Fatalf("expected RefusalPlacementReviewBinding, got %q", code)
	}
	if def, ok := LookupRefusalCause(RefusalPlacementReviewBinding); !ok || def.Class != ClassDefect {
		t.Fatalf("expected placement:review:binding to be ClassDefect, got %+v", def)
	}
	if code, _ := ClassifyCauseString("placement:unknown:extra:parts"); code != "" {
		t.Fatalf("unknown placement cause should not default to intended, got %q", code)
	}
}

func TestDocsCauseTableIncludesPlacementDefect(t *testing.T) {
	docPath := filepath.Join("..", "..", "docs", "designs", "fleet-system-management.md")
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	if !strings.Contains(string(data), "placement-defect:<resource>:<code>") {
		t.Fatalf("%s missing placement-defect:<resource>:<code> row in cause table", docPath)
	}
}
