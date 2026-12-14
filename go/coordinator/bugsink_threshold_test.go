package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: fleet-error-tracking.md §5: issueEventsState parses issue_events timestamps and fails on read errors,
// missing results, or missing/invalid ingested_at; bugsinkThresholdMet requires at least 5 events within 24 hours.
// Risk: incomplete payloads drop or prematurely open waiting NEW alerts, or spread-out events pass the daily gate.
func TestBugsinkThresholdParsing(t *testing.T) {
	code := func(s string) *string { return &s }
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		line    contract.CallLine
		wantLen int
		wantErr bool
	}{
		"ok": {
			line: contract.CallLine{
				Outcome: contract.CallOutcomeOk,
				Output:  json.RawMessage(`{"results":[{"ingested_at":"2026-12-14T12:00:00Z"},{"ingested_at":"2026-12-14T11:00:00.123456Z"}]}`),
			},
			wantLen: 2,
		},
		"empty results": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"results":[]}`)},
			wantLen: 0,
		},
		"missing results": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{}`)},
			wantErr: true,
		},
		"null results": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"results":null}`)},
			wantErr: true,
		},
		"missing ingested_at": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"results":[{"id":"e1"}]}`)},
			wantErr: true,
		},
		"invalid ingested_at": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"results":[{"ingested_at":"not-a-time"}]}`)},
			wantErr: true,
		},
		"invalid json": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{bad`)},
			wantErr: true,
		},
		"gateway error": {
			line:    contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: code("http-502")},
			wantErr: true,
		},
	} {
		t.Run("parse/"+name, func(t *testing.T) {
			got, err := issueEventsState(tc.line, "issue-1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && len(got) != tc.wantLen {
				t.Fatalf("len=%d want=%d", len(got), tc.wantLen)
			}
		})
	}

	for name, tc := range map[string]struct {
		offsets []time.Duration
		want    bool
	}{
		"four events in an hour":    {[]time.Duration{0, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute}, false},
		"five events exactly 24h":   {[]time.Duration{0, 6 * time.Hour, 12 * time.Hour, 18 * time.Hour, 24 * time.Hour}, true},
		"five events over 24h+1s":   {[]time.Duration{0, 6 * time.Hour, 12 * time.Hour, 18 * time.Hour, 24*time.Hour + time.Second}, false},
		"five in burst plus old":    {[]time.Duration{0, 30 * time.Hour, 31 * time.Hour, 32 * time.Hour, 33 * time.Hour, 34 * time.Hour}, true},
		"unsorted five within 24h":  {[]time.Duration{20 * time.Hour, 0, 10 * time.Hour, 5 * time.Hour, 15 * time.Hour}, true},
		"empty":                     {nil, false},
	} {
		t.Run("window/"+name, func(t *testing.T) {
			times := make([]time.Time, 0, len(tc.offsets))
			for _, d := range tc.offsets {
				times = append(times, base.Add(d))
			}
			if got := bugsinkThresholdMet(times, bugsinkOpenThreshold, bugsinkOpenWindow); got != tc.want {
				t.Fatalf("got=%v want=%v", got, tc.want)
			}
		})
	}
}

// Requirement: fleet-error-tracking.md §5: NEW Bugsink alerts wait until the issue had at least 5 events in a day,
// REGRESSED and UNMUTED open at once, read errors/outages/missing fields keep alerts waiting without dropping or
// opening them, and no readable Bugsink route falls back to opening NEW at once.
func TestBugsinkAlertOpenThreshold(t *testing.T) {
	setup := func(t *testing.T, readable bool) (*testCoordEnv, string) {
		t.Helper()
		e := openTestCoordinator(t, false)
		secretFile := filepath.Join(t.TempDir(), "alert-secret")
		if err := os.WriteFile(secretFile, []byte("invented-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FLEET_BUGSINK_ALERT_SECRET_FILE", secretFile)
		lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('invented-duty','hello-world',$1,1)`, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,duty)
			VALUES ('invented-duty',1,'invented-duty','Duty','pm','','','{"problems":{"system":true}}'::jsonb)`)

		origReadable, origKeyed, origIssueRead, origEventsRead := bugsinkReadable, bugsinkKeyed, bugsinkIssueRead, bugsinkEventsRead
		t.Cleanup(func() {
			bugsinkReadable, bugsinkKeyed, bugsinkIssueRead, bugsinkEventsRead = origReadable, origKeyed, origIssueRead, origEventsRead
		})
		bugsinkReadable = func(*Request, string) (bool, error) { return readable, nil }
		bugsinkKeyed = func(context.Context, *App) (bool, error) { return readable, nil }
		return e, "/api/bugsink/alert/invented-secret"
	}

	postAlert := func(t *testing.T, e *testCoordEnv, path, issue, reason string) bugsinkAlertReply {
		t.Helper()
		body, _ := json.Marshal(map[string]string{
			"id":               issue,
			"project_name":     "fleet-coordinator",
			"alert_reason":     reason,
			"title":            "Invented error",
			"calculated_type":  "*errors.errorString",
			"calculated_value": "boom",
		})
		code, raw := e.post(t, path, body, nil)
		if code != 200 {
			t.Fatalf("POST %s (%s): status=%d body=%s", path, reason, code, raw)
		}
		var out bugsinkAlertReply
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("decode reply %q: %v", raw, err)
		}
		return out
	}

	waitingCount := func(t *testing.T, e *testCoordEnv, issue string) (int, *string) {
		t.Helper()
		var n int
		var lastErr *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*), max(last_error) FROM bugsink_waiting_alert WHERE issue_id=$1`, issue).Scan(&n, &lastErr); err != nil {
			t.Fatal(err)
		}
		return n, lastErr
	}

	openProblemCount := func(t *testing.T, e *testCoordEnv, issue string) int {
		t.Helper()
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause=$1 AND state='open'`, bugsinkCause+issue).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	now := time.Now().UTC()

	t.Run("below threshold waits then opens at threshold", func(t *testing.T) {
		e, path := setup(t, true)
		issue := "11111111-1111-4111-8111-111111111111"
		count := 3
		bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) {
			return bugsinkIssue{EventCount: &count, Title: "Invented error"}, nil
		}
		eventsCalls := 0
		var events []time.Time
		bugsinkEventsRead = func(context.Context, *App, string, string) ([]time.Time, error) {
			eventsCalls++
			return events, nil
		}

		rep := postAlert(t, e, path, issue, "NEW")
		if !rep.OK || rep.Asked == nil || *rep.Asked {
			t.Fatalf("NEW below threshold reply: %+v", rep)
		}
		if w, _ := waitingCount(t, e, issue); w != 1 {
			t.Fatalf("expected 1 waiting row, got %d", w)
		}
		if p := openProblemCount(t, e, issue); p != 0 {
			t.Fatalf("expected 0 open problems, got %d", p)
		}

		// Pass with digested_event_count < 5 keeps waiting without even calling issue_events.
		if err := bugsinkWaitingPass(e.ctx, e.app); err != nil {
			t.Fatalf("pass (<5): %v", err)
		}
		if eventsCalls != 0 {
			t.Fatalf("expected 0 issue_events calls when digested_event_count=3, got %d", eventsCalls)
		}
		if w, _ := waitingCount(t, e, issue); w != 1 || openProblemCount(t, e, issue) != 0 {
			t.Fatalf("still waiting expected after <5 pass")
		}

		// 5 events spread over 30 hours stays waiting.
		count = 5
		events = []time.Time{now.Add(-30 * time.Hour), now.Add(-20 * time.Hour), now.Add(-10 * time.Hour), now.Add(-5 * time.Hour), now}
		if err := bugsinkWaitingPass(e.ctx, e.app); err != nil {
			t.Fatalf("pass (spread): %v", err)
		}
		if eventsCalls != 1 {
			t.Fatalf("expected 1 issue_events call, got %d", eventsCalls)
		}
		if w, _ := waitingCount(t, e, issue); w != 1 || openProblemCount(t, e, issue) != 0 {
			t.Fatalf("spread-out 5 events must stay waiting")
		}

		// 5 events within 24 hours opens the Problem and clears the waiting row.
		events = []time.Time{now.Add(-23 * time.Hour), now.Add(-18 * time.Hour), now.Add(-12 * time.Hour), now.Add(-6 * time.Hour), now}
		if err := bugsinkWaitingPass(e.ctx, e.app); err != nil {
			t.Fatalf("pass (at threshold): %v", err)
		}
		if w, _ := waitingCount(t, e, issue); w != 0 {
			t.Fatalf("expected waiting row cleared after open, got %d", w)
		}
		if p := openProblemCount(t, e, issue); p != 1 {
			t.Fatalf("expected 1 open problem at threshold, got %d", p)
		}
	})

	t.Run("REGRESSED and UNMUTED open at once", func(t *testing.T) {
		e, path := setup(t, true)
		for _, tc := range []struct {
			issue, reason string
		}{
			{"22222222-2222-4222-8222-222222222222", "REGRESSED"},
			{"33333333-3333-4333-8333-333333333333", "UNMUTED"},
		} {
			// Seed a waiting row first to verify REGRESSED/UNMUTED also clears it.
			repNew := postAlert(t, e, path, tc.issue, "NEW")
			if repNew.Asked == nil || *repNew.Asked {
				t.Fatalf("NEW %s should wait first", tc.issue)
			}
			rep := postAlert(t, e, path, tc.issue, tc.reason)
			if !rep.OK || rep.Asked == nil || !*rep.Asked {
				t.Fatalf("%s should open at once: %+v", tc.reason, rep)
			}
			if w, _ := waitingCount(t, e, tc.issue); w != 0 {
				t.Fatalf("%s should clear waiting row, got %d", tc.reason, w)
			}
			if p := openProblemCount(t, e, tc.issue); p != 1 {
				t.Fatalf("%s should open 1 problem, got %d", tc.reason, p)
			}
		}
	})

	t.Run("read error outage and missing field keep waiting", func(t *testing.T) {
		e, path := setup(t, true)
		issue := "44444444-4444-4444-8444-444444444444"
		postAlert(t, e, path, issue, "NEW")

		// 1. issue_get read error.
		bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) {
			return bugsinkIssue{}, errors.New("bugsink issue_get: http-502")
		}
		if err := bugsinkWaitingPass(e.ctx, e.app); err == nil {
			t.Fatal("expected pass error on issue_get failure")
		}
		if w, lastErr := waitingCount(t, e, issue); w != 1 || lastErr == nil || openProblemCount(t, e, issue) != 0 {
			t.Fatalf("issue_get error must keep waiting without opening: w=%d err=%v p=%d", w, lastErr, openProblemCount(t, e, issue))
		}

		// 2. Missing digested_event_count field.
		bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) {
			return bugsinkIssue{EventCount: nil, Title: "Invented error"}, nil
		}
		if err := bugsinkWaitingPass(e.ctx, e.app); err == nil {
			t.Fatal("expected pass error on missing digested_event_count")
		}
		if w, lastErr := waitingCount(t, e, issue); w != 1 || lastErr == nil || openProblemCount(t, e, issue) != 0 {
			t.Fatalf("missing field must keep waiting without opening: w=%d err=%v", w, lastErr)
		}

		// 3. issue_events read error.
		count := 6
		bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) {
			return bugsinkIssue{EventCount: &count, Title: "Invented error"}, nil
		}
		bugsinkEventsRead = func(context.Context, *App, string, string) ([]time.Time, error) {
			return nil, errors.New("bugsink issue_events: missing ingested_at")
		}
		if err := bugsinkWaitingPass(e.ctx, e.app); err == nil {
			t.Fatal("expected pass error on issue_events failure")
		}
		if w, lastErr := waitingCount(t, e, issue); w != 1 || lastErr == nil || openProblemCount(t, e, issue) != 0 {
			t.Fatalf("issue_events error must keep waiting without opening: w=%d err=%v", w, lastErr)
		}

		// 4. Gateway / connection outage (bugsinkKeyed false) keeps waiting without dropping.
		bugsinkKeyed = func(context.Context, *App) (bool, error) { return false, nil }
		if err := bugsinkWaitingPass(e.ctx, e.app); err != nil {
			t.Fatalf("unkeyed pass should return nil, got %v", err)
		}
		if w, _ := waitingCount(t, e, issue); w != 1 || openProblemCount(t, e, issue) != 0 {
			t.Fatalf("outage must keep waiting without opening")
		}
	})

	t.Run("fallback opens NEW at once without readable Bugsink route", func(t *testing.T) {
		e, path := setup(t, false)
		issue := "55555555-5555-4555-8555-555555555555"
		rep := postAlert(t, e, path, issue, "NEW")
		if !rep.OK || rep.Asked == nil || !*rep.Asked {
			t.Fatalf("fallback NEW should open at once: %+v", rep)
		}
		if w, _ := waitingCount(t, e, issue); w != 0 {
			t.Fatalf("fallback should leave 0 waiting rows, got %d", w)
		}
		if p := openProblemCount(t, e, issue); p != 1 {
			t.Fatalf("fallback should open 1 problem, got %d", p)
		}
	})

	t.Run("fallback with default bugsinkReadable when gateway unset", func(t *testing.T) {
		e := openTestCoordinator(t, false)
		secretFile := filepath.Join(t.TempDir(), "alert-secret")
		if err := os.WriteFile(secretFile, []byte("invented-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FLEET_BUGSINK_ALERT_SECRET_FILE", secretFile)
		t.Setenv("FLEET_GATEWAY_URL", "")
		lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ('invented-duty','hello-world',$1,1)`, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,duty)
			VALUES ('invented-duty',1,'invented-duty','Duty','pm','','','{"problems":{"system":true}}'::jsonb)`)
		issue := "77777777-7777-4777-8777-777777777777"
		rep := postAlert(t, e, "/api/bugsink/alert/invented-secret", issue, "NEW")
		if !rep.OK || rep.Asked == nil || !*rep.Asked {
			t.Fatalf("default bugsinkReadable with unset gateway should open at once: %+v", rep)
		}
		if w, _ := waitingCount(t, e, issue); w != 0 || openProblemCount(t, e, issue) != 1 {
			t.Fatalf("expected 0 waiting and 1 open problem, got w=%d p=%d", w, openProblemCount(t, e, issue))
		}
	})

	t.Run("resolved muted or missing clears waiting row without opening", func(t *testing.T) {
		for name, answer := range map[string]bugsinkIssue{
			"resolved": {Resolved: true},
			"muted":    {Muted: true},
			"missing":  {Missing: true},
		} {
			t.Run(name, func(t *testing.T) {
				e, path := setup(t, true)
				issue := "66666666-6666-4666-8666-666666666666"
				postAlert(t, e, path, issue, "NEW")
				ans := answer
				bugsinkIssueRead = func(context.Context, *App, string, string) (bugsinkIssue, error) {
					return ans, nil
				}
				if err := bugsinkWaitingPass(e.ctx, e.app); err != nil {
					t.Fatalf("pass: %v", err)
				}
				if w, _ := waitingCount(t, e, issue); w != 0 || openProblemCount(t, e, issue) != 0 {
					t.Fatalf("%s should clear waiting without opening: w=%d p=%d", name, w, openProblemCount(t, e, issue))
				}
			})
		}
	})
}
