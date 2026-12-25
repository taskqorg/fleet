// The provisioner's queue on the work kit (docs/designs/fleet-standard.md S6, docs/designs/fleet-project-access.md):
// one access_work row per grant with pending work (provision, probe or revoke). The step reads the grant, its server
// and the project's other live grants on that server, leaves the SSH work (accessPlan.apply, access_provision.go) as its
// call and records the outcome: the probe, the credential's fingerprint and the grant's next state. Every recipe is
// idempotent, so a crash between the call and its record only repeats work. Claims run one at a time (Workers 1): a
// project's grants on one server share its OS user, and their recipes must not interleave.
package main

import (
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

// youtrackGrantRetry: how long an approved YouTrack grant waits on a fixable cause before it is tried again.
const youtrackGrantRetry = 5 * time.Minute

func init() {
	kitRegister(&kitQueue{Name: "access-work", Period: 2 * time.Second, Limit: 4, Workers: 1, Due: accessWorkDue, Step: accessWorkStep,
		Retry: kitRetry{Table: "access_work", Key: "grant_id", Guard: `access_work.attempts=$5::int`, Class: func(error) string { return "access_work_failed" }}})
}

func accessWorkDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rs, err := q.db().AccessWorkDue(q.ctx(), db.AccessWorkDueParams{Now: now, Lim: int32(limit)})
	out := make([]*kitClaim, 0, len(rs))
	for _, r := range rs {
		out = append(out, &kitClaim{Key: r.GrantID, Attempts: int(r.Attempts), Guard: []any{r.Attempts}})
	}
	return out, err
}

func accessWorkStep(q *Request, now time.Time, c *kitClaim) error {
	// Connection names are global, including when project slugs share a normalized prefix.
	if err := kitLock(q, GLOBAL); err != nil {
		return err
	}
	w, err := q.db().AccessWorkGet(q.ctx(), c.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	r, err := q.db().AccessGrantGet(q.ctx(), c.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return q.db().AccessWorkDelete(q.ctx(), db.AccessWorkDeleteParams{GrantID: c.Key, Op: w.Op})
	}
	if err != nil {
		return err
	}
	g := accessGrantOf(r)
	if err := kitLock(q, "project:"+g.ProjectID); err != nil {
		return err
	}
	if c.Result != nil {
		out, _ := c.Result.(accessOutcome)
		if out.Op == "" {
			out.Op = w.Op
		}
		moved := false // while the run was on its way: it runs again
		if out.Route != nil {
			hops, _, err := accessHops(q, g.ServerID)
			if err != nil {
				return err
			}
			moved = !slices.Equal(hops, out.Route)
		}
		if !moved {
			return accessWorkRecord(q, now, g, out.Op, out)
		}
	}
	if g.Kind == "youtrack" {
		if err := youtrackGrantGone(q, g); err != nil {
			return accessWorkRecord(q, now, g, w.Op, accessOutcome{Error: err.Error(), Gone: true})
		}
		if err := youtrackGrantMissing(q, g); err != nil {
			return accessWorkRecord(q, now, g, w.Op, accessOutcome{Error: err.Error()})
		}
		if g.Level == "read" && len(g.Scope.YoutrackProjects) == 0 { // nothing to provision: the checks above are the whole probe
			return accessWorkRecord(q, now, g, w.Op, accessOutcome{Op: w.Op})
		}
		c.Call = youtrackAccessSetup(q.app, g)
		return nil
	}
	p, err := accessPlanOf(q, g, w.Op)
	if err != nil {
		return accessWorkRecord(q, now, g, w.Op, accessOutcome{Error: err.Error()})
	}
	c.Call = p.apply
	return nil
}

// accessPlanOf: what accessApply needs: the way to the server and the paths the project's OS user keeps.
func accessPlanOf(q *Request, g accessGrant, op string) (accessPlan, error) {
	hops, s, err := accessHops(q, g.ServerID)
	if err != nil {
		return accessPlan{}, err
	}
	if g.Moved != "" && op != "revoke" && s.EnrolledAt == nil {
		return accessPlan{}, fail(409, accessMovedWhy(s.ID))
	}
	others, err := q.db().AccessGrantLiveForUser(q.ctx(), db.AccessGrantLiveForUserParams{ProjectID: g.ProjectID, ServerID: new(g.ServerID), ID: g.ID})
	if err != nil {
		return accessPlan{}, err
	}
	p := accessPlan{Op: op, Grant: g, Hops: hops, OSUser: accessOSUser(g.ProjectID), DBUser: accessDBUser(g.ProjectID, g.ID),
		KeyName: accessKeyName(g.ProjectID, g.ServerID), PasswordName: accessPasswordName(g), Others: len(others)}
	for _, o := range others {
		if o.Kind == "files" {
			var pl accessGrantPayload
			lenientDecode(o.Payload, &pl)
			if pl.Moved == "" { // a folder not yet given on the new server fails only its own grant
				p.Paths = append(p.Paths, accessPathItems(o.Level, pl.Scope)...)
			}
		}
	}
	if op != "revoke" && g.Kind == "files" {
		p.Paths = append(p.Paths, accessPathItems(g.Level, g.Scope)...)
	}
	return p, nil
}

// accessWorkRecord: the outcome of one run. A provision or probe sets the probe and moves the grant to ready or failed;
// a revoke that worked revokes it, one that failed keeps it revoking with its error (access_grant_revoke runs it again).
func accessWorkRecord(q *Request, now time.Time, g accessGrant, op string, out accessOutcome) error {
	if g.Kind == "youtrack" && out.Error == "" {
		if err := youtrackGrantGone(q, g); err != nil {
			out.Error, out.Gone = err.Error(), true
		} else if err := youtrackGrantMissing(q, g); err != nil {
			out.Error = err.Error() // a precondition lost while the call ran: wait, never activate
		}
	}
	res := contract.AccessCheckResult{At: now.UnixMilli(), Ok: out.Error == "", Steps: out.Steps}
	if out.Error != "" {
		res.Error = &out.Error
	}
	note := func(field string, v any) error {
		return q.db().AccessGrantNote(q.ctx(), db.AccessGrantNoteParams{ID: g.ID, Field: field, Value: jsonBytes(v)})
	}
	if err := note("error", out.Error); err != nil {
		return err
	}
	if res.Ok && g.Moved != "" && op != "revoke" { // given on the new server
		if err := note("moved", ""); err != nil {
			return err
		}
	}
	if res.Ok && out.Given != nil {
		out.Given.At = res.At
		if err := note("givenTables", out.Given); err != nil {
			return err
		}
	}
	if len(out.Projects) > 0 {
		if err := note("youtrackProjects", out.Projects); err != nil {
			return err
		}
	}
	if out.Credential != "" {
		if err := q.db().AccessGrantSetCredential(q.ctx(), db.AccessGrantSetCredentialParams{ID: g.ID, Credential: &out.Credential}); err != nil {
			return err
		}
	}
	var err error
	switch {
	case g.Kind == "youtrack" && !res.Ok && !out.Gone && op != "revoke" && g.State == "provisioning":
		// Approved and waiting: the error names what is missing; the work stays and the next pass (five minutes, or
		// access_grant_check at once) provisions it without a second approval.
		if err = note("probe", res); err == nil {
			err = kitSchedule(q, "access-work", g.ID, now.Add(youtrackGrantRetry))
		}
		return err
	case op != "revoke" && g.State == "revoking": // revoked meanwhile: the revoke that replaced this work decides
		err = note("probe", res)
	case op == "revoke" && res.Ok && g.State == "revoking":
		if err = accessGrantTransition(q, g.ID, "revoked"); err == nil {
			err = accessConnectionDown(q, g)
		}
	case op == "revoke":
	case !res.Ok && op == "probe" && !strings.Contains(out.Error, " may "):
		// A recipe keeps its last line only, which cannot tell an outage from a lost right: only "may …", too many
		// rights, switches the access off.
		err = note("probe", res)
	case res.Ok:
		if err = note("probe", res); err == nil {
			err = accessGrantTransition(q, g.ID, "ready")
		}
		if err == nil && g.Kind != "youtrack" {
			err = accessConnectionUp(q, g, false)
		}
	default:
		if err = note("probe", res); err == nil {
			err = accessGrantTransition(q, g.ID, "failed")
		}
	}
	if err != nil {
		return err
	}
	return q.db().AccessWorkDelete(q.ctx(), db.AccessWorkDeleteParams{GrantID: g.ID, Op: op})
}
