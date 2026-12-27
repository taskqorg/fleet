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
	"strconv"
	"time"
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
	root, rootID, fenced := o.local.rootState()
	if fenced || root == 0 {
		return "", errors.New("MCP execution is fenced")
	}
	id, err := identity(root)
	if err != nil || id != rootID || !descendant(pid, root) {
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
	peerID, err := o.allowedPeer(pid, executable)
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
		if e != nil || id != gen.guardianID || !descendant(pid, gen.guardian) {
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
			return M{"command": target.path, "targetSha256": target.hash}, true, func() { delete(gen.leases, c) }, nil
		}
		if request.Command != target.path || request.TargetSha256 != target.hash {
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
	if err = o.register(pid, request.Identity); err != nil {
		return nil, false, nil, err
	}
	if dependency != "" {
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
