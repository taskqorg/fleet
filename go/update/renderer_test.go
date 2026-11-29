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
	path := filepath.Join(f.root, "missing-approval.json")
	if err := f.u.rendererPass(f.root, contract.DesignCaptureHost, path); err != nil {
		t.Fatal(err)
	}
	var result contract.RendererQualification
	receipt := filepath.Join(f.root, contract.RendererReadinessFilename)
	if !readJSON(receipt, &result) || result.State != contract.RendererQualificationStateDormant ||
		exists(filepath.Join(f.root, "renderer")) || len(f.served) != 0 {
		t.Fatalf("absent approval had side effects: %+v", result)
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
				func(rendererApproval, [32]byte) (*contract.RendererWorkerChecks, error) {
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
	probe := func(_ rendererApproval, digest [32]byte) (*contract.RendererWorkerChecks, error) {
		calls++
		if digest != sha256.Sum256([]byte("invented fixture vm-broker.py")) {
			t.Fatal("wrong staged broker identity")
		}
		return &contract.RendererWorkerChecks{WorkerUid: 990, WorkerGid: 990, Cleanup: true}, nil
	}
	staged, err := f.u.qualifyRenderer(f.root, a, manifest, func(rendererApproval, [32]byte) (*contract.RendererWorkerChecks, error) {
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
	unconfirmed := func(rendererApproval, [32]byte) (*contract.RendererWorkerChecks, error) {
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
	for _, scenario := range []string{"valid", "scratch_unavailable", "wrong_launch", "trailing", "wrong_uid", "worker_error", "busy"} {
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
			checks, err := rendererExchange(client, hex.EncodeToString(launch[:]), broker)
			client.Close()
			if serverErr := <-result; serverErr != nil && !errors.Is(serverErr, io.ErrClosedPipe) {
				t.Fatal(serverErr)
			}
			valid := scenario == "valid" || scenario == "scratch_unavailable"
			if valid != (err == nil) || valid && (checks == nil || !checks.Cleanup) {
				t.Fatalf("qualification %+v %v", checks, err)
			}
			if (scenario == "busy") != errors.Is(err, errRendererProbeNotAdmitted) {
				t.Fatalf("unexpected retry classification: %v", err)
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
	if !bytes.Equal(request[80:112], launch[:]) || !bytes.Equal(request[112:], broker[:]) || request[5] != 6 {
		return errors.New("probe did not bind the exact signed broker and launch")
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
