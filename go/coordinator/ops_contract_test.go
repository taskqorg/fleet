package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

// Compare web operation references with the real tool catalogs. Matching any
// operation literal also includes names passed through typed web wrappers.
func TestWebAgentOperationParity(t *testing.T) {
	previous := resourceReadsEnabled
	resourceReadsEnabled = true
	t.Cleanup(func() { resourceReadsEnabled = previous })
	web := map[string]bool{}
	literal := regexp.MustCompile("(?:[\x60'\"]|/api/ops/)([a-z][a-z0-9_]+)[\x60'\"]")
	root := os.DirFS("../../app/src")
	err := fs.WalkDir(root, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || (filepath.Ext(path) != ".ts" && filepath.Ext(path) != ".tsx") {
			return err
		}
		source, err := fs.ReadFile(root, path)
		if err != nil {
			return err
		}
		for _, match := range literal.FindAllSubmatch(source, -1) {
			name := string(match[1])
			if _, ok := contract.Operations[name]; ok {
				web[name] = true
			}
		}
		return nil
	})
	if err != nil || !web["person_group_change"] || !web["project_person_groups_change"] {
		t.Fatalf("web operation inventory incomplete: %v", err)
	}
	managed := map[string]bool{}
	for _, tool := range fleetOperations(&Person{Owner: true, Roles: []string{"architect"}}) {
		managed[tool.Name] = true
	}
	e := openTestCoordinator(t, false)
	owner, err := e.app.resolveAccess(e.ctx, testOwnerEmail)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := e.app.agentHubToolsList(e.ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	outside := map[string]bool{}
	for _, tool := range tools {
		outside[tool.Name] = true
	}
	var protected, missing, outsideOnly []string
	for name := range web {
		switch {
		case contract.Operations[name].Agent == "no":
			protected = append(protected, name)
		case !managed[name] && !outside[name]:
			missing = append(missing, name)
		case !outside[name]:
			outsideOnly = append(outsideOnly, name)
		}
	}
	for _, names := range [][]string{protected, missing, outsideOnly} {
		slices.Sort(names)
	}
	t.Logf("Web operation references: %d", len(web))
	t.Logf("Web references explicitly excluded from agent tools: %v", protected)
	t.Logf("Web references absent from both agent catalogs: %v", missing)
	t.Logf("Web references absent only from the outside catalog: %v", outsideOnly)
}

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
