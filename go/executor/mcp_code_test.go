package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// codeClient drives one in-process code server over its stdio, as a harness does.
type codeClient struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Scanner
	id  int
}

// sandboxMissing skips a test whose sandbox does not start here. CI sets FLEET_REQUIRE_CODE_MODE: there it fails and
// says why bwrap does not start.
func sandboxMissing(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "linux" {
		out, err := exec.Command("bwrap", "--unshare-net", "--dev-bind", "/", "/", "true").CombinedOutput()
		reason += fmt.Sprintf(" (bwrap: %v %s)", err, bytes.TrimSpace(out))
	}
	if os.Getenv("FLEET_REQUIRE_CODE_MODE") != "" {
		t.Fatal(reason)
	}
	t.Skip(reason)
}

func newCodeClient(t *testing.T, spec M) *codeClient {
	t.Helper()
	node, sandbox, err := codeHost()
	if err != nil {
		sandboxMissing(t, err.Error())
	}
	spec["node"], spec["sandbox"], spec["readReal"] = node, sandbox, resolvedRoots(jStrings(spec["read"]))
	if _, ok := spec["guard"]; !ok { // the executor's writer always carries the set; the server refuses a spec without one
		spec["guard"] = installSetNow()
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- codeMCP(spec, inR, outW); outW.Close() }()
	t.Cleanup(func() {
		inW.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("code server did not stop")
		}
	})
	sc := bufio.NewScanner(outR)
	sc.Buffer(nil, 256<<20)
	return &codeClient{t: t, in: inW, out: sc}
}

// parts sends one tools/call and returns its text parts and isError.
func (c *codeClient) parts(tool string, args M) ([]string, bool) {
	texts, _, bad := c.response(tool, args)
	return texts, bad
}

func (c *codeClient) response(tool string, args M) ([]string, M, bool) {
	c.t.Helper()
	c.id++
	io.WriteString(c.in, enc(M{"jsonrpc": "2.0", "id": c.id, "method": "tools/call", "params": M{"name": tool, "arguments": args}})+"\n")
	if !c.out.Scan() {
		c.t.Fatalf("no reply: %v", c.out.Err())
	}
	reply, err := dec(c.out.Text())
	if err != nil {
		c.t.Fatal(err)
	}
	r := jAt(reply, "result")
	var texts []string
	for _, p := range jArr(r, "content") {
		texts = append(texts, jStr(p, "text"))
	}
	meta := jObj(r, "structuredContent")
	if meta == nil {
		meta = jObj(r, "_meta", "fleet/code")
	}
	return texts, meta, jAt(r, "isError") == true
}

// call returns the reply as one object (fleet-code-mode.md, reply): the `[code] ` part's fields, `output` from the
// printed part and, for a finished job, `value` from the value part (JSON when it decodes, else the text itself).
func (c *codeClient) call(tool string, args M) (M, bool) {
	c.t.Helper()
	plain, v, bad := c.response(tool, args)
	if len(v) > 0 {
		plain = plain[:len(plain)-1]
	} else {
		v = M{}
	}
	if !has(v, "status") && !has(v, "error") && !has(v, "jobs") && !has(v, "reset") {
		v["status"] = "done"
		if len(plain) == 0 {
			c.t.Fatalf("finished job without a value part: %q", plain)
		}
		last := plain[len(plain)-1]
		if x, err := dec(last); err == nil {
			v["value"] = x
		} else {
			v["value"] = last
		}
		plain = plain[:len(plain)-1]
	}
	if len(plain) > 1 {
		c.t.Fatalf("more than one output part: %q", plain)
	}
	v["output"] = strings.Join(plain, "")
	return v, bad
}

func (c *codeClient) code(source string) (M, bool) { return c.call("code", M{"source": source}) }
