// fleet-update: installs a newer Fleet release on this host by itself, one run per call; a systemd timer or a launchd
// agent repeats it, every 10 seconds on PDS18 and every 5 minutes on executors (docs/designs/fleet-self-update.md, section 3).
//
//	fleet-update pds18      root on PDS18: coordinator side, then the PDS18 executor
//	fleet-update executor   the executor service user on every other host
//	fleet-update idle <command>   runs the command while this user's executor is idle and admits no start
//	fleet-update selftest
package main

import (
	"context"
	"time"

	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
	"fleet/updatedrain"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// version is set at build time with -ldflags "-X main.version=<version>".
var version = "dev"

// releaseKey is the Ed25519 public key whose private half signs SHA256SUMS in .github/workflows/release.yml
// (GitHub Actions secret FLEET_RELEASE_KEY, environment "release").
const releaseKey = "eT+0MVUmjUvvItJGhR3rUqW5PBzvE8QbD9Uq/wjAHlQ="

const releasesURL = "https://github.com/taskqorg/fleet/releases"

const pdsCoordinatorReleases = "/home/fleet/releases"
const pds18UpdaterExecutable = "/opt/fleet/update/fleet-update"

// pdsExecutorData is the data directory of PDS18's executor (FLEET_DATA_DIR in its env file): its real path, so that
// it does not depend on a link at the default path, which the install-path guard refuses.
const pdsExecutorData = "/home/fleet-agent/data/executor-pds18"

const repoURL = "https://github.com/taskqorg/fleet.git"

func main() {
	log.SetFlags(0)
	// Unexpected errors and panics go to Bugsink (docs/designs/fleet-error-tracking.md), as in the coordinator.
	host, _ := os.Hostname()
	obs.Main("fleet-update", version)
	if err := errtrack.Start(errtrack.DSN(), "fleet-update", host, version); err != nil {
		log.Print("fleet-update: error tracking off: ", err)
	}
	defer func() {
		if p := recover(); p != nil {
			errtrack.Panic(p, map[string]string{"span": "main"})
			panic(p)
		}
	}()
	command := ""
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	finish := func(error) {}
	done := func() {}
	if command != "selftest" {
		done = spanDestination(command)
		name := "unknown" // never the raw argument
		if slices.Contains([]string{"install-local", "verify-guarded-rollback", "stage-candidate", "replay-executor", "pds18", "executor", "backup-postgres", "prove-postgres-backup", "prove-pre-deploy-backup", "prepare-trigger-drop-backup"}, command) {
			name = command
		}
		finish = obs.Root("update." + name)
	}
	err := run(os.Args[1:])
	if errors.Is(err, updatedrain.ErrBusy) {
		finish(nil) // a wait to try again
	} else {
		finish(err)
	}
	done()
	if err != nil {
		// ErrBusy: `idle` found running work and did not run its command. It is a wait to try again, not a fault.
		// The timed runs record the same wait as a pending result and do not come here.
		if !errors.Is(err, updatedrain.ErrBusy) {
			errtrack.Capture(err, map[string]string{"span": "main"})
			errtrack.Flush(2 * time.Second)
		}
		log.Print("fleet-update: ", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "replay-executor" {
		return replayExecutor(args[1:])
	}
	const usage = "usage: fleet-update pds18 | executor | idle <command> | backup-postgres | prove-postgres-backup | prove-pre-deploy-backup | prepare-trigger-drop-backup | selftest | install-local <verified-stage> <releases> | verify-guarded-rollback <version> | stage-candidate <kind> <name> <candidates> <asset json> | replay-executor <verify-artifact|startup|disposable> <vTAG> <commit> <linux|win32>"
	if len(args) == 2 && args[0] == "verify-guarded-rollback" && runtime.GOOS == "linux" {
		root, err := os.OpenRoot("/proc/self/fd/9")
		if err != nil {
			return fmt.Errorf("guarded rollback requires the inherited releases directory: %w", err)
		}
		defer root.Close()
		unlock, ok, err := flock(os.NewFile(9, "inherited releases lock"))
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("guarded rollback requires the existing releases lock")
		}
		defer unlock()
		pds, err := isPDSCoordinatorRoot(root)
		if err != nil {
			return err
		}
		if !pds {
			return errors.New("guarded rollback requires the coordinator releases directory")
		}
		return verifyGuardedRollback(root, args[1], readManualTriggerDrop)
	}
	if len(args) > 1 && args[0] == "idle" {
		home, _ := os.UserHomeDir()
		release, err := updatedrain.Begin(home, "executor", false) // the lease an update restart holds
		if err != nil {
			return err
		}
		defer release()
		return command(args[1:]...)()
	}
	if len(args) != 1 && (len(args) != 3 || args[0] != "install-local") && (len(args) != 5 || args[0] != "stage-candidate") {
		return errors.New(usage)
	}
	key, err := publicKey()
	if err != nil {
		return err
	}
	u := newUpdater(key)
	switch args[0] {
	case "install-local":
		if len(args) != 3 {
			return errors.New(usage)
		}
		root, err := openReleases(args[2])
		if err != nil {
			return err
		}
		defer root.Close()
		unlock, ok, err := lockReleases(root)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("another Fleet installer is active")
		}
		defer unlock()
		manifest, err := readTriggerDropManifest(args[1])
		if err != nil {
			return err
		}
		ver := manifest.Version
		if !verRe.MatchString(ver) {
			return errors.New("invalid staged release version")
		}
		p := &part{r: root, root: args[2], stage: args[2]}
		coordinatorRoot := filepath.Clean(args[2]) == pdsCoordinatorReleases
		if manifest.GuardedTriggerDrop {
			coordinatorRoot, err = isPDSCoordinatorRoot(root)
			if err != nil {
				return err
			}
			if coordinatorRoot {
				if err := requireAppliedTriggerDrop(readManualTriggerDrop); err != nil {
					return err
				}
			}
		}
		if !coordinatorRoot {
			if err := stepSpan("harnesses", ver, func() error { return u.prepareHarnesses(p, args[1]) }); err != nil {
				return err
			}
		}
		return stepSpan("install", ver, func() error { return u.install(p, ver, args[1]) })
	case "stage-candidate":
		path, err := u.stageCandidate(args[1], args[2], args[3], []byte(args[4]))
		if err != nil {
			return err
		}
		fmt.Println(path)
		return nil
	case "selftest":
		fmt.Printf("fleet-update %s: selftest ok\n", version)
		return nil
	case "pds18":
		return u.runPDS18()
	case "executor":
		return u.runExecutor()
	case "backup-postgres":
		return backupPostgres("dump")
	case "prove-postgres-backup":
		return backupPostgres("prove")
	case "prepare-trigger-drop-backup":
		return prepareTriggerDropBackup()
	case "prove-pre-deploy-backup":
		return provePredeployDumps(filepath.Join(backupRoot, "pre-deploy"), postgresBackupLock, restoreDump, reportBackup)
	}
	return errors.New(usage)
}

func publicKey() (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(releaseKey)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("compiled-in release key is not an Ed25519 public key")
	}
	return b, nil
}

// executorDataDir is the executor's data directory: FLEET_DATA_DIR, else the release default (section 5).
func executorDataDir() string {
	if d := os.Getenv("FLEET_DATA_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Fleet", "executor")
	}
	return filepath.Join(home, ".local", "state", "fleet", "executor")
}

func (u *updater) runExecutor() error {
	home, _ := os.UserHomeDir()
	s := filepath.Join(executorDataDir(), "update")
	if err := os.MkdirAll(s, 0o700); err != nil {
		return err
	}
	unlock, ok, err := lock(filepath.Join(s, "update.lock"))
	if err != nil || !ok {
		return err
	}
	defer unlock()
	stateFile := filepath.Join(s, "update-state.json")
	st := &State{}
	readJSON(stateFile, st)
	signal := filepath.Join(s, "update.json")
	restart := []string{"systemctl", "--user", "restart", "fleet-executor"}
	if runtime.GOOS == "darwin" {
		restart = []string{"launchctl", "kickstart", "-k", "gui/" + strconv.Itoa(os.Getuid()) + "/com.ufobe.fleet-executor"}
	}
	root := filepath.Join(home, "releases")
	r, err := openReleases(root)
	if err != nil {
		return err
	}
	defer r.Close()
	p := &part{r: r, name: "executor", root: root, stage: root, dataDir: executorDataDir(), drainHome: home, selfExec: true, bins: []string{"fleet-executor", "fleet-update"},
		restart: command(restart...), executorSignal: signal, st: st}
	var in signalFile
	if !readUpdateSignal(signal, &in) {
		log.Print("no update.json yet: the executor has not polled")
		return nil
	}
	if res := u.cycle(p, in.AutoUpdate, func() string { return str(in.Target) }); res != nil {
		st.Last = res
		return writeJSON(stateFile, st, 0o600)
	}
	return nil
}

func (u *updater) runPDS18() error {
	const s, coordRoot, execRoot = "/var/lib/fleet-update", pdsCoordinatorReleases, "/opt/fleet-agent/releases"
	if err := os.MkdirAll(s, 0o755); err != nil {
		return err
	}
	unlock, ok, err := lock(filepath.Join(s, "update.lock"))
	if err != nil || !ok {
		return err
	}
	defer unlock()
	installPostgresBackup()
	if err := installFleetBackup("/home/fleet"); err != nil {
		log.Print("refresh fleet-backup script: ", err)
	}
	u.cacheDir = s
	stateFile := filepath.Join(s, "pds18-state.json")
	var st contract.Pds18StateFile
	readJSON(stateFile, &st)
	const execSignal = pdsExecutorData + "/update/update.json"
	var sig signalFile
	hostChanged := false
	if readUpdateSignal(execSignal, &sig) && sig.HostId != "" && sig.HostId != str(st.HostId) {
		st.HostId, hostChanged = &sig.HostId, true // the coordinator shows these results on that host's row
	}
	defer func() {
		ver := ""
		known := filepath.Join(s, "deployed-version")
		if st.Coordinator.Last != nil && st.Coordinator.Last.State == "ok" {
			ver = st.Coordinator.Last.Version
			if b, _ := os.ReadFile(known); strings.TrimSpace(string(b)) != ver && verRe.MatchString(ver) {
				if err := os.WriteFile(known, []byte(ver+"\n"), 0o644); err != nil {
					log.Print("record deployed version: ", err)
				}
			}
		} else if b, err := os.ReadFile(known); err == nil {
			// A refused or failed later release leaves the last successfully deployed one in place.
			ver = strings.TrimSpace(string(b))
		}
	}()
	stage := filepath.Join(s, "stage")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	// Keep verified <ver>.tmp dirs across 10s ticks while PDS18's executor drains, cleaning incomplete temp leftovers.
	if entries, err := os.ReadDir(stage); err == nil {
		for _, e := range entries {
			if n := e.Name(); strings.HasSuffix(n, ".part") || strings.HasSuffix(n, ".tgz") || strings.HasPrefix(n, "cli-") {
				os.RemoveAll(filepath.Join(stage, n))
			}
		}
	}
	coordR, err := openReleases(coordRoot)
	if err != nil {
		return err
	}
	defer coordR.Close()
	execR, err := openReleases(execRoot)
	if err != nil {
		return err
	}
	defer execR.Close()
	var healthy []string
	for _, link := range []string{"current", "previous"} {
		if _, err := coordR.Stat(link + "/healthy"); err == nil {
			if version := rootVersion(coordR, link); verRe.MatchString(version) {
				healthy = append(healthy, version)
			}
		}
	}
	var freed int64
	err = stepSpan("retention", "", func() (err error) {
		freed, err = pruneDumps(filepath.Join(backupRoot, "pre-deploy"), &st.Coordinator, healthy...)
		recordFreed(freed)
		return err
	})
	if freed > 0 || err != nil {
		status := "ok"
		if err != nil {
			status = "failed"
			log.Printf("pre-deploy retention: %v", err)
		}
		detail := fmt.Sprintf("pruned_allocated_bytes=%d", freed)
		log.Printf("pre-deploy retention: %s", detail)
		if err := reportBackup("pre-deploy-retention", status, detail); err != nil {
			log.Printf("report pre-deploy retention: %v", err)
		}
	}
	if err := watchPredeployProofs(filepath.Join(backupRoot, "pre-deploy"), time.Now(), startPredeployProof, reportBackup); err != nil {
		log.Printf("pre-deploy restore check: %v", err)
	}
	save := func() error { return writeJSON(stateFile, st, 0o644) }
	coord := &part{r: coordR, name: "coordinator", root: coordRoot, stage: stage, dump: true, guardFirstStart: true, app: "dist/app", uiPool: "/home/fleet/ui",
		bins: []string{"fleet-coordinator", "fleet-gateway", "fleet-executor", "fleet-update"}, drainHome: "/home/fleet",
		restart: restartPDS18Coordinator, coordinatorHealth: u.coordinatorHealth, saveState: save, st: &st.Coordinator}
	exec := &part{r: execR, name: "executor", root: execRoot, stage: stage, dataDir: pdsExecutorData, drainHome: "/home/fleet-agent", selfExec: true, bins: []string{"fleet-executor"},
		restart:        command("systemctl", "--user", "-M", "fleet-agent@", "restart", "fleet-executor"),
		executorSignal: execSignal, st: &st.Executor}
	// The host's autoUpdate holds its executor only. The coordinator side (coordinator, gateway, guard, UI) serves every
	// host, so a hold on PDS18's work host must not freeze it: 2026-11-26 a hold set to let pds18-native's executor take
	// work kept a coordinator fix from the hosts that needed it. FLEET_RELEASE_PAUSE stops new releases for all.
	_, autoUpdate := u.coordinatorSelf()
	updaterReplaced := false
	if r := u.cycle(coord, "on", u.latest); r != nil {
		coord.st.Last = r
		if err := save(); err != nil {
			return err
		}
		// From the root-owned stage, never from /home/fleet; a resumed check (no stage this run) leaves the copy as is.
		if src := filepath.Join(stage, r.Version+".tmp", "fleet-update"); r.State == "ok" && exists(src) {
			if err := installUpdater(src, pds18UpdaterExecutable); err != nil {
				log.Print("copy fleet-update to /opt/fleet/update: ", err)
			} else {
				updaterReplaced = true
			}
		}
	}
	// Only here, never inside the coordinator's restart, retries or rollback: the gateway follows a healthy release.
	if err := pds18Gateway().reconcile(); err != nil {
		log.Print("gateway: ", err)
		errtrack.Capture(err, map[string]string{"span": "gateway-handoff"})
	}
	// UI state is independent; native rollout and discovery retain their own versions.
	backend, _ := u.coordinatorSelf()
	if err := stepSpan("ui", "", func() error {
		return u.cycleUI(backend, "on", "/home/fleet/ui", stage, filepath.Join(s, "ui-state.json"))
	}); err != nil {
		log.Print(err)
	}
	// The PDS18 executor follows the coordinator's offer to it (the target in its update.json), in the same run: the
	// coordinator offers only a healthy release, and none when the release leaves the executor unchanged or a normal
	// change waits for an idle executor (release pacing, docs/designs/fleet-host-updates.md section 7).
	offered := func() string {
		var s signalFile
		if !readUpdateSignal(execSignal, &s) {
			return ""
		}
		return str(s.Target)
	}
	if r := u.cycle(exec, autoUpdate, offered); r != nil {
		exec.st.Last = r
		hostChanged = true
	}
	pruneStage(stage, offered())
	if hostChanged {
		if err := save(); err != nil {
			return err
		}
	}
	if err := stepSpan("publisher", "", func() error { return reconcilePublisher(context.Background(), execR) }); err != nil {
		return err
	}
	recordPDS18UpdaterDigest(updaterReplaced)
	return nil
}

type coordinatorRestartFailure contract.CoordinatorFailureStage

func (s coordinatorRestartFailure) Error() string { return string(s) + " failed" }

func restartPDS18Coordinator() error {
	if err := obs.Command("systemctl", "--user", "-M", "fleet@", "restart", "fleet").Run(); err != nil {
		return coordinatorRestartFailure(contract.CoordinatorFailureStageCoordinatorRestart)
	}
	if err := obs.Command("systemctl", "--user", "-M", "fleet@", "restart", "fleet-access-guard").Run(); err != nil {
		return coordinatorRestartFailure(contract.CoordinatorFailureStageGatewayOriginGuardRestart)
	}
	return nil
}

// The systemd socket remains active across a publisher restart. A stopped service
// will load the current binary on demand, including after an executor rollback.
func reconcilePublisher(ctx context.Context, releases *os.Root) error {
	if _, err := releases.Stat("current/healthy"); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	const socket, service = "fleet-project-publisher.socket", "fleet-project-publisher.service"
	active, err := obs.Command("systemctl", "show", "--property=ActiveState", "--value", socket).Output()
	if err != nil {
		return fmt.Errorf("publisher socket state: %w", err)
	}
	if strings.TrimSpace(string(active)) != "active" {
		return nil
	}
	current, err := releases.Stat("current/fleet-executor")
	if err != nil {
		return fmt.Errorf("publisher release binary: %w", err)
	}
	matches := func(allowStopped bool) (bool, error) {
		out, err := obs.Command("systemctl", "show", "--property=MainPID", "--value", service).Output()
		if err != nil {
			return false, fmt.Errorf("publisher MainPID: %w", err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil || pid < 0 {
			return false, errors.New("invalid publisher MainPID")
		}
		if pid == 0 {
			if allowStopped {
				return true, nil // socket activation will use current
			}
			return false, errors.New("publisher restart has no live MainPID")
		}
		running, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
		if err != nil {
			return false, fmt.Errorf("publisher running binary: %w", err)
		}
		return os.SameFile(current, running), nil
	}
	ok, err := matches(true)
	if err != nil || ok {
		return err
	}
	if err := command("systemctl", "try-restart", service)(); err != nil {
		return err
	}
	if err := awaitPublisherMatch(ctx, func() (bool, error) { return matches(false) }, sleepContext); err != nil {
		return err
	}
	log.Print("publisher reconciled with the healthy executor release")
	return nil
}

const publisherMatchStep, publisherMatchBound = 200 * time.Millisecond, 5 * time.Second

// awaitPublisherMatch re-checks the restarted publisher for a bounded time: the unit is Type=simple, so try-restart
// returns after the fork and /proc/<MainPID>/exe names the old program until the new binary is exec'd. The wait
// ends at publisherMatchBound or at the caller's deadline, whichever comes first, and at once when ctx is cancelled.
func awaitPublisherMatch(ctx context.Context, matches func() (bool, error), wait func(context.Context, time.Duration) error) error {
	bound := publisherMatchBound
	if d, ok := ctx.Deadline(); ok {
		bound = min(bound, time.Until(d))
	}
	for waited := time.Duration(0); ; {
		ok, err := matches()
		if err != nil || ok {
			return err
		}
		if waited >= bound {
			return errors.New("publisher running binary still differs from the healthy executor release")
		}
		step := min(publisherMatchStep, bound-waited)
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("publisher running binary still differs from the healthy executor release: wait stopped: %w", err)
		}
		if err := wait(ctx, step); err != nil {
			return fmt.Errorf("publisher running binary still differs from the healthy executor release: wait stopped: %w", err)
		}
		waited += step
	}
}

// sleepContext pauses for d, or less when ctx ends first; it then returns ctx's error.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func pruneStage(stage, keepVer string) {
	entries, err := os.ReadDir(stage)
	if err != nil {
		return
	}
	keep := ""
	if keepVer != "" {
		keep = keepVer + ".tmp"
	}
	for _, e := range entries {
		if n := e.Name(); n != keep {
			os.RemoveAll(filepath.Join(stage, n))
		}
	}
}

// verifyGuardedRollback authorizes only the version selected under the releases-directory lock.
func verifyGuardedRollback(root *os.Root, expected string, readLedger func() ([]byte, error)) error {
	if !verRe.MatchString(expected) {
		return errors.New("invalid guarded rollback version")
	}
	target, err := root.Readlink("previous")
	if err != nil {
		return err
	}
	if target != expected {
		return errors.New("guarded rollback target changed")
	}
	data, err := root.ReadFile(target + "/release.json")
	if err != nil {
		return err
	}
	var manifest triggerDropManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	if !manifest.GuardedTriggerDrop || manifest.Version != target {
		return errors.New("guarded rollback manifest does not match the previous release")
	}
	return requireAppliedTriggerDrop(readLedger)
}

// installUpdater copies the verified fleet-update to the root-owned path the root unit runs.
func installUpdater(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp-" + strconv.Itoa(os.Getpid())
	if err := copyFile(src, tmp, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
