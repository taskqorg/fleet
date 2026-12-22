package main

import (
	"testing"

	"fleet/contract"
	"fleet/harnessrelease"
)

// Requirement: a host cell of a component row says whether the host runs the pin, installs it, refused it or keeps its
// own. Risk: a host behind its pin reads as aligned.
func TestComponentHostCell(t *testing.T) {
	obs := func(v string) []contract.HostHarnessVersion {
		return []contract.HostHarnessVersion{{Harness: "codex", Expected: v, Observed: &v}}
	}
	h := contract.HostRow{Id: "mac", HarnessVersions: obs("0.168.0")}
	if c := componentHost(harnessrelease.CLIs, "codex", true, "0.168.0", h, pinsRegression{}); c.State != contract.ComponentHostStatePinned {
		t.Fatalf("on the pin: %+v", c)
	}
	if c := componentHost(harnessrelease.CLIs, "codex", true, "0.169.0", h, pinsRegression{}); c.State != contract.ComponentHostStateBehind || *c.Observed != "0.168.0" {
		t.Fatalf("behind: %+v", c)
	}
	h.Update = []byte(`{"version":"9.9.9","state":"pending","at":"2026-11-26T10:00:00Z"}`)
	if c := componentHost(harnessrelease.CLIs, "codex", true, "0.169.0", h, pinsRegression{}); c.State != contract.ComponentHostStateBehind {
		t.Fatalf("pending another release is not installing this pin: %+v", c)
	}
	next := map[string]string{"cli/codex": "2", "tool/node": "1", "cli/uv": "1"}
	if b := componentsBrought(next, map[string]string{"cli/codex": "1"}, false); len(b) != 2 || b["tool/node"] != "" {
		t.Fatalf("brought %v: codex changed, uv is new to the pinned CLIs, tools are unknown to the base", b)
	}
	if b := componentsBrought(next, map[string]string{"cli/codex": "1"}, true); len(b) != 1 || b["cli/codex"] != "2" {
		t.Fatalf("brought %v: a reported base compares only what it names", b)
	}
	// Installing: a pending update to the release that pins the version (this coordinator's).
	h.Update = []byte(`{"version":"` + ownRelease().Version + `","state":"pending","at":"2026-11-26T10:00:00Z"}`)
	if c := componentHost(harnessrelease.CLIs, "codex", true, "0.169.0", h, pinsRegression{}); c.State != contract.ComponentHostStateInstalling {
		t.Fatalf("installing: %+v", c)
	}
	if c := componentHost(harnessrelease.CLIs, "codex", false, "0.169.0", h, pinsRegression{}); c.State != contract.ComponentHostStateOwn {
		t.Fatalf("pins off: %+v", c)
	}
	node := "26.13.1"
	h.ToolVersions = []contract.ToolVersion{{Tool: "node", Observed: &node}}
	if c := componentHost(harnessrelease.Tools, "node", false, "", h, pinsRegression{}); c.State != contract.ComponentHostStateOwn || c.Observed == nil || *c.Observed != node {
		t.Fatalf("tool pins off: own with the host's version: %+v", c)
	}
	// h still has a pending update to this release: the tool pin is being installed.
	if c := componentHost(harnessrelease.Tools, "node", true, node, h, pinsRegression{}); c.State != contract.ComponentHostStateInstalling {
		t.Fatalf("a PATH tool while the release with the pin installs: %+v", c)
	}
	h.Update = nil
	if c := componentHost(harnessrelease.Tools, "node", true, node, h, pinsRegression{}); c.State != contract.ComponentHostStateOwn {
		t.Fatalf("a PATH tool (no pin reported) is the host's own, not the pin: %+v", c)
	}
	if c := componentHost(harnessrelease.Tools, "node", true, "", h, pinsRegression{}); c.State != contract.ComponentHostStateOwn {
		t.Fatalf("a PATH tool with nothing pinned for the target is own: %+v", c)
	}
	h.ToolVersions[0].Expected = &node
	if c := componentHost(harnessrelease.Tools, "node", true, node, h, pinsRegression{}); c.State != contract.ComponentHostStatePinned {
		t.Fatalf("tool on its pin: %+v", c)
	}
	flagged := pinsRegression{Harness: "codex", Version: "0.168.0", Host: "mac", Failed: 6, Total: 14}
	if c := componentHost(harnessrelease.CLIs, "codex", true, "0.168.0", h, flagged); c.State != contract.ComponentHostStateFailing || *c.Failed != 6 {
		t.Fatalf("failing: %+v", c)
	}
	if c := componentHost(harnessrelease.CLIs, "codex", true, "", h, pinsRegression{}); c.State != contract.ComponentHostStateUnknown {
		t.Fatalf("nothing pinned for the target is no drift: %+v", c)
	}
	if !componentOlder("0.168.0", "0.169.0") || componentOlder("2.1.331", "2.1.326") || !componentOlder("1.5.10", "1.5.11") {
		t.Fatal("component versions compare as x.y.z (a revert proposes an older one)")
	}
	if !pinsFailureNames("windows claude claude-opus-5-5: run failed", "claude") || pinsFailureNames("windows claude m: x", "codex") {
		t.Fatal("a trial failure names its CLI")
	}
}
