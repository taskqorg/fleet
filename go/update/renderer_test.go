package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func (f *fixture) rendererRelease(version string) (rendererApproval, []byte) {
	f.t.Helper()
	a := rendererApproval{Project: "fleet", Host: contract.DesignCaptureHost, RequestID: "qualification-test",
		ReleaseVersion: version, ReleaseCommit: strings.Repeat("1", 40)}
	var buf bytes.Buffer
	gzipWriter := gzip.NewWriter(&buf)
	tarWriter := tar.NewWriter(gzipWriter)
	add := func(path, content string) {
		f.t.Helper()
		if err := tarWriter.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: int64(len(content))}); err != nil {
			f.t.Fatal(err)
		}
		if _, err := io.WriteString(tarWriter, content); err != nil {
			f.t.Fatal(err)
		}
	}
	release, err := json.Marshal(rendererRelease{Version: version, Commit: a.ReleaseCommit, Target: "linux-amd64"})
	if err != nil {
		f.t.Fatal(err)
	}
	add("release.json", string(release))
	for _, name := range rendererComponents {
		add("deploy/design-verifier/"+name, "invented fixture "+name)
	}
	add("unexpected.sh", "invented file outside the install allowlist")
	if err := tarWriter.Close(); err != nil {
		f.t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		f.t.Fatal(err)
	}
	file := "fleet-" + version + "-linux-amd64.tgz"
	digest := sha256.Sum256(buf.Bytes())
	a.ReleaseSHA = hex.EncodeToString(digest[:])
	sums := []byte(a.ReleaseSHA + "  " + file + "\n")
	at := "/download/v" + version + "/"
	f.files[at+file], f.files[at+"SHA256SUMS"], f.files[at+"SHA256SUMS.sig"] = buf.Bytes(), sums, ed25519.Sign(f.priv, sums)
	manifest := []byte(`{"releaseCommit":"` + a.ReleaseCommit + `","releaseSha256":"` + a.ReleaseSHA + `"}`)
	digest = sha256.Sum256(manifest)
	a.LaunchSHA = hex.EncodeToString(digest[:])
	return a, manifest
}

func TestRendererApprovalAbsentOrForeignScope(t *testing.T) {
	f := newFixture(t)
	if err := f.u.rendererPass(f.root, contract.DesignCaptureHost, ""); err != nil {
		t.Fatal(err)
	}
	var result contract.RendererQualification
	receipt := filepath.Join(f.root, contract.RendererReadinessFilename)
	if !readJSON(receipt, &result) || result.State != contract.RendererQualificationStateDormant ||
		exists(filepath.Join(f.root, "renderer")) || len(f.served) != 0 {
		t.Fatalf("absent release had side effects: %+v", result)
	}
	a, _ := f.rendererRelease("1.261129.1")
	raw, _ := json.Marshal(a)
	if _, ok := decodeRendererApproval(raw, a.Host, "linux-amd64"); !ok {
		t.Fatal("valid fixed approval refused")
	}
	for _, bad := range []rendererApproval{
		{Project: "other", Host: a.Host, RequestID: a.RequestID, ReleaseVersion: a.ReleaseVersion,
			ReleaseCommit: a.ReleaseCommit, ReleaseSHA: a.ReleaseSHA, LaunchSHA: a.LaunchSHA},
		{Project: "fleet", Host: "other", RequestID: a.RequestID, ReleaseVersion: a.ReleaseVersion,
			ReleaseCommit: a.ReleaseCommit, ReleaseSHA: a.ReleaseSHA, LaunchSHA: a.LaunchSHA},
	} {
		raw, _ := json.Marshal(bad)
		if _, ok := decodeRendererApproval(raw, a.Host, "linux-amd64"); ok {
			t.Fatalf("foreign approval accepted: %+v", bad)
		}
	}
	for _, scope := range [][2]string{{"another-host", "linux-amd64"}, {a.Host, "darwin-arm64"}} {
		if _, ok := decodeRendererApproval(raw, scope[0], scope[1]); ok {
			t.Fatalf("approval accepted on %v", scope)
		}
	}
	raw = append(raw[:len(raw)-1], []byte(`,"command":"invented"}`)...)
	if _, ok := decodeRendererApproval(raw, a.Host, "linux-amd64"); ok {
		t.Fatal("arbitrary command field accepted")
	}
}

func TestRendererIdentitiesAndSignatureGate(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		breakInput  func(*fixture, *rendererApproval, *[]byte)
	}{
		{"unsigned", "refused", func(f *fixture, a *rendererApproval, _ *[]byte) {
			delete(f.files, "/download/v"+a.ReleaseVersion+"/SHA256SUMS.sig")
		}},
		{"bad signature", "refused", func(f *fixture, a *rendererApproval, _ *[]byte) {
			f.files["/download/v"+a.ReleaseVersion+"/SHA256SUMS.sig"][0] ^= 1
		}},
		{"wrong digest", "refused", func(_ *fixture, a *rendererApproval, _ *[]byte) {
			a.ReleaseSHA = strings.Repeat("2", 64)
		}},
		{"wrong commit", "refused", func(_ *fixture, a *rendererApproval, _ *[]byte) {
			a.ReleaseCommit = strings.Repeat("2", 40)
		}},
		{"wrong launch", "staged", func(_ *fixture, _ *rendererApproval, launch *[]byte) {
			*launch = []byte("invented unapproved manifest")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			a, launch := f.rendererRelease("1.261129.1")
			tc.breakInput(f, &a, &launch)
			out, _ := f.u.qualifyRenderer(f.root, a, func() ([]byte, error) { return launch, nil },
				func(rendererApproval, [32]byte, func() error) (*contract.RendererWorkerChecks, error) {
					t.Fatal("unapproved identity started a guest")
					return nil, nil
				})
			bound := exists(filepath.Join(f.root, "request-"+a.RequestID+".json"))
			if string(out.State) != tc.state || bound != (tc.state == "staged") {
				t.Fatalf("approval reached unexpected state: %+v", out)
			}
		})
	}
}

func TestRendererSameRequestDoesNotRepeatOrReplacePriorSignedStage(t *testing.T) {
	f := newFixture(t)
	a, launch := f.rendererRelease("1.261129.1")
	manifest := func() ([]byte, error) { return launch, nil }
	calls := 0
	probe := func(_ rendererApproval, digest [32]byte, claim func() error) (*contract.RendererWorkerChecks, error) {
		if err := claim(); err != nil {
			return nil, err
		}
		calls++
		if digest != sha256.Sum256([]byte("invented fixture vm-broker.py")) {
			t.Fatal("wrong staged broker identity")
		}
		return &contract.RendererWorkerChecks{WorkerUid: 990, WorkerGid: 990, Cleanup: true}, nil
	}
	staged, err := f.u.qualifyRenderer(f.root, a, manifest, func(rendererApproval, [32]byte, func() error) (*contract.RendererWorkerChecks, error) {
		return nil, errRendererProbeNotAdmitted
	})
	if err != nil || staged.State != "staged" || str(staged.Reason) != "broker_not_admitted" {
		t.Fatalf("pre-dispatch busy was not safe to retry: %+v %v", staged, err)
	}
	for range 2 {
		report, err := f.u.qualifyRenderer(f.root, a, manifest, probe)
		if err != nil || report.State != "checked" || report.Checks == nil || !report.Checks.Cleanup {
			t.Fatalf("qualified result %+v %v", report, err)
		}
	}
	if calls != 1 || exists(filepath.Join(f.root, a.ReleaseSHA, "unexpected.sh")) {
		t.Fatalf("unexpected install or repeated probe: %d", calls)
	}
	second, secondLaunch := f.rendererRelease("1.261129.2")
	report, _ := f.u.qualifyRenderer(f.root, second, manifest, probe)
	if report.State != "refused" || str(report.Reason) != "request_conflict" || calls != 1 {
		t.Fatalf("same request accepted with a changed tuple: %+v", report)
	}
	second.RequestID = "second-qualified-test"
	manifest = func() ([]byte, error) { return secondLaunch, nil }
	unconfirmed := func(_ rendererApproval, _ [32]byte, claim func() error) (*contract.RendererWorkerChecks, error) {
		if err := claim(); err != nil {
			return nil, err
		}
		calls++
		return nil, errors.New("invented lost response")
	}
	for range 2 {
		report, _ := f.u.qualifyRenderer(f.root, second, manifest, unconfirmed)
		if report.State != "unconfirmed" || report.Checks != nil {
			t.Fatalf("unknown probe outcome recorded as success: %+v", report)
		}
	}
	if calls != 2 || !exists(filepath.Join(f.root, a.ReleaseSHA, "vm-broker.py")) {
		t.Fatalf("uncertain probe was retried or prior stage removed: %d", calls)
	}
}

func TestRendererProbeRequiresExactIdentityAndCleanEOF(t *testing.T) {
	for _, scenario := range []string{"valid", "scratch_unavailable", "wrong_launch", "trailing", "wrong_uid", "worker_error", "busy", "legacy", "wrong_ready_launch", "wrong_ready_broker", "wrong_ready_nonce", "claim_sync_error"} {
		t.Run(scenario, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			launch, broker := sha256.Sum256([]byte("launch")), sha256.Sum256([]byte("broker"))
			client.SetDeadline(time.Now().Add(time.Second))
			server.SetDeadline(time.Now().Add(time.Second))
			result := make(chan error, 1)
			go func() {
				defer server.Close()
				result <- serveRendererProbeFixture(server, scenario, launch, broker)
			}()
			claims := 0
			syncErr := errors.New("invented claim fsync failure")
			checks, err := rendererExchange(client, hex.EncodeToString(launch[:]), broker, func() error {
				claims++
				if scenario == "claim_sync_error" {
					return syncErr
				}
				return nil
			})
			client.Close()
			if serverErr := <-result; serverErr != nil && !errors.Is(serverErr, io.ErrClosedPipe) {
				t.Fatal(serverErr)
			}
			valid := scenario == "valid" || scenario == "scratch_unavailable"
			if valid != (err == nil) || valid && (checks == nil || !checks.Cleanup) {
				t.Fatalf("qualification %+v %v", checks, err)
			}
			retry := scenario == "busy" || scenario == "legacy" || strings.HasPrefix(scenario, "wrong_ready_")
			if retry != errors.Is(err, errRendererProbeNotAdmitted) || retry != (claims == 0) {
				t.Fatalf("unexpected admission or claim: claims=%d, error=%v", claims, err)
			}
			if scenario == "claim_sync_error" && !errors.Is(err, syncErr) {
				t.Fatalf("did not preserve fsync error: %v", err)
			}
			if scenario == "scratch_unavailable" && (checks.Git != nil || checks.Tar != nil) {
				t.Fatal("unrun checks reported as observed")
			}
		})
	}
}

func serveRendererProbeFixture(server net.Conn, scenario string, launch, broker [32]byte) error {
	challenge := [40]byte{}
	if scenario == "busy" {
		copy(challenge[:], "FVBU\x01")
		_, err := server.Write(challenge[:])
		return err
	}
	copy(challenge[:], "FVMB\x01\x00\x00\x00")
	if _, err := server.Write(challenge[:]); err != nil {
		return err
	}
	var request [144]byte
	if _, err := io.ReadFull(server, request[:]); err != nil {
		return err
	}
	if !bytes.Equal(request[80:112], launch[:]) || !bytes.Equal(request[112:], broker[:]) || string(request[:6]) != "FVQP\x01\x06" {
		return errors.New("probe did not bind the exact signed broker and launch")
	}
	if scenario == "legacy" {
		return nil // A legacy broker advertised only the generic challenge and rejected prepare.
	}
	var ready [104]byte
	copy(ready[:8], "FVQA\x01\x00\x00\x00")
	copy(ready[8:40], challenge[8:])
	copy(ready[40:72], launch[:])
	copy(ready[72:], broker[:])
	switch scenario {
	case "wrong_ready_launch":
		ready[40] ^= 1
	case "wrong_ready_broker":
		ready[72] ^= 1
	case "wrong_ready_nonce":
		ready[8] ^= 1
	}
	if _, err := server.Write(ready[:]); err != nil {
		return err
	}
	var start [40]byte
	if _, err := io.ReadFull(server, start[:]); err != nil {
		if scenario == "claim_sync_error" || strings.HasPrefix(scenario, "wrong_ready_") {
			return nil
		}
		return err
	}
	if scenario == "claim_sync_error" || strings.HasPrefix(scenario, "wrong_ready_") {
		return errors.New("invalid admission or unsynced claim sent a start")
	}
	if string(start[:8]) != "FVQG\x01\x00\x00\x00" || !bytes.Equal(start[8:], challenge[8:]) {
		return errors.New("missing nonce-bound qualification start")
	}
	if scenario == "wrong_launch" {
		launch[0] ^= 1
	}
	body := make([]byte, 9)
	binary.BigEndian.PutUint32(body[:4], 990)
	binary.BigEndian.PutUint32(body[4:8], 990)
	body[8] = 31
	if scenario == "wrong_uid" {
		body[3] ^= 1
	}
	if scenario == "scratch_unavailable" {
		body[8] = 20
	}
	var response [144]byte
	copy(response[:], "FVMR\x01\x06\x00\x00")
	if scenario == "worker_error" {
		response[6] = 2
	}
	copy(response[40:72], request[48:80])
	copy(response[72:104], launch[:])
	binary.BigEndian.PutUint64(response[104:112], 9)
	digest := sha256.Sum256(body)
	copy(response[112:], digest[:])
	if scenario == "trailing" {
		body = append(body, 0)
	}
	_, err := server.Write(append(response[:], body...))
	return err
}

func TestRendererApprovalRejectsCaseVariantsAndDuplicateKeys(t *testing.T) {
	f := newFixture(t)
	a, _ := f.rendererRelease("1.261129.1")
	raw, _ := json.Marshal(a)
	for _, name := range []string{"project", "host", "requestId", "releaseVersion", "releaseCommit", "releaseSha256", "launchSha256"} {
		key := "\"" + name + "\""
		for _, invalid := range []string{
			strings.Replace(string(raw), key, "\""+strings.ToUpper(name)+"\"", 1),
			"{" + key + ":\"invalid-first-value\"," + string(raw[1:]),
			string(raw[:len(raw)-1]) + "," + key + ":null}",
		} {
			if _, ok := decodeRendererApproval([]byte(invalid), a.Host, "linux-amd64"); ok {
				t.Fatalf("ambiguous %s approval accepted", name)
			}
		}
	}
	escaped := strings.Replace(string(raw), `"project"`, `"\u0070roject"`, 1)
	if _, ok := decodeRendererApproval([]byte(escaped), a.Host, "linux-amd64"); ok {
		t.Fatal("escaped field spelling accepted")
	}
}

func TestRendererRetainedStageRequiresAllSignedFiles(t *testing.T) {
	for _, name := range []string{"missing", "tampered", "extra", "signature", "archive", "symlink"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a, _ := f.rendererRelease("1.261129.1")
			want, err := f.u.stageRenderer(f.root, &a)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := f.u.stageRenderer(f.root, &a); err != nil || got != want {
				t.Fatalf("intact signed stage could not be reused: %v", err)
			}
			dir := filepath.Join(f.root, a.ReleaseSHA)
			file := filepath.Join(dir, "vm-guest-worker.py")
			switch name {
			case "missing":
				err = os.Remove(file)
			case "extra":
				err = os.WriteFile(filepath.Join(dir, "surprise"), []byte("fixture"), 0o400)
			case "symlink":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				err = os.Symlink("vm-broker.py", file)
			default:
				if name == "signature" {
					file = filepath.Join(dir, "SHA256SUMS.sig")
				}
				if name == "archive" {
					file = filepath.Join(dir, a.archiveName())
				}
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(file, []byte("tampered fixture"), 0o400)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.u.stageRenderer(f.root, &a); err == nil {
				t.Fatal("corrupt cached stage accepted")
			}
		})
	}
}

func TestRendererStageSyncFailureAndOwnedCleanup(t *testing.T) {
	for _, phase := range []string{"before_rename", "after_rename"} {
		t.Run(phase, func(t *testing.T) {
			f := newFixture(t)
			a, _ := f.rendererRelease("1.261129.1")
			pending := filepath.Join(f.root, rendererPendingStage)
			if err := os.Mkdir(pending, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pending, "partial"), []byte("fixture"), 0o400); err != nil {
				t.Fatal(err)
			}
			failPath := pending
			if phase == "after_rename" {
				failPath = f.root
			}
			f.u.rendererSyncDir = func(path string) error {
				if path == failPath {
					return errors.New("invented stage directory fsync failure")
				}
				return syncRendererDir(path)
			}
			if _, err := f.u.stageRenderer(f.root, &a); err == nil || exists(pending) {
				t.Fatalf("stage barrier failed open or left owned scratch: %v", err)
			}
			f.u.rendererSyncDir = syncRendererDir
			if _, err := f.u.stageRenderer(f.root, &a); err != nil || exists(pending) {
				t.Fatalf("safe stage retry failed: %v", err)
			}
		})
	}
}

func TestRendererDoesNotStartWithUnsyncedClaim(t *testing.T) {
	f := newFixture(t)
	a, launch := f.rendererRelease("1.261129.1")
	manifest := func() ([]byte, error) { return launch, nil }
	record := filepath.Join(f.root, "request-"+a.RequestID+".json")
	syncErr := errors.New("invented claim directory fsync failure")
	f.u.rendererSyncDir = func(path string) error {
		var current contract.RendererQualification
		if readJSON(record, &current) && current.State == "unconfirmed" {
			return syncErr
		}
		return syncRendererDir(path)
	}
	probes := 0
	probe := func(_ rendererApproval, _ [32]byte, claim func() error) (*contract.RendererWorkerChecks, error) {
		probes++
		if err := claim(); err != nil {
			return nil, err
		}
		t.Fatal("could start the guest after a claim fsync error")
		return nil, nil
	}
	out, err := f.u.qualifyRenderer(f.root, a, manifest, probe)
	if out.State != "unconfirmed" || !errors.Is(err, syncErr) {
		t.Fatalf("unexpected claim result: %+v %v", out, err)
	}
	f.u.rendererSyncDir = syncRendererDir
	out, err = f.u.qualifyRenderer(f.root, a, manifest, probe)
	if out.State != "unconfirmed" || err != nil || probes != 1 {
		t.Fatalf("uncertain claim was replayed: %+v %v", out, err)
	}
}

// On PDS18 the updater builds the approval from the signed release, and that
// approval names no release commit. Its stage is refused: the archive is
// downloaded once, the refusal reported once, and no guest is started.
func TestRendererBuiltApprovalCarriesSignedReleaseCommit(t *testing.T) {
	f := newFixture(t)
	const version = "1.261129.1"
	want, launch := f.rendererRelease(version)
	at := "/download/v" + version + "/"
	archive := at + want.archiveName()
	body := f.files[archive]
	f.override = func(path string, n int) []byte {
		if path == archive && n == 1 {
			return append([]byte("damaged in transit "), body...)
		}
		return nil
	}
	manifest := func() ([]byte, error) { return launch, nil }
	probes := 0
	probe := func(a rendererApproval, _ [32]byte, claim func() error) (*contract.RendererWorkerChecks, error) {
		probes++
		if a.ReleaseCommit != want.ReleaseCommit {
			t.Fatalf("probe approval lacks the signed release commit: %+v", a)
		}
		if err := claim(); err != nil {
			return nil, err
		}
		return &contract.RendererWorkerChecks{Cleanup: true}, nil
	}
	pass := func() (contract.RendererQualification, error) {
		t.Helper()
		return f.u.qualifyRelease(f.root, contract.DesignCaptureHost, version, launch, contract.RendererQualification{}, manifest, probe)
	}
	if out, err := pass(); err == nil || str(out.Reason) != "signed_stage_unavailable" || probes != 0 {
		t.Fatalf("damaged download was not left for retry: %+v %v", out, err)
	}
	out, err := pass()
	if err != nil || out.State != contract.RendererQualificationStateChecked || str(out.ReleaseCommit) != want.ReleaseCommit || probes != 1 {
		t.Fatalf("signed release was not staged and probed with its commit: %+v %v", out, err)
	}
	// The commit-less built approval still matches its own retained record.
	if again, err := pass(); err != nil || again.State != contract.RendererQualificationStateChecked || probes != 1 {
		t.Fatalf("a checked release was probed again: %+v %v probes=%d", again, err, probes)
	}
	// A release whose archive names no valid commit stays refused and is final.
	bad, badLaunch := f.rendererRelease("1.261129.2")
	badAt := "/download/v1.261129.2/"
	f.files[badAt+bad.archiveName()] = f.files[badAt+bad.archiveName()][:10]
	sums := []byte(sha256Hex(f.files[badAt+bad.archiveName()]) + "  " + bad.archiveName() + "\n")
	f.files[badAt+"SHA256SUMS"], f.files[badAt+"SHA256SUMS.sig"] = sums, ed25519.Sign(f.priv, sums)
	if out, err := f.u.qualifyRelease(f.root, contract.DesignCaptureHost, "1.261129.2", badLaunch, contract.RendererQualification{}, manifest, probe); err == nil || str(out.Reason) != rendererStageRefused {
		t.Fatalf("a malformed signed archive was not refused: %+v %v", out, err)
	}
}

func sha256Hex(b []byte) string {
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

// What the signed bytes decide is final. A failed download is not.
func TestRendererStageRefusalIsFinalOnlyForSignedBytes(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		archive      func(*fixture, string) []byte
	}{
		{"absent", "signed_stage_unavailable", func(*fixture, string) []byte { return nil }},
		{"not gzip", rendererStageRefused, func(*fixture, string) []byte { return []byte("invented bytes, not an archive") }},
		{"truncated", rendererStageRefused, func(f *fixture, path string) []byte { return f.files[path][:len(f.files[path])/2] }},
		{"intact", "", func(f *fixture, path string) []byte { return f.files[path] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			a, _ := f.rendererRelease("1.261129.1")
			at := "/download/v" + a.ReleaseVersion + "/"
			body := tc.archive(f, at+a.archiveName())
			delete(f.files, at+a.archiveName())
			if body != nil {
				digest := sha256.Sum256(body)
				a.ReleaseSHA = hex.EncodeToString(digest[:])
				sums := []byte(a.ReleaseSHA + "  " + a.archiveName() + "\n")
				f.files[at+a.archiveName()], f.files[at+"SHA256SUMS"], f.files[at+"SHA256SUMS.sig"] = body, sums, ed25519.Sign(f.priv, sums)
			}
			out, err := f.u.qualifyRenderer(f.root, a, func() ([]byte, error) { return nil, errors.New("invented absent launch") }, nil)
			if tc.reason == "" {
				if err != nil || out.State != "staged" {
					t.Fatalf("intact signed archive was not staged: %+v %v", out, err)
				}
				return
			}
			if err == nil || out.State != "refused" || str(out.Reason) != tc.reason {
				t.Fatalf("reached %+v %v, want %s", out, err, tc.reason)
			}
		})
	}
}

func TestRendererRepinOfSameReleaseIsANewRequestAndNeedsItsOwnLaunch(t *testing.T) {
	f := newFixture(t)
	const version = "1.261129.1"
	want, launch := f.rendererRelease(version)
	probed := 0
	probe := func(a rendererApproval, _ [32]byte, claim func() error) (*contract.RendererWorkerChecks, error) {
		probed++
		return &contract.RendererWorkerChecks{Cleanup: true}, claim()
	}
	run := func(raw []byte, last contract.RendererQualification) contract.RendererQualification {
		t.Helper()
		out, err := f.u.qualifyRelease(f.root, contract.DesignCaptureHost, version, raw, last,
			func() ([]byte, error) { return raw, nil }, probe)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// The previous release's launch manifest names another commit: staged, never probed under this receipt.
	old := []byte(`{"releaseCommit":"` + strings.Repeat("9", 40) + `","releaseSha256":"` + strings.Repeat("8", 64) + `"}`)
	if out := run(old, contract.RendererQualification{}); out.State != contract.RendererQualificationStateStaged || probed != 0 {
		t.Fatalf("a previous release's launch was probed: %+v", out)
	}
	// The re-pin writes this release's launch: a new request, no request_conflict.
	if out := run(launch, contract.RendererQualification{}); out.State != contract.RendererQualificationStateChecked || probed != 1 || str(out.ReleaseCommit) != want.ReleaseCommit {
		t.Fatalf("re-pinned launch was not probed: %+v", out)
	}
	// A later re-pin of the same release (a rebuilt golden) is again a new request: probed, never request_conflict.
	rebuilt := append(append([]byte{}, launch...), ' ')
	if out := run(rebuilt, contract.RendererQualification{}); out.State != contract.RendererQualificationStateChecked || probed != 2 {
		t.Fatalf("a second re-pin of the same release was not probed: %+v", out)
	}
}

// Members as the release build ships them (./...). A release.json without a valid lowercase 40-hex commit is a
// final refusal of the signed bytes: nothing is retained.
func TestRendererStageRefusesArchiveWithoutCommit(t *testing.T) {
	f := newFixture(t)
	a, _ := f.rendererRelease("1.261129.1")
	for _, commit := range []string{"", "not-a-commit", strings.Repeat("A", 40), strings.Repeat("a", 39)} {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		add := func(path, content string) {
			tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: int64(len(content))})
			io.WriteString(tw, content)
		}
		release, _ := json.Marshal(rendererRelease{Version: a.ReleaseVersion, Commit: commit, Target: "linux-amd64"})
		add("./release.json", string(release))
		for _, name := range rendererComponents {
			add("./deploy/design-verifier/"+name, "x")
		}
		tw.Close()
		gz.Close()
		sum := sha256Hex(buf.Bytes())
		at := "/download/v" + a.ReleaseVersion + "/"
		sums := []byte(sum + "  " + a.archiveName() + "\n")
		f.files[at+a.archiveName()], f.files[at+"SHA256SUMS"], f.files[at+"SHA256SUMS.sig"] = buf.Bytes(), sums, ed25519.Sign(f.priv, sums)
		a.ReleaseSHA, a.ReleaseCommit = sum, ""
		_, err := f.u.stageRenderer(f.root, &a)
		if !errors.As(err, new(rendererStageRefusal)) || !errors.Is(err, errRendererReleaseDiffers) || exists(filepath.Join(f.root, sum)) {
			t.Fatalf("commit %q was not refused at staging: %v", commit, err)
		}
		if a.ReleaseCommit != "" {
			t.Fatalf("commit %q was adopted into the approval", commit)
		}
	}
}
