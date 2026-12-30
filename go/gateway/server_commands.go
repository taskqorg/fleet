// Server commands (docs/designs/fleet-project-access.md#server-commands): the gateway logs in to the server with the
// key of that server's command login and names one command; the program there (go/coordinator/fleet-commands.py) is
// all the key can start. The grant's services are checked here, before anything is sent.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"fleet/contract"
	"fleet/errtrack"
)

// serverReplyBytes: more than any answer of the program, which cuts log lines at 40 kB.
const serverReplyBytes = 1 << 20

// serverCommandArgs: what a caller may set. Anything else in the call is dropped.
type serverCommandArgs struct {
	Service string `json:"service,omitempty"`
	Lines   int    `json:"lines,omitempty"`
	Since   string `json:"since,omitempty"`
	Until   string `json:"until,omitempty"`
	Filter  string `json:"filter,omitempty"`
	Action  string `json:"action,omitempty"`
	Release string `json:"release,omitempty"`
}

// serverServiceLimit: the most services fleet-commands.py takes in one call.
const serverServiceLimit = 100

// unconfirmed: a change may have happened. It is never sent again.
const unconfirmed = "server-change-unconfirmed"

func (g *gateway) serveServerCommand(ctx context.Context, q *request, args map[string]json.RawMessage, l *accessLink) *answer {
	a, server := q.c.Access, deref(q.c.Access.Server)
	refused := func(status int, code, reason, detail string) *answer {
		out := refusal(status, "error", code, reason)
		out.body = serverReply(out.body, q.id)
		out.detail = detail
		return out
	}
	var in serverCommandArgs
	raw, _ := json.Marshal(args)
	if err := json.Unmarshal(raw, &in); err != nil {
		return refused(400, "bad-request", "arguments: "+err.Error(), "")
	}
	actor := ""
	if q.run != nil {
		actor = q.run.DirectedBy
	}
	asked, _ := json.Marshal(in)
	detail := fmt.Sprintf("server: %s; command: %s; args: %s; actor: %s", server, q.tool, asked, actor)
	reads, writes, grants := g.serverServices(q)
	if len(grants) > 1 {
		detail += "; grants: " + strings.Join(grants, ", ")
	}
	host := slices.Contains(reads, "*")
	covered := fmt.Sprintf("your grants on %s cover %s", server, strings.Join(reads, ", "))
	changes := !q.t.Idempotent
	services := reads
	if changes {
		services = writes
	}
	omitted := ""
	if in.Service != "" && !host {
		services = []string{in.Service}
	} else if len(services) > serverServiceLimit {
		omitted = "only the first 100 services are listed; name one of these to read it: " + strings.Join(services[serverServiceLimit:], ", ")
		services = services[:serverServiceLimit]
	}
	switch {
	case changes && len(writes) == 0:
		return refused(403, "not-granted", covered+", read only: "+q.tool+" needs level write; ask for it with access_grant_ask (kind server, level write, scope services, people)", detail)
	case changes && actor == "":
		return refused(403, "not-granted", "a change needs the caller's Fleet person", detail)
	case q.tool == "server_host" && !host:
		return refused(403, "not-granted", "server_host needs a grant of the whole host; "+covered, detail)
	case (changes || q.tool == "server_logs") && in.Service == "":
		return refused(400, "bad-request", "name a service; server_state lists them", detail)
	case in.Service != "" && !host && !slices.Contains(reads, in.Service):
		level := "read"
		if changes {
			level = "write, people"
		}
		return refused(403, "not-granted", fmt.Sprintf("%s, not %s; ask for it with access_grant_ask (kind server, level %s, scope services)", covered, in.Service, level), detail)
	case changes && !slices.Contains(writes, in.Service):
		return refused(403, "not-granted", fmt.Sprintf("%s; level write covers only %s. %s is read only for you: ask for level write with access_grant_ask (kind server, level write, scope services, people)",
			covered, strings.Join(writes, ", "), in.Service), detail)
	}
	sent, _ := json.Marshal(struct {
		serverCommandArgs
		Services []string `json:"services"`
		Actor    string   `json:"actor"`
		Call     string   `json:"call"`
	}{in, services, actor, q.id})
	s, err := serverSession(ctx, l.client)
	if err != nil { // the kept login is gone (the server or sshd restarted): nothing ran yet, so log in again once
		g.drop(q.connection, l)
		if l, err = g.link(ctx, q.connection, a); err == nil {
			s, err = serverSession(ctx, l.client)
		}
	}
	if err != nil {
		if l != nil {
			g.drop(q.connection, l)
		}
		return refused(502, "access-unreachable", "could not start a command on "+server+": "+err.Error()+"; try again in a minute", detail)
	}
	body, err := serverRun(ctx, s, q.tool, sent)
	if err != nil && changes {
		g.drop(q.connection, l)
		out := refusal(502, "unknown", unconfirmed, "no answer from "+server+": "+err.Error()+". The change may have happened: read server_state of "+in.Service+" before you repeat it")
		out.body = serverReply(out.body, q.id)
		out.detail = detail + "; unconfirmed"
		return out
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return refused(499, "caller-cancelled", context.Canceled.Error(), detail)
		}
		g.drop(q.connection, l)
		return refused(502, "server-command-failed", "the command on "+server+" gave no answer: "+err.Error(), detail)
	}
	var reply struct {
		Error  string            `json:"error"`
		Reason string            `json:"reason"`
		Lines  []json.RawMessage `json:"lines"`
		State  string            `json:"state"`
	}
	if err := json.Unmarshal(body, &reply); err != nil && changes {
		reply.Error, reply.Reason = unconfirmed, "unreadable answer from "+server+": read server_state of "+in.Service+" before you repeat it"
	} else if err != nil {
		code := "server-command-failed"
		if q.tool == "server_timers" {
			code = "invalid-response"
		}
		return refused(502, code, "the command on "+server+" gave an unreadable answer", detail)
	}
	if reply.Error != "" {
		status := 400
		if contract.CallErrorClass(reply.Error) != contract.CallCaller {
			status = 502
		}
		out := refused(status, reply.Error, reply.Reason, detail)
		if reply.Error == unconfirmed {
			out.outcome = "unknown"
		}
		return out
	}
	if q.tool == "server_logs" {
		detail += fmt.Sprintf("; lines: %d", len(reply.Lines))
	}
	if changes {
		detail += "; state: " + reply.State
	}
	if omitted != "" {
		body = serverReplyWith(body, "omitted", omitted)
	}
	return &answer{status: 200, body: serverReply(body, q.id), outcome: "ok", detail: detail}
}

// serverServices: the services the caller may read and change on the call's server: those of the call's own grant and
// of every other open grant of the same project and server on the caller's token. The token holds only connections whose
// grant names its person, so each grant's people are judged on their own, and an ended grant adds nothing. ["*"] never
// allows a change.
func (g *gateway) serverServices(q *request) (reads, writes, grants []string) {
	add := func(a *contract.GatewayAccess) {
		grants = append(grants, a.Grant)
		for _, s := range a.Services {
			if !slices.Contains(reads, s) {
				reads = append(reads, s)
			}
			if a.Level == contract.GatewayAccessLevelWrite && s != "*" && !slices.Contains(writes, s) {
				writes = append(writes, s)
			}
		}
	}
	own := q.c.Access
	add(own)
	if snap := g.snapshot.Load(); snap != nil && q.run != nil && own.Project != nil {
		for _, name := range q.run.Connections {
			c, ok := snap.Connections[name]
			if ok && name != q.connection && c.Provider == q.c.Provider && c.Access != nil && !accessEnded(c.Access) && c.Intake == "all" && blockedScope(c, q.run) == "" &&
				deref(c.Access.Project) == *own.Project && deref(c.Access.Server) == deref(own.Server) {
				add(c.Access)
			}
		}
	}
	if slices.Contains(reads, "*") {
		reads = []string{"*"} // the program takes the whole host only alone
	}
	return reads, writes, grants
}

// serverReply puts the call's id, under which it is recorded, first into a JSON object.
func serverReply(body []byte, call string) []byte { return serverReplyWith(body, "call", call) }

func serverReplyWith(body []byte, key, value string) []byte {
	rest, ok := bytes.CutPrefix(bytes.TrimSpace(body), []byte("{"))
	if !ok {
		return body
	}
	text, _ := json.Marshal(value)
	comma := ","
	if bytes.HasPrefix(bytes.TrimSpace(rest), []byte("}")) {
		comma = ""
	}
	return slices.Concat([]byte(`{"`+key+`":`), text, []byte(comma), rest)
}

// serverSession opens a session, giving up after 10 seconds: a login to a server that vanished answers nothing.
func serverSession(ctx context.Context, c *ssh.Client) (*ssh.Session, error) {
	type opened struct {
		s   *ssh.Session
		err error
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ch := make(chan opened)
	errtrack.Go("server-session", func() {
		s, err := c.NewSession()
		select {
		case ch <- opened{s, err}:
		case <-ctx.Done(): // nobody waits any more
			if s != nil {
				s.Close()
			}
		}
	})
	select {
	case o := <-ch:
		return o.s, o.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// serverRun runs command with its arguments on standard input and answers its output.
func serverRun(ctx context.Context, s *ssh.Session, command string, stdin []byte) ([]byte, error) {
	defer s.Close()
	defer context.AfterFunc(ctx, func() { s.Close() })()
	s.Stdin = bytes.NewReader(stdin)
	out, err := s.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := s.Start(command); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(out, serverReplyBytes+1))
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, err
	case len(body) > serverReplyBytes:
		return nil, errors.New("the answer is too large")
	}
	return body, s.Wait()
}
