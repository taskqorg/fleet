package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"fleet/contract"

	"golang.org/x/sys/unix"
)

type tightRegistryIntent struct {
	Proof      contract.TightCleanupRegistry
	Entry      json.RawMessage
	RolledBack bool
}

func (e *executor) tightAccountCleanup(c contract.Command, p contract.AccountInspectPayload, r contract.AccountReceipt) error {
	proof, err := changeTightRegistry(os.Getenv("FLEET_NATIVE_ACCOUNTS"), e.host, version, p)
	if err != nil {
		if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: err.Error()}); err != nil {
			return err
		}
		return e.finish(c, "failed", "")
	}
	r.TightCleanup = &proof
	if err := e.inTx(func() error { return queueTo(e.ex, contract.RouteAccountsReport, r) }); err != nil {
		return err
	}
	return e.finish(c, "completed", "")
}

func tightDigest(entries map[string]json.RawMessage, survivor json.RawMessage) string {
	raw, _ := json.Marshal([]any{entries, survivor})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func decodeTightRegistry(raw []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	head, err := decoder.Token()
	if err != nil || head != json.Delim('{') {
		return nil, errors.New("Tight registry must be an object")
	}
	entries := map[string]json.RawMessage{}
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		if err != nil || !ok || entries[name] != nil {
			return nil, errors.New("Tight registry has ambiguous entries")
		}
		var entry json.RawMessage
		if err := decoder.Decode(&entry); err != nil {
			return nil, errors.New("Tight registry entry is invalid")
		}
		entries[name] = entry
	}
	if _, err := decoder.Token(); err != nil || !json.Valid(raw) {
		return nil, errors.New("Tight registry is invalid")
	}
	return entries, nil
}

func changeTightRegistry(path, host, release string, p contract.AccountInspectPayload) (contract.TightCleanupRegistry, error) {
	var empty contract.TightCleanupRegistry
	want := p.TightCleanup
	legacy, keep := contract.TightCleanupBindings(host)
	if want == nil || release == "" || release == "dev" || want.Phase != "rollback" && want.Release != release || legacy == "" ||
		p.Harness != "codex" || str0(p.Binding) != legacy || str0(p.NativeHostId) != host || p.AccountId == "" {
		return empty, errors.New("Tight cleanup command does not match this installed executor")
	}
	if !accountHomeRegistryUsable(path) {
		return empty, errors.New("Tight cleanup requires a private executor-owned registry directory")
	}
	if err := protectedAccountDir(path + ".homes"); err != nil {
		return empty, errors.New("Tight cleanup requires a private executor-owned generated registry directory")
	}
	lockPath := path + ".tight-cleanup.lock"
	fd, err := unix.Open(lockPath, unix.O_CREAT|unix.O_NOFOLLOW|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return empty, errors.New("Tight registry lock unavailable")
	}
	defer unix.Close(fd)
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return empty, errors.New("Tight registry already has a cleanup in progress")
	}
	raw, err := readConfiguredRegistryFile(path)
	if err != nil {
		return empty, errors.New("Tight legacy registry unreadable")
	}
	entries, err := decodeTightRegistry(raw)
	if err != nil {
		return empty, err
	}
	// The surviving binding is protected in its separate generated home. A
	// configured entry with its name would shadow that home on every launch.
	if _, configured := entries[keep]; configured {
		return empty, errors.New("Tight survivor uses unexpected legacy metadata")
	}
	keeperPath := filepath.Join(path+".homes", keep, accountHomeEntry)
	survivorRaw, err := readConfiguredRegistryFile(keeperPath)
	var survivor registryEntry
	if err != nil || json.Unmarshal(survivorRaw, &survivor) != nil || survivor.OwnerAccountID != p.AccountId {
		return empty, errors.New("Tight survivor binding is missing or belongs to another subscription")
	}
	if want.Phase != "rollback" {
		_, qualified, err := generatedAccountEntry(path+".homes", keep)
		if err != nil || runnable(qualified) != nil {
			return empty, errors.New("Tight survivor binding is not runnable")
		}
	}
	if _, err := os.Lstat(filepath.Join(path+".homes", legacy)); !errors.Is(err, os.ErrNotExist) {
		return empty, errors.New("Tight legacy name is also present in generated homes")
	}
	current := tightDigest(entries, survivorRaw)
	intentPath := path + ".tight-cleanup.intent"
	if want.Phase == "prepare" {
		entry := entries[legacy]
		var old registryEntry
		decoder := json.NewDecoder(bytes.NewReader(entry))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&old) != nil || old.Harness != "codex" || old.OwnerAccountID != "" ||
			old.CredentialAuthority != "" || old.CredentialHome != "" || runnable(old) != nil {
			return empty, errors.New("Tight legacy binding does not match the expected private Codex entry")
		}
		for _, prior := range []string{old.Home, old.NativeHome} {
			for _, retained := range []string{survivor.Home, survivor.NativeHome} {
				a, errA := filepath.EvalSymlinks(prior)
				b, errB := filepath.EvalSymlinks(retained)
				if errA != nil || errB != nil || tightPathContains(a, b) || tightPathContains(b, a) {
					return empty, errors.New("Tight legacy and retained homes are not separate")
				}
			}
		}
		delete(entries, legacy)
		before, after := current, tightDigest(entries, survivorRaw)
		return contract.TightCleanupRegistry{Phase: want.Phase, Release: release, Before: &before, After: &after}, nil
	}
	before, after := str0(want.Before), str0(want.After)
	if len(before) != 64 || len(after) != 64 || before == after {
		return empty, errors.New("Tight registry versions are missing")
	}
	var intent tightRegistryIntent
	saved, err := readConfiguredRegistryFile(intentPath)
	if err == nil {
		if json.Unmarshal(saved, &intent) != nil || intent.Proof.Release != want.Release ||
			str0(intent.Proof.Before) != before || str0(intent.Proof.After) != after {
			return empty, errors.New("Tight registry intent differs")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return empty, errors.New("Tight registry intent is unreadable")
	}
	// Recovery may see a rename that happened before its directory was synced.
	// Replays and fresh verifications both confirm durable metadata.
	if (want.Phase == "apply" || want.Phase == "verify") && current == after && intent.Entry != nil && !intent.RolledBack {
		if err := syncTightDirectory(path); err != nil {
			return empty, errors.New("Tight registry persistence is unconfirmed")
		}
		return *want, nil
	}
	switch want.Phase {
	case "apply":
		if intent.RolledBack {
			return empty, errors.New("Tight registry operation was rolled back")
		}
		if current != before || entries[legacy] == nil {
			return empty, errors.New("Tight registry changed after prepare")
		}
		if intent.Entry == nil {
			intent = tightRegistryIntent{Proof: *want, Entry: entries[legacy]}
			if err := writeTightMetadata(intentPath, intent); err != nil {
				return empty, errors.New("Tight registry intent could not be saved")
			}
		}
		delete(entries, legacy)
		if tightDigest(entries, survivorRaw) != after {
			return empty, errors.New("Tight registry result differs from prepare")
		}
	case "rollback":
		if current == before {
			if err := writeTightRollback(intentPath, want); err != nil {
				return empty, err
			}
			return *want, nil
		}
		if current != after || intent.Entry == nil {
			return empty, errors.New("Tight registry changed after apply")
		}
		entries[legacy] = intent.Entry
		if tightDigest(entries, survivorRaw) != before {
			return empty, errors.New("Tight registry rollback does not match its original version")
		}
	case "verify":
		return empty, errors.New("Tight registry apply is unconfirmed")
	default:
		return empty, errors.New("Unknown Tight cleanup command")
	}
	now, err := readConfiguredRegistryFile(path)
	keeper, keeperErr := readConfiguredRegistryFile(keeperPath)
	if err != nil || keeperErr != nil || !bytes.Equal(raw, now) || !bytes.Equal(survivorRaw, keeper) {
		return empty, errors.New("Tight registry changed during cleanup")
	}
	if err := writeTightMetadata(path, entries); err != nil {
		return empty, errors.New("Tight registry replacement is unconfirmed")
	}
	result, err := readConfiguredRegistryFile(path)
	readback, decodeErr := decodeTightRegistry(result)
	if err != nil || decodeErr != nil || tightDigest(readback, keeper) != tightDigest(entries, survivorRaw) {
		return empty, errors.New("Tight registry readback differs")
	}
	if want.Phase == "rollback" {
		if err := writeTightRollback(intentPath, want); err != nil {
			return empty, err
		}
	}
	return *want, nil
}

func writeTightRollback(path string, proof *contract.TightCleanupRegistry) error {
	if err := writeTightMetadata(path, tightRegistryIntent{Proof: *proof, RolledBack: true}); err != nil {
		return errors.New("Tight registry rollback receipt could not be saved")
	}
	return nil
}

func tightPathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func writeTightMetadata(path string, value any) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".tight-cleanup-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	encodeErr := json.NewEncoder(temp).Encode(value)
	if err := errors.Join(encodeErr, temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	return syncTightDirectory(path)
}

func syncTightDirectory(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
