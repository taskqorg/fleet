// The provisioner's SSH work for one grant (docs/designs/fleet-project-access.md#recipes), run by the access-work
// queue's call outside any transaction: the recipes as root through the provisioner key, then the probes, the last of
// them a login as the project's OS user over the path agents use. Its outcome carries no credential value.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"golang.org/x/crypto/ssh"

	"fleet/projectdb"
)

// accessPlan: one grant's work and everything it needs from the database.
type accessPlan struct {
	Op                                    string
	Grant                                 accessGrant
	Hops                                  []accessHop
	OSUser, DBUser, KeyName, PasswordName string
	Paths                                 []string // the OS user's mounts after this run (the project's live files grants)
	Others                                int      // the project's other live grants on this server
}

// accessOutcome: what a run did; Error is empty when it worked.
type accessOutcome struct {
	Op         string // the work that ran: the row may name newer work by the time it is recorded
	Steps      []string
	Error      string
	Credential string
	Projects   []youtrackGrantProject // a YouTrack grant's named projects, resolved
	Gone       bool                   // a cause a retry cannot fix (YouTrack): the grant fails instead of waiting
	Given      *accessGivenTables     // a new record of the tables of a PostgreSQL grant on "*"
}

func (p accessPlan) apply(ctx context.Context) any {
	ctx, cancel := context.WithTimeout(ctx, accessCallBudget)
	defer cancel()
	return p.run(ctx)
}

func (p accessPlan) run(ctx context.Context) (out accessOutcome) {
	out.Op = p.Op
	failed := func(err error) accessOutcome { out.Error = err.Error(); return out }
	if p.Grant.Kind == "server" {
		if p.Op == "revoke" { // nothing on the server is the grant's own; the gateway stops serving it
			return out
		}
		var err error
		if out.Steps, out.Credential, err = p.serverCheck(ctx); err != nil {
			return failed(err)
		}
		return out
	}
	prov, err := accessKey("provisioner")
	if err != nil {
		return failed(err)
	}
	proj, err := accessKey(p.KeyName)
	if err != nil {
		return failed(err)
	}
	body, fingerprint := accessPublic(proj)
	g := p.Grant
	target := p.Hops[len(p.Hops)-1]
	label := accessJumpLabel(g.ProjectID, g.ServerID)
	// onVia runs a recipe on the jump server, when there is one.
	onVia := func(args ...string) error {
		if len(p.Hops) < 2 {
			return nil
		}
		c, err := accessDial(ctx, p.Hops[:1], "root", prov, nil)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = accessRun(c, args, "")
		if err == nil {
			out.Steps = append(out.Steps, p.Hops[0].ID+": "+args[0]+" "+label)
		}
		return err
	}
	c, err := accessDial(ctx, p.Hops, "root", prov, nil)
	if err != nil {
		return failed(err)
	}
	defer c.Close()
	run := func(stdin string, args ...string) error {
		text, err := accessRun(c, args, stdin)
		if err != nil && noAnswerText(text) { // the recipe's own line comes last: the database client's error is above it
			err = fmt.Errorf("no answer: %w", err)
		}
		if err == nil {
			for _, line := range strings.Split(text, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					out.Steps = append(out.Steps, target.ID+": "+line)
				}
			}
		}
		return err
	}
	paths := "-"
	if len(p.Paths) > 0 {
		paths = strings.Join(p.Paths, ",")
	}
	password := ""
	if g.Kind == "mysql" || g.Kind == "postgres" {
		if password, err = accessSecret(p.PasswordName); err != nil {
			return failed(err)
		}
	}
	if p.Op == "revoke" {
		if g.Kind == "mysql" || g.Kind == "postgres" {
			args := []string{"revoke-mysql", p.DBUser}
			if g.Kind == "postgres" {
				args = []string{"revoke-pg", p.DBUser, deref(g.Scope.Database)}
			}
			if err := run("", args...); err != nil {
				return failed(err)
			}
			if err := accessForget(p.PasswordName); err != nil {
				return failed(err)
			}
		}
		if p.Others > 0 {
			if err := run("", "os-user", p.OSUser, body, paths); err != nil {
				return failed(err)
			}
			return out
		}
		if err := run("", "revoke-os-user", p.OSUser); err != nil {
			return failed(err)
		}
		if err := onVia("jump-deny", label); err != nil {
			return failed(err)
		}
		if err := accessForget(p.KeyName); err != nil {
			return failed(err)
		}
		return out
	}
	if p.Op == "provision" {
		if err := onVia("jump-allow", label, body, target.hostPort()); err != nil {
			return failed(err)
		}
		if err := run("", "os-user", p.OSUser, body, paths); err != nil {
			return failed(err)
		}
		out.Credential = fingerprint
		if g.Kind == "mysql" {
			if err := run(password+"\n", "mysql-user", p.DBUser, deref(g.Scope.Database), strings.Join(g.Scope.Tables, ","), g.Level); err != nil {
				return failed(err)
			}
			out.Credential += " " + accessSecretFingerprint(password)
		}
		if g.Kind == "postgres" {
			if err := run(password+"\n", "pg-user", p.DBUser, deref(g.Scope.Database), accessPGTables(g.Scope), g.Level); err != nil {
				return failed(err)
			}
			out.Credential += " " + accessSecretFingerprint(password)
		}
	}
	// Probes: as root for the grant's level, then a login as the OS user over the agents' path.
	switch g.Kind {
	case "mysql":
		for _, table := range g.Scope.Tables {
			if err := run(password+"\n", "probe-mysql", p.DBUser, deref(g.Scope.Database), table, g.Level); err != nil {
				return failed(err)
			}
		}
	case "postgres":
		// Every table Fleet gave is read, before the recipe: it reads one only and names none when all are lost.
		if err := p.pgTables(ctx, proj, password, &out); err != nil {
			return failed(err)
		}
		if err := run(password+"\n", "probe-pg", p.DBUser, deref(g.Scope.Database), accessPGTables(g.Scope), g.Level); err != nil {
			return failed(err)
		}
	case "files":
		for _, item := range accessPathItems(g.Level, g.Scope) {
			// A probe only reads: the recipe's write test (ro) creates and deletes a file, which provisioning alone does.
			if p.Op == "probe" {
				item = "rw" + strings.TrimPrefix(strings.TrimPrefix(item, "ro"), "rw")
			}
			if err := run("", "probe-files", p.OSUser, item); err != nil {
				return failed(err)
			}
		}
	}
	uc, err := accessDial(ctx, p.Hops, p.OSUser, proj, nil)
	if err != nil {
		return failed(err)
	}
	defer uc.Close()
	switch g.Kind {
	case "mysql":
		v, err := accessProbeForward(uc, "127.0.0.1:3306")
		if err != nil {
			return failed(err)
		}
		out.Steps = append(out.Steps, p.OSUser+" login forwards to MySQL "+v)
	case "postgres":
		if err := accessProbePostgres(uc, "127.0.0.1:5432"); err != nil {
			return failed(err)
		}
		out.Steps = append(out.Steps, p.OSUser+" login forwards to PostgreSQL")
	case "files":
		if err := accessProbeSFTP(uc); err != nil {
			return failed(err)
		}
		out.Steps = append(out.Steps, p.OSUser+" login opens SFTP")
	}
	return out
}

// pgTables reads the tables of a PostgreSQL grant: its named list, or for "*" the list recorded when the rights were
// given. Giving them records the list anew; a check of a grant without one records what is readable then, and says so.
func (p accessPlan) pgTables(ctx context.Context, proj ssh.Signer, password string, out *accessOutcome) error {
	g := p.Grant
	given, record := g.Scope.Tables, false
	if strings.HasPrefix(accessPGTables(g.Scope), "*") {
		given, record = nil, p.Op == "provision" || g.GivenTables == nil
		if !record {
			given = append([]string{}, g.GivenTables.Tables...)
		}
	}
	c, err := accessDial(ctx, p.Hops, p.OSUser, proj, nil)
	if err != nil {
		return err
	}
	defer c.Close()
	dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
		return c.client.DialContext(ctx, "tcp", addr)
	}
	tables, refused, err := projectdb.Tables(ctx, dial, p.DBUser, password, deref(g.Scope.Database), given)
	if err != nil {
		return err
	}
	if len(refused) > 0 {
		return errors.New(tablesRefused + strings.Join(refused, ", "))
	}
	switch {
	case !record:
		out.Steps = append(out.Steps, fmt.Sprintf("read %d given tables", len(tables)))
	case p.Op == "provision":
		out.Given = &accessGivenTables{Tables: tables}
		out.Steps = append(out.Steps, fmt.Sprintf("recorded the %d tables given", len(tables)))
	default:
		out.Given = &accessGivenTables{Tables: tables, ByCheck: true}
		out.Steps = append(out.Steps, fmt.Sprintf("no list of the tables given yet: recorded the %d tables readable now; an earlier loss is not known", len(tables)))
	}
	return nil
}
