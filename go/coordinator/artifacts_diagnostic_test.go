package main

import (
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Risk: the executor's MCP lifecycle receipts become results of every turn (HAL0 2026-11-25: 726 of 1212 results a day).
func TestDiagnosticFile(t *testing.T) {
	for name, want := range map[string]bool{
		"mcp-lifecycle-5eb2ce29-16e7c862.jsonl": true,
		"x.mcp/mcp-lifecycle-5eb2ce29.jsonl":    true,
		"output/mcp-lifecycle.md":               false,
		"report-mcp-lifecycle-5eb2.jsonl":       false,
		"blue-square.png":                       false,
	} {
		if diagnosticFile(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}

// Risk: a receipt saved before diagnostic roles can consume a page slot, inflate counts and appear in a transcript.
func TestLegacyLifecycleReceiptsStayOutOfResultLists(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,execution_id,scope,name,media_type,content_hash,size,state,role) VALUES
		('report-one','hello-world','receipt-run','prod','report.json','application/json','one',1,'stored','original'),
		('report-two','hello-world','receipt-run','prod','other.json','application/json','two',1,'stored','original'),
		('legacy-receipt','hello-world','receipt-run','prod','old/mcp-lifecycle-abc.jsonl','application/x-ndjson','three',1,'stored','original'),
		('diagnostic-receipt','hello-world','receipt-run','prod','receipt.jsonl','application/x-ndjson','four',1,'stored','diagnostic')`)
	var list contract.ArtifactListReply
	e.opInto(t, "artifact_list", doc{"projectId": "hello-world", "executionId": "receipt-run", "limit": 1}, e.ownerHeaders(), &list)
	if len(list.Artifacts) != 1 || list.Artifacts[0].Id != "report-two" || list.Counts["stored"] != 2 || list.NextBefore == nil {
		t.Fatalf("first page = %+v", list)
	}
	before := *list.NextBefore
	list = contract.ArtifactListReply{}
	e.opInto(t, "artifact_list", doc{"executionId": "receipt-run", "limit": 1, "before": before}, e.ownerHeaders(), &list)
	if len(list.Artifacts) != 1 || list.Artifacts[0].Id != "report-one" || list.Counts["stored"] != 2 || list.NextBefore != nil {
		t.Fatalf("second page = %+v", list)
	}
	rows, err := db.New(e.ownerStore.pool).ThreadStoredArtifacts(e.ctx, ptr("receipt-run"))
	if err != nil || len(rows) != 2 || rows[0].ID != "report-one" || rows[1].ID != "report-two" {
		t.Fatalf("thread artifacts = %+v, %v", rows, err)
	}
	var receipt contract.ArtifactView
	e.opInto(t, "artifact_get", doc{"artifactId": "legacy-receipt"}, e.ownerHeaders(), &receipt)
	if receipt.Id != "legacy-receipt" {
		t.Fatalf("direct result = %+v", receipt)
	}
}
