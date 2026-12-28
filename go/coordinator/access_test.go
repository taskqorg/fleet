package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	osexec "os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"fleet/contract"
)

// Requirement: docs/designs/fleet-project-access.md: only a granted person or project reaches a production server, and
// only the granted tables and paths. Risk: a scope that escapes its argument, a token of another project or person, or
// a changed host key gives access to a production server or its database.
func TestProductionAccessGrants(t *testing.T) {
	t.Run("scope", func(t *testing.T) {
		db := ptr("app")
		for _, c := range []struct {
			kind  string
			scope contract.AccessScope
			ok    bool
		}{
			{"mysql", contract.AccessScope{Database: db, Tables: []string{"project", "upload"}}, true},
			{"mysql", contract.AccessScope{Database: db, Tables: []string{"up load"}}, false},
			{"mysql", contract.AccessScope{Database: db, Tables: []string{"*", "upload"}}, false},
			{"mysql", contract.AccessScope{Database: db, Tables: []string{"*"}, Exclude: []string{"x"}}, false}, // the recipe would ignore it
			{"postgres", contract.AccessScope{Database: db, Tables: []string{"*"}, Exclude: []string{"host", "run_token"}}, true},
			{"postgres", contract.AccessScope{Database: db, Tables: []string{"task"}, Exclude: []string{"host"}}, false},
			{"postgres", contract.AccessScope{Database: db, Tables: []string{"*"}, Exclude: []string{"Host"}}, false},
			{"postgres", contract.AccessScope{Database: db, Tables: []string{`a"b`}}, false},
			{"files", contract.AccessScope{Paths: []string{"/home/app/web/uploads"}}, true},
			{"files", contract.AccessScope{Paths: []string{"/home/../etc"}}, false},
			{"files", contract.AccessScope{Paths: []string{"relative"}}, false},
			{"server", contract.AccessScope{Services: []string{"caddy", "app/app-web", "lead@demo"}}, true},
			{"server", contract.AccessScope{Services: []string{"*"}}, true},
			{"server", contract.AccessScope{Services: []string{"*", "caddy"}}, false},
			{"server", contract.AccessScope{Services: []string{"app/../caddy"}}, false},
			{"server", contract.AccessScope{Services: []string{"-caddy"}}, false},
			{"server", contract.AccessScope{Services: []string{"caddy"}, Paths: []string{"/etc"}}, false},
			{"server", contract.AccessScope{}, false},
			{"ssh", contract.AccessScope{}, false},
		} {
			if err := accessScopeCheck(c.kind, &c.scope); (err == nil) != c.ok {
				t.Errorf("%s %+v: err %v, want ok %v", c.kind, c.scope, err, c.ok)
			}
		}
	})

	t.Run("provisioning script", func(t *testing.T) {
		tables := accessPGTables(contract.AccessScope{Database: ptr("app"), Tables: []string{"*"}, Exclude: []string{"host", "run_token"}})
		if tables != "*,-host,-run_token" {
			t.Fatalf("the excluded tables do not reach the script: %q", tables)
		}
		for _, args := range [][]string{{"--check-tables", tables}, {"--self-test"}} {
			if out, err := osexec.Command("bash", append([]string{"fleet-provision.sh"}, args...)...).CombinedOutput(); err != nil {
				t.Errorf("fleet-provision %v: %v\n%s", args, err, out)
			}
		}
		if out, err := osexec.Command("python3", "-I", "fleet-commands.py", "--self-test").CombinedOutput(); err != nil {
			t.Errorf("fleet-commands --self-test: %v\n%s", err, out)
		}
	})

	t.Run("server commands of outside agents", func(t *testing.T) {
		p := agentHubProject{ID: "app", Servers: []hubServerGrant{
			{ID: "g1", Server: "one", Connection: "app-server", Services: []string{"app/app-web"}},
			{ID: "g2", Server: "two", Connection: "app-two-server", Services: []string{"caddy"}, Write: true},
			{ID: "g3", Server: "both", Connection: "app-both-server", Services: []string{"live", "dev"}},
			{ID: "g4", Server: "both", Connection: "app-both-server-write", Services: []string{"dev"}, Write: true}}}
		for _, c := range []struct{ server, service, grant string }{
			{"one", "app/app-web", "g1"}, {"two", "", "g2"}, {"", "caddy", ""}, {"three", "caddy", ""}, {"one", "change", ""}, {"two", "change", "g2"}, {"both", "live", "g3"}, {"both", "change", "g4"},
		} {
			got := ""
			if g, _, _ := hubServerPick(p, c.server, c.service, c.service == "change"); g != nil {
				got = g.ID
			}
			if got != c.grant {
				t.Errorf("server %q, service %q: grant %q, want %q", c.server, c.service, got, c.grant)
			}
		}
		var names []string
		for _, tool := range listHubServerTools([]agentHubProject{p, {ID: "bare"}}) {
			names = append(names, tool.Name)
			if s := string(tool.InputSchema); !strings.Contains(s, `"app"`) || strings.Contains(s, "bare") {
				t.Errorf("%s offers the wrong projects: %s", tool.Name, s)
			}
			if tool.Name == "server_state" {
				if !strings.Contains(tool.Description, "service omitted") || !strings.Contains(tool.Description, "exact returned service ID") {
					t.Errorf("server_state description does not guide omitting service first: %s", tool.Description)
				}
				if s := string(tool.InputSchema); !strings.Contains(s, "omit service") || !strings.Contains(s, "exact returned ID") {
					t.Errorf("server_state schema does not guide omitting service first: %s", s)
				}
			}
		}
		if instr := string(gatewayProviders[serverCommandsProvider].Rest["instructions"]); !strings.Contains(instr, "service omitted") || !strings.Contains(instr, "exact returned ID") {
			t.Errorf("project-server instructions do not guide omitting service first: %s", instr)
		}
		if got := strings.Join(names, " "); got != "server_logs server_release server_restart server_state server_timers" { // no whole-host grant, no server_host
			t.Errorf("offered %q", got)
		}
	})

	t.Run("personal token", func(t *testing.T) {
		c := apiConnection{Name: "app-postgres", Provider: "project-postgres", Access: connAccess{Projects: []string{"app"}}}
		run := mintRun{Personal: ptr("invented-token")}
		owner := &Person{Email: "owner@trial.test", Owner: true}
		other := &Person{Email: "other@trial.test", Grants: []personGrant{{Kind: "project", ID: "elsewhere"}}}
		if !accessTokenAllowed(&Request{person: owner}, c, run) {
			t.Error("the owner's personal token was refused")
		}
		if accessTokenAllowed(&Request{person: other}, c, run) {
			t.Error("a person without the project got its database")
		}
		if accessTokenAllowed(&Request{person: owner}, c, mintRun{}) {
			t.Error("an execution token passed as a personal token")
		}
	})

	t.Run("audience", func(t *testing.T) {
		g := accessGrant{accessGrantPayload: accessGrantPayload{People: []string{"MEMBER@trial.test"}, Groups: []string{"team"}}}
		for _, c := range []struct {
			name string
			p    Person
			want bool
		}{
			{"named person", Person{Email: "member@trial.test"}, true},
			{"group member", Person{Email: "x@trial.test", Groups: []contract.PersonGroupSummary{{Id: "team"}}}, true},
			{"another group of the same name", Person{Email: "x@trial.test", Groups: []contract.PersonGroupSummary{{Id: "other", Name: "team"}}}, false},
			{"project member who is not named", Person{Email: "x@trial.test", Grants: []personGrant{{Kind: "project", ID: "app"}}}, false},
		} {
			if got := grantAudienceAllows(g, &c.p); got != c.want {
				t.Errorf("%s: allowed %v, want %v", c.name, got, c.want)
			}
		}
	})

	// The provisioner learns a server's host key once and then refuses any other key.
	t.Run("host key", func(t *testing.T) {
		key := func() ssh.Signer {
			_, priv, _ := ed25519.GenerateKey(rand.Reader)
			s, _ := ssh.NewSignerFromKey(priv)
			return s
		}
		client, server := key(), key()
		addr := fakeSSH(t, client.PublicKey(), server, func(command string) string { return "ran " + command })
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		dial := func(pinned string, learned *string) (*accessConn, error) {
			return accessDial(ctx, []accessHop{{ID: "fake", Address: addr, HostKey: pinned}}, "root", client, learned)
		}
		text := func(s ssh.Signer) string { return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey()))) }
		var learned string
		if _, err := dial("", &learned); err != errHostKeyLearned || learned != text(server) {
			t.Fatalf("learned %q, %v", learned, err)
		}
		if _, err := dial("", nil); err == nil {
			t.Fatal("a server without a pinned key was trusted")
		}
		if _, err := dial(text(key()), nil); err == nil || !strings.Contains(err.Error(), "pinned") {
			t.Fatalf("a changed host key was accepted: %v", err)
		}
		c, err := dial(learned, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if out, err := accessRun(c, []string{"probe-files", "app", "ro:/srv/x"}, ""); err != nil || out != "ran probe-files app ro:/srv/x" {
			t.Fatalf("run on the pinned server: %q %v", out, err)
		}

		// A server grant becomes ready only when its command login answers and the server knows every service.
		t.Setenv("FLEET_SECRET_DIR", t.TempDir())
		command, err := accessKey(serverCommandsKey("one"))
		if err != nil {
			t.Fatal(err)
		}
		state, level := `{"services":[{"service":"caddy","state":"running"}]}`, "read"
		commands := fakeSSH(t, command.PublicKey(), server, func(name string) string {
			if name == "version" {
				return `{"version":1}`
			}
			return state
		})
		check := func(address string) error {
			var g accessGrant
			g.ServerID, g.Kind, g.Scope.Services = "one", "server", []string{"caddy"}
			g.Level = level
			_, _, err := accessPlan{Hops: []accessHop{{ID: "one", Address: address, HostKey: learned}}, Grant: g}.serverCheck(ctx)
			return err
		}
		if err := check(commands); err != nil {
			t.Fatalf("an installed server: %v", err)
		}
		state = `{"services":[{"service":"caddy","state":"unknown"}]}`
		if err := check(commands); err == nil || !strings.Contains(err.Error(), "no service caddy") {
			t.Fatalf("an unknown service: %v", err)
		}
		state, level = `{"services":[{"service":"caddy","state":"running"}]}`, "write"
		if err := check(commands); err == nil || !strings.Contains(err.Error(), "--change caddy") {
			t.Fatalf("a write grant the server does not allow: %v", err)
		}
		if err := check(addr); err == nil || !strings.Contains(err.Error(), "fleet-commands install") {
			t.Fatalf("a server without the installation: %v", err)
		}
	})
}

// fakeSSH: an SSH server on loopback for one user key; exec answers answer(<command>).
func fakeSSH(t *testing.T, user ssh.PublicKey, host ssh.Signer, answer func(string) string) string {
	t.Helper()
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if string(k.Marshal()) == string(user.Marshal()) {
			return nil, nil
		}
		return nil, io.EOF
	}}
	cfg.AddHostKey(host)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	serve := func(c net.Conn) {
		_, chans, reqs, err := ssh.NewServerConn(c, cfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			ch, in, err := nc.Accept()
			if err != nil {
				return
			}
			for r := range in {
				_ = r.Reply(r.Type == "exec", nil)
				if r.Type == "exec" {
					_, _ = io.Copy(io.Discard, ch) // a caller's input ends before the answer
					_, _ = ch.Write([]byte(answer(string(r.Payload[4:])) + "\n"))
					_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
					ch.Close()
				}
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return l.Addr().String()
}
