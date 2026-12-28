package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"fleet/contract"
)

// A server grant reaches its own services only, sends the caller's known arguments with the grant's services and
// person, and logs in again when the kept login died.
func serverCommands(t *testing.T) {
	_, hostKey, _ := ed25519.GenerateKey(rand.Reader)
	host, _ := ssh.NewSignerFromKey(hostKey)
	_, userKey, _ := ed25519.GenerateKey(rand.Reader)
	block, _ := ssh.MarshalPrivateKey(userKey, "test")
	dir := t.TempDir()
	for name, data := range map[string][]byte{"access/server-commands/one/id_ed25519": pem.EncodeToMemory(block)} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var command, sent string
	var conns []net.Conn
	silent := false
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
		if c.User() != "fleetcmd" {
			return nil, io.EOF
		}
		return nil, nil
	}}
	cfg.AddHostKey(host)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, in, _ := nc.Accept()
					go func() {
						for r := range in {
							_ = r.Reply(r.Type == "exec", nil)
							if r.Type != "exec" {
								continue
							}
							stdin, _ := io.ReadAll(ch)
							mu.Lock()
							command, sent = string(r.Payload[4:]), string(stdin)
							quiet := silent
							mu.Unlock()
							if quiet {
								ch.Close()
								return
							}
							reply := `{"service":"app/app-web","lines":[{"text":"a"},{"text":"b"}]}`
							if strings.Contains(string(stdin), `"service":"gone"`) {
								reply = `{"error":"service-unknown","reason":"this server has no service gone"}`
							}
							_, _ = io.WriteString(ch, reply)
							_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
							ch.Close()
						}
					}()
				}
			}()
		}
	}()

	project, server, transport := "app", "one", contract.GatewayTransportServer
	g := &gateway{config: &config{requestTimeout: 5 * time.Second, KeysDir: filepath.Join(dir, "keys")}}
	level := contract.GatewayAccessLevelRead
	var expires *int64
	var held []string // the token's connections
	call := func(name, args string) *answer {
		mu.Lock()
		command, sent = "", ""
		mu.Unlock()
		var in map[string]json.RawMessage
		_ = json.Unmarshal([]byte(args), &in)
		return g.serveAccess(nil, t.Context(), &request{id: "call-1", connection: "app-server", tool: name, p: provider{Transport: &transport},
			t: tool{Idempotent: name != "server_restart"},
			c: connection{Provider: "project-server", Access: &contract.GatewayAccess{Level: level, ExpiresAt: expires, User: "fleetcmd", Key: "server-commands/one/id_ed25519", Project: &project, Server: &server, Services: []string{"app/app-web", "gone"},
				Hops: []contract.GatewayHop{{Address: l.Addr().String(), HostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(host.PublicKey())))}}}},
			run: &token{GatewayRunToken: contract.GatewayRunToken{DirectedBy: "person@example.test", Connections: held}}}, in, "application/json")
	}

	got := call("server_logs", `{"service":"app/app-web","lines":5,"filter":"x y","services":["*"],"path":"/etc/shadow"}`)
	want := `{"service":"app/app-web","lines":5,"filter":"x y","services":["app/app-web"],"actor":"person@example.test","call":"call-1"}`
	if got.status != 200 || command != "server_logs" || sent != want {
		t.Fatalf("answered %d %s after %q %s", got.status, got.body, command, sent)
	}
	if !strings.Contains(got.detail, "server: one; command: server_logs") || !strings.Contains(got.detail, "lines: 2") || !strings.Contains(got.detail, "actor: person@example.test") {
		t.Errorf("recorded %q", got.detail)
	}
	for _, c := range []struct{ tool, args, code string }{
		{"server_logs", `{"service":"other"}`, "not-granted"},
		{"server_state", `{"service":"other"}`, "not-granted"},
		{"server_host", `{}`, "not-granted"},
		{"server_logs", `{}`, "bad-request"},
		{"server_restart", `{"service":"app/app-web"}`, "not-granted"},
	} {
		if got := call(c.tool, c.args); got.err != c.code || command != "" {
			t.Errorf("%s %s: %q, reached the server: %v", c.tool, c.args, got.err, command != "")
		}
	}
	if got := call("server_state", `{"service":"app/app-web"}`); got.status != 200 || command != "server_state" || !strings.Contains(sent, `"service":"app/app-web"`) {
		t.Errorf("exact service ID: %d %q %s after %q %s", got.status, got.err, got.body, command, sent)
	}
	if got := call("server_state", `{"service":"gone"}`); got.err != "service-unknown" || got.status != 400 || !strings.Contains(string(got.body), "has no service gone") {
		t.Errorf("the server's refusal: %d %q %s", got.status, got.err, got.body)
	}
	mu.Lock()
	for _, c := range conns {
		c.Close()
	}
	mu.Unlock()
	if got := call("server_state", `{}`); got.status != 200 {
		t.Errorf("after the login died: %d %s", got.status, got.body)
	}

	// A change whose answer is lost is unknown, and is not sent again.
	level = contract.GatewayAccessLevelWrite
	if got := call("server_restart", `{"service":"app/app-web"}`); got.status != 200 || command != "server_restart" {
		t.Errorf("restart: %d %s", got.status, got.body)
	}
	if got := call("server_restart", `{"service":"other"}`); got.err != "not-granted" || command != "" {
		t.Errorf("restart of another service: %d %s", got.status, got.body)
	}
	// The person's other grants of the same project and server count too, each at its own level.
	other := func(project, server, intake string, level contract.GatewayAccessLevel, services ...string) contract.GatewayConnection {
		return contract.GatewayConnection{Provider: "project-server", Intake: intake,
			Access: &contract.GatewayAccess{Grant: "g-" + services[0], Project: &project, Server: &server, Level: level, Services: services}}
	}
	read, write := contract.GatewayAccessLevelRead, contract.GatewayAccessLevelWrite
	g.snapshot.Store(&snapshot{GatewaySnapshot: contract.GatewaySnapshot{Connections: map[string]contract.GatewayConnection{
		"live": other("app", "one", "all", read, "live"), "revoked": other("app", "one", "paused", read, "revoked"),
		"two": other("app", "two", "all", read, "two"), "foreign": other("foreign", "one", "all", write, "foreign"),
		"expired": other("app", "one", "all", read, "expired"), "later": other("app", "one", "all", read, "later"),
		"unnamed": other("app", "one", "all", write, "unnamed"), "ended": {Provider: "project-server", Intake: "all"}}}})
	g.snapshot.Load().Connections["expired"].Access.ExpiresAt = new(time.Now().UnixMilli())
	g.snapshot.Load().Connections["later"].Access.ExpiresAt = new(time.Now().Add(time.Hour).UnixMilli())
	held = []string{"app-server", "live", "revoked", "two", "foreign", "ended", "expired", "later"} // "unnamed" does not name the person
	if got := call("server_state", `{}`); got.status != 200 || !strings.Contains(sent, `"services":["app/app-web","gone","live","later"]`) || !strings.HasPrefix(string(got.body), `{"call":"call-1",`) {
		t.Errorf("state of both grants: %d %s after %s", got.status, got.body, sent)
	}
	if got := call("server_logs", `{"service":"live"}`); got.status != 200 {
		t.Errorf("logs of the read grant's service: %d %s", got.status, got.body)
	}
	if got := call("server_restart", `{"service":"app/app-web"}`); got.status != 200 || !strings.Contains(sent, `"services":["app/app-web"]`) {
		t.Errorf("restart sent the services of a read grant: %d %s", got.status, sent)
	}
	if got := call("server_restart", `{"service":"live"}`); command != "" || !strings.Contains(string(got.body), "cover app/app-web, gone, live, later; level write covers only app/app-web, gone") || !strings.Contains(string(got.body), `"call":"call-1"`) {
		t.Errorf("restart of a service that is read only: %d %s", got.status, got.body)
	}
	for _, service := range []string{"revoked", "two", "foreign", "unnamed", "expired"} {
		if got := call("server_logs", `{"service":"`+service+`"}`); got.err != "not-granted" || command != "" {
			t.Errorf("logs of %s: %d %s", service, got.status, got.body)
		}
	}
	expires = new(time.Now().UnixMilli())
	if got := call("server_logs", `{"service":"app/app-web"}`); got.err != "not-granted" || command != "" || !strings.Contains(string(got.body), "ended on") {
		t.Errorf("logs of an ended grant: %d %s", got.status, got.body)
	}
	expires = nil
	many := make([]string, 100)
	for i := range many {
		many[i] = fmt.Sprintf("many-%d", i)
	}
	g.snapshot.Load().Connections["later"].Access.Services = many
	if got := call("server_state", `{}`); got.status != 200 || strings.Count(sent, "many-") != 97 || !strings.Contains(string(got.body), `"omitted":"only the first 100 services are listed; name one of these to read it: many-97, many-98, many-99"`) {
		t.Errorf("more services than one call takes: %d %s", got.status, got.body)
	}
	mu.Lock()
	silent = true
	mu.Unlock()
	if got := call("server_restart", `{"service":"app/app-web"}`); got.outcome != "unknown" || got.err != unconfirmed {
		t.Errorf("a lost answer: %s %q", got.outcome, got.err)
	}
}
