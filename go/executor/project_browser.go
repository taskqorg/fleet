package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/executor/supervise"
	"fleet/obs"

	"golang.org/x/sys/unix"
)

//go:embed project_browser.cjs
var projectBrowserScript string

// zoomUnitScript is what the adapter and the private network unit's worker share for a live zoom. The adapter gets it
// as its own argument: Linux caps one argument at 128 KiB and the adapter is close to that.
//
//go:embed project_browser_zoom_unit.cjs
var zoomUnitScript string

// browserCaptureDir is where the adapter writes a run's pictures. On macOS it runs outside the shell guard
// (browserLaunch), so the folder lies in the install paths: no run can swap it or a folder above it for a link into a
// private folder.
func browserCaptureDir(root, execution string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(root, "shell-guard", "captures", execution)
	}
	return filepath.Join(runTempDir(root, execution), "browser-captures")
}

// Site captures put a fixed tEXt chunk immediately after IHDR. Read the
// screenshot's marker even when it was copied or renamed before upload.
func isSiteScreenshot(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	const marker = "\x00\x00\x00\x1ctEXtFleet\x00Possible personal data"
	var prefix [33 + len(marker)]byte
	_, err = io.ReadFull(file, prefix[:])
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil
	}
	return err == nil && bytes.HasPrefix(prefix[:], []byte("\x89PNG\r\n\x1a\n")) && string(prefix[33:]) == marker, err
}

func projectBrowserServer(config M, managed bool) M {
	arg := "managed"
	if !managed {
		arg = enc(config)
	}
	tools := []any{"navigate", "read", "evaluate", "click", "fill", "press", "drag", "tap", "open_tab", "return_tab", "zoom", "emulate", "screenshot", "close"}
	dependencies := M{"fleet-browser-chromium": os.Getenv("FLEET_BROWSER_EXECUTABLE")}
	owned := []any{"fleet-browser-chromium"}
	// Match the adapter's discovery for the prepared grant. Preview tools are
	// available in mixed sessions, with the adapter enforcing the current origin.
	if jIsTrue(config, "damVerification") {
		if len(jArr(config, "previewOrigins")) == 0 {
			tools = []any{"navigate", "assert", "close"}
		} else {
			tools = append(tools, "assert")
		}
	}
	if jIsTrue(config, "privateScenes") {
		tools = append(tools, "open_scene")
		dependencies[sceneChromium] = dependencies["fleet-browser-chromium"]
		owned = append(owned, sceneChromium)
	}
	if jIsTrue(config, "captureMatrix") && len(jArr(config, "previewOrigins")) > 0 {
		tools = append(tools, "capture_matrix")
	}
	if config["zoomReplaySocket"] != nil && len(jArr(config, "previewOrigins")) > 0 {
		tools = append(tools, "zoom_replay")
	}
	if config["requestOutcomeOps"] != nil {
		tools = append(tools, "request_outcomes")
	}
	// What the launch runs besides this executable. Claude's shell prefix lets the launch out of its guard only when
	// no run can write any of them (browserLaunch).
	node, _ := exec.LookPath("node")
	return M{
		"hostFiles":         []any{node, os.Getenv("FLEET_PLAYWRIGHT_MODULE"), os.Getenv("FLEET_BROWSER_EXECUTABLE")},
		"command":           exe(),
		"args":              []any{"mcp", "project-browser", arg},
		"tools":             tools,
		"dependencies":      dependencies,
		"ownedDependencies": owned,
	}
}

type browserBinding struct {
	PreviewOrigins jsonValue `json:"previewOrigins"`
	Production     jsonValue `json:"production"`
}

type browserAuthority struct {
	Config M                           `json:"config"`
	Node   string                      `json:"node"`
	Access contract.BrowserAccessReply `json:"access"`
	Fence  *siteBrowserFence           `json:"fence,omitempty"`
	Scene  *browserSceneScope          `json:"scene,omitempty"`
}

func browserProject(payload any) string {
	return typed[struct {
		ProjectId string `json:"projectId"`
	}](payload).ProjectId
}

func browserRuntime() bool {
	return isFile(os.Getenv("FLEET_PLAYWRIGHT_MODULE")) && isFile(os.Getenv("FLEET_BROWSER_EXECUTABLE"))
}

func browserConfig(payload any, origin string) (M, error) {
	projectID := browserProject(payload)
	if projectID == "" || (origin == contract.ProductionBrowserOrigin && projectID != contract.ProductionBrowserProject) {
		return nil, errors.New(contract.BrowserNotGranted)
	}
	var binding browserBinding
	path := os.Getenv("FLEET_BROWSER_BINDINGS")
	if path != "" {
		binding = readBrowserBinding(path, projectID)
	}
	previews, err := previewOrigins(binding)
	if err != nil && origin == "" {
		return nil, err
	}
	if len(previews) == 0 && origin == "" {
		return nil, errors.New(contract.BrowserNotGranted)
	}
	if !browserRuntime() {
		return nil, errors.New("browser-runtime-unready")
	}
	config := M{"module": os.Getenv("FLEET_PLAYWRIGHT_MODULE"), "executable": os.Getenv("FLEET_BROWSER_EXECUTABLE"), "ownedExecutor": exe(), "previewOrigins": previews, "timeoutMs": probeWait.Milliseconds()}
	if projectID == contract.ProductionBrowserProject {
		if len(previews) > 0 {
			config["captureMatrix"] = true
		}
		operations := make(map[string]bool, len(contract.Operations))
		for name, op := range contract.Operations {
			operations[name] = op.Read
		}
		config["requestOutcomeOps"] = operations
		if origin == contract.ProductionBrowserOrigin {
			config["requestOutcomeTraceOrigin"] = origin
		}
	}
	if origin != "" {
		config["production"] = M{"origin": origin} // a capture needs the coordinator's run-level authorization
		if projectID == "dam" && origin == "https://revilio.com" {
			config["damVerification"] = true
		}
	}
	if socket := zoomReplaySocket(); socket != "" && len(previews) > 0 && !jIsTrue(config, "damVerification") {
		config["zoomReplaySocket"] = socket
	}
	return config, nil
}

// hostGrantsBrowser: this host's bindings name the project. A start without that, and without a grant from the
// coordinator, ends as browser-project-not-granted; a named but broken grant keeps its own start failure.
func hostGrantsBrowser(projectID string) bool {
	if _, local, _ := localBrowserAccess(projectID); local {
		return true
	}
	previews, err := previewOrigins(readBrowserBinding(os.Getenv("FLEET_BROWSER_BINDINGS"), projectID))
	return err != nil || len(previews) != 0
}

func previewOrigins(binding browserBinding) ([]any, error) {
	previews, isList := binding.PreviewOrigins.V.([]any)
	invalid := errors.New("browser-preview-grant-invalid")
	if binding.PreviewOrigins.Set && !isList {
		return nil, invalid
	}
	for _, value := range previews {
		origin, _ := value.(string)
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "http" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, invalid
		}
	}
	return previews, nil
}

func readBrowserBinding(path, projectID string) browserBinding {
	raw, err := readBrowserFile(path, false)
	if err != nil {
		return browserBinding{}
	}
	return typed[map[string]browserBinding](json.RawMessage(raw))[projectID]
}

func readBrowserFile(path string, credential bool) ([]byte, error) {
	unready := errors.New("browser-authority-unready")
	if !filepath.IsAbs(path) {
		return nil, unready
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, unready
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || owner(info) != os.Geteuid() ||
		info.Mode().Perm()&0o077 != 0 || (credential && info.Mode() != 0o600) {
		return nil, unready
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return nil, unready
	}
	return raw, nil
}

func localBrowserAccess(projectID string) (contract.BrowserAccessReply, bool, error) {
	var access contract.BrowserAccessReply
	if projectID == contract.ProductionBrowserProject {
		return access, false, nil
	}
	raw := readBrowserBinding(os.Getenv("FLEET_BROWSER_BINDINGS"), projectID).Production.V
	if raw == nil {
		return access, false, nil
	}
	var grant contract.BrowserBindingProduction
	if err := json.Unmarshal([]byte(enc(raw)), &grant); err != nil {
		return access, true, errors.New("browser-production-grant-invalid")
	}
	env, err := readBrowserFile(grant.AccessFile, true)
	if err != nil {
		return access, true, err
	}
	access.Production, err = grant.Resolve(string(env))
	return access, true, err
}

// browserPipe sends only a small host-authored JSON value over an anonymous descriptor.
func browserPipe(value any) (*os.File, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("browser authority unavailable")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errtrack.Go("browser.authority", func() {
		defer w.Close()
		_, _ = w.Write(data)
	})
	return r, nil
}

func browserCommand(config any, home string, check bool) *exec.Cmd {
	return browserNodeCommand("node", config, home, check)
}

// The scoped launcher calls this command after recording its process identity.
// Keep the existing managed dependency validation and browser flags.
func runHeavyBrowser(args []string) error {
	if len(args) < 3 || os.Getenv("FLEET_MCP_GENERATION") == "" {
		return errors.New("managed browser generation unavailable")
	}
	if os.Getenv("FLEET_HEAVY_CONTROL") != "" && !heldHeavyLocal("chrome") {
		return errors.New("managed browser launch has no admitted process scope")
	}
	dir, zoom, args := args[0], args[1], args[2:]
	percent, err := strconv.Atoi(zoom)
	if err != nil || (percent != 100 && percent != 125 && percent != 200) {
		return errors.New("managed browser zoom is invalid")
	}
	if filepath.Dir(dir) != filepath.Clean(os.TempDir()) || !strings.HasPrefix(filepath.Base(dir), "fleet-browser-") {
		return errors.New("browser profile outside execution scratch")
	}
	validated, err := ownedBrowserProfileFromArgs(args)
	if err != nil || validated != dir {
		return errors.New("managed browser launch arguments do not match its profile")
	}
	if err := createHeavyBrowserProfile(dir, percent); err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := fmt.Fprintln(os.Stdout, "profile-ready"); err != nil {
		return err
	}
	os.Args = append([]string{"fleet-browser-chromium"}, args...)
	return mcpOwnedCommand()
}

func createHeavyBrowserProfile(dir string, percent int) (err error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	if percent != 100 {
		profile := filepath.Join(dir, "Default")
		if err := os.Mkdir(profile, 0o700); err != nil {
			return err
		}
		preferences, err := json.Marshal(M{"partition": M{"default_zoom_level": M{"x": math.Log(float64(percent)/100) / math.Log(1.2)}}})
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(profile, "Preferences"), preferences, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func sceneChromiumCommand(chrome *exec.Cmd, stderr io.Writer) *exec.Cmd {
	cmd := obs.Command(exe(), append([]string{"scene-chromium", chrome.Path}, chrome.Args[1:]...)...)
	cmd.Dir, cmd.Env = os.Getenv("HOME"), mcpChildEnv(os.Getenv("PATH"))
	cmd.Stderr = stderr
	// Map the CDP streams to Chromium's fd 3 and 4. The guardian's lifetime and status stay private.
	cmd.ExtraFiles = []*os.File{os.Stdin, os.Stdout}
	return cmd.Cmd
}

func browserNodeCommand(node string, config any, home string, check bool) *exec.Cmd {
	// Linux limits each individual argument to 128 KiB. Split the trusted
	// embedded adapter on a line boundary and restore its CLI arguments in Node.
	cut := strings.LastIndexByte(projectBrowserScript[:len(projectBrowserScript)/2], '\n') + 1
	const loadAdapter = "eval(process.argv.splice(1, 2).join(''))"
	args := []string{"--import", "data:text/javascript;base64," + base64.StdEncoding.EncodeToString([]byte(zoomUnitScript)),
		"-e", loadAdapter, projectBrowserScript[:cut], projectBrowserScript[cut:], enc(config)}
	if check {
		args = append(args, "check")
	}
	c := obs.Command(node, args...)
	c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + os.TempDir()}
	for _, key := range []string{"FLEET_MCP_OWNER", "FLEET_MCP_GENERATION", mcpOwnerPIDKey, "FLEET_HEAVY_CONTROL", "FLEET_HEAVY_EXECUTOR"} {
		if value := os.Getenv(key); value != "" {
			c.Env = append(c.Env, key+"="+value)
		}
	}
	return c.Cmd
}

func serveProjectBrowser(arg string) error {
	var cmd *exec.Cmd
	if arg == "managed" {
		answer, connection, err := mcpOwnerCall(os.Getenv("FLEET_MCP_OWNER"), M{
			"action": "browser-authority", "generation": os.Getenv("FLEET_MCP_GENERATION"),
		})
		if err != nil {
			return errors.New("production browser authority is ungranted")
		}
		connection.Close()
		authority := typed[browserAuthority](answer["authority"])
		if fenced, _ := answer["fenced"].(bool); fenced {
			authority.Config["checkGeneration"] = true
			authority.Config["generationCheckMs"] = (30 * time.Second).Milliseconds()
		}
		cmd = browserNodeCommand(authority.Node, authority.Config, os.Getenv("HOME"), false)
		if authority.Config["production"] != nil {
			pipe, err := browserPipe(authority.Access)
			if err != nil {
				return err
			}
			defer pipe.Close()
			cmd.ExtraFiles = []*os.File{pipe}
		}
	} else {
		cfg, err := dec(arg)
		if err != nil {
			return err
		}
		obj, ok := cfg.(M)
		if !ok || obj["production"] != nil || obj["fixtureSocket"] != nil || obj["fixtureOrigin"] != nil || jIsTrue(obj, "privateScenes") {
			return errors.New("managed browser authority is ungranted")
		}
		if generation := os.Getenv("FLEET_MCP_GENERATION"); generation != "" && os.Getenv("FLEET_HEAVY_CONTROL") != "" {
			binding, lease, err := mcpOwnerCall(os.Getenv("FLEET_MCP_OWNER"),
				M{"action": "lookup", "generation": generation, "dependency": "fleet-browser-chromium"})
			if err != nil {
				return err
			}
			lease.Close()
			obj["ownerBrowserLaunch"] = binding["runInOwner"] == true
		}
		cmd = browserCommand(obj, os.Getenv("HOME"), false)
	}
	cmd.Stdin, cmd.Stdout = os.Stdin, os.Stdout
	return obs.RunCmd(cmd)
}

type browserProbeError string

func (e browserProbeError) Error() string { return string(e) }

type browserLaunchProbeError string

func (e browserLaunchProbeError) Error() string { return "browser-launch-failed: " + string(e) }

var browserLaunchProbeOutput = regexp.MustCompile(`^launch_failed: (spawn (EACCES|ENOENT|EPERM|unknown)|exit ([0-9]{1,3}|unknown)|signal (SIGABRT|SIGBUS|SIGILL|SIGINT|SIGKILL|SIGSEGV|SIGTERM|SIGTRAP|unknown)|CDP connect failed|no DevTools endpoint|no DevTools endpoint before timeout)$`)

func runBrowserIdentityProbe(ctx context.Context, reply heavyLocalReply, config M, home string, authority *browserAuthority) error {
	cmd := browserCommand(config, home, true)
	if authority != nil {
		cmd = browserNodeCommand(authority.Node, config, home, true)
		r, err := browserPipe(authority.Access)
		if err != nil {
			return err
		}
		defer r.Close()
		cmd.ExtraFiles = []*os.File{r}
	}
	return runBrowserProbeScope(ctx, reply, cmd, func() error {
		if authority != nil && authority.Fence != nil && !authority.Fence.currentContext(ctx) {
			return browserProbeError("authority-changed")
		}
		return browserProbeCommand(ctx, cmd, authority != nil)
	})
}

func (e *executor) browserAdmissionEnabled(ctx context.Context) (bool, error) {
	if e.heavyJournalPath == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	c := heavyCommandClient{host: e.host, transport: newTransferClient(e.url, e.token, e.host, accessToken(accessFile()))}
	mode, err := c.exchange(ctx, contract.HeavyCommandRequest{Action: "poll"})
	return mode.Enabled, err
}

func (e *executor) browserProbe(config M, home string, authority *browserAuthority) error {
	runtime := configuredLocalBrowser()
	ctx, cancel := context.WithTimeout(e.baseCtx(), probeWait)
	defer cancel()
	var owner mcpOwner
	err := owner.withHeavyLocalGrant(ctx, e.heavyLocalBinding(), "chrome", newHeavyInvocation(), func(reply heavyLocalReply) error {
		return runBrowserIdentityProbe(ctx, reply, config, home, authority)
	})
	if err == nil && configuredLocalBrowser() != runtime {
		return browserProbeError("browser-runtime-unready")
	}
	return err
}

func browserProbeCommand(ctx context.Context, cmd *exec.Cmd, production bool) error {
	if out, err := boundedOutputContext(ctx, cmd, probeWait); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return err
		}
		first, rest, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		if launch := browserLaunchProbeOutput.FindStringSubmatch(first); launch != nil {
			// The adapter's redacted stderr tail goes to the executor log only; readiness keeps the fixed cause.
			if tail, ok := strings.CutPrefix(rest, "launch_stderr:\n"); ok {
				log.Printf("browser launch probe failed (%s); Chromium stderr tail, redacted:\n%s", launch[1], redactBrowserStderr(tail))
			}
			return browserLaunchProbeError(launch[1])
		}
		if first == "probe_timeout" {
			return context.DeadlineExceeded
		}
		if production {
			// The trusted adapter emits one fixed reason. Never surface stdout or stderr.
			switch strings.TrimSpace(string(out)) {
			case "auth_rejected", "identity_mismatch", "unexpected_status":
				return browserProbeError(strings.TrimSpace(string(out)))
			}
		}
		return errors.New("browser-check-failed")
	}
	return nil
}

func (e *executor) browserAccess(ctx context.Context, projectID string) (contract.BrowserAccessReply, int) {
	access, status := requestBrowserAccess(ctx, e.url, e.token, contract.BrowserAccessRequest{ProjectId: projectID})
	if status != http.StatusOK {
		return access, status
	}
	if access.Production == nil && access.ClientId == "" && access.ClientSecret == "" {
		return access, http.StatusNoContent
	}
	if _, err := browserAccessOrigin(projectID, access); err != nil {
		return contract.BrowserAccessReply{}, 0
	}
	return access, http.StatusOK
}

func requestBrowserAccess(ctx context.Context, coordinator, token string, request contract.BrowserAccessRequest) (_ contract.BrowserAccessReply, status int) {
	var access contract.BrowserAccessReply
	base, err := url.Parse(coordinator)
	if err != nil || (base.Scheme != "https" && !(base.Scheme == "http" && (base.Hostname() == "127.0.0.1" || base.Hostname() == "::1" || base.Hostname() == "localhost"))) {
		return access, 0
	}
	ctx, span := obs.Start(ctx, "POST "+contract.RouteBrowserAccess.Path, obs.KindClient)
	span.Set("http.route", contract.RouteBrowserAccess.Path)
	defer func() {
		if status == 0 {
			span.Fail("network")
		} else {
			span.Outcome, span.ErrorClass = obs.HTTPOutcome(status, status == http.StatusForbidden)
			span.Set("http.response.status_code", strconv.Itoa(status))
		}
		span.End(nil)
	}()
	client := outboxClient
	if request.TargetId != nil && request.ExecutionId == nil {
		client = httpClient(20 * time.Second) // the coordinator signs in to the site before it answers
	}
	resp, err := postJSONCtx(ctx, client, coordinator+contract.RouteBrowserAccess.Path, token, request)
	if err != nil {
		return access, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return access, resp.StatusCode
	}
	if request.ProjectId == "" && siteManaged(request.Managed) {
		if err := json.NewDecoder(resp.Body).Decode(&access); err != nil {
			return contract.BrowserAccessReply{}, 0
		}
		if access.Production != nil || access.ClientId != "" || access.ClientSecret != "" {
			return contract.BrowserAccessReply{}, 0
		}
		return access, http.StatusOK
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, contract.BrowserAccessBytes+1))
	if err != nil || len(raw) > contract.BrowserAccessBytes || json.Unmarshal(raw, &access) != nil {
		return contract.BrowserAccessReply{}, 0
	}
	return access, http.StatusOK
}

func browserAccessOrigin(projectID string, access contract.BrowserAccessReply) (string, error) {
	if siteManaged(access.Managed) {
		if projectID != "" && access.ClientId == "" && access.ClientSecret == "" && contract.ValidSiteBrowserProduction(access.Production) {
			return access.Production.Origin, nil
		}
		return "", errors.New("browser-production-authority-unavailable")
	}
	if projectID == contract.ProductionBrowserProject {
		if access.Production == nil && access.ClientId != "" && access.ClientSecret != "" {
			return contract.ProductionBrowserOrigin, nil
		}
	} else if projectID != "" && access.ClientId == "" && access.ClientSecret == "" && contract.ValidBrowserProduction(access.Production) {
		return access.Production.Origin, nil
	}
	return "", errors.New("browser-production-authority-unavailable")
}

func newBrowserAuthority(payload any, access contract.BrowserAccessReply) (*browserAuthority, error) {
	origin, err := browserAccessOrigin(browserProject(payload), access)
	if err != nil {
		return nil, err
	}
	config, err := browserConfig(payload, origin)
	if err != nil {
		return nil, err
	}
	production := config["production"].(M)
	managed := siteManaged(access.Managed)
	fleet := origin == contract.ProductionBrowserOrigin
	fleetVerification := managed && fleet && contract.FleetProductionCaptureTarget(browserProject(payload), deref(access.TargetId), origin) &&
		deref(access.Production.ReadinessProbe.ExpectedIdentity) == contract.ProductionBrowserIdentity
	if managed {
		production["managed"] = true
	}
	if fleetVerification {
		production["fleetReadOnly"] = true
		if socket := zoomReplaySocket(); socket != "" {
			config["zoomReplaySocket"] = socket
		}
	}
	if access.Capture != nil && !*access.Capture {
		delete(production, "capture")
	}
	if siteManaged(access.Capture) {
		if !managed || deref(access.Generation) == "" || deref(access.TargetId) == "" || fleet && !fleetVerification {
			return nil, errors.New("browser-production-authority-unavailable")
		}
		production["capture"] = true
		if siteManaged(access.CaptureObservations) {
			config["captureObservations"] = true
		}
	}
	node, err := managedBrowserRuntime(config)
	if err != nil {
		return nil, err
	}
	return &browserAuthority{Config: config, Node: node, Access: access}, nil
}

func managedBrowserRuntime(config M) (string, error) {
	executable, err := trustedMCPExecutable(os.Getenv("FLEET_BROWSER_EXECUTABLE"))
	if err != nil {
		return "", errors.New("browser-runtime-unready")
	}
	module := os.Getenv("FLEET_PLAYWRIGHT_MODULE")
	if !filepath.IsAbs(module) {
		return "", errors.New("browser-runtime-unready")
	}
	config["executable"] = executable
	node, err := exec.LookPath("node")
	if err == nil {
		node, err = trustedMCPExecutable(node)
	}
	if err != nil {
		return "", errors.New("browser-runtime-unready")
	}
	return node, nil
}

// prepareBrowser checks the same runtime used by MCP. An independently granted preview
// can still start while the production probe is failing.
func (e *executor) prepareBrowser(payload any, home string) (M, *browserAuthority, error) {
	projectID := browserProject(payload)
	if projectID == "" {
		return nil, nil, errors.New(contract.BrowserNotGranted)
	}
	access, local, productionErr := localBrowserAccess(projectID)
	if !local {
		var status int
		access, status = e.browserAccess(e.baseCtx(), projectID)
		if status != http.StatusOK && status != http.StatusNoContent && status != http.StatusNotFound {
			productionErr = errors.New("browser-production-authority-unavailable")
		}
	}
	if productionErr == nil && (local || access.Production != nil || projectID == contract.ProductionBrowserProject) {
		if authority, err := newBrowserAuthority(payload, access); err != nil {
			productionErr = err
		} else if err := e.browserProbe(authority.Config, home, authority); err != nil {
			productionErr = errors.New("browser-production-probe-unready")
			if projectID == contract.ProductionBrowserProject {
				productionErr = errors.New("browser-production-identity-unready")
			}
		} else {
			return authority.Config, authority, nil
		}
	}
	config, err := browserConfig(payload, "")
	if err != nil {
		if productionErr != nil {
			return nil, nil, productionErr
		}
		return nil, nil, err
	}
	return config, nil, e.previewBrowserReady(config, home)
}

func (e *executor) previewBrowserReady(config M, home string) error {
	enabled, err := e.browserAdmissionEnabled(e.baseCtx())
	if err != nil {
		return browserProbeError("browser-readiness-admission-unavailable")
	}
	if !enabled {
		// The scoped probe checks the current mode again before allocating.
		return e.browserProbe(config, home, nil)
	}
	runtime := configuredLocalBrowser()
	if config["module"] != runtime.module || config["executable"] != runtime.executable || runtime.node == "" {
		return browserProbeError("browser-runtime-unready")
	}
	if e.browserHealth.proves(runtime) {
		return nil
	}
	// Refresh the shared runtime proof if needed. This happens during command
	// preparation, so do not park the command loop on an admission wait.
	if _, reason := e.sampleLocalBrowser(runtime, true); reason != "" {
		return browserProbeError(reason)
	}
	return nil
}

const browserReadinessInterval = 10 * time.Minute

type browserFileStamp struct {
	identity ident
	size     int64
	modified time.Time
}

func browserRuntimeStamp(path string) browserFileStamp {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return browserFileStamp{}
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return browserFileStamp{}
	}
	return browserFileStamp{ident{uint64(stat.Dev), uint64(stat.Ino)}, info.Size(), info.ModTime()}
}

type localBrowserRuntime struct {
	module     string
	executable string
	binding    string
	bindingOK  bool
	node       string
	path       string
	files      [3]browserFileStamp
}

type localBrowserHealth struct {
	sync.Mutex
	runtime localBrowserRuntime
	last    time.Time
	err     error
	attempt *localBrowserAttempt
	stopped bool
}

type localBrowserAttempt struct {
	done   chan struct{}
	cancel context.CancelFunc
}

// cancelSample invalidates the cached evidence and asks the running attempt to retire.
// The slot stays occupied until its process group is reaped.
func (h *localBrowserHealth) cancelSample() {
	h.runtime, h.last, h.err = localBrowserRuntime{}, time.Time{}, nil
	if h.attempt != nil {
		h.attempt.cancel()
	}
}

func (e *executor) stopLocalBrowserProbe() {
	h := &e.browserLaunch
	h.Lock()
	h.stopped = true
	h.cancelSample()
	attempt := h.attempt
	h.Unlock()
	if attempt != nil {
		<-attempt.done
	}
}

// localBrowserProofFresh is safe on the poll path: it reads only sampled state.
func (e *executor) localBrowserProofFresh() bool {
	h := &e.browserLaunch
	h.Lock()
	defer h.Unlock()
	return e.baseCtx().Err() == nil && h.runtime.bindingOK && h.ready()
}

func (h *localBrowserHealth) ready() bool {
	return !h.last.IsZero() && time.Since(h.last) < browserReadinessInterval+probeWait && h.err == nil
}

func (e *executor) browserCapabilityReady() bool {
	runtime := configuredLocalBrowser()
	e.browserHealth.Lock()
	if e.browserHealth.current != runtime && e.browserHealth.cancel != nil {
		e.browserHealth.cancel()
	}
	e.browserHealth.current = runtime
	e.browserHealth.Unlock()
	ready, _ := e.productionBrowserStatus()
	productionReady := ready != nil && *ready && e.browserHealth.proves(runtime)
	_, reason := e.sampleLocalBrowser(runtime, runtime.bindingOK && !productionReady)
	return e.baseCtx().Err() == nil && (productionReady && runtime.node != "" || runtime.bindingOK && reason == "")
}

func configuredLocalBrowser() localBrowserRuntime {
	module, executable := os.Getenv("FLEET_PLAYWRIGHT_MODULE"), os.Getenv("FLEET_BROWSER_EXECUTABLE")
	node, err := exec.LookPath("node")
	if err != nil {
		return localBrowserRuntime{}
	}
	files := [3]browserFileStamp{browserRuntimeStamp(module), browserRuntimeStamp(executable), browserRuntimeStamp(node)}
	for _, stamp := range files {
		if stamp == (browserFileStamp{}) {
			return localBrowserRuntime{}
		}
	}
	binding := os.Getenv("FLEET_BROWSER_BINDINGS")
	return localBrowserRuntime{module: module, executable: executable, binding: binding, bindingOK: private(binding) == nil,
		node: node, path: os.Getenv("PATH"), files: files}
}

// sampleLocalBrowser shares one physical probe. awaiting distinguishes pending work
// from a completed readiness reason. A runtime sample conveys no site authority.
func (e *executor) sampleLocalBrowser(runtime localBrowserRuntime, start bool) (awaiting bool, reason string) {
	return sampleBrowserProof(e.baseCtx(), &e.browserLaunch, runtime, start, time.Time{}, e.probeLocalBrowser)
}

// An explicit command accepts only an attempt completed since its acceptance.
// It shares a pending attempt and does not change the passive refresh cadence.
func sampleBrowserProof(hostCtx context.Context, h *localBrowserHealth, runtime localBrowserRuntime, start bool, freshAfter time.Time, probe func(context.Context, localBrowserRuntime) error) (awaiting bool, reason string) {
	h.Lock()
	defer h.Unlock()
	if h.stopped || hostCtx.Err() != nil || runtime.node == "" {
		h.cancelSample()
		return false, "browser-runtime-unready"
	}
	if h.runtime != runtime {
		h.cancelSample()
		h.runtime = runtime
	}
	stale := h.last.Before(freshAfter)
	if start && h.attempt == nil && (stale || time.Since(h.last) >= browserReadinessInterval) {
		ctx, cancel := context.WithCancel(hostCtx)
		attempt := &localBrowserAttempt{done: make(chan struct{}), cancel: cancel}
		h.attempt = attempt
		errtrack.Go("browser.local.check", func() {
			defer cancel()
			err := probe(ctx, runtime)
			if ctx.Err() == nil && configuredLocalBrowser() != runtime {
				cancel() // The result belongs to an incarnation that is no longer installed.
			}
			h.finish(ctx, attempt, err)
		})
	}
	if !stale && !h.last.IsZero() && time.Since(h.last) < browserReadinessInterval+probeWait {
		if h.err != nil {
			return false, h.err.Error() // probeLocalBrowser emits fixed, sanitized reasons.
		}
		return false, ""
	}
	return true, "browser-runtime-unready"
}

func (e *executor) probeLocalBrowser(ctx context.Context, runtime localBrowserRuntime) error {
	return scopedLocalBrowserProbe(ctx, runtime, e.heavyLocalBinding(), "", newHeavyInvocation(), false)
}

func (h *localBrowserHealth) finish(ctx context.Context, attempt *localBrowserAttempt, err error) {
	h.Lock()
	defer h.Unlock()
	if ctx.Err() == nil {
		h.last, h.err = time.Now(), err
	}
	h.attempt = nil
	close(attempt.done)
}

func probeLocalBrowser(ctx context.Context, runtime localBrowserRuntime, asRun bool) error {
	home, err := os.MkdirTemp("", "fleet-browser-runtime-check-")
	if err != nil {
		return errors.New("browser-check-failed")
	}
	defer os.RemoveAll(home)
	cfg := M{"module": runtime.module, "executable": runtime.executable, "previewOrigins": []any{}, "timeoutMs": probeWait.Milliseconds()}
	if asRun {
		return probeBrowserAsRun(ctx, cfg, runtime.path, home)
	}
	cmd := browserNodeCommand(runtime.node, cfg, home, true)
	// Runtime capability must never be evidence for a project grant or a managed generation.
	cmd.Env = []string{"PATH=" + runtime.path, "HOME=" + home, "TMPDIR=" + os.TempDir()}
	if err := browserProbeCommand(ctx, cmd, false); err != nil {
		return err
	}
	if err := probeOwnedBrowserLaunch(ctx, runtime.executable, home); err != nil {
		return err
	}
	return probeBrowserAsRun(ctx, cfg, runtime.path, home)
}

// probeBrowserAsRun opens the browser the way a Claude run on macOS or Linux does: project-browser as
// wrapMCPServers writes it, started through the run's shell prefix, under an MCP owner (this process), and asked over
// MCP for one call that needs a started browser. A guard or a prefix that breaks a run's browser turns this check red.
// The other checks start Chromium directly and stay green then.
func probeBrowserAsRun(ctx context.Context, config M, path, home string) error {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil
	}
	pid := os.Getpid()
	id, err := identity(pid)
	if err != nil {
		return browserCheckStep("read MCP owner process identity", err)
	}
	owner, err := newLocalMCPOwner(&workerMCPStore{root: pid, rootID: id, groupsFile: filepath.Join(home, "mcp_groups.jsonl"), groups: map[int]string{}}, "browser-probe")
	if err != nil {
		return browserCheckStep("start MCP owner", err)
	}
	defer func() {
		_ = owner.close()
		removeMCPOwnerDir(owner.dir)
	}()
	owner.readyOnce.Do(func() { close(owner.ready) })
	cfg := maps.Clone(config)
	cfg["ownedExecutor"], cfg["timeoutMs"] = exe(), (probeWait / 2).Milliseconds() // the adapter answers before the probe ends
	receipts := filepath.Join(home, "mcp-diagnostics")
	servers, err := wrapMCPServers(M{"project-browser": projectBrowserServer(cfg, false)}, owner.socket, home, receipts)
	if err != nil {
		return browserCheckStep("prepare project-browser MCP launch", err)
	}
	// One prefix per probe: the local and the production check can overlap, and each prefix names its own launch.
	guard := filepath.Join(envOr("FLEET_DATA_DIR", defaultDataDir()), "shell-guard", filepath.Base(home))
	defer func() {
		_ = freshHostDir(guard) // opens the read-only folders a killed wrapper left
		_ = os.Remove(guard)
	}()
	wrapper := filepath.Join(guard, "private-shell.sh")
	env := []string{"PATH=" + path, "HOME=" + home, "TMPDIR=" + os.TempDir()}
	bound := &exec.Cmd{Env: append([]string{"CLAUDE_CODE_SHELL_PREFIX=" + wrapper}, env...)}
	if err := claudePrivateLaunches(bound, servers); err != nil {
		return browserCheckStep("bind the run's shell prefix", err)
	}
	command, _ := jAt(servers, "project-browser", "command").(string)
	cmd := obs.Command(wrapper, claudeLine(append([]string{command}, jStrings(jAt(servers, "project-browser", "args"))...)...))
	cmd.Env, cmd.Dir = env, home
	return browserCallProbe(ctx, cmd.Cmd, receipts)
}

// Only typed OS errors and fixed step names may leave the probe. Errors can contain local paths.
func browserCheckStep(step string, err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Errorf("%s: %s", step, errno)
	}
	return errors.New(step + " failed")
}

// The sidecar writes a private terminal receipt when it returns. A missing terminal receipt leaves the phase unknown.
func browserMCPFailurePhase(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !entries[0].Type().IsRegular() {
		return ""
	}
	f, err := openInside(dir, []string{entries[0].Name()})
	if err != nil {
		return ""
	}
	defer f.Close()
	d := json.NewDecoder(f)
	for {
		var record struct {
			Phase         string         `json:"phase"`
			ReturnedError bool           `json:"returnedError"`
			Status        guardianStatus `json:"status"`
		}
		if d.Decode(&record) != nil {
			return ""
		}
		if record.ReturnedError {
			switch record.Phase {
			case "socket", "dependency", "child-home", "spawn", "transport", "forward":
				detail := "; MCP sidecar failed in " + record.Phase
				status := safeStatus(record.Status)
				if code, ok := status["exitCode"].(float64); ok && status["outcome"] == "exited" {
					return fmt.Sprintf("%s (server exit %d)", detail, int(code))
				}
				if signal, ok := status["signal"].(float64); ok && status["outcome"] == "signaled" {
					return fmt.Sprintf("%s (server signal %d)", detail, int(signal))
				}
				return detail
			}
			return ""
		}
	}
}

// browserCallProbe starts an MCP server command and asks for one call that starts the browser.
func browserCallProbe(ctx context.Context, cmd *exec.Cmd, receipts string) error {
	in, input, err := os.Pipe()
	if err != nil {
		return browserCheckStep("open MCP request pipe", err)
	}
	defer in.Close()
	defer input.Close()
	output, out, err := os.Pipe()
	if err != nil {
		return browserCheckStep("open MCP response pipe", err)
	}
	defer output.Close()
	defer out.Close()
	cmd.Stdin, cmd.Stdout = in, out
	process, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: probeWait, KillLeftovers: true})
	if err != nil {
		return browserCheckStep("start MCP shell command", err)
	}
	defer func() {
		input.Close() // the server ends at the end of its input
		select {
		case <-process.Done():
		case <-ctx.Done():
			process.End(ctx.Err())
		}
		_ = process.Wait()
	}()
	in.Close()
	out.Close()
	stop := context.AfterFunc(ctx, func() { process.End(ctx.Err()) })
	defer stop()
	interrupted := func(step string) error {
		input.Close()
		_ = process.Wait()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if process.TimedOut() {
			return context.DeadlineExceeded
		}
		phase := browserMCPFailurePhase(receipts)
		if cmd.ProcessState == nil {
			return errors.New(step + ": MCP shell command status unavailable" + phase)
		}
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return fmt.Errorf("%s: MCP shell command ended on signal %d%s", step, status.Signal(), phase)
		}
		return fmt.Errorf("%s: MCP shell command exited with status %d%s", step, cmd.ProcessState.ExitCode(), phase)
	}
	for _, request := range []M{
		{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": M{"protocolVersion": "2025-06-18", "capabilities": M{}, "clientInfo": M{"name": "fleet-readiness", "version": "1"}}},
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": M{"name": "emulate", "arguments": M{"viewport": "desktop", "colorScheme": "light"}}},
	} {
		if _, err := io.WriteString(input, enc(request)+"\n"); err != nil {
			return interrupted("MCP request could not be written")
		}
	}
	waitingFor := "MCP initialize reply"
	for replies := json.NewDecoder(output); ; {
		var reply struct {
			ID     int `json:"id"`
			Result *struct {
				IsError bool `json:"isError"`
			} `json:"result"`
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := replies.Decode(&reply); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if process.TimedOut() {
				return context.DeadlineExceeded
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return interrupted(waitingFor + " was incomplete")
			}
			return errors.New(waitingFor + " was invalid")
		}
		switch {
		case reply.ID == 1 && reply.Error != nil:
			return fmt.Errorf("MCP initialize failed (JSON-RPC error %d)", reply.Error.Code)
		case reply.ID == 1:
			waitingFor = "MCP emulate reply"
		case reply.ID != 2:
		case reply.Error != nil:
			_, cause, _ := strings.Cut(reply.Error.Message, "Cause: ")
			if launch := browserLaunchProbeOutput.FindStringSubmatch("launch_failed: " + strings.TrimSuffix(cause, ".")); launch != nil {
				return browserLaunchProbeError(launch[1])
			}
			_, reason, _ := strings.Cut(reply.Error.Message, "[")
			reason, _, _ = strings.Cut(reason, "]")
			switch reason {
			case "emulation-failed", "operation-timeout", "launch-failed", "browser-disconnected", "browser-protocol-failed", "target-closed", "page-crashed":
				return errors.New("MCP emulate failed: " + reason)
			}
			return fmt.Errorf("MCP emulate failed (JSON-RPC error %d)", reply.Error.Code)
		case reply.Result == nil || reply.Result.IsError:
			return errors.New("MCP emulate returned no successful result")
		default:
			return nil
		}
	}
}

// chromiumOwnedFlags must stay the prefix of the adapter's launch arguments.
var chromiumOwnedFlags = []string{"--headless", "--password-store=basic", "--use-mock-keychain", "--no-first-run", "--no-default-browser-check"}

// probeOwnedBrowserLaunch starts the pinned Chromium from this process, as the owned path does: supervised, in its own
// process group, with the MCP child environment and the sandbox on. A launchd job context that breaks Chromium fails here.
func probeOwnedBrowserLaunch(ctx context.Context, executable, home string) error {
	profile, err := os.MkdirTemp(home, "owned-")
	if err != nil {
		return errors.New("browser-check-failed")
	}
	defer os.RemoveAll(profile)
	var stderr tailBuffer
	cmd := obs.Command(executable, append(append([]string{}, chromiumOwnedFlags...), "--user-data-dir="+profile, "--dump-dom", "about:blank")...)
	cmd.Args[0] = "fleet-browser-chromium"
	cmd.Env, cmd.Dir = setHome(mcpChildEnv(os.Getenv("PATH")), home), home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = io.Discard, &stderr
	err = boundedRunContext(ctx, cmd.Cmd, probeWait)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cause := "unknown"
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			cause = "signal " + ws.Signal().String()
		} else if code := exit.ExitCode(); code >= 0 && code <= 255 {
			cause = "exit " + strconv.Itoa(code)
		}
	}
	// The readiness reason stays fixed; the redacted stderr tail goes to the executor log for the owner.
	log.Printf("owned browser probe failed (%s); Chromium stderr tail, redacted:\n%s", cause, redactBrowserStderr(stderr.String(), home, executable, filepath.Dir(executable)))
	return errors.New("browser-owned-launch-failed: " + cause)
}

// redactBrowserStderr removes home directories, the temporary directory and the given paths, then keeps the last 2 KiB.
func redactBrowserStderr(text string, paths ...string) string {
	paths = append(paths, os.TempDir())
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, home)
	}
	sort.Slice(paths, func(i, j int) bool { return len(paths[i]) > len(paths[j]) })
	for _, p := range paths {
		if len(p) > 1 {
			text = strings.ReplaceAll(text, p, "[redacted]")
		}
	}
	if len(text) > 2048 {
		text = text[len(text)-2048:]
	}
	return strings.TrimSpace(text)
}

func setHome(env []string, home string) []string {
	out := []string{}
	for _, e := range env {
		if !strings.HasPrefix(e, "HOME=") {
			out = append(out, e)
		}
	}
	return append(out, "HOME="+home)
}

// tailBuffer keeps the last 64 KiB written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 64<<10 {
		t.buf = t.buf[len(t.buf)-64<<10:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

const productionBrowserTimeout = "Production browser readiness check timed out"

type productionBrowserHealth struct {
	sync.Mutex
	last    time.Time
	cancel  context.CancelFunc
	detail  string
	ready   *bool
	runtime localBrowserRuntime
	current localBrowserRuntime
}

func (h *productionBrowserHealth) proves(runtime localBrowserRuntime) bool {
	h.Lock()
	defer h.Unlock()
	return h.ready != nil && *h.ready && h.runtime == runtime && time.Since(h.last) < browserReadinessInterval+probeWait
}

// productionBrowserStatus samples readiness in the background, independently of launches.
func (e *executor) productionBrowserStatus() (*bool, []contract.EdgeProblem) {
	h := &e.browserHealth
	h.Lock()
	defer h.Unlock()
	interval := browserReadinessInterval
	if h.detail == productionBrowserTimeout || h.ready == nil {
		interval = time.Minute
	}
	staleRuntime := h.runtime != h.current
	if h.cancel == nil && h.current.node != "" && (staleRuntime || time.Since(h.last) >= interval) {
		ctx, cancel := context.WithCancel(e.baseCtx())
		h.cancel = cancel
		runtime := h.current
		errtrack.Go("browser.production.check", func() {
			defer cancel()
			ready, detail, checkedAt := e.probeProductionBrowser(ctx, runtime)
			h.Lock()
			defer h.Unlock()
			if ctx.Err() == nil && h.current == runtime {
				h.ready, h.detail, h.last, h.runtime = ready, detail, checkedAt, runtime
			}
			h.cancel = nil
		})
	}
	// A queued refresh does not extend the lifetime of the previous result.
	if staleRuntime || h.current.node == "" || time.Since(h.last) > browserReadinessInterval+outboxClient.Timeout+probeWait {
		return nil, nil
	}
	if h.detail == "" {
		return h.ready, nil
	}
	return h.ready, []contract.EdgeProblem{{Kind: contract.ProblemKindBrowserProductionUnready, Detail: h.detail}}
}

const (
	productionAccessAbsent = browserProbeError("production-browser-access-absent")
	productionUnobserved   = browserProbeError("production-browser-unobserved")
)

func (e *executor) productionProbeAccess(ctx context.Context) (contract.BrowserAccessReply, error) {
	access, status := e.browserAccess(ctx, contract.ProductionBrowserProject)
	switch status {
	case http.StatusOK:
		return access, nil
	case http.StatusNoContent:
		return access, productionAccessAbsent
	case http.StatusServiceUnavailable:
		return access, browserProbeError("Coordinator production browser credential is missing or invalid")
	default:
		return access, productionUnobserved
	}
}

func (e *executor) runProductionBrowserProbe(ctx context.Context, runtime localBrowserRuntime, run func(context.Context, heavyLocalReply, *browserAuthority) error) error {
	var owner mcpOwner
	admitted := false
	err := owner.withHeavyLocalGrant(ctx, e.heavyLocalBinding(), "chrome", newHeavyInvocation(), func(reply heavyLocalReply) error {
		admitted = true
		probe, cancel := context.WithTimeout(ctx, probeWait)
		defer cancel()
		access, err := e.productionProbeAccess(probe)
		if err != nil {
			return err
		}
		if configuredLocalBrowser() != runtime {
			return productionUnobserved
		}
		authority, err := newBrowserAuthority(M{"projectId": contract.ProductionBrowserProject}, access)
		if err != nil {
			return browserProbeError("Production browser runtime or project configuration is unavailable")
		}
		return run(probe, reply, authority)
	})
	if !admitted || ctx.Err() != nil || configuredLocalBrowser() != runtime {
		return productionUnobserved
	}
	return err
}

func (e *executor) probeProductionBrowser(ctx context.Context, runtime localBrowserRuntime) (*bool, string, time.Time) {
	result := func(err error, runStyle bool) (*bool, string, time.Time) {
		now := time.Now()
		var launch browserLaunchProbeError
		switch {
		case errors.Is(err, productionUnobserved):
			return nil, "", now
		case errors.Is(err, productionAccessAbsent):
			return new(false), "", now
		case errors.Is(err, context.DeadlineExceeded):
			return new(false), productionBrowserTimeout, now
		case errors.As(err, &launch):
			return new(false), "Production browser launch failed: " + string(launch), now
		case errors.Is(err, browserProbeError("identity_mismatch")):
			return new(false), "Production browser reported an unexpected site-agents identity", now
		case errors.Is(err, browserProbeError("auth_rejected")):
			return new(false), "Production browser access was refused", now
		case errors.Is(err, browserProbeError("unexpected_status")):
			return new(false), "Production browser identity endpoint returned an unexpected status", now
		}
		var detail browserProbeError
		if errors.As(err, &detail) {
			return new(false), string(detail), now
		}
		if runStyle {
			detail := "Production browser does not start the way a run starts it: " + err.Error()
			log.Print(detail)
			return new(false), detail, now
		}
		return new(false), "Production browser readiness could not be verified", now
	}
	// Avoid queueing a Chrome probe on hosts without access. Fetch the current
	// credential again inside each grant because admission can outlast this read.
	if _, err := e.productionProbeAccess(ctx); err != nil {
		return result(err, false)
	}
	var checkedAt time.Time
	err := e.runProductionBrowserProbe(ctx, runtime, func(probe context.Context, reply heavyLocalReply, _ *browserAuthority) error {
		// Both checks must be fresh. A later admission cannot renew the first check.
		checkedAt = time.Now()
		return runLocalBrowserProbe(probe, probe, runtime, reply, true, probeWait)
	})
	if err != nil {
		return result(err, true)
	}
	err = e.runProductionBrowserProbe(ctx, runtime, func(probe context.Context, reply heavyLocalReply, authority *browserAuthority) error {
		home, err := os.MkdirTemp("", "fleet-browser-check-")
		if err != nil {
			return browserProbeError("Production browser probe could not prepare an isolated home")
		}
		defer os.RemoveAll(home)
		return runBrowserIdentityProbe(probe, reply, authority.Config, home, authority)
	})
	if err != nil {
		return result(err, false)
	}
	return new(true), "", checkedAt
}
