package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"fleet/obs"
	"fleet/updatedrain"
)

const triggerDropProofPath = "/var/lib/fleet-update/trigger-drop-proof.json"
const triggerDropRestartDenied = "guarded-restart-denied"

type triggerDropManifest struct {
	Version            string
	Commit             string
	CheckedWith        []string
	GuardedTriggerDrop bool
}

func readTriggerDropManifest(staged string) (triggerDropManifest, error) {
	var manifest triggerDropManifest
	data, err := os.ReadFile(filepath.Join(staged, "release.json"))
	if err != nil {
		return manifest, err
	}
	err = json.Unmarshal(data, &manifest)
	return manifest, err
}

func isPDSCoordinatorRoot(destination *os.Root) (bool, error) {
	coordinator, err := openCheckedDir(pdsCoordinatorReleases)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer coordinator.Close()
	expected, err := coordinator.Stat(".")
	if err != nil {
		return false, err
	}
	actual, err := destination.Stat(".")
	if err != nil {
		return false, err
	}
	return os.SameFile(expected, actual), nil
}

// The manual installer runs as Unix user fleet, the existing peer-authenticated database owner.
func readManualTriggerDrop() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return manualTriggerDropCommand(ctx).Output()
}

func manualTriggerDropCommand(ctx context.Context) *obs.Cmd {
	cmd := obs.CommandContext(ctx, "/usr/bin/psql", "-XwAt", "-v", "ON_ERROR_STOP=1",
		"-h", updatedrain.TriggerDropDatabaseSocket, "-p", updatedrain.TriggerDropDatabasePort,
		"-U", updatedrain.TriggerDropDatabaseRole, "-d", updatedrain.TriggerDropDatabase,
		"-c", "SELECT EXISTS (SELECT FROM public.schema_migration WHERE id = '"+guardedTriggerDrop+"')")
	// Connection parameters in the caller's environment must not redirect the ledger read.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "PGPASSFILE=/dev/null"}
	return cmd
}

// The root updater reads through the same peer login as the manual installer.
// Do not execute a binary from the already-linked release before verifying it.
func readRestartTriggerDrop() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return restartTriggerDropCommand(ctx).Output()
}

func restartTriggerDropCommand(ctx context.Context) *obs.Cmd {
	peer := manualTriggerDropCommand(ctx)
	env := append(slices.Clone(peer.Env), "PGCONNECT_TIMEOUT=3", "PGOPTIONS=-c statement_timeout=4000 -c default_transaction_read_only=on")
	args := append([]string{"-u", "fleet", "--", "/usr/bin/env", "-i"}, env...)
	args = append(args, peer.Args...)
	cmd := obs.CommandContext(ctx, "/usr/sbin/runuser", args...)
	cmd.Env = peer.Env
	return cmd
}

func triggerDropApplied(read func() ([]byte, error)) (bool, error) {
	result, err := read()
	if err != nil {
		return false, fmt.Errorf("cannot establish whether the guarded trigger migration is applied: %w", err)
	}
	switch strings.TrimSpace(string(result)) {
	case "t":
		return true, nil
	case "f":
		return false, nil
	default:
		return false, errors.New("cannot establish whether the guarded trigger migration is applied")
	}
}

func requireAppliedTriggerDrop(read func() ([]byte, error)) error {
	applied, err := triggerDropApplied(read)
	if err != nil {
		return err
	}
	if !applied {
		return errors.New("guarded trigger migration requires the PDS18 updater")
	}
	return nil
}

type triggerDropIdentity struct {
	Version           string
	Commit            string
	CoordinatorSHA256 string
}

type triggerDropProof struct {
	Candidate      triggerDropIdentity
	Rollback       triggerDropIdentity
	Evidence       string
	EvidenceSHA256 string
}

// triggerDropRollback is an updater receipt, not authority to start Candidate.
// It survives expiry or removal of the proof used to permit the switch.
type triggerDropRollback struct {
	Candidate       triggerDropIdentity
	Rollback        triggerDropIdentity
	RollbackGuarded *bool
}

func readTriggerDropProof() (triggerDropProof, error) {
	var proof triggerDropProof
	err := readTriggerDropState(triggerDropProofPath, 0, &proof)
	return proof, err
}

func readTriggerDropState(path string, uid uint32, into any) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uid ||
		info.Size() > 16*1024 {
		return errors.New("invalid trigger drop state file")
	}
	data, err := io.ReadAll(io.LimitReader(f, 16*1024))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}

func (u *updater) triggerDropRollbackPath() (string, error) {
	// runPDS18 sets cacheDir to the root updater's state directory, outside the
	// service user's releases tree. A symlink or writable directory is not trusted.
	info, err := os.Lstat(u.cacheDir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0o022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return "", errors.New("untrusted updater state directory")
	}
	return filepath.Join(u.cacheDir, "trigger-drop-rollback.json"), nil
}

func (u *updater) saveTriggerDropRollback(receipt triggerDropRollback) error {
	path, err := u.triggerDropRollbackPath()
	if err != nil {
		return err
	}
	return writeJSON(path, receipt, 0o600)
}

type triggerDropGuard struct {
	required bool
	staged   string
	manifest triggerDropManifest
}

func fullHex(s string, digits int) bool {
	return len(s) == digits && strings.Trim(s, "0123456789abcdef") == ""
}

func hashCoordinator(f *os.File) (string, error) {
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// planDatabase reads the verified stage. An unknown comparison cannot send the
// guarded migration through the ordinary fresh-dump fallback.
func (u *updater) planDatabase(p *part, candidate, staged string) (triggerDropGuard, error) {
	var guard triggerDropGuard
	manifest, err := readTriggerDropManifest(staged)
	if err != nil {
		return guard, err
	}
	plan, err := u.migrates(staged)
	if err != nil {
		if plan.triggerDrop || (manifest.GuardedTriggerDrop && !plan.triggerDropApplied) {
			return guard, fmt.Errorf("trigger drop migration comparison: %w", err)
		}
		log.Printf("%s: migration comparison failed, taking a full pre-deploy dump: %v", candidate, err)
		plan.mode = backupFresh
	}
	if manifest.GuardedTriggerDrop && !plan.triggerDropApplied && !plan.triggerDrop {
		return guard, errors.New("guarded trigger migration missing from staged migration list")
	}
	if plan.triggerDrop {
		guard = triggerDropGuard{required: true, staged: staged, manifest: manifest}
		if _, err := guard.check(u, p, candidate, false); err != nil {
			return guard, err
		}
	}
	return guard, u.prepareDatabase(candidate, plan.mode)
}

func (guard triggerDropGuard) check(u *updater, p *part, candidate string, prepared bool) (triggerDropRollback, error) {
	// Return the exact rollback target so the guarded switch can write it to previous.
	target, err := p.r.Readlink("current")
	if err != nil || !verRe.MatchString(target) {
		return triggerDropRollback{}, errors.New("trigger drop requires a known coordinator rollback release")
	}
	return guard.checkPair(u, p, candidate, target, prepared)
}

func (guard triggerDropGuard) checkPair(u *updater, p *part, candidate, target string, prepared bool) (checked triggerDropRollback, err error) {
	if !slices.Contains(guard.manifest.CheckedWith, target) {
		return checked, fmt.Errorf("trigger drop rollback release %s is outside checkedWith for %s", target, candidate)
	}
	proof, err := u.triggerDropProof()
	if err != nil {
		return checked, fmt.Errorf("trigger drop exact-pair proof: %w", err)
	}
	if proof.Evidence == "" || !fullHex(proof.EvidenceSHA256, 64) {
		return checked, errors.New("trigger drop exact-pair proof requires a retained evidence reference and SHA-256")
	}
	data, err := p.r.ReadFile(target + "/release.json")
	if err != nil {
		return checked, err
	}
	var rollback triggerDropManifest
	if err := json.Unmarshal(data, &rollback); err != nil {
		return checked, err
	}
	if rollback.Version != target || proof.Rollback.Version != target || !fullHex(rollback.Commit, 40) ||
		proof.Rollback.Commit != rollback.Commit || guard.manifest.Version != candidate ||
		proof.Candidate.Version != candidate || !fullHex(guard.manifest.Commit, 40) ||
		proof.Candidate.Commit != guard.manifest.Commit {
		return checked, errors.New("trigger drop exact-pair proof does not match release identities")
	}
	old, err := p.r.Open(target + "/fleet-coordinator")
	if err != nil {
		return checked, err
	}
	oldDigest, err := hashCoordinator(old)
	if err != nil {
		return checked, err
	}
	if oldDigest != proof.Rollback.CoordinatorSHA256 {
		return checked, errors.New("trigger drop exact-pair proof does not match rollback coordinator SHA-256")
	}
	var next *os.File
	if prepared {
		next, err = p.r.Open(candidate + "/fleet-coordinator")
	} else {
		next, err = os.Open(filepath.Join(guard.staged, "fleet-coordinator"))
	}
	if err != nil {
		return checked, err
	}
	nextDigest, err := hashCoordinator(next)
	if err != nil {
		return checked, err
	}
	if nextDigest != proof.Candidate.CoordinatorSHA256 {
		return checked, errors.New("trigger drop exact-pair proof does not match candidate coordinator SHA-256")
	}
	if recentVerifiedDump(u.backupDir, candidate, u.now()) == "" {
		return checked, errors.New("trigger drop requires a full restore-tested PostgreSQL archive no older than 24 hours")
	}
	return triggerDropRollback{Candidate: proof.Candidate, Rollback: proof.Rollback, RollbackGuarded: &rollback.GuardedTriggerDrop}, nil
}

// checkRestart revalidates a guarded release already linked as current. The
// installed tree may be all that remains after interruption. Run under the
// releases lock, after drain, before restarting the guarded coordinator.
func (guard triggerDropGuard) checkRestart(u *updater, p *part, candidate string) error {
	applied, err := triggerDropApplied(u.restartLedger)
	if err != nil {
		return err
	}
	if !applied {
		rollback, err := p.r.Readlink("previous")
		if err != nil || !verRe.MatchString(rollback) || rollback == candidate {
			return errors.New("trigger drop requires a known coordinator rollback release")
		}
		if _, err := guard.checkPair(u, p, candidate, rollback, true); err != nil {
			return err
		}
		if previous, err := p.r.Readlink("previous"); err != nil || previous != rollback {
			return errors.New("trigger drop rollback release changed after verification")
		}
	}
	if current, err := p.r.Readlink("current"); err != nil || current != candidate {
		return errors.New("guarded coordinator release is no longer current")
	}
	return nil
}

// rollbackTarget trusts the retained switch receipt only to start an unguarded
// rollback. With an unknown ledger a guarded previous release could run DROP.
func (guard triggerDropGuard) rollbackTarget(u *updater, p *part, candidate string) (string, error) {
	path, err := u.triggerDropRollbackPath()
	if err != nil {
		return "", err
	}
	var receipt triggerDropRollback
	if err := readTriggerDropState(path, uint32(os.Geteuid()), &receipt); err != nil {
		return "", fmt.Errorf("cannot read checked rollback receipt: %w", err)
	}
	target := receipt.Rollback.Version
	if receipt.Candidate.Version != candidate || receipt.Candidate.Commit != guard.manifest.Commit ||
		!verRe.MatchString(target) || target == candidate || !slices.Contains(guard.manifest.CheckedWith, target) ||
		receipt.RollbackGuarded == nil || *receipt.RollbackGuarded {
		return "", errors.New("checked rollback receipt does not identify an unguarded release for current")
	}
	for index, identity := range []triggerDropIdentity{receipt.Candidate, receipt.Rollback} {
		if !fullHex(identity.Commit, 40) || !fullHex(identity.CoordinatorSHA256, 64) {
			return "", errors.New("invalid checked rollback identity")
		}
		data, err := p.r.ReadFile(identity.Version + "/release.json")
		if err != nil {
			return "", err
		}
		var manifest triggerDropManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return "", err
		}
		isCandidate := index == 0
		if manifest.Version != identity.Version || manifest.Commit != identity.Commit ||
			manifest.GuardedTriggerDrop != isCandidate || (isCandidate && !slices.Contains(manifest.CheckedWith, target)) {
			return "", fmt.Errorf("checked coordinator manifest changed for %s", identity.Version)
		}
		binary, err := p.r.Open(identity.Version + "/fleet-coordinator")
		if err != nil {
			return "", err
		}
		digest, err := hashCoordinator(binary)
		if err != nil {
			return "", err
		}
		if digest != identity.CoordinatorSHA256 {
			return "", fmt.Errorf("checked coordinator SHA-256 changed for %s", identity.Version)
		}
	}
	if err := checkTriggerDropRollbackLinks(p.r, candidate, target); err != nil {
		return "", err
	}
	return target, nil
}

func checkTriggerDropRollbackLinks(root *os.Root, candidate, target string) error {
	if current, err := root.Readlink("current"); err != nil || current != candidate {
		return errors.New("guarded coordinator release is no longer current")
	}
	if previous, err := root.Readlink("previous"); err != nil || previous != target {
		return errors.New("checked rollback release is no longer previous")
	}
	return nil
}
