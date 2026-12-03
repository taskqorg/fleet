package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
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
	t := tool{Method: method, Unit: "calls", Idempotent: !bodyAllowed, ForbiddenIsCall: new(true)}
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

// projectHTTPReply checks literal echoes and decoded JSON strings, including
// escaped field names. Suppress a reflected credential without changing the
// upstream status or passing through provider response headers.
func projectHTTPReply(data []byte, key string) []byte {
	if bytes.Contains(data, []byte(key)) {
		return []byte(`{"redacted":"upstream response echoed a credential"}`)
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
		if str, ok := t.(string); ok && strings.Contains(str, key) {
			return []byte(`{"redacted":"upstream response echoed a credential"}`)
		}
	}
}

func projectHTTPRetryAfter(value, key string) string {
	if strings.Contains(value, key) {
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
