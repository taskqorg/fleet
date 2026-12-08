package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"fleet/obs"
)

// A browser can lose its reply while the coordinator has only the arrival observation.
func TestBrowserRequestArrival(t *testing.T) {
	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
	t.Cleanup(func() { obs.SetSink(nil) })

	for _, tc := range []struct {
		name, path, site, trace string
		forward, abort, arrival bool
	}{
		{"success", "/api/ops/spend_summary", "same-origin", strings.Repeat("1", 32), true, false, true},
		{"cancelled after arrival", "/api/ops/list_membership", "same-origin", strings.Repeat("2", 32), true, true, true},
		{"edge did not forward", "/api/ops/spend_summary", "same-origin", strings.Repeat("3", 32), false, false, false},
		{"invalid trace", "/api/ops/spend_summary", "same-origin", strings.Repeat("0", 32), true, false, false},
		{"other origin", "/api/ops/spend_summary", "cross-site", strings.Repeat("4", 32), true, false, false},
		{"error tunnel excluded", "/api/errors", "same-origin", strings.Repeat("5", 32), true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spans = nil
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			handler := obs.Handler(observeBrowserRequestArrival(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.arrival {
					if len(spans) != 1 || spans[0].Name != "browser.request.arrival" || spans[0].Kind != obs.KindCheck ||
						spans[0].TraceID != tc.trace || spans[0].ParentSpanID != obs.From(r.Context()).SpanID {
						t.Fatalf("expected arrival before the handler settled: %+v", spans)
					}
				} else if len(spans) != 0 {
					t.Fatalf("unexpected arrival: %+v", spans)
				}
				if tc.abort {
					cancel()
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})), func(*http.Request) string { return "fixture_operation" })

			req := httptest.NewRequestWithContext(ctx, http.MethodPost, tc.path, nil)
			req.Header.Set("Sec-Fetch-Site", tc.site)
			req.Header.Set("traceparent", "00-"+tc.trace+"-"+strings.Repeat("a", 16)+"-01")
			edge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !tc.forward {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				handler.ServeHTTP(w, r)
			})
			edge.ServeHTTP(httptest.NewRecorder(), req)
			if !tc.forward {
				if len(spans) != 0 {
					t.Fatalf("the coordinator saw an unforwarded request: %+v", spans)
				}
				return
			}
			want := obs.OK
			if tc.abort {
				want = obs.Cancelled
			}
			if len(spans) == 0 {
				t.Fatal("the forwarded request emitted no server span")
			}
			if last := spans[len(spans)-1]; last.Kind != obs.KindServer || last.Outcome != want ||
				(tc.arrival && last.TraceID != tc.trace) {
				t.Fatalf("unexpected server span: %+v", last)
			}
		})
	}
}

func TestHTTPClientRefusalSpans(t *testing.T) {
	var span *obs.Span
	obs.SetSink(func(s *obs.Span) { span = s })
	t.Cleanup(func() { obs.SetSink(nil) })
	for _, tc := range []struct {
		status  int
		outcome string
		class   string
	}{
		{http.StatusBadRequest, obs.Refused, ""},
		{http.StatusNotFound, obs.Refused, ""},
		{http.StatusBadGateway, obs.Error, "http_5xx"},
	} {
		handler := obs.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, fail(tc.status, "Fixture"))
		}), spanName)
		span = nil
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/ops/fixture", nil))
		if rec.Code != tc.status || span == nil || span.Outcome != tc.outcome || span.ErrorClass != tc.class {
			t.Fatalf("HTTP %d: response = %d, span = %+v", tc.status, rec.Code, span)
		}
	}
}
