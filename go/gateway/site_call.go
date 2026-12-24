package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"fleet/contract"
)

// Site operations (docs/designs/fleet-project-access.md#outside-agent-site-operations): site_call runs one operation of a
// site's catalog through a project-http connection. Only the coordinator's own token reaches it (coordinatorRequires),
// after it checked the site grant of the person whose outside agent or Fleet run calls; the gateway reads the catalog with the connection's
// credential, which never leaves PDS18, and refuses an operation the catalog does not name.

const (
	siteCatalogPath  = "/api/admin/catalog"
	siteActorHeader  = "X-Fleet-Actor"
	siteCallIDHeader = "X-Fleet-Call-Id"
	siteLevelHeader  = "X-Fleet-Grant-Level"
	siteRunHeader    = "X-Fleet-Run"
	siteCatalogBytes = 1 << 20
)

var (
	// siteSetHeaders: every header site_call or send sets on a site request, canonical.
	siteSetHeaders    = []string{"Accept", "Content-Type", siteActorHeader, siteCallIDHeader, siteLevelHeader, siteRunHeader}
	siteOperationName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,99}$`)
	siteActorEmail    = regexp.MustCompile(`^[^\s@<>"]{1,200}@[A-Za-z0-9.-]{1,200}$`)
	siteRunID         = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	sitePathParam     = regexp.MustCompile(`\{([A-Za-z][A-Za-z0-9_]{0,63})\}`)
	sitePathValue     = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,200}$`)
)

// siteOperation: one entry of the site's catalog (GET /api/admin/catalog answers {"operations": [...]}).
type siteOperation struct {
	Name      string `json:"name"`
	Method    string `json:"method"`
	Path      string `json:"path"`
	Access    string `json:"access"`
	OwnerOnly bool   `json:"ownerOnly"`
}

// siteFind reads the catalog's operation name; ok false when the catalog is malformed.
func siteFind(data []byte, name string) (op siteOperation, found, ok bool) {
	var catalog struct {
		Operations []siteOperation `json:"operations"`
	}
	if json.Unmarshal(data, &catalog) != nil || catalog.Operations == nil {
		return op, false, false
	}
	for _, o := range catalog.Operations {
		if o.Name == name {
			return o, true, true
		}
	}
	return op, false, true
}

// siteRequest builds the operation's path, query and body from params: each {name} in the catalog path takes the
// param of that name; the rest go to the query string of a GET or HEAD, or to the JSON body of a write method.
func siteRequest(op siteOperation, params map[string]json.RawMessage) (path string, data []byte, err error) {
	rest := map[string]json.RawMessage{}
	for k, v := range params {
		rest[k] = v
	}
	path = sitePathParam.ReplaceAllStringFunc(op.Path, func(m string) string {
		name := m[1 : len(m)-1]
		raw, ok := rest[name]
		delete(rest, name)
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if !ok || dec.Decode(&v) != nil {
			err = fmt.Errorf("param %s is required", name)
			return ""
		}
		text := fmt.Sprint(v)
		if _, scalar := v.(string); !scalar {
			if _, number := v.(json.Number); !number {
				text = ""
			}
		}
		if !sitePathValue.MatchString(text) {
			err = fmt.Errorf("param %s must be a plain id", name)
		}
		return text
	})
	if err != nil {
		return "", nil, err
	}
	if !contract.ValidProjectHTTPPath(path) {
		return "", nil, fmt.Errorf("the catalog path of %s is not a canonical path", op.Name)
	}
	if _, bodyAllowed := contract.ProjectHTTPMethod(op.Method); bodyAllowed {
		data, _ = json.Marshal(rest)
		return path, data, nil
	}
	query := url.Values{}
	for k, raw := range rest {
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			return "", nil, fmt.Errorf("param %s is not JSON", k)
		}
		switch x := v.(type) {
		case nil:
		case string:
			query.Set(k, x)
		case json.Number, bool:
			query.Set(k, fmt.Sprint(x))
		default:
			return "", nil, fmt.Errorf("param %s of a %s operation must be a string, number or boolean", k, op.Method)
		}
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return path, nil, nil
}

// callSite serves site_call {operation, params?, actor, level, run?}: catalog read, refusals, then the one upstream request
// with the person, the Fleet run and the call id in its headers. The spool line's detail names the operation, route, run and person; no
// params and no reply body are recorded.
func (g *gateway) callSite(ctx context.Context, q *request, args map[string]json.RawMessage) *answer {
	policy := q.c.Http
	if policy == nil || policy.ValidatePolicy() != nil {
		return refusal(503, "error", "http-policy-unavailable", "the connection has no valid HTTP policy")
	}
	// The credential header must not be one set on the request after it (send applies these headers last), or the
	// credential would be replaced or would replace a Fleet header.
	if h := http.CanonicalHeaderKey(deref(policy.Header)); slices.Contains(siteSetHeaders, h) {
		return refusal(503, "error", "http-policy-unavailable", "the connection's credential header "+h+" is a header site_call sets")
	}
	for name := range args {
		switch name {
		case "operation", "params", "actor", "level", "run":
		default:
			return refusal(400, "error", "bad-request", "only operation, params, actor, level and run are accepted")
		}
	}
	var operation, actor, level string
	if json.Unmarshal(args["operation"], &operation) != nil || !siteOperationName.MatchString(operation) ||
		json.Unmarshal(args["actor"], &actor) != nil || !siteActorEmail.MatchString(actor) ||
		json.Unmarshal(args["level"], &level) != nil || level != "read" && level != "write" {
		return refusal(400, "error", "bad-request", "expected an operation name, the actor's email and level read or write")
	}
	params := map[string]json.RawMessage{}
	if raw, ok := args["params"]; ok && string(raw) != "null" && json.Unmarshal(raw, &params) != nil {
		return refusal(400, "error", "bad-request", "params must be a JSON object")
	}
	run := ""
	if raw, ok := args["run"]; ok && (json.Unmarshal(raw, &run) != nil || !siteRunID.MatchString(run)) {
		return refusal(400, "error", "bad-request", "run must be an execution id")
	}
	by := "actor: " + actor
	if run != "" {
		by = "run: " + run + "; " + by
	}
	detail := func(route string) string {
		return fmt.Sprintf("operation: %s; %s%s", operation, route, by)
	}
	if !policy.Allows(http.MethodGet, siteCatalogPath) {
		a := refusal(403, "error", "http-route-not-granted", "the connection does not grant GET "+siteCatalogPath)
		a.detail = detail("")
		return a
	}
	p := provider{BaseUrl: strings.TrimSuffix(policy.BaseUrl, "/"), KeyHeader: policy.Header}
	headers := map[string]string{"Accept": "application/json", siteActorHeader: actor, siteCallIDHeader: q.id, siteLevelHeader: level}
	if run != "" {
		headers[siteRunHeader] = run
	}
	catalog := g.call(ctx, q.connection, q.c, p, tool{Method: http.MethodGet, Unit: "calls", Idempotent: true, Headers: headers},
		siteCatalogPath, body{})
	if catalog.outcome != "ok" {
		a := refusal(502, "error", "site-catalog-unavailable", fmt.Sprintf("the site catalog answered %d", catalog.status))
		a.key, a.attemptedAt, a.detail = catalog.key, catalog.attemptedAt, detail("")
		return a
	}
	op, found, ok := siteFind(catalog.body, operation)
	switch {
	case !ok || len(catalog.body) > siteCatalogBytes:
		return withDetail(refusal(502, "error", "site-catalog-invalid", "the site catalog is not {\"operations\": [...]}"), detail(""))
	case !found:
		return withDetail(refusal(403, "error", "site-operation-unknown", "the site catalog has no operation "+operation), detail(""))
	case op.OwnerOnly:
		return withDetail(refusal(403, "error", "site-operation-owner-only", operation+" is owner-only on the site"), detail(""))
	case op.Access != "read" && op.Access != "write":
		return withDetail(refusal(502, "error", "site-catalog-invalid", operation+" has no access read or write"), detail(""))
	case op.Access == "write" && level != "write":
		return withDetail(refusal(403, "error", "site-operation-not-granted", operation+" writes; the grant reads"), detail(""))
	}
	// One write criterion: the catalog's access. A read entry with PUT, PATCH or DELETE contradicts itself and is refused
	// before any request; a POST read is allowed because the site guarantees it runs read-only for the agent principal.
	if supported, _ := contract.ProjectHTTPMethod(op.Method); !supported {
		return withDetail(refusal(502, "error", "site-catalog-invalid", operation+" has an unsupported method"), detail(""))
	}
	if op.Access == "read" && (op.Method == http.MethodPut || op.Method == http.MethodPatch || op.Method == http.MethodDelete) {
		return withDetail(refusal(502, "error", "site-catalog-invalid", operation+" is marked read but uses "+op.Method), detail(""))
	}
	path, data, err := siteRequest(op, params)
	if err != nil {
		return withDetail(refusal(400, "error", "bad-request", err.Error()), detail(""))
	}
	// The audit and refusals name the catalog's path template, never the param values substituted into it.
	route := op.Method + " " + op.Path + "; "
	if !policy.Allows(op.Method, strings.SplitN(path, "?", 2)[0]) {
		return withDetail(refusal(403, "error", "http-route-not-granted", "the connection does not grant "+route), detail(route))
	}
	write := op.Access == "write"
	c := q.c
	if write && c.KeyPolicy != nil {
		keyPolicy := *c.KeyPolicy
		keyPolicy.FailoverStatuses = nil
		c.KeyPolicy = &keyPolicy
	}
	a := g.call(ctx, q.connection, c, p, tool{Method: op.Method, Unit: "calls", Idempotent: !write, Headers: headers}, path,
		body{data: data, uncertainOnServerError: write})
	a.detail = detail(route)
	return a
}

func withDetail(a *answer, detail string) *answer {
	a.detail = detail
	return a
}
