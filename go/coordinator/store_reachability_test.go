package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

func TestStoreReachabilityEvidence(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host, store = "store-owner", "store-fixture"
	secret := e.registerHost(t, host)
	foreign := e.registerHost(t, "foreign-host")
	lifecycleSQL(t, e, `INSERT INTO store (id,host_id,bucket,endpoint,state) VALUES ($1,$2,'fleet','http://127.0.0.1','unreachable')`, store, host)
	var report, commit, poll *obs.Span
	obs.SetSink(func(s *obs.Span) {
		switch s.Name {
		case "store.report":
			report = s
		case "store.commit":
			if commit != nil {
				t.Error("duplicate store commit")
			}
			commit = s
		case "POST /api/hosts/poll":
			poll = s
		}
	})
	t.Cleanup(func() { obs.SetSink(nil) })
	handler := obs.Handler(e.app.routes(), spanName)
	send := func(host, secret string, reachable bool, probe any, settlement, reason, before, after string) {
		t.Helper()
		report, commit, poll = nil, nil, nil
		body := doc{"hostId": host, "platform": "linux", "stores": []doc{{"id": store, "reachable": reachable}}}
		var wantProbe string
		if probe != nil {
			body["storeProbeTrace"] = probe
			if id, ok := probe.(string); ok && obs.ValidTraceID(id) {
				wantProbe = id
			}
		}
		req := httptest.NewRequest(http.MethodPost, "/api/hosts/poll?wait=1ms", bytes.NewReader(jsonBytes(body)))
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != 200 || report == nil || poll == nil || report.TraceID != poll.TraceID ||
			report.Attrs["fleet.store_probe_trace"] != wantProbe || report.Attrs["fleet.store_key"] != obs.StoreKey(store) ||
			poll.Attrs["fleet.store_settlement"] != settlement {
			t.Fatalf("HTTP %d, report = %+v, poll = %+v", rec.Code, report, poll)
		}
		if reason == "" {
			if commit != nil {
				t.Fatalf("unexpected commit: %v", commit.Attrs)
			}
			return
		}
		if commit == nil || commit.TraceID != report.TraceID || commit.Attrs["fleet.store_probe_trace"] != wantProbe ||
			commit.Attrs["fleet.store_commit_reason"] != reason || commit.Attrs["fleet.store_host"] != host ||
			commit.Attrs["fleet.store_before"] != before || commit.Attrs["fleet.store_after"] != after ||
			commit.Attrs["fleet.store_observed_at"] == "" {
			t.Fatalf("unexpected commit: %+v", commit)
		}
	}
	first, second, third := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	send(host, secret, true, first, "committed", "positive_report", "unreachable", "reachable")
	send(host, secret, true, second, "debounced", "", "", "") // probe trace alone does not flush
	send("foreign-host", foreign, false, third, "unchanged", "", "", "")
	send(host, secret, false, third, "committed", "negative_report", "reachable", "unreachable")
	send(host, secret, false, third, "debounced", "", "", "")
	send(host, secret, true, nil, "committed", "positive_report", "unreachable", "reachable")

	lifecycleSQL(t, e, `UPDATE store SET observed_at = now() - interval '3 minutes' WHERE id=$1`, store)
	commit = nil
	ctx, pass := obs.Start(e.ctx, "pass.placement", obs.KindPass)
	sweep := func() error {
		return e.app.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return storesSweepUnreachable(q, storeUnseenMS)
		})
	}
	if err := sweep(); err != nil {
		t.Fatal(err)
	}
	if commit == nil || commit.TraceID != pass.TraceID || commit.Attrs["fleet.store_commit_reason"] != "stale_sweep" ||
		commit.Attrs["fleet.store_before"] != "reachable" || commit.Attrs["fleet.store_after"] != "unreachable" ||
		commit.Attrs["fleet.store_probe_trace"] != "" {
		t.Fatalf("unexpected sweep commit: %+v", commit)
	}
	lastPositive, err := time.Parse(time.RFC3339Nano, commit.Attrs["fleet.store_observed_at"])
	if err != nil || time.Since(lastPositive) < 3*time.Minute {
		t.Fatalf("sweep lost the last positive observation time: %v, %v", lastPositive, err)
	}
	commit = nil
	if err := sweep(); err != nil || commit != nil {
		t.Fatalf("duplicate sweep emitted a commit: %+v, %v", commit, err)
	}
	pass.End(nil)

	rollback := errors.New("fixture rollback")
	err = e.app.store.Write(e.ctx, nil, []string{"host:" + host}, func(q *Request) error {
		wrote, err := storeObserve(q, db.ArtStoreObserveParams{ID: store, HostID: host, Reachable: true}, first)
		if err != nil || !wrote {
			t.Fatalf("fixture write before rollback = %t, %v", wrote, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) || commit != nil {
		t.Fatalf("rolled back store update emitted a commit: %+v, %v", commit, err)
	}
	var state string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM store WHERE id=$1", store).Scan(&state); err != nil || state != "unreachable" {
		t.Fatalf("state after rollback = %q, %v", state, err)
	}
}

func TestStoreReachabilityWindow(t *testing.T) {
	const store = "store-fixture"
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, err := io.ReadAll(r.Body)
		args := r.URL.Query()
		if err != nil || args.Get("param_store") != obs.StoreKey(store) || args.Get("param_from") != "1000" ||
			args.Get("param_before") != "2000" || args.Get("param_limit") != "501" ||
			!strings.Contains(string(query), "attrs['fleet.store_key'] = {store:String}") ||
			!strings.Contains(string(query), "start < fromUnixTimestamp64Milli({before:Int64})") {
			t.Error("store lookup did not bind its store, time and row bounds")
		}
		for i := 0; i < 501; i++ {
			fmt.Fprintln(w, `{"Name":"store.commit","Kind":"check","Service":"coordinator","Visible":1}`)
		}
	}))
	t.Cleanup(ch.Close)
	old := spanStore
	spanStore = &obs.ClickHouse{URL: ch.URL}
	t.Cleanup(func() { spanStore = old })
	req := contract.TelemetryTraceRequest{StoreWindow: &contract.TelemetryStoreWindow{StoreId: store, FromMs: 1000, BeforeMs: 2000}}
	out, err := telemetryTrace(&Request{person: &Person{}}, &req)
	if err != nil || len(out.Spans) != 0 || out.Truncated != nil {
		t.Fatalf("store window exposed system evidence without full access: %d spans, %v", len(out.Spans), err)
	}
	out, err = telemetryTrace(&Request{person: &Person{Owner: true}}, &req)
	if err != nil || len(out.Spans) != 500 || out.Truncated == nil || !*out.Truncated || out.TraceId != nil {
		t.Fatalf("store window returned %d spans without the expected truncation marker: %v", len(out.Spans), err)
	}
}
