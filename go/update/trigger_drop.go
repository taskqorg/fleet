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
	Backup         triggerDropBackup
}

func (proof triggerDropProof) seal() string {
	data, _ := json.Marshal(proof) // the proof contains only JSON scalars and structs
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// triggerDropRollback is an updater receipt, not authority to start Candidate.
// It survives expiry or removal of the proof used to permit the switch.
type triggerDropRollback struct {
	Candidate            triggerDropIdentity
	Rollback             triggerDropIdentity
	RollbackGuarded      *bool
	AppliedBeforeSwitch  bool   `json:",omitempty"`
	CandidateStartFenced bool   `json:",omitempty"`
	RollbackStartFenced  bool   `json:",omitempty"`
	ProofSeal            string `json:",omitempty"`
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

func (u *updater) readTriggerDropRollback() (triggerDropRollback, error) {
	var receipt triggerDropRollback
	path, err := u.triggerDropRollbackPath()
	if err == nil {
		err = readTriggerDropState(path, uint32(os.Geteuid()), &receipt)
	}
	return receipt, err
}

type triggerDropGuard struct {
	required     bool
	applied      bool
	staged       string
	stagedDigest string
	proofSeal    string
	manifest     triggerDropManifest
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
		checked, err := guard.check(u, p, candidate, false)
		if err != nil {
			return guard, err
		}
		guard.proofSeal = checked.ProofSeal
		if plan.mode == backupMayReuse {
			archive := filepath.Join(triggerDropBackupDir, triggerDropBackupName)
			return guard, u.backupReport("pre-deploy-reuse", "ok", "release="+candidate+" archive="+archive)
		}
	} else if manifest.GuardedTriggerDrop && plan.triggerDropApplied {
		binary, err := os.Open(filepath.Join(staged, "fleet-coordinator"))
		if err != nil {
			return guard, err
		}
		digest, err := hashCoordinator(binary)
		if err != nil {
			return guard, err
		}
		guard = triggerDropGuard{applied: true, stagedDigest: digest, manifest: manifest}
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
	proof, err := u.triggerDropProof()
	if err != nil {
		return checked, fmt.Errorf("trigger drop exact-pair proof: %w", err)
	}
	return guard.checkPairProof(u, p, candidate, target, prepared, proof)
}

func (guard triggerDropGuard) checkPairProof(u *updater, p *part, candidate, target string, prepared bool, proof triggerDropProof) (checked triggerDropRollback, err error) {
	if !slices.Contains(guard.manifest.CheckedWith, target) {
		return checked, fmt.Errorf("trigger drop rollback release %s is outside checkedWith for %s", target, candidate)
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
	seal := proof.seal()
	if guard.proofSeal != "" && guard.proofSeal != seal {
		return checked, errors.New("trigger drop backup changed or exact-pair proof changed during the guarded switch")
	}
	if _, err := u.triggerDropRestoreExpiry(proof.Backup, !prepared); err != nil {
		return checked, err
	}
	currentSource, err := u.triggerDropBackupSource()
	if err != nil || currentSource != proof.Backup.Source {
		return checked, errors.New("trigger drop backup source does not match the current local PostgreSQL cluster")
	}
	return triggerDropRollback{Candidate: proof.Candidate, Rollback: proof.Rollback, RollbackGuarded: &rollback.GuardedTriggerDrop,
		CandidateStartFenced: guard.manifest.GuardedTriggerDrop, ProofSeal: seal}, nil
}

func (u *updater) checkSwitchedTriggerDropProof(checked triggerDropRollback) error {
	saved, err := u.readTriggerDropRollback()
	if err != nil || saved.AppliedBeforeSwitch || checked.ProofSeal == "" || saved.ProofSeal != checked.ProofSeal ||
		saved.Candidate != checked.Candidate || saved.Rollback != checked.Rollback {
		return errors.New("trigger drop backup does not match the checked switch receipt")
	}
	return nil
}

// An ordinary update after the DROP retains its exact pair for failure recovery.
// The first-start fence and signed marker shipped together. Only this updater's
// prior receipt can attest that a currently installed guarded rollback has it.
func (guard triggerDropGuard) checkAppliedSwitch(u *updater, p *part, candidate string) (triggerDropRollback, error) {
	var receipt triggerDropRollback
	if err := requireAppliedTriggerDrop(u.restartLedger); err != nil {
		return receipt, err
	}
	next, nextManifest, err := triggerDropReleaseIdentity(p.r, candidate, true)
	if err != nil {
		return receipt, err
	}
	if !nextManifest.GuardedTriggerDrop || next.Commit != guard.manifest.Commit || guard.manifest.Version != candidate ||
		next.CoordinatorSHA256 != guard.stagedDigest {
		return receipt, errors.New("applied trigger drop candidate does not match its verified release")
	}
	receipt = triggerDropRollback{Candidate: next, AppliedBeforeSwitch: true, CandidateStartFenced: true}
	target, err := p.r.Readlink("current")
	if errors.Is(err, fs.ErrNotExist) {
		return receipt, nil // a first install has no ordinary rollback pair
	}
	if err != nil || target == candidate || !verRe.MatchString(target) {
		return receipt, errors.New("applied trigger drop update requires a known coordinator rollback release")
	}
	old, oldManifest, err := triggerDropReleaseIdentity(p.r, target, true)
	if err != nil {
		return receipt, err
	}
	receipt.Rollback, receipt.RollbackGuarded = old, &oldManifest.GuardedTriggerDrop
	if oldManifest.GuardedTriggerDrop {
		prior, err := u.readTriggerDropRollback()
		receipt.RollbackStartFenced = err == nil && (prior.Candidate == old && prior.CandidateStartFenced ||
			prior.Rollback == old && prior.AppliedBeforeSwitch && prior.RollbackStartFenced)
	}
	return receipt, nil
}

func triggerDropReleaseIdentity(root *os.Root, version string, capturing bool) (triggerDropIdentity, triggerDropManifest, error) {
	var identity triggerDropIdentity
	var manifest triggerDropManifest
	if !verRe.MatchString(version) {
		return identity, manifest, errors.New("invalid checked coordinator version")
	}
	release, err := root.OpenRoot(version)
	if err != nil {
		return identity, manifest, err
	}
	defer release.Close()
	if capturing {
		// Capture ordinary releases only from the updater-owned installed tree.
		// On recovery the root receipt already pins the exact manifest and digest.
		for _, name := range []string{".", "release.json", "fleet-coordinator"} {
			fi, err := release.Lstat(name)
			if err != nil {
				return identity, manifest, err
			}
			if !(name == "." && fi.IsDir() || fi.Mode().IsRegular()) || fi.Mode().Perm()&0o022 != 0 ||
				fi.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
				return identity, manifest, fmt.Errorf("untrusted installed coordinator release path: %s/%s", version, name)
			}
		}
	}
	data, err := release.ReadFile("release.json")
	if err != nil {
		return identity, manifest, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return identity, manifest, err
	}
	if manifest.Version != version || !fullHex(manifest.Commit, 40) {
		return identity, manifest, fmt.Errorf("invalid checked coordinator manifest for %s", version)
	}
	binary, err := release.Open("fleet-coordinator")
	if err != nil {
		return identity, manifest, err
	}
	digest, err := hashCoordinator(binary)
	return triggerDropIdentity{Version: version, Commit: manifest.Commit, CoordinatorSHA256: digest}, manifest, err
}

// checkRestart revalidates a guarded release already linked as current. The
// installed tree may be all that remains after interruption. Run under the
// releases lock, after drain, before restarting the guarded coordinator.
func (guard triggerDropGuard) checkRestart(u *updater, p *part, candidate string) (pending bool, err error) {
	applied, err := triggerDropApplied(u.restartLedger)
	if err != nil {
		return false, err
	}
	if !applied {
		rollback, err := p.r.Readlink("previous")
		if err != nil || !verRe.MatchString(rollback) || rollback == candidate {
			return true, errors.New("trigger drop requires a known coordinator rollback release")
		}
		checked, err := guard.checkPair(u, p, candidate, rollback, true)
		if err != nil {
			return true, err
		}
		if err := u.checkSwitchedTriggerDropProof(checked); err != nil {
			return true, err
		}
		if previous, err := p.r.Readlink("previous"); err != nil || previous != rollback {
			return true, errors.New("trigger drop rollback release changed after verification")
		}
	}
	if current, err := p.r.Readlink("current"); err != nil || current != candidate {
		return !applied, errors.New("guarded coordinator release is no longer current")
	}
	return !applied, nil
}

var errRollbackNeedsAppliedLedger = errors.New("applied trigger drop rollback has no checked first-start fence for previous")

// A guarded previous needs either a fresh applied read or an already applied
// switch with proof that its exact executable fails closed without approval.
func (guard triggerDropGuard) rollbackTarget(u *updater, p *part, candidate string, ledgerApplied bool) (triggerDropRollback, error) {
	receipt, err := u.readTriggerDropRollback()
	if err != nil {
		return receipt, fmt.Errorf("cannot read checked rollback receipt: %w", err)
	}
	target := receipt.Rollback.Version
	if receipt.Candidate.Version != candidate || receipt.Candidate.Commit != guard.manifest.Commit ||
		target == candidate || receipt.RollbackGuarded == nil {
		return receipt, errors.New("checked rollback receipt does not identify previous for current")
	}
	guardedPrevious := *receipt.RollbackGuarded
	if receipt.AppliedBeforeSwitch {
		if !receipt.CandidateStartFenced {
			return receipt, errors.New("applied trigger drop rollback has no checked first-start fence for previous")
		}
	} else if !slices.Contains(guard.manifest.CheckedWith, target) {
		return receipt, errors.New("checked rollback receipt does not identify a checked release for current")
	}
	manifest, err := verifyTriggerDropReleaseIdentity(p.r, receipt.Candidate, true)
	if err != nil {
		return receipt, err
	}
	if !receipt.AppliedBeforeSwitch && !slices.Contains(manifest.CheckedWith, target) {
		return receipt, errors.New("checked coordinator rollback changed in the manifest")
	}
	if _, err := verifyTriggerDropReleaseIdentity(p.r, receipt.Rollback, guardedPrevious); err != nil {
		return receipt, err
	}
	if err := checkTriggerDropRollbackLinks(p.r, candidate, target); err != nil {
		return receipt, err
	}
	if guardedPrevious && !ledgerApplied && (!receipt.AppliedBeforeSwitch || !receipt.RollbackStartFenced) {
		return receipt, errRollbackNeedsAppliedLedger
	}
	return receipt, nil
}

func verifyTriggerDropReleaseIdentity(root *os.Root, expected triggerDropIdentity, guarded bool) (triggerDropManifest, error) {
	if !verRe.MatchString(expected.Version) || !fullHex(expected.Commit, 40) || !fullHex(expected.CoordinatorSHA256, 64) {
		return triggerDropManifest{}, errors.New("invalid checked rollback identity")
	}
	actual, manifest, err := triggerDropReleaseIdentity(root, expected.Version, false)
	if err != nil {
		return manifest, err
	}
	if actual.Commit != expected.Commit || manifest.GuardedTriggerDrop != guarded {
		return manifest, fmt.Errorf("checked coordinator manifest changed for %s", expected.Version)
	}
	if actual.CoordinatorSHA256 != expected.CoordinatorSHA256 {
		return manifest, fmt.Errorf("checked coordinator SHA-256 changed for %s", expected.Version)
	}
	return manifest, nil
}

// An interrupted applied rollback may already point current at previous. The
// refusal was saved before relinking. Only finish that same no-approval start.
func (u *updater) resumingAppliedRollback(p *part, version string) (bool, error) {
	if previous, err := p.r.Readlink("previous"); err != nil || previous != version {
		return false, nil
	}
	receipt, err := u.readTriggerDropRollback()
	if err != nil || !receipt.AppliedBeforeSwitch || receipt.Rollback.Version != version ||
		receipt.Candidate.Version == version || p.st.Refused[receipt.Candidate.Version] != "unhealthy" {
		return false, nil
	}
	if receipt.RollbackGuarded == nil || !*receipt.RollbackGuarded {
		return false, errors.New("interrupted trigger drop rollback has no checked first-start fence")
	}
	if _, err := verifyTriggerDropReleaseIdentity(p.r, receipt.Rollback, true); err != nil {
		return false, err
	}
	if !receipt.CandidateStartFenced || !receipt.RollbackStartFenced {
		// A fresh applied ledger can admit the ordinary guarded path. Missing
		// prior fence proof cannot bypass that check on the next timer pass.
		return false, nil
	}
	return true, checkTriggerDropRollbackLinks(p.r, version, version)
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
