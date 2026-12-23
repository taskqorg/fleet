package contract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Own test O5: a profile that would widen what a run may do is refused, and an explicit empty tool list stays empty.
func TestParseProfile(t *testing.T) {
	files, _ := filepath.Glob("../../config/agents/*.json")
	if len(files) == 0 {
		t.Fatal("no profiles found")
	}
	for _, f := range files {
		if strings.HasSuffix(f, "-data.json") { // design-rules data, not a profile
			continue
		}
		raw, _ := os.ReadFile(f)
		p, err := ParseProfile(raw)
		if err != nil {
			t.Errorf("%s: %v", f, err)
		}
		// HAL0 must not reach the login files of its host: no native tool, on the one harness that can withhold them.
		if p.Id == "fleet-ops" {
			effort := "medium"
			if _, err := p.ProfileForCandidate(ModelClassCandidate{Harness: ProfileHarnessCodex, Model: "m", Effort: &effort}); err == nil {
				t.Errorf("%s runs on codex, which has its own shell", f)
			}
			if fixed, err := p.ProfileForCandidate(ModelClassCandidate{Harness: ProfileHarnessClaude, Model: "m"}); err != nil || fixed.Tools == nil || len(fixed.Tools) > 0 {
				t.Errorf("%s: native tools %v, %v", f, fixed.Tools, err)
			}
		}
	}
	for _, good := range []string{
		`{"id":"p","harness":"claude","model":"m","instructionRole":"system","instructions":"x","mcpServers":[]}`,
		`{"id":"p","harness":"claude","model":"m","instructionRole":"system","instructions":"x","mcpServers":[],"tools":["Task","TaskStop"]}`,
		`{"id":"p","harness":"claude","model":"m","instructionRole":"system","instructions":"x","mcpServers":[],"tools":[]}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[{"id":"first","data":{"tools":["read"]}},{"id":"second","data":{"tools":["inspect"]}}]}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"gitNetwork":true}`,
		`{"id":"p","harness":"claude","model":"m","effort":null,"instructionRole":"system","instructions":"x","mcpServers":[],"tools":["Read","Bash"],"gitNetwork":true}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"fleetTools":true,"codeMode":"only"}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"imageGeneration":true}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"settings":{"sandbox":false}}`, // Codex sandbox off
	} {
		p, err := ParseProfile([]byte(good))
		if err != nil {
			t.Error(good, err)
			continue
		}
		b, _ := json.Marshal(p)
		if again, err := ParseProfile(b); err != nil || (p.Tools == nil) != (again.Tools == nil) || len(p.Tools) != len(again.Tools) {
			t.Errorf("stored profile changed its tools: %s, %v", b, err)
		}
	}
	for _, bad := range []string{
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[{"id":"fleet","data":{"tools":["read"]}}]}`, // reserved server name
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[{"id":"one","data":{"tools":["read"]}},{"id":"one","data":{"tools":["read"]}}]}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[{"id":"one","data":{"tools":["read"],"env":{"TOKEN":"forbidden"}}}]}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"tools":[]}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"unknown":1}`,
		`{"id":"p","harness":"claude","model":"m","instructionRole":"system","instructions":"x","mcpServers":[],"tools":["WebFetch"]}`,
		`{"id":"p","harness":"antigravity","model":"m","instructionRole":"user","instructions":"x","mcpServers":[],"settings":{"mode":"yolo"}}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[{"id":"other","data":{}}]}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[{"id":"evil","data":{}}],"mcpservers":[]}`, // case variant
		`{"id":"p","model":"m","effort":"low","mcpServers":[]}`,                                                           // no instructions
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"skills":["-rf"]}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"delegationProfiles":null}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"codeMode":"all"}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"codeMode":"only","fleetTools":false}`,
		`{"id":"p","harness":"claude","model":"m","instructionRole":"system","instructions":"x","mcpServers":[],"imageGeneration":true}`, // Codex only
		`{"id":"p","harness":"antigravity","model":"m","instructionRole":"user","instructions":"x","mcpServers":[],"imageGeneration":false}`,
		`{"id":"p","model":"m","effort":"low","instructions":"x","mcpServers":[],"settings":{"mode":"plan"}}`, // Codex takes only sandbox
		`{"id":"p","harness":"claude","model":"m","instructionRole":"system","instructions":"x","mcpServers":[],"settings":{"sandbox":false}}`,
	} {
		if _, err := ParseProfile([]byte(bad)); err == nil {
			t.Error("accepted", bad)
		}
	}
}
