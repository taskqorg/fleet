package main

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Telegram rows follow the reader's scope (policies.sql): a room by its project hint, a link by its person; the owner
// and the coordinator's own work see all.
func TestTelegramRowsFollowScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		for _, r := range []db.TelegramRoomUpsertParams{{ID: "room:p1", ChatID: -1, Kind: "group", Title: "p1"}, {ID: "room:none", ChatID: -2, Kind: "group", Title: "none"}} {
			if _, err := q.db().TelegramRoomUpsert(q.ctx(), r); err != nil {
				return err
			}
		}
		if _, err := q.db().TelegramRoomSetHint(q.ctx(), db.TelegramRoomSetHintParams{ID: "room:p1", ProjectHint: "p1"}); err != nil {
			return err
		}
		for _, l := range []db.TelegramLinkAddParams{{Code: "c-ann", Email: "ann@example.com"}, {Code: "c-bob", Email: "bob@example.com"}} {
			if err := q.db().TelegramLinkAdd(q.ctx(), l); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ann := &Person{Email: "ann@example.com", Roles: []string{"operator"}}
	ann.Grants = append(ann.Grants, struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}{"project", "p1"})
	var rooms []db.TelegramRoom
	var taken string
	if err := e.app.store.Write(e.ctx, scopedRequest(e.ctx, e.app, ann), nil, func(q *Request) (err error) {
		if rooms, err = q.db().TelegramRoomList(q.ctx()); err != nil {
			return err
		}
		if _, err := q.db().TelegramLinkTake(q.ctx(), "c-bob"); err == nil {
			t.Error("ann took bob's link code")
		}
		taken, err = q.db().TelegramLinkTake(q.ctx(), "c-ann")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(rooms) != 1 || rooms[0].ID != "room:p1" {
		t.Fatalf("ann sees rooms %v, want only room:p1", rooms)
	}
	if taken != "ann@example.com" {
		t.Fatalf("ann's code: %q", taken)
	}
	var all []db.TelegramRoom
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) { all, err = q.db().TelegramRoomList(q.ctx()); return err }); err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("the coordinator sees %d rooms, want 2", len(all))
	}

	t.Run("atlas history matches history_view", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		started := now.Add(-2 * time.Minute).Format(time.RFC3339Nano)
		secret := "token ghp_aaaaaaaaaaaaaaaaaaaaaaaa"
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			rows := []struct {
				at      time.Time
				kind    string
				verb    string
				outcome string
				section string
				subject string
				actor   *string
				project *string
				host    *string
				detail  string
			}{
				{now.Add(-5 * time.Minute), "run", "finished", "ok", "work", "execution:run-1", ptr("execution:run-1"), ptr("p1"), ptr("host-a"), `{"executionKind":"agent_run","startedAt":"` + started + `"}`},
				{now.Add(-4 * time.Minute), "run", "called", "ok", "work", "execution:call-1", ptr("ann@example.com"), ptr("p1"), nil, `{"agentConnectionId":"conn-1","mcpSessionId":"s1.0","clientClaim":"codex","tool":"task_get","startedAt":"` + started + `"}`},
				{now.Add(-3 * time.Minute), "task", "paused", "stopped", "work", "task:t-1", ptr("ann@example.com"), ptr("p1"), nil, `{"reason":"` + secret + `"}`},
				{now.Add(-2 * time.Minute), "settings", "changed", "ok", "system", "host:host-a", ptr("ann@example.com"), ptr("p1"), ptr("host-a"), `{"field":"paused","value":true,"previous":false}`},
				{now.Add(-90 * time.Second), "settings", "changed", "ok", "system", "people", ptr("ann@example.com"), nil, nil, `{"field":"people","value":"updated"}`},
				{now.Add(-60 * time.Second), "run", "finished", "ok", "work", "execution:run-p2", ptr("ann@example.com"), ptr("p2"), nil, `{"executionKind":"agent_run"}`},
			}
			for _, row := range rows {
				if _, err := q.tx.Exec(q.ctx(),
					`INSERT INTO activity (at, kind, verb, outcome, section, subject, title, actor, project_id, host_id, group_key, detail)
					 VALUES ($1, $2, $3, $4, $5, $6, '', $7, $8, $9, $6, $10::jsonb)`,
					row.at, row.kind, row.verb, row.outcome, row.section, row.subject, row.actor, row.project, row.host, row.detail); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		referenceAtlasHistory := func(q *Request, r *contract.AtlasViewRequest, at time.Time) ([]contract.AtlasFact, string) {
			filter := contract.HistoryViewRequest{
				ProjectIds: r.ProjectIds, ExcludeProjectIds: r.ExcludeProjectIds,
				Since: ptr(atlasStart(r, at).UnixMilli()), Until: ptr(at.UnixMilli()),
				Limit: ptr(int64(1000)), EventTime: ptr(true),
			}
			reply, err := historyViewLimit(q, &filter, 1000)
			if err != nil {
				t.Fatalf("historyViewLimit: %v", err)
			}
			labels := atlasLabels{}
			facts := make([]contract.AtlasFact, 0, len(reply.Entries))
			for _, row := range reply.Entries {
				fact := contract.AtlasFact{
					Id: "history:" + strconv.FormatInt(row.Seq, 10), Source: contract.AtlasSourceHistory,
					At: row.At, Kind: string(row.Kind), Verb: row.Verb, Outcome: atlasOutcome(string(row.Outcome), row.Verb),
					Actor: labels.label(deref(row.Actor)), Host: labels.label(deref(row.HostId)),
					ProjectId: row.ProjectId, TaskId: row.TaskId, SessionId: row.SessionId, ExperimentId: row.ExperimentId,
				}
				if value, ok := strings.CutPrefix(row.Subject, "execution:"); ok {
					fact.RunId = &value
				}
				if tool, ok := jsonText(row.Detail["tool"]); ok {
					fact.Operation = labels.label(tool)
				}
				if stamp, ok := jsonText(row.Detail["startedAt"]); ok {
					if s, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
						fact.Start = ptr(float64(s.UnixMicro()) / 1000)
					}
				}
				if reads, ok := jsonBool(row.Detail["reads"]); ok {
					fact.Read = &reads
				}
				if row.Kind == "task" && (row.Verb == "paused" || row.Verb == "cancelled") {
					if reason, ok := jsonText(row.Detail["reason"]); ok {
						fact.Reason = labels.label(reason)
					}
				}
				facts = append(facts, fact)
			}
			return facts, "complete"
		}
		owner := &Person{Email: "owner@example.com", Owner: true, Roles: []string{"owner", "operator"}}
		req := &contract.AtlasViewRequest{Day: ptr(true)}
		for _, tc := range []struct {
			name   string
			person *Person
			wantN  int
		}{
			{"owner", owner, 6},
			{"scoped operator", ann, 4},
		} {
			var got, want []contract.AtlasFact
			var state string
			if err := e.app.store.Read(e.ctx, scopedRequest(e.ctx, e.app, tc.person), func(q *Request) error {
				got, state = atlasHistory(q, req, now, atlasLabels{})
				want, _ = referenceAtlasHistory(q, req, now)
				return nil
			}); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if state != "complete" || len(got) != tc.wantN {
				t.Fatalf("%s: state=%q len=%d, want complete len=%d", tc.name, state, len(got), tc.wantN)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: atlasHistory != historyViewLimit\ngot:  %+v\nwant: %+v", tc.name, got, want)
			}
			for _, f := range got {
				if strings.Contains(deref(f.Reason), "ghp_") {
					t.Fatalf("%s: unmasked secret in reason: %q", tc.name, deref(f.Reason))
				}
			}
		}
	})
}
