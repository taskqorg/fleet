package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/obs"
	"fleet/updatedrain"
)

// verRe is the strict release version N.yymmdd.M (section 1); the tag is "v" + version.
var verRe = regexp.MustCompile(`^[1-9][0-9]*\.[0-9]{6}\.(0|[1-9][0-9]*)$`)

// legacyRe: a release directory of the layout before self-update (fleet-<commit sha12>-<os>-<arch>); nothing links to it.
var legacyRe = regexp.MustCompile(`^fleet-[0-9a-f]{12}-[a-z0-9]+-[a-z0-9]+$`)

// newer reports whether version a is newer than b, comparing numeric dot parts; b "" or "dev" is older than any.
func newer(a, b string) bool {
	if !verRe.MatchString(a) {
		return false
	}
	if !verRe.MatchString(b) {
		return true
	}
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range pa {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x > y
		}
	}
	return false
}

// Result is `last` of the update state (contracts/host-protocol.schema.json), sent by the executor in its poll and shown by
// hosts_list.
type Result = contract.UpdateResult

// State is update-state.json (contracts/host-files.schema.json); pds18-state.json holds one per part, ui-state.json one.
type State = contract.UpdateStateFile

// signalFile is <data dir>/update/update.json (contracts/host-files.schema.json), written by the executor.
type signalFile = contract.UpdateSignal

// readUpdateSignal treats malformed optional diagnostic metadata as unknown.
func readUpdateSignal(path string, s *signalFile) bool {
	in := struct {
		*signalFile
		ExecutorStartedAt json.RawMessage `json:"executorStartedAt"`
	}{signalFile: s}
	if !readJSON(path, &in) {
		return false
	}
	var started int64
	if json.Unmarshal(in.ExecutorStartedAt, &started) == nil && started > 0 {
		s.ExecutorStartedAt = &started
	}
	return true
}

// str: an optional field's value, "" when absent.
func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// optional: s as an optional field, absent when "".
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type probe int

const (
	down    probe = iota // counts as an unhealthy start once the window ends
	waiting              // executor polls fail with network or 5xx: not the new release's fault
	up
)

// part is one installation on this host: its releases root, the binaries it runs and how to restart and probe them.
// Every file operation under the releases root goes through r: on PDS18 root works in /home/fleet/releases, a directory
// the fleet user owns, and os.Root refuses any symlink out of it. Links are relative (current -> <ver>).
type part struct {
	r                 *os.Root
	name, root, stage string
	bins              []string
	dump              bool
	guardFirstStart   bool   // install-time coordinator startup authority on PDS18
	uiBackend         string // nonempty selects the independently signed UI archive
	app               string // the release's app directory ("." for a UI release); its source maps go to Bugsink
	uiPool            string // nonempty pools native release dist/app/assets into FLEET_UI_ROOT/assets
	dataDir           string // nonempty points to the executor data directory containing active-releases/<ver>.lock
	drainHome         string // service home containing its private update drain socket
	selfExec          bool   // true lets an executor poller self-exec into cand before falling back to unit restart
	restart           func() error
	health            func(ver string) probe
	coordinatorHealth func(ver string) *contract.CoordinatorFailure
	saveState         func() error // PDS18 persists the first coordinator failure before retry or rollback
	executorSignal    string       // executor health comes from this update.json
	st                *State
}

type updater struct {
	base             string // releases URL: <base>/download/v<ver>/<file>, <base>/latest/download/latest.json
	repoURL          string // git smart HTTP URL of the repository, for latestUI
	key              ed25519.PublicKey
	target           string // <os>-<arch>
	client           *http.Client
	now              func() time.Time
	window, tick     time.Duration
	coordURL         string // coordinator health on PDS18
	gatewayURL       string
	guardURL         string // Access origin guard /verify on PDS18; "" skips the smoke
	dumpCmd          func(ver, file string) error
	backupDir        string
	backupReport     func(job, status, detail string) error
	migrates         func(staged string) (databasePlan, error)
	triggerDropProof func() (triggerDropProof, error)
	restartLedger    func() ([]byte, error)
	listenFirstStart func(*part, triggerDropGuard, string) (func(), error)
	cacheDir         string               // conditional GET cache (ETag and body per URL); "" caches nothing
	bugsinkDir       string               // Bugsink upload settings (ci-token, ingest-url, sentry-org); none: no upload
	captureDir       string               // the design capture's installation, whose tools stay (captureTools)
	published        map[string]time.Time // release version -> publish time, when a fetch learned it cheaply (lazily made)

	triggerDropBackupSource func() (triggerDropBackupSource, error)
}

func newUpdater(key ed25519.PublicKey) *updater {
	u := &updater{base: releasesURL, repoURL: repoURL, key: key, target: runtime.GOOS + "-" + runtime.GOARCH,
		client: httpClient(10 * time.Minute), now: time.Now, window: 30 * time.Second, tick: time.Second,
		coordURL: "http://127.0.0.1:9470/api/health", gatewayURL: "http://127.0.0.1:8742/healthz",
		guardURL: "http://127.0.0.1:9471/verify", bugsinkDir: "/etc/fleet/bugsink", captureDir: "/opt/fleet-design-verifier",
		dumpCmd: pgDump, migrates: stagedMigrates, triggerDropProof: readTriggerDropProof,
		triggerDropBackupSource: readTriggerDropBackupSource, restartLedger: readRestartTriggerDrop,
		backupDir: backupRoot, backupReport: reportBackup}
	u.listenFirstStart = u.listenTriggerDropStart
	return u
}

func (u *updater) result(ver string, state contract.UpdateState, msg string) *Result {
	log.Printf("%s %s: %s", ver, state, msg)
	return &Result{Version: ver, State: state, Error: optional(msg), At: u.now().UTC().Format(time.RFC3339)}
}

// held: autoUpdate "off" or an RFC 3339 UTC time still in the future.
func (u *updater) held(autoUpdate string) bool {
	if autoUpdate == "off" {
		return true
	}
	t, err := time.Parse(time.RFC3339, autoUpdate)
	return err == nil && strings.HasSuffix(autoUpdate, "Z") && t.After(u.now())
}

// cycle is one run of one part (section 3.2). It returns the result to record, or nil when nothing changed.
func (u *updater) cycle(p *part, autoUpdate string, candidate func() string) *Result {
	if p.name != "ui" {
		unlock, ok, err := lockReleases(p.r)
		if err != nil {
			return u.result("", "error", err.Error())
		}
		if !ok {
			return nil
		}
		defer unlock()
		pinned, err := activeReleaseLocks(p.dataDir)
		if err == nil {
			pruneReleases(p.r, pinned, p.dataDir)
		}
		p.notePruneHeld(err)
	}
	running := rootVersion(p.r, "current")
	// A release without a healthy marker is still being checked (pending, an interrupted run, a first install).
	var resumed *Result
	if _, err := p.r.Stat("current/healthy"); running != "" && err != nil {
		resumed = u.settle(p, running, false)
		if resumed.State != "ok" {
			return resumed
		}
	}
	if u.held(autoUpdate) {
		if p.st.Last != nil && p.st.Last.State == "held" {
			return resumed
		}
		return u.result(running, "held", "autoUpdate "+autoUpdate)
	}
	cand := candidate()
	if !newer(cand, running) || p.st.Refused[cand] != "" {
		return resumed
	}
	log.Printf("%s: %s -> %s", p.name, running, cand)
	var dir string
	err := stepSpan("fetch", cand, func() (err error) { dir, err = u.fetch(p, cand); return err })
	if err == nil && p.name == "executor" {
		err = stepSpan("harnesses", cand, func() error { return u.prepareHarnesses(p, dir) })
	}
	var ref refusal
	if errors.As(err, &ref) {
		return u.refuse(p, cand, string(ref), err.Error())
	}
	if err != nil {
		return u.result(cand, "error", err.Error())
	}
	var guard triggerDropGuard
	if p.dump {
		if err := stepSpan("database", cand, func() (err error) {
			guard, err = u.planDatabase(p, cand, dir)
			return err
		}); err != nil {
			return u.result(cand, "error", err.Error())
		}
	}
	if err := stepSpan("install", cand, func() error { return u.prepareInstall(p, cand, dir) }); err != nil {
		return u.result(cand, "error", err.Error())
	}
	if p.uiPool != "" && p.app != "" {
		if err := poolNativeUIAssets(p.uiPool, filepath.Join(p.root, cand, p.app, "assets"), p.root, u.now()); err != nil {
			log.Printf("%s: pool UI assets: %v", p.name, err)
		}
	}
	if p.app != "" {
		stepSpan("sourcemaps", cand, func() error { u.uploadSourcemaps(filepath.Join(p.root, cand, p.app), cand); return nil })
	}
	var release func()
	if err := stepSpan("drain", cand, func() (err error) { release, err = p.beginDrain(p.selfExec); return err }); err != nil {
		return u.drainResult(cand, err)
	}
	if err := stepSpan("switch", cand, func() error {
		if guard.required || guard.applied {
			var rollback triggerDropRollback
			var err error
			if guard.required {
				rollback, err = guard.check(u, p, cand, true)
			} else {
				rollback, err = guard.checkAppliedSwitch(u, p, cand)
			}
			if err != nil {
				return err
			}
			if err := u.saveTriggerDropRollback(rollback); err != nil {
				return fmt.Errorf("retain checked trigger drop rollback: %w", err)
			}
			if rollback.Rollback.Version != "" {
				return switchGuardedCurrent(p.r, cand, rollback.Rollback.Version)
			}
		}
		return switchCurrent(p.r, cand)
	}); err != nil {
		if release != nil {
			release()
		}
		return u.result(cand, "error", err.Error())
	}
	result := u.settleWithDrain(p, cand, true, release)
	if p.name == "executor" && result.State == "ok" {
		u.pruneHarnesses(p)
	}
	return result
}

func (u *updater) refuse(p *part, ver, reason, msg string) *Result {
	if p.st.Refused == nil {
		p.st.Refused = map[string]string{}
	}
	p.st.Refused[ver] = reason
	r := u.result(ver, "refused", msg)
	r.Error = optional(reason)
	return r
}

type refusal string

func (r refusal) Error() string { return string(r) }

// fetch downloads, verifies and selftests release ver into <stage>/<ver>.tmp and returns that directory.
func (u *updater) fetch(p *part, ver string) (string, error) {
	stageName := ver + ".tmp"
	if p.uiBackend != "" {
		stageName = "ui-" + stageName
	}
	dir := filepath.Join(p.stage, stageName)
	if releaseVersion(dir) == ver && p.stage != p.root {
		if p.uiBackend != "" {
			if err := validateUI(dir, ver, p.uiBackend); err != nil {
				return "", err
			}
		}
		return dir, nil // staged and verified earlier (PDS18 coordinator side or draining retry)
	}
	path, _, err := u.fetchUncached(p, ver, dir)
	return path, err
}

func (u *updater) fetchUncached(p *part, ver, dir string) (string, string, error) {
	partDir := dir + ".part"
	os.RemoveAll(partDir)
	defer os.RemoveAll(partDir)
	file := "fleet-" + ver + "-" + u.target + ".tgz"
	if p.uiBackend != "" {
		file = "fleet-ui-" + ver + ".tgz"
	}
	at := u.base + "/download/v" + ver + "/"
	if p.uiBackend != "" {
		at = u.base + "/download/ui-" + p.uiBackend + "-v" + ver + "/"
	}
	want, err := u.signedArchiveDigest(at, file)
	if err != nil {
		return "", "", err
	}
	tgz := partDir + ".tgz"
	defer os.Remove(tgz)
	for try := 0; ; try++ {
		got, err := u.download(at+file, tgz)
		if err != nil {
			return "", "", err
		}
		if got == want {
			break
		}
		if try == 1 { // one fresh download first: a truncated transfer is transient
			return "", "", fmt.Errorf("%w: %s digest %s, SHA256SUMS %s", refusal("checksum"), file, got, want)
		}
	}
	if err := unpack(tgz, partDir); err != nil {
		return "", "", err
	}
	if v := releaseVersion(partDir); v != ver {
		return "", "", fmt.Errorf("%w: release.json version %q", refusal("checksum"), v)
	}
	if p.uiBackend != "" {
		if err := validateUI(partDir, ver, p.uiBackend); err != nil {
			return "", "", err
		}
	}
	for _, b := range p.bins {
		if out, err := obs.Command(filepath.Join(partDir, b), "selftest").CombinedOutput(); err != nil {
			return "", "", fmt.Errorf("%w: %s: %v %s", refusal("selftest"), b, err, bytes.TrimSpace(out))
		}
	}
	os.RemoveAll(dir)
	if err := os.Rename(partDir, dir); err != nil {
		return "", "", err
	}
	return dir, want, nil
}

func (u *updater) signedArchiveDigest(at, file string) (string, error) {
	sums, sig, err := u.releaseSignature(at)
	if err != nil {
		return "", err
	}
	return verifySignedArchiveDigest(u.key, sums, sig, file)
}

func (u *updater) releaseSignature(at string) (sums, sig []byte, err error) {
	if sums, err = u.get(at + "SHA256SUMS"); err == nil {
		sig, err = u.get(at + "SHA256SUMS.sig")
	}
	return sums, sig, err
}

func verifySignedArchiveDigest(key ed25519.PublicKey, sums, sig []byte, file string) (string, error) {
	if !ed25519.Verify(key, sums, sig) {
		return "", fmt.Errorf("%w: SHA256SUMS signature does not verify", refusal("provenance"))
	}
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == file {
			want = f[0]
		}
	}
	if want == "" {
		return "", fmt.Errorf("%w: %s not in SHA256SUMS", refusal("checksum"), file)
	}
	return want, nil
}

func (u *updater) get(url string) ([]byte, error) {
	resp, err := u.client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readOK("GET", url, resp)
}

func readOK(method, url string, resp *http.Response) ([]byte, error) {
	if err := okStatus(method, url, resp); err != nil {
		return nil, err
	}
	return io.ReadAll(resp.Body)
}

func okStatus(method, url string, resp *http.Response) error {
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s %s: %s", method, url, resp.Status)
	}
	return nil
}

// download streams url to file and returns its hex SHA-256.
func (u *updater) download(url, file string) (string, error) {
	return u.downloadDigest(url, file, sha256.New())
}

func (u *updater) downloadDigest(url, file string, h hash.Hash) (string, error) {
	resp, err := u.client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if err := okStatus("GET", url, resp); err != nil {
		return "", err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), f.Close()
}

// unpack extracts a release tarball: regular files and directories only, no path outside dir.
func unpack(tgz, dir string) error {
	f, err := os.Open(tgz)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return refusal("checksum")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if name == "." {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("%w: tarball path %q", refusal("checksum"), h.Name)
		}
		path := filepath.Join(dir, name)
		switch h.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(path, 0o755)
		case tar.TypeReg:
			err = writeFrom(path, tr, fs.FileMode(h.Mode)&0o755|0o644)
		default:
			err = fmt.Errorf("%w: tarball entry %q of type %c", refusal("checksum"), h.Name, h.Typeflag)
		}
		if err != nil {
			return err
		}
	}
}

func writeFrom(path string, r io.Reader, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (u *updater) install(p *part, ver, staged string) error {
	if err := u.prepareInstall(p, ver, staged); err != nil {
		return err
	}
	return switchCurrent(p.r, ver)
}

// prepareInstall puts the staged tree at <root>/<ver> before fencing the service.
func (u *updater) prepareInstall(p *part, ver, staged string) error {
	tmp := ver + ".tmp"
	if staged != filepath.Join(p.root, tmp) {
		p.r.RemoveAll(tmp)
		if err := copyTree(staged, p.r, tmp); err != nil {
			return err
		}
	}
	if p.uiBackend != "" {
		if err := chmodTree(func(fn fs.WalkDirFunc) error { return fs.WalkDir(p.r.FS(), tmp, fn) }, p.r.Chmod); err != nil {
			return err
		}
	} else if err := chmodReadOnly(p.r, tmp); err != nil {
		return err
	}
	p.r.RemoveAll(ver)
	if err := p.r.Rename(tmp, ver); err != nil {
		return err
	}
	return nil
}

func switchCurrent(r *os.Root, ver string) error {
	if old, err := r.Readlink("current"); err == nil && filepath.Base(old) != ver {
		if err := relink(r, "previous", filepath.Base(old)); err != nil {
			return err
		}
	}
	return relink(r, "current", ver)
}

// switchGuardedCurrent runs under the releases-directory lock. The current
// read detects another switch; only the checked rollback can become previous.
func switchGuardedCurrent(r *os.Root, candidate, rollback string) error {
	if current, err := r.Readlink("current"); err != nil || current != rollback {
		return errors.New("trigger drop rollback release changed after verification")
	}
	if err := relink(r, "previous", rollback); err != nil {
		return err
	}
	return relink(r, "current", candidate)
}

// relink points <root>/<name> at the relative target atomically.
func relink(r *os.Root, name, target string) error {
	tmp := name + ".tmp-" + strconv.Itoa(os.Getpid())
	r.Remove(tmp)
	if err := r.Symlink(target, tmp); err != nil {
		return err
	}
	return r.Rename(tmp, name)
}

func (p *part) beginDrain(allowSelfExec bool) (func(), error) {
	if p.drainHome == "" {
		return func() {}, nil
	}
	return updatedrain.Begin(p.drainHome, p.name, allowSelfExec)
}

func (u *updater) drainResult(ver string, err error) *Result {
	if errors.Is(err, updatedrain.ErrBusy) {
		return u.result(ver, "pending", err.Error())
	}
	return u.result(ver, "error", err.Error())
}

// settle restarts and probes ver up to three unhealthy starts, then rolls back (section 3.4). restart false first
// probes the running release without a restart (resume of an earlier run).
func (u *updater) settle(p *part, ver string, restart bool) *Result {
	return u.settleWithDrain(p, ver, restart, nil)
}

func (u *updater) settleWithDrain(p *part, ver string, restart bool, release func()) *Result {
	startsFile, healthyFile := ver+"/starts", ver+"/healthy"
	refused := p.st.Refused[ver]
	rollbackRequested := refused == triggerDropRestartDenied || refused == "unhealthy"
	var restartGuard *triggerDropGuard
	var resumeAppliedRollback bool
	if p.dump {
		manifest, err := readTriggerDropManifest(filepath.Join(p.root, ver))
		if err != nil {
			if release != nil {
				release()
			}
			return u.result(ver, "error", err.Error())
		}
		if manifest.GuardedTriggerDrop {
			restartGuard = &triggerDropGuard{manifest: manifest}
			if !restart {
				resumeAppliedRollback, err = u.resumingAppliedRollback(p, ver)
				if err != nil {
					if release != nil {
						release()
					}
					return u.result(ver, "error", err.Error())
				}
			}
		}
	}
	// cycle already checked the first restart when it switched the release links.
	checkedRestart := restart
	// A resumed release (restart false) whose first probe fails gets the same in-place attempt: the poller may have
	// missed the earlier lease, and a busy host can only activate in place.
	allowSelfExec := p.selfExec
	for {
		resumeExecutor := p.name == "executor" && !restart
		inPlace := restart && allowSelfExec
		if inPlace {
			allowSelfExec = false
			if release == nil {
				var err error
				if release, err = p.beginDrain(true); err != nil {
					return u.drainResult(ver, err)
				}
			}
			grace := min(5*time.Second, u.window/2)
			for end := u.now().Add(grace); u.now().Before(end); {
				if result, _, _ := p.checkHealth(ver); result == up {
					restart = false
					break
				}
				time.Sleep(u.tick)
			}
			// A poller may already have replaced itself without passing health.
			// Its predecessor's lease cannot authorize a unit restart.
			if restart && release != nil {
				release()
				release = nil
			}
		}
		if restart && release == nil {
			var err error
			release, err = p.beginDrain(false)
			if inPlace && errors.Is(err, syscall.ECONNREFUSED) {
				restart = false // the poller is replaced and still starting: it listens after its startup reconcile, so probe it
			} else if err != nil {
				return u.drainResult(ver, err)
			}
		}
		if restart && resumeAppliedRollback {
			if err := checkTriggerDropRollbackLinks(p.r, ver, ver); err != nil {
				if release != nil {
					release()
				}
				return u.result(ver, "error", err.Error())
			}
		}
		if restart && restartGuard != nil && !checkedRestart && !resumeAppliedRollback {
			blocked := errors.New("guarded restart was refused before rollback")
			var pending bool
			if !rollbackRequested {
				pending, blocked = restartGuard.checkRestart(u, p, ver)
			}
			if blocked != nil {
				if release != nil {
					defer release()
				}
				return u.recoverBlockedGuardedRestart(p, ver, *restartGuard, blocked, pending)
			}
		}
		attemptAt := u.now()
		var closeFirstStart func()
		if restart && restartGuard != nil && p.guardFirstStart && !resumeAppliedRollback {
			var err error
			closeFirstStart, err = u.listenFirstStart(p, *restartGuard, ver)
			if err != nil {
				// A checked applied migration does not need first-start authority.
				applied, ledgerErr := triggerDropApplied(u.restartLedger)
				if !applied || ledgerErr != nil {
					if release != nil {
						defer release()
					}
					blocked := fmt.Errorf("cannot serve guarded coordinator first-start approval: %w", err)
					if ledgerErr != nil {
						blocked = errors.Join(blocked, ledgerErr)
					}
					return u.recoverBlockedGuardedRestart(p, ver, *restartGuard, blocked, ledgerErr == nil && !applied)
				}
			}
		}
		if restart {
			if err := stepSpan("restart", ver, p.restart); err != nil {
				log.Printf("%s: restart: %v", p.name, err)
				if stage, ok := err.(coordinatorRestartFailure); ok {
					p.retainCoordinatorFailure(ver, attemptAt, u.now(), &contract.CoordinatorFailure{
						Stage: contract.CoordinatorFailureStage(stage), Outcome: contract.CoordinatorFailureOutcomeRestartFailed,
					})
				}
			}
		}
		if release != nil {
			release()
			release = nil
		}
		attemptedRestart := restart
		restart = true
		checkedRestart = false
		var result probe
		var evidence *contract.ExecutorProbeEvidence
		var failure *contract.CoordinatorFailure
		stepSpan("probe", ver, func() error {
			if result, evidence, failure = u.probe(p, ver); result != up {
				return errors.New("release is not up")
			}
			return nil
		})
		if closeFirstStart != nil {
			closeFirstStart()
		}
		if prior := p.st.FirstExecutorProbe; evidence != nil && (prior == nil || prior.Release != ver) {
			p.st.FirstExecutorProbe = evidence
		}
		if failure != nil {
			p.retainCoordinatorFailure(ver, attemptAt, u.now(), failure)
		}
		switch result {
		case up:
			p.r.Remove(startsFile)
			now := u.now()
			if err := p.r.WriteFile(healthyFile, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
				return u.result(ver, "error", err.Error())
			}
			// The first healthy marker of this release: one log line, with the publish delta when known.
			since := ""
			if t, ok := u.published[ver]; ok && now.After(t) { // skewed clocks: no negative delta
				since = " " + now.Sub(t).Round(time.Second).String() + " after publish"
			}
			log.Printf("%s %s: installed%s", p.name, ver, since)
			return &Result{Version: ver, State: "ok", At: now.UTC().Format(time.RFC3339)}
		case waiting:
			return u.result(ver, "pending", "coordinator not reachable from the executor")
		}
		b, _ := p.r.ReadFile(startsFile)
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		// A probe of a guarded release after an interruption is not an attempt to start it. In particular,
		// repeated refusal to restart while evidence is missing must never exhaust the retry budget.
		if !resumeExecutor && (restartGuard == nil || attemptedRestart) {
			n++
			p.r.WriteFile(startsFile, []byte(strconv.Itoa(n)+"\n"), 0o644)
			log.Printf("%s %s: unhealthy start %d", p.name, ver, n)
		}
		if n < 3 {
			continue
		}
		prev, previousErr := p.r.Readlink("previous")
		previousMissing := previousErr != nil || filepath.Base(prev) == ver
		if (restartGuard == nil || resumeAppliedRollback) && previousMissing {
			r := u.result(ver, "failed", "unhealthy, no previous release")
			r.Error = optional("unhealthy")
			return r
		}
		release, err := p.beginDrain(false)
		if err != nil {
			return u.drainResult(ver, err)
		}
		defer release()
		if restartGuard != nil {
			// A resumed probe can enter exhaustion without a restart when the
			// failed attempts and the refusal were already saved before relinking.
			if rollbackRequested {
				blocked := errors.New("guarded restart was refused before rollback")
				return u.recoverBlockedGuardedRestart(p, ver, *restartGuard, blocked, false)
			}
			applied, ledgerErr := triggerDropApplied(u.restartLedger)
			if ledgerErr != nil {
				blocked := fmt.Errorf("guarded coordinator is unhealthy and its migration ledger is unverified: %w", ledgerErr)
				return u.recoverBlockedGuardedRestart(p, ver, *restartGuard, blocked, false)
			}
			if !applied {
				blocked := errors.New("guarded coordinator is unhealthy and its trigger migration is pending")
				return u.recoverBlockedGuardedRestart(p, ver, *restartGuard, blocked, true)
			}
			if previousMissing {
				r := u.result(ver, "failed", "unhealthy, no previous release")
				r.Error = optional("unhealthy")
				return r
			}
			return u.restoreGuardedPrevious(p, ver, prev, "unhealthy", "guarded coordinator is unhealthy")
		}
		if err := stepSpan("rollback", ver, func() error { return relink(p.r, "current", filepath.Base(prev)) }); err != nil {
			return u.result(ver, "failed", err.Error())
		}
		if err := p.restart(); err != nil {
			log.Printf("%s: restart: %v", p.name, err)
		}
		return u.refuse(p, ver, "unhealthy", "rolled back to "+filepath.Base(prev))
	}
}

// recoverBlockedGuardedRestart runs under the same release lock and drain as
// the denied restart. It never starts the denied candidate.
func (u *updater) recoverBlockedGuardedRestart(p *part, candidate string, guard triggerDropGuard, blocked error, pending bool) *Result {
	if health, _, _ := p.checkHealth(candidate); health != down {
		return u.result(candidate, "pending", fmt.Sprintf("%v; coordinator is no longer confirmed unhealthy", blocked))
	}
	receipt, err := guard.rollbackTarget(u, p, candidate, false)
	if errors.Is(err, errRollbackNeedsAppliedLedger) && !pending && p.st.Refused[candidate] == "unhealthy" {
		// A process can stop after committing the ordinary rollback refusal
		// but before switching the links. Finish only the same checked pair
		// after a new applied read if the old binary has no retained fence.
		if applied, ledgerErr := triggerDropApplied(u.restartLedger); applied && ledgerErr == nil {
			receipt, err = guard.rollbackTarget(u, p, candidate, true)
		}
	}
	if err != nil {
		return u.result(candidate, "error", fmt.Sprintf("%v; checked rollback unavailable: %v", blocked, err))
	}
	if pending && *receipt.RollbackGuarded {
		return u.result(candidate, "error", fmt.Sprintf("%v; previous also carries the pending migration", blocked))
	}
	reason := triggerDropRestartDenied
	if receipt.AppliedBeforeSwitch || p.st.Refused[candidate] == "unhealthy" {
		reason = "unhealthy"
	}
	return u.restoreGuardedPrevious(p, candidate, receipt.Rollback.Version, reason, blocked.Error())
}

// Both guarded rollback decisions use the same recoverable order. No restart
// of previous here supplies first-start approval.
func (u *updater) restoreGuardedPrevious(p *part, candidate, target, reason, context string) *Result {
	if !verRe.MatchString(target) || target == candidate {
		return u.result(candidate, "error", context+"; invalid previous release for guarded rollback")
	}
	if err := checkTriggerDropRollbackLinks(p.r, candidate, target); err != nil {
		return u.result(candidate, "error", fmt.Sprintf("%s; checked rollback failed: %v", context, err))
	}
	if err := persistGuardedRestartRefusal(p, candidate, reason); err != nil {
		return u.result(candidate, "error", fmt.Sprintf("%s; cannot retain rollback refusal: %v", context, err))
	}
	// The old healthy marker describes its previous activation. Probe it again
	// even if this process is interrupted between switching and restarting it.
	if err := p.r.Remove(target + "/healthy"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return u.result(candidate, "error", fmt.Sprintf("%s; cannot reset rollback health marker: %v", context, err))
	}
	if err := stepSpan("rollback", candidate, func() error {
		if err := checkTriggerDropRollbackLinks(p.r, candidate, target); err != nil {
			return err
		}
		return relink(p.r, "current", target)
	}); err != nil {
		return u.result(candidate, "error", fmt.Sprintf("%s; checked rollback failed: %v", context, err))
	}
	if err := p.restart(); err != nil {
		return u.refuse(p, candidate, reason, fmt.Sprintf("%s; current restored to %s but restart failed: %v", context, target, err))
	}
	return u.refuse(p, candidate, reason, fmt.Sprintf("%s; rolled back to %s", context, target))
}

func persistGuardedRestartRefusal(p *part, candidate, reason string) error {
	if p.saveState == nil {
		return errors.New("coordinator update state is unavailable")
	}
	if p.st.Refused == nil {
		p.st.Refused = make(map[string]string)
	}
	old := p.st.Refused[candidate]
	p.st.Refused[candidate] = reason
	if err := p.saveState(); err != nil {
		if old == "" {
			delete(p.st.Refused, candidate)
		} else {
			p.st.Refused[candidate] = old
		}
		return err
	}
	return nil
}

func (p *part) retainCoordinatorFailure(ver string, attemptAt, at time.Time, failure *contract.CoordinatorFailure) {
	if prior := p.st.FirstCoordinatorFailure; prior != nil && prior.Release == ver {
		return
	}
	failure.Release = ver
	failure.AttemptAt, failure.At = attemptAt.UnixMilli(), max(attemptAt.UnixMilli(), at.UnixMilli())
	p.st.FirstCoordinatorFailure = failure
	if p.saveState != nil && p.saveState() != nil {
		log.Print("coordinator: could not save first rollout failure")
	}
}

func (u *updater) probe(p *part, ver string) (probe, *contract.ExecutorProbeEvidence, *contract.CoordinatorFailure) {
	start := u.now()
	for {
		result, evidence, failure := p.checkHealth(ver)
		at := u.now()
		if result == up || !at.Before(start.Add(u.window)) {
			if evidence != nil {
				evidence.AttemptAt, evidence.At = start.UnixMilli(), at.UnixMilli()
			}
			return result, evidence, failure
		}
		time.Sleep(u.tick)
	}
}

func (u *updater) coordinatorSelf() (ver, autoUpdate string) {
	var h struct{ Version, AutoUpdate, Database string }
	resp, err := httpClient(3 * time.Second).Get(u.coordURL)
	if err != nil {
		return "", "on" // not answering: an update may repair it
	}
	defer resp.Body.Close()
	json.NewDecoder(resp.Body).Decode(&h)
	if h.AutoUpdate == "" {
		h.AutoUpdate = "on"
	}
	return h.Version, h.AutoUpdate
}

func (u *updater) coordinatorHealth(ver string) *contract.CoordinatorFailure {
	c := httpClient(3 * time.Second)
	stage := contract.CoordinatorFailureStageCoordinatorHealth
	var h struct{ Version, Database string }
	resp, err := c.Get(u.coordURL)
	if err != nil {
		return &contract.CoordinatorFailure{Stage: stage, Outcome: contract.CoordinatorFailureOutcomeUnavailable}
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&h)
	resp.Body.Close()
	knownVersion := h.Version == "dev" || verRe.MatchString(h.Version)
	switch {
	case decodeErr == nil && knownVersion && h.Database == "unreachable" && resp.StatusCode == http.StatusServiceUnavailable:
		status := int64(resp.StatusCode)
		return &contract.CoordinatorFailure{Stage: stage, Outcome: contract.CoordinatorFailureOutcomeDatabaseMismatch, Status: &status}
	case resp.StatusCode != http.StatusOK:
		return coordinatorHTTPFailure(stage, resp.StatusCode)
	case h.Database == "ok" && h.Version == ver:
		// Preserve the existing readiness predicate when the decoded fields already qualify.
	case decodeErr != nil || !knownVersion || h.Database == "" || h.Database == "unknown":
		return &contract.CoordinatorFailure{Stage: stage, Outcome: contract.CoordinatorFailureOutcomeUnknown}
	case h.Database != "ok":
		return &contract.CoordinatorFailure{Stage: stage, Outcome: contract.CoordinatorFailureOutcomeDatabaseMismatch}
	default:
		return &contract.CoordinatorFailure{Stage: stage, Outcome: contract.CoordinatorFailureOutcomeVersionMismatch}
	}
	if failure := readinessStatus(c, u.gatewayURL, http.StatusOK, contract.CoordinatorFailureStageGatewayHealth); failure != nil {
		return failure
	}
	// Without a Cloudflare Access assertion the origin guard must answer 403.
	if u.guardURL == "" {
		return nil
	}
	return readinessStatus(c, u.guardURL, http.StatusForbidden, contract.CoordinatorFailureStageOriginGuard)
}

func readinessStatus(c *http.Client, url string, want int, stage contract.CoordinatorFailureStage) *contract.CoordinatorFailure {
	resp, err := c.Get(url)
	if err != nil {
		return &contract.CoordinatorFailure{Stage: stage, Outcome: contract.CoordinatorFailureOutcomeUnavailable}
	}
	resp.Body.Close()
	if resp.StatusCode != want {
		return coordinatorHTTPFailure(stage, resp.StatusCode)
	}
	return nil
}

func coordinatorHTTPFailure(stage contract.CoordinatorFailureStage, code int) *contract.CoordinatorFailure {
	status := int64(code)
	return &contract.CoordinatorFailure{Stage: stage, Outcome: contract.CoordinatorFailureOutcomeHttpStatus, Status: &status}
}

func (p *part) checkHealth(ver string) (probe, *contract.ExecutorProbeEvidence, *contract.CoordinatorFailure) {
	if p.executorSignal != "" {
		result, evidence := executorHealth(p.executorSignal, ver)
		return result, evidence, nil
	}
	if p.coordinatorHealth != nil {
		if failure := p.coordinatorHealth(ver); failure != nil {
			return down, nil, failure
		}
		return up, nil, nil
	}
	return p.health(ver), nil, nil
}

func executorHealth(signal, ver string) (probe, *contract.ExecutorProbeEvidence) {
	e := &contract.ExecutorProbeEvidence{Release: ver, Outcome: contract.ExecutorProbeOutcomeSignalUnavailable}
	var s signalFile
	if !readUpdateSignal(signal, &s) {
		return down, e
	}
	if verRe.MatchString(s.Running) || s.Running == "dev" {
		e.ObservedRelease = &s.Running
	}
	if at, err := time.Parse(time.RFC3339, s.At); err == nil {
		ms := at.UnixMilli()
		e.SignalAt = &ms
	}
	if s.Running == "" {
		return down, e
	}
	if s.Running != ver {
		e.Outcome = contract.ExecutorProbeOutcomeSignalVersionMismatch
		return down, e
	}
	e.ExecutorStartedAt = s.ExecutorStartedAt
	perr := str(s.PollError)
	if raw, ok := strings.CutPrefix(perr, "http-"); ok && len(raw) == 3 {
		if status, err := strconv.ParseInt(raw, 10, 64); err == nil && status >= 100 && status <= 599 {
			e.Status = &status
		}
	}
	switch {
	case s.PollOk:
		e.Outcome = contract.ExecutorProbeOutcomePollOk
		return up, e
	case perr == "network":
		e.Outcome = contract.ExecutorProbeOutcomePollNetwork
		return waiting, e
	case strings.HasPrefix(perr, "http-5"):
		e.Outcome = contract.ExecutorProbeOutcomePollServerError
		return waiting, e
	case e.Status != nil:
		e.Outcome = contract.ExecutorProbeOutcomePollUnsuccessful
	default:
		e.Outcome = contract.ExecutorProbeOutcomeSignalOutcomeUnknown
	}
	return down, e
}

func (u *updater) latest() string {
	var l struct{ Version string }
	c, err := u.getCached(u.base+"/latest/download/latest.json", func(b []byte) error {
		l.Version = "" // a fresh parse per body: nothing carries over from a rejected one
		if err := json.Unmarshal(b, &l); err != nil {
			return err
		}
		if !verRe.MatchString(l.Version) {
			return fmt.Errorf("version %q", l.Version)
		}
		return nil
	})
	if err != nil {
		log.Print("latest.json: ", err)
		return ""
	}
	// The asset upload time: cheap, best-effort publish time for the install log line (not kept across runs).
	if !c.LastModified.IsZero() {
		if u.published == nil {
			u.published = map[string]time.Time{}
		}
		u.published[l.Version] = c.LastModified
	}
	return l.Version
}

// cached is one entry of the conditional GET cache: <cacheDir>/etag-<sha256(url) prefix>.json.
type cached struct {
	ETag         string    `json:"etag"`
	LastModified time.Time `json:"lastModified"`
	Body         []byte    `json:"body"`
}

// getCached is a conditional GET (delivery pipeline, section 6): it sends If-None-Match with the ETag seen last and
// answers a 304 from the cache, so an unchanged file costs one request without a body. check validates every body
// before it is returned or cached, so a bad body is never replayed. Without cacheDir or an ETag it is get.
func (u *updater) getCached(url string, check func([]byte) error) (cached, error) {
	var c cached
	file := ""
	if u.cacheDir != "" {
		sum := sha256.Sum256([]byte(url))
		file = filepath.Join(u.cacheDir, "etag-"+hex.EncodeToString(sum[:8])+".json")
		readJSON(file, &c)
	}
	for conditional := c.ETag != ""; ; conditional = false { // at most twice: a bad cached body is fetched in full
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return cached{}, err
		}
		if conditional {
			req.Header.Set("If-None-Match", c.ETag)
		}
		resp, err := u.client.Do(req)
		if err != nil {
			return cached{}, err
		}
		if resp.StatusCode == http.StatusNotModified && conditional {
			resp.Body.Close()
			if err := check(c.Body); err == nil {
				return c, nil
			}
			os.Remove(file)
			continue
		}
		c = cached{ETag: resp.Header.Get("ETag")}
		c.Body, err = readOK("GET", url, resp)
		resp.Body.Close()
		if err != nil {
			return cached{}, err
		}
		c.LastModified, _ = http.ParseTime(resp.Header.Get("Last-Modified"))
		if err := check(c.Body); err != nil { // the entry on disk, if any, stays: it was valid when written
			return cached{}, fmt.Errorf("GET %s: %w", url, err)
		}
		if file == "" {
			return c, nil
		}
		if c.ETag == "" {
			os.Remove(file) // never keep an ETag the server did not just send
		} else if err := writeJSON(file, c, 0o600); err != nil {
			log.Print("etag cache: ", err)
		}
		return c, nil
	}
}

func command(argv ...string) func() error {
	return func() error {
		out, err := obs.Command(argv[0], argv[1:]...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %v %s", strings.Join(argv, " "), err, bytes.TrimSpace(out))
		}
		return nil
	}
}

// rootVersion reads version from <name>/release.json under r; "" when absent.
func rootVersion(r *os.Root, name string) string {
	var v struct{ Version string }
	if b, err := r.ReadFile(name + "/release.json"); err == nil {
		json.Unmarshal(b, &v)
	}
	return v.Version
}

// openReleases opens the releases root as an os.Root, refusing a symlink in its place (checked again after opening).
func openReleases(dir string) (*os.Root, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return openCheckedDir(dir)
}

func openCheckedDir(dir string) (*os.Root, error) {
	before, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if after, err := r.Stat("."); err != nil || !os.SameFile(before, after) {
		r.Close()
		return nil, fmt.Errorf("%s changed while opening", dir)
	}
	return r, nil
}

// releaseVersion reads version from <dir>/release.json; "" when absent.
func releaseVersion(dir string) string {
	var r struct{ Version string }
	readJSON(filepath.Join(dir, "release.json"), &r)
	return r.Version
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func readJSON(path string, v any) bool {
	b, err := os.ReadFile(path)
	return err == nil && json.Unmarshal(b, v) == nil
}

// writeJSON writes durably: temp file, fsync, rename, fsync of the directory.
func writeJSON(path string, v any, mode fs.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp-" + strconv.Itoa(os.Getpid())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// Lock the releases directory itself so the PDS18 service user and the root updater share a lock without sharing a writable file.
func lockReleases(root *os.Root) (unlock func(), ok bool, err error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, false, err
	}
	return flock(f)
}

func lock(path string) (unlock func(), ok bool, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	return flock(f)
}

func flock(f *os.File) (unlock func(), ok bool, err error) {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		log.Print("another fleet-update run holds the lock")
		return nil, false, nil
	}
	return func() { f.Close() }, true, nil
}

// activeReleaseLocks inspects <dataDir>/active-releases/<ver>.lock with LOCK_EX|LOCK_NB and returns versions pinned
// by live detached workers holding LOCK_SH. Opens read-only so root (PDS18) never creates files in executor dataDir.
// An error means that the versions in use are unknown: the caller deletes nothing. The first worker makes the folder.
func activeReleaseLocks(dataDir string) (map[string]bool, error) {
	if dataDir == "" {
		return nil, nil
	}
	dir := filepath.Join(dataDir, "active-releases")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	pinned := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		ver := strings.TrimSuffix(name, ".lock")
		if ver == name || !verRe.MatchString(ver) {
			continue
		}
		f, err := os.Open(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			pinned[ver] = true
		}
		f.Close()
	}
	return pinned, nil
}

// notePruneHeld logs why no old release is deleted once per reason: the updater is a new process every 10 seconds, so
// the reason that it logged stays in the releases root until the locks can be read again.
func (p *part) notePruneHeld(why error) {
	const note = "prune-held"
	if why == nil {
		_ = p.r.Remove(note)
		return
	}
	if said, err := p.r.ReadFile(note); err == nil && string(said) == why.Error() {
		return
	}
	log.Printf("%s: old releases stay, because the releases in use cannot be read: %v", p.name, why)
	if err := p.r.WriteFile(note, []byte(why.Error()), 0o644); err != nil {
		log.Printf("%s: %v", p.name, err)
	}
}

// pruneReleases keeps current, previous, and any release pinned by an active worker lock: removes every other <ver>/,
// leftover .tmp entries and release directories of the layout before self-update.
func pruneReleases(r *os.Root, pinned map[string]bool, dataDir string) {
	keep := map[string]bool{}
	for _, l := range []string{"current", "previous"} {
		if t, err := r.Readlink(l); err == nil {
			keep[filepath.Base(t)] = true
		}
	}
	entries, _ := fs.ReadDir(r.FS(), ".")
	var freed int64
	defer func() { recordFreed(freed) }()
	for _, e := range entries {
		n := e.Name()
		if strings.Contains(n, ".tmp") || (legacyRe.MatchString(n) || verRe.MatchString(n)) && !keep[n] && !pinned[n] {
			size := rootSize(r, n)
			err := r.RemoveAll(n)
			if err == nil {
				freed += size
			}
			if err == nil && dataDir != "" && verRe.MatchString(n) {
				lockPath := filepath.Join(dataDir, "active-releases", n+".lock")
				if f, err := os.Open(lockPath); err == nil {
					if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
						_ = os.Remove(lockPath)
					}
					f.Close()
				}
			}
		}
	}
}

// copyTree copies the trusted stage tree src into dst under r.
func copyTree(src string, r *os.Root, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		to := filepath.Join(dst, rel)
		if d.IsDir() {
			return r.MkdirAll(to, 0o755)
		}
		if d.Type()&fs.ModeSymlink != 0 { // a component payload's link, checked local by unpackPayload
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return r.Symlink(target, to)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := r.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeFrom(dst, bufio.NewReader(in), mode)
}

// chmodReadOnly clears write bits on every regular file under dir within r.
func chmodReadOnly(r *os.Root, dir string) error {
	return fs.WalkDir(r.FS(), dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return r.Chmod(path, info.Mode().Perm()&^0o222)
	})
}

// chmodTree sets fixed read-only permissions (0755 for directories, 0444 for files) across a walked tree.
func chmodTree(walk func(fs.WalkDirFunc) error, chmod func(string, fs.FileMode) error) error {
	return walk(func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o444)
		if d.IsDir() {
			mode = 0o755
		}
		return chmod(path, mode)
	})
}
