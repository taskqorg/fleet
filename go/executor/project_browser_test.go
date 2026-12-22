package main

// Requirement: browser access is project-granted through normal MCP, never arbitrary origins.
// Risk: a missing binding or cross-origin navigation launches an unscoped host browser.
import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectBrowserScope(t *testing.T) {
	d := t.TempDir()
	binding := filepath.Join(d, "bindings.json")
	module := filepath.Join(d, "mock.cjs")
	marker := filepath.Join(d, "spawned")
	noErr(t, os.WriteFile(module, []byte(`
require('node:child_process').spawn=()=>{
  require('node:fs').writeFileSync(JSON.parse(process.argv[1]).marker,'spawned');
  throw Error('unexpected launch');
};
module.exports={chromium:{}};
`), 0600))
	os.WriteFile(binding, []byte(`{"":{"previewOrigins":["http://127.0.0.1:4173"]},"project":{"previewOrigins":["http://127.0.0.1:4173"]}}`), 0600)
	t.Setenv("FLEET_BROWSER_BINDINGS", binding)
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	t.Setenv("FLEET_BROWSER_EXECUTABLE", module)
	// Normal signed StartPayload carries identity separately; normalized settings have no id.
	payload := M{"projectId": "project", "project": M{"execution": M{"tools": []any{"browser"}}}}
	cfg, err := browserConfig(payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	cfg["marker"] = marker
	if _, err := browserConfig(M{"projectId": "other", "project": M{"id": "project"}}, "", ""); err == nil {
		t.Fatal("foreign authoritative identity accepted")
	}
	if _, err := browserConfig(M{"project": M{"id": "project"}}, "", ""); err == nil {
		t.Fatal("settings identity granted browser without authoritative projectId")
	}
	for _, id := range []any{nil, "", false, 42, []any{"project"}, M{"id": "project"}} {
		if _, err := browserConfig(M{"projectId": id, "project": M{"id": "project"}}, "", ""); err == nil {
			t.Fatalf("invalid authoritative identity accepted: %T", id)
		}
	}
	c := browserCommand(cfg, d, false)
	c.Stdin = strings.NewReader(`
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"navigate","arguments":{"url":"http://127.0.0.1:9999/admin"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"screenshot"}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"emulate","arguments":{"viewport":"20000x20000","colorScheme":"dark"}}}
`)
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(out), `"error"`) != 3 {
		t.Fatalf("unsafe result: %s", out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("denied call attempted browser launch: %v", err)
	}
	os.WriteFile(binding, []byte(`{"project":{"previewOrigins":["http://127.0.0.1:4173/admin"]}}`), 0600)
	if _, err := browserConfig(payload, "", ""); err == nil {
		t.Fatal("path accepted as origin")
	}
	os.WriteFile(binding, []byte(`{"project":{"production":{"origin":"https://other.invalid","accessFile":"/invented"}}}`), 0600)
	if _, err := browserConfig(payload, "", ""); err == nil {
		t.Fatal("unauthorized production accepted")
	}
}

// A managed production-only execution requires no local binding file and ignores
// obsolete Access bindings. The credentials travel through a private descriptor.
func TestProjectBrowserManagedProduction(t *testing.T) {
	d := t.TempDir()
	module := filepath.Join(d, "playwright.cjs")
	if err := os.WriteFile(module, []byte(`
const assert=require('node:assert/strict');
const secret='invented-production-secret';
assert.equal(process.argv.some(arg=>arg.includes(secret)),false);
assert.equal(Object.values(process.env).some(value=>value.includes(secret)),false);
module.exports={chromium:{}};
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_BROWSER_BINDINGS", "")
	t.Setenv("FLEET_PLAYWRIGHT_MODULE", module)
	t.Setenv("FLEET_BROWSER_EXECUTABLE", module)
	cfg, err := browserConfig(M{"projectId": "fleet"}, "https://fleet.ufobe.com", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := browserConfig(M{"projectId": "another"}, "https://fleet.ufobe.com", ""); err == nil {
		t.Fatal("managed production granted to another project")
	}
	pipe, err := browserPipe(M{"clientId": "invented-id", "clientSecret": "invented-production-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	cmd := browserCommand(cfg, d, false)
	cmd.ExtraFiles = []*os.File{pipe}
	cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}` + "\n")
	output, err := cmd.Output()
	if err != nil || !strings.Contains(string(output), "https://fleet.ufobe.com") || strings.Contains(string(output), "invented-") {
		t.Fatal("managed browser did not advertise its scoped origin without credential output")
	}
}
