package main

import (
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement C13 (contracts/ops-<domain>.schema.json is the list of operations the app and agents call). Risk: an operation
// renamed, dropped or added in Go while the app's typed op calls still compile against the old name.
func TestOperationsMatchContract(t *testing.T) {
	for name, op := range operations {
		c, ok := contract.Operations[name]
		_, long := longOperations[name]
		switch {
		case !ok:
			t.Errorf("%s is registered but missing from contracts/ops-<domain>.schema.json", name)
		case c.Long != long || c.Read != op.read:
			t.Errorf("%s: contract read=%v long=%v, registry read=%v long=%v", name, c.Read, c.Long, op.read, long)
		}
	}
	for name := range contract.Operations {
		if _, ok := operations[name]; !ok {
			t.Errorf("%s is in contracts/ops-<domain>.schema.json but not registered", name)
		}
	}
}

func TestProblemEscalationToolHelp(t *testing.T) {
	tools := fleetOperations(&Person{Owner: true})
	i := slices.IndexFunc(tools, func(op agentOperation) bool { return op.Name == "problem_escalate" })
	if i == -1 {
		t.Fatal("problem_escalate is missing from agent tool discovery")
	}
	for _, guidance := range []string{
		"ownerBotId", "questions_list", "even when questionId is empty", "same delivery and exact head",
		"answerEligibility", "pending owner decision", "verify its scope and current prerequisites",
		"stop while the outcome is unknown",
		"publishing-blocker, deliveryAuthority is required", "Omit deliveryAuthority for every other source",
		"240 Unicode code points", "Set recommendation to the exact label",
	} {
		if !strings.Contains(tools[i].Description, guidance) {
			t.Errorf("agent tool discovery lost %q", guidance)
		}
	}
}
