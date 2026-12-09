package main

import (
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
	for _, def := range refusalRegistryList {
		if def.Code == "" {
			t.Fatal("empty RefusalCode in registry")
		}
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

	// Defect-class cause (only_person) opens critical Problem after 5m.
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

	// Subsequent observations do not reopen or duplicate.
	if got := p.Observe(t0.Add(6*time.Minute), "host:windows", RefusalHostConnection, "windows has no git connection gradus-gitlab", "fleet"); got != nil {
		t.Fatalf("duplicate Problem opened: %+v", got)
	}

	// Stopping demand (no further Observe calls) does NOT close the Problem.
	// Only ClearResource (start succeeded or readiness check passed) closes it.
	closed := p.ClearResource("host:other")
	if len(closed) != 0 {
		t.Fatalf("unrelated ClearResource closed %v", closed)
	}
	closed = p.ClearResource("host:windows")
	if len(closed) != 1 || closed[0] != prob.Cause {
		t.Fatalf("expected [%s] to close, got %v", prob.Cause, closed)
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
