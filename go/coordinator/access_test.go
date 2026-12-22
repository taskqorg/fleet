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
		addr := fakeSSH(t, client.PublicKey(), server)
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
	})
}

// fakeSSH: an SSH server on loopback for one user key; exec answers "ran <command>".
func fakeSSH(t *testing.T, user ssh.PublicKey, host ssh.Signer) string {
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
					_, _ = ch.Write([]byte("ran " + string(r.Payload[4:]) + "\n"))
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
