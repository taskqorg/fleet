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
)

const triggerDropProofPath = "/var/lib/fleet-update/trigger-drop-proof.json"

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
		"-h", "/var/run/postgresql", "-p", "5432", "-U", "fleet", "-d", "fleet",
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

func readTriggerDropProof() (triggerDropProof, error) {
	var proof triggerDropProof
	f, err := os.OpenFile(triggerDropProofPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return proof, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return proof, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Sys().(*syscall.Stat_t).Uid != 0 ||
		info.Size() > 16*1024 {
		return proof, errors.New("invalid trigger drop proof file")
	}
	data, err := io.ReadAll(io.LimitReader(f, 16*1024))
	if err != nil {
		return proof, err
	}
	err = json.Unmarshal(data, &proof)
	return proof, err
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

func (guard triggerDropGuard) check(u *updater, p *part, candidate string, prepared bool) (string, error) {
	// Return the exact rollback target so the guarded switch can write it to previous.
	target, err := p.r.Readlink("current")
	if err != nil || !verRe.MatchString(target) {
		return "", errors.New("trigger drop requires a known coordinator rollback release")
	}
	if err := guard.checkPair(u, p, candidate, target, prepared); err != nil {
		return "", err
	}
	return target, nil
}

func (guard triggerDropGuard) checkPair(u *updater, p *part, candidate, target string, prepared bool) error {
	if !slices.Contains(guard.manifest.CheckedWith, target) {
		return fmt.Errorf("trigger drop rollback release %s is outside checkedWith for %s", target, candidate)
	}
	proof, err := u.triggerDropProof()
	if err != nil {
		return fmt.Errorf("trigger drop exact-pair proof: %w", err)
	}
	if proof.Evidence == "" || !fullHex(proof.EvidenceSHA256, 64) {
		return errors.New("trigger drop exact-pair proof requires a retained evidence reference and SHA-256")
	}
	data, err := p.r.ReadFile(target + "/release.json")
	if err != nil {
		return err
	}
	var rollback triggerDropManifest
	if err := json.Unmarshal(data, &rollback); err != nil {
		return err
	}
	if rollback.Version != target || proof.Rollback.Version != target || !fullHex(rollback.Commit, 40) ||
		proof.Rollback.Commit != rollback.Commit || guard.manifest.Version != candidate ||
		proof.Candidate.Version != candidate || !fullHex(guard.manifest.Commit, 40) ||
		proof.Candidate.Commit != guard.manifest.Commit {
		return errors.New("trigger drop exact-pair proof does not match release identities")
	}
	old, err := p.r.Open(target + "/fleet-coordinator")
	if err != nil {
		return err
	}
	oldDigest, err := hashCoordinator(old)
	if err != nil {
		return err
	}
	if oldDigest != proof.Rollback.CoordinatorSHA256 {
		return errors.New("trigger drop exact-pair proof does not match rollback coordinator SHA-256")
	}
	var next *os.File
	if prepared {
		next, err = p.r.Open(candidate + "/fleet-coordinator")
	} else {
		next, err = os.Open(filepath.Join(guard.staged, "fleet-coordinator"))
	}
	if err != nil {
		return err
	}
	nextDigest, err := hashCoordinator(next)
	if err != nil {
		return err
	}
	if nextDigest != proof.Candidate.CoordinatorSHA256 {
		return errors.New("trigger drop exact-pair proof does not match candidate coordinator SHA-256")
	}
	if recentVerifiedDump(u.backupDir, candidate, u.now()) == "" {
		return errors.New("trigger drop requires a full restore-tested PostgreSQL archive no older than 24 hours")
	}
	return nil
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
		if err := guard.checkPair(u, p, candidate, rollback, true); err != nil {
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
