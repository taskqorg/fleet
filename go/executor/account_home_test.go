package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"fleet/contract"
)

func TestPrepareCodexHomeAndDiscoverBeforeLogin(t *testing.T) {
	const name, host, account = "fleet-secondary-windows", "windows", "fixture-subscription"
	dir := privateCaptureTestRoot(t)
	registry, executable := filepath.Join(dir, "registry.json"), filepath.Join(dir, "codex")
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	t.Setenv("FLEET_CODEX_BIN", executable)
	write(t, registry, `{"existing":{"harness":"claude","otherSetting":true}}`)
	write(t, executable, "#!/bin/sh\nprintf 'Open https://provider.example.invalid/login\\nEnter the authorization code:\\n'\nread -r ignored\n")
	if err := os.Chmod(executable, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := prepareCodexHome(registry, name, host, account, "claude"); err == nil {
		t.Fatal("unsupported harness was allowed to prepare a home")
	}
	root := registry + ".homes"
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("refused preparation changed host state: %v", err)
	}

	results := make(chan error, 2)
	for range 2 {
		go func() { results <- prepareCodexHome(registry, name, host, account, "codex") }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := prepareCodexHome(registry, name, host, "other-subscription", "codex"); err == nil {
		t.Fatal("existing home assigned to another subscription")
	}
	reg, err := readRegistry()
	if err != nil || len(reg) != 2 {
		t.Fatalf("registry did not merge the new binding: %v", err)
	}
	entry := reg[name]
	if entry.OwnerAccountID != account || entry.NativeHome != filepath.Join(root, name, "codex") {
		t.Fatal("prepared binding does not identify the subscription and protected native home")
	}
	for _, path := range []string{root, filepath.Join(root, name), entry.Home, entry.NativeHome} {
		if err := protectedAccountDir(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(entry.NativeHome, "auth.json"), []byte("invented retained login"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareCodexHome(registry, name, host, account, "codex"); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(entry.NativeHome, "auth.json")); err != nil || string(raw) != "invented retained login" {
		t.Fatal("retry replaced existing credentials")
	}

	for _, status := range []int{http.StatusConflict, http.StatusOK} {
		db := journal(t)
		observed := make(chan contract.AccountReceipt, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var receipt contract.AccountReceipt
			if err := json.NewDecoder(r.Body).Decode(&receipt); err != nil || r.URL.Path != contract.RouteAccountsReport.Path {
				t.Error("unexpected discovery request")
			}
			observed <- receipt
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		e := &executor{db: db, ex: db, host: host, url: server.URL, stopCtx: t.Context()}
		c := typedCommand(M{"id": "prepare-command", "executionId": "prepare-execution", "kind": "account-inspect", "payload": M{
			"accountId": account, "binding": name, "nativeHostId": host, "harness": "codex", "mode": contract.AccountProvisionLoginMode,
		}})
		err := e.accountInspect(c)
		server.Close()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case receipt := <-observed:
			if receipt.AccountCatalogue == nil || len(receipt.AccountCatalogue.Bindings) != 1 ||
				str0(receipt.AccountCatalogue.Bindings[0].OwnerAccountId) != account {
				t.Fatal("missing protected binding discovery receipt")
			}
		default:
			t.Fatal("executor did not send the binding through discovery")
		}
		attempts := e.activeAccountLogins()
		if status == http.StatusConflict {
			if len(attempts) != 0 {
				t.Fatal("login started despite rejected discovery")
			}
		} else {
			if len(attempts) != 1 || attempts[0].Binding != name {
				t.Fatal("acknowledged discovery did not reach the provider prompt")
			}
			if err := e.stopBindingLogin(name); err != nil {
				t.Fatal(err)
			}
		}
		db.Close()
	}
}
