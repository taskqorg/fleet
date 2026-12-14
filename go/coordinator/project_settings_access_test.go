package main

import (
	"encoding/json"
	"testing"
)

// Requirement: the project settings the approval card and project access read (data, risks, approvals) survive
// parsing; risk (2026-11-26, DAM pilot): projectSettings kept only its known keys, so settings.data never reached the
// access card (it said "internal data" for personal data) and settings.risks and settings.approvals never applied.
func TestProjectSettingsAccessKeys(t *testing.T) {
	in := map[string]any{"data": "personal", "risks": map[string]any{"read": "radical"}, "approvals": map[string]any{"live-deploy": []any{"a@b.c"}}}
	raw := func(v any) rawObject { var r rawObject; _ = json.Unmarshal(jsonBytes(v), &r); return r }
	out, unknown, err := projectSettings(raw(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 0 {
		t.Fatalf("unknown keys %v", unknown)
	}
	var got struct {
		Data      string              `json:"data"`
		Risks     map[string]string   `json:"risks"`
		Approvals map[string][]string `json:"approvals"`
	}
	if err := json.Unmarshal(jsonBytes(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Data != "personal" || got.Risks["read"] != "radical" || got.Approvals["live-deploy"][0] != "a@b.c" {
		t.Fatalf("parsed %+v", got)
	}
	def, _, err := projectSettings(raw(map[string]any{}))
	if err != nil || string(def["data"]) != `"internal"` {
		t.Fatalf("default data %s %v", def["data"], err)
	}
	for _, bad := range []map[string]any{{"data": "secret"}, {"risks": map[string]any{"read": "maybe"}}, {"approvals": map[string]any{"keys": "owner"}}} {
		if _, _, err := projectSettings(raw(bad)); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	// The project head's description and domain (board P-A1) are known keys, never unknownKeys; a write checks them.
	head := map[string]any{"description": "Digital Assets Management", "domain": "revilio.com", "color": "violet", "pattern": "hatch"}
	if _, unknown, err := projectSettings(raw(head)); err != nil || len(unknown) != 0 || projectHeadText(raw(head)) != nil {
		t.Fatalf("description and domain: unknown %v, %v", unknown, err)
	}
	for _, bad := range []map[string]any{{"description": 7}, {"description": "two\nlines"}, {"description": "Assets\n"}, {"domain": "https://revilio.com/"}, {"color": "#ff0000"}, {"color": 3}, {"pattern": "dots"}} {
		if projectHeadText(raw(bad)) == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

// Requirement: T-FLT-1045 — integration.staleBaseDays (default 7, >=0 integer) and
// integration.branchUpdateMethod (default rebase, rebase|merge) survive projectSettings validation.
func TestProjectSettingsStaleBase(t *testing.T) {
	raw := func(v any) rawObject { var r rawObject; _ = json.Unmarshal(jsonBytes(v), &r); return r }
	def, unknown, err := projectSettings(raw(map[string]any{}))
	if err != nil || len(unknown) != 0 {
		t.Fatalf("default settings failed: unknown=%v err=%v", unknown, err)
	}
	var got struct {
		StaleBaseDays      int64  `json:"staleBaseDays"`
		BranchUpdateMethod string `json:"branchUpdateMethod"`
	}
	if err := json.Unmarshal(def["integration"], &got); err != nil {
		t.Fatal(err)
	}
	if got.StaleBaseDays != 7 || got.BranchUpdateMethod != "rebase" {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	for _, okIn := range []map[string]any{
		{"integration": map[string]any{"staleBaseDays": 0, "branchUpdateMethod": "merge"}},
		{"integration": map[string]any{"staleBaseDays": 14, "branchUpdateMethod": "rebase"}},
	} {
		if _, unknown, err := projectSettings(raw(okIn)); err != nil || len(unknown) != 0 {
			t.Errorf("%v rejected: unknown=%v err=%v", okIn, unknown, err)
		}
	}
	for _, badIn := range []map[string]any{
		{"integration": map[string]any{"staleBaseDays": -1}},
		{"integration": map[string]any{"staleBaseDays": 106752}},
		{"integration": map[string]any{"staleBaseDays": 7.5}},
		{"integration": map[string]any{"staleBaseDays": "7"}},
		{"integration": map[string]any{"branchUpdateMethod": "squash"}},
		{
			"repos":       []map[string]any{{"id": "main", "remote": "https://github.com/taskqorg/fleet.git", "forge": "github", "defaultBranch": "main"}},
			"integration": map[string]any{"branchUpdateMethod": "merge"},
		},
	} {
		if _, _, err := projectSettings(raw(badIn)); err == nil {
			t.Errorf("%v accepted", badIn)
		}
	}
}
