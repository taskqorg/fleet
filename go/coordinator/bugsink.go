// Bugsink, Fleet's error tracker (docs/designs/fleet-error-tracking.md). The coordinator keeps only what is Fleet's
// own: the browser tunnel POST /api/errors (a signed-in person's Sentry envelope for the configured web DSN, forwarded
// to Bugsink with the person's actor as the event user), the alert webhook POST /api/bugsink/alert/{secret} (a new or
// returning issue opens the owner's needs-you problem with fixed text), and the pass that closes problems for resolved,
// muted, dormant or missing issues, and the pass that reopens problems closed as fixed or duplicate whose issue still
// fails. Agents read issues and events through the bugsink connection (providers.go).
// Each part is off while its configuration is unset.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

const (
	// bugsinkBodyMax bounds a tunnelled envelope and an alert body, like every other request body (readBody).
	bugsinkBodyMax       = 1 << 20
	bugsinkCause         = "problem:bugsink:"
	bugsinkConn          = "bugsink"
	bugsinkQuiet         = 7 * 24 * time.Hour
	bugsinkOpenThreshold = 5
	bugsinkOpenWindow    = 24 * time.Hour
	// bugsinkUnresolved: the data alertReason of a problem the pass reopened (not a Bugsink alert reason).
	bugsinkUnresolved = "UNRESOLVED"
)

var (
	// A Bugsink project name as errors.bugsink names it (and as a problem's text may carry it).
	bugsinkProjectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	bugsinkIssueID     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	bugsinkClient      = obs.Client("bugsink", &http.Client{Timeout: 15 * time.Second})
	bugsinkWaitWake    = make(chan struct{}, 1)
)

func wakeBugsinkWaiting() {
	select {
	case bugsinkWaitWake <- struct{}{}:
	default:
	}
}

func init() {
	rawRoute("POST /api/errors", (*App).bugsinkTunnel)
	rawRoute("POST /api/bugsink/alert/{secret}", (*App).bugsinkAlert)
	onStart(func(ctx context.Context, a *App) {
		everyWake(ctx, "bugsink-waiting", envMs("FLEET_BUGSINK_WAIT_TICK_MS", 300_000), bugsinkWaitWake, false, func(ctx context.Context, _ bool) error {
			return bugsinkWaitingPass(ctx, a)
		})
		every(ctx, "bugsink-resolved", envMs("FLEET_BUGSINK_RESOLVE_TICK_MS", 300_000), func(ctx context.Context) error {
			return bugsinkResolvedPass(ctx, a)
		})
		every(ctx, "bugsink-reopen", envMs("FLEET_BUGSINK_REOPEN_TICK_MS", 1_800_000), func(ctx context.Context) error {
			return bugsinkReopenPass(ctx, a)
		})
	})
}

// sentryDSN: the parts of a DSN <scheme>://<key>@<host>/<path>/<project>.
type sentryDSN struct{ scheme, key, host, project string }

func parseDSN(s string) (sentryDSN, bool) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User == nil || u.User.Username() == "" {
		return sentryDSN{}, false
	}
	path := strings.Trim(u.Path, "/")
	project := path[strings.LastIndex(path, "/")+1:]
	if project == "" || strings.Trim(project, "0123456789") != "" {
		return sentryDSN{}, false
	}
	return sentryDSN{u.Scheme, u.User.Username(), strings.ToLower(u.Host), project}, true
}

// bugsinkWebDSN: FLEET_BUGSINK_WEB_DSN, the DSN of the operator app's Bugsink project; unset turns the tunnel off.
func bugsinkWebDSN() (sentryDSN, bool) { return parseDSN(os.Getenv("FLEET_BUGSINK_WEB_DSN")) }

// bugsinkIngest: where envelopes go: FLEET_BUGSINK_INGEST (the loopback address on PDS18), else the DSN's own host.
func bugsinkIngest(d sentryDSN) string {
	if v := strings.TrimRight(os.Getenv("FLEET_BUGSINK_INGEST"), "/"); v != "" {
		return v
	}
	return d.scheme + "://" + d.host
}

// bugsinkURL: Bugsink's public address, for issue links people open: FLEET_BUGSINK_URL, else the web DSN's host, else
// https://bugsink.ufobe.com. The gateway reads the API on PDS18's loopback (snapshotProviders): the public API is
// behind Cloudflare Access.
func bugsinkURL() string {
	if v := strings.TrimRight(os.Getenv("FLEET_BUGSINK_URL"), "/"); v != "" {
		return v
	}
	if d, ok := bugsinkWebDSN(); ok {
		return d.scheme + "://" + d.host
	}
	return "https://bugsink.ufobe.com"
}

// bugsinkTunnel: Sentry's tunnel (docs.sentry.io, "Dealing with Ad-Blockers"): the browser SDK posts its envelope to
// Fleet's own origin; only a signed-in person's envelope for the configured web DSN goes on.
func (a *App) bugsinkTunnel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	q := &Request{r: r, app: a}
	if err := a.authorize(q); err != nil {
		writeError(w, err)
		return
	}
	if q.person == nil {
		writeError(w, fail(403, "Sign in to report browser errors"))
		return
	}
	dsn, ok := bugsinkWebDSN()
	if !ok {
		writeError(w, fail(404, "Error tracking is not configured"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bugsinkBodyMax))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, &HTTPError{Code: 413, Msg: "An envelope is at most 1 MiB"})
		return
	}
	if err != nil {
		writeError(w, fail(400, "The envelope was cut off"))
		return
	}
	actorID := actor(q, "")
	out, items, kept, err := tunnelEnvelope(body, dsn, actorID)
	if err != nil {
		writeError(w, err)
		return
	}
	for _, record := range kept {
		record()
	}
	if items == 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write([]byte("{}\n")) // nothing Fleet forwards (sessions, attachments, page-departure and wait spans): accepted, dropped
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), "POST", bugsinkIngest(dsn)+"/api/"+dsn.project+"/envelope/", bytes.NewReader(out))
	if err != nil {
		writeError(w, err)
		return
	}
	req.Header.Set("Content-Type", "application/x-sentry-envelope")
	req.Header.Set("X-Sentry-Auth", "Sentry sentry_version=7, sentry_client=fleet-tunnel/1, sentry_key="+dsn.key)
	res, err := bugsinkClient.Do(req)
	if err != nil {
		writeError(w, fail(502, "Bugsink is unreachable"))
		return
	}
	defer res.Body.Close()
	reply, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode >= 500 {
		writeError(w, fail(502, "Bugsink answered "+itoa(res.StatusCode)))
		return
	}
	// The SDK backs off on Bugsink's rate limits, so they pass through.
	for _, k := range []string{"Retry-After", "X-Sentry-Rate-Limits"} {
		if v := res.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(res.StatusCode)
	w.Write(reply)
}

// tunnelItems: the envelope item types the tunnel forwards; every other item (sessions, attachments, user feedback,
// profiles) is dropped, so no item Fleet does not rewrite carries identity.
var tunnelItems = map[string]bool{"event": true, "client_report": true}

// browserDeparture: a validated browser page-departure interruption routed to ClickHouse telemetry instead of Bugsink.
type browserDeparture struct {
	operation  string
	failure    string
	replyStage string
	status     string
	traceID    string
	release    string
}

// tunnelEnvelope checks the envelope header's DSN (host and project id) and rebuilds the envelope from what Fleet
// forwards: the header's event_id, dsn, sdk and sent_at; each non-departure event with the person's actor as its only
// user field and tag fleet.actor (whatever the browser sent for either is dropped); client reports unchanged. Validated
// page-departure interruptions and waits are returned in kept, to be recorded as spans instead of Bugsink issues. items counts the forwarded items. A malformed envelope is 400, another DSN 403.
func tunnelEnvelope(body []byte, want sentryDSN, actorID string) (out []byte, items int, kept []func(), err error) {
	header, rest, _ := bytes.Cut(body, []byte("\n"))
	var h map[string]json.RawMessage
	if json.Unmarshal(header, &h) != nil || h == nil {
		return nil, 0, nil, fail(400, "Invalid envelope header")
	}
	var dsn string
	json.Unmarshal(h["dsn"], &dsn)
	got, ok := parseDSN(dsn)
	if !ok || got.host != want.host || got.project != want.project {
		return nil, 0, nil, fail(403, "Envelope for another DSN")
	}
	forwarded := map[string]json.RawMessage{}
	for _, k := range []string{"event_id", "dsn", "sdk", "sent_at"} {
		if v, ok := h[k]; ok {
			forwarded[k] = v
		}
	}
	header, _ = json.Marshal(forwarded)
	var buf bytes.Buffer
	buf.Write(header)
	buf.WriteByte('\n')
	for len(rest) > 0 {
		line, after, _ := bytes.Cut(rest, []byte("\n"))
		if len(bytes.TrimSpace(line)) == 0 {
			rest = after
			continue
		}
		var item map[string]json.RawMessage
		if json.Unmarshal(line, &item) != nil || item == nil {
			return nil, 0, nil, fail(400, "Invalid envelope item header")
		}
		var payload []byte
		if raw, ok := item["length"]; ok {
			var n int
			if json.Unmarshal(raw, &n) != nil || n < 0 || n > len(after) {
				return nil, 0, nil, fail(400, "Invalid envelope item length")
			}
			payload, rest = after[:n], after[n:]
			rest = bytes.TrimPrefix(rest, []byte("\n"))
		} else {
			payload, rest, _ = bytes.Cut(after, []byte("\n"))
		}
		var kind string
		json.Unmarshal(item["type"], &kind)
		if !tunnelItems[kind] {
			continue
		}
		if kind == "event" {
			p, record, err := tunnelEvent(payload, actorID)
			if err != nil {
				return nil, 0, nil, err
			}
			if record != nil {
				kept = append(kept, record)
				continue
			}
			payload = p
		}
		line, _ = json.Marshal(struct {
			Length int    `json:"length"`
			Type   string `json:"type"`
		}{len(payload), kind})
		buf.Write(line)
		buf.WriteByte('\n')
		buf.Write(payload)
		buf.WriteByte('\n')
		items++
	}
	return buf.Bytes(), items, kept, nil
}

// tunnelEvent validates one event item, routes a wait or a verified page-departure interruption to telemetry (record
// then writes its span), and otherwise sets
// the event's user to {id: actorID} and its tag fleet.actor to actorID. Tags come as an object or as a list of
// [key, value] pairs (both are Sentry's forms); they are normalised to an object, and any other form is refused (400),
// so a client-sent fleet.actor never survives.
func tunnelEvent(payload []byte, actorID string) (out []byte, record func(), err error) {
	var ev map[string]json.RawMessage
	if json.Unmarshal(payload, &ev) != nil || ev == nil {
		return nil, nil, fail(400, "Invalid event item")
	}
	tags := map[string]json.RawMessage{}
	if raw, ok := ev["tags"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &tags) != nil {
			var pairs [][]json.RawMessage
			if json.Unmarshal(raw, &pairs) != nil {
				return nil, nil, fail(400, "Invalid event tags")
			}
			tags = map[string]json.RawMessage{}
			for _, p := range pairs {
				var k string
				if len(p) != 2 || json.Unmarshal(p[0], &k) != nil {
					return nil, nil, fail(400, "Invalid event tags")
				}
				tags[k] = p[1]
			}
		}
	}
	if tagString(tags, "source") == "wait" {
		// A malformed wait is dropped: it is never an error issue.
		return nil, func() { recordBrowserWait(ev, tags) }, nil
	}
	if dep, ok := parseBrowserDeparture(ev, tags); ok {
		return nil, func() { recordBrowserDeparture(actorID, dep) }, nil
	}
	ev["user"], _ = json.Marshal(map[string]string{"id": actorID})
	tags["fleet.actor"], _ = json.Marshal(actorID)
	ev["tags"], _ = json.Marshal(tags)
	out, err = json.Marshal(ev)
	return out, nil, err
}

func tagString(tags map[string]json.RawMessage, key string) string {
	raw, ok := tags[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func browserDepartureTarget(op string) bool {
	switch op {
	case "home_view", "balance_summary", "GET /{screen...}", "GET /ui-release.json", "GET /api/results/{id}":
		return true
	}
	return false
}

// parseBrowserDeparture accepts only explicitly classified, traced page-departure interruptions so missing evidence or
// pagehide alone never suppresses a Bugsink error report.
func parseBrowserDeparture(ev, tags map[string]json.RawMessage) (browserDeparture, bool) {
	if tagString(tags, "source") != "request-departure" || tagString(tags, "document_departure") != "pagehide" ||
		tagString(tags, "departure_evidence") != "signal_abort" {
		return browserDeparture{}, false
	}
	traceID := tagString(tags, "trace_id")
	if _, _, ok := obs.ParseTraceparent("00-" + traceID + "-0000000000000001-01"); !ok {
		return browserDeparture{}, false
	}
	operation := tagString(tags, "operation")
	if !browserDepartureTarget(operation) {
		return browserDeparture{}, false
	}
	failure := tagString(tags, "failure")
	replyStage := tagString(tags, "reply_stage")
	status := tagString(tags, "status")
	switch failure {
	case "transport":
		if _, present := tags["reply_stage"]; present {
			return browserDeparture{}, false
		}
		if _, present := tags["status"]; present {
			return browserDeparture{}, false
		}
	case "reply":
		if replyStage != "body_aborted" {
			return browserDeparture{}, false
		}
		code, err := strconv.Atoi(status)
		if err != nil || code < 200 || code >= 300 {
			return browserDeparture{}, false
		}
	default:
		return browserDeparture{}, false
	}
	rel := browserRelease(ev)
	return browserDeparture{
		operation:  operation,
		failure:    failure,
		replyStage: replyStage,
		status:     status,
		traceID:    traceID,
		release:    rel,
	}, true
}

func recordBrowserDeparture(actorID string, d browserDeparture) {
	ctx := obs.WithRun(context.Background(), obs.Run{Actor: actorID})
	_, span := obs.Start(ctx, "browser.request.departure", obs.KindCheck)
	span.TraceID = d.traceID
	span.Outcome = obs.Cancelled
	span.Set("fleet.operation", d.operation)
	span.Set("fleet.failure", d.failure)
	span.Set("fleet.document_departure", "pagehide")
	if d.replyStage != "" {
		span.Set("fleet.reply_stage", d.replyStage)
	}
	if d.status != "" {
		span.Set("http.response.status_code", d.status)
	}
	if d.release != "" {
		span.Set("fleet.app_release", d.release)
	}
	span.End(nil)
}

func browserRelease(ev map[string]json.RawMessage) string {
	var rel string
	if json.Unmarshal(ev["release"], &rel) != nil || len(rel) > 64 || !releaseVersionRe.MatchString(rel) {
		return ""
	}
	return rel
}

// browserRouteName: the shape of a route name of the app (app/src/main.tsx): a screen, "/:id" with an item open.
var browserRouteName = regexp.MustCompile(`^[a-z-]{1,30}(/:id)?$`)

// recordBrowserWait records what a person waited for in the browser: the page's load or an action until its reply. The
// span names the route, an action's operation and nobody. An action's ids are the ones its request named as parent, so
// the server span hangs under it; a page load names the traces of its requests as fleet.request_trace.<n>.
func recordBrowserWait(ev, tags map[string]json.RawMessage) {
	route, kind := tagString(tags, "route"), tagString(tags, "wait_kind")
	name := map[string]string{"page": "browser.page.load", "action": "browser.action.wait"}[kind]
	ms, err := strconv.Atoi(tagString(tags, "duration_ms"))
	if name == "" || err != nil || ms < 0 || ms > 600_000 || !browserRouteName.MatchString(route) {
		return
	}
	_, span := obs.StartAt(context.Background(), name, obs.KindInternal, time.Now().Add(-time.Duration(ms)*time.Millisecond))
	span.Set("fleet.route", route)
	if trace, id, ok := obs.ParseTraceparent("00-" + tagString(tags, "trace_id") + "-" + tagString(tags, "span_id") + "-01"); ok {
		span.TraceID, span.SpanID = trace, id
	}
	if traces := tagString(tags, "requests"); kind == "page" {
		n := 0
		for trace := range strings.SplitSeq(traces, ",") {
			if obs.ValidTraceID(trace) {
				n++
				span.Set("fleet.request_trace."+strconv.Itoa(n), trace)
			}
		}
	}
	if op := tagString(tags, "operation"); kind == "action" {
		if _, known := operations[op]; known {
			span.Set("fleet.operation", op)
		}
	}
	if kind == "action" && tagString(tags, "ok") != "true" {
		span.Fail("error")
	}
	if rel := browserRelease(ev); rel != "" {
		span.Set("fleet.app_release", rel)
	}
	span.End(nil)
}

// bugsinkAlertSecret: the webhook secret, the content of FLEET_BUGSINK_ALERT_SECRET_FILE (read per alert, so a
// rotation needs no restart); "" turns the webhook off.
func bugsinkAlertSecret() string {
	p := os.Getenv("FLEET_BUGSINK_ALERT_SECRET_FILE")
	if p == "" {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		log.Printf("bugsink alert secret: %v", err)
		return ""
	}
	return strings.TrimSpace(string(b))
}

// bugsinkAlert: Bugsink's custom webhook (bugsink.com/docs/alerts-custom-webhook): the issue's canonical API fields plus
// project_name and alert_reason NEW, REGRESSED, UNMUTED or TEST. Bugsink signs nothing, so the secret is the last path
// segment; the route is reached on PDS18's loopback only (Caddy sends no unauthenticated request to it).
func (a *App) bugsinkAlert(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	secret := bugsinkAlertSecret()
	if secret == "" {
		writeError(w, fail(404, "Bugsink alerts are not configured"))
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.PathValue("secret")), []byte(secret)) != 1 {
		writeError(w, &HTTPError{Code: 401, Msg: "Unauthorized", Refused: true})
		return
	}
	var p struct {
		ID              string `json:"id"`
		ProjectName     string `json:"project_name"`
		AlertReason     string `json:"alert_reason"`
		Title           string `json:"title"`
		CalculatedType  string `json:"calculated_type"`
		CalculatedValue string `json:"calculated_value"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, bugsinkBodyMax))
	if err != nil || json.Unmarshal(body, &p) != nil {
		writeError(w, fail(400, "Invalid alert body"))
		return
	}
	reply := func(v bugsinkAlertReply) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		json.NewEncoder(w).Encode(v)
	}
	switch p.AlertReason {
	case "TEST":
		reply(bugsinkAlertReply{OK: true, Test: true})
		return
	case "NEW", "REGRESSED", "UNMUTED":
	default:
		writeError(w, fail(400, "Unknown alert_reason"))
		return
	}
	if !bugsinkIssueID.MatchString(p.ID) {
		writeError(w, fail(400, "Invalid issue id"))
		return
	}
	name := p.ProjectName
	if !bugsinkProjectName.MatchString(name) {
		name = ""
	}
	var asked bool
	if err := a.store.Write(r.Context(), nil, []string{GLOBAL}, func(q *Request) (err error) {
		asked, err = bugsinkAlertHandle(q, p.ID, name, p.AlertReason, p.Title+"\n"+p.CalculatedType+": "+p.CalculatedValue)
		return err
	}); err != nil {
		writeError(w, err)
		return
	}
	reply(bugsinkAlertReply{OK: true, Asked: &asked})
}

// bugsinkAlertHandle routes an incoming Bugsink alert: REGRESSED and UNMUTED open a Problem at once (clearing any
// waiting NEW alert); NEW waits in bugsink_waiting_alert until the issue has at least 5 events in a day when a
// readable Bugsink route exists, or opens at once as fallback when no readable Bugsink route exists.
func bugsinkAlertHandle(q *Request, issue, project, reason, title string) (bool, error) {
	if reason != "NEW" {
		if _, err := q.db().BugsinkWaitingDelete(q.ctx(), issue); err != nil {
			return false, err
		}
		return bugsinkProblem(q, issue, project, reason, title)
	}
	if open, err := q.db().ProblemIsOpen(q.ctx(), bugsinkCause+issue); err != nil || open {
		if err == nil {
			_, err = q.db().BugsinkWaitingDelete(q.ctx(), issue)
		}
		return false, err
	}
	fleetProject, err := bugsinkFleetProject(q, project)
	if err != nil {
		return false, err
	}
	if ignored, err := bugsinkIgnored(q, fleetProject, title); err != nil || ignored {
		return false, err
	}
	readable, err := bugsinkReadable(q, fleetProject)
	if err != nil {
		return false, err
	}
	if !readable {
		return bugsinkProblem(q, issue, project, reason, title)
	}
	if err := q.db().BugsinkWaitingUpsert(q.ctx(), db.BugsinkWaitingUpsertParams{
		IssueID:        issue,
		BugsinkProject: project,
		ProjectID:      fleetProject,
	}); err != nil {
		return false, err
	}
	afterCommit(q, wakeBugsinkWaiting)
	return false, nil
}

// bugsinkAlertReply: {ok, test} for a test alert, else {asked, ok}.
type bugsinkAlertReply struct {
	Asked *bool `json:"asked,omitempty"`
	OK    bool  `json:"ok"`
	Test  bool  `json:"test,omitempty"`
}

// bugsinkProblemData: the data of an issue's problem.
type bugsinkProblemData struct {
	AlertReason    string `json:"alertReason"`
	BugsinkProject string `json:"bugsinkProject,omitempty"`
	IssueID        string `json:"issueId"`
	URL            string `json:"url"`
}

// bugsinkProblem opens the problem of an issue: a new issue opens it once while it is open; a regression or an unmute
// is the issue coming back, so it reopens whatever happened before. The problem belongs to the Fleet project whose errors.bugsink names the Bugsink project.
//
// title is the issue's reported title, untrusted: it is only matched against the project's errors.ignore, never shown.
// A matching issue opens nothing; it stays in Bugsink, where people mute or resolve it.
func bugsinkProblem(q *Request, issue, project, reason, title string) (bool, error) {
	cause := bugsinkCause + issue
	if reason == "NEW" {
		if open, err := q.db().ProblemIsOpen(q.ctx(), cause); err != nil || open {
			return false, err
		}
	}
	fleetProject, err := bugsinkFleetProject(q, project)
	if err != nil {
		return false, err
	}
	if ignored, err := bugsinkIgnored(q, fleetProject, title); err != nil || ignored {
		return false, err
	}
	data := bugsinkProblemData{AlertReason: reason, BugsinkProject: project, IssueID: issue, URL: bugsinkURL() + "/issues/issue/" + issue + "/"}
	return true, problemRaise(q, "direct", Problem{Cause: cause, Text: bugsinkText(issue, project, reason), ProjectID: fleetProject, Data: data})
}

// bugsinkIgnored: whether the title holds one of the Fleet project's errors.ignore substrings.
func bugsinkIgnored(q *Request, fleetProject, title string) (bool, error) {
	if fleetProject == "" {
		return false, nil
	}
	raw, err := q.db().BugsinkIgnore(q.ctx(), fleetProject)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var subs []string
	_ = json.Unmarshal(raw, &subs)
	for _, s := range subs {
		if s != "" && strings.Contains(title, s) {
			return true, nil
		}
	}
	return false, nil
}

// bugsinkText: fixed wording, the project name (a checked Bugsink project name), the issue id and its link only. The
// issue's title and every event field are reported by browsers or servers, untrusted: they never enter a question that
// people and agents read as Fleet's own words.
func bugsinkText(issue, project, reason string) string {
	what := "A new error issue"
	switch reason {
	case "REGRESSED":
		what = "A resolved error issue came back"
	case "UNMUTED":
		what = "A muted error issue passed its mute condition"
	}
	where := ""
	if project != "" {
		where = " in Bugsink project " + project
	}
	return what + where + " (issue " + issue[:min(8, len(issue))] + ")." // its link is the problem's data (url), never its words (OR-38)
}

// bugsinkFleetProject: the live Fleet project whose settings errors.bugsink list the Bugsink project; "" for none. A
// project revision is the bundle {settings, contextFiles} (project_update, shippedDefinitions); only that path is read.
func bugsinkFleetProject(q *Request, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	id, err := q.db().BugsinkFleetProject(q.ctx(), name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// bugsinkResolvedPass closes problems for resolved, muted, dormant or missing Bugsink issues. For a watching problem
// it records the issue's last event as seen_at and the read time as seen_read_at, the observation the watch term needs
// (problemsWatch), and dormancy closes nothing: the term closes it as quiet-watch. A missing connection or grant leaves the affected Problems open and fails the pass.
func bugsinkResolvedPass(ctx context.Context, a *App) error {
	var held []db.BugsinkHeldProblemsRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		held, err = q.db().BugsinkHeldProblems(q.ctx())
		return err
	}); err != nil || len(held) == 0 {
		return err
	}
	if ok, err := bugsinkKeyed(ctx, a); err != nil {
		return err
	} else if !ok {
		return errors.New("Cannot reconcile open Bugsink Problems: the Bugsink gateway or connection key is unavailable")
	}
	var failed error
	unavailable := map[string]bool{}
	for _, h := range held {
		if unavailable[h.Project] {
			continue
		}
		readAt := time.Now()
		is, err := bugsinkIssueRead(ctx, a, h.Project, h.IssueID)
		if err != nil {
			unavailable[h.Project] = errors.Is(err, errConnUnavailable)
			failed = errors.Join(failed, fmt.Errorf("Bugsink reconciliation for project %q: %w", h.Project, err))
			continue
		}
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			// A regression or unmute may have reopened or replaced the problem during issue_get.
			current, err := q.db().ProblemLock(q.ctx(), h.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil || current.State != "open" || current.Reopened != h.Reopened || !current.SeenAt.Equal(h.SeenAt) {
				return err
			}
			ignored, err := bugsinkIgnored(q, h.Project, is.Title)
			if err != nil {
				return err
			}
			if ignored {
				const reason = "The issue now matches the project's Bugsink ignore rules."
				return closeProblems(q, []string{current.ID}, "suppressed", reason, reason, problemDispositionHours, false)
			}
			if current.Phase == "watching" && (!is.closed() || is.dormantOnly()) {
				// A read without a last event cannot prove a quiet watch.
				if is.LastSeen != nil {
					return q.db().BugsinkProblemSeen(q.ctx(), db.BugsinkProblemSeenParams{ID: h.ID, Seen: tstz(*is.LastSeen), ReadAt: tstz(readAt)})
				}
				return nil
			}
			if !is.closed() {
				return nil
			}
			if is.dormantOnly() {
				return problemsCloseIDsWithNote(q, []string{current.ID}, problemCloseQuietWatch, quietWatchNote(bugsinkQuiet, *is.LastSeen))
			}
			return problemsClear(q, []string{current.ID}, "Bugsink reported the issue resolved, muted or gone.")
		}); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// bugsinkReopenPass reopens a problem closed as fixed, duplicate or quiet-watch while its issue still fails: Bugsink alerts
// again only after a resolve or a mute, so the later events of an unresolved issue send nothing. It runs every 30
// minutes, apart from the 5-minute pass over open problems, so closed rows of quiet issues are read no more often.
// Without the bugsink connection nothing reopens. It only reads Bugsink.
func bugsinkReopenPass(ctx context.Context, a *App) error {
	var closed []db.BugsinkClosedProblemsRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		// ponytail: quiet-watch rows are read for as long as their cause has no open row; stop at the first
		// resolve or mute of the issue if telemetry shows the polling costs too much.
		closed, err = q.db().BugsinkClosedProblems(q.ctx(), db.BugsinkClosedProblemsParams{
			Prefix: bugsinkCause, Since: tsOf(new(time.Now().Add(-bugsinkQuiet)))})
		return err
	}); err != nil || len(closed) == 0 {
		return err
	}
	if ok, err := bugsinkKeyed(ctx, a); err != nil || !ok {
		return err
	}
	var failed error
	for _, c := range closed {
		is, ok := bugsinkPassRead(ctx, a, c.Project, c.Cause, &failed)
		if !ok || !is.failsSince(c.ClosedAt.Time) {
			continue
		}
		// The bar of a new problem (bugsinkWaitingPass) counts the events after the close: one stray event is no regression.
		events, err := bugsinkEventsRead(ctx, a, c.Project, strings.TrimPrefix(c.Cause, bugsinkCause))
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		events = slices.DeleteFunc(events, func(at time.Time) bool { return !at.After(c.ClosedAt.Time) })
		if !bugsinkThresholdMet(events, bugsinkOpenThreshold, bugsinkOpenWindow) {
			continue
		}
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return bugsinkReopen(q, c, is)
		}); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// bugsinkPassRead reads a cause's issue for a pass; an error joins failed, except for a project the connection is not
// granted to, whose problems close through their answers only.
func bugsinkPassRead(ctx context.Context, a *App, project, cause string, failed *error) (bugsinkIssue, bool) {
	is, err := bugsinkIssueRead(ctx, a, project, strings.TrimPrefix(cause, bugsinkCause))
	if err != nil && !strings.Contains(err.Error(), "connection-unavailable") {
		*failed = errors.Join(*failed, err)
	}
	return is, err == nil
}

// bugsinkReopen reopens the closed row c of a still failing issue through the common reopen, which keeps its owner,
// unless an alert, a raise or a close moved its cause (or a duplicate's canonical problem reopened) since the read,
// or the issue's title now matches the project's errors.ignore.
func bugsinkReopen(q *Request, c db.BugsinkClosedProblemsRow, is bugsinkIssue) error {
	if _, err := q.db().BugsinkClosedProblemLock(q.ctx(), db.BugsinkClosedProblemLockParams{ID: c.ID, ClosedAt: c.ClosedAt}); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if ignored, err := bugsinkIgnored(q, c.Project, is.Title); err != nil || ignored {
		return err
	}
	owner, err := newProblemOwner(q, c.Project) // only for a row without an owner; ProblemReopen keeps a prior one
	if err != nil {
		return err
	}
	issue := strings.TrimPrefix(c.Cause, bugsinkCause)
	project := c.BugsinkProject
	if !bugsinkProjectName.MatchString(project) {
		project = ""
	}
	p := Problem{Cause: c.Cause, Data: bugsinkProblemData{AlertReason: bugsinkUnresolved, BugsinkProject: project, IssueID: issue,
		URL: bugsinkURL() + "/issues/issue/" + issue + "/"}}
	data, err := problemData("direct", p)
	if err != nil {
		return err
	}
	return problemReopen(q, db.ProblemReopenParams{ID: c.ID, Text: bugsinkReopenText(issue, project, c.CloseReason),
		Data: data, OwnerBotID: owner, Severity: p.severity()})
}

// bugsinkReopenText: bugsinkText's fixed wording for a problem the pass reopened, with the reason it was closed.
func bugsinkReopenText(issue, project, closeReason string) string {
	where := ""
	if project != "" {
		where = " in Bugsink project " + project
	}
	return "Reopened: this error issue was closed here as " + closeReason + ", but it is still unresolved" + where +
		" and had new events after the close (issue " + issue[:min(8, len(issue))] + ")."
}

// errorsBelowBar: one line a day for a duty bot about the new error issues of its projects that wait below the bar and so open
// no Problem; "" when there are none. It names no title: that is reported data (bugsinkText).
func errorsBelowBar(q *Request, bot string) (string, error) {
	rows, err := q.db().BugsinkBelowBar(q.ctx(), bot)
	if err != nil {
		return "", err
	}
	mine, n, newest := map[string]bool{}, 0, []string{}
	for _, r := range rows {
		if _, known := mine[r.Project]; !known {
			owner, err := newProblemOwner(q, r.Project)
			if err != nil {
				return "", err
			}
			mine[r.Project] = deref(owner) == bot
		}
		if !mine[r.Project] {
			continue
		}
		if n++; n <= 3 {
			name := r.BugsinkProject
			if !bugsinkProjectName.MatchString(name) {
				name = "unknown project"
			}
			newest = append(newest, name+" "+bugsinkURL()+"/issues/issue/"+r.IssueID+"/")
		}
	}
	if n == 0 {
		return "", nil
	}
	return fmt.Sprintf("Errors below the bar: %d new in Bugsink since %s, each with fewer than %d events in a day, so without a Problem. The newest: %s. Read them with the bugsink connection (issues, issue_get). If one shows a failed write, payment, deletion or login, or lost data, create a repair task, unless its project is on hold. Leave the others.",
		n, rows[0].Since.Time.UTC().Format("2006-01-02 15:04 UTC"), bugsinkOpenThreshold, strings.Join(newest, ", ")), nil
}

// bugsinkWaitingPass checks waiting NEW alerts against Bugsink and opens a Problem once the issue had at least
// bugsinkOpenThreshold events within bugsinkOpenWindow. Read errors, outages and missing fields keep the alert waiting
// without dropping or opening it; resolved, muted or missing issues are removed from the waiting list.
func bugsinkWaitingPass(ctx context.Context, a *App) error {
	var waiting []db.BugsinkWaitingListRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		waiting, err = q.db().BugsinkWaitingList(q.ctx())
		return err
	}); err != nil || len(waiting) == 0 {
		return err
	}
	if ok, err := bugsinkKeyed(ctx, a); err != nil || !ok {
		return err
	}
	recordCheck := func(issueID string, checkedAt time.Time, checkErr error) error {
		msg := ""
		if checkErr != nil {
			msg = clip(checkErr.Error(), 300)
		}
		return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return q.db().BugsinkWaitingChecked(q.ctx(), db.BugsinkWaitingCheckedParams{
				CheckedAt: tstz(checkedAt),
				LastError: msg,
				IssueID:   issueID,
			})
		})
	}
	var failed error
	for _, w := range waiting {
		checkedAt := time.Now()
		is, err := bugsinkIssueRead(ctx, a, w.Project, w.IssueID)
		if err != nil {
			if cerr := recordCheck(w.IssueID, checkedAt, err); cerr != nil {
				failed = errors.Join(failed, cerr)
			}
			if !strings.Contains(err.Error(), "connection-unavailable") {
				failed = errors.Join(failed, err)
			}
			continue
		}
		if is.Missing || is.Resolved || is.Muted {
			if derr := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
				_, err := q.db().BugsinkWaitingDelete(q.ctx(), w.IssueID)
				return err
			}); derr != nil {
				failed = errors.Join(failed, derr)
			}
			continue
		}
		if is.EventCount == nil || *is.EventCount < 0 {
			missingErr := errors.New("bugsink issue_get " + w.IssueID + ": missing digested_event_count")
			if cerr := recordCheck(w.IssueID, checkedAt, missingErr); cerr != nil {
				failed = errors.Join(failed, cerr)
			}
			failed = errors.Join(failed, missingErr)
			continue
		}
		if *is.EventCount < bugsinkOpenThreshold {
			if cerr := recordCheck(w.IssueID, checkedAt, nil); cerr != nil {
				failed = errors.Join(failed, cerr)
			}
			continue
		}
		events, err := bugsinkEventsRead(ctx, a, w.Project, w.IssueID)
		if err != nil {
			if cerr := recordCheck(w.IssueID, checkedAt, err); cerr != nil {
				failed = errors.Join(failed, cerr)
			}
			if !strings.Contains(err.Error(), "connection-unavailable") {
				failed = errors.Join(failed, err)
			}
			continue
		}
		if !bugsinkThresholdMet(events, bugsinkOpenThreshold, bugsinkOpenWindow) {
			if cerr := recordCheck(w.IssueID, checkedAt, nil); cerr != nil {
				failed = errors.Join(failed, cerr)
			}
			continue
		}
		project := w.BugsinkProject
		if !bugsinkProjectName.MatchString(project) {
			project = ""
		}
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			n, err := q.db().BugsinkWaitingDelete(q.ctx(), w.IssueID)
			if err != nil || n == 0 {
				return err
			}
			_, err = bugsinkProblem(q, w.IssueID, project, "NEW", is.Title)
			return err
		}); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// bugsinkIssue: what the pass needs of issue_get. Title joins the reported title, type and value as the alert does;
// it is untrusted and only matched against errors.ignore.
type bugsinkIssue struct {
	Missing, Resolved, Muted bool
	LastSeen                 *time.Time
	EventCount               *int
	Title                    string
}

// dormantOnly: closed() holds only because the issue is quiet past bugsinkQuiet.
func (is bugsinkIssue) dormantOnly() bool {
	return is.closed() && !is.Missing && !is.Resolved && !is.Muted
}

// closed: the held problem of the issue closes: missing, resolved, muted or quiet past bugsinkQuiet.
func (is bugsinkIssue) closed() bool {
	return is.Missing || is.Resolved || is.Muted || (is.LastSeen != nil && time.Since(*is.LastSeen) > bugsinkQuiet)
}

// failsSince: the issue is neither resolved nor muted in Bugsink and had an event after t.
func (is bugsinkIssue) failsSince(t time.Time) bool {
	return !is.Missing && !is.Resolved && !is.Muted && is.LastSeen != nil && is.LastSeen.After(t)
}

// bugsinkIssueRead reads issue_get as the project. A variable so tests answer without a gateway.
var bugsinkIssueRead = func(ctx context.Context, a *App, project, issue string) (bugsinkIssue, error) {
	token, release, err := readTokenFor(ctx, a, bugsinkConn, project)
	if err != nil {
		return bugsinkIssue{}, err
	}
	defer release()
	return issueState(gatewayCall(ctx, token, bugsinkConn, "issue_get", map[string]string{"issue": issue}, gatewayProviders[bugsinkConn].Tools["issue_get"].Idempotent), issue)
}

// issueState accepts an issue_get answer and Bugsink's own 404 ({"detail": ...}) as a missing issue.
// A 404 of another shape (a gateway refusal, a moved API) is an error.
func issueState(line contract.CallLine, issue string) (bugsinkIssue, error) {
	if line.Outcome != contract.CallOutcomeOk {
		var nf struct {
			Detail *string `json:"detail"`
		}
		if deref(line.ErrorCode) == "http-404" && json.Unmarshal(line.Output, &nf) == nil && nf.Detail != nil {
			return bugsinkIssue{Missing: true}, nil
		}
		return bugsinkIssue{}, errors.New("bugsink issue_get " + issue + ": " + deref(line.ErrorCode))
	}
	var raw struct {
		IsResolved         *bool  `json:"is_resolved"`
		IsMuted            bool   `json:"is_muted"`
		LastSeen           string `json:"last_seen"`
		DigestedEventCount *int   `json:"digested_event_count"`
		Title              string `json:"title"`
		CalculatedType     string `json:"calculated_type"`
		CalculatedValue    string `json:"calculated_value"`
	}
	if err := json.Unmarshal(line.Output, &raw); err != nil {
		return bugsinkIssue{}, errors.New("bugsink issue_get " + issue + ": invalid response")
	}
	if raw.IsResolved == nil {
		return bugsinkIssue{}, errors.New("bugsink issue_get " + issue + ": no is_resolved")
	}
	is := bugsinkIssue{Resolved: *raw.IsResolved, Muted: raw.IsMuted, EventCount: raw.DigestedEventCount, Title: raw.Title + "\n" + raw.CalculatedType + ": " + raw.CalculatedValue}
	if is.Resolved || is.Muted || raw.LastSeen == "" {
		return is, nil
	}
	lastSeen, err := time.Parse(time.RFC3339Nano, raw.LastSeen)
	if err != nil {
		return bugsinkIssue{}, errors.New("bugsink issue_get " + issue + ": invalid last_seen")
	}
	is.LastSeen = &lastSeen
	return is, nil
}

// bugsinkEventsRead reads issue_events as the project. A variable so tests answer without a gateway.
var bugsinkEventsRead = func(ctx context.Context, a *App, project, issue string) ([]time.Time, error) {
	token, release, err := readTokenFor(ctx, a, bugsinkConn, project)
	if err != nil {
		return nil, err
	}
	defer release()
	return issueEventsState(gatewayCall(ctx, token, bugsinkConn, "issue_events", map[string]string{"issue": issue}, gatewayProviders[bugsinkConn].Tools["issue_events"].Idempotent), issue)
}

// issueEventsState parses an issue_events reply into event ingestion timestamps. Missing results or missing/invalid
// ingested_at is an error so incomplete data keeps a waiting alert waiting.
func issueEventsState(line contract.CallLine, issue string) ([]time.Time, error) {
	if line.Outcome != contract.CallOutcomeOk {
		return nil, errors.New("bugsink issue_events " + issue + ": " + deref(line.ErrorCode))
	}
	var raw struct {
		Results []struct {
			IngestedAt string `json:"ingested_at"`
		} `json:"results"`
	}
	if err := json.Unmarshal(line.Output, &raw); err != nil {
		return nil, errors.New("bugsink issue_events " + issue + ": invalid response")
	}
	if raw.Results == nil {
		return nil, errors.New("bugsink issue_events " + issue + ": no results")
	}
	times := make([]time.Time, 0, len(raw.Results))
	for _, ev := range raw.Results {
		if ev.IngestedAt == "" {
			return nil, errors.New("bugsink issue_events " + issue + ": missing ingested_at")
		}
		t, err := time.Parse(time.RFC3339Nano, ev.IngestedAt)
		if err != nil {
			return nil, errors.New("bugsink issue_events " + issue + ": invalid ingested_at")
		}
		times = append(times, t)
	}
	return times, nil
}

// bugsinkThresholdMet reports whether times contain at least threshold events within any window span.
func bugsinkThresholdMet(times []time.Time, threshold int, window time.Duration) bool {
	if threshold <= 0 {
		return true
	}
	if len(times) < threshold {
		return false
	}
	sorted := slices.Clone(times)
	slices.SortFunc(sorted, time.Time.Compare)
	for i := 0; i+threshold-1 < len(sorted); i++ {
		if sorted[i+threshold-1].Sub(sorted[i]) <= window {
			return true
		}
	}
	return false
}

// bugsinkReadable: whether the coordinator has a readable Bugsink route for fleetProject (gateway configured, bugsink
// connection takes calls with an active key, and the connection is granted to fleetProject). A variable so tests answer
// without a gateway.
var bugsinkReadable = func(q *Request, fleetProject string) (bool, error) {
	if gatewayURL() == "" {
		return false, nil
	}
	ok, err := q.db().ConnTakesCalls(q.ctx(), bugsinkConn)
	if err != nil || !ok {
		return false, err
	}
	sys := "coordinator"
	g, err := mintSpecs(q, mintRun{ProjectID: &fleetProject, Step: true, SystemActor: &sys}, []string{bugsinkConn})
	if err != nil {
		return false, err
	}
	for _, spec := range g.Connections {
		if spec.Name != bugsinkConn {
			continue
		}
		var hasIssue, hasEvents bool
		for _, t := range spec.Tools {
			switch t.Name {
			case "issue_get":
				hasIssue = true
			case "issue_events":
				hasEvents = true
			}
		}
		return hasIssue && hasEvents, nil
	}
	return false, nil
}

// bugsinkKeyed: the gateway is configured and the bugsink connection takes calls with an active key. A variable so
// tests answer without a gateway.
var bugsinkKeyed = func(ctx context.Context, a *App) (bool, error) {
	if gatewayURL() == "" {
		return false, nil
	}
	ok := false
	err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ok, err = q.db().ConnTakesCalls(q.ctx(), bugsinkConn)
		return err
	})
	return ok, err
}
