package main

import (
	"encoding/json"

	"testing"
)

// A picked reviewer has no profile when queued; freezing then would bind it to no target and cut its site access.
func TestFreezeRunSiteBindingWaitsForProfile(t *testing.T) {
	for _, config := range []string{``, `null`, `{}`} {
		e := agentExecution{AgentConfig: json.RawMessage(config)}
		freezeRunSiteBinding(nil, &e, agentSession{ProjectID: "p", Role: "reviewer", Access: "read"})
		if e.SiteBinding != nil {
			t.Fatalf("config %q: binding frozen before the profile is known: %+v", config, e.SiteBinding)
		}
	}
}
