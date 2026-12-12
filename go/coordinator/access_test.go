package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: the names Fleet derives for a project are names fleet-provision accepts, so a grant never fails on its
// own user names; risk: a long or odd project id makes a user the script refuses.
func TestAccessNamesMatchRecipes(t *testing.T) {
	script := string(fleetProvisionScript)
	pattern := func(name string) *regexp.Regexp {
		m := regexp.MustCompile(name + `='([^']*)'`).FindStringSubmatch(script)
		if m == nil {
			t.Fatalf("%s not found in fleet-provision.sh", name)
		}
		return regexp.MustCompile(m[1])
	}
	user, dbUser, label := pattern("P_USER"), pattern("P_DBUSER"), pattern("P_LABEL")
	for _, p := range []string{"dam", "cyprus-bz", "LBG2", "a-very-long-project-name-that-goes-on-and-on", "x_y.z"} {
		if u := accessOSUser(p); !user.MatchString(u) {
			t.Errorf("project %s: OS user %s refused by the script", p, u)
		}
		if u := accessDBUser(p, "grant:0123"); !dbUser.MatchString(u) || len(u) > 32 {
			t.Errorf("project %s: database user %s refused by the script or too long for MySQL", p, u)
		}
		if l := accessJumpLabel(p, "pds9"); !label.MatchString(l) {
			t.Errorf("project %s: jump label %s refused by the script", p, l)
		}
	}
	for _, c := range []struct{ project, database, level string }{{"cs", "cyprusbz", "write"}, {"a-very-long-project-name", "a_long_database_name", "read"}, {"x_y.z", "fleet", "write"}} {
		if g := accessGroupName(c.project, c.database, c.level); !dbUser.MatchString(g) || len(g) > 32 {
			t.Errorf("group role %s refused by the script or too long", g)
		}
	}
	if accessGroupName("cs", "cyprusbz", "write") != "fleet_cs_cyprusbz_write" || accessGroupName("cs", "cyprusbz", "read") == accessGroupName("cs", "cyprusbz", "write") {
		t.Errorf("group role names: %s", accessGroupName("cs", "cyprusbz", "write"))
	}
	if accessDBUser("dam", "grant:a") == accessDBUser("dam", "grant:b") {
		t.Error("two grants share a database user")
	}
}

// Requirement: a scope the recipes cannot apply is refused when asked, not after the owner approved it.
func TestAccessScopeCheck(t *testing.T) {
	db, star := "revilio", "*"
	for _, c := range []struct {
		kind  string
		scope contract.AccessScope
		ok    bool
	}{
		{"mysql", contract.AccessScope{Database: &db, Tables: []string{"project", "upload"}}, true},
		{"mysql", contract.AccessScope{Database: &db, Tables: []string{star}}, true},
		{"mysql", contract.AccessScope{Database: &db, Tables: []string{star, "upload"}}, false},
		{"mysql", contract.AccessScope{Database: &db, Tables: []string{"up load"}}, false},
		{"mysql", contract.AccessScope{Tables: []string{"upload"}}, false},
		{"files", contract.AccessScope{Paths: []string{"/home/revilio/revilio.com/web/uploads"}}, true},
		{"files", contract.AccessScope{Paths: []string{"/home/../etc"}}, false},
		{"files", contract.AccessScope{Paths: []string{"relative"}}, false},
		{"files", contract.AccessScope{Database: &db, Paths: []string{"/srv"}}, false},
		{"ssh", contract.AccessScope{}, false},
		{"postgres", contract.AccessScope{Database: new("fleet"), Tables: []string{star}, Exclude: []string{"host", "run_token"}}, true},
		{"postgres", contract.AccessScope{Database: new("fleet"), Tables: []string{"task", "session"}}, true},
		{"postgres", contract.AccessScope{Database: new("fleet"), Tables: []string{"task"}, Exclude: []string{"host"}}, false},
		{"postgres", contract.AccessScope{Database: new("fleet"), Tables: []string{star}, Exclude: []string{"Host"}}, false},
		{"postgres", contract.AccessScope{Database: new("fleet"), Tables: []string{"a\"b"}}, false},
		{"postgres", contract.AccessScope{Database: new("Fleet"), Tables: []string{star}}, false},
		{"mysql", contract.AccessScope{Database: &db, Tables: []string{star}, Exclude: []string{"x"}}, false},
		{"postgres", contract.AccessScope{Database: new("fleet"), Tables: []string{star}, Exclude: []string{star}}, false},
		{"postgres", contract.AccessScope{Database: new("fleet"), Tables: []string{star, "task"}}, false},
		{"postgres", contract.AccessScope{Database: new("cyprusbz"), Tables: []string{star}, AppRole: new("cyprusbz_app"), Exclude: []string{"sessions"}}, true},
		{"postgres", contract.AccessScope{Database: new("cyprusbz"), Tables: []string{"events"}, AppRole: new("cyprusbz_app")}, false},
		{"postgres", contract.AccessScope{Database: new("cyprusbz"), Tables: []string{star}, AppRole: new("postgres")}, false},
		{"postgres", contract.AccessScope{Database: new("cyprusbz"), Tables: []string{star}, AppRole: new("fleet_cs_x")}, false},
		{"postgres", contract.AccessScope{Database: new("cyprusbz"), Tables: []string{star}, AppRole: new("App")}, false},
		{"postgres", contract.AccessScope{Database: new("cyprusbz"), Tables: []string{star}, ReadOnly: []string{"email_sends"}}, false},
		{"mysql", contract.AccessScope{Database: &db, Tables: []string{star}, AppRole: new("app")}, false},
	} {
		if err := accessScopeCheck(c.kind, &c.scope); (err == nil) != c.ok {
			t.Errorf("%s %+v: err %v, want ok %v", c.kind, c.scope, err, c.ok)
		}
	}
}

// Requirement: the card states the exact grant: the OS user, the database user and statement, the paths, and that
// write is refused for read.
func TestAccessRecipeText(t *testing.T) {
	db := "revilio"
	g := accessGrant{}
	g.ID, g.ProjectID, g.ServerID, g.Kind, g.Level = "grant:1", "dam", "pds9", "mysql", "read"
	g.Scope = contract.AccessScope{Database: &db, Tables: []string{"project", "upload"}}
	text := strings.Join(accessRecipe(g, "jump"), "\n")
	for _, want := range []string{"On jump: user fleet-jump", "OS user fleet-dam", "GRANT SELECT ON revilio.project, revilio.upload", accessDBUser("dam", "grant:1"), "writing is refused"} {
		if !strings.Contains(text, want) {
			t.Errorf("recipe lacks %q:\n%s", want, text)
		}
	}
	g.ProjectID, g.ServerID, g.Kind = "fleet", "pds18", "postgres"
	g.Scope = contract.AccessScope{Database: new("fleet"), Tables: []string{"*"}, Exclude: []string{"host", "run_token"}}
	text = strings.Join(accessRecipe(g, ""), "\n")
	for _, want := range []string{"127.0.0.1:5432", "GRANT SELECT ON every table of fleet.public that exists at provisioning except host, run_token", "read-only by default", "writing is refused"} {
		if !strings.Contains(text, want) {
			t.Errorf("postgres recipe lacks %q:\n%s", want, text)
		}
	}
	if got := accessPGTables(g.Scope); got != "*,-host,-run_token" {
		t.Errorf("pg tables argument %q", got)
	}
	fleetProvisionTablesOK(t, accessPGTables(g.Scope))

	// A mirror grant: the level in words, the Closed set, migrations follow, then the roles.
	g.ProjectID, g.ServerID, g.Level = "cs", "pds20", "write"
	g.Scope = contract.AccessScope{Database: new("cyprusbz"), Tables: []string{"*"}, AppRole: new("cyprusbz_app"), Exclude: []string{"sessions", "auth_tokens"},
		Columns: []contract.AccessColumnRule{{Table: "app_users", Hide: []string{"password_hash"}}}, ReadOnly: []string{"email_sends"}}
	text = strings.Join(accessRecipe(g, ""), "\n")
	for _, want := range []string{"Read and change: what the application role cyprusbz_app may do with data in cyprusbz.public, minus Closed",
		"Closed (sign-in secrets): sessions, auth_tokens, app_users.password_hash", "New tables and functions from migrations follow the application role automatically (except Closed)",
		"group role fleet_cs_cyprusbz_write", "never of cyprusbz_app or the owner", "one row of a table with triggers is updated in a rolled-back transaction"} {
		if !strings.Contains(text, want) {
			t.Errorf("mirror recipe lacks %q:\n%s", want, text)
		}
	}
	if got := accessPGTables(g.Scope); got != "*,-sessions,-auth_tokens,%app_users:!password_hash" {
		t.Errorf("mirror rules %q (a stored readOnly list is ignored)", got)
	}
	if got := strings.Join(accessMirrorArgs(g), " "); got != "pg-group fleet_cs_cyprusbz_write cyprusbz cyprusbz_app *,-sessions,-auth_tokens,%app_users:!password_hash write" {
		t.Errorf("mirror args %q", got)
	}
	if accessGroupName("cs", "app_db", "write") == accessGroupName("cs", "app__db", "write") ||
		accessGroupName("cs-blue", "db", "write") == accessGroupName("cs", "blue_db", "write") {
		t.Error("distinct project databases share a group name")
	}
	g.Level = "read"
	if text = strings.Join(accessRecipe(g, ""), "\n"); !strings.Contains(text, "Read: what the application role") || strings.Contains(text, "Read and change") {
		t.Errorf("read mirror recipe:\n%s", text)
	}
	fleetProvisionTablesOK(t, accessPGTables(g.Scope))
}

// fleetProvisionTablesOK: fleet-provision's own check accepts a pg tables argument Fleet derives.
func fleetProvisionTablesOK(t *testing.T, tables string) {
	t.Helper()
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	if out, err := osexec.Command("bash", "fleet-provision.sh", "--check-tables", tables).CombinedOutput(); err != nil {
		t.Errorf("fleet-provision refuses the pg tables argument %q: %v %s", tables, err, out)
	}
}

// Requirement: personal-token configuration requires the connection's project grant.
// Execution tokens cannot use the personal-token path.
func TestAccessTokenAllowed(t *testing.T) {
	c := apiConnection{Name: "fleet-postgres", Provider: "project-postgres", Access: connAccess{Projects: []string{"fleet"}}}
	name := "mac-claude"
	run := mintRun{Personal: &name}
	owner := &Person{Email: "o@x", Owner: true}
	other := &Person{Email: "p@x"}
	other.Grants = append(other.Grants, struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}{"project", "dam"})
	if !accessTokenAllowed(&Request{person: owner}, c, run) {
		t.Error("the owner's personal token was refused")
	}
	if accessTokenAllowed(&Request{person: other}, c, run) {
		t.Error("a person without project fleet got its database")
	}
	if !accessTokenAllowed(&Request{person: owner, agent: "execution:1"}, c, run) {
		t.Error("the delegated grant was refused for existing personal-token configuration")
	}
	if accessTokenAllowed(&Request{person: other, agent: "execution:2"}, c, run) ||
		accessTokenAllowed(&Request{person: owner}, c, mintRun{}) {
		t.Error("an unrelated grant or an execution token passed the personal-token rule")
	}
	if accessTokenAllowed(&Request{person: owner}, apiConnection{Provider: "tavily", Access: c.Access}, run) {
		t.Error("the rule reached a non-access connection")
	}
}

// Requirement: fleet-provision's own argument checks pass (bash, the server's shell).
func TestFleetProvisionSelfTest(t *testing.T) {
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	out, err := osexec.Command("bash", "fleet-provision.sh", "--self-test").CombinedOutput()
	if err != nil {
		t.Fatalf("self-test: %v\n%s", err, out)
	}
}

// fakeSSH: an SSH server on loopback for one user key: exec answers "ran <command>"; the sftp subsystem answers a
// version packet; a direct-tcpip channel to anything answers a MySQL-like greeting.
func fakeSSH(t *testing.T, user ssh.PublicKey) (addr string, hostKey ssh.PublicKey) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if string(k.Marshal()) == string(user.Marshal()) {
			return nil, nil
		}
		return nil, io.EOF
	}}
	cfg.AddHostKey(signer)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					switch nc.ChannelType() {
					case "direct-tcpip":
						ch, _, _ := nc.Accept()
						if p := nc.ExtraData(); len(p) > 8 && strings.Contains(string(p), "127.0.0.1") && binary.BigEndian.Uint32(p[4+binary.BigEndian.Uint32(p):]) == 5432 {
							req := make([]byte, 8) // PostgreSQL: the SSL request, answered N
							_, _ = io.ReadFull(ch, req)
							_, _ = ch.Write([]byte("N"))
							ch.Close()
							continue
						}
						greeting := append([]byte{10}, []byte("8.0.40-fake\x00")...)
						head := make([]byte, 4)
						binary.LittleEndian.PutUint32(head, uint32(len(greeting)))
						head[3] = 0
						_, _ = ch.Write(append(head, greeting...))
						ch.Close()
					case "session":
						ch, in, _ := nc.Accept()
						go func() {
							for r := range in {
								switch r.Type {
								case "exec":
									_ = r.Reply(true, nil)
									cmd := string(r.Payload[4:])
									_, _ = ch.Write([]byte("ran " + cmd + "\n"))
									_ = ch.CloseWrite()
									_, _ = ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
									ch.Close()
								case "subsystem":
									_ = r.Reply(true, nil)
									buf := make([]byte, 9)
									_, _ = io.ReadFull(ch, buf)
									_, _ = ch.Write([]byte{0, 0, 0, 5, 2, 0, 0, 0, 3})
								default:
									_ = r.Reply(false, nil)
								}
							}
						}()
					default:
						_ = nc.Reject(ssh.UnknownChannelType, "no")
					}
				}
			}()
		}
	}()
	return l.Addr().String(), signer.PublicKey()
}

// Requirement: the provisioner learns a server's host key once and then refuses any other key; recipes run as the
// forced command reads them; the probes recognize an SFTP login and a forwarded MySQL greeting.
func TestAccessSSH(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	client, _ := ssh.NewSignerFromKey(priv)
	addr, hostKey := fakeSSH(t, client.PublicKey())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var learned string
	if _, err := accessDial(ctx, []accessHop{{ID: "fake", Address: addr}}, "root", client, &learned); err != errHostKeyLearned {
		t.Fatalf("learn: %v", err)
	}
	if want := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey))); learned != want {
		t.Fatalf("learned %q, want %q", learned, want)
	}
	if _, err := accessDial(ctx, []accessHop{{ID: "fake", Address: addr}}, "root", client, nil); err == nil {
		t.Fatal("a server without a pinned key was trusted")
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	otherSigner, _ := ssh.NewSignerFromKey(other)
	wrong := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(otherSigner.PublicKey())))
	if _, err := accessDial(ctx, []accessHop{{ID: "fake", Address: addr, HostKey: wrong}}, "root", client, nil); err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Fatalf("a changed host key was accepted: %v", err)
	}
	c, err := accessDial(ctx, []accessHop{{ID: "fake", Address: addr, HostKey: learned}}, "root", client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	out, err := accessRun(c, []string{"probe-files", "fleet-dam", "ro:/srv/x"}, "")
	if err != nil || out != "ran probe-files fleet-dam ro:/srv/x" {
		t.Fatalf("run: %q %v", out, err)
	}
	if err := accessProbeSFTP(c); err != nil {
		t.Fatalf("sftp probe: %v", err)
	}
	if v, err := accessProbeForward(c, "127.0.0.1:3306"); err != nil || v != "8.0.40-fake" {
		t.Fatalf("forward probe: %q %v", v, err)
	}
	if err := accessProbePostgres(c, "127.0.0.1:5432"); err != nil {
		t.Fatalf("postgres probe: %v", err)
	}
	if err := accessProbePostgres(c, "127.0.0.1:3306"); err == nil {
		t.Fatal("a MySQL greeting passed the postgres probe")
	}
}

// Requirement: every recipe the provisioner names is one fleet-provision dispatches.
func TestAccessRecipesKnown(t *testing.T) {
	script := string(fleetProvisionScript)
	for _, r := range []string{"version", "self-update", "os-user", "revoke-os-user", "mysql-user", "revoke-mysql", "probe-mysql", "probe-files", "jump-allow", "jump-deny", "mysql-databases", "pg-databases", "pg-user", "pg-group", "pg-member", "probe-pg", "revoke-pg"} {
		if !strings.Contains(script, "\n\t"+r+") ") {
			t.Errorf("fleet-provision does not dispatch %s", r)
		}
	}
	if accessEnrollCommand("KEY") == "" || fleetProvisionVersion(fleetProvisionScript) == "" {
		t.Error("enroll command or version missing")
	}
}

// Risk: a Tavily key out of plan credits (432) reads as a bad key to replace, or stays failing after a top-up.
func TestAccessCreditLimitAsksForTopUp(t *testing.T) {
	c := apiConnection{Name: "tavily", Provider: "tavily"}
	at := nowMs() - 2000
	keys := []connKey{{Fingerprint: "k1", State: "active", Problem: &keyProblem{Status: 432, Message: "plan limit", At: at}}}
	it := accessConnection(c, keys, db.AccessLastCallsRow{OkStartedAt: at - 1000}, nil, nil)
	if it.State != contract.AccessStateFailing || it.Next == nil || it.Next.Action != contract.AccessActionBilling || !strings.Contains(it.StateText, "credits") {
		t.Fatalf("credit limit: %+v %+v", it.State, it.Next)
	}
	it = accessConnection(c, keys, db.AccessLastCallsRow{OkStartedAt: at + 1000}, nil, nil)
	if it.State == contract.AccessStateFailing {
		t.Fatalf("a later success still fails: %s", it.StateText)
	}
}

// Requirement: a passing replacement restores access. Risk: an older disabled key masks the latest check.
func TestAccessConnectionAfterReplacingKey(t *testing.T) {
	c := apiConnection{Name: "gradus-gitlab", Provider: "gitlab"}
	old := connKey{Fingerprint: "old", State: "disabled", AddedAt: 1000, DisabledReason: strPtr("provider answered HTTP 401")}
	active := connKey{Fingerprint: "new", State: "active", AddedAt: 2000}
	problem := active
	problem.Problem = &keyProblem{Status: 403, At: nowMs()}
	passed := db.AccessLastCallsRow{LastID: "call:1", LastState: "succeeded", HealthState: "succeeded", LastStartedAt: 3000, OkStartedAt: 3000}
	failed := db.AccessLastCallsRow{LastID: "call:2", LastState: "failed", HealthState: "failed", LastStartedAt: 4000, OkStartedAt: 3000}
	for _, tc := range []struct {
		name string
		keys []connKey
		call db.AccessLastCallsRow
		want contract.AccessState
		text string
	}{
		{"replacement passed", []connKey{old, active}, passed, contract.AccessStateWorks, "Works"},
		{"replacement failed", []connKey{old, active}, failed, contract.AccessStateFailing, "Last health check failed: Fleet did not record why"},
		{"active key problem", []connKey{old, problem}, passed, contract.AccessStateFailing, "Key new: HTTP 403"},
		{"no active key", []connKey{old}, passed, contract.AccessStateNeedsKey, "No active key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			it := accessConnection(c, tc.keys, tc.call, nil, nil)
			if it.State != tc.want || it.StateText != tc.text || it.LastCheck == nil || it.LastCheck.Ok != (tc.call.LastState == "succeeded") {
				t.Fatalf("state %s (%s), check %+v", it.State, it.StateText, it.LastCheck)
			}
		})
	}
}

// Requirement: a project access connection reads its grant, never "Needs a key": ready works, a failed last call or a
// failed grant fails, a revoked grant takes no calls, and no grant at all says so.
func TestAccessGrantItem(t *testing.T) {
	c := apiConnection{Name: "fleet-postgres", Provider: "project-postgres", Access: connAccess{Projects: []string{"fleet"}}}
	g := accessGrant{}
	g.ServerID, g.Level, g.State = "pds18", "read", "ready"
	passed := db.AccessLastCallsRow{HealthState: "succeeded"}
	it := accessGrantItem(accessConnection(c, nil, passed, nil, nil), passed, g, true, false, true)
	if it.State != contract.AccessStateWorks || it.Kind != "grant" || it.Keys != nil || it.Next != nil || !strings.Contains(it.StateText, "pds18") {
		t.Fatalf("ready with passing check: %+v", it)
	}
	failed := db.AccessLastCallsRow{LastID: "call:1", LastState: "failed", LastStartedAt: 2, HealthState: "failed"}
	if it := accessGrantItem(accessConnection(c, nil, failed, nil, nil), failed, g, true, false, true); it.State != contract.AccessStateFailing {
		t.Fatalf("failed call: %+v", it)
	}
	g.State = "revoked"
	if it := accessGrantItem(accessConnection(c, nil, db.AccessLastCallsRow{}, nil, nil), db.AccessLastCallsRow{}, g, true, false, true); it.State != contract.AccessStatePaused {
		t.Fatalf("revoked: %+v", it)
	}
	if it := accessGrantItem(accessConnection(c, nil, db.AccessLastCallsRow{}, nil, nil), db.AccessLastCallsRow{}, accessGrant{}, false, false, true); it.State != contract.AccessStateFailing || it.Next != nil {
		t.Fatalf("no grant: %+v", it)
	}
	g.State = "ready"
	if it := accessGrantItem(accessConnection(c, nil, db.AccessLastCallsRow{}, nil, nil), db.AccessLastCallsRow{}, g, true, true, true); it.State != contract.AccessStatePaused {
		t.Fatalf("paused intake: %+v", it)
	}
}

// Requirement: each caller error leaves the prior health and owner action intact.
func TestAccessCallerFailuresDoNotChangeHealth(t *testing.T) {
	c := apiConnection{Name: "tavily", Provider: "tavily"}
	active := connKey{State: "active"}
	keyProblem := connKey{State: "active", Problem: &keyProblem{Status: 401, At: nowMs()}}
	for _, tc := range []struct {
		name, health, code string
		key                connKey
		state              contract.AccessState
		action             string
	}{
		{"passing", "succeeded", "", active, contract.AccessStateWorks, ""},
		{"no evidence", "", "", active, contract.AccessStateUnknown, "Check"},
		{"unreachable", "failed", "access-unreachable", active, contract.AccessStateFailing, "Check again"},
		{"database unavailable", "failed", "access-db-unavailable", active, contract.AccessStateFailing, "Check again"},
		{"upstream 503", "failed", "provider-503", active, contract.AccessStateFailing, "Check again"},
		{"timeout", "failed", "provider-timeout", active, contract.AccessStateFailing, "Check again"},
		{"billing", "failed", "provider-429", active, contract.AccessStateFailing, "Check billing"},
		{"unlisted", "failed", "new-code", active, contract.AccessStateFailing, "Check again"},
		{"bad key", "succeeded", "", keyProblem, contract.AccessStateFailing, "Replace the key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := db.AccessLastCallsRow{HealthState: tc.health, HealthCode: tc.code}
			keys := []connKey{tc.key}
			want := accessConnection(c, keys, call, nil, nil)
			if want.State != tc.state || (tc.action != "" && (want.Next == nil || want.Next.Label != tc.action)) {
				t.Fatalf("health: %s, action: %+v", want.State, want.Next)
			}
			if tc.code == "provider-429" && deref(want.Next.Url) != accessGuides[c.Provider].keyURL && deref(want.Next.Url) != accessGuides[c.Provider].billingURL {
				t.Fatalf("billing link: %v", want.Next.Url)
			}
			for _, code := range accessCallerCodes {
				call.LastID, call.LastState, call.LastCode = "caller", "failed", code
				call.LastCaller, call.RejectedToday, call.LastCallerFailure = "fixture-agent", 3, true
				got := accessConnection(c, keys, call, nil, nil)
				if got.State != want.State || got.StateText != want.StateText ||
					(got.Next == nil) != (want.Next == nil) || (got.Next != nil && got.Next.Label != want.Next.Label) ||
					got.LastCheck == nil || !strings.HasPrefix(deref(got.LastCheck.CallerRejection), "3 rejected calls today from fixture-agent (") {
					t.Errorf("%s changed health or lacks caller information: %+v", code, got)
				}
			}
		})
	}
}

// Requirement: every project access transport has a probe with arguments from its provider catalogue.
func TestAccessProbeCatalogue(t *testing.T) {
	for provider := range maps.Keys(gatewayProviders) {
		if isAccessProvider(provider) && accessGuides[provider].probe == "" {
			t.Errorf("%s is missing a probe", provider)
		}
	}
	for provider, guide := range accessGuides {
		if guide.probe == "" {
			continue
		}
		var catalogue struct {
			Tools map[string]struct {
				InputSchema struct {
					Required   []string
					Properties map[string]json.RawMessage
				}
			}
		}
		if err := json.Unmarshal(providerCatalogue[provider], &catalogue); err != nil {
			t.Errorf("%s: invalid catalogue: %v", provider, err)
			continue
		}
		tool, ok := catalogue.Tools[guide.probe]
		if !ok {
			t.Errorf("%s: probe %s not in provider catalogue", provider, guide.probe)
			continue
		}
		schema := tool.InputSchema
		var args map[string]json.RawMessage
		if err := json.Unmarshal(guide.probeArgs, &args); err != nil {
			t.Errorf("%s: invalid probe arguments: %v", provider, err)
			continue
		}
		for _, field := range schema.Required {
			if _, ok := args[field]; !ok {
				t.Errorf("%s: probe missing required argument %s", provider, field)
			}
		}
		for field := range args {
			if _, ok := schema.Properties[field]; !ok {
				t.Errorf("%s: probe argument %s is absent from the schema", provider, field)
			}
		}
	}
}

// Requirement: Check probes a ready grant through the gateway and returns an unready grant without calling it.
func TestAccessCheckProjectPostgres(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_SECRET_DIR", t.TempDir())
	dir := t.TempDir()
	t.Setenv("FLEET_GATEWAY_DIR", dir)
	spool := filepath.Join(dir, "state", "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at) VALUES ('probe-host', '127.0.0.1', 'ssh-ed25519 AAAA', now());
		INSERT INTO api_connection (id, name, provider, holder, payload)
		VALUES ('connection:probe-postgres', 'probe-postgres', 'project-postgres', 'owner@trial.test', '{"access":{"projects":["fleet"]},"intake":"all","tools":["sql_schema","sql_query"]}');
		INSERT INTO access_grant (id, project_id, server_id, kind, level, request_id, asked_by, state, payload)
		VALUES ('probe-grant', 'fleet', 'probe-host', 'postgres', 'read', 'probe', 'agent:worker', 'provisioning',
			'{"connection":"probe-postgres","scope":{"database":"probe","tables":["*"]}}');`)
	calls := make(chan string, 2)
	var unavailable atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "callFailureClasses": contract.CallFailureClassesVersion})
			return
		}
		if unavailable.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		calls <- r.URL.Path + " " + string(body)
		hash := secretHash(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		line := contract.CallLine{CallId: "probe-result", Connection: "probe-postgres", Tool: "sql_schema",
			TokenSha256: &hash, ExecutionId: new("fixture"), Outcome: contract.CallOutcomeOk, Status: 200, StartedAt: nowMs()}
		path := filepath.Join(spool, time.Now().UTC().Format("2006-01-02")+".jsonl")
		if err := os.WriteFile(path, append(jsonBytes(line), '\n'), 0o600); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Fleet-Call-Id", line.CallId)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"columns":[],"rows":[]}`))
	}))
	t.Cleanup(gateway.Close)
	t.Setenv("FLEET_GATEWAY_URL", gateway.URL)
	var reply contract.AccessCheckReply
	req := doc{"id": "connection:probe-postgres"}
	check := func() {
		e.opInto(t, "access_check", req, e.ownerHeaders(), &reply)
	}
	check()
	if reply.Item.State != contract.AccessStateUnknown || !strings.Contains(reply.Item.StateText, "provisioning") || len(calls) != 0 {
		t.Fatalf("unready grant was probed or lost its state: %+v", reply.Item)
	}
	lifecycleSQL(t, e, `UPDATE access_grant SET state='ready' WHERE id='probe-grant'`)
	check()
	select {
	case got := <-calls:
		if got != `/v1/call/probe-postgres/sql_schema {"maxRows":1}` {
			t.Fatalf("probe: %s", got)
		}
	default:
		t.Fatal("access_check did not call the gateway")
	}
	if reply.Item.State != contract.AccessStateWorks || reply.Item.LastCheck == nil || !reply.Item.LastCheck.Ok {
		t.Fatalf("the successful probe did not update health: %+v", reply.Item)
	}
	unavailable.Store(true)
	if status, body := e.callJSON(t, "POST", "/api/ops/access_check", req, e.ownerHeaders()); status != 502 {
		t.Fatalf("unreachable gateway returned %d (%v), want 502", status, body)
	}
}

// Requirement: only live confirmation enables split call health, and old SQL refusals stay ambiguous after activation.
func TestAccessGatewayFailureClassesActivation(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO access_server (id, address, host_key, enrolled_at)
		VALUES ('split-host', '127.0.0.1', 'ssh-ed25519 AAAA', now());
		INSERT INTO api_connection (id, name, provider, holder, payload)
		SELECT 'connection:' || name, name, 'project-postgres', 'owner@trial.test',
			'{"access":{"projects":["fleet"]},"intake":"all","tools":["sql_schema","sql_query"]}'
		FROM unnest(ARRAY['split-query', 'legacy-query', 'no-calls']) name;
		INSERT INTO access_grant (id, project_id, server_id, kind, level, request_id, asked_by, state, payload)
		SELECT name, 'fleet', 'split-host', 'postgres', 'read', name, 'agent:worker', 'ready',
			jsonb_build_object('connection', name, 'scope', '{"database":"probe","tables":["*"]}'::jsonb)
		FROM unnest(ARRAY['split-query', 'legacy-query', 'no-calls']) name;`)
	lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, project_id, started_at, data, observation, config_ref)
		SELECT name || '-ok', 'tool_run', 'succeeded', 'fleet', now()-interval '2 seconds',
			jsonb_build_object('connection', name, 'tool', 'sql_query', 'startedAt', $1::bigint-2000), 'confirmed', '{}'
		FROM unnest(ARRAY['split-query', 'legacy-query']) name;`, nowMs())
	lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, project_id, started_at, data, observation, config_ref)
		SELECT name || '-failed', 'tool_run', 'failed', 'fleet', now(),
			jsonb_build_object('connection', name, 'tool', 'sql_query', 'startedAt', $1::bigint, 'errorCode', 'query-refused')
			|| CASE name WHEN 'split-query' THEN jsonb_build_object('callFailureClasses', $2::bigint) ELSE '{}'::jsonb END,
			'confirmed', '{}'
		FROM unnest(ARRAY['split-query', 'legacy-query']) name;`, nowMs(), contract.CallFailureClassesVersion)

	var capability atomic.Int64
	var gatewayErrors atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("unexpected gateway call: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if gatewayErrors.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		health := doc{"status": "ok", "version": "fixture"}
		if v := capability.Load(); v != 0 {
			health["callFailureClasses"] = v
		}
		json.NewEncoder(w).Encode(health)
	}))
	defer gateway.Close()
	t.Setenv("FLEET_GATEWAY_URL", gateway.URL)

	assert := func(split bool) {
		t.Helper()
		var status contract.AccessStatusReply
		e.opInto(t, "access_status", doc{}, e.ownerHeaders(), &status)
		byName := map[string]contract.AccessItem{}
		for _, item := range status.Items {
			byName[item.Name] = item
		}
		legacy := byName["legacy-query"]
		if legacy.State != contract.AccessStateFailing || legacy.LastCheck == nil ||
			legacy.LastCheck.CallerRejection != nil || !strings.Contains(legacy.StateText, "did not distinguish") {
			t.Fatalf("legacy query refusal was reclassified: %+v", legacy)
		}
		current, noCalls := byName["split-query"], byName["no-calls"]
		if split {
			if current.State != contract.AccessStateWorks || current.LastCheck == nil || current.LastCheck.CallerRejection == nil ||
				current.Guide.CheckUnavailable != nil || noCalls.State != contract.AccessStateUnknown {
				t.Fatalf("confirmed gateway did not activate the new health rules: %+v, %+v", current, noCalls)
			}
		} else {
			if current.State != contract.AccessStateFailing || current.LastCheck == nil || current.LastCheck.CallerRejection != nil ||
				current.Guide.CheckUnavailable == nil || noCalls.State != contract.AccessStateWorks {
				t.Fatalf("unconfirmed gateway did not preserve previous health rules: %+v, %+v", current, noCalls)
			}
			var check contract.AccessCheckReply
			e.opInto(t, "access_check", doc{"id": "connection:split-query"}, e.ownerHeaders(), &check)
			if check.Item.Guide.CheckUnavailable == nil {
				t.Fatalf("unconfirmed gateway offered a project probe: %+v", check)
			}
		}
	}
	assert(false) // legacy gateway
	capability.Store(contract.CallFailureClassesVersion)
	assert(true)
	gatewayErrors.Store(true)
	assert(false) // lost confirmation after activation
	gatewayErrors.Store(false)
	capability.Store(contract.CallFailureClassesVersion + 1)
	assert(false) // an unknown version does not establish compatibility
	capability.Store(contract.CallFailureClassesVersion)
	assert(true)
	gateway.Close()
	assert(false) // unreachable after a confirmed reply
}

func TestAccessGatewayProbePrecedesHostAgentAuthority(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, run, command = "access-host", "access-run", "access-command"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO execution (id, kind, state, host_id, project_id, directed_by, data)
		VALUES ($1, 'agent_run', 'running', $2, 'fleet', $3, '{}')`, run, host, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO command (id, execution_id, host_id, project_id, kind, status, payload)
		VALUES ($1, $2, $3, 'fleet', 'start', 'started', '{}')`, command, run, host)
	var revoke atomic.Bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if revoke.Load() {
			if _, err := e.ownerStore.pool.Exec(r.Context(), `UPDATE command SET execution_id = NULL WHERE id = $1`, command); err != nil {
				t.Errorf("revoke command authority: %v", err)
			}
		}
		json.NewEncoder(w).Encode(doc{"status": "ok", "callFailureClasses": contract.CallFailureClassesVersion})
	}))
	defer gateway.Close()
	t.Setenv("FLEET_GATEWAY_URL", gateway.URL)
	call := func() (int, doc) {
		return e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: host, CommandId: command, ExecutionId: ptr(run),
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": "access_status", "arguments": doc{}}}),
		}, headers)
	}
	if code, body := call(); code != 200 || !strings.Contains(string(jsonBytes(body)), `"items\"`) {
		t.Fatalf("authorized Access status: %d %v", code, body)
	}
	revoke.Store(true)
	if code, body := call(); code != 403 || !strings.Contains(string(jsonBytes(body)), "Command rejected") {
		t.Fatalf("revoked Access status: %d %v", code, body)
	}
}
