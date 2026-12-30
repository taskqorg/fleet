// Authorized commit feed. Every transport callback belongs to one access generation.
import { cell } from './signal.ts';
import { op, accessControlOp } from './api.ts';
import { access, accessGeneration, ensureAccessGeneration, invalidateAccess, isAccessCurrent, onAccessInvalidated, registerAccessBaseline, type AccessBaseline } from './access.ts';
import type { Change, StreamCursor } from '../../contracts/generated/ops.ts';
export type { Change };
type Sub = { changes: (c: Change[]) => void; resync: () => void; pulse?: () => void };
export const feedState = cell<'connecting' | 'live'>('connecting');
let cursor: number | null = null, source: EventSource | null = null, failures = 0;
let timer: ReturnType<typeof setTimeout> | undefined, frame = 0, started = false;
let pending: Change[] = [];
let syncing: Promise<void> | undefined;
let rebasing = false, feedEpoch = 0;
const HELD_RETRY_MS = 250;
const history = new Map<string, Promise<{ cursor: number; changes: Change[]; resync?: boolean; held?: boolean }>>();
let unregisterBaseline: (() => void) | undefined;
const seen = new Set<number>(), subs = new Set<Sub>();
export function subscribe(s: Sub) { subs.add(s); return () => { subs.delete(s); }; }
export const currentCursor = () => cursor;
function reset() {
  source?.close(); source = null; clearTimeout(timer); timer = undefined;
  if (frame) cancelAnimationFrame(frame); frame = 0; pending = []; seen.clear(); cursor = null;
  syncing = undefined; rebasing = false; feedEpoch++; history.clear(); failures = 0;
  feedState.value = 'connecting';
}
onAccessInvalidated.add(reset);
function deliver(c: Change, generation: number) {
  if (!isAccessCurrent(generation) || seen.has(c.seq)) return;
  seen.add(c.seq); if (seen.size > 5000) seen.delete(seen.values().next().value!);
  pending.push(c);
  if (!frame) frame = requestAnimationFrame(() => {
    frame = 0; const batch = pending; pending = [];
    if (isAccessCurrent(generation)) for (const s of subs) s.changes(batch);
  });
}
const retryDelay = () => Math.min(1000 * 2 ** Math.max(0, failures - 1), 30_000);
function retry() {
  if (!started) return;
  clearTimeout(timer); timer = setTimeout(() => { void ensureAccessGeneration('feed retry').catch(retry); }, retryDelay());
}
// A resync (a gap in the cursor, or the server saw this person's grants change) goes to main.tsx, which checks the
// person quietly: the same person and grants rebase the feed and keep everything shown (rebaseFeed); another person or
// changed grants fence and validate anew. Without a handler (tests) it fences, as at start.
let resyncHandler: (() => void) | null = null;
export function setResyncHandler(fn: (() => void) | null) { resyncHandler = fn; }
let uiHashHandler: ((hash: string) => void) | null = null;
export function setUIHashHandler(fn: ((hash: string) => void) | null) { uiHashHandler = fn; }
function resync() {
  if (resyncHandler && access.peek().state === 'open') { source?.close(); source = null; rebasing = true; clearTimeout(timer); feedState.value = 'connecting'; resyncHandler(); return; }
  invalidateAccess('feed resync'); void ensureAccessGeneration('feed resync').catch(retry);
}
/**
 * A fresh cursor for the same person and grants: readers reread quietly what they hold (their resync), and the stream
 * continues from the new cursor. Nothing is cleared, so the page keeps its data while it catches up.
 */
export async function rebaseFeed() {
  const generation = accessGeneration(), epoch = feedEpoch;
  if (!started || !isAccessCurrent(generation)) return;
  try {
    const r = await op('changes_since', {}, { signal: AbortSignal.timeout(5000) });
    if (!isAccessCurrent(generation) || epoch !== feedEpoch) return;
    cursor = r.cursor; rebasing = false; pending = []; seen.clear();
    for (const s of subs) s.resync();
    connect(generation);
  } catch {
    if (isAccessCurrent(generation) && epoch === feedEpoch) {
      failures++;
      clearTimeout(timer);
      timer = setTimeout(() => { void rebaseFeed(); }, retryDelay());
    }
  }
}
/** Shared for restores from the same position. Positions follow transaction order and are never compared numerically. */
export function readSince(from: number, waitForHeld = true) {
  const key = from + ':' + waitForHeld;
  const existing = history.get(key);
  if (existing) return existing;
  const read = (async () => {
    const signal = AbortSignal.timeout(5000);
    let position = from;
    let heldWait = HELD_RETRY_MS;
    const changes: Change[] = [];
    for (;;) {
      const r = await op('changes_since', { cursor: position, limit: 1000 }, { signal });
      changes.push(...r.changes);
      if (r.resync || (!waitForHeld || !r.held) && (r.changes.length < 1000 || r.cursor === position)) {
        return { cursor: r.cursor, changes, resync: r.resync, held: r.held };
      }
      position = r.cursor;
      if (r.held && waitForHeld) {
        // Use the stream's held-transaction interval as the first retry and share the request deadline.
        await new Promise(resolve => setTimeout(resolve, Math.min(heldWait, 1000)));
        signal.throwIfAborted();
        heldWait *= 2;
      }
    }
  })();
  history.set(key, read);
  const clear = () => { if (history.get(key) === read) history.delete(key); };
  void read.then(clear, clear);
  return read;
}

export function syncFeed() {
  const generation = accessGeneration();
  if (syncing || rebasing || !started || !isAccessCurrent(generation) || cursor === null) return syncing;
  const from = cursor;
  const stream = source, epoch = feedEpoch;
  const work: Promise<void> = (async () => {
    try {
      const r = await readSince(from, false);
      if (!isAccessCurrent(generation) || source !== stream || epoch !== feedEpoch) return;
      if (r.resync) { resync(); return; }
      r.changes.forEach(c => deliver(c, generation));
      // SSE can advance while the request runs. Never move it back to an older HTTP snapshot.
      if (cursor === from) cursor = r.cursor;
      if (!source && typeof EventSource !== 'undefined') connect(generation);
      else if (source) {
        clearTimeout(timer); timer = undefined; failures = 0;
      }
      // Recheck a held suffix even if the existing or replacement stream is buffered.
      if (r.held) timer = setTimeout(() => { void syncFeed(); }, HELD_RETRY_MS);
    } catch {
      if (isAccessCurrent(generation) && source === stream && epoch === feedEpoch) { failures++; reconnect(generation); }
    }
  })();
  syncing = work;
  void work.then(() => { if (syncing === work) syncing = undefined; });
  return work;
}

function reconnect(generation: number) {
  if (!isAccessCurrent(generation)) return;
  clearTimeout(timer);
  timer = setTimeout(async () => {
    await syncing;
    if (isAccessCurrent(generation)) void syncFeed();
  }, retryDelay());
}
function wirePulse(es: EventSource, current: () => boolean) {
  es.addEventListener('pulse', () => {
    if (current()) for (const sub of subs) sub.pulse?.();
  });
}
function connect(generation: number) {
  clearTimeout(timer); timer = undefined;
  source?.close();
  const es = new EventSource('/api/stream' + (cursor === null ? '' : '?cursor=' + cursor)); source = es;
  const current = () => source === es && isAccessCurrent(generation);
  es.addEventListener('ready', e => {
    if (!current()) return;
    failures = 0; feedState.value = 'live';
    const sc = JSON.parse((e as MessageEvent).data) as StreamCursor;
    if (sc.uiHash) uiHashHandler?.(sc.uiHash);
  });
  wirePulse(es, current);
  es.addEventListener('resync', () => { if (current()) resync(); });
  es.onmessage = e => { if (current()) { const c = JSON.parse(e.data) as Change; deliver(c, generation); cursor = c.seq; } };
  es.onerror = () => { if (!current()) return; es.close(); source = null; failures++; feedState.value = 'connecting'; reconnect(generation); };
}
// The stream's cursor boot answered for a generation (main.tsx validator): the baseline takes it instead of waiting for the
// stream's ready, so the gate opens after boot alone; the stream then connects from it.
let bootCursor: { generation: number; cursor: number } | null = null;
export function offerBootCursor(generation: number, cursor: number) { bootCursor = { generation, cursor }; }
/** Registers transport only; access.ts alone runs validation and opens the generation. */
export function startFeed(_from: number | null = null) {
  if (started) return; started = true;
  unregisterBaseline = registerAccessBaseline(async ({ generation, signal }) => {
    const offered = bootCursor; bootCursor = null;
    if (offered && offered.generation === generation && typeof EventSource !== 'undefined') {
      const c = offered.cursor;
      return { cursor: c, dispose: reset, activate: () => { cursor = c; void syncFeed(); } };
    }
    if (typeof EventSource === 'undefined') {
      const r = await accessControlOp('changes_since', {}, { signal });
      return { cursor: r.cursor, dispose: reset, activate: () => { cursor = r.cursor; } };
    }
    return new Promise<AccessBaseline>((resolve, reject) => {
      const es = new EventSource('/api/stream'); source = es;
      let active = false, settled = false;
      const current = () => !signal.aborted && generation === accessGeneration() && source === es;
      const dispose = () => { es.close(); signal.removeEventListener('abort', abort); if (source === es) source = null; };
      const fail = (error: Error) => { dispose(); if (!settled) { settled = true; reject(error); retry(); } else if (current()) resync(); };
      const abort = () => fail(Error('Baseline cancelled'));
      signal.addEventListener('abort', abort, { once: true });
      es.addEventListener('ready', e => {
        if (!current() || settled) return;
        const sc = JSON.parse((e as MessageEvent).data) as StreamCursor;
        const c = sc.cursor;
        if (sc.uiHash) uiHashHandler?.(sc.uiHash);
        settled = true;
        resolve({ cursor: c, dispose, activate: () => {
          if (!current()) throw Error('Baseline superseded');
          active = true; cursor = c; failures = 0; feedState.value = 'live'; for (const s of subs) s.resync();
        } });
      });
      wirePulse(es, () => current() && active);
      es.addEventListener('resync', () => { if (!current()) return; if (active) resync(); else { dispose(); if (!settled) { settled = true; reject(Error('Baseline resync')); retry(); } else resync(); } });
      es.onmessage = e => {
        if (!current()) return;
        if (!active) { dispose(); if (!settled) { settled = true; reject(Error('Change before baseline')); retry(); } else resync(); return; }
        const c = JSON.parse(e.data) as Change; deliver(c, generation); cursor = c.seq;
      };
      es.onerror = () => {
        if (!current()) return;
        failures++;
        if (!active) { dispose(); if (!settled) { settled = true; reject(Error('Baseline unavailable')); retry(); } else resync(); }
        else { es.close(); source = null; feedState.value = 'connecting'; reconnect(generation); }
      };
    });
  });
}

/** Dispose transport, timers and controller registration without delivering old queued events. */
export function stopFeed() { started = false; unregisterBaseline?.(); unregisterBaseline = undefined; reset(); }
