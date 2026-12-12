// Refused writes on a project database grant (docs/designs/fleet-project-access.md#people-on-a-grant-and-writes): a
// sql_execute refused with permission denied (SQLSTATE 42501) is either a Closed object, answered as such, or a setup
// gap: Fleet mirrors the application role again and retries once, and a refusal that remains opens one Problem per
// grant and object, so it reaches the owner and not only the agent's conversation.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"

	"fleet/contract"
)

// accessDenial: the object a permission denied names, as PostgreSQL's message words it ("table", "events").
type accessDenial struct{ Kind, Name string }

func (d accessDenial) String() string { return d.Kind + " " + d.Name }

var accessDeniedText = regexp.MustCompile(`permission denied for (table|relation|view|materialized view|foreign table|sequence|function|procedure|routine|schema|column|type|large object) ([^\r\n]+) \(SQLSTATE 42501\)$`)

// accessDeniedObject reads the object out of a gateway refusal of a write.
func accessDeniedObject(line contract.CallLine) (accessDenial, bool) {
	var refusal struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(line.Output, &refusal) != nil {
		return accessDenial{}, false
	}
	m := accessDeniedText.FindStringSubmatch(refusal.Reason)
	if m == nil {
		return accessDenial{}, false
	}
	return accessDenial{Kind: m[1], Name: strings.Trim(m[2], `"`)}, true
}

// PostgreSQL can name the table when a column privilege check fails. Use the parsed statement
// to recognize explicit hidden columns and whole-row references on that table.
func accessHiddenColumn(sql, table string, hidden []string) bool {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return false
	}
	type block struct {
		aliases  map[string]bool
		parent   *block
		hasTable bool
		fromless bool
		refs     []*pg.ColumnRef
	}
	blocks := map[protoreflect.ProtoMessage]*block{}
	blockFor := func(path protopath.Values) *block {
		var nearest, child *block
		for i := path.Len() - 2; i >= 0; i-- {
			message, ok := path.Index(i).Value.Interface().(protoreflect.Message)
			if !ok {
				continue
			}
			node := message.Interface()
			switch node.(type) {
			case *pg.SelectStmt, *pg.InsertStmt, *pg.UpdateStmt, *pg.DeleteStmt:
				if blocks[node] == nil {
					selectStmt, _ := node.(*pg.SelectStmt)
					blocks[node] = &block{aliases: map[string]bool{}, fromless: selectStmt != nil && len(selectStmt.FromClause) == 0}
				}
				if child == nil {
					nearest = blocks[node]
				} else {
					child.parent = blocks[node]
				}
				child = blocks[node]
			}
		}
		return nearest
	}
	isTable := func(r *pg.RangeVar) bool {
		return r != nil && r.Relname == table && (r.Schemaname == "" || r.Schemaname == "public")
	}
	hiddenTarget := false
	_ = protorange.Range(tree.ProtoReflect(), func(path protopath.Values) error {
		message, ok := path.Index(-1).Value.Interface().(protoreflect.Message)
		if !ok {
			return nil
		}
		switch node := message.Interface().(type) {
		case *pg.RangeVar:
			if b := blockFor(path); b != nil {
				matched := isTable(node)
				b.hasTable = b.hasTable || matched
				b.aliases[firstString(node.GetAlias().GetAliasname(), node.Relname)] = matched
			}
		case *pg.ColumnRef:
			if b := blockFor(path); b != nil {
				b.refs = append(b.refs, node)
			}
		case *pg.InsertStmt:
			if isTable(node.Relation) {
				for _, target := range node.Cols {
					hiddenTarget = hiddenTarget || slices.Contains(hidden, target.GetResTarget().GetName())
				}
			}
		case *pg.UpdateStmt:
			if isTable(node.Relation) {
				for _, target := range node.TargetList {
					hiddenTarget = hiddenTarget || slices.Contains(hidden, target.GetResTarget().GetName())
				}
			}
		}
		return nil
	})
	if hiddenTarget {
		return true
	}
	for _, b := range blocks {
		for _, ref := range b.refs {
			if len(ref.Fields) == 0 {
				continue
			}
			last := ref.Fields[len(ref.Fields)-1]
			name := last.GetString_().GetSval()
			star := last.GetAStar() != nil
			switch len(ref.Fields) {
			case 1:
				// A name shared by two visible relations would have failed as ambiguous before the ACL check.
				if b.hasTable && len(b.aliases) == 1 && (star || b.aliases[name]) {
					return true
				}
				if slices.Contains(hidden, name) {
					scope := b
					for scope != nil && scope.fromless {
						scope = scope.parent
					}
					if scope != nil && scope.hasTable {
						return true
					}
				}
			case 2:
				if star || slices.Contains(hidden, name) {
					alias := ref.Fields[0].GetString_().GetSval()
					for scope := b; scope != nil; scope = scope.parent {
						if matches, ok := scope.aliases[alias]; ok {
							if matches {
								return true
							}
							break
						}
					}
				}
			case 3:
				if ref.Fields[0].GetString_().GetSval() == "public" && ref.Fields[1].GetString_().GetSval() == table &&
					(star || slices.Contains(hidden, name)) {
					return true
				}
			}
		}
	}
	return false
}

func accessClosed(ctx context.Context, g accessGrant, hops []accessHop, hopsErr error, d accessDenial, sql string) (bool, error) {
	name := strings.TrimPrefix(d.Name, "public.")
	if d.Kind == "column" {
		for _, rule := range g.Scope.Columns {
			for _, col := range rule.Hide {
				if name == rule.Table+"."+col || (name == col && accessHiddenColumn(sql, rule.Table, rule.Hide)) {
					return true, nil
				}
			}
		}
		return false, nil
	}
	switch d.Kind {
	case "table", "relation", "view", "materialized view", "foreign table", "sequence":
	default:
		return false, nil
	}
	if strings.Contains(name, ".") {
		return false, nil
	}
	if slices.Contains(g.Scope.Exclude, name) {
		return true, nil
	}
	for _, rule := range g.Scope.Columns {
		if rule.Table == name && len(rule.Hide) > 0 {
			return accessHiddenColumn(sql, name, rule.Hide), nil
		}
	}
	if accessGroupRole(g) == "" || len(g.Scope.Exclude)+len(g.Scope.Columns) == 0 {
		return false, nil
	}
	if hopsErr != nil {
		return false, hopsErr
	}
	return accessCheckClosed(ctx, g, hops, name)
}

var accessCheckClosed = func(ctx context.Context, g accessGrant, hops []accessHop, name string) (bool, error) {
	prov, err := accessKey("provisioner")
	if err != nil {
		return false, err
	}
	c, err := accessDial(ctx, hops, "root", prov, nil)
	if err != nil {
		return false, err
	}
	defer c.Close()
	answer, err := accessRun(c, []string{"pg-closed", deref(g.Scope.Database), accessPGTables(g.Scope), fmt.Sprintf("%x", name)}, "")
	if err != nil {
		return false, err
	}
	switch answer {
	case "t":
		return true, nil
	case "f":
		return false, nil
	default:
		return false, fmt.Errorf("pg-closed returned no classification")
	}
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
func (a *App) accessSelfHeal(ctx context.Context, person, conn, sql string, d accessDenial, first contract.CallLine, retry func() contract.CallLine) (contract.CallLine, string, string) {
	var g *accessGrant
	var hops []accessHop
	var hopsErr error
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		g, err = accessGrantServing(q, conn)
		if err != nil || g == nil {
			return err
		}
		hops, _, hopsErr = accessHops(q, g.ServerID)
		return nil
	}); err != nil || g == nil {
		return first, "", ""
	}
	closedMessage := func(d accessDenial) string {
		return "Closed on purpose (sign-in secrets): " + d.String() + " is not open to agents on " + conn + ". Do not work around it."
	}
	closed, closedErr := accessClosed(ctx, *g, hops, hopsErr, d, sql)
	if closed {
		return first, "", closedMessage(d)
	}
	what := "this grant names no application role to mirror"
	line, note := first, ""
	public := !strings.Contains(d.Name, ".") || strings.HasPrefix(d.Name, "public.")
	switch {
	case accessGroupRole(*g) == "":
	case hopsErr != nil:
		what = "Fleet could not reach " + g.ServerID + " to mirror the application role: " + hopsErr.Error()
	case closedErr != nil:
		what = "Fleet could not classify the refused object"
	case !public:
		what = "the object is outside schema public, which the grant does not mirror"
	case !accessMirrorDue(g.ID):
		what = "the application role was mirrored again moments ago"
	default:
		mctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		steps, err := accessMirrorNow(mctx, *g, hops)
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
		if again != d {
			closed, closedErr = accessClosed(ctx, *g, hops, hopsErr, again, sql)
			if closed {
				return line, note, closedMessage(again)
			}
		}
		d = again
		what = "Fleet mirrored the application role " + deref(g.Scope.AppRole) + " again and retried once"
	}
	classification := "which is not Closed"
	if closedErr != nil {
		classification = "whose Closed status Fleet could not verify: " + closedErr.Error()
	}
	text := "Agent database setup gap on " + conn + " (grant " + g.ID + " on " + g.ServerID + ", application role " + firstString(deref(g.Scope.AppRole), "none") + "): permission denied for " + d.String() +
		", " + classification + ". " + strings.ToUpper(what[:1]) + what[1:] + ". Fix the application role's grants (or Closed set) in the project, then probe the grant (access_grant_check)."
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
	return line, note, "Setup gap: permission denied for " + d.String() + ", " + classification + "; " + what + ". It is " + reported + ". Do not work around it; continue with other work."
}
