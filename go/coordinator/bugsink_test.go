package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/obs"
)

func (e *testCoordEnv) post(t *testing.T, path string, body []byte, headers map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(e.ctx, "POST", e.server.URL+path, bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func envelope(dsn string, event map[string]any) []byte {
	ev, _ := json.Marshal(event)
	return []byte(`{"event_id":"0123456789abcdef0123456789abcdef","dsn":"` + dsn + `","sdk":{"name":"sentry.javascript.browser"},"trace":{"user_id":"spoof@x"}}` + "\n" +
		`{"type":"event","length":` + fmt.Sprint(len(ev)) + `}` + "\n" + string(ev) + "\n" +
		`{"type":"session"}` + "\n" + `{"did":"spoof@x"}` + "\n" +
		`{"type":"client_report"}` + "\n" + `{"discarded_events":[]}` + "\n")
}

// Requirement: fleet-error-tracking.md, project mapping: errors.bugsink takes Bugsink project names only. Risk: a typo
// or an injected string becomes a mapping that never matches, silently.
func TestErrorsSetting(t *testing.T) {
	s, unknown, err := projectSettings(doc{"errors": doc{"bugsink": []any{"fleet-web", "fleet-coordinator"}}})
	if err != nil || len(unknown) != 0 || len(anys(mapOf(s["errors"])["bugsink"])) != 2 {
		t.Fatalf("%v %v %v", s["errors"], unknown, err)
	}
	if s, _, _ := projectSettings(doc{}); len(anys(mapOf(s["errors"])["bugsink"])) != 0 {
		t.Fatalf("default: %v", s["errors"])
	}
	if s, _, err := projectSettings(doc{"errors": doc{"ignore": []any{"ResizeObserver loop"}}}); err != nil || len(anys(mapOf(s["errors"])["ignore"])) != 1 {
		t.Fatalf("ignore: %v %v", s["errors"], err)
	}
	for _, bad := range []any{"", " ", 3} {
		if _, _, err := projectSettings(doc{"errors": doc{"ignore": []any{bad}}}); err == nil || !strings.Contains(err.Error(), "errors.ignore") {
			t.Fatalf("ignore %v: %v", bad, err)
		}
	}
	for _, bad := range []any{"Fleet Web", "", 3, "../x"} {
		if _, _, err := projectSettings(doc{"errors": doc{"bugsink": []any{bad}}}); err == nil || !strings.Contains(err.Error(), "errors.bugsink") {
			t.Fatalf("%v: %v", bad, err)
		}
	}
}

// Requirement: fleet-error-tracking.md, Owner Needs you: a problem closes when issue_get reports the issue resolved or
// Bugsink's own 404; any other answer (a gateway refusal's 404, an unreadable reply) is an error. Risk: a moved API or a
// refused tool withdraws every held problem at once.
func TestIssueClosed(t *testing.T) {
	code := func(s string) *string { return &s }
	for name, c := range map[string]struct {
		line         contract.CallLine
		closed, fail bool
	}{
		"resolved":     {contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"is_resolved":true}`)}, true, false},
		"open":         {contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"is_resolved":false}`)}, false, false},
		"no field":     {contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{}`)}, false, true},
		"bugsink 404":  {contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: code("http-404"), Output: json.RawMessage(`{"detail":"No Issue matches the given query."}`)}, true, false},
		"other 404":    {contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: code("http-404"), Output: json.RawMessage(`{"text":"Not Found"}`)}, false, true},
		"unknown tool": {contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: code("unknown-tool"), Output: json.RawMessage(`{"detail":"x"}`)}, false, true},
	} {
		closed, err := issueClosed(c.line, "i")
		if closed != c.closed || (err != nil) != c.fail {
			t.Fatalf("%s: %v %v", name, closed, err)
		}
	}
}

// Requirement: fleet-error-tracking.md, agent read access: the gateway reads Bugsink at FLEET_BUGSINK_INGEST, the one
// loopback setting the tunnel uses too, and other providers keep their catalogue address. Risk: moving Bugsink's port
// breaks agent reads and the resolution pass until a code release.
func TestSnapshotProviders(t *testing.T) {
	t.Setenv("FLEET_BUGSINK_INGEST", "")
	if got := snapshotProviders()[bugsinkConn].BaseUrl; got != "http://127.0.0.1:9510" {
		t.Fatalf("default %s", got)
	}
	t.Setenv("FLEET_BUGSINK_INGEST", "http://127.0.0.1:9999/")
	p := snapshotProviders()
	if p[bugsinkConn].BaseUrl != "http://127.0.0.1:9999" || p["github"].BaseUrl != "https://api.github.com" || gatewayProviders[bugsinkConn].BaseUrl != "http://127.0.0.1:9510" {
		t.Fatalf("override: %s %s %s", p[bugsinkConn].BaseUrl, p["github"].BaseUrl, gatewayProviders[bugsinkConn].BaseUrl)
	}
}

// Requirement: fleet-error-tracking.md §2, browser departure classification: validated traced page-departure
// interruptions route to browser.request.departure telemetry checks instead of Bugsink error issues, while true
// request-edge failures and incomplete departure evidence stay forwarded to Bugsink. Risk: pagehide alone suppresses
// real failures or loses operational visibility of departure interruptions.
func TestTunnelBrowserDeparture(t *testing.T) {
	dsnStr := "https://abc123@bugsink.ufobe.com/1"
	dsn, ok := parseDSN(dsnStr)
	if !ok {
		t.Fatal("parseDSN failed")
	}
	trace1 := "a15209e39eaa50f6f167c137663b3e36"
	trace2 := "b6995195b58920860dff96bc2113ece3"

	// Validated transport and 2xx reply departures are routed out of Bugsink and recorded as telemetry checks.
	for _, tc := range []struct {
		name        string
		tags        map[string]string
		release     string
		wantRelease string
		wantStage   string
		wantCode    string
	}{
		{
			name: "transport pagehide",
			tags: map[string]string{
				"source": "request-departure", "operation": "home_view", "failure": "transport",
				"trace_id": trace2, "document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
			release: "1.261210.23", wantRelease: "1.261210.23",
		},
		{
			name: "reply body_aborted pagehide",
			tags: map[string]string{
				"source": "request-departure", "operation": "balance_summary", "failure": "reply",
				"reply_stage": "body_aborted", "status": "200", "trace_id": trace1, "document_departure": "pagehide",
				"departure_evidence": "signal_abort",
			},
			release: "1.261210.23", wantRelease: "1.261210.23", wantStage: "body_aborted", wantCode: "200",
		},
		{
			name: "departure retains span and omits invalid release text",
			tags: map[string]string{
				"source": "request-departure", "operation": "home_view", "failure": "transport",
				"trace_id": trace2, "document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
			release: "1.261210.23 unexpected browser text",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := map[string]any{"level": "info", "release": tc.release, "tags": tc.tags}
			out, items, deps, err := tunnelEnvelope(envelope(dsnStr, ev), dsn, "person@example.com")
			if err != nil {
				t.Fatalf("tunnelEnvelope: %v", err)
			}
			// envelope() also includes one client_report; the event itself must not be forwarded.
			if items != 1 || bytes.Contains(out, []byte(`"type":"event"`)) {
				t.Fatalf("expected departure event not forwarded to Bugsink, items=%d out=%s", items, out)
			}
			if len(deps) != 1 {
				t.Fatalf("expected 1 departure, got %+v", deps)
			}
			var spans []*obs.Span
			obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
			t.Cleanup(func() { obs.SetSink(nil) })
			recordBrowserDeparture("person@example.com", deps[0])
			if len(spans) != 1 {
				t.Fatalf("expected 1 span, got %d", len(spans))
			}
			s := spans[0]
			if !obs.Valid(s) || s.Name != "browser.request.departure" || s.Kind != obs.KindCheck ||
				s.Outcome != obs.Cancelled || s.TraceID != tc.tags["trace_id"] || s.Actor != "person@example.com" ||
				s.Attrs["fleet.operation"] != tc.tags["operation"] || s.Attrs["fleet.failure"] != tc.tags["failure"] ||
				s.Attrs["fleet.document_departure"] != "pagehide" || s.Attrs["fleet.reply_stage"] != tc.wantStage ||
				s.Attrs["http.response.status_code"] != tc.wantCode || s.Attrs["fleet.app_release"] != tc.wantRelease {
				t.Fatalf("unexpected span: %+v", s)
			}
		})
	}

	// True failures and incomplete departure evidence must still be forwarded to Bugsink.
	for _, tc := range []struct {
		name string
		tags map[string]any
	}{
		{
			name: "request-edge with pagehide alone",
			tags: map[string]any{
				"source": "request-edge", "operation": "home_view", "failure": "transport",
				"trace_id": trace2, "document_departure": "pagehide",
			},
		},
		{
			name: "true transport without departure",
			tags: map[string]any{"source": "request-edge", "operation": "home_view", "failure": "transport", "trace_id": trace2},
		},
		{
			name: "legacy departure without signal evidence",
			tags: map[string]any{
				"source": "request-departure", "operation": "home_view", "failure": "transport",
				"trace_id": trace2, "document_departure": "pagehide",
			},
		},
		{
			name: "transport with numeric status",
			tags: map[string]any{
				"source": "request-departure", "operation": "home_view", "failure": "transport", "status": 502,
				"trace_id": trace2, "document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
		},
		{
			name: "transport with null reply stage",
			tags: map[string]any{
				"source": "request-departure", "operation": "home_view", "failure": "transport", "reply_stage": nil,
				"trace_id": trace2, "document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
		},
		{
			name: "body read failure during departure",
			tags: map[string]any{
				"source": "request-departure", "operation": "balance_summary", "failure": "reply",
				"reply_stage": "body_read", "status": "200", "trace_id": trace1, "document_departure": "pagehide",
				"departure_evidence": "signal_abort",
			},
		},
		{
			name: "http 502 even if tagged request-departure",
			tags: map[string]any{
				"source": "request-departure", "operation": "home_view", "failure": "http",
				"status": "502", "trace_id": trace2, "document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
		},
		{
			name: "json_parse reply cannot be departure",
			tags: map[string]any{
				"source": "request-departure", "operation": "balance_summary", "failure": "reply",
				"reply_stage": "json_parse", "status": "200", "trace_id": trace1, "document_departure": "pagehide",
				"departure_evidence": "signal_abort",
			},
		},
		{
			name: "missing trace_id stays forwarded",
			tags: map[string]any{
				"source": "request-departure", "operation": "home_view", "failure": "transport",
				"document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
		},
		{
			name: "all-zero trace_id stays forwarded",
			tags: map[string]any{
				"source": "request-departure", "operation": "home_view", "failure": "transport",
				"trace_id": strings.Repeat("0", 32), "document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
		},
		{
			name: "unknown operation stays forwarded",
			tags: map[string]any{
				"source": "request-departure", "operation": "unknown_op", "failure": "transport",
				"trace_id": trace2, "document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
		},
		{
			name: "write operation stays forwarded",
			tags: map[string]any{
				"source": "request-departure", "operation": "task_create", "failure": "transport",
				"trace_id": trace2, "document_departure": "pagehide", "departure_evidence": "signal_abort",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := map[string]any{"level": "error", "tags": tc.tags}
			out, items, deps, err := tunnelEnvelope(envelope(dsnStr, ev), dsn, "person@example.com")
			if err != nil {
				t.Fatalf("tunnelEnvelope: %v", err)
			}
			if len(deps) != 0 || items != 2 || !bytes.Contains(out, []byte(`"type":"event"`)) {
				t.Fatalf("expected event forwarded to Bugsink, items=%d deps=%+v", items, deps)
			}
		})
	}
}
