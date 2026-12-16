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
	"strings"
	"syscall"

	"fleet/contract"
)

const (
	rendererManifestFile = "/opt/fleet-render-vm/bin/launch.json"
	// Receipt reason of a rendererStageRefusal: final for that release and launch.
	rendererStageRefused = "signed_stage_refused"
)

var rendererComponents = []string{
	"vm-broker.py", "vm-preflight.py", "vm-capture.py", "vm-capture-host.py",
	"vm-guest.py", "vm-guest-worker.py", "secret-patterns.txt", "vm-guest-worker.mjs", "vm-capture-guest.py", "vm-readiness.py",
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
	fields := map[string]*string{
		"project": &a.Project, "host": &a.Host, "requestId": &a.RequestID,
		"releaseVersion": &a.ReleaseVersion, "releaseCommit": &a.ReleaseCommit,
		"releaseSha256": &a.ReleaseSHA, "launchSha256": &a.LaunchSHA,
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return a, false
	}
	for dec.More() {
		start := dec.InputOffset()
		token, err := dec.Token()
		name, _ := token.(string)
		target := fields[name]
		key := bytes.TrimSpace(raw[start:dec.InputOffset()])
		key = bytes.TrimSpace(bytes.TrimPrefix(key, []byte{','}))
		if err != nil || target == nil || string(key) != "\""+name+"\"" || dec.Decode(target) != nil {
			return a, false
		}
		delete(fields, name)
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') ||
		len(fields) != 0 || dec.Decode(new(json.RawMessage)) != io.EOF {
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
		(a.ReleaseCommit == "" || str(result.ReleaseCommit) == a.ReleaseCommit) && str(result.ReleaseSha256) == a.ReleaseSHA &&
		str(result.LaunchSha256) == a.LaunchSHA
}

// matchesLaunch: the launch manifest has the approved digest and is the manifest of this very release, so a
// previous release's golden is never qualified under this release's receipt.
func (a rendererApproval) matchesLaunch(raw []byte) bool {
	digest := sha256.Sum256(raw)
	var m struct {
		ReleaseCommit string `json:"releaseCommit"`
		ReleaseSHA    string `json:"releaseSha256"`
	}
	return hex.EncodeToString(digest[:]) == a.LaunchSHA && json.Unmarshal(raw, &m) == nil &&
		m.ReleaseCommit == a.ReleaseCommit && m.ReleaseSHA == a.ReleaseSHA
}

// This runs under the PDS18 updater lock. A durable claim fences a request
// before dispatch: even a crash between dispatch and receipt cannot repeat it.
func (u *updater) qualifyRenderer(root string, a rendererApproval, manifest func() ([]byte, error),
	probe func(rendererApproval, [32]byte, func() error) (*contract.RendererWorkerChecks, error),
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
	brokerSHA, err := u.stageRenderer(root, &a)
	if errors.As(err, new(rendererStageRefusal)) {
		return a.result(contract.RendererQualificationStateRefused, rendererStageRefused), err
	}
	if err != nil {
		return a.result(contract.RendererQualificationStateRefused, "signed_stage_unavailable"), err
	}
	staged := a.result(contract.RendererQualificationStateStaged, "approved_launch_not_observed")
	if previous.State == "" {
		if err := u.writeRendererRecord(record, staged); err != nil {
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
	claimed := false
	checks, err := probe(a, brokerSHA, func() error {
		result.At = new(u.now().UnixMilli())
		if err := u.writeRendererRecord(record, result); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if !claimed && errors.Is(err, errRendererProbeNotAdmitted) {
		staged.Reason = new("broker_not_admitted")
		return staged, nil
	}
	if err != nil {
		return result, err
	}
	if !claimed || checks == nil || !checks.Cleanup {
		return result, errors.New("renderer probe lacks confirmed teardown")
	}
	result.State = contract.RendererQualificationStateChecked
	result.Reason = nil
	result.Checks = checks
	result.At = new(u.now().UnixMilli())
	if err := u.writeRendererRecord(record, result); err != nil {
		return a.result(contract.RendererQualificationStateUnconfirmed, "probe_receipt_unavailable"), err
	}
	return result, nil
}

func (u *updater) rendererPass(stateDir, host, version string) error {
	var result, last contract.RendererQualification
	var err error
	receipt := filepath.Join(stateDir, contract.RendererReadinessFilename)
	known := readJSON(receipt, &last)
	if !known {
		last = contract.RendererQualification{}
	}
	switch {
	case host != contract.DesignCaptureHost || u.target != "linux-amd64":
		result = contract.RendererQualification{State: contract.RendererQualificationStateDormant, Reason: new("host_ineligible")}
	case !verRe.MatchString(version):
		result = contract.RendererQualification{State: contract.RendererQualificationStateDormant, Reason: new("release_unavailable")}
	default:
		raw, readErr := readRendererOperatorFile(rendererManifestFile)
		switch {
		case readErr != nil && !errors.Is(readErr, os.ErrNotExist):
			result = contract.RendererQualification{State: contract.RendererQualificationStateRefused, Reason: new("launch_unreadable")}
		default:
			// An absent launch.json is where a first re-pin starts: the release is staged anyway (the re-pin
			// needs the signed stage to write the manifest) and is probed only after the manifest exists.
			root := filepath.Join(stateDir, "renderer")
			if mkErr := os.Mkdir(root, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return mkErr
			}
			info, statErr := os.Lstat(root)
			if statErr != nil || !info.IsDir() || !rootOwned(info) || info.Mode().Perm() != 0o700 {
				return errors.New("untrusted renderer stage directory")
			}
			if syncErr := u.rendererSyncDir(stateDir); syncErr != nil {
				return syncErr
			}
			result, err = u.qualifyRelease(root, host, version, raw, last, func() ([]byte, error) {
				return readRendererOperatorFile(rendererManifestFile)
			}, probeRendererWorker)
		}
	}
	if !known || !sameRendererReceipt(last, result) {
		if writeErr := writeJSON(receipt, result, 0o644); writeErr != nil {
			return writeErr
		}
	}
	return err
}

// qualifyRelease builds the approval of one signed release and qualifies it.
// last is the receipt of the previous pass. The built approval starts without a
// release commit: staging reads it from the signed archive's release.json, so a
// release is staged and, once its re-pin has written launch.json, probed. A
// refusal decided by the signed bytes is recorded once and not downloaded again.
func (u *updater) qualifyRelease(root, host, version string, launch []byte, last contract.RendererQualification,
	manifest func() ([]byte, error),
	probe func(rendererApproval, [32]byte, func() error) (*contract.RendererWorkerChecks, error),
) (contract.RendererQualification, error) {
	launchSHA := sha256.Sum256(launch)
	a := rendererApproval{
		Project: "fleet",
		Host:    host,
		// The launch digest is part of the request: a re-pin of the same release is a new request.
		RequestID:      "release-" + strings.ReplaceAll(version, ".", "-") + "-" + hex.EncodeToString(launchSHA[:6]),
		ReleaseVersion: version,
		LaunchSHA:      hex.EncodeToString(launchSHA[:]),
	}
	final := last.State == contract.RendererQualificationStateRefused && str(last.Reason) == rendererStageRefused &&
		str(last.RequestId) == a.RequestID && str(last.ReleaseVersion) == a.ReleaseVersion && str(last.LaunchSha256) == a.LaunchSHA
	sums, sig, err := u.releaseSignature(u.base + "/download/v" + version + "/")
	if err == nil {
		a.ReleaseSHA, err = verifySignedArchiveDigest(u.key, sums, sig, a.archiveName())
	}
	if err != nil {
		if final {
			return last, err // An unreadable signature says nothing new about the refused archive.
		}
		return contract.RendererQualification{State: contract.RendererQualificationStateRefused, Reason: new("signed_release_unavailable")}, err
	}
	if final && str(last.ReleaseSha256) == a.ReleaseSHA {
		return last, nil
	}
	return u.qualifyRenderer(root, a, manifest, probe)
}

func sameRendererReceipt(first, second contract.RendererQualification) bool {
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(second)
	return bytes.Equal(a, b)
}
