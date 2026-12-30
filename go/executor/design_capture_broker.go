package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/phaseadmission"
)

const captureBrokerSocket = "/run/fleet-design-capture/broker.sock"
const captureReceiptLimit = 8192
const captureJournalPrefix = "protected-capture:"

var errCaptureBusy = errors.New("fixed Fleet design capture renderer is busy")
var errCaptureStageUnavailable = errors.New("the designer input directory no longer supports atomic capture publication")
var errCaptureInvalidInput = errors.New("invalid capture input")

var errCaptureBroker = errors.New("fixed Fleet design capture broker failed or unavailable")

func captureFailure(step, detail string) error {
	return contract.DesignCaptureBrokerFailure{Step: step, Detail: detail}
}

// Classify the error without retaining anything it may quote.
func captureIOFailure(step string, err error) error {
	detail := "io_error"
	switch {
	case errors.Is(err, io.EOF):
		detail = "eof"
	case errors.Is(err, io.ErrUnexpectedEOF):
		detail = "truncated"
	case errors.Is(err, net.ErrClosed), errors.Is(err, io.ErrClosedPipe):
		detail = "closed"
	case os.IsTimeout(err):
		detail = "timeout"
	case errors.Is(err, os.ErrPermission):
		detail = "permission_denied"
	case errors.Is(err, os.ErrNotExist):
		detail = "not_found"
	case errors.Is(err, errCaptureInvalidInput):
		detail = "invalid_input"
	}
	return captureFailure(step, detail)
}

func isDesignCaptureJob(c contract.Command) bool {
	return c.Script != nil && c.Script.Payload != nil && c.Script.Payload.Command == contract.DesignCaptureScript
}

func fixedCaptureCommand(c contract.Command, host, execution string) (contract.DesignCaptureCommand, contract.DesignCapturePermit, error) {
	var job contract.DesignCaptureCommand
	var permit contract.DesignCapturePermit
	if !isDesignCaptureJob(c) || host != contract.DesignCaptureHost || str0(c.Script.SessionId) != "" {
		return job, permit, errCaptureBroker
	}
	sp := c.Script.Payload
	if json.Unmarshal(sp.Rest["designCapture"], &job) != nil || json.Unmarshal(sp.Rest["designCapturePermit"], &permit) != nil ||
		job.OriginHost == "" || !job.Request.Valid() || job.Request.Job != execution || !job.Producer.Valid() ||
		job.Producer.Commit != job.Request.Base || job.InstallationDigest() == "" || permit.InstallationSHA256 != job.InstallationDigest() ||
		sp.Commit != nil || sp.Rest["workingDirectory"] != nil || sp.TimeoutMs == nil || *sp.TimeoutMs != contract.DesignCaptureTimeoutMS ||
		len(sp.Inputs) != 3 || sp.Inputs[0].Path != "base.bundle" || sp.Inputs[1].Path != "overlay.json" || sp.Inputs[2].Path != "fixture.json" {
		return job, permit, errCaptureBroker
	}
	sig, err := hex.DecodeString(permit.Signature)
	if err != nil || len(sig) != 64 || permit.ExpiresAt <= time.Now().Unix() {
		return job, permit, errCaptureBroker
	}
	return job, permit, nil
}

// The launch spec supplies the very input directory given to artifact_get.
// Re-resolving the session root could select a different legacy workspace.
func (e *executor) captureStageInput(ctx context.Context, db *sql.DB, execution, session string) string {
	if db == nil || !captureID.MatchString(execution) {
		return ""
	}
	spec, ok := readWorkerSpec(workerDirFor(e.root, execution))
	if !ok || spec.Kind != "harness" || spec.Execution != execution || spec.DataDir != e.root ||
		!captureID.MatchString(spec.Session) || (session != "" && spec.Session != session) ||
		spec.InputDir != filepath.Join(spec.Dir, "input") || !filepath.IsAbs(spec.InputDir) || !e.insideDirs(spec.Dir) {
		return ""
	}
	var raw string
	if db.QueryRowContext(ctx, "SELECT body FROM commands WHERE id=? AND terminal=0", spec.CommandId).Scan(&raw) != nil {
		return ""
	}
	cmd := commandOf(raw)
	sp, err := startPayload(cmd)
	if err != nil || str0(sp.ProjectId) != "fleet" {
		return ""
	}
	owner, err := idOf(cmd, "executionId")
	if err != nil || owner != execution {
		return ""
	}
	sid, err := idOf(cmd, "sessionId")
	if err != nil || sid != spec.Session {
		return ""
	}
	var profile string
	if json.Unmarshal(sp.AgentConfig["id"], &profile) != nil || profile != "codex-designer" {
		return ""
	}
	return spec.InputDir
}

func (e *executor) captureStageCapabilities(db *sql.DB, active []string, preflight func(string) bool) []string {
	var ready []string
	ctx, cancel := context.WithTimeout(e.baseCtx(), journalReadTimeout)
	defer cancel()
	for _, execution := range active {
		if input := e.captureStageInput(ctx, db, execution, ""); input != "" && preflight(input) {
			ready = append(ready, contract.DesignCaptureStageCapability(execution))
		}
	}
	return ready
}

type captureUploadAuthority struct {
	URL        string                       `json:"url"`
	Token      string                       `json:"token"`
	Access     *[2]string                   `json:"access"`
	Stores     []string                     `json:"stores"`
	Execution  string                       `json:"execution"`
	OriginHost string                       `json:"originHost"`
	StageInput string                       `json:"stageInput,omitempty"`
	Permit     contract.DesignCapturePermit `json:"permit"`
	Admission  *captureAdmissionBinding     `json:"admission,omitempty"`
}

type captureAdmissionBinding struct {
	Journal string
	Ticket  contract.HeavyCommandTicket
	Digest  string
	Expires int64
}

func validCaptureDigest(digest string) bool {
	raw, err := hex.DecodeString(digest)
	return err == nil && len(raw) == sha256.Size && digest == strings.ToLower(digest)
}

func (b captureAdmissionBinding) claim(ctx context.Context, job string) error {
	if b.Ticket.RequestId != job || b.Ticket.Generation != 1 || b.Ticket.Round <= 0 || !validCaptureDigest(b.Digest) {
		return errors.New("invalid protected capture admission binding")
	}
	db, err := openHeavyCommandJournal(b.Journal)
	if err != nil {
		return err
	}
	defer db.Close()
	journal := heavyCommandJournal{db: db, enabled: true}
	ticket := phaseadmission.Ticket{Key: phaseadmission.Key{ID: job, Generation: uint64(b.Ticket.Generation)}, Round: uint64(b.Ticket.Round)}
	scope := captureJournalPrefix + b.Digest
	if b.Expires > 0 {
		scope += ":" + strconv.FormatInt(b.Expires, 10)
	}
	claimed, err := journal.stageStart(ctx, ticket, scope, false)
	if err == nil && !claimed {
		return errors.New("protected capture ticket is no longer available")
	}
	return err
}

func captureCleanupConfirmed(ctx context.Context, job, binding string, dial func() (net.Conn, error)) (bool, error) {
	digest, expiry, hasExpiry := strings.Cut(binding, ":")
	var expires int64
	if hasExpiry {
		v, err := strconv.ParseInt(expiry, 10, 64)
		if err != nil || v <= 0 {
			return false, errors.New("invalid protected capture cleanup expiry")
		}
		expires = v
	}
	confirmed, err := queryCaptureCleanup(ctx, job, digest, expires, dial)
	if errors.Is(err, errCaptureBusy) {
		return false, nil
	}
	return confirmed, err
}

func queryCaptureCleanup(ctx context.Context, job, digest string, expires int64, dial func() (net.Conn, error)) (bool, error) {
	if !captureID.MatchString(job) || !validCaptureDigest(digest) {
		return false, errors.New("invalid protected capture cleanup identity")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	conn, err := dial()
	if err != nil {
		return false, err
	}
	defer conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if limit, ok := ctx.Deadline(); ok {
		deadline = minTime(deadline, limit)
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return false, err
	}
	var frame [4]byte
	if _, err := io.ReadFull(conn, frame[:]); err != nil {
		return false, err
	}
	switch string(frame[:]) {
	case "FDB1":
		return false, errCaptureBusy
	case "FDCA":
	default:
		return false, errors.New("invalid protected capture broker greeting")
	}
	query := "FDQ1" + job + digest
	if expires > 0 {
		var expiry [8]byte
		binary.BigEndian.PutUint64(expiry[:], uint64(expires))
		query = "FDQ2" + job + digest + string(expiry[:])
	}
	if _, err := io.WriteString(conn, query); err != nil {
		return false, err
	}
	if _, err := io.ReadFull(conn, frame[:]); err != nil {
		return false, err
	}
	switch string(frame[:]) {
	case "FDCY":
		return true, nil
	case "FDCU":
		return false, nil
	default:
		return false, errors.New("invalid protected capture cleanup response")
	}
}

func (a captureUploadAuthority) validStageBinding() bool {
	if a.OriginHost == contract.DesignCaptureHost {
		return filepath.IsAbs(a.StageInput)
	}
	return a.OriginHost != "" && a.StageInput == ""
}

func (a captureUploadAuthority) redemptionReady(preflight func(string) bool) bool {
	// A separate origin was checked by the coordinator on its own poll.
	// Its input directory stays on that executor.
	return a.validStageBinding() && (a.OriginHost != contract.DesignCaptureHost || preflight(a.StageInput))
}

// The supervisor passes host authority on a private inherited pipe. Neither
// the command line, job directory, guest, nor stdout carries it.
func captureBrokerCLI(args []string) error {
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		return captureFailure("validate_invocation", "invalid_invocation")
	}
	if err := protectCaptureMemory(); err != nil {
		return captureIOFailure("protect_memory", err)
	}
	pipe := os.NewFile(3, "capture-authority")
	if pipe == nil {
		return captureFailure("read_authority", "unavailable")
	}
	var auth captureUploadAuthority
	decoder := json.NewDecoder(io.LimitReader(pipe, 16384))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&auth)
	_ = pipe.Close()
	if err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return captureFailure("read_authority", "invalid_authority")
		}
		return captureIOFailure("read_authority", err)
	}
	if auth.URL == "" || auth.Token == "" || !captureID.MatchString(auth.Execution) || !auth.validStageBinding() {
		return captureFailure("read_authority", "invalid_authority")
	}
	permit, err := json.Marshal(auth.Permit)
	if err != nil {
		return captureFailure("encode_permit", "invalid_permit")
	}
	client := newTransferClient(auth.URL, auth.Token, contract.DesignCaptureHost, auth.Access)
	client.accessHosts = auth.Stores
	auth.Token, auth.Access = "", nil
	jobDeadline := time.Now().Add(time.Duration(contract.DesignCaptureTimeoutMS) * time.Millisecond)
	permitDeadline := time.Unix(auth.Permit.ExpiresAt, 0)
	beforeSend := func() error {
		if !auth.redemptionReady(captureStageReady) {
			return captureFailure("check_destination", "unavailable")
		}
		if auth.Admission != nil {
			ctx, cancel := context.WithDeadline(context.Background(), minTime(jobDeadline, permitDeadline))
			defer cancel()
			if auth.Admission.claim(ctx, auth.Execution) != nil {
				return captureFailure("claim_admission", "ticket_unavailable")
			}
		}
		return nil
	}
	conn, receipt, archive, err := awaitCaptureBroker(dialCaptureBroker, args[0], permit,
		permitDeadline, jobDeadline, 2*time.Second, beforeSend)
	if err == nil {
		defer conn.Close()
		err = uploadCaptureResponse(client, auth.Execution, conn, receipt, archive, jobDeadline)
	}
	if err != nil {
		// Every failed capture keeps its diagnosis: the guest output when it sent
		// any, else the failure line. An upload refusal is reported before it.
		text := err.Error()
		var failure contract.DesignCaptureBrokerFailure
		if errors.As(err, &failure) && failure.Diagnostic != "" {
			text = failure.Diagnostic
		}
		if uploadCaptureDiagnostic(client, auth.Execution, text) != nil {
			fmt.Fprintln(os.Stderr, "executor: diagnostic artifact upload failed")
		}
	}
	return err
}

// Only explicit pre-admission busy is retried. Once the broker admits the job,
// any transport failure is terminal because the permit may have been spent.
func awaitCaptureBroker(dial func() (net.Conn, error), input string, permit []byte, expires, deadline time.Time, interval time.Duration, beforeSend func() error) (net.Conn, int64, int64, error) {
	until := minTime(expires, deadline)
	for time.Now().Before(until) {
		conn, err := dial()
		if err != nil {
			return nil, 0, 0, err
		}
		receipt, archive, err := captureBrokerResponse(conn, input, permit, until, deadline, beforeSend)
		if err == nil {
			return conn, receipt, archive, nil
		}
		_ = conn.Close()
		if !errors.Is(err, errCaptureBusy) {
			return nil, 0, 0, err
		}
		time.Sleep(min(interval, time.Until(until)))
	}
	return nil, 0, 0, captureFailure("await_admission", "permit_expired")
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func captureBrokerResponse(conn net.Conn, input string, permit []byte, until, deadline time.Time, beforeSend func() error) (int64, int64, error) {
	if err := conn.SetDeadline(deadline); err != nil {
		return 0, 0, captureIOFailure("set_deadline", err)
	}
	if err := conn.SetReadDeadline(minTime(until, time.Now().Add(5*time.Second))); err != nil {
		return 0, 0, captureIOFailure("set_deadline", err)
	}
	var admission [4]byte
	_, err := io.ReadFull(conn, admission[:])
	if !time.Now().Before(until) && (err == nil || errors.Is(err, os.ErrDeadlineExceeded)) {
		return 0, 0, captureFailure("await_admission", "permit_expired")
	}
	if err != nil {
		return 0, 0, captureIOFailure("read_admission", err)
	}
	if string(admission[:]) == "FDB1" {
		return 0, 0, errCaptureBusy
	}
	if string(admission[:]) != "FDCA" {
		return 0, 0, captureFailure("read_admission", "invalid_frame")
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		return 0, 0, captureIOFailure("set_deadline", err)
	}
	root, err := os.OpenRoot(input)
	if err != nil {
		return 0, 0, captureIOFailure("open_input", err)
	}
	defer root.Close()
	items := []struct {
		name string
		step string
		max  int64
	}{{"request.json", "send_request", 8192}, {"base.bundle", "send_base", 60 << 20},
		{"overlay.json", "send_overlay", 3 << 20}, {"fixture.json", "send_fixture", 256 << 10}}
	if len(permit) == 0 || len(permit) > 1024 {
		return 0, 0, captureFailure("validate_permit", "invalid_permit")
	}
	if !time.Now().Before(until) {
		return 0, 0, captureFailure("await_admission", "permit_expired")
	}
	// Claim after broker admission and immediately before sending any permit.
	if err := beforeSend(); err != nil {
		return 0, 0, err
	}
	if _, err := io.WriteString(conn, "FDC1"); err != nil {
		return 0, 0, captureIOFailure("send_preamble", err)
	}
	if err := binary.Write(conn, binary.BigEndian, uint32(len(permit))); err != nil {
		return 0, 0, captureIOFailure("send_permit", err)
	}
	if _, err := conn.Write(permit); err != nil {
		return 0, 0, captureIOFailure("send_permit", err)
	}

	for _, item := range items {
		if err := sendCaptureInput(conn, root, item.name, item.max); err != nil {
			return 0, 0, captureIOFailure(item.step, err)
		}
	}
	var header [12]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return 0, 0, captureIOFailure("read_response_header", err)
	}
	receipt, archive := int64(binary.BigEndian.Uint32(header[4:8])), int64(binary.BigEndian.Uint32(header[8:12]))
	if string(header[:4]) == "FDE1" {
		return 0, 0, captureBrokerFailure(conn, receipt, archive)
	}
	if string(header[:4]) != "FDR1" || receipt <= 0 || receipt > captureReceiptLimit || archive <= 0 || archive > maxCaptureWire {
		return 0, 0, captureFailure("read_response_header", "invalid_frame")
	}
	return receipt, archive, nil
}

func captureBrokerFailure(conn io.Reader, code, reserved int64) error {
	phases := [...]contract.DesignCaptureFailure{
		contract.DesignCaptureGuestFailed, contract.DesignCaptureToolchain, contract.DesignCaptureGuestTransport, contract.DesignCaptureResultRejected,
	}
	// Only a guest failure carries a diagnostic, up to the 64 KiB the guest keeps.
	if reserved < 0 || reserved > captureDiagnosticMax || reserved != 0 && code != 1 || code < 1 || code > int64(len(phases)) {
		return captureFailure("broker_result", "invalid_frame")
	}
	var diagnostic string
	if reserved > 0 {
		raw := make([]byte, reserved)
		if _, err := io.ReadFull(conn, raw); err != nil {
			return captureIOFailure("broker_result", err)
		}
		diagnostic = cleanCaptureDiagnostic(raw)
	}
	var extra [1]byte
	if n, err := io.ReadFull(conn, extra[:]); n != 0 {
		return captureFailure("broker_result", "unexpected_data")
	} else if err != io.EOF {
		return captureIOFailure("broker_result", err)
	}
	failure := contract.DesignCaptureBrokerFailure{Step: "broker_result", Detail: string(phases[code-1]), Diagnostic: diagnostic}
	return failure
}

const captureDiagnosticMax = 64<<10 + 64 // output tail plus the guest's header line

// The guest already redacted and bounded the text. Repeat both here because
// the guest is untrusted: valid UTF-8, no control bytes, no shared credential shapes.
func cleanCaptureDiagnostic(raw []byte) string {
	text := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || r >= ' ' && r != 0x7f {
			return r
		}
		return -1
	}, strings.ToValidUTF8(string(raw), "\uFFFD"))
	return strings.TrimSpace(contract.RedactSecrets(text))
}

// The diagnostic artifact is best effort and never changes the failure.
func uploadCaptureDiagnostic(client *transferClient, execution, diagnostic string) error {
	f, err := anonymousCaptureFile()
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.WriteString(f, diagnostic+"\n"); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(execution + "\x00diagnostic.txt"))
	body := transferJob{Path: fmt.Sprintf("/proc/self/fd/%d", f.Fd()), ExecutionId: execution, Name: "diagnostic.txt", MediaType: "text/plain", Required: false}
	return settlePrivateCaptureUpload(client, fmt.Sprintf("script-%x", sum[:16]), &body, time.Now().Add(20*time.Second), time.Second)
}

func uploadCaptureResponse(client *transferClient, execution string, wire io.Reader, receipt, archive int64, deadline time.Time) error {
	return collectPrivateCapture(wire, receipt, archive, func(name, path string) error {
		// Same stable IDs as sessionless script artifacts, with no plaintext
		// output or spool file. Unsettled partial uploads cannot pass the job gate.
		sum := sha256.Sum256([]byte(execution + "\x00" + name))
		id := fmt.Sprintf("script-%x", sum[:16])
		body := transferJob{Path: path, ExecutionId: execution, Name: name, MediaType: mediaType(name), Required: true}
		return settlePrivateCaptureUpload(client, id, &body, deadline, time.Second)
	})
}

func settlePrivateCaptureUpload(client *transferClient, id string, body *transferJob, deadline time.Time, delay time.Duration) error {
	for time.Now().Before(deadline) {
		_, f := runUpload(client, nil, id, body)
		if f == nil {
			return nil
		}
		if !f.retry {
			break
		}
		time.Sleep(min(delay, time.Until(deadline)))
		delay = min(2*delay, 10*time.Second)
	}
	return errors.New("private capture artifact upload did not settle")
}

func collectPrivateCapture(wire io.Reader, receipt, archive int64, publish func(string, string) error) error {
	files := []struct {
		name   string
		read   string
		upload string
		size   int64
		file   *os.File
	}{{"receipt.json", "read_receipt", "upload_receipt", receipt, nil},
		{"capture.tar", "read_archive", "upload_archive", archive, nil}}
	defer func() {
		for _, row := range files {
			if row.file != nil {
				_ = row.file.Close()
			}
		}
	}()
	for i := range files {
		row := &files[i]
		var err error
		row.file, err = anonymousCaptureFile()
		if err != nil {
			return captureIOFailure(row.read, err)
		}
		if _, err := io.CopyN(row.file, wire, row.size); err != nil {
			return captureIOFailure(row.read, err)
		}
	}
	var extra [1]byte
	if n, err := io.ReadFull(wire, extra[:]); n != 0 {
		return captureFailure("finish_response", "unexpected_data")
	} else if !errors.Is(err, io.EOF) {
		return captureIOFailure("finish_response", err)
	}
	for _, row := range files {
		if err := publish(row.name, fmt.Sprintf("/proc/self/fd/%d", row.file.Fd())); err != nil {
			return captureFailure(row.upload, "upload_unsettled")
		}
	}
	return nil
}

func sendCaptureInput(conn io.Writer, root *os.Root, name string, max int64) error {
	st, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > max {
		return errCaptureInvalidInput
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(st, current) {
		return errCaptureInvalidInput
	}
	if err := binary.Write(conn, binary.BigEndian, uint32(st.Size())); err != nil {
		return err
	}
	_, err = io.CopyN(conn, f, st.Size())
	return err
}
