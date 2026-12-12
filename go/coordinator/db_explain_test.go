package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

// Requirement: db_explain shows a view's statements as the app runs them, under RLS, with their plans, for full
// access only and for allowed reads only. Risk: a plan is taken as postgres (RLS skipped, plans 3-5x optimistic), a
// caller explains arbitrary SQL or a write, or a failed EXPLAIN aborts the rest.
func TestDbExplain(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, view := range []string{"home_view", "library_view", "projects_view", "daily_summary_view", "questions_list", "nav_counts"} {
		var got contract.DbExplainReply
		e.opInto(t, "db_explain", map[string]any{"view": view}, e.ownerHeaders(), &got)
		if got.View != view || len(got.Statements) < 3 {
			t.Fatalf("%s statements: %+v", view, got)
		}
		explained := 0
		for _, s := range got.Statements {
			if s.Calls < 1 || s.Sql == "" {
				t.Fatalf("statement: %+v", s)
			}
			if s.Error == nil && strings.Contains(s.Plan, "Execution Time") {
				explained++
			}
		}
		if explained < 3 {
			t.Fatalf("%s plans with ANALYZE: %d of %d", view, explained, len(got.Statements))
		}
	}
	for _, view := range []string{"me", "db_explain", "message_send", "nope"} {
		if code, _ := e.callJSON(t, "POST", "/api/ops/db_explain", map[string]any{"view": view}, e.ownerHeaders()); code != 400 {
			t.Fatalf("%s: %d, want 400", view, code)
		}
	}
}

// Polls, recent counts and a bounded results page must avoid reading unrelated history under app RLS.
func TestCoordinatorHotQueryPlans(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `
		INSERT INTO session (id, project_id, title) VALUES ('plan-session', 'a', 'Plans');
		INSERT INTO execution (id, project_id, kind, state, started_at, ended_at)
		 SELECT 'plan-run-' || i, 'a', 'agent_run', 'succeeded',
		  now() - i * CASE WHEN i <= 40 THEN interval '1 hour' ELSE interval '1 day' END, now()
		 FROM generate_series(1, 4000) i;
		INSERT INTO execution (id, project_id, kind, state) VALUES ('plan-open', 'a', 'agent_run', 'running');
		INSERT INTO execution_spend (execution_id, project_id, started_at, kind, state, purpose)
		 SELECT id, project_id, started_at, kind, state, 'task' FROM execution WHERE started_at IS NOT NULL
		 ON CONFLICT (execution_id) DO NOTHING;
		INSERT INTO queued_message (id, project_id, session_id, request_id, state, created_at)
		 SELECT 'plan-message-' || i, 'a', 'plan-session', 'plan-request-' || i, 'started', now()
		 FROM generate_series(1, 4000) i;
		INSERT INTO queued_message (id, project_id, session_id, request_id, state, created_at)
		 VALUES ('plan-queued', 'a', 'plan-session', 'plan-legacy-wake', 'queued', now());
		INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, created_at)
		 SELECT 'plan-artifact-' || i, 'a', 'prod', 'hash', 1, 'text/plain', 'result',
		  now() - i * CASE WHEN i <= 40 THEN interval '1 hour' ELSE interval '1 day' END
		 FROM generate_series(1, 4000) i;
		INSERT INTO definition (kind, id, path, head)
		 SELECT 'agent', 'plan-definition-' || i, 'profiles/test', 0 FROM generate_series(1, 250) i;
		INSERT INTO definition (kind, id, path, head, deleted_at)
		 VALUES ('project', 'plan-deleted', 'projects/test', 0, now());
		INSERT INTO audit_log (id, project_id, target, field, actor)
		 SELECT 'plan-audit-' || i, 'a', 'session:plan-session', 'field', 'owner@example.com'
		 FROM generate_series(1, 4000) i;
		INSERT INTO task (id, title, project_id, state) VALUES ('plan-task', 'Plans', 'a', 'waiting');
		INSERT INTO session (id, project_id, task_id, title) VALUES ('plan-task-session', 'a', 'plan-task', 'Plans');
		INSERT INTO execution (id, project_id, kind, state, task_id, session_id)
		 SELECT 'plan-task-run-' || i, 'a', 'agent_run', 'succeeded', 'plan-task', 'plan-task-session' FROM generate_series(1, 2) i;
		INSERT INTO audit_log (id, project_id, target, field, actor, value)
		 SELECT 'plan-publish-' || i, 'a', 'publishing:taskqorg/fleet', 'publish_draft', 'owner@example.com',
		  jsonb_build_object('host', 'github.com', 'number', i, 'headSha', repeat('a', 40),
		   'sourceExecutionId', CASE WHEN i <= 2 THEN 'plan-task-run-' || i ELSE 'plan-run-' || i END)
		 FROM generate_series(1, 400) i;
		ANALYZE task, session, execution, execution_spend, queued_message, artifact, definition, audit_log;
	`)
	request := scopedRequest(e.ctx, e.app, &Person{Email: "owner@example.com", Owner: true})
	err := e.appStore.Write(e.ctx, request, nil, func(q *Request) error {
		ctx := q.ctx()
		rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		sub := *q
		sub.tx = rec
		d := sub.db()
		now := time.Now()
		since := now.Add(-48 * time.Hour)
		probes := []struct {
			name, index string
			read        func() error
		}{
			{"dispatch registration", "execution_active_seq", func() error {
				return d.DispDetectProblems(ctx, db.DispDetectProblemsParams{Hosts: []string{}, Environments: []byte("{}")})
			}},
			{"queue promotion", "queued_message_open", func() error {
				_, err := queuedMessages(&sub, db.QueuedMessagesParams{State: ptr("queued")})
				return err
			}},
			{"legacy wake lookup", "queued_message_request", func() error {
				_, err := d.TriggerLegacyWakeExists(ctx, db.TriggerLegacyWakeExistsParams{
					RequestID: ptr("plan-legacy-wake"), CreatedAt: &since, SessionID: ptr("plan-session"),
				})
				return err
			}},
			{"deleted projects policy lookup", "definition_deleted_project", func() error {
				// EXPLAIN only shows the outer call of this scalar SQL function.
				var body string
				if err := q.tx.QueryRow(ctx, "SELECT prosrc FROM pg_proc WHERE oid = 'fleet_deleted_projects()'::regprocedure").Scan(&body); err != nil {
					return err
				}
				_, err := rec.Exec(ctx, body)
				return err
			}},
			{"initial project membership", "definition_project_initial_member", func() error {
				_, err := d.DefMembershipVersion(ctx, ptr("owner@example.com"))
				return err
			}},
			{"recent results page", "artifact_live_created_at", func() error {
				_, err := d.ArtList(ctx, db.ArtListParams{Since: pgtype.Timestamptz{Time: since, Valid: true}, RowLimit: ptr(int64(25))})
				return err
			}},
			{"recent results counter", "artifact_live_created_at", func() error {
				_, err := d.NavResultsCount(ctx, db.NavResultsCountParams{Since: since, Focus: []string{}, Ignored: []string{}})
				return err
			}},
			{"visible spend window", "execution_spend_started_at", func() error {
				_, err := d.AnalyticsWindowVisibleLeafCount(ctx, db.AnalyticsWindowVisibleLeafCountParams{WinFrom: since, WinTo: now})
				return err
			}},
			{"bot mutation status", "audit_log_actor", func() error {
				_, err := d.BotExecutionMutated(ctx, "plan-open")
				return err
			}},
			// Both run under the GLOBAL write lock (delivery observation, task lifecycle). On production their RLS plans
			// probed every run of a project per publication (143 s) or read every run (3.8 s) and starved host writes.
			{"delivery replacement publications", "execution_pkey", func() error {
				_, err := d.DeliveryReplacementPublications(ctx, nil)
				return err
			}},
			{"task pending work", "execution_session", func() error {
				_, err := d.TaskPendingWork(ctx, db.TaskPendingWorkParams{TaskID: ptr("plan-task"), IncludeReplies: true})
				return err
			}},
		}
		// A scan a probe's plan must not contain.
		avoid := map[string]string{"task pending work": "Seq Scan on execution "}
		for _, probe := range probes {
			t.Run(probe.name, func(t *testing.T) {
				before := len(rec.order)
				if err := probe.read(); err != nil {
					t.Fatal(err)
				}
				if len(rec.order) != before+1 {
					t.Fatal("expected one statement to explain")
				}
				stmt := rec.by[rec.order[before]]
				sql, args := stmt.sql, stmt.args
				if probe.name == "queue promotion" {
					if _, err := q.tx.Exec(ctx, "SET LOCAL plan_cache_mode = force_generic_plan"); err != nil {
						t.Fatal(err)
					}
					if _, err := q.tx.Exec(ctx, "PREPARE hot_queue_plan AS "+sql); err != nil {
						t.Fatal(err)
					}
					defer q.tx.Exec(ctx, "DEALLOCATE hot_queue_plan")
					defer q.tx.Exec(ctx, "RESET plan_cache_mode")
					sql, args = "EXECUTE hot_queue_plan ('queued', NULL)", nil
				}
				plan, err := explainOne(q, sql, args)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(plan, "Scan using "+probe.index+" ") && !strings.Contains(plan, "Bitmap Index Scan on "+probe.index+" ") {
					t.Fatalf("expected %s in the plan:\n%s", probe.index, plan)
				}
				if scan := avoid[probe.name]; scan != "" && strings.Contains(plan, scan) {
					t.Fatalf("unexpected %q in the plan:\n%s", scan, plan)
				}
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
