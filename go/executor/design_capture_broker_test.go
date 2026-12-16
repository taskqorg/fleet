package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Simulate a successful broker without namespaces, Chromium or elevated privileges.
func TestDesignCaptureBrokerFixedFrames(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fixed PDS18 host uses Linux anonymous descriptors")
	}
	input := t.TempDir()
	fields := []struct{ name, data string }{
		{"permit.json", "invented private authorization"},
		{"request.json", "invented guest request"}, {"base.bundle", "base"}, {"overlay.json", "overlay"}, {"fixture.json", "fixture"},
	}
	for _, f := range fields[1:] {
		if err := os.WriteFile(filepath.Join(input, f.name), []byte(f.data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		_ = server.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.WriteString(server, "FDCA"); err != nil {
			done <- err
			return
		}
		magic := make([]byte, 4)
		if _, err := io.ReadFull(server, magic); err != nil || string(magic) != "FDC1" {
			done <- errCaptureBroker
			return
		}
		for _, f := range fields {
			var n uint32
			if binary.Read(server, binary.BigEndian, &n) != nil || n != uint32(len(f.data)) {
				done <- errCaptureBroker
				return
			}
			b := make([]byte, n)
			if _, err := io.ReadFull(server, b); err != nil || string(b) != f.data {
				done <- errCaptureBroker
				return
			}
		}
		var reply bytes.Buffer
		reply.WriteString("FDR1")
		_ = binary.Write(&reply, binary.BigEndian, uint32(7))
		_ = binary.Write(&reply, binary.BigEndian, uint32(7))
		reply.WriteString("receiptarchive")
		_, err := server.Write(reply.Bytes())
		done <- err
	}()
	authority := captureUploadAuthority{OriginHost: "separate-linux-designer"}
	receipt, archive, err := captureBrokerResponse(client, input, []byte(fields[0].data),
		time.Now().Add(time.Second), time.Now().Add(time.Second), func() bool {
			return authority.redemptionReady(func(path string) bool {
				t.Errorf("renderer attempted to inspect a remote destination: %q", path)
				return false
			})
		})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	err = collectPrivateCapture(client, receipt, archive, func(name, path string) error {
		target, err := os.Readlink(path)
		if err != nil || !strings.HasPrefix(target, "/memfd:fleet-capture") {
			t.Fatalf("raw artifact used a named host file: %q %v", target, err)
		}
		b, err := os.ReadFile(path)
		files[name] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if files["receipt.json"] != "receipt" || files["capture.tar"] != "archive" || len(files) != 2 {
		t.Fatal("fixed outputs were not transferred", files)
	}
	if _, err := os.Stat(filepath.Join(input, "permit.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("host permit escaped to a named input")
	}
	assertCaptureFailureSpan(t, nil, "", "")
}

type captureCloseFailureConn struct{ net.Conn }

func (c captureCloseFailureConn) Close() error {
	_ = c.Conn.Close()
	return errors.New("invented private cleanup data")
}

func assertCaptureFailureSpan(t *testing.T, failure error, step, detail string) {
	t.Helper()
	const traceID = "11111111111111111111111111111111"
	command := commandOf(enc(M{"kind": "script", "id": "capture", "executionId": "capture",
		"traceparent": "00-" + traceID + "-2222222222222222-01", "payload": M{"command": contract.DesignCaptureScript}}))
	exitCode := int64(0)
	ex := &workerExit{ExitCode: &exitCode, Succeeded: true, StdoutClosed: true, StartedAt: time.Now()}
	if failure != nil {
		exitCode = 1
		ex.Succeeded, ex.CleanupUnknown, ex.CleanupCause = false, true, cleanupOwnedFailed
		ex.StderrTail = optStr(fmt.Sprintln("executor:", failure))
	}
	var retained *obs.Span
	obs.SetSink(func(s *obs.Span) { retained = s })
	defer obs.SetSink(nil)
	executionSpan("capture", &live{command: command, workerExit: ex})
	if retained == nil || retained.TraceID != traceID || retained.ParentSpanID != "2222222222222222" ||
		retained.Attrs["fleet.design_capture.failure_step"] != step || retained.Attrs["fleet.design_capture.failure_detail"] != detail {
		t.Fatalf("wrong capture trace evidence: %+v", retained)
	}
	if failure != nil && (retained.Attrs["fleet.worker.cleanup.reason"] != string(cleanupOwnedFailed) ||
		strings.Contains(enc(retained), "invented private")) {
		t.Fatal("cleanup masked the first failure or private detail reached the trace")
	}
}

func TestDesignCaptureBrokerFailureKeepsGuestDiagnostic(t *testing.T) {
	frame := "FDE1\x00\x00\x00\x01\x00\x00\x00\x4b" + "designer exit 1\nboom: known line\x01\ntoken=abcdefgh123\n"
	err := captureBrokerFailure(strings.NewReader(frame[12:]), 1, int64(len(frame)-12))
	var failure contract.DesignCaptureBrokerFailure
	if !errors.As(err, &failure) || failure.Detail != "guest_failed" ||
		failure.Diagnostic != "designer exit 1\nboom: known line\ntoken=[redacted]" {
		t.Fatalf("diagnostic lost or unredacted: %#v", err)
	}
	parsed, ok := contract.ParseDesignCaptureBrokerFailure("executor: " + err.Error())
	if !ok || parsed != failure {
		t.Fatalf("printed failure does not parse back: %+v %v", parsed, ok)
	}
	// Only a guest failure may carry text, and never more than 64 KiB.
	for _, code := range []int64{2, 3, 4} {
		if got := captureBrokerFailure(strings.NewReader("x"), code, 1); got == nil || strings.Contains(got.Error(), "guest_failed") {
			t.Fatalf("code %d accepted a diagnostic: %v", code, got)
		}
	}
	if got := captureBrokerFailure(strings.NewReader(""), 1, captureDiagnosticMax+1); got.Error() != "fixed Fleet design capture broker: broker_result (invalid_frame)" {
		t.Fatalf("oversized diagnostic accepted: %v", got)
	}
}

// The real handoff: the printed error goes to script.stderr, stderrTail reads it
// back, and the exit code and the designer's known line still parse.
func TestDesignCaptureGuestDiagnosticSurvivesStderrTail(t *testing.T) {
	diagnostic := "designer exit 1\n" + strings.Repeat("build output line\n", 400) + "boom: known designer line\n" + strings.Repeat("tail output\n", 20) + "last line"
	err := contract.DesignCaptureBrokerFailure{Step: "broker_result", Detail: "guest_failed", Diagnostic: diagnostic}
	dir := t.TempDir()
	if e := os.MkdirAll(filepath.Join(dir, "output"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "output", "script.stderr"), []byte("executor: "+err.Error()+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	tail := stderrTail(dir, "x", new(int64(1)))
	got, ok := contract.ParseDesignCaptureBrokerFailure(*tail)
	if !ok || got.Detail != "guest_failed" || !strings.HasPrefix(got.Diagnostic, "designer exit 1\n") ||
		!strings.HasSuffix(got.Diagnostic, "last line") || !strings.Contains(got.Diagnostic, "boom: known designer line") {
		t.Fatalf("exit code or error end lost: %+v", got)
	}
}

func TestDesignCaptureBrokerFailureFrames(t *testing.T) {
	input := t.TempDir()
	for _, name := range []string{"request.json", "base.bundle", "overlay.json", "fixture.json"} {
		if err := os.WriteFile(filepath.Join(input, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, frame, step, detail string
	}{
		{"guest", "FDE1\x00\x00\x00\x01\x00\x00\x00\x00", "broker_result", "guest_failed"},
		{"toolchain", "FDE1\x00\x00\x00\x02\x00\x00\x00\x00", "broker_result", "toolchain"},
		{"transport", "FDE1\x00\x00\x00\x03\x00\x00\x00\x00", "broker_result", "guest_transport"},
		{"rejected", "FDE1\x00\x00\x00\x04\x00\x00\x00\x00", "broker_result", "result_rejected"},
		{"legacy EOF", "", "read_response_header", "eof"},
		{"unknown", "FDE1\x00\x00\x00\x05\x00\x00\x00\x00", "broker_result", "invalid_frame"},
		{"reserved", "FDE1\x00\x00\x00\x02\x00\x00\x00\x01", "broker_result", "invalid_frame"},
		{"extra bytes", "FDE1\x00\x00\x00\x02\x00\x00\x00\x00invented private response", "broker_result", "unexpected_data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			go func() {
				defer server.Close()
				_ = server.SetDeadline(time.Now().Add(time.Second))
				_, _ = io.WriteString(server, "FDCA")
				// Read the magic, five lengths, permit and four staged files.
				_, _ = io.CopyN(io.Discard, server, int64(4+5*4+len("permit")+4*len("fixture")))
				if tc.frame != "" {
					_, _ = io.WriteString(server, tc.frame)
				}
			}()
			deadline := time.Now().Add(time.Second)
			conn, receipt, archive, err := awaitCaptureBroker(func() (net.Conn, error) {
				return captureCloseFailureConn{client}, nil
			}, input, []byte("permit"), deadline, deadline, 0, func() bool { return true })
			if conn != nil || receipt != 0 || archive != 0 || err == nil {
				t.Fatalf("capture unexpectedly proceeded: %v, %d, %d, %v", conn, receipt, archive, err)
			}
			if tc.name == "legacy EOF" || tc.name == "extra bytes" {
				assertCaptureFailureSpan(t, err, tc.step, tc.detail)
			}
			if err.Error() != fmt.Sprintf("fixed Fleet design capture broker: %s (%s)", tc.step, tc.detail) {
				t.Fatalf("wrong first broker failure: %v", err)
			}
		})
	}
}

func TestDesignCaptureRenderHandoffRejectsMismatchedOriginPaths(t *testing.T) {
	for _, authority := range []captureUploadAuthority{
		{}, {OriginHost: contract.DesignCaptureHost},
		{OriginHost: "separate-linux-designer", StageInput: "/unowned/input"},
	} {
		if authority.redemptionReady(func(string) bool { t.Error("invalid stage binding reached preflight"); return true }) {
			t.Fatal("renderer admitted a missing or mismatched local destination")
		}
	}
}

func TestDesignCaptureMediatedDownloadChecksBytesBeforeMaterializing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fixed PDS18 host uses Linux anonymous descriptors")
	}
	exact := "invented capture archive"
	artifactID, command := "capture-fixture", "origin-command"
	for _, tc := range []struct{ name, wire string }{
		{"exact", exact}, {"interrupted", exact[:7]}, {"wrong digest", strings.Repeat("z", len(exact))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case contract.RouteArtifactsGet.Path:
					var req contract.HostArtifactGetRequest
					if json.NewDecoder(r.Body).Decode(&req) != nil || str0(req.CommandId) != command || req.ArtifactId != artifactID {
						http.Error(w, "missing grant proof", http.StatusForbidden)
						return
					}
					_ = json.NewEncoder(w).Encode(contract.ArtifactGetReply{Id: artifactID, Name: "capture.tar",
						Size: int64(len(exact)), Sha256: captureTestSHA([]byte(exact)), Url: optStr("http://" + r.Host + "/archive")})
				case "/archive":
					_, _ = io.WriteString(w, tc.wire)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			value, f := runJob(newTransferClient(server.URL, "invented", contract.DesignCaptureHost, nil), nil, "fixture", "get",
				transferJob{ArtifactId: &artifactID, CaptureCommand: &command, ExecutionId: "invented-origin", InputDir: dir})
			files, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wire == exact {
				if f != nil || len(files) != 1 {
					t.Fatalf("granted exact archive did not materialize: %v %v", files, f)
				}
				if data, err := os.ReadFile(value.(M)["path"].(string)); err != nil || string(data) != exact {
					t.Fatalf("downloaded bytes differ: %v", err)
				}
			} else if f == nil || f.retry != (tc.name == "interrupted") || len(files) != 0 {
				t.Fatalf("invalid download was exposed or misclassified: %v %v", files, f)
			}
		})
	}
}

func TestDesignCapturePermitIsAbsentFromJournal(t *testing.T) {
	hash, commit := strings.Repeat("1", 64), strings.Repeat("2", 40)
	jobID := newID()
	job := contract.DesignCaptureCommand{
		RequestID: "synthetic", OriginHost: "synthetic-origin", LaunchSHA256: hash,
		Request: contract.DesignCaptureJobRequest{
			DesignCaptureScope: contract.DesignCaptureScope{Project: "fleet", Task: newID(), Session: newID(), Execution: newID()},
			Version:            1, Job: jobID, Nonce: hash, Base: commit, BaseSHA256: hash, OverlaySHA256: hash, FixtureSHA256: hash,
		},
		Producer: contract.DesignCaptureProducer{Commit: commit, Version: "synthetic", Target: "linux-amd64"},
		Runtime: contract.DesignCaptureRuntime{
			ImageSHA256: hash, FontSHA256: hash, LockSHA256: hash, Node: "synthetic", Chromium: "synthetic", Playwright: "synthetic",
		},
	}
	permit := contract.DesignCapturePermit{ExpiresAt: time.Now().Add(time.Minute).Unix(), InstallationSHA256: job.InstallationDigest()}
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)) // Invented test key.
	permit.Signature = hex.EncodeToString(ed25519.Sign(key, job.Request.PermitMessage(permit.ExpiresAt, permit.InstallationSHA256)))
	payload := M{
		"command": contract.DesignCaptureScript, "designCapture": job, "timeout_ms": contract.DesignCaptureTimeoutMS,
		"inputs": []contract.InputArtifact{
			{ArtifactId: "base", Path: "base.bundle"}, {ArtifactId: "overlay", Path: "overlay.json"}, {ArtifactId: "fixture", Path: "fixture.json"},
		},
	}
	command := M{"kind": "script", "id": jobID, "executionId": jobID, "hostId": contract.DesignCaptureHost, "payload": payload}
	want := enc(decM(enc(command)))
	payload["designCapturePermit"] = permit
	reply, err := decodePoll(json.RawMessage(enc(M{"commands": []M{command}})))
	if err != nil || len(reply.Commands) != 1 || len(reply.bodies) != 1 {
		t.Fatal("could not decode fixed capture poll reply")
	}
	gotJob, gotPermit, err := fixedCaptureCommand(reply.Commands[0], contract.DesignCaptureHost, jobID)
	if err != nil || gotJob != job || gotPermit != permit {
		t.Fatal("wire permit did not reach fixed capture preparation")
	}
	// The fixture executor's host deliberately differs from the renderer so no broker is contacted.
	e, _ := scriptExecutor(t)
	t.Cleanup(func() { _ = e.db.Close() })
	if err := e.run(reply.bodies[0]); err != nil {
		t.Fatal(err)
	}
	if recorded, ok := e.commandBody(jobID, false); !ok || recorded != want ||
		!strings.Contains(enc(reply.bodies[0]), permit.Signature) {
		t.Fatal("SQLite journal did not retain exactly the permit-free command")
	}
}

func TestDesignCaptureBrokerOutputCleanup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fixed PDS18 host uses Linux anonymous descriptors")
	}
	for _, test := range []struct{ name, wire string }{
		{"cancelled before archive completes", "receiptpart"},
		{"cancelled before receipt completes", "rec"},
		{"extra output after framed result", "receiptarchiveuntrusted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			if collectPrivateCapture(bytes.NewBufferString(test.wire), 7, 7, func(_, _ string) error {
				called = true
				return nil
			}) == nil || called {
				t.Fatal("unconfirmed broker result reached artifact upload")
			}
		})
	}
}

func TestDesignCaptureBrokerBusyIsRecognizedBeforeInput(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		_, _ = io.WriteString(server, "FDB1")
	}()
	if _, _, err := captureBrokerResponse(client, "/nonexistent", []byte("unused"), time.Now().Add(time.Second), time.Now().Add(time.Second), func() bool { return true }); !errors.Is(err, errCaptureBusy) {
		t.Fatalf("busy renderer did not refuse before reading source: %v", err)
	}
}

func TestDesignCaptureBusyKeepsOneUnspentPermitUntilAdmissionOrExpiry(t *testing.T) {
	input := t.TempDir()
	for _, name := range []string{"request.json", "base.bundle", "overlay.json", "fixture.json"} {
		if err := os.WriteFile(filepath.Join(input, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const permit = "invented same permit"
	for _, admitting := range []bool{false, true} {
		t.Run(fmt.Sprintf("admits=%t", admitting), func(t *testing.T) {
			var attempts, spent atomic.Int32
			dial := func() (net.Conn, error) {
				client, server := net.Pipe()
				attempt := attempts.Add(1)
				go func() {
					defer server.Close()
					_ = server.SetDeadline(time.Now().Add(time.Second))
					if !admitting || attempt <= 6 {
						_, _ = io.WriteString(server, "FDB1")
						// Busy connections should close without one permit byte.
						if n, _ := server.Read(make([]byte, 1)); n != 0 {
							spent.Add(1)
						}
						return
					}
					if _, err := io.WriteString(server, "FDCA"); err != nil {
						return
					}
					want := bytes.NewBufferString("FDC1")
					for _, data := range []string{permit, "request.json", "base.bundle", "overlay.json", "fixture.json"} {
						_ = binary.Write(want, binary.BigEndian, uint32(len(data)))
						want.WriteString(data)
					}
					got := make([]byte, want.Len())
					if _, err := io.ReadFull(server, got); err != nil || !bytes.Equal(got, want.Bytes()) {
						t.Errorf("admission reused the wrong inputs or permit: %v", err)
						return
					}
					spent.Add(1)
					_, _ = server.Write([]byte("FDR1\x00\x00\x00\x01\x00\x00\x00\x01"))
				}()
				return client, nil
			}
			admission := 35 * time.Millisecond
			if admitting {
				admission = time.Second
			}
			conn, receipt, archive, err := awaitCaptureBroker(dial, input, []byte(permit),
				time.Now().Add(admission), time.Now().Add(2*time.Second), time.Millisecond, func() bool { return true })
			if conn != nil {
				defer conn.Close()
			}
			if admitting && (err != nil || attempts.Load() != 7 || spent.Load() != 1 || receipt != 1 || archive != 1) {
				t.Fatalf("one permit did not survive normal contention: attempts=%d spent=%d err=%v", attempts.Load(), spent.Load(), err)
			}
			if !admitting && (err == nil || !strings.Contains(err.Error(), "expired") || attempts.Load() < 4 || spent.Load() != 0) {
				t.Fatalf("expiry spent a permit or stopped the job early: attempts=%d spent=%d err=%v", attempts.Load(), spent.Load(), err)
			}
		})
	}
}

func TestDesignCapturePrivateUploadResumesDelayedRemoteVerification(t *testing.T) {
	for _, acknowledged := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing-verification=%t", acknowledged), func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "source")
			const data = "invented private upload"
			if err := os.WriteFile(archive, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			var reserves, parts, commits, renews atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case contract.RouteArtifactsReserve.Path:
					reserves.Add(1)
					state := "pending"
					if acknowledged {
						state = "verifying"
						_ = os.Remove(archive)
					}
					_ = json.NewEncoder(w).Encode(contract.ArtifactReserveReply{ArtifactId: "private-fixture", State: state, StoreId: optStr("remote")})
				case contract.RouteArtifactsParts.Path:
					parts.Add(1)
					_, _ = fmt.Fprintf(w, `{"storeId":"remote","parts":[{"partNumber":1,"url":"http://%s/part"}]}`, r.Host)
				case "/part":
					raw, _ := io.ReadAll(r.Body)
					if string(raw) != data {
						t.Error("private multipart contents changed")
					}
					w.Header().Set("ETag", "invented")
				case contract.RouteArtifactsCommit.Path:
					commits.Add(1)
					_ = os.Remove(archive)
					_, _ = io.WriteString(w, `{"state":"verifying"}`)
				case contract.RouteArtifactsRenew.Path:
					var req contract.ArtifactLeaseRequest
					if json.NewDecoder(r.Body).Decode(&req) != nil || req.ArtifactId != "private-fixture" || str0(req.StoreId) != "remote" {
						t.Error("verification continuation lost immutable reservation")
					}
					state := "verifying"
					if renews.Add(1) == 6 {
						state = "stored"
					}
					_ = json.NewEncoder(w).Encode(contract.ArtifactStateReply{State: state})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := newTransferClient(server.URL, "invented", contract.DesignCaptureHost, nil)
			job := &transferJob{Path: archive, ExecutionId: "invented-run", Name: "capture.tar", Required: true}
			if err := settlePrivateCaptureUpload(client, "private-fixture", job, time.Now().Add(2*time.Second), time.Millisecond); err != nil {
				t.Fatal(err)
			}
			uploads := int32(1)
			if acknowledged {
				uploads = 0
			}
			if reserves.Load() != 1 || parts.Load() != uploads || commits.Load() != uploads || renews.Load() != 6 {
				t.Fatalf("upload restarted instead of waiting for store verification: %d %d %d %d", reserves.Load(), parts.Load(), commits.Load(), renews.Load())
			}
		})
	}
}

func TestDesignCaptureToolOnlyAcceptsTerminalReturn(t *testing.T) {
	proof := contract.DesignCaptureReturn{ReceiptArtifact: "receipt", CaptureArtifact: "archive"}
	for _, state := range []string{"waiting", "failed", "cancelled", "unconfirmed"} {
		if _, ok := captureToolReturn(mcpText(M{"state": state, "result": proof}, nil)); ok {
			t.Fatalf("%s exposed outputs", state)
		}
	}
	got, ok := captureToolReturn(mcpText(M{"state": "succeeded", "result": proof}, nil))
	if !ok || got != proof {
		t.Fatalf("stored terminal result refused: %+v", got)
	}
	if _, ok := captureToolReturn(mcpText(M{"state": "succeeded", "result": proof}, &yes)); ok {
		t.Fatal("error result exposed outputs")
	}
}

func TestDesignCaptureVerificationDoesNotPublishAndChecksCurrentCaller(t *testing.T) {
	scope, job, measured, archive, _ := measuredCaptureFixture(t)
	raw := []byte(enc(measured))
	job.ReceiptSHA256 = captureTestSHA(raw)
	proof := contract.DesignCaptureReturn{Job: job, ReceiptArtifact: "receipt-id", CaptureArtifact: "archive-id"}
	for _, name := range []string{"verified", "cancelled after validation", "foreign execution"} {
		t.Run(name, func(t *testing.T) {
			request := captureStageRequest{scope.Execution, scope.Session, "test-stage"}
			if name == "foreign execution" {
				request.ExecutionID = scope.Task
			}
			authCount, downloads := 0, 0
			authorize := func() (contract.DesignCaptureReturn, *failure) {
				authCount++
				if authCount == 2 && name == "cancelled after validation" {
					return contract.DesignCaptureReturn{}, permanentf("cancelled")
				}
				return proof, nil
			}
			get := func(original captureStageRequest, pin captureTransferPin) (io.ReadCloser, *failure) {
				downloads++
				if original != request || pin.Job != job.Request.Job {
					t.Fatal("download belongs to another capture")
				}
				var data []byte
				switch pin.ID {
				case proof.ReceiptArtifact:
					data = raw
				case proof.CaptureArtifact:
					data = archive
				default:
					t.Fatal("foreign artifact")
				}
				if int64(len(data)) > pin.Limit || captureTestSHA(data) != pin.SHA256 {
					t.Fatal("download pin changed")
				}
				return io.NopCloser(bytes.NewReader(data)), nil
			}
			verified, f := executeCaptureStage(request, authorize, get, validateReplayFixture)
			switch name {
			case "foreign execution":
				if f == nil || downloads != 0 {
					t.Fatalf("foreign source became verified: %+v (%d downloads)", f, downloads)
				}
			case "cancelled after validation":
				if f == nil || downloads != 2 || verified.Capture.ManifestSHA256 != "" {
					t.Fatalf("cancelled result returned evidence: %v %+v", f, verified)
				}
			default:
				if f != nil || downloads != 2 || verified.Capture.Directory != "" || !sceneSHA.MatchString(verified.Capture.ManifestSHA256) {
					t.Fatalf("validated producer archive unavailable or exposed by a path: %v %+v", f, verified)
				}
			}
		})
	}
}

type interruptedCaptureBody struct {
	bytes.Reader
	failure error
}

func (r *interruptedCaptureBody) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		return n, r.failure
	}
	return n, err
}

func TestDesignCaptureInterruptedBodyRetriesTheSameDurableRow(t *testing.T) {
	scope, job, measured, archive, _ := measuredCaptureFixture(t)
	raw := []byte(enc(measured))
	job.ReceiptSHA256 = captureTestSHA(raw)
	proof := contract.DesignCaptureReturn{Job: job, ReceiptArtifact: "receipt-id", CaptureArtifact: "archive-id"}
	request := captureStageRequest{scope.Execution, scope.Session, "interrupt"}
	db := journal(t)
	if err := enqueue(db, request.key(), captureStageKind, request); err != nil {
		t.Fatal(err)
	}
	authorize := func() (contract.DesignCaptureReturn, *failure) { return proof, nil }
	get := func(source io.Reader) func(captureStageRequest, captureTransferPin) (io.ReadCloser, *failure) {
		return func(_ captureStageRequest, pin captureTransferPin) (io.ReadCloser, *failure) {
			if pin.ID == proof.ReceiptArtifact {
				return io.NopCloser(bytes.NewReader(raw)), nil
			}
			return io.NopCloser(source), nil
		}
	}
	for attempt, interrupt := range []error{syscall.ECONNRESET, os.ErrDeadlineExceeded} {
		interrupted := &interruptedCaptureBody{*bytes.NewReader(archive[:len(archive)/2]), interrupt}
		_, f := executeCaptureStage(request, authorize, get(interrupted), validateReplayFixture)
		if f == nil || !f.retry {
			t.Fatalf("mid-body %v was permanent: %v", interrupt, f)
		}
		if err := (dbExec{db}).tx(func(x execer) error {
			return settleJob(x, "fixture", request.key(), captureStageKind, readJob(enc(request)), int64(attempt), nil, f)
		}); err != nil {
			t.Fatal(err)
		}
		var state string
		if err := db.QueryRow("SELECT state FROM transfers WHERE id=?", request.key()).Scan(&state); err != nil || state != "queued" {
			t.Fatalf("interrupted transfer lost its row: %q %v", state, err)
		}
	}
	bad := bytes.Clone(archive)
	bad[len(bad)-1] ^= 1
	if _, f := executeCaptureStage(request, authorize, get(bytes.NewReader(bad)), validateReplayFixture); f == nil || f.retry {
		t.Fatalf("invalid bytes were retried: %v", f)
	}
	v, f := executeCaptureStage(request, authorize, get(bytes.NewReader(archive)), validateReplayFixture)
	if f != nil {
		t.Fatal(f)
	}
	if err := (dbExec{db}).tx(func(x execer) error {
		return settleJob(x, "fixture", request.key(), captureStageKind, readJob(enc(request)), 1, v, nil)
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM transfers WHERE kind=? AND state='done'", captureStageKind).Scan(&count); err != nil || count != 1 {
		t.Fatalf("retry did not finish the original row: %v %v", count, err)
	}
}
func TestDesignCaptureLateAgentToolResultResumesVerifiedStage(t *testing.T) {
	scope, job, measured, archive, _ := measuredCaptureFixture(t)
	raw := []byte(enc(measured))
	job.ReceiptSHA256 = captureTestSHA(raw)
	proof := contract.DesignCaptureReturn{Job: job, ReceiptArtifact: "receipt-id", CaptureArtifact: "archive-id"}
	request := captureStageRequest{scope.Execution, scope.Session, "late-stage"}
	root := t.TempDir()
	dir := runTempDir(root, scope.Execution)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	publication, f := executeCaptureStage(request, func() (contract.DesignCaptureReturn, *failure) {
		return proof, nil
	}, func(_ captureStageRequest, pin captureTransferPin) (io.ReadCloser, *failure) {
		if pin.ID == proof.ReceiptArtifact {
			return io.NopCloser(bytes.NewReader(raw)), nil
		}
		return io.NopCloser(bytes.NewReader(archive)), nil
	}, validateReplayFixture)
	if f != nil {
		t.Fatal(f)
	}
	db := journal(t)
	if _, err := db.Exec("INSERT INTO transfers(id,kind,body,state,response,created_at) VALUES(?,?,?,'done',?,?)",
		request.key(), captureStageKind, enc(request), enc(publication), nowMs()); err != nil {
		t.Fatal(err)
	}
	args := M{"action": "stage", "requestId": request.RequestID}
	rpc := M{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": M{"name": "design_capture", "arguments": args}}
	result := enc(M{"jsonrpc": "2.0", "id": 1, "result": mcpText(M{"state": "succeeded", "result": proof}, nil)})
	oldKey := request.CommandID + ":late"
	if _, err := db.Exec("INSERT INTO delegation_requests(id,body,response) VALUES(?,?,?)", oldKey,
		enc(M{"commandId": request.CommandID, "executionId": scope.Execution, "request": rpc}), result); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var key string
				if db.QueryRow("SELECT id FROM delegation_requests WHERE response IS NULL LIMIT 1").Scan(&key) == nil {
					if _, err := db.Exec("UPDATE delegation_requests SET response=? WHERE id=?", result, key); err == nil {
						wake(db, key)
					}
				}
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	ctx := M{"hostId": "fixture", "commandId": request.CommandID, "executionId": scope.Execution,
		"projectId": "fleet", "tempDir": dir, "operations": []M{{"name": "design_capture"}}}
	answer, err := delegationCall("agent_tool_result", M{"requestKey": oldKey}, ctx, db)
	if err != nil || !bytes.Contains(captureToolText(answer), []byte("verified")) ||
		!bytes.Contains(captureToolText(answer), []byte(proof.CaptureArtifact)) ||
		bytes.Contains(captureToolText(answer), []byte(proof.ReceiptArtifact)) {
		t.Fatalf("late response bypassed verified staging: %v %v", answer, err)
	}
	c := contextOf(ctx)
	if captureDownloadCommand(db, c, proof.CaptureArtifact) != request.CommandID ||
		captureDownloadCommand(db, c, proof.ReceiptArtifact) != "" {
		t.Fatal("archive mediation was not scoped to the verified artifact")
	}
	c.CommandId = &scope.Task
	if captureDownloadCommand(db, c, proof.CaptureArtifact) != "" {
		t.Fatal("another command inherited a verified download")
	}
	var jobs, auth int
	if err := db.QueryRow("SELECT count(*) FROM transfers WHERE kind=?", captureStageKind).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("late response created another transfer: %d %v", jobs, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM delegation_requests").Scan(&auth); err != nil || auth != 3 {
		t.Fatalf("late response skipped the current authority checks: %d %v", auth, err)
	}
}
