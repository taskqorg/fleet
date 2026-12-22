package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// The recent usage query must not spool the wide pinned execution rows before aggregating under app RLS.
func TestLibraryUsagePlan(t *testing.T) {
	e := openTestCoordinator(t, false)
	var got contract.DbExplainReply
	e.opInto(t, "db_explain", map[string]any{"view": "library_view"}, e.ownerHeaders(), &got)
	for _, s := range got.Statements {
		if !strings.Contains(s.Sql, "jsonb_array_elements(e.definitions)") {
			continue
		}
		if s.Plan == "" || s.Error != nil || strings.Contains(s.Plan, "CTE Scan") {
			t.Fatalf("expected recent usage to stream pin rows under RLS: %+v", s)
		}
		return
	}
	t.Fatal("library_view did not explain its recent usage query")
}
