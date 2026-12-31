package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"fleet/contract"
)

func isPrivatePreviewJob(c contract.Command) bool {
	return c.Script != nil && c.Script.Payload != nil && c.Script.Payload.Command == contract.PrivatePreviewScript
}

type privatePreviewReport struct {
	Status      string               `json:"status"`
	Browser     string               `json:"browser,omitempty"`
	InputSHA256 string               `json:"inputSha256"`
	Steps       []privatePreviewStep `json:"steps"`
	Error       string               `json:"error,omitempty"`
}

type privatePreviewStep struct {
	Scene     string          `json:"scene"`
	Index     *int            `json:"index,omitempty"`
	Operation string          `json:"op"`
	ElapsedMs int             `json:"elapsedMs"`
	SHA256    string          `json:"sha256,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// The job receives one stored package at a fixed name. It never takes a
// browser command, user path or destination URL.
func runPrivatePreviewJob(args []string) error {
	if len(args) != 2 {
		return errors.New("private preview needs managed input and output")
	}
	input, err := os.Open(filepath.Join(args[0], contract.PrivatePreviewInput))
	if err != nil {
		return err
	}
	defer input.Close()
	raw, err := io.ReadAll(io.LimitReader(input, contract.PrivatePreviewPackageBytes+1))
	if err != nil || len(raw) > contract.PrivatePreviewPackageBytes || !json.Valid(raw) {
		return errors.New("invalid private preview package")
	}
	report := privatePreviewReport{Status: "failed", InputSHA256: sha(raw)}
	err = collectPrivatePreview(raw, args[1], &report)
	if err != nil {
		report.Status = "failed"
		report.Error = err.Error()
	}
	data, encodeErr := json.Marshal(report)
	if encodeErr != nil {
		return encodeErr
	}
	if writeErr := os.WriteFile(filepath.Join(args[1], "output.json"), data, 0600); writeErr != nil {
		return writeErr
	}
	if err != nil {
		return err
	}
	if report.Status != "complete" {
		return errors.New("private preview stopped before all stages completed")
	}
	return nil
}

func collectPrivatePreview(raw json.RawMessage, output string, report *privatePreviewReport) error {
	socket := zoomReplaySocket()
	if socket == "" {
		return errors.New("private replay unit unavailable")
	}
	if os.Getenv("FLEET_HEAVY_CONTROL") == "" {
		return errors.New("private replay: admission binding unavailable")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	admission, owner, err := askHeavyLocal(ctx, "chrome-zoom")
	if err != nil {
		return err
	}
	defer owner.Close()
	lease, endLease := observeHeavyOwner(ctx, owner, admission.Ticket)
	defer endLease()
	if err := lease.Err(); err != nil {
		return err
	}
	// Match the managed browser's loopback isolation proof. No preview HTTP
	// listener is started and the probe does not serve anything.
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer probe.Close()
	conn, err := dialAdmittedZoomUnit(lease, socket, admission)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(lease, func() { _ = conn.Close() })
	defer stop()
	if err := json.NewEncoder(conn).Encode(M{"preview": raw, "probePort": probe.Addr().(*net.TCPAddr).Port}); err != nil {
		return err
	}
	var reply struct {
		privatePreviewReport
		NetNS      string   `json:"netns"`
		Interfaces []string `json:"interfaces"`
	}
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		return errors.New("private replay returned no terminal report")
	}
	local, err := os.Readlink("/proc/self/ns/net")
	if err != nil || reply.NetNS == "" || reply.NetNS == local || len(reply.Interfaces) != 1 || reply.Interfaces[0] != "lo" {
		return errors.New("private replay isolation or input could not be verified")
	}
	if reply.Status != "complete" && reply.Status != "partial" {
		return errors.New("private replay returned invalid status")
	}
	for i := range reply.Steps {
		step := &reply.Steps[i]
		if step.Operation != "png" || len(step.Result) == 0 {
			continue
		}
		var frame struct {
			PNG      []byte          `json:"png"`
			SHA256   string          `json:"sha256"`
			Viewport json.RawMessage `json:"viewport"`
		}
		if json.Unmarshal(step.Result, &frame) != nil || sha(frame.PNG) != frame.SHA256 {
			return errors.New("private preview PNG identity mismatch")
		}
		name := fmt.Sprintf("frame-%02d.png", i+1)
		if err := os.WriteFile(filepath.Join(output, name), frame.PNG, 0600); err != nil {
			return err
		}
		step.Result = json.RawMessage(enc(M{"file": name, "sha256": frame.SHA256, "viewport": frame.Viewport}))
	}
	report.Status, report.Browser, report.Steps = reply.Status, reply.Browser, reply.Steps
	return nil
}
