// Refused writes on a project database grant (docs/designs/fleet-project-access.md#people-on-a-grant-and-writes): a
// sql_execute refused with permission denied (SQLSTATE 42501) is either a Closed object, answered as such, or a setup
// gap: Fleet mirrors the application role again and retries once, and a refusal that remains opens one Problem per
// grant and object, so it reaches the owner and not only the agent's conversation.
package main

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// accessDenial: the object a permission denied names, as PostgreSQL's message words it ("table", "events").
type accessDenial struct{ Kind, Name string }

func (d accessDenial) String() string {
	if d.Kind == "privilege" {
		return "an unidentified object"
	}
	return d.Kind + " " + d.Name
}

var accessDeniedText = regexp.MustCompile(`permission denied for (table|relation|view|materialized view|foreign table|sequence|function|procedure|routine|schema|column|type|large object) ("[^"]+"|[^\s()]+)`)

// accessDeniedObject reads the object out of a gateway refusal of a write.
func accessDeniedObject(line contract.CallLine) (accessDenial, bool) {
	var refusal struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(line.Output, &refusal) != nil || !strings.Contains(refusal.Reason, "SQLSTATE 42501") {
		return accessDenial{}, false
	}
	m := accessDeniedText.FindStringSubmatch(refusal.Reason)
	if m == nil {
		return accessDenial{Kind: "privilege", Name: "unidentified"}, true
	}
	return accessDenial{Kind: m[1], Name: strings.Trim(m[2], `"`)}, true
}

// accessClosed identifies only a named Closed object. PostgreSQL can report a table-level refusal for a column
// operation, so a table with hidden columns is not by itself proof that the operation targeted one.
func accessClosed(s contract.AccessScope, d accessDenial) bool {
	name, _ := strings.CutPrefix(d.Name, "public.")
	switch d.Kind {
	case "table", "relation", "view", "materialized view", "foreign table":
		return slices.Contains(s.Exclude, name)
	case "column":
		table, column, ok := strings.Cut(name, ".")
		if !ok {
			return false
		}
		if slices.Contains(s.Exclude, table) {
			return true
		}
		for _, c := range s.Columns {
			if c.Table == table && slices.Contains(c.Hide, column) {
				return true
			}
		}
	}
	return false
}

func accessSetupGapCause(grant string, d accessDenial) string {
	return "problem:access-setup-gap:" + grant + ":" + strings.ReplaceAll(d.Kind, " ", "-") + ":" + d.Name
}

// accessMirrorEvery: at most one self-heal mirror per grant in this time; a refusal meanwhile goes straight to its
// Problem, so an agent repeating a refused statement cannot keep root work running on the server.
const accessMirrorEvery = 2 * time.Minute

var accessMirrorLast = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

func accessMirrorDue(grant string) bool {
	accessMirrorLast.Lock()
	defer accessMirrorLast.Unlock()
	if last, ok := accessMirrorLast.at[grant]; ok && time.Since(last) < accessMirrorEvery {
		return false
	}
	accessMirrorLast.at[grant] = time.Now()
	return true
}

// accessSelfHeal handles a write refused on object d through connection conn. It answers the line to record (the
// retry's when there was one), a note for the call's audit (the first call and the mirror's drift lines when it
// retried), and the message for the agent ("" when the retry worked or failed for another reason, which the caller
// reports as usual). Only objects of schema public are mirrored; others go to the Problem at once.
func (a *App) accessSelfHeal(ctx context.Context, person, conn string, d accessDenial, first contract.CallLine, retry func() contract.CallLine) (contract.CallLine, string, string) {
	var g accessGrant
	var hops []accessHop
	var hopsErr error
	found := false
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		r, err := q.db().AccessGrantByConnection(q.ctx(), conn)
		if err != nil {
			return err
		}
		g = accessGrantOf(db.AccessGrantGetRow(r))
		found = true
		hops, _, hopsErr = accessHops(q, g.ServerID)
		return nil
	}); err != nil || !found {
		return first, "", ""
	}
	if accessClosed(g.Scope, d) {
		return first, "", accessClosedMessage(d, conn)
	}
	what := "this grant names no application role to mirror"
	line, note := first, ""
	public := !strings.Contains(d.Name, ".") || strings.HasPrefix(d.Name, "public.")
	if d.Kind == "column" {
		public = strings.Count(d.Name, ".") < 2 || strings.HasPrefix(d.Name, "public.")
	}
	if d.Kind == "schema" {
		public = d.Name == "public"
	}
	switch {
	case d.Kind == "privilege":
		what = "PostgreSQL did not identify the object or its schema"
	case accessGroupRole(g) == "":
	case hopsErr != nil:
		what = "Fleet could not reach " + g.ServerID + " to mirror the application role: " + hopsErr.Error()
	case !public:
		what = "the object is outside schema public, which the grant does not mirror"
	case !accessMirrorDue(g.ID):
		what = "the application role was mirrored again moments ago"
	default:
		mctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		steps, err := accessMirrorNow(mctx, g, hops)
		cancel()
		if err != nil {
			what = "mirroring the application role " + deref(g.Scope.AppRole) + " again failed: " + err.Error()
			break
		}
		drift := strings.Join(strings.Fields(strings.ReplaceAll(strings.TrimSpace(steps), "\n", " | ")), " ")
		line, note = retry(), "self-heal: call "+first.CallId+" was refused ("+d.String()+"), the application role was mirrored again ("+drift+") and this call retried it"
		if line.Outcome == contract.CallOutcomeOk {
			return line, note, ""
		}
		again, denied := accessDeniedObject(line)
		if !denied {
			return line, note, ""
		}
		if accessClosed(g.Scope, again) {
			return line, note, accessClosedMessage(again, conn)
		}
		d = again
		what = "Fleet mirrored the application role " + deref(g.Scope.AppRole) + " again and retried once"
	}
	text := "Agent database setup gap on " + conn + " (grant " + g.ID + " on " + g.ServerID + ", application role " + firstString(deref(g.Scope.AppRole), "none") + "): permission denied for " + d.String() +
		". " + strings.ToUpper(what[:1]) + what[1:] + ". Check the application role's grants and the Closed set, then probe the grant (access_grant_check)."
	var id string
	err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) (err error) {
		id, err = problemRaiseID(q, "direct", Problem{Cause: accessSetupGapCause(g.ID, d), ProjectID: g.ProjectID, Text: text, RefreshText: true, RefreshData: true,
			Data: map[string]string{"grant": g.ID, "connection": conn, "object": d.String(), "person": person, "appRole": deref(g.Scope.AppRole)}})
		return err
	})
	reported := "reported to the owner as Problem " + id
	if err != nil {
		reported = "Fleet could not record the Problem (" + err.Error() + "); tell the owner"
	}
	return line, note, "Setup gap: permission denied for " + d.String() + "; " + what + ". It is " + reported + ". Do not work around it; continue with other work."
}

func accessClosedMessage(d accessDenial, conn string) string {
	return "Closed on purpose (sign-in secrets): " + d.String() + " is not open to agents on " + conn + ". Do not work around it."
}
