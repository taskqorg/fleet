// Browser errors go to Bugsink, Fleet's error tracker (docs/designs/fleet-error-tracking.md), through the Sentry
// browser SDK. Events take Fleet's own tunnel POST /api/errors: same origin, so blockers keep them and no public ingest
// is needed; the coordinator checks the DSN and names the person (the SDK sends no personal data). main.tsx imports
// this module first and it imports no app module, so the SDK is up before any other app module runs; main.tsx then
// names what is not reported and the version (configureErrors). Without a DSN (config/bugsink.json) nothing starts.
import {
  init, captureEvent, captureException, breadcrumbsIntegration, browserApiErrorsIntegration, dedupeIntegration, functionToStringIntegration,
  eventFiltersIntegration, globalHandlersIntegration, httpContextIntegration, linkedErrorsIntegration,
} from '@sentry/browser';
import bugsink from '../../config/bugsink.json' with { type: 'json' };
import type { Ops } from '../../contracts/generated/ops.ts';

type RequestTarget = keyof Ops | 'POST /api/tools' | 'GET /{screen...}' | 'GET /ui-release.json' | 'GET /api/results/{id}' | 'PUT /api/uploads/{id}';
type ReplyStage = 'body_read' | 'body_aborted' | 'json_parse' | 'shape' | 'unknown';
type EdgeFailure = {
  target: RequestTarget; kind: 'transport' | 'http' | 'reply'; status?: number; traceId?: string;
  replyStage?: ReplyStage; pagehide?: boolean; departed?: boolean;
};
const responseTraces = new WeakMap<object, { traceId: string; observesPagehide: boolean; departureSignal?: AbortSignal }>();
const departure = new AbortController();
const departureReason = new DOMException('Fleet document departed', 'AbortError');
/** How long after beforeunload the document counts as leaving: a navigation the person cancels leaves no other event. */
const LEAVING_MS = 10_000;
let unloadAskedAt: number | undefined;
/**
 * The document is going away: a navigation asked to unload it or it was hidden for good. The browser cancels its
 * requests then, so a transport failure or an interrupted body is expected and not an error.
 */
const leaving = () => departure.signal.aborted || (unloadAskedAt !== undefined && performance.now() - unloadAskedAt < LEAVING_MS);

/**
 * A coordinator restart answers 502 or 503 for a while. Bugsink bursts of such failures from restarts lasted 6-32 s
 * (nav_counts events of 2026-12-04..07), so failures are reported only once they last longer than this.
 */
const RESTART_WINDOW_MS = 45_000;
/** Failures without a success between them. A pause longer than the window is not failing time: it starts a new burst. */
type Failing = { since: number; last: number; bursts: number; reported: boolean };
/** By operation, and 'any' for all requests together. A success of the operation, or of any request, ends the entry. */
const failing = new Map<RequestTarget | 'any', Failing>();
function noteFailure(key: RequestTarget | 'any', now: number) {
  const f = failing.get(key) ?? { since: now, last: now, bursts: 1, reported: false };
  if (now - f.last > RESTART_WINDOW_MS) { f.since = now; f.bursts++; }
  f.last = now;
  failing.set(key, f);
  // Operations are read again every 3 s to 10 min. One read less often than the window shows it by its third failure.
  return { f, long: now - f.since >= RESTART_WINDOW_MS || f.bursts > 2 };
}
/** Whether this 502/503 is to be reported: once per outage of all requests, and once per operation that fails alone. */
function outageReportable(target: RequestTarget) {
  const now = performance.now(), any = noteFailure('any', now), own = noteFailure(target, now);
  if (any.f.reported || own.f.reported || !(any.long || own.long)) return false;
  return any.f.reported = own.f.reported = true;
}
function succeeded(target: RequestTarget) {
  // The end of a reported outage: the other operations' failures belonged to it.
  if (failing.get('any')?.reported) for (const [key, f] of failing) if (!f.reported) failing.delete(key);
  failing.delete('any');
  failing.delete(target);
}

/** The trace and parent span id a request's traceparent carries. */
export type TraceLink = { traceId: string; spanId: string };
function newLink(): TraceLink | undefined {
  const random = crypto.getRandomValues(new Uint8Array(24));
  if (!random.subarray(0, 16).some(Boolean) || !random.subarray(16).some(Boolean)) return undefined;
  const hex = Array.from(random, byte => byte.toString(16).padStart(2, '0')).join('');
  return { traceId: hex.slice(0, 32), spanId: hex.slice(32) };
}
/** A link for an action wait: its requests become children of the wait's span. */
export const waitLink = () => enabled ? newLink() : undefined;

let ignored: (e: unknown) => boolean = () => false;
const enabled = typeof window !== 'undefined' && !!bugsink.web;
/** A URL without query and fragment. */
const pathOnly = (u: string) => u.replace(/[?#].*$/, '');
let release: () => string | null = () => null;

/** What is not reported (an operation's own failure, an access change), the Fleet version and the route this tab shows. */
export function configureErrors(o: { ignore: (e: unknown) => boolean; release: () => string | null; route: () => string }) { ignored = o.ignore; release = o.release; routeName = o.route; }

// The traces of the requests made until the page has loaded: the page load's span names them.
let loadTraces: string[] | undefined = enabled ? [] : undefined;

if (enabled) {
  window.addEventListener('pagehide', event => { if (!event.persisted) departure.abort(departureReason); });
  window.addEventListener('beforeunload', () => { unloadAskedAt = performance.now(); });
  // The page load, after the load event has ended. A tab loaded in the background waits for nobody.
  window.addEventListener('load', () => setTimeout(() => {
    const ms = (performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined)?.loadEventEnd;
    const hidden = performance.getEntriesByType('visibility-state').some(e => e.name === 'hidden' && e.startTime < (ms ?? 0));
    if (ms && !hidden) reportWait({ kind: 'page', ms, requests: loadTraces });
    loadTraces = undefined;
  }), { once: true });
  const dedupe = dedupeIntegration();
  init({
    dsn: bugsink.web, tunnel: '/api/errors', environment: 'production',
    // A browser notice, not an error: the layout settled in the next frame (Chromium reports it through window.onerror).
    ignoreErrors: [/ResizeObserver loop (completed with undelivered notifications|limit exceeded)/],
    // No personal data from the browser (SDK 11's form of sendDefaultPii off): no user fields, cookies or bodies.
    dataCollection: { userInfo: false, cookies: false, httpBodies: [] },
    // Errors only: no sessions, tracing or replay.
    defaultIntegrations: [
      eventFiltersIntegration({ disableErrorDefaults: true }),
      functionToStringIntegration(), browserApiErrorsIntegration(), breadcrumbsIntegration(), globalHandlersIntegration(),
      linkedErrorsIntegration(), {
        ...dedupe,
        // Bugsink groups request events and needs every occurrence, including consecutive identical failures.
        processEvent(event, hint, client) {
          if (hint.data?.fleetRequestEdge || hint.data?.fleetWait) return event;
          return dedupe.processEvent ? dedupe.processEvent(event, hint, client) : event;
        },
      }, httpContextIntegration(),
    ],
    // Query strings can carry tokens or search text: only the origin and path of a URL leave the browser.
    beforeBreadcrumb(crumb) {
      if (crumb.category === 'sentry.event' && crumb.message === WAIT) return null;
      if (crumb.data) for (const k of ['url', 'from', 'to']) if (typeof crumb.data[k] === 'string') crumb.data[k] = pathOnly(crumb.data[k]);
      return crumb;
    },
    beforeSend(event, hint) {
      const wait: (Wait & { route: string }) | undefined = hint.data?.fleetWait;
      if (wait) {
        const v = release();
        return {
          type: event.type, event_id: event.event_id, timestamp: event.timestamp, environment: 'production', platform: 'javascript',
          ...(v ? { release: v } : {}), level: 'info', message: event.message,
          tags: { source: 'wait', wait_kind: wait.kind, route: wait.route, duration_ms: String(Math.round(wait.ms)),
            ...(wait.kind === 'action' ? { ok: String(wait.ok) } : {}),
            ...(wait.operation ? { operation: wait.operation } : {}),
            ...(wait.link ? { trace_id: wait.link.traceId, span_id: wait.link.spanId } : {}),
            ...(wait.requests ? { requests: wait.requests.join(',') } : {}) },
        };
      }
      const edge: EdgeFailure | undefined = hint.data?.fleetRequestEdge;
      if (edge) {
        // SDK integrations can attach the current page, scope and breadcrumbs.
        // Request reports retain only this event's fixed metadata.
        const v = release();
        const departed = !!edge.departed;
        return {
          type: event.type, event_id: event.event_id, timestamp: event.timestamp, environment: 'production', platform: 'javascript',
          ...(v ? { release: v } : {}),
          level: departed ? 'info' : 'error',
          message: event.message,
          fingerprint: event.fingerprint,
          tags: { source: departed ? 'request-departure' : 'request-edge', operation: edge.target, failure: edge.kind,
            ...(edge.traceId ? { trace_id: edge.traceId } : {}),
            ...(edge.replyStage ? { reply_stage: edge.replyStage } : {}),
            ...(edge.pagehide ? { document_departure: 'pagehide' } : {}),
            ...(departed ? { departure_evidence: 'signal_abort' } : {}),
            ...(edge.status === undefined ? {} : { status: String(edge.status) }) },
        };
      }
      if (ignored(hint.originalException)) return null;
      if (event.request) {
        if (event.request.url) event.request.url = pathOnly(event.request.url);
        delete event.request.query_string;
        if (event.request.headers) { delete event.request.headers.Referer; delete event.request.headers.referer; }
      }
      // The version as system_versions and the version chip show it; unknown until the first version check.
      const v = release();
      if (v) event.release = v;
      return event;
    },
  });
}

function captureEdge(edge: EdgeFailure) {
  if (!enabled) return;
  const departed = !!edge.departed;
  captureEvent({
    message: (departed ? 'Fleet request interrupted by page departure: ' : 'Fleet request failed at the edge: ') + edge.target,
    fingerprint: [departed ? 'fleet-request-departure' : 'fleet-request-edge', edge.target, edge.kind],
  }, { data: { fleetRequestEdge: edge } });
}

/**
 * A wait the person saw: the page's load, or an action until its reply. It goes through the tunnel, the coordinator
 * records it as a span and Bugsink never gets it. Names, milliseconds and the trace link only.
 */
export type Wait = { kind: 'page' | 'action'; ms: number; ok?: boolean; operation?: keyof Ops; link?: TraceLink; requests?: string[] };
const WAIT = 'Fleet wait';
let routeName: () => string = () => 'other';
export function reportWait(wait: Wait) {
  if (enabled) captureEvent({ message: WAIT }, { data: { fleetWait: { ...wait, route: routeName() } } });
}

export function objectReply(data: unknown): data is Record<string, unknown> {
  return data !== null && typeof data === 'object' && !Array.isArray(data);
}

function classifyReplyRejection(error: unknown): ReplyStage {
  if (error instanceof SyntaxError) return 'json_parse';
  if (error instanceof TypeError) return 'body_read';
  if (error instanceof DOMException && error.name === 'AbortError') return 'body_aborted';
  return 'unknown';
}

/** A caller detected a missing field before it could use its typed reply. */
export function reportFleetUnusable(target: RequestTarget, signal: AbortSignal) {
  if (!signal.aborted) captureEdge({ target, kind: 'reply' });
}

type FleetResponse = Pick<Response, 'status' | 'ok' | 'type' | 'redirected'> & { headers: Pick<Headers, 'get'> };
function ignoreResponse(r: FleetResponse) {
  return r.redirected || r.type === 'opaqueredirect' || (r.status >= 300 && r.status < 400)
    || [401, 403, 407, 499].includes(r.status) || r.headers.get('cf-mitigated') === 'challenge';
}

export function reportFleetReply(target: RequestTarget, r: FleetResponse, data: unknown, signal?: AbortSignal, rejection?: { error: unknown }) {
  if (!enabled || signal?.aborted || ignoreResponse(r)) return;
  const trace = responseTraces.get(r);
  const traceId = trace?.traceId;
  if (r.ok) {
    succeeded(target); // an upload does not go through fleetFetch
    if (data === undefined) {
      const replyStage = rejection ? classifyReplyRejection(rejection.error) : 'shape';
      const departed = trace?.departureSignal?.reason === departureReason && rejection?.error === departureReason;
      // The browser cancelled the body with the document.
      if (!departed && (replyStage === 'body_read' || replyStage === 'body_aborted') && leaving()) return;
      captureEdge({ target, kind: 'reply', status: r.status, traceId, replyStage: traceId ? replyStage : undefined,
        pagehide: trace?.observesPagehide && departure.signal.aborted, departed });
    }
    return;
  }
  if (objectReply(data) && data.statusCode === r.status
      && typeof data.error === 'string' && typeof data.message === 'string') return;
  if ((r.status === 502 || r.status === 503) && !outageReportable(target)) return;
  captureEdge({ target, kind: 'http', status: r.status, traceId });
}

export async function fleetFetch(target: RequestTarget, url: string, init: RequestInit, link?: TraceLink) {
  let traceId: string | undefined;
  if (enabled && init.redirect === 'manual' && URL.parse(url, document.baseURI)?.origin === location.origin) {
    const sent = link ?? newLink();
    if (sent) {
      traceId = sent.traceId;
      loadTraces?.push(traceId);
      const headers = new Headers(init.headers);
      headers.set('traceparent', `00-${traceId}-${sent.spanId}-01`);
      init = { ...init, headers };
    }
  }
  const observesPagehide = !!traceId && !init.keepalive && !departure.signal.aborted;
  const callerSignal = init.signal;
  // Only abandon the affected read operations and GET probes. Writes retain their original signal.
  const cancellableRead = target === 'home_view' || target === 'balance_summary' || target.startsWith('GET ');
  const departureSignal = observesPagehide && cancellableRead
    ? (callerSignal ? AbortSignal.any([callerSignal, departure.signal]) : departure.signal) : undefined;
  try {
    const response = await fetch(url, departureSignal ? { ...init, signal: departureSignal } : init);
    if (traceId) responseTraces.set(response, { traceId, observesPagehide, departureSignal });
    if (response.ok) succeeded(target);
    return response;
  } catch (error) {
    const departed = departureSignal?.reason === departureReason && error === departureReason;
    // A request the browser cancelled with the document is no edge failure; one with the departure signal's own
    // evidence is still recorded as a departure.
    if (!callerSignal?.aborted && (departed || !(error instanceof DOMException && error.name === 'AbortError' || leaving()))) {
      captureEdge({ target, kind: 'transport', traceId, departed, pagehide: observesPagehide && departure.signal.aborted });
    }
    throw error;
  }
}

/** GET callers own their body format. Inspect an HTTP error without consuming the caller's reply. */
export async function fleetRead(target: RequestTarget, url: string, init: RequestInit = {}) {
  const r = await fleetFetch(target, url, { redirect: 'manual', ...init });
  if (enabled && !r.ok && !ignoreResponse(r)) {
    if (r.headers.get('content-type')?.includes('json')) {
      void r.clone().json().catch(() => undefined).then((data: unknown) => reportFleetReply(target, r, data));
    } else {
      reportFleetReply(target, r, undefined);
    }
  }
  return r;
}

export async function resultJSON(r: Response): Promise<unknown> {
  let data: unknown;
  let rejection: { error: unknown } | undefined;
  try {
    data = await r.json();
    return data;
  } catch (error) {
    rejection = { error };
    throw error;
  } finally {
    if (r.ok) reportFleetReply('GET /api/results/{id}', r, objectReply(data) ? data : undefined, undefined, rejection);
  }
}

/** A render crash caught by the app's boundary (it is not an uncaught error, so the global handlers do not see it). */
export function captureRender(error: unknown) {
  if (enabled && !ignored(error)) captureException(error, { tags: { source: 'render' } });
}
