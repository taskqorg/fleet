package harnessrelease

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Own test O7: both shipped pin files parse for both platforms, else a release cannot install (fleet-host-updates.md).
func TestShippedPins(t *testing.T) {
	for _, k := range Kinds {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", k.File))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		os.MkdirAll(filepath.Join(dir, "config"), 0o755)
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		m["enabled"] = true
		enabled, _ := json.Marshal(m)
		os.WriteFile(filepath.Join(dir, "config", k.File), enabled, 0o644)
		for _, target := range []string{"linux-amd64", "darwin-arm64"} {
			assets, err := k.Read(dir, target)
			if err != nil || len(assets) != len(k.Names) {
				t.Fatalf("%s %s: %v %v", k.File, target, err, assets)
			}
		}
	}
}
