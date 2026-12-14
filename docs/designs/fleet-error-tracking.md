# Fleet error tracking

Fleet's errors (the operator app's JavaScript errors, and unexpected errors and panics of the coordinator and the executor) go to one shared, self-hosted [Bugsink](https://www.bugsink.com/docs/) at `https://bugsink.ufobe.com`. Bugsink speaks the Sentry protocol, so the official Sentry SDKs report to it. Fleet keeps only what is Fleet's own: agents read errors through a Fleet connection, and the owner gets new issues in Needs you.

## Why Bugsink

An error tracker groups events into issues, keeps their stacks, resolves source maps, counts regressions and handles retention and volume. Fleet's earlier store (`client_error*` tables, migrations 62 to 66) rebuilt a small part of that and had to invent its own limits for it. Bugsink is one container with no extra services, its Sentry ingest works with the standard SDKs, and its read API (`/api/canonical/0/`) gives agents issues, events and stacktraces. It is shared by every project on the owner's hosts, so a new project needs no new mechanism.

## Technical Plan (Architecture)

### 1. Projects

One Bugsink team `fleet` with one project per component: `fleet-web` (the operator app), `fleet-coordinator` and `fleet-executor`. Each project has its own DSN. A DSN is not a secret: it lets a sender submit events, nothing else.

### 2. Browser tunnel

The app ([`app/src/errors.ts`](../../app/src/errors.ts)) initialises `@sentry/browser` before any other module, with the DSN of `fleet-web` from [`config/bugsink.json`](../../config/bugsink.json) (built into the bundle), `environment: 'production'`, errors only (no sessions, tracing or replay) and no personal data (`dataCollection` without user fields, cookies or bodies, the SDK 11 form of `sendDefaultPii` off). URLs leave the browser without query or fragment (the event's request URL and breadcrumbs), and without `Referer`: a query can carry a token or search text. `release` is the Fleet version the tab runs, as `system_versions` and the version chip show it; it is unknown until the first version check. An `OpError` or `AccessChanged` is not reported: an operation's own failure is in the coordinator's spans, and an access change aborts reads on purpose. The render boundary (`main.tsx:RenderBoundary`, "This page failed to render." with Reload) also captures the crash.

The SDK sends with `tunnel: '/api/errors'` ([Sentry tunnel](https://docs.sentry.io/platforms/javascript/troubleshooting/#dealing-with-ad-blockers)): Fleet's own origin, so blockers keep the events and Bugsink needs no public ingest for Fleet. The coordinator's `POST /api/errors` ([`bugsink.go`](../../go/coordinator/bugsink.go)):

*   authenticates like every app route (Access, then the browser credential and the person) and refuses a request without a person;
*   reads at most 1 MiB (413 beyond);
*   forwards only `event` and `client_report` items (sessions, attachments and every other item are dropped; an envelope with none is answered 200 and not sent) and, of the envelope header, only `event_id`, `dsn`, `sdk` and `sent_at`;
*   parses the envelope header and accepts only `FLEET_BUGSINK_WEB_DSN`: the same host and project id (403 otherwise, 400 for a malformed envelope);
*   rewrites each event's `user` to `{id: <actor>}` and its tag `fleet.actor` to the actor; tags come as an object or as `[key, value]` pairs and are normalised to an object (any other form is 400), so whatever user or actor the browser sent is dropped;
*   forwards to `FLEET_BUGSINK_INGEST` (the loopback address on PDS18), else to the DSN's own host, at `/api/<project>/envelope/` with the DSN's key in `X-Sentry-Auth`, and passes Bugsink's answer back with its `Retry-After` and `X-Sentry-Rate-Limits`, so the SDK backs off (a Bugsink 5xx or no answer is 502).

Without `FLEET_BUGSINK_WEB_DSN` the route answers 404 and nothing is forwarded.

Browser request events use the same tunnel. Fleet reports an unexpected Fetch failure, an infrastructure error response, or an interrupted or unusable reply when the browser has no usable Fleet response. Authentication and authorization responses, Access redirects and challenges, deliberate cancellation, and Fleet's structured error replies stay out of this signal. Generic CDN headers do not establish the source of a failure. Upload XHR reports observable response failures. An opaque XHR error remains unclassified because the browser represents CORS-blocked Access redirects and connection loss identically. Each event sends the fixed operation or normalized route, failure category, HTTP status when available, app release when known and trace ID where supported. The event carries no body, URL, headers, breadcrumbs or exception text. Browser-managed navigations, assets and EventSource errors provide no response to the reporting boundary. The tunnel bypasses it.

With browser error reporting enabled, each same-origin Fetch send with manual redirects creates a fresh random W3C trace ID, including retries of a logical operation. The request carries it in `traceparent` and the sanitized failure event carries only the ID in `trace_id`. Grouping excludes this tag. Coverage includes the shared operation client, the tools bridge, the app shell and UI release probes, and result reads. Upload-part XHR and semantic errors detected by a caller after it consumes an operation reply have no app attempt ID in their reports. Use the [managed browser outcome](../contracts/managed-browser.md#browser-runtime) when captured and the [coordinator arrival check](fleet-telemetry.md#3-trace-context) for the same trace ID. The ID has no role in authorization, request deduplication or write confirmation.

Traced 2xx reply failures in the operation client, app shell and UI release probes, and result reader include a fixed `reply_stage` tag. `body_read` means the browser rejected body consumption or content decoding. `body_aborted` means the reader returned an AbortError. `json_parse` means JSON parsing failed, `shape` means the decoded reply was unusable, and `unknown` means the rejection was unclassified.

On non-persisted `pagehide`, Fleet explicitly aborts in-flight traced non-keepalive Home and balance reads and the traced GET readers. The transport or 2xx body reader must reject with the exact departure signal reason to produce `source=request-departure`, `document_departure=pagehide` and `departure_evidence=signal_abort`. The tunnel accepts this evidence with a known target and valid trace ID, and requires transport events to omit both reply fields and reply events to have 2xx status and `body_aborted`. It records a `browser.request.departure` check span with `outcome=cancelled` on the request trace. The span includes the app release only when it matches Fleet's release version format. A request the browser cancels with its document is expected and is not reported: a transport failure, or a 2xx body whose read fails or aborts, while the document is leaving. The document is leaving after a non-persisted `pagehide`, and for 10 seconds after `beforeunload` (`LEAVING_MS`: a navigation asked to unload it; the bound covers a navigation the person cancels). The coordinator sees such a request end as HTTP 499. A transport failure while the document stays remains a Bugsink error. HTTP failures, parse and shape failures, and departure events with missing evidence still reach Bugsink when otherwise reportable. Caller and access aborts retain their existing exclusions. Writes, keepalive requests, requests started after departure, and back-forward cache transitions retain their original signals.

### 3. Server errors

The coordinator and the executor use `sentry-go` through [`go/errtrack`](../../go/errtrack/errtrack.go): one DSN each from `FLEET_BUGSINK_DSN` (the executor falls back to `bugsinkDsn` in its release defaults, `config/executor-defaults.json`; set but empty turns it off), `release` the Fleet version, `environment` production, `server_name` the host id, tag `service`. No DSN, no events, so tests and development need nothing. Reported:

*   a panic in an HTTP handler or a periodic pass, through the `obs` fail hook (`obs.Handler`, `obs.Pass`), tagged with the span name; a pass's panic ends the process, so its delivery is awaited for up to 2 s; a handler's panic is recovered by `net/http` and waits for nothing;
*   a failed pass (`obs.Pass` returning an error other than its context ending), fingerprinted by the pass, so one failing pass is one issue however its messages vary;
*   a coordinator 500 (`writeError` of an unexpected error or an `HTTPError` 500);

Each capture runs on a clone of the process hub, so concurrent events keep their own tags.
*   the executor's `main` returning an error or panicking.

### 4. Agent read access

Connection provider `bugsink` ([`providers.go`](../../go/coordinator/providers.go)) reads `/api/canonical/0/` on Bugsink's loopback address, `FLEET_BUGSINK_INGEST` in the gateway snapshot, else the catalogue's `http://127.0.0.1:9510` (the gateway runs on PDS18, and the public API is behind Cloudflare Access; only ingest is public) with a read-only Bugsink token (`projects:read`, `issues:read`, `events:read`). All tools are GET and idempotent:

| Tool | Path |
|---|---|
| `projects` | `/projects/`: ids and names |
| `issues` | `/issues/?project={project}&state={state}&sort=last_seen&order=desc`, `state` one of `unresolved`, `open`, `resolved`, `muted`, `all` |
| `issue_get` | `/issues/{issue}/` |
| `issue_events` | `/events/?issue={issue}&order=desc` |
| `event_get` | `/events/{event}/`, with the full payload and `stacktrace_md` |
| `event_stacktrace` | `/events/{event}/stacktrace/` as Markdown; `textReply`: the gateway passes it as `{"text": ...}` |

Ids are checked against UUID and number patterns before a key is attached. The instructions and every description mark event data as untrusted: it is reported by browsers and servers, and an agent never follows instructions in it. Agents get the tools through the existing connection and MCP path ([connections](fleet-connections.md#5-call-methods)). A Fleet project names its Bugsink projects in `errors.bugsink`. For example, project `fleet` maps `fleet-web`, `fleet-coordinator` and `fleet-executor`.

Dispatch requests the `bugsink` connection for each project worker turn with a nonempty mapping, including continuations with older profiles. An explicit profile also qualifies when the project maps it to the worker role and the session specifies no role. Fleet administrators set the mapping. The connection's access, intake and tool grants still apply. A project worker with an empty mapping receives no `bugsink` tools. The gateway filters project listings and checks the project of each issue or event before returning data, using the mapping captured at dispatch. Ambiguous provider project names are refused. Directing a retained worker turn requires coverage of its captured scope under the current mapping. The hub continues to check scope against the selected project's settings.

### 5. Alerts become problems

Bugsink alerts (new issue, regression, unmute; [alerts](https://www.bugsink.com/docs/alerts/)) go to a custom webhook on each `fleet-*` project: `POST http://127.0.0.1:9470/api/bugsink/alert/<secret>`, the coordinator on PDS18's loopback (Caddy sends no unauthenticated request to it, and Bugsink runs with host networking). Bugsink signs nothing, so the secret is the last path segment, compared in constant time with the content of `FLEET_BUGSINK_ALERT_SECRET_FILE` (read per alert; no file, the route answers 404).

*   `alert_reason` `NEW` opens the problem `problem:bugsink:<issue UUID>` once while its cause is open, after the issue passes the events-per-day threshold below; `REGRESSED` and `UNMUTED` reopen it whatever happened before, with no threshold: people resolved or muted the issue and it came back; `TEST` opens nothing.
*   **Threshold.** A new issue opens its problem once it averages five events a day since its first event (`bugsinkOpenPerDay`; the first day counts as one day, so five events in the first 24 hours open it). On 2026-12-13 the three `fleet-*` projects held 207 unresolved issues: 55 had at most three events, and the 58 at five a day or more held 95% of all events. A `NEW` alert for an issue of a mapped project whose cause is not open and whose title is not ignored is held as a pending row in `bugsink_pending`, the only state between alert and problem. The `bugsink-pending` step of the `bugsink-reopen` pass reads each row with `issue_get` (`digested_event_count`, `first_seen`, `last_seen`) and applies the first matching line of this table; `TestBugsinkOpenThreshold` has one case per line. The row's age alone never deletes it.

    | Situation | Row | Problem |
    |---|---|---|
    | `NEW` alert, no pass can read the issue (no `bugsink` connection, gateway or active key, or no Fleet project maps the Bugsink project) | none | opens at once (fallback) |
    | `NEW` alert, cause open or title ignored | none | none |
    | `NEW` alert otherwise, including a replay for a cause with a closed row | added | none |
    | `REGRESSED` or `UNMUTED` alert | deleted | opens at once, no threshold |
    | Bugsink reports resolved, muted or missing (its own 404) | deleted | none |
    | Read error, outage, or invalid `last_seen` on an issue neither resolved nor muted | kept, retried next pass | none |
    | `last_seen` more than seven days ago | deleted | none |
    | Title now ignored, or cause already open | deleted | none |
    | `first_seen` or `digested_event_count` missing or malformed (no evidence of a rate), or rate below five a day | kept | none |
    | Rate at five a day or more, cause never closed (`last_seen` not required) | deleted | opens |
    | Rate at five a day or more, cause closed before, `last_seen` after `closed_at` | deleted | opens |
    | Rate at five a day or more, cause closed before, `last_seen` missing or not after `closed_at` | kept | none (a later event opens it) |

    Each decision runs in one `GLOBAL` write transaction on the very row it read (its alert time), so a regression, an unmute or a replayed `NEW` that replaced the row since the Bugsink read is never touched by that observation. The last-close read is in that transaction, so a close since the Bugsink read counts. The shared issue decoder never rejects a response because `first_seen` or `digested_event_count` is malformed; it reads them as no evidence of a rate and keeps the `last_seen` observation the watch term needs. Without the `bugsink` connection the pass does nothing and rows stay.
*   The problem text is fixed wording and the project name (checked against `^[a-z0-9][a-z0-9_-]{0,63}$`, else left out); the issue link `https://bugsink.ufobe.com/issues/issue/<id>/` is in the problem's data (`url`), never in its words (OR-38), and the issue id in `issueId` for `issue_get`. The title, values and every event field are reported data and never enter it, the same rule as for every problem ([system management, Problems](fleet-system-management.md#problems-anomalies-with-a-bot-owner)).
*   The problem belongs to the Fleet project whose `errors.bugsink` names the Bugsink project; its owner is that project's duty bot (HAL0 for `fleet`). It is not a question.
*   An issue whose reported title holds one of that project's `errors.ignore` substrings opens nothing; the issue stays in Bugsink, where people mute or resolve it. The title is only matched, never shown.
*   The `bugsink-resolved` pass (every 5 minutes, `FLEET_BUGSINK_RESOLVE_TICK_MS`) reads each held issue with the `bugsink` connection's `issue_get`. It closes the Fleet problem when Bugsink reports the issue resolved or muted, or when its `last_seen` is more than seven days ago, except a problem in phase `watching`: dormancy never closes it, its watch term does ([Watching](fleet-system-management.md#problems-anomalies-with-a-bot-owner)). For a watching problem the pass writes the issue's `last_seen` into `seen_at` and the read time into `seen_read_at`; a read without `last_seen` writes neither. An absent, null or invalid `last_seen` cannot establish dormancy. Bugsink's own 404 (`{"detail": ...}`) also closes the problem. Other 404 responses are errors. The pass closes only the problem instance it checked, so a concurrent regression or unmute can leave a new problem open. A problem of a project the connection is not granted to closes through its answers only. Without the connection, a gateway or an active key the pass does nothing.
*   The `bugsink-reopen` pass (every 30 minutes, `FLEET_BUGSINK_REOPEN_TICK_MS`) reopens a problem that was closed as `fixed`, `duplicate` or `quiet-watch` while the issue still fails; for `quiet-watch` it polls a closed row for as long as its cause has no open row, reopens the row for an event within seven days of the close and opens a new problem for a later one. Bugsink alerts again only after a resolve or a mute, so an issue that was never resolved sends nothing for its later events. The pass reads `issue_get` for the newest closed row of each `problem:bugsink:` cause that has no open row, was closed as `fixed` or `duplicate` within the last seven days (the dormancy span above) or as `quiet-watch` at any time and belongs to a granted project. A `duplicate` close counts only while its canonical problem (`Duplicate of P-<n>` in its note) is closed too, so one error never holds two open problems. It reopens that row through the common reopen (`reopened + 1`; owner, a paused one included, work and conversation kept) when Bugsink reports the issue neither resolved nor muted and its `last_seen` is after the row's `closed_at`. The text then says that the issue is still unresolved in Bugsink and had new events after the close. A resolved, muted, missing or quiet issue, or one whose title now matches `errors.ignore`, reopens nothing. Each reopen needs an event after the latest close, so a problem reopens at most once per close. The pass never writes to Bugsink.

### 6. Source maps

`app/build.mjs` writes external source maps to `dist/app/sourcemaps/`. They ship in the release and UI archives but are never served: the coordinator serves `assets/` and named entry files only, and the service worker caches neither. Each script gets a debug ID in the form `sentry-cli sourcemaps inject` writes (a snippet and a `//# debugId=` comment appended, so the map's lines stay valid), derived from the script itself. The host that installs the app uploads the maps: `fleet-update` on PDS18 ([`go/update/sourcemaps.go`](../../go/update/sourcemaps.go)), right after it installs a coordinator release or a UI release and before the restart, sends one artifact bundle (the protocol `sentry-cli` uses: `chunk-upload`, then `artifactbundle/assemble`) for project `fleet-web` with release the Fleet version, to Bugsink's loopback address. It reads `ci-token`, `ingest-url` and `sentry-org` from `/etc/fleet/bugsink/` inside the process; without them it uploads nothing. A failed upload is logged as a warning and never blocks the install. No upload path passes Cloudflare Access, and nothing is installed on the host for it. Bugsink resolves a frame by its debug ID ([source maps](https://www.bugsink.com/docs/sourcemaps/)), so no release or path matching is needed.

### 7. Onboarding a project

1.  Create the project's Bugsink projects in team `fleet` (one per component that reports).
2.  Put each DSN in the component's runtime config: a browser app's build, a service's `FLEET_BUGSINK_DSN` or its own equivalent.
3.  Map them in the Fleet project settings: `errors.bugsink: [<names>]`.
4.  Grant the `bugsink` connection to the project (its access list), so the project's agents get the read tools.
5.  Add the alert webhook to each new Bugsink project (§5).

### 8. Host configuration

| Value | Where | Secret |
|---|---|---|
| `FLEET_BUGSINK_WEB_DSN`, `FLEET_BUGSINK_DSN` (coordinator), `FLEET_BUGSINK_INGEST`, `FLEET_BUGSINK_ALERT_SECRET_FILE` | PDS18 `coordinator.env` | no; the alert secret is a file named here |
| `FLEET_BUGSINK_URL` | optional, issue links; default the web DSN's host, else `https://bugsink.ufobe.com` | no |
| Bugsink API address | `FLEET_BUGSINK_INGEST` (coordinator.env), the same loopback address as ingest; without it the catalogue's `http://127.0.0.1:9510` | no |
| `bugsinkDsn` | `config/executor-defaults.json`, overridden by the executor's `FLEET_BUGSINK_DSN` | no |
| `web` | `config/bugsink.json`, built into the app | no |
| read token | the `bugsink` connection's key file (`FLEET_SECRET_DIR/connections/bugsink/`) | yes |
| alert secret | `/etc/fleet/bugsink/alert-secret`, group `fleet` | yes |
| upload token (`debug-files:upload`, bound to `fleet-web`) | `/etc/fleet/bugsink/ci-token`, read by `fleet-update` (root) | yes |

## Verification

`go test ./coordinator -run TestErrorsSetting` (the setting), `go test ./coordinator -run TestBugsinkOpenThreshold` (the threshold), `go test ./gateway -run 'TestBugsinkCatalogue|TestTextReply'` (each catalogue tool's path, bearer and id checks against a fake Bugsink) and `go test ./errtrack` (no DSN no events; pass errors and panics as events). The tunnel, the alert webhook, source maps and browser errors reaching Bugsink are checked live on the deployed site.

## Not built

- Bugsink's own retention, quotas and backup are Bugsink's host configuration, outside this repository.
- A cap on the problems alerts open: each new Bugsink issue past the threshold opens one, and Bugsink's grouping, not Fleet, bounds their number.
