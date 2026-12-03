package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"fleet/contract"
)

func (g *gateway) callProjectHTTP(ctx context.Context, q *request, args map[string]json.RawMessage) *answer {
	policy := q.c.Http
	if policy == nil || policy.ValidatePolicy() != nil {
		return refusal(503, "error", "http-policy-unavailable", "the connection has no valid HTTP policy")
	}
	for name := range args {
		switch name {
		case "method", "path", "body":
		default:
			return refusal(400, "error", "bad-request", "only method, path and body are accepted")
		}
	}
	var method, path string
	if json.Unmarshal(args["method"], &method) != nil || json.Unmarshal(args["path"], &path) != nil {
		return refusal(400, "error", "bad-request", "method and path must be strings")
	}
	supported, bodyAllowed := contract.ProjectHTTPMethod(method)
	if !supported || !contract.ValidProjectHTTPPath(path) || !bodyAllowed && args["body"] != nil {
		return refusal(400, "error", "bad-request", "expected a supported method, a canonical path and a body only for writes")
	}
	if !policy.Allows(method, path) {
		return refusal(403, "error", "http-route-not-granted", "the connection does not grant this method and path")
	}
	// Build the upstream request solely from the validated policy and path, without
	// inheriting header, URL or request transformations from the tool catalogue.
	p := provider{BaseUrl: strings.TrimSuffix(policy.BaseUrl, "/"), KeyHeader: policy.Header}
	t := tool{Method: method, Unit: "calls", Idempotent: !bodyAllowed}
	c := q.c
	if bodyAllowed && c.KeyPolicy != nil {
		keyPolicy := *c.KeyPolicy
		keyPolicy.FailoverStatuses = nil
		c.KeyPolicy = &keyPolicy
	}
	a := g.call(ctx, q.connection, c, p, t, path, body{data: args["body"], uncertainOnServerError: bodyAllowed})
	a.detail = method
	return a
}

// projectHTTPAnswer retains status and accounting without recording upstream
// payloads as key diagnostics. The admitted connection's fingerprints scope
// redaction, including retired keys already held in the cache.
func (g *gateway) projectHTTPAnswer(response *http.Response, data []byte, c connection, id string, attemptedAt int64, write bool) *answer {
	status := response.StatusCode
	keys := make([][]byte, 0, len(c.Keys))
	for _, key := range c.Keys {
		if value, ok := g.value(key.Id); ok {
			keys = append(keys, []byte(value))
		}
	}
	a := &answer{status: status, body: projectHTTPReply(data, keys), key: id, attemptedAt: attemptedAt,
		retryAfter: projectHTTPRetryAfter(response.Header.Get("Retry-After"), keys), outcome: "ok"}
	switch {
	case status >= 500 && write:
		a.outcome, a.err = "unknown", fmt.Sprintf("provider-%d", status)
	case status < 200 || status >= 300:
		a.outcome, a.err = "error", fmt.Sprintf("provider-%d", status)
	}
	if status == 401 || status == 432 || status == 433 {
		message := fmt.Sprintf("The provider answered HTTP %d", status)
		a.problem, a.problemStatus = &message, status
	}
	return a
}

func containsProjectHTTPCredential(data []byte, keys [][]byte) bool {
	return slices.ContainsFunc(keys, func(key []byte) bool { return bytes.Contains(data, key) })
}

// projectHTTPReply checks literal echoes and decoded JSON strings, including
// escaped field names. Suppress a reflected credential without changing the
// upstream status or passing through provider response headers.
func projectHTTPReply(data []byte, keys [][]byte) []byte {
	const redacted = `{"redacted":"upstream response echoed a credential"}`
	if containsProjectHTTPCredential(data, keys) {
		return []byte(redacted)
	}
	if len(data) == 0 {
		return []byte("null")
	}
	if !json.Valid(data) {
		text, _ := json.Marshal(struct {
			Text string `json:"text"`
		}{string(data)})
		return text
	}
	if !bytes.ContainsRune(data, '\\') {
		return data
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	for {
		t, err := dec.Token()
		if err != nil {
			return data // JSON syntax was already validated
		}
		if str, ok := t.(string); ok && containsProjectHTTPCredential([]byte(str), keys) {
			return []byte(redacted)
		}
	}
}

func projectHTTPRetryAfter(value string, keys [][]byte) string {
	if containsProjectHTTPCredential([]byte(value), keys) {
		return ""
	}
	if _, err := strconv.ParseUint(value, 10, 63); err == nil {
		return value
	}
	if _, err := http.ParseTime(value); err == nil {
		return value
	}
	return ""
}
