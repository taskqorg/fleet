package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// DesignCaptureScript selects only the executor's fixed renderer transport.
// Coordinator-created script jobs carry an additional DesignCaptureCommand.
const DesignCaptureScript = "@fleet-design-capture/v1"
const DesignCaptureHost = "pds18-native"
const DesignCaptureCapability = "design-capture-broker-v2"
const DesignCaptureAdmissionCapability = "design-capture-admission-v1"

const designCaptureStageCapabilityPrefix = "design-capture-stage-linux-v2:"

// The value belongs to one active designer execution on its reporting host.
func DesignCaptureStageCapability(execution string) string {
	return designCaptureStageCapabilityPrefix + execution
}

// DesignCaptureStageExecution parses only the current exact-execution capability.
func DesignCaptureStageExecution(capability string) (string, bool) {
	execution, ok := strings.CutPrefix(capability, designCaptureStageCapabilityPrefix)
	return execution, ok && designCaptureID.MatchString(execution)
}

const DesignCaptureTimeoutMS = 900_000

// DesignCaptureFailure is safe to retain in the fixed capture job's process.closed event.
type DesignCaptureFailure string

const (
	DesignCaptureGuestFailed    DesignCaptureFailure = "guest_failed"
	DesignCaptureToolchain      DesignCaptureFailure = "toolchain"
	DesignCaptureGuestTransport DesignCaptureFailure = "guest_transport"
	DesignCaptureResultRejected DesignCaptureFailure = "result_rejected"
	designCaptureFailurePrefix                       = "fixed Fleet design capture failed: "
)

func (f DesignCaptureFailure) Error() string {
	return designCaptureFailurePrefix + string(f)
}

func DesignCaptureFailureFromProblem(problem string) (DesignCaptureFailure, bool) {
	line, ok := strings.CutPrefix(problem, "script exited 1: ")
	if !ok {
		return "", false
	}
	if diagnostic, ok := ParseDesignCaptureBrokerFailure(line); ok && diagnostic.Step == "broker_result" {
		return designCaptureFailurePhase(diagnostic.Detail)
	}
	value, ok := strings.CutPrefix(line, "executor: "+designCaptureFailurePrefix)
	if !ok {
		return "", false
	}
	return designCaptureFailurePhase(value)
}

func designCaptureFailurePhase(value string) (DesignCaptureFailure, bool) {
	switch phase := DesignCaptureFailure(value); phase {
	case DesignCaptureGuestFailed, DesignCaptureToolchain, DesignCaptureGuestTransport, DesignCaptureResultRejected:
		return phase, true
	}
	return "", false
}

// DesignCaptureBrokerFailure crosses the client process boundary as a fixed
// stderr line. Only these step and reason codes can enter traces and Problems.
type DesignCaptureBrokerFailure struct {
	Step   string `json:"failureStep"`
	Detail string `json:"failureDetail"`
	// Diagnostic is the guest designer's exit code and redacted output tail.
	// It is only set with broker_result (guest_failed) and never in the summary line.
	Diagnostic string `json:"diagnostic,omitempty"`
}

const designCaptureBrokerPrefix = "fixed Fleet design capture broker: "

func (f DesignCaptureBrokerFailure) summary() string {
	return designCaptureBrokerPrefix + f.Step + " (" + f.Detail + ")"
}

// Error is what the client prints after "executor: ": the diagnostic first,
// then the summary line last, so a tail that drops the start of a long
// diagnostic keeps the line.
func (f DesignCaptureBrokerFailure) Error() string {
	if f.Diagnostic == "" {
		return f.summary()
	}
	return f.compactDiagnostic() + "\nexecutor: " + f.summary()
}

// The executor keeps only the last 2000 bytes of stderr, so print the exit
// header and the end of the output; the artifact holds all of it.
func (f DesignCaptureBrokerFailure) compactDiagnostic() string {
	d := strings.TrimRight(f.Diagnostic, "\n")
	const keep = 3300
	if len(d) <= keep+100 {
		return d
	}
	head, _, _ := strings.Cut(d, "\n")
	tail := d[len(d)-keep:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return head + "\n[...]\n" + tail
}

// Text is the Problem text: the summary and the diagnostic after it.
func (f DesignCaptureBrokerFailure) Text() string {
	if f.Diagnostic == "" {
		return f.summary()
	}
	return f.summary() + "\n" + strings.TrimSpace(f.Diagnostic)
}

func ParseDesignCaptureBrokerFailure(stderr string) (DesignCaptureBrokerFailure, bool) {
	stderr = strings.TrimSpace(stderr)
	diagnostic := ""
	if i := strings.LastIndex(stderr, "\n"); i >= 0 {
		stderr, diagnostic = stderr[i+1:], strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(stderr[:i]), "executor: "))
	}
	line, ok := strings.CutPrefix(stderr, "executor: "+designCaptureBrokerPrefix)
	step, detail, split := strings.Cut(line, " (")
	if !ok || !split || !strings.HasSuffix(detail, ")") {
		return DesignCaptureBrokerFailure{}, false
	}
	detail = strings.TrimSuffix(detail, ")")
	switch step {
	case "validate_invocation", "protect_memory", "read_authority", "encode_permit",
		"check_socket", "connect", "verify_peer", "set_deadline", "read_admission",
		"open_input", "validate_permit", "check_destination", "await_admission",
		"send_preamble", "send_permit", "send_request", "send_base", "send_overlay", "send_fixture",
		"read_response_header", "broker_result", "read_receipt", "read_archive",
		"finish_response", "upload_receipt", "upload_archive":
	default:
		return DesignCaptureBrokerFailure{}, false
	}
	switch detail {
	case "invalid_invocation", "invalid_authority", "unavailable", "invalid_socket", "peer_rejected", "invalid_frame",
		"invalid_input", "invalid_permit", "permit_expired", "unexpected_data", "upload_unsettled",
		"timeout", "eof", "truncated", "closed", "permission_denied", "not_found", "io_error":
	default:
		if _, ok := designCaptureFailurePhase(detail); step != "broker_result" || !ok {
			return DesignCaptureBrokerFailure{}, false
		}
	}
	if step != "broker_result" || detail != string(DesignCaptureGuestFailed) {
		// Only a guest failure has guest text; other lines before the summary are notes.
		diagnostic = ""
	}
	return DesignCaptureBrokerFailure{Step: step, Detail: detail, Diagnostic: diagnostic}, true
}

type DesignCaptureScope struct {
	Project   string `json:"project"`
	Task      string `json:"task"`
	Session   string `json:"session"`
	Execution string `json:"execution"`
}

type DesignCaptureJobRequest struct {
	DesignCaptureScope
	Version       int    `json:"version"`
	Job           string `json:"job"`
	Nonce         string `json:"nonce"`
	Base          string `json:"base"`
	BaseSHA256    string `json:"baseSha256"`
	OverlaySHA256 string `json:"overlaySha256"`
	FixtureSHA256 string `json:"fixtureSha256"`
}

type DesignCaptureProducer struct {
	Commit  string `json:"commit"`
	Version string `json:"version"`
	Target  string `json:"target"`
}

type DesignCaptureRuntime struct {
	ImageSHA256 string `json:"imageSha256"`
	FontSHA256  string `json:"fontSha256"`
	LockSHA256  string `json:"lockSha256"`
	Node        string `json:"node"`
	Chromium    string `json:"chromium"`
	Playwright  string `json:"playwright"`
}

type DesignCaptureArchive struct {
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type DesignCaptureCommand struct {
	RequestID    string                  `json:"requestId"`
	OriginHost   string                  `json:"originHost"` // coordinator/executor routing only
	Request      DesignCaptureJobRequest `json:"request"`
	Producer     DesignCaptureProducer   `json:"producer"`
	Runtime      DesignCaptureRuntime    `json:"runtime"`
	LaunchSHA256 string                  `json:"launchSha256"`
}

type DesignCaptureStoredJob struct {
	Request       DesignCaptureJobRequest `json:"request"`
	RequestSHA256 string                  `json:"requestSha256"`
	ReceiptSHA256 string                  `json:"receiptSha256"`
	Producer      DesignCaptureProducer   `json:"producer"`
	Runtime       DesignCaptureRuntime    `json:"runtime"`
	Capture       DesignCaptureArchive    `json:"capture"`
}

type DesignCaptureReturn struct {
	Job             DesignCaptureStoredJob `json:"job"`
	ReceiptArtifact string                 `json:"receiptArtifact"`
	CaptureArtifact string                 `json:"captureArtifact"`
}

var designCaptureID = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
var designCaptureHash = regexp.MustCompile(`^[a-f0-9]{64}$`)
var designCaptureCommit = regexp.MustCompile(`^[a-f0-9]{40}$`)

func (r DesignCaptureJobRequest) Valid() bool {
	return r.Version == 1 && r.Project == "fleet" && designCaptureID.MatchString(r.Task) &&
		designCaptureID.MatchString(r.Session) && designCaptureID.MatchString(r.Execution) &&
		designCaptureID.MatchString(r.Job) && r.Job != r.Execution && designCaptureCommit.MatchString(r.Base) &&
		designCaptureHash.MatchString(r.Nonce) && designCaptureHash.MatchString(r.BaseSHA256) &&
		designCaptureHash.MatchString(r.OverlaySHA256) && designCaptureHash.MatchString(r.FixtureSHA256)
}

func (r DesignCaptureJobRequest) Bytes() []byte {
	b, _ := json.Marshal(r)
	return b
}

func (r DesignCaptureJobRequest) Digest() string {
	h := sha256.Sum256(r.Bytes())
	return hex.EncodeToString(h[:])
}

func (p DesignCaptureProducer) Valid() bool {
	return designCaptureCommit.MatchString(p.Commit) && p.Version != "" && len(p.Version) < 100 && p.Target == "linux-amd64"
}

func (r DesignCaptureRuntime) Valid() bool {
	return designCaptureHash.MatchString(r.ImageSHA256) && designCaptureHash.MatchString(r.FontSHA256) &&
		designCaptureHash.MatchString(r.LockSHA256) && r.Node != "" && r.Chromium != "" && r.Playwright != "" &&
		len(r.Node) < 100 && len(r.Chromium) < 100 && len(r.Playwright) < 100
}

// Only the host transport sends the permit to the broker. The guest reads the
// request and three immutable inputs from the subsequent, credential-free frame.
type DesignCapturePermit struct {
	ExpiresAt          int64  `json:"expiresAt"`
	InstallationSHA256 string `json:"installationSha256"`
	Signature          string `json:"signature"`
}

func (c DesignCaptureCommand) InstallationDigest() string {
	if !c.Producer.Valid() || !c.Runtime.Valid() || !designCaptureHash.MatchString(c.LaunchSHA256) {
		return ""
	}
	raw, _ := json.Marshal(struct {
		Producer     DesignCaptureProducer `json:"producer"`
		Runtime      DesignCaptureRuntime  `json:"runtime"`
		LaunchSHA256 string                `json:"launchSha256"`
	}{c.Producer, c.Runtime, c.LaunchSHA256})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (r DesignCaptureJobRequest) PermitMessage(expiresAt int64, installation string) []byte {
	b, _ := json.Marshal(struct {
		Job                string `json:"job"`
		Host               string `json:"host"`
		RequestSHA256      string `json:"requestSha256"`
		InstallationSHA256 string `json:"installationSha256"`
		ExpiresAt          int64  `json:"expiresAt"`
	}{r.Job, DesignCaptureHost, r.Digest(), installation, expiresAt})
	return append([]byte("fleet:design-capture-permit:v2\n"), b...)
}

// DesignCaptureDiagnosticFromProblem is the designer's error text a stored capture failure keeps.
func DesignCaptureDiagnosticFromProblem(problem string) string {
	line, ok := strings.CutPrefix(problem, "script exited 1: ")
	if !ok {
		return ""
	}
	failure, _ := ParseDesignCaptureBrokerFailure(line)
	return failure.Diagnostic
}
