package main

// Selected trusted dependency launch: the same executor image, owner, guardian and journal; no shell or target argv.
import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/errtrack"
)

type mcpTarget struct{ path, hash string }
type mcpGeneration struct {
	preparer   int
	preparerID string
	guardian   int
	guardianID string
	targets    map[string]mcpTarget
	leases     map[*net.UnixConn]bool
}

func mcpFileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
func (o *mcpOwner) allowedPeer(pid int, executable string) (string, error) {
	return o.allowedPeerWith(pid, executable, false)
}
func (o *mcpOwner) allowedPeerWith(pid int, executable string, ownerChild bool) (string, error) {
	root, rootID, fenced := o.local.rootState()
	if fenced || root == 0 {
		return "", errors.New("MCP execution is fenced")
	}
	id, err := identity(root)
	if err != nil || id != rootID || !(descendant(pid, root) || ownerChild && descendant(pid, os.Getpid())) {
		return "", errors.New("MCP peer belongs to another execution")
	}
	path, err := processExecutable(pid)
	expected, resolveErr := filepath.EvalSymlinks(executable)
	if err != nil || resolveErr != nil || path != expected {
		return "", errors.New("MCP peer executable differs")
	}
	return identity(pid)
}

// generationRequest answers an owner request (an ownerRequest or its JSON) that prepares, looks up or registers in a
// dependency generation.
func (o *mcpOwner) generationRequest(c *net.UnixConn, pid int, raw any) (M, bool, func(), error) {
	request := ownerRequestOf(raw)
	action := request.Action
	executable := exe()
	if (action == "browser-call" || action == "browser-capture") && o.browser != nil {
		executable = o.browser.Node
	}
	ownerTarget, hasOwnerTarget := o.ownerBrowserTarget(request.Dependency)
	ownerChild := o.browserOutsideGuard && hasOwnerTarget &&
		action == "" &&
		request.Command == ownerTarget.path && request.TargetSha256 == ownerTarget.hash &&
		descendant(pid, os.Getpid())
	peerID, err := o.allowedPeerWith(pid, executable, ownerChild)
	if err != nil {
		return nil, false, nil, err
	}
	if action == "prepare" {
		targets := map[string]mcpTarget{}
		for _, name := range request.OwnedDependencies {
			path := request.Dependencies[name]
			if name == "" || path == "" {
				return nil, false, nil, errors.New("owned dependency missing")
			}
			path, err = trustedMCPExecutable(path)
			if err != nil {
				return nil, false, nil, err
			}
			hash, e := mcpFileHash(path)
			if e != nil {
				return nil, false, nil, e
			}
			targets[name] = mcpTarget{path, hash}
		}
		if len(targets) == 0 {
			return nil, false, nil, errors.New("no selected owned dependencies")
		}
		if current, e := o.allowedPeer(pid, executable); e != nil || current != peerID {
			return nil, false, nil, errors.New("MCP preparer changed")
		}
		generation := newID()
		o.generations[generation] = &mcpGeneration{preparer: pid, preparerID: peerID, targets: targets, leases: map[*net.UnixConn]bool{}}
		answer := M{"generation": generation}
		if _, browser := targets["fleet-browser-chromium"]; browser && o.browserTools != nil {
			answer["browserTools"] = o.browserTools
		}
		return answer, false, nil, nil
	}
	gen := o.generations[request.Generation]
	if gen == nil {
		return nil, false, nil, errors.New("MCP generation is stale or unknown")
	}
	if action == "browser-authority" || action == "browser-generation" || action == "browser-scene" || action == "browser-call" || action == "browser-capture" {
		id, err := identity(gen.guardian)
		target := gen.targets["fleet-browser-chromium"]
		if o.browser == nil || err != nil || id != gen.guardianID || !descendant(pid, gen.guardian) ||
			target.path != o.browser.Config["executable"] {
			return nil, false, nil, errors.New("production browser authority is ungranted")
		}
		if action == "browser-scene" {
			if o.browser.Scene == nil || gen.targets[sceneChromium] != target {
				return nil, false, nil, errScene
			}
			reply, err := o.browser.Scene.read(request.Scene, request.HTMLSHA)
			return reply, false, nil, err
		}
		if action == "browser-call" {
			if o.browser.Fence == nil || !o.browser.Fence.current() {
				return nil, false, nil, errors.New("production browser authority changed")
			}
			if o.onBrowserCall == nil || !o.onBrowserCall(request.Path) {
				return M{"recorded": false}, false, nil, nil
			}
			return M{"recorded": true}, false, nil, nil
		}
		if action == "browser-capture" {
			if o.browser.Fence == nil || request.Capture == nil {
				return M{"recorded": false}, false, nil, nil
			}
			recorded, receipt := o.browser.Fence.recordCapture(*request.Capture)
			return M{"recorded": recorded, "receipt": receipt}, false, nil, nil
		}
		if action == "browser-generation" {
			if o.browser.Fence == nil || !o.browser.Fence.current() {
				return nil, false, nil, errors.New("production browser authority changed")
			}
			return M{}, false, nil, nil
		}
		if o.browser.Fence != nil && !o.browser.Fence.current() {
			return nil, false, nil, errors.New("production browser authority changed")
		}
		authority := *o.browser
		authority.Fence = nil
		authority.Scene = nil
		return M{"authority": authority, "fenced": o.browser.Fence != nil}, false, nil, nil
	}
	dependency := request.Dependency
	if action == "lookup" || dependency != "" {
		id, e := identity(gen.guardian)
		if e != nil || id != gen.guardianID || !(descendant(pid, gen.guardian) || ownerChild) {
			return nil, false, nil, errors.New("MCP dependency generation lost its parent")
		}
		target, ok := gen.targets[dependency]
		if !ok {
			return nil, false, nil, errors.New("dependency was not selected by the binding")
		}
		hash, e := mcpFileHash(target.path)
		if e != nil || hash != target.hash {
			return nil, false, nil, errors.New("MCP dependency target changed")
		}
		if action == "lookup" {
			o.generations[request.Generation].leases[c] = true
			reply := M{"command": target.path, "targetSha256": target.hash}
			if o.browserOutsideGuard && hasOwnerTarget &&
				target.path == ownerTarget.path && target.hash == ownerTarget.hash {
				reply["runInOwner"] = true
			}
			return reply, true, func() { delete(gen.leases, c) }, nil
		}
		if request.Command != target.path || request.TargetSha256 != target.hash {
			return nil, false, nil, errors.New("MCP fixed dependency identity differs")
		}
		if ownerChild && (target.path != ownerTarget.path || target.hash != ownerTarget.hash) {
			return nil, false, nil, errors.New("MCP fixed dependency identity differs")
		}
	} else {
		id, e := identity(gen.preparer)
		if e != nil || id != gen.preparerID || !descendant(pid, gen.preparer) {
			return nil, false, nil, errors.New("MCP generation preparer changed")
		}
		if gen.guardian != 0 {
			return nil, false, nil, errors.New("MCP generation already has a guardian")
		}
	}
	if err = o.registerPeer(pid, request.Identity, ownerChild); err != nil {
		return nil, false, nil, err
	}
	if dependency != "" {
		if ownerChild {
			gen.leases[c] = true
			return M{}, true, func() { delete(gen.leases, c) }, nil
		}
		return M{}, true, func() {}, nil
	}
	gen.guardian, gen.guardianID = pid, request.Identity
	generation := request.Generation
	return M{}, true, func() {
		delete(o.generations, generation)
		for lease := range gen.leases {
			lease.Close()
		}
	}, nil
}

// The launch that runs outside Claude's shell guard (browserLaunch) names the owner process it may answer to and the
// folder its wrapper keeps its private folders in.
const mcpOwnerPIDKey, mcpHostDirKey = "FLEET_MCP_OWNER_PID", "FLEET_MCP_HOST_DIR"

// dialMCPOwner connects to the owner socket. With mcpOwnerPIDKey set, only that process may be listening: the socket's
// folder is one a run's shells can write.
func dialMCPOwner(socket string) (*net.UnixConn, error) {
	if err := privateSocket(socket); err != nil {
		return nil, err
	}
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if want := os.Getenv(mcpOwnerPIDKey); want != "" {
		if pid, _, err := mcpPeer(c); err != nil || strconv.Itoa(pid) != want {
			c.Close()
			return nil, errors.New("MCP owner socket is not served by this run's owner")
		}
	}
	return c, nil
}

// mcpOwnerCall sends one request to the owner and answers its answer, as decoded: the caller passes its members on.
func mcpOwnerCall(socket string, request M) (M, *net.UnixConn, error) {
	c, err := dialMCPOwner(socket)
	if err != nil {
		return nil, nil, err
	}
	c.SetDeadline(time.Now().Add(probeWait))
	if err = json.NewEncoder(c).Encode(request); err != nil {
		c.Close()
		return nil, nil, err
	}
	var raw json.RawMessage
	var answer M
	if err = json.NewDecoder(c).Decode(&raw); err != nil || json.Unmarshal(raw, &answer) != nil {
		c.Close()
		return nil, nil, errors.New("MCP ownership acknowledgement unknown; no replay")
	}
	if a := typed[ownerAnswer](answer); !a.Registered {
		c.Close()
		return nil, nil, errors.New("MCP ownership refused: " + a.Error)
	}
	c.SetDeadline(time.Time{})
	return answer, c, nil
}
func mcpDependencyInvocation() bool {
	if os.Getenv("FLEET_MCP_GENERATION") == "" {
		return false
	}
	self, err := filepath.EvalSymlinks(exe())
	return err == nil && filepath.Base(os.Args[0]) != filepath.Base(self)
}
func mcpOwnedCommand() error {
	socket, generation := os.Getenv("FLEET_MCP_OWNER"), os.Getenv("FLEET_MCP_GENERATION")
	name := filepath.Base(os.Args[0])
	answer, lease, err := mcpOwnerCall(socket, M{"action": "lookup", "generation": generation, "dependency": name})
	if err != nil {
		return err
	}
	if (name == "fleet-browser-chromium" || name == zoomChromium) && answer["runInOwner"] == true {
		lease.Close()
		return runBrowserInOwner(socket, generation, name, os.Args[1:])
	}
	defer lease.Close()
	args := []any{}
	for _, arg := range os.Args[1:] {
		args = append(args, arg)
	}
	spec := M{"command": answer["command"], "targetSha256": answer["targetSha256"], "args": args, "generation": generation, "dependency": name, "childPath": os.Getenv("PATH"), "ownerSocket": socket}
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	if name == sceneChromium {
		in, err := scenePipe(3)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := scenePipe(4)
		if err != nil {
			return err
		}
		defer out.Close()
		return mcpStdio(socket, spec, in, out, root, "owned-command", lease)
	}
	return mcpStdio(socket, spec, os.Stdin, os.Stdout, root, "owned-command", lease)
}

func runBrowserInOwner(socket, generation, dependency string, args []string) error {
	c, err := dialMCPOwner(socket)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetWriteDeadline(time.Now().Add(probeWait))
	err = json.NewEncoder(c).Encode(M{
		"action":     "run-browser",
		"generation": generation,
		"dependency": dependency,
		"args":       args,
		"childHome":  os.Getenv("HOME"),
	})
	if err != nil {
		return err
	}
	c.SetDeadline(time.Time{})
	var raw json.RawMessage
	var answer M
	if err := json.NewDecoder(c).Decode(&raw); err != nil || json.Unmarshal(raw, &answer) != nil {
		return errors.New("owned browser result unknown; no replay")
	}
	if a := typed[ownerAnswer](answer); !a.Registered {
		return errors.New("MCP ownership refused: " + a.Error)
	}
	res := typed[struct {
		Outcome  string   `json:"outcome"`
		ExitCode *float64 `json:"exitCode"`
		Signal   *float64 `json:"signal"`
	}](answer)
	if res.Outcome == "exited" && res.ExitCode != nil {
		code := int(*res.ExitCode)
		if code == 0 {
			return nil
		}
		if code > 0 && code <= 255 {
			os.Exit(code)
		}
	}
	return errors.New("owned browser did not exit cleanly")
}

func validPrivateOwnedDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("directory must be a clean absolute path")
	}
	st, err := os.Lstat(path)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 || st.Mode().Perm() != 0o700 || owner(st) != os.Geteuid() {
		return errors.New("directory must be a private execution-owned directory")
	}
	return nil
}

// validOwnedBrowserArgs checks that args match project_browser.cjs's Chromium launch flags and returns its profile dir.
func validOwnedBrowserArgs(dependency string, args []string) (string, error) {
	if len(args) < len(chromiumOwnedFlags) || !slices.Equal(args[:len(chromiumOwnedFlags)], chromiumOwnedFlags) {
		return "", errors.New("owned browser launch flags invalid")
	}
	profileDir := ""
	hasResolver, hasNoProxy, hasNoWebRTCUDP := false, false, false
	for _, arg := range args[len(chromiumOwnedFlags):] {
		switch {
		case arg == "--remote-debugging-port=0", arg == "--remote-debugging-address=127.0.0.1",
			arg == "--disable-partial-raster", arg == "about:blank":
		case dependency == zoomChromium && arg == zoomLoopbackHostResolverFlag:
			hasResolver = true
		case dependency == zoomChromium && arg == "--no-proxy-server":
			hasNoProxy = true
		case dependency == zoomChromium && arg == zoomDisableWebRTCUDPFlag:
			hasNoWebRTCUDP = true
		case strings.HasPrefix(arg, "--user-data-dir="):
			if profileDir != "" {
				return "", errors.New("duplicate browser profile directory")
			}
			dir := strings.TrimPrefix(arg, "--user-data-dir=")
			if err := validPrivateOwnedDir(dir); err != nil {
				return "", err
			}
			profileDir = dir
		default:
			return "", errors.New("unsupported owned browser flag")
		}
	}
	if profileDir == "" {
		return "", errors.New("owned browser profile directory missing")
	}
	if dependency == zoomChromium && (!hasResolver || !hasNoProxy || !hasNoWebRTCUDP) {
		return "", errors.New("zoom browser loopback isolation flags missing")
	}
	return profileDir, nil
}

// browserOwnerEnv keeps only the non-secret host environment variables Chromium needs from spec.CmdEnv.
func browserOwnerEnv(cmdEnv []string) []string {
	var out []string
	for _, kv := range cmdEnv {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if slices.Contains([]string{"PATH", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR"}, key) {
			out = append(out, kv)
		}
	}
	return out
}

// ownerBrowserExecutables resolves the host-bound Chromium executables from the run's granted project-browser spec.
// Only executables inside the trusted install paths may be launched outside bwrap.
func ownerBrowserExecutables(servers M) map[string]mcpTarget {
	targets := map[string]mcpTarget{}
	for _, dep := range []string{"fleet-browser-chromium", zoomChromium} {
		path, _ := jAt(servers, "project-browser", "dependencies", dep).(string)
		if path == "" {
			continue
		}
		resolved, err := trustedMCPExecutable(path)
		if err != nil || !installed(resolved) {
			continue
		}
		hash, err := mcpFileHash(resolved)
		if err != nil {
			continue
		}
		targets[dep] = mcpTarget{path: resolved, hash: hash}
	}
	return targets
}

func (o *mcpOwner) ownerBrowserTarget(dependency string) (mcpTarget, bool) {
	if o.browserExecutables == nil {
		return mcpTarget{}, false
	}
	t, ok := o.browserExecutables[dependency]
	return t, ok && t.path != "" && t.hash != ""
}

func validOwnedBrowserProfileDir(profileDir, dataDir, execution string) error {
	if !strings.HasPrefix(filepath.Base(profileDir), "fleet-browser-") {
		return errors.New("owned browser profile directory name invalid")
	}
	parent := canonPath(filepath.Dir(profileDir))
	if dataDir != "" && execution != "" && parent == canonPath(runTempDir(dataDir, execution)) {
		return nil
	}
	if parent == canonPath(os.TempDir()) {
		return nil
	}
	return errors.New("owned browser profile directory outside execution temp root")
}

// serveBrowserRun runs fleet-browser-chromium via mcp-guardian from the unguarded worker process for Linux ACP runs
// whose harness runs inside bwrap (where Ubuntu AppArmor refuses Chromium's user-namespace sandbox).
func (o *mcpOwner) serveBrowserRun(c *net.UnixConn, request ownerRequest) {
	fail := func(err error) {
		c.SetWriteDeadline(time.Now().Add(probeWait))
		_ = json.NewEncoder(c).Encode(M{"registered": false, "error": err.Error(), "executionId": o.execution})
	}
	o.mu.Lock()
	var (
		execPath   string
		execHash   string
		gen        *mcpGeneration
		profileDir string
		home       string
		execution  string
		socket     string
		baseEnv    []string
	)
	pid, uid, err := mcpPeer(c)
	if err == nil && uid != os.Geteuid() {
		err = errors.New("MCP peer owner differs")
	}
	if err == nil && (o.closed || !o.browserOutsideGuard || len(o.browserExecutables) == 0) {
		err = errors.New("owner browser launch is not enabled")
	}
	if err == nil {
		_, err = o.allowedPeer(pid, exe())
	}
	if err == nil {
		gen = o.generations[request.Generation]
		if gen == nil {
			err = errors.New("MCP generation is stale or unknown")
		}
	}
	if err == nil {
		if id, e := identity(gen.guardian); e != nil || id != gen.guardianID || !descendant(pid, gen.guardian) {
			err = errors.New("MCP dependency generation lost its parent")
		}
	}
	if err == nil {
		ownerTarget, hasOwner := o.ownerBrowserTarget(request.Dependency)
		target, ok := gen.targets[request.Dependency]
		if !hasOwner || !ok {
			err = errors.New("dependency was not selected by the binding")
		} else if target.path != ownerTarget.path || target.hash != ownerTarget.hash {
			err = errors.New("MCP fixed dependency identity differs")
		} else if hash, e := mcpFileHash(ownerTarget.path); e != nil || hash != ownerTarget.hash {
			err = errors.New("MCP dependency target changed")
		} else {
			execPath, execHash = ownerTarget.path, ownerTarget.hash
		}
	}
	if err == nil {
		profileDir, err = validOwnedBrowserArgs(request.Dependency, request.Args)
	}
	if err == nil {
		err = validOwnedBrowserProfileDir(profileDir, o.browserDataDir, o.execution)
	}
	if err == nil {
		home = profileDir
		if request.ChildHome != "" && validPrivateOwnedDir(request.ChildHome) == nil &&
			canonPath(filepath.Dir(request.ChildHome)) == canonPath(o.dir) {
			home = request.ChildHome
		}
		gen.leases[c] = true
		execution, socket = o.execution, o.socket
		baseEnv = slices.Clone(o.browserBaseEnv)
	}
	o.mu.Unlock()
	if err != nil {
		fail(err)
		return
	}
	defer func() {
		o.mu.Lock()
		delete(gen.leases, c)
		o.mu.Unlock()
	}()

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		fail(err)
		return
	}
	defer devNull.Close()

	childPath := ""
	for _, kv := range baseEnv {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			childPath = v
		}
	}
	args := make([]any, 0, len(request.Args))
	for _, arg := range request.Args {
		args = append(args, arg)
	}
	spec := M{
		"command":      execPath,
		"targetSha256": execHash,
		"args":         args,
		"generation":   request.Generation,
		"dependency":   request.Dependency,
		"childPath":    childPath,
		"childHome":    home,
		"ownerSocket":  socket,
	}
	extraEnv := append(baseEnv,
		"TMPDIR="+filepath.Dir(profileDir),
		mcpOwnerPIDKey+"="+strconv.Itoa(os.Getpid()),
	)
	child, err := startMCPChild(socket, spec, home, devNull, devNull, true, extraEnv...)
	if err != nil {
		fail(err)
		return
	}
	defer child.close()

	c.SetDeadline(time.Time{})
	peerDone := make(chan struct{})
	errtrack.Go("mcp.browser-peer", func() {
		defer close(peerDone)
		_, _ = io.Copy(io.Discard, c)
		child.control.Close()
	})
	status := readMCPStatus(child.status)
	_ = c.SetReadDeadline(time.Now())
	<-peerDone

	answer := M{"registered": true, "executionId": execution, "outcome": status["outcome"]}
	if code, ok := status["exitCode"]; ok {
		answer["exitCode"] = code
	}
	if sig, ok := status["signal"]; ok {
		answer["signal"] = sig
	}
	c.SetWriteDeadline(time.Now().Add(probeWait))
	_ = json.NewEncoder(c).Encode(answer)
}
