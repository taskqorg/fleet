package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"fleet/contract"
)

const (
	rendererApprovalFile = "/etc/fleet-render-vm/qualification.json"
	rendererManifestFile = "/opt/fleet-render-vm/bin/launch.json"
)

var rendererComponents = []string{
	"vm-broker.py", "vm-preflight.py", "vm-capture.py", "vm-capture-host.py",
	"vm-guest.py", "vm-guest-worker.py", "vm-guest-worker.mjs", "vm-capture-guest.py", "vm-readiness.py",
}

var rendererRequestID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)
var errRendererApprovalChanged = errors.New("renderer approval changed")

type rendererApproval struct {
	Project        string `json:"project"`
	Host           string `json:"host"`
	RequestID      string `json:"requestId"`
	ReleaseVersion string `json:"releaseVersion"`
	ReleaseCommit  string `json:"releaseCommit"`
	ReleaseSHA     string `json:"releaseSha256"`
	LaunchSHA      string `json:"launchSha256"`
}

type rendererRelease struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Target  string `json:"target"`
}

func hexSize(s string, size int) bool {
	data, err := hex.DecodeString(s)
	return err == nil && len(data) == size && hex.EncodeToString(data) == s
}

// The approval and launch manifest are protected operator inputs. Never open a
// symlink, a special file or a group/world-writable record as root.
func readRendererOperatorFile(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || !rootOwned(dir) {
		return nil, errors.New("untrusted renderer record directory")
	}
	if !before.Mode().IsRegular() || !rootOwned(before) {
		return nil, errors.New("untrusted renderer record")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if after, err := f.Stat(); err != nil || !os.SameFile(before, after) || !rootOwned(after) {
		return nil, errors.New("renderer record changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if len(data) > 8192 {
		return nil, errors.New("renderer record exceeds manifest size")
	}
	return data, err
}

func rootOwned(info os.FileInfo) bool {
	return fileUID(info) == 0 && info.Mode().Perm()&0o022 == 0
}

func fileUID(info os.FileInfo) uint32 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Uid
	}
	return ^uint32(0)
}

func decodeRendererApproval(raw []byte, host, target string) (rendererApproval, bool) {
	var a rendererApproval
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return a, false
	}
	return a, a.Project == "fleet" && a.Host == contract.DesignCaptureHost && a.Host == host &&
		target == "linux-amd64" && rendererRequestID.MatchString(a.RequestID) &&
		verRe.MatchString(a.ReleaseVersion) && hexSize(a.ReleaseCommit, 20) &&
		hexSize(a.ReleaseSHA, 32) && hexSize(a.LaunchSHA, 32)
}

func (a rendererApproval) result(state contract.RendererQualificationState, reason string) contract.RendererQualification {
	return contract.RendererQualification{State: state, Reason: optional(reason), RequestId: &a.RequestID,
		ReleaseVersion: &a.ReleaseVersion, ReleaseCommit: &a.ReleaseCommit, ReleaseSha256: &a.ReleaseSHA, LaunchSha256: &a.LaunchSHA}
}

func (a rendererApproval) matches(result contract.RendererQualification) bool {
	return str(result.RequestId) == a.RequestID && str(result.ReleaseVersion) == a.ReleaseVersion &&
		str(result.ReleaseCommit) == a.ReleaseCommit && str(result.ReleaseSha256) == a.ReleaseSHA &&
		str(result.LaunchSha256) == a.LaunchSHA
}

func (a rendererApproval) matchesLaunch(raw []byte) bool {
	var manifest struct{ ReleaseCommit, ReleaseSha256 string }
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]) == a.LaunchSHA && json.Unmarshal(raw, &manifest) == nil &&
		manifest.ReleaseCommit == a.ReleaseCommit && manifest.ReleaseSha256 == a.ReleaseSHA
}

// Install into the updater's protected, versioned staging area. The existing
// renderer rotation owns the active broker and golden. The allowlisted files
// from each signed release are kept by digest, independently of native pruning.
func (u *updater) stageRenderer(root string, a rendererApproval) (brokerSHA [32]byte, err error) {
	dir := filepath.Join(root, a.ReleaseSHA)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := u.installRendererStage(root, dir, a); err != nil {
			return brokerSHA, err
		}
	}
	var release rendererRelease
	if !readJSON(filepath.Join(dir, "release.json"), &release) ||
		release != (rendererRelease{Version: a.ReleaseVersion, Commit: a.ReleaseCommit, Target: "linux-amd64"}) {
		return brokerSHA, errors.New("staged renderer release differs")
	}
	broker, err := os.ReadFile(filepath.Join(dir, "vm-broker.py"))
	return sha256.Sum256(broker), err
}

func (u *updater) installRendererStage(root, dir string, a rendererApproval) error {
	file := "fleet-" + a.ReleaseVersion + "-linux-amd64.tgz"
	at := u.base + "/download/v" + a.ReleaseVersion + "/"
	want, err := u.signedArchiveDigest(at, file)
	if err != nil {
		return err
	}
	if want != a.ReleaseSHA {
		return errors.New("signed renderer archive differs from approval")
	}
	stage, err := os.MkdirTemp(root, ".renderer-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	archive := filepath.Join(stage, file)
	got, err := u.download(at+file, archive)
	if err != nil {
		return err
	}
	if want != got {
		return errors.New("downloaded renderer archive differs from signed digest")
	}
	tree := filepath.Join(stage, "unpacked")
	if err := unpack(archive, tree); err != nil {
		return err
	}
	var release rendererRelease
	if !readJSON(filepath.Join(tree, "release.json"), &release) ||
		release != (rendererRelease{Version: a.ReleaseVersion, Commit: a.ReleaseCommit, Target: "linux-amd64"}) {
		return errors.New("renderer release metadata differs from approval")
	}
	for _, name := range rendererComponents {
		if err := copyFile(filepath.Join(tree, "deploy/design-verifier", name), filepath.Join(stage, name), 0o400); err != nil {
			return err
		}
	}
	if err := copyFile(filepath.Join(tree, "release.json"), filepath.Join(stage, "release.json"), 0o400); err != nil {
		return err
	}
	if err := os.RemoveAll(tree); err != nil {
		return err
	}
	if err := os.Remove(archive); err != nil {
		return err
	}
	return os.Rename(stage, dir)
}

// This runs under the PDS18 updater lock. A durable claim fences a request
// before dispatch: even a crash between dispatch and receipt cannot repeat it.
func (u *updater) qualifyRenderer(root string, a rendererApproval, manifest func() ([]byte, error),
	probe func(rendererApproval, [32]byte) (*contract.RendererWorkerChecks, error),
) (contract.RendererQualification, error) {
	record := filepath.Join(root, "request-"+a.RequestID+".json")
	var previous contract.RendererQualification
	if b, err := os.ReadFile(record); err == nil {
		if json.Unmarshal(b, &previous) != nil || !a.matches(previous) {
			return a.result(contract.RendererQualificationStateRefused, "request_conflict"), nil
		}
		switch previous.State {
		case contract.RendererQualificationStateChecked, contract.RendererQualificationStateUnconfirmed:
			return previous, nil
		case contract.RendererQualificationStateStaged:
			// No guest ran. Continue with the already bound request.
		default:
			return a.result(contract.RendererQualificationStateRefused, "request_conflict"), nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return previous, err
	}
	brokerSHA, err := u.stageRenderer(root, a)
	if err != nil {
		return a.result(contract.RendererQualificationStateRefused, "signed_stage_unavailable"), err
	}
	staged := a.result(contract.RendererQualificationStateStaged, "approved_launch_not_observed")
	if previous.State == "" {
		if err := writeJSON(record, staged, 0o600); err != nil {
			return staged, err
		}
	}
	raw, err := manifest()
	if errors.Is(err, errRendererApprovalChanged) {
		return a.result(contract.RendererQualificationStateRefused, "approval_changed"), nil
	}
	if err != nil || !a.matchesLaunch(raw) {
		return staged, nil
	}
	result := a.result(contract.RendererQualificationStateUnconfirmed, "probe_outcome_unconfirmed")
	result.At = new(u.now().UnixMilli())
	if err := writeJSON(record, result, 0o600); err != nil {
		return result, err
	}
	checks, err := probe(a, brokerSHA)
	if errors.Is(err, errRendererProbeNotAdmitted) {
		// No request reached the guest. A later tick can retry admission.
		if err := writeJSON(record, staged, 0o600); err != nil {
			return result, err
		}
		staged.Reason = new("broker_not_admitted")
		return staged, nil
	}
	if err != nil {
		return result, err
	}
	if checks == nil || !checks.Cleanup {
		return result, errors.New("renderer probe lacks confirmed teardown")
	}
	result.State = contract.RendererQualificationStateChecked
	result.Reason = nil
	result.Checks = checks
	result.At = new(u.now().UnixMilli())
	if err := writeJSON(record, result, 0o600); err != nil {
		return a.result(contract.RendererQualificationStateUnconfirmed, "probe_receipt_unavailable"), err
	}
	return result, nil
}

func (u *updater) rendererPass(stateDir, host, approvalFile string) error {
	var result contract.RendererQualification
	raw, err := readRendererOperatorFile(approvalFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
		err = nil
		result = contract.RendererQualification{State: contract.RendererQualificationStateDormant, Reason: new("approval_absent")}
	case err != nil:
		result = contract.RendererQualification{State: contract.RendererQualificationStateRefused, Reason: new("approval_unreadable")}
	default:
		a, valid := decodeRendererApproval(raw, host, u.target)
		if !valid {
			result = contract.RendererQualification{State: contract.RendererQualificationStateRefused, Reason: new("approval_scope_or_identity")}
			break
		}
		root := filepath.Join(stateDir, "renderer")
		if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, statErr := os.Lstat(root)
		if statErr != nil || !info.IsDir() || !rootOwned(info) || info.Mode().Perm() != 0o700 {
			return errors.New("untrusted renderer stage directory")
		}
		result, err = u.qualifyRenderer(root, a, func() ([]byte, error) {
			current, err := readRendererOperatorFile(approvalFile)
			if err != nil || !bytes.Equal(current, raw) {
				return nil, errRendererApprovalChanged
			}
			return readRendererOperatorFile(rendererManifestFile)
		}, probeRendererWorker)
	}
	receipt := filepath.Join(stateDir, contract.RendererReadinessFilename)
	var last contract.RendererQualification
	if !readJSON(receipt, &last) || !sameRendererReceipt(last, result) {
		if writeErr := writeJSON(receipt, result, 0o644); writeErr != nil {
			return writeErr
		}
	}
	return err
}

func sameRendererReceipt(first, second contract.RendererQualification) bool {
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(second)
	return bytes.Equal(a, b)
}
