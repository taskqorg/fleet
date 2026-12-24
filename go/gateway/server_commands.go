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

// unconfirmed: a change may have happened. It is never sent again.
const unconfirmed = "server-change-unconfirmed"

func (g *gateway) serveServerCommand(ctx context.Context, q *request, args map[string]json.RawMessage, l *accessLink) *answer {
	a, server := q.c.Access, deref(q.c.Access.Server)
	refused := func(status int, code, reason, detail string) *answer {
		out := refusal(status, "error", code, reason)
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
	host := slices.Equal(a.Services, []string{"*"})
	changes := !q.t.Idempotent
	switch {
	case changes && (a.Level != contract.GatewayAccessLevelWrite || host):
		return refused(403, "not-granted", q.tool+" needs a write grant that names the service; ask for one with access_grant_ask (kind server, level write, people)", detail)
	case changes && actor == "":
		return refused(403, "not-granted", "a change needs the caller's Fleet person", detail)
	case q.tool == "server_host" && !host:
		return refused(403, "not-granted", "server_host needs a grant of the whole host; this grant covers "+strings.Join(a.Services, ", ")+" on "+server, detail)
	case (changes || q.tool == "server_logs") && in.Service == "":
		return refused(400, "bad-request", "name a service; server_state lists them", detail)
	case in.Service != "" && !host && !slices.Contains(a.Services, in.Service):
		return refused(403, "not-granted", fmt.Sprintf("this grant covers %s on %s, not %s; ask for another service with access_grant_ask (kind server, scope services)",
			strings.Join(a.Services, ", "), server, in.Service), detail)
	}
	sent, _ := json.Marshal(struct {
		serverCommandArgs
		Services []string `json:"services"`
		Actor    string   `json:"actor"`
		Call     string   `json:"call"`
	}{in, a.Services, actor, q.id})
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
		return refused(502, "server-command-failed", "the command on "+server+" gave an unreadable answer", detail)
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
	return &answer{status: 200, body: body, outcome: "ok", detail: detail}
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
