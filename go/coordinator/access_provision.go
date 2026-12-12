// The provisioner's SSH work for one grant (docs/designs/fleet-project-access.md#recipes), run by the access-work
// queue's call outside any transaction: the recipes as root through the provisioner key, then the probes, the last of
// them a login as the project's OS user over the path agents use. Its outcome carries no credential value.
package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
}

func (p accessPlan) apply(ctx context.Context) any {
	ctx, cancel := context.WithTimeout(ctx, accessCallBudget)
	defer cancel()
	return p.run(ctx)
}

func (p accessPlan) run(ctx context.Context) (out accessOutcome) {
	out.Op = p.Op
	failed := func(err error) accessOutcome { out.Error = err.Error(); return out }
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
				if group := accessGroupRole(g); group != "" {
					args = append(args, group) // the group goes with its last member
				}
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
			if group := accessGroupRole(g); group != "" {
				// The mirror of the application role into the group, then the login role as its member.
				if err := run("", accessMirrorArgs(g)...); err != nil {
					return failed(err)
				}
				if err := run(password+"\n", "pg-member", p.DBUser, deref(g.Scope.Database), group, g.Level); err != nil {
					return failed(err)
				}
			} else if err := run(password+"\n", "pg-user", p.DBUser, deref(g.Scope.Database), accessPGTables(g.Scope), g.Level); err != nil {
				return failed(err)
			}
			out.Credential += " " + accessSecretFingerprint(password)
		}
	} else if group := accessGroupRole(g); group != "" {
		// A probe mirrors again first, so objects a migration added follow the application role.
		if err := run("", append(accessMirrorArgs(g), p.DBUser)...); err != nil {
			return failed(err)
		}
	}
	// Probes: as root for the grant's level, then a login as the OS user over the agents' path.
	switch g.Kind {
	case "mysql":
		if err := run(password+"\n", "probe-mysql", p.DBUser, deref(g.Scope.Database), g.Scope.Tables[0], g.Level); err != nil {
			return failed(err)
		}
	case "postgres":
		args := []string{"probe-pg", p.DBUser, deref(g.Scope.Database), accessPGTables(g.Scope), g.Level}
		if group := accessGroupRole(g); group != "" {
			args = append(args, group)
		}
		if err := run(password+"\n", args...); err != nil {
			return failed(err)
		}
	case "files":
		for _, item := range accessPathItems(g.Level, g.Scope) {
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

// accessMirrorArgs: the pg-group recipe of a grant that mirrors the application role.
func accessMirrorArgs(g accessGrant) []string {
	return []string{"pg-group", accessGroupRole(g), deref(g.Scope.Database), deref(g.Scope.AppRole), accessPGTables(g.Scope), g.Level}
}

// accessMirrorNow mirrors the application role into grant g's group again, outside any transaction (the self-heal of a
// refused write), and answers the recipe's lines (drift and summary). A variable so tests stand in for the server.
var (
	errAccessClosedPublic    = errors.New("PUBLIC exposes a Closed object")
	errAccessClosedRelation  = errors.New("denied relation is Closed")
	errAccessMirrorInspected = errors.New("relation is outside Closed and the mirror is rate-limited")
)

var accessMirrorNow = func(ctx context.Context, g accessGrant, hops []accessHop, relation string, inspect bool) (string, error) {
	prov, err := accessKey("provisioner")
	if err != nil {
		return "", err
	}
	c, err := accessDial(ctx, hops, "root", prov, nil)
	if err != nil {
		return "", err
	}
	defer c.Close()
	args := append(accessMirrorArgs(g), accessDBUser(g.ProjectID, g.ID))
	if relation != "" {
		if inspect {
			relation = "?" + relation
		}
		args = append(args, relation)
	}
	out, err := accessRun(c, args, "")
	if err != nil {
		for _, line := range strings.Split(out, "\n") {
			switch {
			case strings.HasPrefix(line, "ERROR:  FL001: "):
				return out, fmt.Errorf("%w: %s", errAccessClosedPublic, strings.TrimPrefix(line, "ERROR:  FL001: "))
			case strings.HasPrefix(line, "ERROR:  FL002: "):
				return out, errAccessClosedRelation
			case strings.HasPrefix(line, "ERROR:  FL003: "):
				return out, errAccessMirrorInspected
			}
		}
	}
	return out, err
}
