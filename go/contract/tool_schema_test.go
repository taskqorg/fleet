package contract

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// R1; risk: misleading discovery makes a valid core operation unusable.
// Native discovery must expose the same names, required fields and resolved definitions as core validation.
func TestOperationToolSchema(t *testing.T) {
	var s struct {
		Properties map[string]json.RawMessage
		Required   []string
	}
	if err := json.Unmarshal(Operations["agent_effective"].InputSchema, &s); err != nil {
		t.Fatal(err)
	}
	if s.Properties["id"] == nil || s.Properties["agentId"] != nil {
		t.Fatal("effective-agent identity schema drift")
	}
	if !slices.Contains(s.Required, "id") || !slices.Contains(s.Required, "projectId") {
		t.Fatal(s.Required)
	}
	for name, op := range Operations {
		if !json.Valid(op.InputSchema) {
			t.Fatal("missing schema", name)
		}
		var value any
		json.Unmarshal(op.InputSchema, &value)
		checkToolRefs(t, name, value)
	}
}

// Risks P-3 and P-232: discovery confuses host-job and conversation IDs, or offers a grant lookup without recovery.
func TestStatusOperationToolSchemas(t *testing.T) {
	type requestSchema struct {
		Properties map[string]json.RawMessage
		Required   []string
	}
	status := Operations["execution_status"]
	var direct, bound requestSchema
	if err := json.Unmarshal(status.InputSchema, &direct); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(status.AgentSchema(), &bound); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(direct.Required, []string{"executionId"}) || direct.Properties["sessionId"] != nil {
		t.Fatalf("direct execution status must require executionId: %+v", direct)
	}
	if len(bound.Required) != 0 || bound.Properties["sessionId"] == nil || bound.Properties["executionId"] == nil {
		t.Fatalf("bound execution status must expose both optional IDs: %+v", bound)
	}
	for _, tc := range []struct {
		name  string
		hints []string
	}{
		{"execution_status", []string{"own execution project", "current grant", "project_readiness", "A host job has no sessionId"}},
		{"service_grant_status", []string{"fleet-machine-", "fleet-design-verifier", "service_grant_ask reply", "access_status.machineGrants"}},
	} {
		for _, hint := range tc.hints {
			if !strings.Contains(Operations[tc.name].Description, hint) {
				t.Errorf("%s discovery is missing guidance about %q", tc.name, hint)
			}
		}
	}
}

func checkToolRefs(t *testing.T, name string, v any) {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		if x["$ref"] != nil {
			t.Fatal("unresolved discovery reference", name, x)
		}
		for _, v := range x {
			checkToolRefs(t, name, v)
		}
	case []any:
		for _, v := range x {
			checkToolRefs(t, name, v)
		}
	}
}
