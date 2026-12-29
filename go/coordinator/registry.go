package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// Route registry: the one router. Domain files call these from init(); patterns are net/http ServeMux patterns
// ("GET /api/executions/{id}/delegations", read with q.r.PathValue).
//   route        one transaction around the handler: GET a read snapshot, otherwise one GLOBAL write.
//   longRoute    no surrounding transaction (q.tx nil); the handler opens its own through q.app.store.Read / Write.
//   publicRoute  matched before the credential check; a plain http.HandlerFunc.
//   rawRoute     a plain handler of the App: it runs its own credential check and reads its own body (not JSON).
//   op           POST /api/ops/{name} and the MCP servers (runOp): one line on the contract types.
//   onStart      called by main after the store opens; background tickers stop on ctx.
// A handler may return a raw value instead of JSON.

type raw func(http.ResponseWriter) error

// route kinds: per-route transaction (read snapshot for GET, one GLOBAL write otherwise); txNone runs without one.
const (
	txRead = iota
	txWrite
	txNone
)

type registeredRoute struct {
	pattern string
	h       handler
	tx      int // txRead, txWrite or txNone
	public  http.HandlerFunc
	raw     func(*App, http.ResponseWriter, *http.Request)
}

type registeredOp struct {
	read bool
	h    handler
}

var (
	routeTable []registeredRoute
	operations = map[string]registeredOp{}
	starters   []func(context.Context, *App)
)

func txOf(pattern string) int {
	if len(pattern) > 4 && pattern[:4] == "GET " {
		return txRead
	}
	return txWrite
}

func route(pattern string, h handler) {
	routeTable = append(routeTable, registeredRoute{pattern: pattern, h: h, tx: txOf(pattern)})
}
func longRoute(pattern string, h handler) {
	routeTable = append(routeTable, registeredRoute{pattern: pattern, h: h, tx: txNone})
}
func publicRoute(pattern string, h http.HandlerFunc) {
	routeTable = append(routeTable, registeredRoute{pattern: pattern, tx: txNone, public: h})
}
func rawRoute(pattern string, h func(*App, http.ResponseWriter, *http.Request)) {
	routeTable = append(routeTable, registeredRoute{pattern: pattern, tx: txNone, raw: h})
}

// op registers an operation on its generated request and reply types with one line: read, long, auth and agent come from
// its declaration in contracts/ops-*.schema.json. runOp refreshes the caller's access and applies the person gate and the
// declared auth rule; the handler then gets the body decoded strictly (typedOp: exact keys, JSON types, Validate).
func op[Req, Rep any](name string, h func(q *Request, r *Req) (Rep, error)) {
	c, ok := contract.Operations[name]
	if !ok {
		panic("op " + name + ": not declared in contracts/ops-*.schema.json")
	}
	if _, dup := operations[name]; dup {
		panic("op " + name + ": registered twice")
	}
	t := typedOp(h)
	requestTypes[name] = reflect.TypeFor[Req]()
	if c.Long {
		longOperations[name] = t
		t = func(*Request) (any, error) { return nil, fail(500, "long operation "+name+" ran inside a transaction") }
	}
	operations[name] = registeredOp{read: c.Read && !c.Long, h: t}
}

// requestTypes: the request struct of each operation, for refuseUnknownFields.
var requestTypes = map[string]reflect.Type{}

// refuseUnknownFields refuses a field a caller sent that the operation's schema forbids (additionalProperties false), and
// names the allowed ones. Every entry that takes a caller's arguments calls it on them as they came, before Fleet binds
// its own (the focus project, the caller's session): those are not the caller's. An open schema takes any field. Nested
// objects are checked as their schemas say: a misspelled filter must not widen an answer. also: fields the entry adds to
// every tool.
func refuseUnknownFields(name string, body json.RawMessage, also ...string) error {
	c, ok := contract.Operations[name]
	if !ok {
		return nil
	}
	if t := requestTypes[name]; t != nil && t.Kind() == reflect.Struct {
		for i := 0; i < t.NumField(); i++ {
			tag, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			also = append(also, tag)
		}
	}
	return unknownField(name, c.InputSchema, body, "", also)
}

func unknownField(name string, schema, body json.RawMessage, path string, also []string) error {
	var s struct {
		AdditionalProperties json.RawMessage            `json:"additionalProperties"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Items                json.RawMessage            `json:"items"`
	}
	if json.Unmarshal(schema, &s) != nil {
		return nil
	}
	var list []json.RawMessage
	if s.Items != nil && json.Unmarshal(body, &list) == nil {
		for _, x := range list {
			if err := unknownField(name, s.Items, x, path, nil); err != nil {
				return err
			}
		}
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return nil // not an object: decode reports it
	}
	allowed := map[string]bool{}
	for k := range s.Properties {
		allowed[k] = true
	}
	for _, k := range also {
		allowed[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		// Another spelling of a named field is exactKeys' own refusal.
		if string(s.AdditionalProperties) == "false" && !allowed[k] && !namedFold(allowed, k) {
			return fail(400, "Unknown field "+path+k+"; "+name+" takes "+strings.Join(slices.Sorted(maps.Keys(allowed)), ", "))
		}
		if p := s.Properties[k]; p != nil {
			if err := unknownField(name, p, m[k], path+k+".", nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// typedOp: an operation on its generated request and reply types (contracts/ops*.schema.json). The body decodes into Req:
// fields the request type does not name are ignored, a named field of the wrong JSON type is 400.
func typedOp[Req, Rep any](h func(q *Request, r *Req) (Rep, error)) handler {
	return func(q *Request) (any, error) {
		var r Req
		if len(q.body) > 0 && string(q.body) != "null" {
			if err := exactKeys(q.body, reflect.TypeOf(r)); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(q.body, &r); err != nil {
				var te *json.UnmarshalTypeError
				if errors.As(err, &te) && te.Field != "" {
					return nil, fail(400, "Invalid "+te.Field+": expected "+te.Type.String())
				}
				return nil, fail(400, "Invalid body")
			}
		}
		// The generated enum, nested-struct and null-list check (contract.Check).
		if v, ok := any(&r).(interface{ Validate() error }); ok {
			if err := v.Validate(); err != nil {
				return nil, fail(400, err.Error())
			}
		}
		return h(q, &r)
	}
}

// exactKeys refuses a missing required field, and a body key that names a request field only case-insensitively, in the
// struct and every nested object and list element. encoding/json matches field names case-insensitively and the last key
// wins, so {"executionid": x} would override an executionId the agent tool path bound (agent.go), and {"HostID": x} the
// hostId readBody checked.
// Required keys are checked at the top only: an operation such as definition_draft_put stores incomplete nested content.
// A project's open settings use an exact decoder and preserve other spellings as authored data.
func exactKeys(body json.RawMessage, t reflect.Type) error {
	return keysAt(body, t, "", false, true)
}

// hostKeys: exactKeys with required keys checked at every depth (host bodies are whole contract values).
func hostKeys(body json.RawMessage, t reflect.Type) error {
	return keysAt(body, t, "", true, false)
}

// closedType: a generated closed object (go/gen Closed, unevaluatedProperties false): its unknown keys are refused.
var closedType = reflect.TypeOf((*interface{ Closed() bool })(nil)).Elem()

// keysAt: deep checks required keys at every depth; closed refuses a key a closed object (Closed) does not name.
func keysAt(body json.RawMessage, t reflect.Type, path string, deep, closed bool) error {
	if string(bytes.TrimSpace(body)) == "null" {
		return nil // an absent optional value: decode leaves it nil
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 {
		var xs []json.RawMessage
		if json.Unmarshal(body, &xs) != nil {
			return nil // not a list: decode reports it
		}
		for _, x := range xs {
			if err := keysAt(x, t.Elem(), path, deep, closed); err != nil {
				return err
			}
		}
		return nil
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(body, &m) != nil {
		return nil // not an object: decode reports it
	}
	openProjectSettings := !deep && t == reflect.TypeFor[contract.ProjectBundleSettings]()
	if closed && reflect.PointerTo(t).Implements(closedType) {
		named := map[string]bool{}
		for i := 0; i < t.NumField(); i++ {
			tag, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			named[tag] = true
		}
		for k := range m {
			if !named[k] && !namedFold(named, k) {
				return fail(400, "Unknown field "+path+k)
			}
		}
	}
	for i := 0; i < t.NumField(); i++ {
		tag, opts, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if tag == "-" {
			continue // Rest of an open object (go/gen)
		}
		for k := range m {
			if !openProjectSettings && k != tag && strings.EqualFold(k, tag) {
				return fail(400, "Unknown field "+path+k+": use "+tag)
			}
		}
		v, ok := m[tag]
		// A field the schema requires has no omitempty: a missing one is 400, not its zero value (a limit of 0).
		if !ok && !strings.Contains(opts, "omitempty") && (deep || path == "") {
			return fail(400, "Expected "+path+tag)
		}
		if ok {
			if err := keysAt(v, t.Field(i).Type, path+tag+".", deep, closed); err != nil {
				return err
			}
		}
	}
	return nil
}

// namedFold: k names a field only case-insensitively (the field loop reports it with the right spelling).
func namedFold(named map[string]bool, k string) bool {
	for n := range named {
		if strings.EqualFold(n, k) {
			return true
		}
	}
	return false
}

// asT: rows and records read as open values, as their contract type. For values whose map keys are fixed by the query or the
// builder (a SELECT column list); a reply built field by field names its struct directly. A []byte is already JSON text.
func asT[T any](v any) (T, error) {
	var t T
	err := json.Unmarshal(jsonTextOf(v), &t)
	return t, err
}

// replyAs: a handler's open reply (an object whose keys the handler fixed) as its contract type.
func replyAs[T any](v any, err error) (T, error) {
	var t T
	if err != nil {
		return t, err
	}
	// A key the contract requires that the handler did not write is a contract break, not a zero value. Checked for an
	// open object the handler built (a rawObject, or a decoded object), not a record list it passed through.
	_, open := v.(rawObject)
	if rv := reflect.ValueOf(v); open || rv.Kind() == reflect.Map && rv.Type().Elem().Kind() == reflect.Interface {
		var m rawObject
		json.Unmarshal(jsonBytes(v), &m)
		if rt := reflect.TypeOf(t); rt.Kind() == reflect.Struct {
			for i := 0; i < rt.NumField(); i++ {
				tag, opts, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
				if _, ok := m[tag]; !ok && tag != "-" && !strings.Contains(opts, "omitempty") {
					return t, fmt.Errorf("reply misses required %s (contracts/ops*.schema.json)", tag)
				}
			}
		}
	}
	return asT[T](v)
}

// recOf: an open record as the contract's map; never nil, so a required record is written as {}.
func recOf(v any) map[string]json.RawMessage {
	if m := rawMap(v); m != nil {
		return m
	}
	return map[string]json.RawMessage{}
}

// timeText: a SELECTed timestamp as its JSON text (RFC 3339), as a map reply wrote it.
func timeText(v any) string {
	switch t := v.(type) {
	case time.Time:
		return t.Format(time.RFC3339Nano)
	case string:
		return t
	}
	return fmt.Sprint(v)
}

func recsOf[T any](vs []T) []map[string]json.RawMessage {
	out := make([]map[string]json.RawMessage, 0, len(vs))
	for _, v := range vs {
		out = append(out, recOf(v))
	}
	return out
}
func onStart(fn func(ctx context.Context, a *App)) { starters = append(starters, fn) }

// runningApp is set before any starter runs: a starter's ticker goroutine may read it while later starters run.
func startAll(ctx context.Context, a *App) {
	ctx = context.WithValue(ctx, backgroundReadKey{}, true)
	runningApp = a
	for _, fn := range starters {
		fn(ctx, a)
	}
}

var errInboxReadDeadline = errors.New("inbox read deadline exceeded")

type writeRouteKey struct{}

// registered builds the mux of every registered route, with the /api/ops dispatcher when any operation exists.
func (a *App) registered() *http.ServeMux {
	mux := http.NewServeMux()
	register := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, hr *http.Request) {
			ctx := context.WithValue(hr.Context(), writeRouteKey{}, pattern)
			h(w, hr.WithContext(withDBPoolOperation(ctx, pattern)))
		})
	}
	for _, rt := range routeTable {
		if rt.public != nil {
			register(rt.pattern, rt.public)
			continue
		}
		if rt.raw != nil {
			h := rt.raw
			register(rt.pattern, func(w http.ResponseWriter, hr *http.Request) { h(a, w, hr) })
			continue
		}
		rt := rt
		register(rt.pattern, func(w http.ResponseWriter, hr *http.Request) { a.serve(w, hr, rt.tx, rt.h) })
	}
	if len(operations) > 0 {
		// Every operation, long or not, through the one dispatcher (runOp opens its transaction).
		register("POST /api/ops/{name}", func(w http.ResponseWriter, hr *http.Request) {
			name := hr.PathValue("name")
			if name == liveHostHistoryOperation {
				hr = hr.WithContext(withDBPoolOperation(hr.Context(), name))
			}
			if inboxReadTiming(name) {
				ctx, cancel := context.WithTimeoutCause(withDBPoolOperation(hr.Context(), name), 20*time.Second, errInboxReadDeadline)
				defer cancel()
				hr = hr.WithContext(ctx)
			}
			w, hr = withPhases(w, hr) // Server-Timing: the operation's marked phases (server_timing.go)
			a.serve(w, hr, txNone, a.callerOp(name))
		})
		// A project app's operations (fleet-project-apps.md): the same dispatcher behind the app key (authorizeApp).
		register("POST /api/apps/ops/{name}", func(w http.ResponseWriter, hr *http.Request) {
			name := hr.PathValue("name")
			if name == liveHostHistoryOperation {
				hr = hr.WithContext(withDBPoolOperation(hr.Context(), name))
			}
			w, hr = withPhases(w, hr)
			a.serve(w, hr, txNone, a.callerOp(name))
		})
	}
	return mux
}

// callerOp runs an operation on a body as its caller sent it.
func (a *App) callerOp(name string) handler {
	return func(q *Request) (any, error) {
		if err := refuseUnknownFields(name, q.body); err != nil {
			return nil, err
		}
		return a.runOp(q, name, q.body, nil)
	}
}

// routes is the server handler: the registered mux; GET /api/stream after the credential check; any other unmatched
// path is a JSON 404 after the credential check.
func (a *App) routes() http.Handler {
	mux := a.registered()
	return http.HandlerFunc(func(w http.ResponseWriter, hr *http.Request) {
		if _, p := mux.Handler(hr); p != "" {
			mux.ServeHTTP(w, hr)
			return
		}
		if !strings.HasPrefix(hr.URL.Path, "/api/") && appScreen != nil && appScreen(w, hr) {
			hr.Pattern = "GET /{screen...}"
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		stream := hr.Method == "GET" && hr.URL.Path == "/api/stream"
		if stream {
			hr = hr.WithContext(withDBPoolOperation(hr.Context(), "GET /api/stream"))
		}
		q := &Request{r: hr, app: a}
		err := a.authorize(q)
		if err == nil && stream {
			// The stream runs its own short reads: no body, no person gate, no surrounding transaction (stream.go).
			err = a.serveStream(q, w)
		} else if err == nil {
			err = fail(404, "Route "+hr.Method+":"+hr.URL.Path+" not found")
		}
		if err != nil {
			writeError(w, err)
		}
	})
}

// serve: credential check, body, the route's transaction, then JSON (or the raw writer) or the error.
func (a *App) serve(w http.ResponseWriter, hr *http.Request, kind int, h handler) {
	if hr.URL.Path == contract.RouteBrowserAccess.Path || hr.URL.Path == contract.RouteGitRead.Path || hr.URL.Path == contract.RoutePoll.Path || hr.URL.Path == "/api/ops/service_grant_take" {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	q := &Request{r: hr, app: a}
	var pt *pollTrace
	if hr.URL.Path == contract.RoutePoll.Path {
		if span := obs.From(hr.Context()); span != nil {
			pt = newPollTrace("", parsePollWait(hr))
			defer func() { pt.record(span) }()
			q.r = hr.WithContext(context.WithValue(hr.Context(), pollTraceKey{}, pt))
		}
	}
	var out any
	pt.enter(q.ctx(), "auth")
	authDone := timeStoreReportStage(q, "auth")
	credentialDone := startReadPhase(q.ctx(), "request.credentials")
	err := a.authorize(q)
	credentialDone(err)
	authDone()
	if err == nil && pt != nil {
		pt.hostID = hostOf(q)
	}
	if err == nil {
		pt.enter(q.ctx(), "body")
		bodyDone := timeStoreReportStage(q, "body")
		err = a.readBody(q)
		bodyDone()
	}
	if err == nil {
		err = a.guard(q)
	}
	if err == nil && kind == txNone {
		out, err = h(q)
	} else if err == nil {
		run := func(q *Request) error {
			if q.person != nil {
				accessDone := startReadPhase(q.ctx(), "request.scope-refresh")
				err := refreshRequestAccess(q)
				accessDone(err)
				if err != nil {
					return err
				}
			}
			var err error
			out, err = h(q)
			return err
		}
		if kind == txWrite {
			err = a.store.Write(q.ctx(), q, []string{GLOBAL}, run)
		} else {
			err = a.store.Read(q.ctx(), q, run)
		}
		if err == nil && kind == txWrite {
			a.wakeDispatch()
		}
	}
	if errors.Is(context.Cause(hr.Context()), errInboxReadDeadline) {
		err = fail(http.StatusGatewayTimeout, "Read timed out")
	}
	flushOK := true
	if err == nil {
		pt.enter(q.ctx(), "write_reply")
		if r, ok := out.(raw); ok {
			err = r(w)
		} else {
			replyDone := startReadPhase(q.ctx(), "request.json-reply")
			err = writeJSONReply(w, hr, out)
			replyDone(err)
		}
		if err == nil && pt != nil {
			if ferr := http.NewResponseController(w).Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
				flushOK = false
			}
		}
	}
	if err == nil && flushOK && pt != nil && q.r.Context().Err() == nil {
		pt.enter(q.ctx(), "done")
	}
	var he *HTTPError
	if err != nil && q.r.Context().Err() != nil && !errors.As(err, &he) {
		// The client left (a closed tab, an aborted fetch, a restart's reconnect): the unexpected error the work then
		// failed with is the cancel, not a server error, so it is 499 with no error report (fleet-telemetry.md §1).
		err = fail(499, "Request cancelled")
	}
	if err != nil {
		writeError(w, err)
	}
}

// guard: the person gate of a REST route (routeGate); an operation's only rule is its declared auth, which runOp applies.
func (a *App) guard(q *Request) error {
	if strings.HasPrefix(q.r.URL.Path, "/api/ops/") || strings.HasPrefix(q.r.URL.Path, "/api/apps/ops/") {
		return nil
	}
	accessDone := startReadPhase(q.ctx(), "request.route-access")
	err := routeGate(q)
	accessDone(err)
	return err
}
