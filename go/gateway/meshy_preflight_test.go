package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"fleet/contract"
)

func meshyPreflightKeepsLegacyCallsAndUsesExistingGrant(t *testing.T) {
	type observed struct{ method, path, body, key string }
	calls := make(chan observed, 8)
	var v2Calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls <- observed{r.Method, r.URL.Path, string(raw), r.Header.Get("Authorization")}
		w.Header().Set("Connection", "close")
		switch r.URL.Path {
		case "/openapi/v1/image-to-3d":
			io.WriteString(w, `{"result":"abcd"}`)
		case "/openapi/v1/balance":
			io.WriteString(w, `{"balance":99}`)
		case "/openapi/v1/image-to-3d/abcd":
			io.WriteString(w, `{"id":"abcd","status":"SUCCEEDED","consumed_credits":5,"model_urls":{"glb":"https://fixture.invalid/legacy.glb"}}`)
		case "/openapi/v2/balance":
			switch v2Calls.Add(1) {
			case 2:
				w.Header().Set("Retry-After", "invented-upstream-private-error")
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"error":"invented-upstream-private-error","details":{"url":"https://fixture.invalid/private"}}`)
			case 3:
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
			case 4:
				w.Header().Set("Retry-After", "invented-upstream-private-error")
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusServiceUnavailable)
				io.WriteString(w, `{"error":"invented-upstream-private-error","details":{"url":"https://fixture.invalid/private"}}`)
			case 5:
				w.Header().Set("Retry-After", "invented-upstream-private-error")
				w.Header().Set("Content-Length", fmt.Sprint(providerBytes+1))
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":"invented-upstream-private-error"}`)
			case 6:
				io.WriteString(w, `{"balance":{"account":"invented-private-metadata"}}`)
			case 7:
				io.WriteString(w, `{"balance":100,"balance":200}`)
			case 8:
				io.WriteString(w, `{"balance":100,"Balance":200}`)
			case 9:
				io.WriteString(w, `{"Balance":100}`)
			case 10:
				io.WriteString(w, `{"balance":-1}`)
			case 11:
				io.WriteString(w, `{"balance":1.5}`)
			default:
				io.WriteString(w, `{"balance":100,"account":"invented-private-metadata","consumed_credits":29}`)
			}
		default:
			t.Errorf("unexpected provider route %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	const first, second, worker = "invented-preflight-first", "invented-preflight-second", "invented-worker"
	keys := []keyState{{first, "active"}, {second, "active"}}
	gw := newFixture(t, upstream.URL, first, second)
	const connection = contract.MeshyV2ReadConnection
	keyDir := filepath.Join(gw.config.KeysDir, connection)
	if err := os.Mkdir(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{first, second} {
		if err := os.WriteFile(filepath.Join(keyDir, fp(key)), []byte(key), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const ungranted = "invented-hub-without-grant"
	snapshot := testSnapshot(upstream.URL, keys, []string{testToken, worker, ungranted}, "all")
	tokens := snapshot["tokens"].([]map[string]any)
	tokens[0]["agentHub"] = true
	tokens[0]["connections"] = []string{connection, "other-meshy"}
	tokens[1]["connections"] = []string{connection}
	tokens[2]["agentHub"] = true
	providers := snapshot["providers"].(map[string]any)
	providers["meshy"] = map[string]any{"baseUrl": upstream.URL, "tools": map[string]any{
		"image_to_3d": map[string]any{"method": "POST", "path": "/openapi/v1/image-to-3d", "unit": "credits",
			"job": map[string]any{"id": "result", "read": "job_status", "keepHours": 72}, "idempotent": false},
		"job_status": map[string]any{"method": "GET", "path": "/openapi/v1/image-to-3d/{jobId}", "unit": "credits",
			"pathPatterns": map[string]string{"jobId": "^[0-9a-f-]+$"}, "idempotent": true,
			"usageField": "consumed_credits", "usageWhen": map[string]any{"field": "status", "equals": "SUCCEEDED", "or": []string{"FAILED", "CANCELED", "EXPIRED"}}, "usageOnce": "jobId"},
		"balance": map[string]any{"method": "GET", "path": "/openapi/v1/balance", "unit": "calls", "idempotent": true},
	}}
	connections := snapshot["connections"].(map[string]any)
	connections[connection] = map[string]any{"provider": "meshy", "tools": []string{"image_to_3d", "job_status", "balance"},
		"intake": "all", "keys": field(connections, "tavily", "keys"), "keyPolicy": map[string]any{"strategy": contract.GatewayKeyStrategyRoundRobin, "failoverStatuses": []int{503}}}
	connections["other-meshy"] = connections[connection]
	gw.write(snapshot)
	gw.adoptWritten()

	var accountRef, probedKey, originalSubmitKey string
	for _, check := range []struct {
		tool, token, input, method, path, field, value string
		status                                         int
	}{
		{"image_to_3d", testToken, `{"image_url":"https://fixture.invalid/legacy.png"}`, "POST", "/openapi/v1/image-to-3d", "result", "abcd", 200},
		{"job_status", testToken, `{"jobId":"abcd"}`, "GET", "/openapi/v1/image-to-3d/abcd", "status", "SUCCEEDED", 200},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "balance", "100", 200},
		{"job_status" + contract.MeshyV2ReadSuffix, testToken, `{"jobId":"abcd"}`, "", "", "error", "unknown-tool", 404},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-401", 401},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-unreachable", 502},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-503", 503},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-429", 429},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-body", 502},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-body", 502},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-body", 502},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-body", 502},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-body", 502},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "error", "provider-body", 502},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{}`, "GET", "/openapi/v2/balance", "balance", "100", 200},
		{"balance" + contract.MeshyV2ReadSuffix, worker, `{}`, "", "", "error", "unknown-tool", 404},
		{"image_to_3d" + contract.MeshyV2ReadSuffix, testToken, `{}`, "", "", "error", "unknown-tool", 404},
		{"recent_tasks" + contract.MeshyV2ReadSuffix, testToken, `{}`, "", "", "error", "unknown-tool", 404},
		{"balance" + contract.MeshyV2ReadSuffix, ungranted, `{}`, "", "", "error", "not-granted", 403},
		{"balance" + contract.MeshyV2ReadSuffix, testToken, `{"jobId":"abcd"}`, "", "", "error", "bad-request", 400},
		{"balance", testToken, `{}`, "GET", "/openapi/v1/balance", "balance", "99", 200},
	} {
		status, headers, out := gw.raw("POST", "/v1/call/"+connection+"/"+check.tool, "Bearer "+check.token, check.input)
		expect(t, status, check.status, check.tool)
		preflight := strings.HasSuffix(check.tool, contract.MeshyV2ReadSuffix)
		value := out[check.field]
		if preflight && check.status == http.StatusOK {
			expect(t, out["apiVersion"], "v2", "proof version")
			ref, _ := out["accountRef"].(string)
			if ref == "" || ref == fp(first) || ref == fp(second) {
				t.Fatal("preflight did not return an opaque account reference")
			}
			if accountRef == "" {
				accountRef = ref
			}
			expect(t, ref, accountRef, "both reads identify the same key")
			value = field(out, "result", check.field)
			expect(t, field(out, "result", "account"), nil, "provider account metadata stays out of evidence")
			expect(t, field(out, "result", "consumed_credits"), nil, "provider credit metadata stays out of evidence")
		}
		if preflight && (check.status == 401 || check.status == 429 || check.status == 503) {
			expect(t, out["reason"], "The Meshy v2 compatibility read did not produce a receipt", "provider error text is not returned")
			expect(t, out["details"], nil, "provider error data is not returned")
			expect(t, headers.Get("Retry-After"), "", "provider private header data is not returned")
		}
		if check.field != "" {
			expect(t, fmt.Sprint(value), check.value, check.tool+" reply")
		}
		if check.path == "" {
			expect(t, len(calls), 0, check.tool+" refusal must precede the provider")
			continue
		}
		expect(t, len(calls), 1, check.tool+" must reach the provider once")
		sent := <-calls
		expect(t, []any{sent.method, sent.path}, []any{check.method, check.path}, check.tool+" provider route")
		if preflight {
			if probedKey == "" {
				probedKey = sent.key
			}
			expect(t, sent.key == probedKey, true, "one selected key for preflight")
			line := lastLine(t, gw)
			expect(t, []any{line["disabled"], line["keyProblem"], line["keyFingerprint"], line["usage"], line["usageKey"], line["meshyV2Read"]},
				[]any{nil, nil, nil, nil, nil, true}, "preflight does not change production key health or spend")
		}
		if check.tool == "job_status" {
			line := lastLine(t, gw)
			expect(t, line["usageKey"], connection+":abcd", "v1 usage identity")
			expect(t, field(line, "usage", "amount"), float64(5), "v1 usage amount")
			expect(t, sent.key != originalSubmitKey, true, "normal status uses round-robin")
		}
		if check.method == "POST" {
			originalSubmitKey = sent.key
			expect(t, sent.body, check.input, "legacy submit body")
		}
		if check.tool == "balance" {
			expect(t, sent.key == originalSubmitKey, true, "preflight does not change normal round-robin or cooldown")
		}
	}
	// Use the same HTTP client as the Hub to cover the opt-in suffix end to end.
	line := contract.GatewayCall(context.Background(), contract.GatewayTarget{
		URL: "http://" + gw.address, Token: testToken, Idempotent: true,
	}, connection, "balance"+contract.MeshyV2ReadSuffix, []byte(`{}`))
	expect(t, line.Status, int64(200), "Hub client status")
	expect(t, line.Outcome, contract.CallOutcomeOk, "Hub client outcome")
	var proof map[string]any
	if err := json.Unmarshal(line.Output, &proof); err != nil {
		t.Fatal(err)
	}
	expect(t, proof["apiVersion"], "v2", "Hub client version")
	expect(t, proof["accountRef"], accountRef, "Hub client account match")
	expect(t, proof["callId"], line.CallId, "Hub client receipt matches the call")
	expect(t, len(calls), 1, "Hub client uses one provider call")
	expect(t, (<-calls).path, "/openapi/v2/balance", "Hub client provider path")

	status, _, out := gw.raw("POST", "/v1/call/other-meshy/balance"+contract.MeshyV2ReadSuffix, "Bearer "+testToken, `{}`)
	expect(t, status, 404, "preflight refuses another Meshy connection")
	expect(t, out["error"], "unknown-tool", "no fallback to ordinary call")
	expect(t, len(calls), 0, "alternate connection never reaches a provider")
}
