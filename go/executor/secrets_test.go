package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Own test O1: the Access service token goes only to a configured store tunnel. Risk: a presigned URL the coordinator
// hands out (or a compromised store record) points elsewhere and receives the host's Access credentials.
func TestAccessHeadersOnlyForStoreHosts(t *testing.T) {
	t.Setenv("FLEET_STORE_ENDPOINT_HOSTS", "fleet-store-pds18.ufobe.com, .stores.example")
	cfg := filepath.Join(t.TempDir(), "store.json")
	os.WriteFile(cfg, []byte(`{"endpoint":"https://fleet-store-mac.ufobe.com"}`), 0o600)
	t.Setenv("FLEET_STORE_CONFIG", cfg)
	for u, want := range map[string]bool{
		"https://fleet-store-pds18.ufobe.com/fleet/k?X-Amz-Signature=x": true,
		"https://fleet-store-mac.ufobe.com/fleet/k":                     true,
		"https://a.stores.example/k":                                    true,
		"https://evil.example/k":                                        false,
		"https://fleet-store-pds18.ufobe.com.evil.example/k":            false,
		"http://fleet-store-pds18.ufobe.com/k":                          false,
		"http://127.0.0.1:3900/k":                                       false,
	} {
		if accessAllowed(u) != want {
			t.Fatal(u)
		}
	}
}
