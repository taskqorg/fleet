package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

var inboxSequentialScan = regexp.MustCompile(`\bSeq Scan on (?:public\.)?(question|execution|artifact)\b`)

// CI exercises actual browser operations against a populated fleet_app database.
// Historical rows make a sequential plan distinguishable from an indexed read.
func TestInboxReadBudget(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `
		INSERT INTO task (id, project_id, title, state)
		 SELECT 'budget-task-' || i, 'hello-world', 'Invented inbox task',
		  (CASE WHEN i <= 6 THEN 'waiting' ELSE 'completed' END)::task_state
		 FROM generate_series(1, 2000) i;
		INSERT INTO session (id, project_id, title, task_id)
		 SELECT 'budget-session-' || i, 'hello-world', 'Invented inbox session',
		  'budget-task-' || i
		 FROM generate_series(1, 2000) i;
		INSERT INTO execution (id, project_id, task_id, session_id, kind, state, started_at, ended_at)
		 SELECT 'budget-run-' || i, 'hello-world', 'budget-task-' || i, 'budget-session-' || i,
		  'agent_run', 'succeeded', now() - i * interval '1 day', now() - i * interval '1 day'
		 FROM generate_series(1, 2000) i;
		INSERT INTO question (id, project_id, task_id, session_id, kind, state, text, asked_by, addressed_to, data)
		 SELECT 'budget-question-' || i, 'hello-world', 'budget-task-' || i, 'budget-session-' || i, 'operator_decision',
		  (CASE WHEN i <= 6 THEN 'open' ELSE 'answered' END)::question_state,
		  'Invented inbox question', 'fleet', 'owner@trial.test', '{"escalation":"product"}'
		 FROM generate_series(1, 2000) i;
		INSERT INTO artifact (id, project_id, scope, content_hash, size, media_type, name, created_at)
		 SELECT 'budget-artifact-' || i, 'hello-world', 'prod', 'hash', 1, 'text/plain', 'Invented result',
		  now() - i * CASE WHEN i <= 6 THEN interval '1 hour' ELSE interval '1 day' END
		 FROM generate_series(1, 2000) i;
		ANALYZE question, task, session, session_summary, execution, artifact;
	`)

	if err := e.appStore.Read(e.ctx, scopedRequest(e.ctx, e.app, &Person{Email: testOwnerEmail, Owner: true}), func(q *Request) error {
		var role string
		var rls bool
		if err := q.tx.QueryRow(q.ctx(), "SELECT current_user, row_security_active('question'::regclass)").Scan(&role, &rls); err != nil {
			return err
		}
		if role != "fleet_app" || !rls {
			return fmt.Errorf("expected fleet_app under RLS, got %s with row security active=%t", role, rls)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var questions contract.QuestionsListReply
	e.opInto(t, "questions_list", map[string]any{"state": "open", "forPeople": true, "includeEligibility": false}, e.ownerHeaders(), &questions)
	if len(questions.Questions) != 6 {
		t.Fatalf("expected six visible seeded questions, got %d", len(questions.Questions))
	}

	for _, probe := range []struct {
		name, op string
		args     map[string]any
		focused  bool
	}{
		{"questions_list", "questions_list", map[string]any{"state": "open", "forPeople": true, "includeFailureTriage": true, "includeEligibility": false}, false},
		{"questions_list only you", "questions_list", map[string]any{"state": "open", "ownerOnly": true, "includeEligibility": false}, false},
		{"home_view", "home_view", nil, false},
		{"daily_summary_view", "daily_summary_view", nil, false},
		{"projects_view", "projects_view", nil, false},
		{"nav_counts", "nav_counts", nil, false},
		{"nav_counts focused", "nav_counts", nil, true},
	} {
		t.Run(probe.name, func(t *testing.T) {
			if probe.focused {
				var settings contract.PersonSettings
				e.opInto(t, "person_settings_set", doc{"focus": []string{"hello-world-alt"}}, e.ownerHeaders(), &settings)
				var counts contract.NavCountsReply
				e.opInto(t, "nav_counts", nil, e.ownerHeaders(), &counts)
				if !counts.Focused || counts.Outside == 0 {
					t.Fatalf("expected seeded work outside the focus, got %+v", counts)
				}
			}
			var plans contract.DbExplainReply
			e.opInto(t, "db_explain", map[string]any{"view": probe.op, "args": probe.args}, e.ownerHeaders(), &plans)
			if len(plans.Statements) == 0 || len(plans.Statements) >= dbExplainMax {
				t.Fatalf("expected a complete EXPLAIN capture, got %d statements", len(plans.Statements))
			}
			for _, stmt := range plans.Statements {
				if stmt.Error != nil {
					t.Errorf("EXPLAIN failed: %s\n%s", *stmt.Error, stmt.Sql)
				} else if scan := inboxSequentialScan.FindString(stmt.Plan); scan != "" {
					t.Errorf("hot relation: %s\n%s\n%s", scan, stmt.Sql, stmt.Plan)
				}
				// Materializing conversation rows evaluates their origins and project sets before filtering for Running.
				if probe.op == "nav_counts" && strings.Contains(stmt.Sql, "session_summary") && strings.Contains(stmt.Plan, "CTE Scan on x") {
					t.Errorf("conversation counter materialized list rows:\n%s", stmt.Plan)
				}
			}
			p95, err := checkInboxReadBudget(e.server.Config.Handler, e.ownerHeaders(), probe.op, probe.args, inboxReadBudgetSamples)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("server p95 %s (%d calls)", p95, inboxReadBudgetSamples)
		})
	}

	t.Run("delayed read fails guard", func(t *testing.T) {
		// Inject latency inside the server timing boundary, then serve the real
		// read as usual. An HTTP error or missing timing cannot pass this test.
		slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w, r = withPhases(w, r)
			time.Sleep(2 * inboxReadBudgets["nav_counts"])
			e.server.Config.Handler.ServeHTTP(w, r)
		})
		p95, err := checkInboxReadBudget(slow, e.ownerHeaders(), "nav_counts", nil, 1)
		if err == nil || p95 < 2*inboxReadBudgets["nav_counts"] || !strings.Contains(err.Error(), "nav_counts server p95") {
			t.Fatalf("expected the timing guard to fail the delayed read, got %s, %v", p95, err)
		}
		t.Log(err)
	})
}

func checkInboxReadBudget(server http.Handler, headers map[string]string, op string, args map[string]any, count int) (time.Duration, error) {
	p95, err := serverTimingP95(server, headers, op, args, count)
	if err != nil {
		return p95, err
	}
	if p95 > inboxReadBudgets[op] {
		return p95, fmt.Errorf("%s server p95 %s exceeds %s across %d calls", op, p95, inboxReadBudgets[op], count)
	}
	return p95, nil
}

// serverTimingP95: the p95 of the operation's Server-Timing total over count calls.
func serverTimingP95(server http.Handler, headers map[string]string, op string, args map[string]any, count int) (time.Duration, error) {
	body := []byte("{}")
	if len(args) > 0 {
		var err error
		body, err = json.Marshal(args)
		if err != nil {
			return 0, err
		}
	}
	samples := make([]time.Duration, 0, count)
	for range count {
		req := httptest.NewRequest(http.MethodPost, "/api/ops/"+op, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res := httptest.NewRecorder()
		server.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			return 0, fmt.Errorf("%s: HTTP %d: %s", op, res.Code, res.Body.String())
		}
		timing := res.Header().Get("Server-Timing")
		_, total, _ := strings.Cut(timing, "total;dur=")
		ms, err := strconv.ParseFloat(total, 64)
		if err != nil || math.IsNaN(ms) || math.IsInf(ms, 0) || ms < 0 {
			return 0, fmt.Errorf("%s: invalid Server-Timing %q", op, timing)
		}
		samples = append(samples, time.Duration(ms*float64(time.Millisecond)))
	}
	slices.Sort(samples)
	// ClickHouse quantileExact selects the element at floor(level * count)
	// in the zero-based sorted array.
	return samples[95*count/100], nil
}

func TestInboxReadBudgetPercentileBoundary(t *testing.T) {
	// The 190th sample meets the budget. The 191st is the one used by
	// quantileExact for 200 calls, and exceeds it.
	var calls int
	server := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		total := "total;dur=100"
		if calls > 190 {
			total = "total;dur=101"
		}
		w.Header().Set("Server-Timing", total)
		w.WriteHeader(http.StatusOK)
	})
	p95, err := checkInboxReadBudget(server, nil, "questions_list", nil, 200)
	if p95 != 101*time.Millisecond || err == nil {
		t.Fatalf("expected the 191st sample to fail, got %s, %v", p95, err)
	}
}

// A fast observation can clear a Problem. Low traffic cannot be
// counted as recovery, even after one healthy pass.
func TestInboxReadBudgetProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	var sample atomic.Value
	sample.Store(`{"Name":"questions_list","Calls":200,"P95":101,"Exemplars":["12345678901234567890123456789012"]}`)
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "name IN {ops:Array(String)}") {
			return
		}
		if !strings.Contains(string(body), "INTERVAL 24 HOUR") || !strings.Contains(string(body), "attrs['fleet.questions.read'] = 'list'") {
			t.Error("inbox budget query omitted the time window or the question list filter")
		}
		fmt.Fprintln(w, sample.Load())
	}))
	t.Cleanup(ch.Close)
	oldStore := spanStore
	spanStore = &obs.ClickHouse{URL: ch.URL}
	t.Cleanup(func() {
		spanStore = oldStore
		rulesMu.Lock()
		delete(rulesSince, inboxReadBudgetPrefix+"questions_list")
		rulesFindings = nil
		rulesLast = time.Time{}
		rulesIncomplete = false
		rulesMu.Unlock()
	})

	check := func(want string) {
		t.Helper()
		if err := rulesPass(context.Background(), e.app); err != nil {
			t.Fatal(err)
		}
		var state string
		cause := inboxReadBudgetPrefix + "questions_list"
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE cause=$1", cause).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != want {
			t.Fatalf("%s state = %s, want %s", cause, state, want)
		}
	}

	check("open")
	sample.Store(`{"Name":"questions_list","Calls":200,"P95":99,"Exemplars":[]}`)
	check("open")
	sample.Store(`{"Name":"questions_list","Calls":199,"P95":99,"Exemplars":[]}`)
	check("open")
	sample.Store(`{"Name":"questions_list","Calls":200,"P95":100,"Exemplars":[]}`)
	check("open")
	check("closed")
}
