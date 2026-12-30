package main

import (
	"net/url"

	"fleet/contract"
)

// The already answered Q-FLT-2585 has no structured fields. Apply its evidence
// requirements at the exact anchor, including when reading its original revision.
// Keep stored history intact. A newly answered round can supply explicit criteria.
func fplanRequirements(taskID, itemID string, agreed []contract.FplanEvidenceRequirement) []contract.FplanEvidenceRequirement {
	if len(agreed) != 0 || taskID != "a1d434ed-703b-4ec3-8132-d75c32f02e74" {
		return agreed
	}
	sampleControl := contract.FplanEvidenceRequirement{
		Scenario: "agreement-evidence-controls", Mode: "isolated",
		Sample: &contract.FplanEvidenceSample{Source: "FLT-137:original-16", Count: 16},
	}
	switch itemID {
	case "":
		return []contract.FplanEvidenceRequirement{
			{Scenario: "go-admission", Mode: "enforced"},
			{Scenario: "postgres-admission", Mode: "enforced"},
			{Scenario: "local-chrome-admission", Mode: "enforced"},
			{Scenario: "remote-chrome-admission", Mode: "enforced"},
			{Scenario: "natural-contention", Mode: "enforced"},
			{Scenario: "single-slot-recovery", Mode: "isolated"},
			{Scenario: "disabled-admission-control", Mode: "disabled"},
			sampleControl,
		}
	case "ORDER":
		return []contract.FplanEvidenceRequirement{{Scenario: "mixed-resource-order", Mode: "isolated"}}
	case "COVER":
		return []contract.FplanEvidenceRequirement{{Scenario: "preallocation-coverage", Mode: "isolated"}}
	case "BUDGET":
		return []contract.FplanEvidenceRequirement{{Scenario: "shared-budget", Mode: "isolated"}}
	case "WAIT":
		return []contract.FplanEvidenceRequirement{{Scenario: "wait-and-recover", Mode: "isolated"}}
	case "LIVE":
		return []contract.FplanEvidenceRequirement{{Scenario: "queue-and-host-readback", Mode: "isolated"}}
	case "PROOF":
		return []contract.FplanEvidenceRequirement{
			sampleControl,
			{Scenario: "agreement-evidence-guard", Mode: "installed"},
		}
	}
	return nil
}

func fplanValidateRequirements(requirements []contract.FplanEvidenceRequirement) error {
	scenarios := make(map[string]bool, len(requirements))
	for _, requirement := range requirements {
		if !fplanItemID.MatchString(requirement.Scenario) || scenarios[requirement.Scenario] ||
			requirement.Sample != nil && (requirement.Sample.Count < 1 || !nonemptyFplanFields(requirement.Sample.Source)) {
			return fail(400, "Use unique evidence scenario IDs and a source and positive count for each pinned sample")
		}
		scenarios[requirement.Scenario] = true
	}
	return nil
}

func fplanEvidenceLink(value string) bool {
	link, err := url.Parse(value)
	return err == nil && link.Scheme == "https" && link.Hostname() != "" && link.User == nil
}

func fplanEvidenceGap(requirements []contract.FplanEvidenceRequirement, check *contract.FplanCheck) string {
	if len(requirements) == 0 {
		return ""
	}
	facts := make(map[string]contract.FplanEvidenceFact, len(check.Facts))
	for _, fact := range check.Facts {
		if _, exists := facts[fact.Scenario]; exists {
			return "Repeated evidence for scenario " + fact.Scenario
		}
		facts[fact.Scenario] = fact
	}
	for _, requirement := range requirements {
		fact, found := facts[requirement.Scenario]
		if !found || fact.Mode != requirement.Mode || fact.Version != check.Version || !fplanEvidenceLink(fact.Link) {
			return "Expected " + string(requirement.Mode) + " evidence for " + requirement.Scenario + " on the verified version"
		}
		if requirement.Sample != nil && (fact.Sample == nil || *fact.Sample != *requirement.Sample) {
			return "Evidence must use the agreed sample for " + requirement.Scenario
		}
		installation, activation := deref(fact.InstallationLink), deref(fact.ActivationLink)
		if fact.Mode == "enforced" && (!fplanEvidenceLink(installation) || !fplanEvidenceLink(activation) ||
			installation == activation || installation == fact.Link || activation == fact.Link) {
			return "Supply separate installation and activation evidence for " + requirement.Scenario
		}
	}
	return ""
}
