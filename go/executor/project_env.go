package main

// project-env (docs/configuration.md#project-environment): the project's dev environment as a rootless Podman pod.
// Podman runs in the run's MCP owner (the worker), never in the harness's mount and user namespace, where it cannot
// join the pause process; the `mcp project-env` server only forwards calls over the owner socket. The worktree is
// mounted in the main container; services share the pod network and resolve by name to 127.0.0.1. One pod per
// workspace session, created on the first call, removed by env_reset and by teardown. No production data: only what
// the spec and the worktree hold.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
)

// projectEnvConfig: what the launch hands the server (one JSON argument).
type projectEnvConfig struct {
	Pod      string                         `json:"pod"`
	Project  string                         `json:"project"`
	Worktree string                         `json:"worktree"`
	Spec     contract.ProjectDevEnvironment `json:"spec"`
	Home     string                         `json:"home"`
	Runtime  string                         `json:"runtime"`
	Path     string                         `json:"path"`

	ctx context.Context // the owner's call: its end stops podman
}

func (c projectEnvConfig) callContext() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

var projectEnvTools = []any{
	M{
		"name":        "env_exec",
		"description": "Run a shell command (sh -lc) in the project's dev environment container, with the worktree mounted at its workdir and the project's services (for example a database) reachable by name. The first call starts the environment and runs its setup. Answers exitCode and output (the last 64 KiB).",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []any{"command"},
			"properties": M{
				"command":        M{"type": "string"},
				"timeoutSeconds": M{"type": "integer", "minimum": 1, "maximum": 3600, "description": "Default 600."},
			},
		},
	},
	M{
		"name":        "env_reset",
		"description": "Remove the project's dev environment (containers and their data, never the worktree). The next env_exec starts it fresh and runs setup again.",
		"inputSchema": M{"type": "object", "additionalProperties": false, "properties": M{}},
	},
}

// projectEnvPod: the pod name of a workspace session (podman names: short, lowercase).
func projectEnvPod(workspace string) string {
	sum := sha256.Sum256([]byte(workspace))
	return fmt.Sprintf("fleet-env-%x", sum[:8])
}

// podmanEnv: the executor user's own HOME and runtime dir, so rootless storage is the user's, never a harness HOME.
func podmanEnv(home, runtime, path string) []string {
	env := []string{"HOME=" + home, "PATH=" + path, "TMPDIR=" + os.TempDir()}
	if runtime != "" {
		env = append(env, "XDG_RUNTIME_DIR="+runtime)
	}
	return env
}

func (c projectEnvConfig) podman(ctx context.Context, args ...string) *obs.Cmd {
	env := podmanEnv(c.Home, c.Runtime, c.Path)
	cmd := obs.CommandContext(ctx, podmanPath(env), args...)
	cmd.Env = env
	cmd.Dir = c.Home
	cmd.WaitDelay = 10 * time.Second // a stopped call never waits for a leftover that holds a pipe
	return cmd
}

func (c projectEnvConfig) run(timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(c.callContext(), timeout)
	defer cancel()
	out, err := c.podman(ctx, args...).CombinedOutput()
	if ctx.Err() != nil {
		return envTail(out), fmt.Errorf("podman %s: timed out after %s", args[0], timeout)
	}
	if err != nil {
		return envTail(out), fmt.Errorf("podman %s: %v: %s", args[0], err, strings.TrimSpace(tail([]byte(contract.RedactSecrets(string(out))))))
	}
	return string(out), nil
}

const envOutputMax = 64 << 10

func envTail(b []byte) string {
	if len(b) > envOutputMax {
		b = b[len(b)-envOutputMax:]
	}
	return string(b)
}

func (c projectEnvConfig) workdir() string {
	if w := str0(c.Spec.Workdir); w != "" {
		return w
	}
	return "/workspace"
}

// image: the spec's image, or the build file's image, built on every start: Podman's layer cache keeps an unchanged
// build fast and rebuilds when the build file or a file it copies changed.
func (c projectEnvConfig) image() (string, error) {
	if img := str0(c.Spec.Image); img != "" {
		return img, nil
	}
	build := str0(c.Spec.Build)
	file := filepath.Join(c.Worktree, build)
	if !filepath.IsLocal(build) {
		return "", errors.New("build must be a path inside the worktree")
	}
	if _, err := os.Stat(file); err != nil {
		return "", err
	}
	tag := "localhost/" + c.Pod
	if _, err := c.run(45*time.Minute, "build", "-t", tag, "-f", file, c.Worktree); err != nil {
		return "", err
	}
	return tag, nil
}

func envArgs(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []string{}
	for _, k := range keys {
		out = append(out, "-e", k+"="+env[k])
	}
	return out
}

// running: the pod has its main container and every container of it runs (a dead service restarts the pod).
func (c projectEnvConfig) running() bool {
	out, err := c.run(time.Minute, "ps", "-a", "--filter", "pod="+c.Pod, "--format", "{{.Names}} {{.State}}")
	if err != nil {
		return false
	}
	main := false
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		name, state, _ := strings.Cut(line, " ")
		if state != "running" {
			return false
		}
		main = main || name == c.Pod+"-main"
	}
	return main
}

// ensure starts the pod unless it runs whole; the answer carries setup output on a fresh start. A start that fails at
// any step, setup included, removes the pod, so the next call starts fresh and runs setup again.
func (c projectEnvConfig) ensure() (out string, err error) {
	if c.running() {
		return "", nil
	}
	main := c.Pod + "-main"
	_, _ = c.run(2*time.Minute, "pod", "rm", "-f", "--ignore", c.Pod)
	defer func() {
		if err != nil {
			cleanup := c
			cleanup.ctx = nil // also after the call was stopped
			_, _ = cleanup.run(2*time.Minute, "pod", "rm", "-f", "--ignore", c.Pod)
		}
	}()
	img, err := c.image()
	if err != nil {
		return "", err
	}
	// keep-id on the pod (podman refuses it per container in a pod): files the main container writes stay the executor user's.
	create := []string{"pod", "create", "--name", c.Pod, "--userns", "keep-id", "--label", "fleet.env=1", "--label", "fleet.project=" + c.Project}
	for _, s := range c.Spec.Services {
		create = append(create, "--add-host", s.Name+":127.0.0.1")
	}
	if _, err := c.run(2*time.Minute, create...); err != nil {
		return "", err
	}
	for _, s := range c.Spec.Services {
		args := append([]string{"run", "-d", "--pod", c.Pod, "--name", c.Pod + "-" + s.Name}, envArgs(s.Env)...)
		if _, err := c.run(15*time.Minute, append(args, s.Image)...); err != nil {
			return "", err
		}
	}
	args := []string{"run", "-d", "--pod", c.Pod, "--name", main, "-v", c.Worktree + ":" + c.workdir(), "-w", c.workdir(), "--entrypoint", "sleep"}
	args = append(args, envArgs(c.Spec.Env)...)
	if _, err := c.run(15*time.Minute, append(args, img, "infinity")...); err != nil {
		return "", err
	}
	if setup := str0(c.Spec.Setup); setup != "" {
		code, out, err := c.exec(setup, 30*time.Minute)
		if err != nil {
			return out, err
		}
		if code != 0 {
			return out, fmt.Errorf("setup exited %d", code)
		}
		return out, nil
	}
	return "", nil
}

func (c projectEnvConfig) exec(command string, timeout time.Duration) (int, string, error) {
	ctx, cancel := context.WithTimeout(c.callContext(), timeout)
	defer cancel()
	var out bytes.Buffer
	cmd := c.podman(ctx, "exec", "-w", c.workdir(), c.Pod+"-main", "sh", "-lc", command)
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil {
		return -1, envTail(out.Bytes()), fmt.Errorf("timed out after %s", timeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), envTail(out.Bytes()), nil
	}
	if err != nil {
		return -1, envTail(out.Bytes()), err
	}
	return 0, envTail(out.Bytes()), nil
}

func projectEnvCall(name string, args any, cfg projectEnvConfig) (any, error) {
	a, _ := args.(M)
	// Before anything reads the pod: with a lost pause process, `podman ps` fails and a whole pod would look dead.
	if err := podmanReady(cfg.callContext(), podmanEnv(cfg.Home, cfg.Runtime, cfg.Path), cfg.Home); err != nil {
		return mcpText(M{"error": "environment did not start: podman info: " + err.Error()}, &yes), nil
	}
	switch name {
	case "env_exec":
		command, _ := a["command"].(string)
		if strings.TrimSpace(command) == "" {
			return nil, errors.New("command required")
		}
		timeout := 600 * time.Second
		if t, ok := a["timeoutSeconds"].(float64); ok && t >= 1 && t <= 3600 {
			timeout = time.Duration(t) * time.Second
		}
		setup, err := cfg.ensure()
		if err != nil {
			return mcpText(M{"error": "environment did not start: " + err.Error(), "setupOutput": setup}, &yes), nil
		}
		code, out, err := cfg.exec(command, timeout)
		r := M{"exitCode": code, "output": out}
		if setup != "" {
			r["setupOutput"] = setup
		}
		if err != nil {
			r["error"] = err.Error()
			return mcpText(r, &yes), nil
		}
		return mcpText(r, nil), nil
	case "env_reset":
		if _, err := cfg.run(5*time.Minute, "pod", "rm", "-f", "--ignore", cfg.Pod); err != nil {
			return mcpText(M{"error": err.Error()}, &yes), nil
		}
		return mcpText(M{"reset": true}, nil), nil
	}
	return nil, errors.New("Unsupported tool or arguments")
}

// ownProjectEnv takes the environment context out of the launch's server spec for the run's owner: the server that
// the harness starts gets only the owner socket, so nothing inside the harness chooses what Podman mounts.
func ownProjectEnv(servers M, socket string) (*projectEnvConfig, error) {
	server, ok := servers["project-env"].(M)
	if !ok {
		return nil, nil
	}
	args := jStrings(server["args"])
	if len(args) != 3 {
		return nil, errors.New("environment context required")
	}
	var cfg projectEnvConfig
	if err := json.Unmarshal([]byte(args[2]), &cfg); err != nil {
		return nil, err
	}
	server = maps.Clone(server)
	server["args"] = []any{"mcp", "project-env", socket}
	servers["project-env"] = server
	return &cfg, nil
}

// forwardProjectEnv is the server's side of a call: the owner runs it. No deadline here: the owner bounds each Podman
// call, and this connection's end (the run stopped) ends the call there.
func forwardProjectEnv(socket, name string, args any) (any, error) {
	c, err := dialMCPOwner(socket)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err = json.NewEncoder(c).Encode(M{"action": "project-env", "tool": name, "arguments": args}); err != nil {
		return nil, err
	}
	var answer struct {
		Registered bool   `json:"registered"`
		Error      string `json:"error"`
		Result     any    `json:"result"`
	}
	if err = json.NewDecoder(c).Decode(&answer); err != nil {
		return nil, errors.New("environment call result unknown; no replay")
	}
	if !answer.Registered {
		return nil, errors.New(answer.Error)
	}
	return answer.Result, nil
}

// serveProjectEnv runs one forwarded call outside the owner's lock: it may take an hour.
func (o *mcpOwner) serveProjectEnv(c *net.UnixConn, request ownerRequest) {
	o.mu.Lock()
	pid, uid, err := mcpPeer(c)
	if err == nil && uid != os.Geteuid() {
		err = errors.New("MCP peer owner differs")
	}
	if err == nil {
		_, err = o.allowedPeer(pid, exe())
	}
	if err == nil && (o.closed || o.projectEnv == nil) {
		err = errors.New("project environment is not granted")
	}
	var cfg projectEnvConfig
	if err == nil {
		cfg = *o.projectEnv
	}
	o.mu.Unlock()
	answer := M{}
	if err == nil {
		c.SetDeadline(time.Time{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		errtrack.Go("mcp.env-peer", func() { io.Copy(io.Discard, c); cancel() })
		cfg.ctx = ctx
		answer["result"], err = projectEnvCall(request.Tool, request.Arguments, cfg)
	}
	answer["registered"] = err == nil
	if err != nil {
		answer["error"] = err.Error()
	}
	c.SetWriteDeadline(time.Now().Add(probeWait))
	_ = json.NewEncoder(c).Encode(answer)
}

// longToolSeconds: above env_exec's longest bound (build 45 min + setup 30 min, or a 60 min command), so the harness
// never cuts a call podman is still running.
const longToolSeconds = 5400

// projectEnvServer: the launch's project-env server spec, when the project declares an environment.
func projectEnvServer(project string, spec *contract.ProjectDevEnvironment, workspace, worktree string) M {
	cfg := projectEnvConfig{Pod: projectEnvPod(workspace), Project: project, Worktree: worktree, Spec: *spec,
		Home: os.Getenv("HOME"), Runtime: os.Getenv("XDG_RUNTIME_DIR"), Path: os.Getenv("PATH")}
	return M{"command": exe(), "args": []any{"mcp", "project-env", enc(cfg)}, "tools": []any{"env_exec", "env_reset"}, "toolTimeoutSec": longToolSeconds}
}

// removeProjectEnv: teardown's step; a host without podman has no pod to remove.
func removeProjectEnv(workspace string) {
	if _, err := exec.LookPath("podman"); err != nil {
		return
	}
	c := projectEnvConfig{Pod: projectEnvPod(workspace), Home: os.Getenv("HOME"), Runtime: os.Getenv("XDG_RUNTIME_DIR"), Path: os.Getenv("PATH")}
	_, _ = c.run(5*time.Minute, "pod", "rm", "-f", "--ignore", c.Pod)
}
