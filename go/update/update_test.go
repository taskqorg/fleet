package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"fleet/harnessrelease"
)

// fixture serves releases signed with a test key; mutate changes what is served.
type fixture struct {
	t              *testing.T
	priv           ed25519.PrivateKey
	files          map[string][]byte // path under /download/ -> body
	served         map[string]int
	override       func(path string, n int) []byte // per-request body override
	root           string
	health         map[string]probe // version -> probe answer
	restarts       int
	manifestFields string
	u              *updater
	p              *part
}

func newFixture(t *testing.T) *fixture {
	pub, priv, _ := ed25519.GenerateKey(nil)
	f := &fixture{t: t, priv: priv, files: map[string][]byte{}, served: map[string]int{}, health: map[string]probe{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.served[r.URL.Path]++
		b, ok := f.files[r.URL.Path]
		if f.override != nil {
			if o := f.override(r.URL.Path, f.served[r.URL.Path]); o != nil {
				b, ok = o, true
			}
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	f.u = newUpdater(pub)
	f.u.triggerDropBackupSource = func() (triggerDropBackupSource, error) { return syntheticGuardedBackupSource, nil }
	f.u.restartLedger = func() ([]byte, error) {
		t.Fatal("unexpected restart ledger read in fixture")
		return nil, nil
	}
	f.u.bugsinkDir = ""
	f.u.base, f.u.target, f.u.window, f.u.tick = srv.URL, "linux-amd64", 50*time.Millisecond, 5*time.Millisecond
	f.root = t.TempDir()
	writableOnCleanup(t, f.root)
	r, err := openReleases(f.root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	f.p = &part{r: r, name: "executor", root: f.root, stage: f.root, bins: []string{"fleet-executor"}, st: &State{},
		restart: func() error { f.restarts++; return nil },
		health: func(ver string) probe {
			if p, ok := f.health[ver]; ok {
				return p
			}
			return up
		}}
	return f
}

// release publishes ver; selftest is the exit code of its fleet-executor selftest.
func (f *fixture) release(ver string, selftest int, pins ...[]byte) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name, body string, mode int64) {
		tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.WriteHeader(&tar.Header{Name: "./config/", Mode: 0o755, Typeflag: tar.TypeDir})
	add("./release.json", `{"version":"`+ver+`","commit":"`+strings.Repeat("a", 40)+`"`+f.manifestFields+`}`, 0o644)
	add("./fleet-coordinator", "synthetic coordinator", 0o644)
	add("./fleet-executor", "#!/bin/sh\nexit "+string(rune('0'+selftest))+"\n", 0o755)
	if len(pins) > 0 {
		add("./config/harness-pins.json", string(pins[0]), 0o644)
	}
	if len(pins) > 1 {
		add("./config/tool-pins.json", string(pins[1]), 0o644)
	}
	tw.Close()
	gz.Close()
	file := "fleet-" + ver + "-linux-amd64.tgz"
	sum := sha256.Sum256(buf.Bytes())
	sums := []byte(hex.EncodeToString(sum[:]) + "  " + file + "\n")
	at := "/download/v" + ver + "/"
	f.files[at+file], f.files[at+"SHA256SUMS"], f.files[at+"SHA256SUMS.sig"] = buf.Bytes(), sums, ed25519.Sign(f.priv, sums)
}

func (f *fixture) run(target string) *Result {
	r := f.u.cycle(f.p, "on", func() string { return target })
	if r != nil {
		f.p.st.Last = r
	}
	return r
}

func (f *fixture) current() string { return releaseVersion(filepath.Join(f.root, "current")) }

// Requirement: archives that failed their restore check do not push out the last verified one, and an archive stays while
// its check reads it.
func lastVerifiedPredeployDumpStays(t *testing.T) {
	for _, c := range []struct {
		marks []string // of .1, .2, ... in order
		want  string
	}{
		{[]string{provingMark, ".verified", ".verified", "", ""}, "1 3 5"},
		{[]string{".verified", unprovedMark, unprovedMark}, "1 2 3"}, // .2 still waits for its check
		{[]string{unprovedMark, provingMark, unprovedMark, unprovedMark}, "1 2 3 4"},
		{[]string{overdueMark, unprovedMark, ".verified"}, "2 3"}, // .1 was reported, so it no longer blocks rotation
		{[]string{"", unprovedMark, ".verified"}, "2 3"},
	} {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		for i, mark := range c.marks {
			name := fmt.Sprintf("fleet-pre-1.261111.%d.dump", i+1)
			if err := os.WriteFile(filepath.Join(dir, name), []byte("archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := root.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if mark == overdueMark {
				if err := markPredeployArchive(root, name+overdueMark); err != nil {
					t.Fatal(err)
				}
				mark = unprovedMark
			}
			if mark != "" {
				if err := writeIdentity(root, info, name+mark); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, err := pruneDumps(dir, &State{}, fmt.Sprintf("1.261111.%d", len(c.marks))); err != nil {
			t.Fatal(err)
		}
		var kept []string
		for i := range c.marks {
			if exists(filepath.Join(dir, fmt.Sprintf("fleet-pre-1.261111.%d.dump", i+1))) {
				kept = append(kept, strconv.Itoa(i+1))
			}
		}
		if got := strings.Join(kept, " "); got != c.want {
			t.Errorf("%q: kept %s, want %s", c.marks, got, c.want)
		}
	}
}

func installedMigrationKeepsItsDump(t *testing.T) {
	dumps := t.TempDir()
	names := []string{
		"fleet-pre-1.261111.0.dump", "fleet-pre-1.261111.1.dump", "fleet-pre-1.261111.10.dump",
		"fleet-pre-1.261111.11-without-event.dump", "fleet-pre-1.261111.11.dump",
		"fleet-pre-1.261111.12.dump", "fleet-pre-1.261111.12.dump.unproved", "unrelated.dump",
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dumps, name), []byte("archive"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	freed, err := pruneDumps(dumps, &State{Refused: map[string]string{"1.261111.12": "unhealthy"}}, "1.261111.11")
	if err != nil || freed == 0 {
		t.Fatalf("pruned bytes = %d, error = %v", freed, err)
	}
	for i, name := range names {
		want := i >= 2 && i <= 4 || i == 7
		if exists(filepath.Join(dumps, name)) != want {
			t.Errorf("retained %s, want %t", name, want)
		}
	}

	pending := "fleet-pre-1.261111.13.dump"
	if err := os.WriteFile(filepath.Join(dumps, pending), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := pruneDumps(dumps, &State{}, "1.261111.11"); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dumps, names[2])) || !exists(filepath.Join(dumps, pending)) {
		t.Fatal("an unmarked pending dump displaced an installed migration's restore point")
	}
	if !exists(filepath.Join(dumps, pending+".pending")) {
		t.Fatal("the backup from the older updater was never marked pending")
	}
	if _, err := pruneDumps(dumps, &State{}, "1.261111.11"); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(dumps, names[2])) || !exists(filepath.Join(dumps, pending)) {
		t.Fatal("a marked pending dump displaced an installed migration's restore point")
	}
	if _, err := pruneDumps(dumps, &State{}, "1.261111.13"); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dumps, names[2])) || exists(filepath.Join(dumps, pending+".pending")) ||
		!exists(filepath.Join(dumps, pending)) {
		t.Fatal("a healthy release did not replace the older restore point")
	}
}

// Exercise the install path with its real proof selection and a stubbed dump.
func migrationNeedsUsableDump(t *testing.T) {
	const version = "1.261111.0"
	const previous = "1.261110.9"
	const unchecked = "1.261110.8"
	// A fixed clock behind the wall clock: every marker the fixture writes gets its time set explicitly, so no subtest
	// depends on when it runs (a wall-clock minute boundary used to put a fresh .verified proof after now).
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, carried, snapshot, invalidate, reliesOn    string
		age                                              time.Duration
		dump                                             bool
		manifest, wantError                              string
		expires, wrongPair, applied, moved, unhealthy    bool
		blockedRollback, listenerLedger, exhaustedLedger string
		wrongSource, changedBackup                       bool
	}{
		{name: "all applied", carried: "1"},
		{name: "recent nightly", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump"},
		{name: "stale", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: 24*time.Hour + time.Second, dump: true},
		{name: "unproved", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: time.Hour, invalidate: "missing", dump: true},
		{name: "replaced", carried: "1\n2 reuse-safe", snapshot: "daily/fleet-20261211.dump", age: time.Hour, invalidate: "changed", dump: true},
		{name: "pending archive", carried: "1\n2 reuse-safe", snapshot: "pre-deploy/fleet-pre-1.261110.3.dump", age: time.Hour, invalidate: "pending", dump: true},
		{name: "fresh even when verified", carried: "1\n2 reuse-safe\n3", snapshot: "daily/fleet-20261211.dump", age: time.Hour, dump: true},
		{name: "unreadable list", dump: true},
		{name: "guarded drop refuses another PostgreSQL cluster", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, wrongSource: true,
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`, wantError: "backup source"},
		{name: "guarded drop refuses a different proof after drain", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", changedBackup: true,
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`, wantError: "backup changed"},
		{name: "guarded drop with checked rollback", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump",
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`},
		{name: "guarded drop detects current changed after proof read", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", moved: true,
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`},
		{name: "guarded drop rolls back to the checked release", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", unhealthy: true,
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`},
		{name: "third failed start with unknown ledger restores checked rollback", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", unhealthy: true, exhaustedLedger: "unavailable",
			manifest: ",\"guardedTriggerDrop\":true,\"checkedWith\":[\"" + previous + "\"]"},
		{name: "third failed start with applied migration retains ordinary rollback", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", unhealthy: true, exhaustedLedger: "t",
			manifest: ",\"guardedTriggerDrop\":true,\"checkedWith\":[\"" + previous + "\"]"},
		{name: "listener unavailable with pending migration restores checked rollback", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", listenerLedger: "f",
			manifest: ",\"guardedTriggerDrop\":true,\"checkedWith\":[\"" + previous + "\"]"},
		{name: "listener and ledger unavailable restore checked rollback", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", listenerLedger: "unavailable",
			manifest: ",\"guardedTriggerDrop\":true,\"checkedWith\":[\"" + previous + "\"]"},
		{name: "listener unavailable with applied migration still starts candidate", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", listenerLedger: "t",
			manifest: ",\"guardedTriggerDrop\":true,\"checkedWith\":[\"" + previous + "\"]"},
		{name: "ledger timeout restores checked rollback after first failed start", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", blockedRollback: "allowed",
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`},
		{name: "ledger timeout resumes a durable rollback refusal", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", blockedRollback: "interrupted",
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`},
		{name: "ledger timeout refuses a replaced rollback binary", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", blockedRollback: "replacement",
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`},
		{name: "ledger timeout refuses a corrupt rollback receipt", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, reliesOn: "daily/fleet-20261211.dump", blockedRollback: "corrupt",
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`},
		{name: "guarded drop outside checked window", carried: "1\n" + guardedTriggerDrop,
			snapshot: "daily/fleet-20261211.dump", age: time.Hour,
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["1.261110.8"]`, wantError: "outside checkedWith"},
		{name: "guarded drop without restore proof", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour, invalidate: "missing",
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`, wantError: "restore-tested"},
		{name: "guarded drop proof expires before switching", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: 23 * time.Hour, reliesOn: "daily/fleet-20261211.dump",
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`, expires: true, wantError: "restore-tested"},
		{name: "guarded drop unknown migration ledger", manifest: `,"guardedTriggerDrop":true`, wantError: "migration comparison"},
		{name: "guarded drop known applied and unreadable release list", manifest: `,"guardedTriggerDrop":true`, applied: true, dump: true},
		{name: "guarded drop known applied", carried: "1\n" + guardedTriggerDrop, manifest: `,"guardedTriggerDrop":true`, applied: true},
		{name: "guarded drop absent from staged list and unapplied", carried: "1", manifest: `,"guardedTriggerDrop":true`, wantError: "missing from staged migration list"},
		{name: "guarded drop wrong rollback binary", carried: "1\n" + guardedTriggerDrop + " reuse-safe",
			snapshot: "daily/fleet-20261211.dump", age: time.Hour,
			manifest: `,"guardedTriggerDrop":true,"checkedWith":["` + previous + `"]`, wrongPair: true, wantError: "rollback coordinator SHA-256"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			var proof triggerDropProof
			if c.manifest != "" {
				f.u.cacheDir = t.TempDir()
				f.release(previous, 0)
				if result := f.run(previous); result.State != "ok" {
					t.Fatal(result)
				}
				f.manifestFields = c.manifest
				digest := sha256.Sum256([]byte("synthetic coordinator"))
				sum := hex.EncodeToString(digest[:])
				proof = triggerDropProof{
					Candidate:      triggerDropIdentity{version, strings.Repeat("a", 40), sum},
					Rollback:       triggerDropIdentity{previous, strings.Repeat("a", 40), sum},
					Evidence:       "synthetic report",
					EvidenceSHA256: strings.Repeat("b", 64),
				}
				if c.wrongPair {
					proof.Rollback.CoordinatorSHA256 = strings.Repeat("c", 64)
				}
				var proofReads int
				f.u.triggerDropProof = func() (triggerDropProof, error) {
					proofReads++
					if c.changedBackup && proofReads == 2 {
						other := proof
						other.Backup.OriginEvidence = "different capture receipt"
						return other, nil
					}
					if c.moved && proofReads == 2 {
						// An older manual script did not take the releases-directory lock.
						if err := relink(f.p.r, "current", unchecked); err != nil {
							t.Fatal(err)
						}
					}
					return proof, nil
				}
			}
			f.p.dump = true
			f.u.backupDir = t.TempDir()
			observedAt := now
			f.u.now = func() time.Time { return observedAt }
			writeArchive := func(relative string, age time.Duration, invalidate string) {
				t.Helper()
				file := filepath.Join(f.u.backupDir, relative)
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("archive"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(file, now.Add(-age), now.Add(-age)); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if invalidate != "missing" {
					if err := os.WriteFile(file+".verified", []byte(archiveIdentity(info)), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(file+".verified", now.Add(-age), now.Add(-age)); err != nil {
						t.Fatal(err)
					}
				}
				if invalidate == "changed" {
					if err := os.WriteFile(file, []byte("different archive"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if invalidate == "pending" {
					if err := os.WriteFile(file+".pending", nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if c.snapshot != "" {
				writeArchive(c.snapshot, c.age, c.invalidate)
				if c.manifest != "" {
					proof.Backup = writeQualifiedTriggerDropBackup(t, f.u.backupDir, now.Add(-c.age), c.invalidate != "missing")
				}
			}
			if c.wrongSource {
				f.u.triggerDropBackupSource = func() (triggerDropBackupSource, error) {
					return triggerDropBackupSource{43, "1:3"}, nil
				}
			}
			var dumped bool
			var relied string
			f.u.backupReport = func(job, status, detail string) error {
				if job != "pre-deploy-reuse" || status != "ok" {
					t.Fatalf("wrong reuse receipt: %s %s %s", job, status, detail)
				}
				relied = detail
				if c.expires {
					observedAt = now.Add(2 * time.Hour)
				}
				return nil
			}
			f.u.dumpCmd = func(ver, file string) error {
				dumped = true
				if filepath.Base(file) != "fleet-pre-"+ver+".dump" {
					t.Fatalf("wrong archive name: %s", file)
				}
				return nil
			}
			f.u.migrates = func(string) (databasePlan, error) {
				applied := "1"
				if c.applied {
					applied += "\n" + guardedTriggerDrop
				}
				mode, err := migrationBackup(c.carried, applied)
				return databasePlan{
					mode:               mode,
					triggerDrop:        !c.applied && strings.Contains(c.carried, guardedTriggerDrop),
					triggerDropApplied: c.applied,
				}, err
			}
			f.release(version, 0)
			if c.applied {
				f.u.restartLedger = func() ([]byte, error) { return []byte("t\n"), nil }
			}
			if c.unhealthy {
				f.u.restartLedger = func() ([]byte, error) {
					// The first restart installs previous; the next three start the candidate.
					if f.restarts == 4 {
						switch c.exhaustedLedger {
						case "unavailable":
							return nil, errors.New("fixture ledger unavailable after the third failed start")
						case "t":
							return []byte("t\n"), nil
						}
					}
					return []byte("f\n"), nil
				}
				f.p.health = func(ver string) probe {
					if ver != version {
						return up
					}
					observedAt = observedAt.Add(f.u.window)
					return down
				}
			}
			var restartOrder []string
			var refusedSaved bool
			if c.unhealthy || c.listenerLedger != "" {
				f.p.saveState = func() error {
					want := triggerDropRestartDenied
					if c.exhaustedLedger == "t" {
						want = "unhealthy"
					}
					if f.current() != version || f.p.st.Refused[version] != want {
						t.Fatal("the checked rollback refusal was not retained before switching")
					}
					refusedSaved = true
					return nil
				}
			}
			var listenerCalls int
			if c.listenerLedger != "" {
				f.p.guardFirstStart = true
				f.u.listenFirstStart = func(_ *part, _ triggerDropGuard, ver string) (func(), error) {
					listenerCalls++
					if ver != version {
						t.Fatal("listener asked to approve the rollback release")
					}
					return nil, errors.New("fixture listener unavailable")
				}
				f.u.restartLedger = func() ([]byte, error) {
					if c.listenerLedger == "unavailable" {
						return nil, errors.New("fixture ledger unavailable")
					}
					return []byte(c.listenerLedger + "\n"), nil
				}
				f.p.health = func(ver string) probe {
					if ver == version && f.restarts == 1 {
						return down
					}
					return up
				}
				f.p.restart = func() error {
					f.restarts++
					restartOrder = append(restartOrder, f.current())
					return nil
				}
			}
			if c.blockedRollback != "" {
				f.p.health = func(ver string) probe {
					if ver == version {
						observedAt = observedAt.Add(f.u.window)
						return down
					}
					return up
				}
				f.p.restart = func() error {
					restartOrder = append(restartOrder, f.current())
					return nil
				}
				f.p.saveState = func() error {
					if f.current() != version || f.p.st.Refused[version] != triggerDropRestartDenied {
						t.Fatal("the checked rollback refusal was not retained before switching")
					}
					refusedSaved = true
					return nil
				}
				f.u.restartLedger = func() ([]byte, error) {
					f.u.triggerDropProof = func() (triggerDropProof, error) { return triggerDropProof{}, fs.ErrNotExist }
					switch c.blockedRollback {
					case "interrupted":
						// Interrupt rollback after saving the refusal but before relinking current.
						healthy := filepath.Join(f.root, previous, "healthy")
						if err := os.Remove(healthy); err != nil {
							t.Fatal(err)
						}
						if err := os.Mkdir(healthy, 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(filepath.Join(healthy, "fixture"), nil, 0o600); err != nil {
							t.Fatal(err)
						}
					case "replacement":
						if err := os.Remove(filepath.Join(f.root, previous, "fleet-coordinator")); err != nil {
							t.Fatal(err)
						}
						if err := f.p.r.WriteFile(previous+"/fleet-coordinator", []byte("another binary"), 0o600); err != nil {
							t.Fatal(err)
						}
					case "corrupt":
						if err := os.WriteFile(filepath.Join(f.u.cacheDir, "trigger-drop-rollback.json"), []byte("{broken"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
					return nil, errors.New("ledger timeout")
				}
			}
			r := f.run(version)
			wantReceipt := ""
			if c.reliesOn != "" {
				archive := c.reliesOn
				if c.manifest != "" && !c.applied {
					archive = filepath.Join(triggerDropBackupDir, triggerDropBackupName)
				}
				wantReceipt = "release=" + version + " archive=" + archive
			}
			if c.blockedRollback != "" {
				if c.blockedRollback == "interrupted" {
					if r.State != "error" || !strings.Contains(str(r.Error), "cannot reset rollback health marker") ||
						!refusedSaved || f.current() != version || !slices.Equal(restartOrder, []string{version}) {
						t.Fatalf("rollback did not stop after saving its refusal: %+v current=%s restarts=%v", r, f.current(), restartOrder)
					}
					if err := os.RemoveAll(filepath.Join(f.root, previous, "healthy")); err != nil {
						t.Fatal(err)
					}
					f.u.restartLedger = func() ([]byte, error) {
						t.Fatal("a persisted refusal must not retry the ledger or denied release")
						return nil, nil
					}
					r = f.run(version)
				}
				if c.blockedRollback == "allowed" || c.blockedRollback == "interrupted" {
					if r.State != "refused" || str(r.Error) != triggerDropRestartDenied || !refusedSaved ||
						f.current() != previous || !slices.Equal(restartOrder, []string{version, previous}) {
						t.Fatalf("checked rollback did not recover: %+v current=%s restarts=%v", r, f.current(), restartOrder)
					}
					// The next timer pass observes the restored release and must not retry the denied candidate.
					if next := f.run(version); next == nil || next.State != "ok" ||
						f.current() != previous || !slices.Equal(restartOrder, []string{version, previous}) {
						t.Fatalf("timer retried denied candidate: %+v current=%s restarts=%v", next, f.current(), restartOrder)
					}
				} else if r.State != "error" || !strings.Contains(str(r.Error), "checked rollback unavailable") || refusedSaved ||
					f.current() != version || !slices.Equal(restartOrder, []string{version}) {
					t.Fatalf("unsafe rollback was not refused: %+v current=%s restarts=%v", r, f.current(), restartOrder)
				}
				if target, err := f.p.r.Readlink("previous"); err != nil || target != previous || dumped || relied != wantReceipt {
					t.Fatalf("rollback altered retained evidence: previous=%q (%v) dumped=%t relied=%q", target, err, dumped, relied)
				}
				return
			}
			if c.listenerLedger != "" {
				wantCurrent, wantState, wantRefusal := previous, "refused", triggerDropRestartDenied
				if c.listenerLedger == "t" {
					wantCurrent, wantState, wantRefusal = version, "ok", ""
				}
				if string(r.State) != wantState || str(r.Error) != wantRefusal ||
					f.current() != wantCurrent || refusedSaved != (wantRefusal != "") ||
					listenerCalls != 1 || !slices.Equal(restartOrder, []string{wantCurrent}) {
					t.Fatalf("listener recovery: %+v current=%s listener=%d restarts=%v saved=%t",
						r, f.current(), listenerCalls, restartOrder, refusedSaved)
				}
				return
			}
			if c.moved {
				got, currentErr := f.p.r.Readlink("current")
				_, previousErr := f.p.r.Readlink("previous")
				if r.State != "error" || !strings.Contains(str(r.Error), "changed after verification") ||
					currentErr != nil || got != unchecked || !errors.Is(previousErr, fs.ErrNotExist) || f.restarts != 1 ||
					dumped || relied != wantReceipt {
					t.Fatalf("racing link change: result=%+v current=%q (%v) previous error=%v restarts=%d dumped=%t relied=%q",
						r, got, currentErr, previousErr, f.restarts, dumped, relied)
				}
				return
			}
			if c.unhealthy {
				saved, err := f.p.r.Readlink("previous")
				wantRefusal := triggerDropRestartDenied
				if c.exhaustedLedger == "t" {
					wantRefusal = "unhealthy"
				}
				if r.State != "refused" || str(r.Error) != wantRefusal || f.current() != previous ||
					err != nil || saved != previous || f.restarts != 5 || !refusedSaved ||
					dumped || relied != wantReceipt {
					t.Fatalf("guarded rollback: result=%+v current=%s previous=%q (%v) restarts=%d dumped=%t relied=%q",
						r, f.current(), saved, err, f.restarts, dumped, relied)
				}
				return
			}
			if c.wantError != "" {
				if r.State != "error" || !strings.Contains(str(r.Error), c.wantError) || f.current() != previous || dumped || f.restarts != 1 || relied != wantReceipt {
					t.Fatalf("guarded install: result=%+v current=%s restarts=%d dumped=%t relied=%q", r, f.current(), f.restarts, dumped, relied)
				}
				return
			}
			if r.State != "ok" || dumped != c.dump || relied != wantReceipt {
				t.Fatalf("%+v, dumped=%t want %t, reused=%q want %q", r, dumped, c.dump, relied, wantReceipt)
			}
		})
	}
}

func appliedGuardedRollback(t *testing.T) {
	const previous = "1.261110.9"
	const candidate = "1.261111.0"
	for _, tc := range []struct {
		name, wantError                            string
		interrupt, beforeRelink, appliedExhaustion bool
		unproven, pending, replace                 bool
	}{
		{name: "third start then unknown ledger"},
		{name: "resume after relink before restarting previous", interrupt: true},
		{name: "applied exhaustion resume after relink before restarting previous", appliedExhaustion: true, interrupt: true},
		{name: "applied exhaustion resume after saving refusal before relink", appliedExhaustion: true, beforeRelink: true},
		{name: "applied exhaustion keeps rollback without prior fenced proof", appliedExhaustion: true, unproven: true},
		{name: "applied exhaustion resumes the unfenced pair only with fresh applied ledger", appliedExhaustion: true, beforeRelink: true, unproven: true},
		{name: "no installed guarded proof", unproven: true, wantError: "no checked first-start fence"},
		{name: "previous executable replaced", replace: true, wantError: "SHA-256 changed"},
		{name: "previous carries known pending drop", pending: true, wantError: "previous also carries the pending migration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.p.name, f.p.dump = "coordinator", true
			f.u.cacheDir = t.TempDir()
			f.manifestFields = `,"guardedTriggerDrop":true`
			f.u.migrates = func(string) (databasePlan, error) {
				return databasePlan{mode: backupSkip, triggerDropApplied: true}, nil
			}
			f.u.restartLedger = func() ([]byte, error) { return []byte("t\n"), nil }
			f.u.triggerDropProof = func() (triggerDropProof, error) {
				t.Fatal("the previously applied switch must not request a pending migration permit")
				return triggerDropProof{}, fs.ErrNotExist
			}
			f.release(previous, 0)
			if r := f.run(previous); r == nil || r.State != "ok" {
				t.Fatalf("previous install: %+v", r)
			}
			if tc.unproven {
				if err := os.Remove(filepath.Join(f.u.cacheDir, "trigger-drop-rollback.json")); err != nil {
					t.Fatal(err)
				}
			}
			f.release(candidate, 0)
			var candidateStarts, rollbackStarts, firstStartListeners, closedListeners int
			var interrupted bool
			f.p.guardFirstStart = true
			f.u.listenFirstStart = func(_ *part, _ triggerDropGuard, version string) (func(), error) {
				if version != candidate {
					t.Fatalf("opened a first-start listener for rollback %s", version)
				}
				firstStartListeners++
				return func() { closedListeners++ }, nil
			}
			f.p.restart = func() error {
				switch f.current() {
				case candidate:
					candidateStarts++
				case previous:
					if firstStartListeners != 3 || closedListeners != firstStartListeners {
						t.Fatal("rollback started with an active first-start listener")
					}
					if tc.interrupt && !interrupted {
						interrupted = true
						return errors.New("fixture stopped after relinking previous")
					}
					rollbackStarts++
				default:
					t.Fatalf("unexpected restart of %s", f.current())
				}
				return nil
			}
			observed := time.Now()
			f.u.now = func() time.Time { return observed }
			f.p.health = func(version string) probe {
				if version == candidate || tc.interrupt && rollbackStarts == 0 {
					observed = observed.Add(f.u.window)
					return down
				}
				return up
			}
			f.u.restartLedger = func() ([]byte, error) {
				if candidateStarts < 3 || tc.appliedExhaustion {
					return []byte("t\n"), nil
				}
				if tc.pending {
					return []byte("f\n"), nil
				}
				if tc.replace {
					if err := f.p.r.Remove(previous + "/fleet-coordinator"); err != nil {
						t.Fatal(err)
					}
					if err := f.p.r.WriteFile(previous+"/fleet-coordinator", []byte("replacement coordinator"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return nil, errors.New("fixture ledger timeout after third start")
			}
			stateFile := filepath.Join(f.u.cacheDir, "fixture-state.json")
			f.p.saveState = func() error {
				if f.current() != candidate || f.p.st.Refused[candidate] != "unhealthy" {
					t.Fatal("the ordinary refusal must be persisted before relinking previous")
				}
				if err := writeJSON(stateFile, f.p.st, 0o600); err != nil {
					return err
				}
				if tc.beforeRelink && !interrupted {
					interrupted = true
					healthy := previous + "/healthy"
					if err := f.p.r.Remove(healthy); err != nil {
						t.Fatal(err)
					}
					if err := f.p.r.Mkdir(healthy, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := f.p.r.WriteFile(healthy+"/fixture", nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			r := f.run(candidate)
			previousLink, err := f.p.r.Readlink("previous")
			if err != nil || previousLink != previous {
				t.Fatalf("previous link=%q (%v), expected %s", previousLink, err, previous)
			}
			if candidateStarts != 3 || firstStartListeners != 3 {
				t.Fatalf("candidate starts=%d listeners=%d result=%+v", candidateStarts, firstStartListeners, r)
			}
			if tc.wantError != "" {
				if r.State != "error" || !strings.Contains(str(r.Error), tc.wantError) ||
					f.current() != candidate || rollbackStarts != 0 || f.p.st.Refused[candidate] != "" {
					t.Fatalf("unexpected recovery: %+v current=%s rollback starts=%d", r, f.current(), rollbackStarts)
				}
				return
			}
			var saved State
			if !readJSON(stateFile, &saved) || saved.Refused[candidate] != "unhealthy" {
				t.Fatalf("ordinary rollback refusal not retained: %+v", saved.Refused)
			}
			if tc.interrupt && (!interrupted || rollbackStarts != 0) {
				t.Fatal("the fixture did not interrupt the rollback restart")
			}
			f.p.st = &saved
			var resumedLedgerReads int
			f.u.restartLedger = func() ([]byte, error) {
				if tc.beforeRelink && tc.unproven && resumedLedgerReads == 0 {
					resumedLedgerReads++
					return []byte("t\n"), nil
				}
				t.Fatal("a timer finishing the proved applied rollback must not gate it on the unavailable ledger")
				return nil, nil
			}
			if tc.beforeRelink {
				if !interrupted || r.State != "error" || !strings.Contains(str(r.Error), "cannot reset rollback health marker") ||
					f.current() != candidate || rollbackStarts != 0 {
					t.Fatalf("the fixture did not interrupt before relinking: %+v current=%s", r, f.current())
				}
				if err := f.p.r.RemoveAll(previous + "/healthy"); err != nil {
					t.Fatal(err)
				}
				r = f.run(candidate)
			}
			if r.State != "refused" || str(r.Error) != "unhealthy" || f.current() != previous {
				t.Fatalf("ordinary rollback failed: %+v current=%s", r, f.current())
			}
			if _, err := f.p.r.Stat(previous + "/healthy"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("rollback kept a stale healthy marker: %v", err)
			}
			if resumed := f.run(candidate); resumed == nil || resumed.State != "ok" || f.current() != previous ||
				candidateStarts != 3 || rollbackStarts != 1 || firstStartListeners != 3 {
				t.Fatalf("timer result=%+v current=%s candidate starts=%d rollback starts=%d listeners=%d",
					resumed, f.current(), candidateStarts, rollbackStarts, firstStartListeners)
			}
			if tc.beforeRelink && tc.unproven && resumedLedgerReads != 1 {
				t.Fatal("resuming the unfenced pair did not recheck the applied ledger")
			}
		})
	}
}

// Own test O7: an update installs only what fits and runs, and leaves the files of a running worker.
func TestInstall(t *testing.T) {
	t.Run("UI for its backend", uiNeedsItsBackend)
	t.Run("staged UI", stagedUIIsCheckedAgain)
	t.Run("agent program", harnessMustRun)
	t.Run("tool pin", badToolPinDoesNotHoldTheRelease)
	t.Run("running worker", runningWorkerKeepsItsRelease)
	t.Run("design capture", designCaptureKeepsItsTools)
	t.Run("stopped coordinator", stoppedCoordinatorTakesAReleaseAndRollsBack)
	t.Run("manual rollback locks the release directory", manualRollbackLocksReleases)
	t.Run("resumed guarded coordinator", resumedGuardedCoordinator)
	t.Run("applied guarded rollback", appliedGuardedRollback)
}

// A crash after switching the links leaves the installed release but may leave
// neither a staged tree nor any real start of the new coordinator.
func resumedGuardedCoordinator(t *testing.T) {
	const candidate = "1.261111.0"
	const previous = "1.261110.9"
	commit := strings.Repeat("a", 40)
	t.Run("restart uses the local peer client", func(t *testing.T) {
		cmd := restartTriggerDropCommand(t.Context())
		want := []string{"/usr/sbin/runuser", "-u", "fleet", "--", "/usr/bin/env", "-i",
			"PATH=/usr/bin:/bin", "LC_ALL=C", "PGPASSFILE=/dev/null", "PGCONNECT_TIMEOUT=3",
			"PGOPTIONS=-c statement_timeout=4000 -c default_transaction_read_only=on",
			"/usr/bin/psql", "-XwAt", "-v", "ON_ERROR_STOP=1", "-h", "/var/run/postgresql", "-p", "5432", "-U", "fleet", "-d", "fleet",
			"-c", "SELECT EXISTS (SELECT FROM public.schema_migration WHERE id = '" + guardedTriggerDrop + "')"}
		if cmd.Path != want[0] || !slices.Equal(cmd.Args, want) {
			t.Fatalf("unexpected restart ledger command: %s %v", cmd.Path, cmd.Args)
		}
	})
	for _, c := range []struct {
		name, wantError                                                          string
		expired, revoked, unknown, malformed, applied, broken, healthy, ordinary bool
	}{
		{name: "expired backup", expired: true, wantError: "restore-tested"},
		{name: "revoked pair", revoked: true, wantError: "proof withdrawn"},
		{name: "unavailable ledger", unknown: true, wantError: "ledger unavailable"},
		{name: "ambiguous ledger", malformed: true, wantError: "cannot establish"},
		{name: "fresh exact pair"},
		{name: "already applied without proof", applied: true, revoked: true, expired: true},
		{name: "unhealthy guarded candidate stops without a checked rollback receipt", broken: true},
		{name: "unhealthy ordinary coordinator uses the ordinary rollback", broken: true, ordinary: true},
		{name: "healthy coordinator is observed without restarting", healthy: true},
		{name: "ordinary coordinator resumes without the restart ledger", ordinary: true, revoked: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.p.name, f.p.dump = "coordinator", true
			f.p.stage = t.TempDir()
			f.u.cacheDir = t.TempDir()
			r := f.p.r
			write := func(root *os.Root, path string, data []byte) {
				t.Helper()
				if err := root.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			identity := func(ver string, guarded bool) triggerDropIdentity {
				t.Helper()
				if err := r.Mkdir(ver, 0o700); err != nil {
					t.Fatal(err)
				}
				data, err := json.Marshal(triggerDropManifest{
					Version: ver, Commit: commit, CheckedWith: []string{previous}, GuardedTriggerDrop: guarded,
				})
				if err != nil {
					t.Fatal(err)
				}
				write(r, ver+"/release.json", data)
				binary := []byte("synthetic coordinator " + ver)
				write(r, ver+"/fleet-coordinator", binary)
				digest := sha256.Sum256(binary)
				return triggerDropIdentity{ver, commit, hex.EncodeToString(digest[:])}
			}
			proof := triggerDropProof{
				Candidate: identity(candidate, !c.ordinary), Rollback: identity(previous, false),
				Evidence: "synthetic rollback report", EvidenceSHA256: strings.Repeat("b", 64),
			}
			write(r, previous+"/healthy", []byte("healthy"))
			if err := errors.Join(relink(r, "current", candidate), relink(r, "previous", previous)); err != nil {
				t.Fatal(err)
			}
			f.u.migrates = func(string) (databasePlan, error) {
				t.Fatal("resume must not run the installed coordinator to read migrations")
				return databasePlan{}, nil
			}
			f.u.restartLedger = func() ([]byte, error) {
				if c.healthy || c.ordinary {
					t.Fatal("a healthy or ordinary coordinator was checked for restart")
				}
				if c.unknown {
					return nil, errors.New("ledger unavailable")
				}
				if c.malformed {
					return []byte("t\nf"), nil
				}
				if c.applied {
					return []byte("t\n"), nil
				}
				if c.broken && f.restarts >= 3 {
					path := filepath.Join(f.u.cacheDir, "trigger-drop-rollback.json")
					if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
						t.Fatal(err)
					}
				}
				return []byte("f\n"), nil
			}
			f.u.triggerDropProof = func() (triggerDropProof, error) {
				if c.revoked {
					return triggerDropProof{}, errors.New("proof withdrawn")
				}
				return proof, nil
			}
			now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
			f.u.now = func() time.Time { return now }
			f.u.backupDir = t.TempDir()
			snapshotAt := now.Add(-time.Hour)
			if c.expired {
				snapshotAt = now.Add(-25 * time.Hour)
			}
			proof.Backup = writeQualifiedTriggerDropBackup(t, f.u.backupDir, snapshotAt, true)
			guardedPrevious := false
			if err := f.u.saveTriggerDropRollback(triggerDropRollback{
				Candidate: proof.Candidate, Rollback: proof.Rollback, RollbackGuarded: &guardedPrevious,
				CandidateStartFenced: true, ProofSeal: proof.seal(),
			}); err != nil {
				t.Fatal(err)
			}
			f.p.health = func(ver string) probe {
				if ver != candidate || c.healthy || f.restarts > 0 && !c.broken {
					return up
				}
				now = now.Add(f.u.window)
				return down
			}

			if c.wantError != "" {
				for range 3 {
					result := f.run(candidate)
					if result == nil || result.State != "error" || !strings.Contains(str(result.Error), c.wantError) || f.restarts != 0 {
						t.Fatalf("resume did not stop before restart: %+v; restarts=%d", result, f.restarts)
					}
				}
				if _, err := r.Stat(candidate + "/starts"); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("a blocked resume changed the start count: %v", err)
				}
			} else {
				result := f.run(candidate)
				if c.broken && c.ordinary {
					// The initial unhealthy resume probe consumes an ordinary attempt without
					// restarting: two candidate restarts and one rollback restart follow.
					starts, startsErr := r.ReadFile(candidate + "/starts")
					saved, previousErr := r.Readlink("previous")
					if result == nil || result.State != "refused" || str(result.Error) != "unhealthy" ||
						f.current() != previous || saved != previous || previousErr != nil ||
						f.restarts != 3 || string(starts) != "3\n" || startsErr != nil {
						t.Fatalf("ordinary resume did not roll back to %s: %+v; current=%s previous=%q (%v) restarts=%d starts=%q (%v)",
							previous, result, f.current(), saved, previousErr, f.restarts, starts, startsErr)
					}
					return
				}
				if c.broken {
					saved, err := r.Readlink("previous")
					if result == nil || result.State != "error" || !strings.Contains(str(result.Error), "checked rollback unavailable") ||
						f.current() != candidate || err != nil || saved != previous || f.restarts != 3 {
						t.Fatalf("guarded resume used unchecked rollback: %+v; current=%s restarts=%d", result, f.current(), f.restarts)
					}
					return
				}
				wantStarts := 1
				if c.healthy {
					wantStarts = 0
				}
				if result == nil || result.State != "ok" || f.restarts != wantStarts {
					t.Fatalf("resume did not start qualified coordinator: %+v; restarts=%d", result, f.restarts)
				}
			}
			if saved, err := r.Readlink("previous"); err != nil || saved != previous || f.current() != candidate {
				t.Fatalf("resume changed release links: current=%s previous=%q (%v)", f.current(), saved, err)
			}
		})
	}
}

// Requirement (FLT-137): with the coordinator stopped, the updater alone installs a published release, goes back from
// one that does not start, and puts the latest one back after a relink by hand while its timer still runs.
func stoppedCoordinatorTakesAReleaseAndRollsBack(t *testing.T) {
	f := newFixture(t)
	starts := map[string]bool{"1.261111.0": true, "1.261111.2": true}
	serving := "" // the version the stand's coordinator answers as; "" is stopped
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serving == "" {
			panic(http.ErrAbortHandler)
		}
		fmt.Fprintf(w, `{"version":%q,"database":"ok"}`, serving)
	}))
	t.Cleanup(coord.Close)
	f.u.coordURL, f.u.gatewayURL, f.u.guardURL = coord.URL, coord.URL, ""
	f.p.name, f.p.health, f.p.coordinatorHealth = "coordinator", nil, f.u.coordinatorHealth
	f.p.drainHome = "/nonexistent" // a stopped service listens on no drain socket; a short path fits a unix address
	f.p.restart = func() error {
		serving = ""
		if starts[f.current()] {
			serving = f.current()
		}
		return nil
	}
	f.release("1.261111.0", 0)
	if r := f.run("1.261111.0"); r == nil || r.State != "ok" {
		t.Fatalf("first install: %+v", r)
	}
	for _, step := range []struct {
		version, state, current string
	}{{"1.261111.1", "refused", "1.261111.0"}, {"1.261111.2", "ok", "1.261111.2"}} {
		serving = "" // the running release has crashed
		if _, on := f.u.coordinatorSelf(); on != "on" {
			t.Fatalf("a stopped coordinator holds updates: %q", on)
		}
		f.release(step.version, 0)
		if r := f.run(step.version); r == nil || string(r.State) != step.state || f.current() != step.current {
			t.Fatalf("%s: %+v, current %s", step.version, r, f.current())
		}
	}
	if serving != "1.261111.2" {
		t.Fatalf("coordinator serves %q", serving)
	}
	if err := relink(f.p.r, "current", "1.261111.0"); err != nil { // as install-release.sh --rollback does
		t.Fatal(err)
	}
	if r := f.run("1.261111.2"); r == nil || r.State != "ok" || f.current() != "1.261111.2" {
		t.Fatalf("after a relink by hand: %+v, current %s", r, f.current())
	}
}

// A release whose pinned CLI does not run here (another version, a failed start) is refused and the
// host stays on its release; one that answers its version installs.
func harnessMustRun(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root does not run vendor CLIs")
	}
	for _, c := range []struct {
		name, script, state string
	}{
		{"answers", "#!/bin/sh\necho 'cli 1.2.3'\n", "ok"},
		{"other version", "#!/bin/sh\necho 'cli 1.2.2'\n", "refused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(c.script)) }))
			t.Cleanup(tls.Close)
			f.u.client = tls.Client()
			vendorOrigins(t, tls.URL)
			sum := sha256.Sum256([]byte(c.script))
			asset := `{"version":"1.2.3","url":"` + tls.URL + `/cli","sha256":"` + hex.EncodeToString(sum[:]) + `"}`
			pins := `{"enabled":true,"targets":{"linux-amd64":{"codex":` + asset + `,"claude":` + asset + `,"antigravity":` + asset + `}}}`
			f.release("1.261111.0", 0, []byte(pins))
			r := f.run("1.261111.0")
			if r == nil || string(r.State) != c.state || c.state == "refused" && (!strings.Contains(str(r.Error), "harness-version") || f.current() != "") {
				t.Fatalf("%+v current %q", r, f.current())
			}
		})
	}
}

// Risk: one bad tool pin holds every release back.
func badToolPinDoesNotHoldTheRelease(t *testing.T) {
	f := newFixture(t)
	payload := []byte("#!/bin/sh\necho v26.1.0\n")
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(payload) }))
	t.Cleanup(tls.Close)
	f.u.client = tls.Client()
	vendorOrigins(t, tls.URL)
	sum := sha256.Sum256(payload)
	pins := []string{}
	for _, name := range harnessrelease.Tools.Names {
		pins = append(pins, `"`+name+`":{"version":"26.1.1","url":"`+tls.URL+`/tool","sha256":"`+hex.EncodeToString(sum[:])+`"}`)
	}
	f.release("1.261111.0", 0, []byte(`{"enabled":false}`), []byte(`{"enabled":true,"targets":{"linux-amd64":{`+strings.Join(pins, ",")+`}}}`))
	if r := f.run("1.261111.0"); r == nil || r.State != "ok" || f.current() != "1.261111.0" {
		t.Fatalf("%+v current %q", r, f.current())
	}
	if exists(filepath.Join(f.root, "tools", "node", hex.EncodeToString(sum[:]))) {
		t.Fatal("a tool of another version was installed")
	}
}

// vendorOrigins lets every component download from a test server for the test's duration.
func vendorOrigins(t *testing.T, url string) {
	for _, k := range harnessrelease.Kinds {
		saved := maps.Clone(k.Origins)
		for name := range k.Origins {
			k.Origins[name] = url + "/"
		}
		t.Cleanup(func() { maps.Copy(k.Origins, saved) })
	}
}

// writableOnCleanup gives the owner write permission on every directory under dir before the test's TempDir cleanup, as
// cached payloads have read-only directories.
func writableOnCleanup(t *testing.T, dir string) {
	t.Cleanup(func() {
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(path, 0o755)
			}
			return nil
		})
	})
}

// Risk: a tool update removes the tools of the installed design capture, and every capture is refused.
func designCaptureKeepsItsTools(t *testing.T) {
	f := newFixture(t)
	f.u.captureDir = t.TempDir()
	record := filepath.Join(f.u.captureDir, "current", "deploy", "design-verifier", "host-payload.json")
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		t.Fatal(err)
	}
	used, old := filepath.Join(f.root, "tools", "node", "used"), filepath.Join(f.root, "tools", "node", "old")
	for _, c := range []struct {
		record string
		stays  bool
	}{
		{"", true}, // absent
		{`{"pins":{`, true},
		{`{"pins":{"node":"used","chromium":"c"}}`, true},
		{`{"pins":{"node":"used","chromium":"c","playwright":"p"}}`, false},
	} {
		if err := errors.Join(os.MkdirAll(used, 0o755), os.MkdirAll(old, 0o755)); err != nil {
			t.Fatal(err)
		}
		if c.record != "" {
			if err := os.WriteFile(record, []byte(c.record), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		f.u.pruneHarnesses(f.p)
		if !exists(used) || exists(old) != c.stays {
			t.Errorf("record %q: the capture's tool is there: %t; another old tool is there: %t, want %t", c.record, exists(used), exists(old), c.stays)
		}
	}
}

func runningWorkerKeepsItsRelease(t *testing.T) {
	f := newFixture(t)
	dataDir := t.TempDir()
	f.p.dataDir = dataDir

	f.release("1.261111.0", 0)
	if r := f.run("1.261111.0"); r == nil || string(r.State) != "ok" {
		t.Fatalf("first install: %+v", r)
	}
	locksDir := filepath.Join(dataDir, "active-releases")
	if err := os.MkdirAll(locksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(locksDir, "1.261111.0.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	f.release("1.261111.1", 0)
	f.release("1.261111.2", 0)
	if r := f.run("1.261111.1"); r == nil || string(r.State) != "ok" {
		t.Fatalf("second install: %+v", r)
	}
	if r := f.run("1.261111.2"); r == nil || string(r.State) != "ok" {
		t.Fatalf("third install: %+v", r)
	}
	// 1.261111.0 is no longer current/previous, but must remain on disk while LOCK_SH is held.
	if _, err := os.Stat(filepath.Join(f.root, "1.261111.0")); err != nil {
		t.Fatalf("pinned release pruned while lock held: %v", err)
	}
	if got, err := activeReleaseLocks(dataDir); err != nil || !got["1.261111.0"] {
		t.Fatalf("activeReleaseLocks = %v, %v, want 1.261111.0", got, err)
	}
	lf.Close()

	// Without a readable lock folder the releases in use are unknown: updates go on, nothing is deleted, and the log
	// says why once.
	var said bytes.Buffer
	log.SetOutput(&said)
	defer log.SetOutput(os.Stderr)
	aside := locksDir + "-aside"
	if err := os.Rename(locksDir, aside); err != nil {
		t.Fatal(err)
	}
	for i, unreadable := range []func() error{
		func() error { return nil },                                // missing, as on a new host
		func() error { return os.WriteFile(locksDir, nil, 0o600) }, // not a folder, so root cannot read it either
	} {
		if err := unreadable(); err != nil {
			t.Fatal(err)
		}
		said.Reset()
		ver := fmt.Sprintf("1.261111.%d", 3+i)
		f.release(ver, 0)
		if r := f.run(ver); r == nil || string(r.State) != "ok" {
			t.Fatalf("install %s without readable locks: %+v", ver, r)
		}
		f.run(ver)
		if _, err := os.Stat(filepath.Join(f.root, "1.261111.0")); err != nil {
			t.Fatalf("release deleted without readable locks: %v", err)
		}
		if n := strings.Count(said.String(), "old releases stay"); n != 1 {
			t.Fatalf("the reason is logged %d times:\n%s", n, said.String())
		}
	}
	if err := errors.Join(os.Remove(locksDir), os.Rename(aside, locksDir)); err != nil {
		t.Fatal(err)
	}

	// With the folder readable and no lock held, the next cycle prunes 1.261111.0 and cleans up its lock file.
	f.release("1.261111.5", 0)
	if r := f.run("1.261111.5"); r == nil || string(r.State) != "ok" {
		t.Fatalf("install with readable locks: %+v", r)
	}
	if exists(filepath.Join(f.root, "prune-held")) {
		t.Fatal("the note outlives its reason")
	}
	if _, err := os.Stat(filepath.Join(f.root, "1.261111.0")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unpinned release still exists: %v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale release lock still exists: %v", err)
	}
	// An empty folder is an answer too: nothing is in use.
	if left, err := os.ReadDir(locksDir); err != nil || len(left) != 0 {
		t.Fatalf("lock folder: %v, %v", left, err)
	}
	if err := os.Mkdir(filepath.Join(f.root, "1.261111.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.run("1.261111.5")
	if exists(filepath.Join(f.root, "1.261111.0")) {
		t.Fatal("an empty lock folder stopped the deletion")
	}
}
