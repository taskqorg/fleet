package main

import (
	"testing"
)

// legacyCodexSelectors pins the platform without private folders (Linux, Windows), where Codex gets the legacy sandbox
// selector and turn policy; macOS replaces both with the private-folder profile (TestCodexPrivateFoldersReplaceLegacySelectors).
func legacyCodexSelectors(t *testing.T) {
	old := codexPrivate
	codexPrivate = func() []string { return nil }
	t.Cleanup(func() { codexPrivate = old })
}
