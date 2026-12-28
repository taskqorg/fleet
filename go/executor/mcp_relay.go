package main

// A local agent's `mcp connection` keeps its stdio channel for the whole chat, so the chat never reloads, and hands each
// new call to the release that is current when the call starts (docs/designs/fleet-host-cleanup.md#4-mcp-connection-lifetime):
// a short-lived `releases/current/fleet-executor connection relay call <connection>` child, which keeps that release for
// the whole call and exits with it. The chat's own process serves the call itself while current is its own release, or
// when the current release does not answer `connection relay ready`.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/obs"
)

// relayReady is what `connection relay ready` prints; its number changes with the relayCallInput a child reads.
const relayReady = "relay 1"

type relayCallInput struct {
	Tool      jsonValue `json:"tool"`
	Limits    jsonValue `json:"limits"`
	Arguments jsonValue `json:"arguments"`
}

// startedFrom is the release file this process runs, resolved at start: macOS keeps the current/ link in exe(), and a
// switch during the server's startup must not count as its own release.
var startedFrom, startedFromErr = filepath.EvalSymlinks(exe())

type callRelay struct {
	link, own string // releases/current/fleet-executor and the file this process runs
	mu        sync.Mutex
	ready     map[string]bool // by release file, asked once
}

// newCallRelay answers nil unless this server was started through a releases/current link. A managed run's server is
// pinned to its run's release.
func newCallRelay() *callRelay {
	link := os.Args[0]
	dir := filepath.Dir(link)
	if runFilePath != "" || os.Getenv(runMarkerKey) != "" || !filepath.IsAbs(link) || filepath.Base(dir) != "current" || filepath.Base(filepath.Dir(dir)) != "releases" {
		return nil
	}
	if startedFromErr != nil {
		return nil
	}
	return &callRelay{link: link, own: startedFrom, ready: map[string]bool{}}
}

// target is the release file a call that starts now goes to, or "" for this process.
func (r *callRelay) target() string {
	path, err := filepath.EvalSymlinks(r.link)
	if err != nil || path == r.own {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ok, asked := r.ready[path]
	if !asked {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := obs.CommandContext(ctx, path, "connection", "relay", "ready")
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		ok = err == nil && strings.TrimSpace(string(out)) == relayReady
		r.ready[path] = ok
		if !ok {
			fmt.Fprintf(os.Stderr, "fleet: %s is not ready for this chat's calls; the release that started it serves them\n", path)
		}
	}
	if !ok {
		return ""
	}
	return path
}

// call makes one call in the current release. A child that did not start sent nothing, so this process makes the call.
// A child that started and returned no call line may have sent it: the outcome is unknown, the call is never repeated,
// and the next calls stay in this process.
func (r *callRelay) call(connection string, tool, arguments any) contract.CallLine {
	path := r.target()
	if path == "" {
		return connectionCall(connection, tool, arguments)
	}
	input := enc(M{"tool": tool, "limits": connectionLimits[connection], "arguments": arguments})
	var out bytes.Buffer
	cmd := obs.Command(path, "connection", "relay", "call", connection)
	cmd.Stdout, cmd.Stderr = &out, os.Stderr
	// The child's stdin stays open until it ends: its end of input means this server is gone, however it died.
	stdin, err := cmd.StdinPipe()
	if err != nil || cmd.Start() != nil {
		return connectionCall(connection, tool, arguments)
	}
	_, _ = io.WriteString(stdin, input+"\n") // a child that did not read it answers no line
	err = cmd.Wait()
	var line contract.CallLine
	if json.Unmarshal(out.Bytes(), &line) == nil && (line.Outcome == contract.CallOutcomeOk || line.ErrorCode != nil) {
		return line
	}
	r.mu.Lock()
	r.ready[path] = false
	r.mu.Unlock()
	code := "relay-lost"
	reason, _ := json.Marshal(map[string]string{"reason": fmt.Sprintf("%s ended without a result (%v); check the effect before repeating the call", path, err)})
	return contract.CallLine{Connection: connection, Tool: typed[connectionTool](tool).Name, Outcome: contract.CallOutcomeUnknown, ErrorCode: &code, Output: reason}
}

// relayCommand is the child's side: `connection relay ready`, or `connection relay call <connection>` with a
// relayCallInput as one line on stdin, answered by one CallLine on stdout. The child ends when stdin ends.
func relayCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 1 && args[0] == "ready" {
		_, err := fmt.Fprintln(stdout, relayReady)
		return err
	}
	if len(args) != 2 || args[0] != "call" {
		return fmt.Errorf("usage: connection relay ready | call <connection> < call.json")
	}
	r := bufio.NewReader(stdin)
	b, err := r.ReadBytes('\n')
	if err != nil {
		return err // a cut request is never sent
	}
	errtrack.Go("relay.parent", func() {
		_, _ = io.Copy(io.Discard, r)
		os.Exit(1)
	})
	v, err := dec(string(b))
	if err != nil {
		return err
	}
	in := typed[relayCallInput](v)
	connectionLimits[args[1]] = in.Limits.V
	_, err = fmt.Fprintln(stdout, enc(connectionCall(args[1], in.Tool.V, in.Arguments.V)))
	return err
}
