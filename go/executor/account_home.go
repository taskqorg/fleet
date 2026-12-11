package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"fleet/contract"
)

const accountHomeEntry = "binding.json"

func protectedAccountDir(path string) error {
	if err := private(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || owner(info) != os.Geteuid() {
		return errors.New("account home must be a private executor-owned directory")
	}
	return nil
}

func accountHomeRegistryUsable(path string) bool {
	if !filepath.IsAbs(path) || private(path) != nil {
		return false
	}
	dir, err := os.Lstat(filepath.Dir(path))
	return err == nil && dir.IsDir() && owner(dir) == os.Geteuid() && dir.Mode().Perm()&0o022 == 0
}

func makeProtectedAccountDir(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return protectedAccountDir(path)
}

func generatedAccountEntry(root, name string) (json.RawMessage, registryEntry, error) {
	var entry registryEntry
	dir := filepath.Join(root, name)
	for _, path := range []string{dir, filepath.Join(dir, "home"), filepath.Join(dir, "codex")} {
		if err := protectedAccountDir(path); err != nil {
			return nil, entry, err
		}
	}
	raw, err := readConfiguredRegistryFile(filepath.Join(dir, accountHomeEntry))
	if err != nil {
		return nil, entry, err
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, entry, err
	}
	if entry.OwnerAccountID == "" || entry.Harness != "codex" || entry.Readiness != "ready" ||
		entry.Home != filepath.Join(dir, "home") || entry.NativeHome != filepath.Join(dir, "codex") ||
		entry.CredentialAuthority != "" || entry.CredentialHome != "" || !filepath.IsAbs(entry.Executable) {
		return nil, entry, errors.New("invalid generated account binding")
	}
	return raw, entry, nil
}

// Generated entries live beside the protected registry. Keep the operator's registry file untouched.
func registryWithGeneratedAccounts(path string, raw []byte) ([]byte, error) {
	root := path + ".homes"
	if err := protectedAccountDir(root); errors.Is(err, os.ErrNotExist) {
		return raw, nil
	} else if err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, err
	}
	if entries == nil {
		entries = make(map[string]json.RawMessage)
	}
	for _, dir := range dirs {
		name := dir.Name()
		if !contract.AccountBindingName.MatchString(name) {
			continue
		}
		if _, configured := entries[name]; configured {
			continue
		}
		if raw, _, err := generatedAccountEntry(root, name); err == nil {
			entries[name] = raw
		}
	}
	return json.Marshal(entries)
}

func prepareCodexHome(path, name, host, accountID, harness string) error {
	if harness != "codex" || !contract.AccountBindingName.MatchString(name) ||
		host == "" || !strings.HasSuffix(name, "-"+host) || name == host || accountID == "" {
		return errors.New("invalid Codex home request")
	}
	raw, err := readConfiguredRegistryFile(path)
	if err != nil {
		return err
	}
	var configured map[string]registryEntry
	if err := json.Unmarshal(raw, &configured); err != nil {
		return err
	}
	if _, exists := configured[name]; exists {
		return errors.New("binding name already configured")
	}
	if !accountHomeRegistryUsable(path) {
		return errors.New("account registry requires an executor-controlled directory")
	}
	root := path + ".homes"
	dir := filepath.Join(root, name)
	checkOwner := func() error {
		_, entry, err := generatedAccountEntry(root, name)
		if err == nil && entry.OwnerAccountID != accountID {
			return errors.New("binding belongs to another subscription")
		}
		return err
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		if err := protectedAccountDir(root); err != nil {
			return err
		}
		return checkOwner()
	}
	fallback := os.Getenv("FLEET_CODEX_BIN")
	if !filepath.IsAbs(fallback) {
		for _, key := range sortedKeysOf(configured) {
			entry := configured[key]
			if entry.Harness == "codex" && filepath.IsAbs(entry.Executable) {
				fallback = entry.Executable
				break
			}
		}
	}
	executable, _, err := managedExecutable("codex", fallback, "")
	if err != nil {
		return err
	}
	if info, err := os.Stat(executable); err != nil || !filepath.IsAbs(executable) || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return errors.New("Codex executable unavailable")
	}
	if err := makeProtectedAccountDir(root); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(root, ".prepare-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for _, child := range []string{"home", "codex"} {
		if err := os.Mkdir(filepath.Join(stage, child), 0o700); err != nil {
			return err
		}
	}
	entry := registryEntry{Harness: "codex", OwnerAccountID: accountID, Readiness: "ready", Executable: executable,
		Home: filepath.Join(dir, "home"), NativeHome: filepath.Join(dir, "codex")}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, accountHomeEntry), encoded, 0o600); err != nil {
		return err
	}
	// A concurrent publish leaves a non-empty destination. Verify its identity before reusing it.
	if err := os.Rename(stage, dir); err != nil {
		return checkOwner()
	}
	return nil
}

func (e *executor) prepareAccountLogin(c contract.Command, p contract.AccountInspectPayload, receipt contract.AccountReceipt) error {
	refuse := func(reason string) error {
		if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: reason}); err != nil {
			return err
		}
		return e.finish(c, "failed", "")
	}
	name := str0(p.Binding)
	if str0(p.NativeHostId) != e.host {
		return refuse("The sign-in home must be prepared on its own executor.")
	}
	if err := prepareCodexHome(os.Getenv("FLEET_NATIVE_ACCOUNTS"), name, e.host, p.AccountId, p.Harness); err != nil {
		return refuse("Could not prepare the protected Codex home.")
	}
	reg, err := readRegistry()
	entry := reg[name]
	if err != nil || entry.OwnerAccountID != p.AccountId {
		return refuse("Could not verify the protected Codex home.")
	}
	receipt.AccountCatalogue = &contract.AccountCatalogue{
		AccountId: p.AccountId, Binding: p.Binding, Bindings: []contract.AccountBinding{catalogueEntry(name, entry)},
	}
	// Wait for discovery to accept this binding before starting the provider process.
	route := contract.RouteAccountsReport.Path
	ack := sendWithClient(e.baseCtx(), outboxClient, e.url, e.token, route, route, receipt)
	var confirmed struct {
		OK bool `json:"ok"`
	}
	if ack.kind != answerOK || json.Unmarshal(ack.value, &confirmed) != nil || !confirmed.OK {
		return refuse("Fleet could not confirm the protected Codex home.")
	}
	return e.accountLogin(c, p, reg, nil)
}
