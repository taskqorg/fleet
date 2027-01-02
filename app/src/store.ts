// Entity store (operator-app D4; docs/designs/fleet-view-urls-and-list-path.md §2): shared in-memory lists and docs,
// kept current from the change feed. Lists reconcile affected rows and their summaries in place.
import { AccessChanged, accessGeneration, ensureAccessGeneration, isAccessCurrent, assertAccessGeneration } from './access.ts';
import { createEffect, createMemo, createSignal, runWithOwner, untrack } from 'solid-js';
import { cell, readValue, type Cell, type MaybeAccessor } from './signal.ts';
import { op, opReceipts, online, signedOut, OpError, readAccessLost, type Ops, type OpName } from './api.ts';
import type { ViewName } from '../../contracts/generated/ops.ts';
import { subscribe, feedState, currentCursor, readSince, syncFeed, type Change } from './feed.ts';
import { compareKeys, type Row, type SortKey } from './lists.ts';
import type { ListGroup, MembershipAnswer, TaskRow, SessionRow, QuestionRow } from '../../contracts/generated/ops.ts';
import { onClear } from './offline.ts';
import { persist, restore } from './persist.ts';
import { share } from './share.ts';
import { listKey, toPageParams, type View } from '../../packages/view-url/view-url.ts';
import { withFocus, prefsRead } from './prefs.ts';

export type Freshness = 'current' | 'updating' | 'offline' | 'signed-out';
const errMsg = (e: unknown) => e instanceof Error ? e.message : typeof e === 'object' && e !== null && 'message' in e && typeof (e as { message: unknown }).message === 'string' ? (e as { message: string }).message : String(e);
export const freshness = (restored: boolean): Freshness => signedOut.value ? 'signed-out' : !online.value ? 'offline' : restored ? 'updating' : 'current';

export type Kind = 'tasks' | 'sessions';
type Params = ReturnType<typeof toPageParams> & { includeSpend?: boolean };
type Group = ListGroup;
/** restored: the state came from the read mirror (persist.ts) and no read of this page has replaced it yet. */
/** Conversations: the first page's Started by counts (origin left out) and its hidden steps (sessions_list origins, hiddenCount). */
export type ListFacets = { origins: Record<string, number>; hidden: number };
export type ListState = { rows: Row[]; counts: Record<string, number>; total: number; groups: Group[]; nextAfter: unknown; at: number; error: string | null; restored?: boolean; facets?: ListFacets; withSpend?: boolean };
type Entry = {
  kind: Kind; view: View; params: Params; state: Cell<ListState | null>; busy: Cell<boolean>;
  started: number; mounted: number; loading: boolean; dirty: boolean; paging: boolean; cursorReset: boolean;
  pageError: boolean; restoring?: Promise<void>; cursor?: number; fetchedAt: number; affected: Set<string>; lastMembershipAt: number;
  spendLeaves?: Set<string>; reconciling?: Promise<void>; throttleTimer?: ReturnType<typeof setTimeout>;
};
type Doc = { data: unknown; error: string | null; status?: number | null; restored?: boolean; stale?: boolean; reply?: number; settled?: number };
type DocEntry = { signal: Cell<Doc | null>; fetchedAt: number; startedAt: number; cursor?: number; restoring?: Promise<void>; dirty: boolean; dirtySeq: number; staleSeq: number; name?: OpName; request?: unknown; liveObservation?: boolean };

// The legacy age window remains for reads outside the operator work surfaces.
const LEGACY_FRESH_MS = 30_000;
function positionRead(name?: OpName, request?: unknown) {
  return name === 'questions_list' ? (request as Ops['questions_list']['request'] | undefined)?.includeEligibility === false
    : name === 'home_view' || name === 'projects_view' || name === 'project_view' || name === 'daily_summary_view' || name === 'nav_counts';
}
export const QUESTIONS_COLD_DEADLINE_MS = 9500;
let questionsDeadline = typeof location !== 'undefined' && /^\/questions(?:\/|$)/.test(location.pathname)
  ? QUESTIONS_COLD_DEADLINE_MS : null;
let firstQuestionsRead = true;
export function enterQuestions(active: boolean) {
  questionsDeadline = active ? questionsDeadline ?? performance.now() + QUESTIONS_COLD_DEADLINE_MS : null;
  firstQuestionsRead = true;
}
export function initialQuestionsRemaining() {
  return questionsDeadline === null ? null : questionsDeadline - performance.now();
}
export function resetQuestionsReadDeadline() {
  enterQuestions(false);
  enterQuestions(true);
}
function questionsReadSignal() {
  const remaining = firstQuestionsRead ? initialQuestionsRemaining() ?? 9000 : 9000;
  firstQuestionsRead = false;
  return AbortSignal.timeout(Math.max(0, Math.floor(remaining)));
}
const MAX_UNMOUNTED_DOCS = 100;
const MAX_UNMOUNTED_LISTS = 30;
const APPLY_THROTTLE_MS = 1000;
const MAX_MEMBERSHIP_IDS = 1000;
const PREPARED_PREPARING_MS = 5_000;
const PREPARED_POLL_MS = 10_000;

const lists = new Map<string, Entry>();
const docs = new Map<string, DocEntry>();
/** Bumped when stored data is cleared: mounted docs re-read. */
const generation = cell(0);

function touchList(key: string, e: Entry) { lists.delete(key); lists.set(key, e); }
function evictLists() {
  let unmounted = 0;
  for (const e of lists.values()) if (!e.mounted) unmounted++;
  if (unmounted <= MAX_UNMOUNTED_LISTS) return;
  for (const [k, e] of lists) {
    if (unmounted <= MAX_UNMOUNTED_LISTS) break;
    if (!e.mounted) { clearTimeout(e.throttleTimer); e.throttleTimer = undefined; lists.delete(k); unmounted--; }
  }
}

function touchDoc(name: string, e: DocEntry) { docs.delete(name); docs.set(name, e); }
function evictDocs() {
  const idle = (key: string) => {
    const f = flights.get(key);
    return !f?.readers.size && !f?.serialActive;
  };
  let unmounted = 0;
  for (const k of docs.keys()) if (idle(k)) unmounted++;
  if (unmounted <= MAX_UNMOUNTED_DOCS) return;
  for (const k of docs.keys()) {
    if (unmounted <= MAX_UNMOUNTED_DOCS) break;
    if (idle(k)) { docs.delete(k); unmounted--; }
  }
}

/**
 * Forget everything held in memory (sign-out, grants change). Entries and doc signals stay because mounted hooks hold
 * them; their values reset and mounted lists and docs load again.
 */
export function clearMemory() {
  for (const [key, e] of lists) {
    clearTimeout(e.throttleTimer); e.throttleTimer = undefined;
    e.started++; e.loading = false; e.paging = false; e.reconciling = undefined;
    e.affected.clear(); e.spendLeaves?.clear(); e.dirty = false; e.cursor = undefined; e.fetchedAt = 0; e.lastMembershipAt = 0;
    e.state.value = null; e.busy.value = false;
    if (!e.mounted) lists.delete(key);
    else if (isAccessCurrent(accessGeneration())) void loadList(e.kind, key, e.view);
  }
  discardDocReads();
  throttleLast.clear();
  for (const [key, d] of docs) {
    d.signal.value = null; d.fetchedAt = 0; d.startedAt = 0; d.cursor = undefined; d.dirty = false; d.dirtySeq++;
    if (!flights.get(key)?.readers.size) docs.delete(key);
  }
  generation.value++;
  // What stays mounted shows the mirror's copy again until its read answers, as at load: the access check every load
  // starts with clears memory, and a screen mounted before it (Lab's role check) waited for the network otherwise. The
  // mirror is the validated owner's only (persist.ts): another person or changed grants purge it before it is read.
  for (const [key, e] of lists) restoreList(key, e);
  for (const [key, d] of docs) restoreDoc(key, d);
}
onClear.add(clearMemory);

function entry(kind: Kind, key: string, view: View): Entry {
  let e = lists.get(key);
  if (!e) {
    const made: Entry = e = { kind, view, params: { ...toPageParams(view), ...(kind === 'tasks' ? { includeSpend: true } : {}) }, state: cell<ListState | null>(null), busy: cell(false), started: 0, mounted: 0, loading: false, dirty: false, paging: false, cursorReset: false, pageError: false, fetchedAt: 0, affected: new Set(), lastMembershipAt: 0 };
    lists.set(key, made);
    evictLists();
    restoreList(key, made);
  }
  return e;
}
/** The mirror's copy of a list shows until the first read of this page answers; a read that answered first wins. */
function restoreList(key: string, made: Entry) {
  const cleared = generation.peek();
  const started = made.started;
  const restoring = restore('list:' + key).then(async v => {
    const current = () => cleared === generation.peek() && lists.get(key) === made && started === made.started;
    if (!v || !current() || made.state.peek()) return;
    const snapshot = v.data as ListState;
    made.state.value = { ...snapshot, error: null, restored: true };
    if (v.cursor === undefined || (made.kind === 'tasks' && !snapshot.withSpend) || !isAccessCurrent(accessGeneration())) return;
    try {
      const r = await readSince(v.cursor);
      if (!current() || made.dirty || made.affected.size || made.spendLeaves?.size || r.resync || r.changes.some(c => affectedRow(c, made.kind) !== undefined ||
        (made.kind === 'tasks' && snapshot.rows.some(row => taskSpendAffected(c, row))))) return;
      made.fetchedAt = v.at;
      made.cursor = r.cursor;
      made.state.value = { ...snapshot, error: null };
      if (r.cursor !== v.cursor) persist('list:' + key, snapshot, r.cursor);
    } catch { /* The mounted list reads its page if catch-up fails. */ }
  }).finally(() => { if (made.restoring === restoring) made.restoring = undefined; });
  made.restoring = restoring;
}
const rowsOf = (r: Ops['task_page']['reply'] | Ops['sessions_list']['reply']): Row[] => 'tasks' in r ? r.tasks : r.sessions;
const opName = (k: Kind) => k === 'tasks' ? 'task_page' : 'sessions_list';

type ListRead = { signal?: AbortSignal; quiet?: boolean; cursorReset?: boolean; preserveExtent?: boolean; live?: boolean };
const PAGE_SIZE = 100;

/** Replace the authorized snapshot. Quiet recovery keeps the loaded extent in one state update. */
/** The first page's facets, when its list answers them (sessions_list). */
function facetsOf(page: unknown): ListFacets | undefined {
  const p = page as { origins?: Record<string, number>; hiddenCount?: number };
  return p.origins ? { origins: p.origins, hidden: p.hiddenCount ?? 0 } : undefined;
}

export async function loadList(kind: Kind, key: string, view: View, opts: ListRead = {}) {
  const e = entry(kind, key, view), read = ++e.started, generation = accessGeneration();
  const extent = opts.quiet || opts.preserveExtent ? e.state.peek()?.rows.length ?? 0 : 0;
  const interrupted = e.dirty || e.affected.size > 0 || !!e.reconciling;
  clearTimeout(e.throttleTimer); e.throttleTimer = undefined;
  e.affected.clear(); e.spendLeaves?.clear(); e.dirty = false; e.cursorReset = !!opts.cursorReset;
  e.loading = true; e.busy.value = !opts.quiet;
  const current = () => read === e.started && isAccessCurrent(generation) && lists.get(key) === e;
  try {
    await ensureAccessGeneration(); assertAccessGeneration(generation);
    const fetchPage = (after?: unknown[]) => op(opName(kind), { ...e.params, limit: PAGE_SIZE, after }, { signal: opts.signal });
    const cursor = currentCursor();
    const first = await fetchPage();
    const rows = rowsOf(first).slice();
    let nextAfter = first.nextAfter;
    if (rows.length < extent && nextAfter) {
      const seen = new Set(rows.map(r => r.id));
      while (rows.length < extent && nextAfter && current()) {
        const page = await fetchPage(nextAfter as unknown[]);
        for (const r of rowsOf(page)) if (!seen.has(r.id)) { seen.add(r.id); rows.push(r); }
        if (page.nextAfter && canonical(page.nextAfter) === canonical(nextAfter)) throw Error('Paging cursor did not advance');
        nextAfter = page.nextAfter;
      }
    }
    if (opts.live && interactionLock) await interactionLock;
    if (!current()) return;
    const now = Date.now();
    // A reread keeps the row objects that did not change (share.ts), so rows on screen are not rebuilt.
    const was = e.state.peek();
    e.state.value = { rows: share(was?.rows ?? rows, rows), counts: share(was?.counts ?? first.counts, first.counts), total: first.total, groups: share(was?.groups ?? first.groups ?? [], first.groups ?? []), nextAfter, at: now, error: null, facets: facetsOf(first), withSpend: kind === 'tasks' || undefined };
    e.cursor = cursor ?? undefined;
    persist('list:' + key, e.state.peek(), e.cursor);
    e.fetchedAt = now;
    e.pageError = false;
    touchList(key, e);
  } catch (err) {
    if (opts.live && interactionLock) await interactionLock;
    if (!current()) return;
    if (err instanceof AccessChanged || err instanceof OpError && err.message === 'aborted') {
      if (interrupted) e.dirty = true;
      return;
    }
    const s = e.state.peek(), msg = errMsg(err); e.pageError = false; e.fetchedAt = 0;
    e.state.value = s ? { ...s, error: msg } : { rows: [], counts: {}, total: 0, groups: [], nextAfter: null, at: 0, error: msg };
  } finally {
    if (read === e.started) {
      e.loading = false; e.busy.value = false;
      if (isAccessCurrent(generation)) await settleChanges(key, e);
    }
  }
}

/**
 * The next page of the list stored under key, with that list's own params. A refused cursor (400)
 * reloads the first page once per list load, keeping rows on screen.
 */
export async function nextPage(key: string) {
  const e = lists.get(key);
  if (!e || e.paging || e.loading) return;
  const generation = accessGeneration();
  if (!isAccessCurrent(generation)) return;
  e.paging = true;
  if (e.reconciling) await e.reconciling;
  if (!isAccessCurrent(generation) || lists.get(key) !== e) return;
  const st = e.state.peek();
  if (!st?.nextAfter || e.loading) { e.paging = false; await settleChanges(key, e); return; }
  const read = e.started;
  const current = () => isAccessCurrent(generation) && read === e.started && e.state.peek()?.nextAfter === st.nextAfter;
  try {
    const r = await op(opName(e.kind), { ...e.params, limit: PAGE_SIZE, after: st.nextAfter as unknown[] });
    assertAccessGeneration(generation);
    const now = e.state.peek();
    if (!current() || !now) return;
    const have = new Set(now.rows.map(x => x.id)), add = rowsOf(r).filter(x => !have.has(x.id));
    e.state.value = { ...now, rows: [...now.rows, ...add], nextAfter: r.nextAfter, error: e.pageError ? null : now.error };
    persist('list:' + key, e.state.peek(), e.cursor);
    e.pageError = false;
  } catch (err) {
    const now = e.state.peek();
    if (!current() || !now) return;
    if (err instanceof OpError && err.status === 400 && !e.cursorReset) {
      await loadList(e.kind, key, e.view, { quiet: true, cursorReset: true });
      const fresh = e.state.peek();
      if (isAccessCurrent(generation) && fresh && !fresh.error && fresh.nextAfter && fresh.nextAfter !== st.nextAfter) {
        e.paging = false; await nextPage(key);
      }
      return;
    }
    e.state.value = { ...now, error: errMsg(err) }; e.pageError = true;
  } finally {
    if (isAccessCurrent(generation)) { e.paging = false; await settleChanges(key, e); }
  }
}

// Task rows also read delivery checks and addressed questions. Session projections read
// execution, question, message and non-delta events. The feed's event kind covers messages too.
function affectedRow(c: Change, kind: Kind): string | null | undefined {
  // A delivery pass names a project, not the tasks whose pull request moved (task rows carry its stage): reread the list.
  if (kind === 'tasks') {
    if (c.kind === 'question' || c.kind === 'execution') return c.taskId || undefined;
    return c.kind === 'task' ? c.taskId || c.id || null : c.kind === 'delivery' ? null : undefined;
  }
  if (c.kind === 'session') return c.sessionId || c.id || null;
  if (c.kind === 'execution' || c.kind === 'question' || c.kind === 'event') return c.sessionId || undefined;
  return undefined;
}

// The feed distinguishes unchanged pricing inputs, a known leaf, and an
// independent task root. Other structural changes can change a visible path.
function watchesSpendLeaf(row: Row, id: string): boolean {
  return (row as TaskRow).spendExecutionIds?.includes(id) ?? false;
}

function taskSpendAffected(c: Change, row: Row): boolean {
  if (c.kind === 'task-spend') return watchesSpendLeaf(row, c.id);
  if (!c.touches?.includes('list_spend')) return false;
  if (c.spendTaskRoot) return row.id === c.spendTaskRoot;
  if (c.spendLeaf) return watchesSpendLeaf(row, c.id);
  return true;
}

function sortKey(value: unknown): value is SortKey {
  return Array.isArray(value) && value.length === 3 && typeof value[0] === 'string'
    && typeof value[1] === 'number' && Number.isFinite(value[1]) && typeof value[2] === 'string';
}

function reconcileRows(s: ListState, ids: Set<string>, answer: MembershipAnswer, kind: Kind): ListState | null {
  if (answer.name !== kind || !Array.isArray(answer.rows) || !answer.counts
    || (answer.groups != null && !Array.isArray(answer.groups))) return null;
  const boundary = s.nextAfter;
  if (boundary != null && !sortKey(boundary)) return null;
  const changed = new Map<string, Row>();
  for (const row of answer.rows) {
    if (!ids.has(row.id) || changed.has(row.id) || !sortKey(row.sortKey) || row.sortKey[2] !== row.id) return null;
    changed.set(row.id, row);
  }
  const rows: Row[] = [];
  const insert = (row: Row) => {
    if (boundary == null || compareKeys(row.sortKey, boundary) <= 0) rows.push(row);
  };
  let reorder = false;
  for (const previous of s.rows) {
    if (!ids.has(previous.id)) { rows.push(previous); continue; }
    const row = changed.get(previous.id);
    changed.delete(previous.id);
    if (row && compareKeys(previous.sortKey, row.sortKey) === 0) {
      rows.push(share(previous, row));
    } else if (row) {
      insert(row); reorder = true;
    }
  }
  for (const row of changed.values()) insert(row);
  if (rows.length === 0 && boundary != null) return null; // there is no visible edge left from which to page
  if (reorder || changed.size > 0) rows.sort((a, b) => compareKeys(a.sortKey, b.sortKey));
  const counts = answer.counts, groups = answer.groups ?? [];
  const total = Object.values(counts).reduce((n, value) => n + value, 0);
  if (!Number.isSafeInteger(total) || total < 0) return null;
  if (rows.length === s.rows.length && rows.every((r, i) => r === s.rows[i])
    && canonical(counts) === canonical(s.counts) && canonical(groups) === canonical(s.groups)) return s;
  return { ...s, rows, counts, total, groups, at: Date.now() };
}

async function reconcileList(key: string, e: Entry, s: ListState, ids: Set<string>) {
  const generation = accessGeneration(), read = e.started;
  const current = () => isAccessCurrent(generation) && read === e.started && lists.get(key) === e && !!e.mounted;
  try {
    // Cursors are opaque, in delivery order rather than numeric order. Only one membership read
    // may land per list at a time. Changes delivered during this read go into the next batch.
    const { lists: [answer] } = await op('list_membership', { ids: [...ids], lists: [{ name: e.kind, ...e.params }] });
    if (interactionLock) await interactionLock;
    if (!current()) return;
    const next = answer && reconcileRows(s, ids, answer, e.kind);
    if (next) {
      if (next !== s) { e.state.value = next; persist('list:' + key, next, e.cursor); }
      e.fetchedAt = Date.now();
      return;
    }
  } catch {
    if (!current()) return;
  }
  // A failed or unproven membership answer cannot update the loaded window.
  if (current()) await loadList(e.kind, key, e.view, { quiet: true, live: true });
}

async function settleChanges(key: string, e: Entry) {
  if (!e.mounted || e.loading || e.restoring || e.paging || e.reconciling || !isAccessCurrent(accessGeneration())) return;
  if (hiddenTab() || interactionLock) return;
  const s = e.state.peek();
  const leaves = e.spendLeaves;
  if (leaves?.size) {
    for (const row of s?.rows ?? []) {
      if ((row as TaskRow).spendExecutionIds?.some(id => leaves.has(id))) e.affected.add(row.id);
    }
    leaves.clear();
    if (e.affected.size > MAX_MEMBERSHIP_IDS) { e.affected.clear(); e.dirty = true; }
  }
  if (!e.dirty && !e.affected.size) return;
  if (e.dirty || !s || !s.at || (s.error && !e.pageError)) {
    await loadList(e.kind, key, e.view, { quiet: true, live: true });
    return;
  }
  const wait = e.lastMembershipAt + APPLY_THROTTLE_MS - Date.now();
  if (wait > 0) {
    e.throttleTimer ??= setTimeout(() => {
      e.throttleTimer = undefined;
      void settleChanges(key, e);
    }, wait);
    return;
  }
  clearTimeout(e.throttleTimer); e.throttleTimer = undefined;
  const ids = e.affected; e.affected = new Set();
  e.lastMembershipAt = Date.now();
  const read = e.reconciling = reconcileList(key, e, s, ids);
  try { await read; }
  finally {
    if (e.reconciling === read) { e.reconciling = undefined; await settleChanges(key, e); }
  }
}

/** Queue one authoritative read per active list, deduplicating entity IDs across a burst. */
export async function applyChanges(cs: Change[]) {
  if (!isAccessCurrent(accessGeneration())) return;
  const reads: Promise<void>[] = [];
  for (const [key, e] of lists) {
    for (const c of cs) {
      if (e.dirty) break;
      const id = affectedRow(c, e.kind);
      if (e.kind === 'tasks') {
        if (c.kind === 'task-spend' || c.spendLeaf) {
          // Match after any page or membership read lands, including newly loaded rows.
          (e.spendLeaves ??= new Set()).add(c.id);
        } else {
          for (const row of e.state.peek()?.rows ?? []) {
            if (taskSpendAffected(c, row)) e.affected.add(row.id);
          }
          if ((e.loading || e.paging || e.reconciling) && !c.spendTaskRoot && c.touches?.includes('list_spend')) {
            e.dirty = true;
          }
        }
      }
      if (id === undefined && !e.affected.size && !e.spendLeaves?.size) continue;
      // The feed identifies the changed entity, but not the old project or whether it used to
      // contribute to a summary. Let the server decide which IDs count in this scope.
      if (!e.mounted || id === null) { e.dirty = true; break; }
      if (id !== undefined) e.affected.add(id);
      if (e.affected.size > MAX_MEMBERSHIP_IDS) { e.affected.clear(); e.dirty = true; }
    }
    // A hidden tab settles its lists when it shows again (startStore).
    if (e.mounted && !hiddenTab()) reads.push(settleChanges(key, e));
  }
  await Promise.all(reads);
}

let started = false;
/** One feed subscription for all lists (started once from main.tsx). */
export function startStore() {
  if (started) return; started = true;
  const reloadMounted = (retryOnly = false) => {
    for (const [key, e] of lists) {
      const s = e.state.peek();
      if (!retryOnly) {
        e.dirty = true;
        void settleChanges(key, e);
      } else if (e.mounted && !e.loading && !e.restoring && (!s || s.error) && !hiddenTab()) {
        void loadList(e.kind, key, e.view, { quiet: !!s?.at });
      }
    }
    if (!retryOnly) for (const [k, d] of docs) if (!flights.get(k)?.readers.size) { d.dirty = true; d.dirtySeq++; }
  };
  subscribe({ resync: () => reloadMounted(), changes: applyChanges });
  installInteractionHooks();
  opReceipts.add(applyReceipt);
  runWithOwner(null, () => createEffect(() => feedState.value, state => {
    if (state !== 'live') {
      for (const d of docs.values()) if (d.liveObservation) invalidateDoc(d);
      return;
    }
    reloadMounted(true);
    for (const x of mounted) {
      const d = x.key ? docs.get(x.key) : undefined;
      if (d?.signal.peek()?.error && positionRead(x.name, x.request())) readOrDefer(x);
    }
  }));
}

/** The row type of each list kind. */
export type RowOf<K extends Kind> = K extends 'tasks' ? TaskRow : SessionRow;
export function useList<K extends Kind>(kind: K, urlViewInput: MaybeAccessor<View>) {
  const view = createMemo(() => withFocus(readValue(urlViewInput)));
  const key = createMemo(() => listKey(view()));
  // A clear (generation) may drop an entry whose view was between mounts: both memos then take the new one.
  const currentEntry = createMemo(() => (generation.value, entry(kind, key(), view())));
  const [last, setLast] = createSignal<string | null>(untrack(() => (currentEntry().state.peek() ? key() : null)), { ownedWrite: true });
  let previousKey: string | undefined;
  const shown = createMemo(() => (currentEntry().state.value ? key() : last()));
  createEffect(() => shown(), s => { if (s !== untrack(last)) setLast(s); });
  createEffect(
    () => [key(), prefsRead.value] as const,
    ([k, ready]) => {
      if (!ready) return;
      const v = untrack(view);
      const e = entry(kind, k, v);
      e.mounted++;
      touchList(k, e);
      const c = new AbortController();
      const mount = () => {
        if (c.signal.aborted) return;
        const cur = e.state.peek();
        const fresh = !!cur && !cur.error && !e.dirty && !e.affected.size && !e.spendLeaves?.size && e.fetchedAt > 0;
        const warm = !!cur?.at;
        const quiet = warm && (previousKey === undefined || previousKey === k);
        previousKey = k;
        if (!fresh) void loadList(kind, k, v, { signal: c.signal, quiet, preserveExtent: warm });
      };
      if (e.restoring) void e.restoring.then(mount);
      else mount();
      return () => {
        e.mounted--;
        c.abort();
        if (!e.mounted) {
          clearTimeout(e.throttleTimer); e.throttleTimer = undefined;
          if (e.affected.size || e.spendLeaves?.size || e.reconciling) {
            e.affected.clear(); e.spendLeaves?.clear(); e.dirty = true;
          }
          evictLists();
        }
      };
    },
  );
  const shownEntry = createMemo(() => {
    const s = shown(); void generation.value;
    return s ? lists.get(s) : undefined;
  });
  const cur = createMemo(() => shownEntry()?.state.value ?? null);
  return {
    get rows() { return (cur()?.rows ?? []) as RowOf<K>[]; },
    get counts() { return cur()?.counts ?? {}; },
    get total() { return cur()?.total ?? 0; },
    get groups() { return cur()?.groups ?? []; },
    get facets() { return cur()?.facets; },
    get at() { return cur()?.at ?? 0; },
    get error() { return cur()?.error ?? null; },
    get pending() { return !prefsRead.value || shown() !== key() || currentEntry().busy.value; },
    get shownKey() { return shown(); },
    get shownView() { return shownEntry()?.view ?? view(); },
    more: () => prefsRead.peek() && untrack(shown) ? nextPage(untrack(shown)!) : Promise.resolve(),
    reload: () => prefsRead.peek() ? loadList(kind, untrack(key), untrack(view), { preserveExtent: true }) : Promise.resolve(),
    get state() { return freshness(!!cur()?.restored); },
  };
}

/**
 * Readers of one doc name share its reads. Every request in one task becomes one request; reads are never held back by
 * a running one unless the view opts into serialized refreshes. An answer is shown only when it started after the one on screen.
 */
type DocReader = { fetch: (signal?: AbortSignal) => Promise<unknown>; cancelUnused?: boolean; revalidate?: boolean; afterCurrent?: boolean };
type DocFlight = { readers: Set<DocReader>; started: number; atRevision?: number; shown: number; failed: number; active: number; scheduled: boolean; live?: boolean; liveQueued?: boolean; spendLeaves?: Map<string, Change>; serialActive?: boolean; cleared: number; cancellation?: AbortController };
const flights = new Map<string, DocFlight>();
function releaseDocFlight(name: string, f: DocFlight) {
  if (f.readers.size || f.serialActive || flights.get(name) !== f) return;
  flights.delete(name);
  f.cancellation?.abort();
  if (liveRestrictedRead(name)) { const entry = docs.get(name); if (entry) entry.signal.value = null; docs.delete(name); }
  evictDocs();
}
let revalidationRevision = 0;
const liveIndicesRead = (key: string) => key.startsWith('analytics_live_indices:');
const liveRestrictedRead = (key: string) => liveIndicesRead(key) || /^(gitlab_ci_pipeline|gitlab_ci_jobs|ci_job_host_pressure|live_delivery_history|delivery_history):/.test(key);
function docEntry(name: string): DocEntry {
  let e = docs.get(name);
  if (!e) {
    const made: DocEntry = e = { signal: cell<Doc | null>(null), fetchedAt: 0, startedAt: 0, dirty: false, dirtySeq: 0, staleSeq: 0 };
    docs.set(name, made); evictDocs();
    if (!liveRestrictedRead(name)) restoreDoc(name, made);
  }
  return e;
}
/** The mirror's copy of a read shows until the first read of this page answers; a read that answered first wins. */
function restoreDoc(name: string, made: DocEntry) {
  const cleared = generation.peek();
  const dirty = made.dirtySeq;
  made.restoring = restore(name).then(async v => {
    const current = () => cleared === generation.peek() && docs.get(name) === made;
    if (!v || !current() || made.signal.peek()) return;
    made.cursor = v.cursor;
    made.signal.value = { data: v.data, error: null, restored: true };
    if (v.cursor === undefined || !positionRead(made.name, made.request) || !isAccessCurrent(accessGeneration())) return;
    try {
      const r = await readSince(v.cursor);
      if (!current() || dirty !== made.dirtySeq || !made.signal.peek()?.restored || r.resync || !made.name) return;
      if (r.changes.some(c => touchedBy(c, made.name!, made.request))) return;
      made.fetchedAt = v.at;
      made.cursor = r.cursor;
      made.signal.value = { data: v.data, error: null };
      if (r.cursor !== v.cursor) persist(name, v.data, r.cursor);
    } catch { /* The mounted read can still get a fresh snapshot. */ }
  });
}
const decisionRead = (name?: OpName) => name === 'task_get' || name === 'session_view' || name === 'questions_list'
  || name === 'hosts_resource_queue';
const configurationObservation = (name?: OpName) => name === 'project_context' || name === 'trigger_list' || name === 'bot_runs';
export const readResyncEpoch = cell(0);
function invalidateDoc(entry: DocEntry, showStale = true) {
  entry.dirty = true;
  entry.dirtySeq++;
  if (showStale) entry.staleSeq++;
  const cached = entry.signal.peek();
  if (showStale && cached && !cached.stale) entry.signal.value = { ...cached, stale: true };
}
type RefreshOptions = { allowQueuedChanges?: boolean };
async function startDoc(name: string, f: DocFlight, live: boolean, refresh?: RefreshOptions) {
  const reader = [...f.readers].pop(); if (!reader) return;
  const read = ++f.started, generation = accessGeneration(), entry = docEntry(name), s = entry.signal, dirtyAtStart = entry.dirtySeq;
  const staleAtStart = entry.staleSeq;
  const cleared = f.cleared;
  const newest = () => flights.get(name) === f && (!reader.afterCurrent || f.readers.size > 0) && read > f.shown && isAccessCurrent(generation);
  f.active++;
  if (reader.afterCurrent) f.serialActive = true;
  f.atRevision = dirtyAtStart;
  try {
    await ensureAccessGeneration(); assertAccessGeneration(generation);
    entry.startedAt = Date.now();
    const cursor = currentCursor();
    const d = await reader.fetch(reader.cancelUnused ? (f.cancellation ??= new AbortController()).signal : undefined);
    if (live && interactionLock) await interactionLock;
    if (newest()) {
      f.shown = read;
      // Patch, not replace: parts equal to what is on screen keep their objects (share.ts), so a live reread never
      // remounts the rows, cards and inputs it did not change.
      const revision = reader.revalidate ? ++revalidationRevision : undefined;
      // Serialized views queue a follow-up for ordinary feed changes. Only an invalidation that
      // marks the snapshot stale can invalidate this reply, independently of the old snapshot's flag.
      const stale = reader.afterCurrent ? entry.staleSeq !== staleAtStart : entry.dirtySeq !== dirtyAtStart;
      s.value = { data: share(s.value?.data ?? d, d), error: f.failed > read ? s.value?.error ?? null : null,
        ...(stale ? { stale: true } : {}),
        ...(revision !== undefined ? { reply: revision, settled: revision } : {}) };
      entry.cursor = positionRead(entry.name, entry.request) ? cursor ?? undefined : undefined;
      if (!liveRestrictedRead(name)) persist(name, d, entry.cursor);
      if (f.failed <= read) { entry.fetchedAt = Date.now(); if (entry.dirtySeq === dirtyAtStart) entry.dirty = false; }
      touchDoc(name, entry);
    }
    if (refresh) {
      assertAccessGeneration(generation);
      const latest = s.peek();
      const dirtyReadback = reader.afterCurrent && entry.dirty && !refresh.allowQueuedChanges;
      if (flights.get(name) !== f || !f.readers.size || f.cleared !== cleared || read < f.failed || dirtyReadback || latest?.stale || latest?.restored || latest?.error || !online.peek()) {
        throw new Error('A fresh readback is unavailable. Review the saved value before retrying.');
      }
      if (read < f.shown) return latest?.data;
    }
    return d;
  } catch (e) {
    if (live && interactionLock) await interactionLock;
    const status = e instanceof OpError ? e.status : null;
    const denied = liveRestrictedRead(name) && readAccessLost(status);
    if (newest() && (denied || read >= f.failed)) {
      f.failed = Math.max(f.failed, read);
      entry.fetchedAt = 0;
      if (denied) f.shown = read; // A request started before the denial cannot restore its snapshot.
      s.value = { ...s.value, data: denied ? null : s.value?.data ?? null, error: errMsg(e), status,
        ...(reader.revalidate ? { settled: ++revalidationRevision } : {}) };
    }
    if (refresh) throw e;
  } finally {
    if (f.cleared === cleared && --f.active === 0) {
      if (f.serialActive) {
        f.serialActive = false;
        releaseDocFlight(name, f);
      }
      const spendChanged = [...(f.spendLeaves?.values() ?? [])].some(c => touchedBy(c, 'list_membership', entry.request, entry));
      f.spendLeaves?.clear();
      if ((f.liveQueued || spendChanged) && flights.get(name) === f) {
        f.liveQueued = false;
        for (const reader of mounted) if (reader.key === name) readOrDefer(reader);
      }
    }
  }
}
/** Ask for a fresh read of a mounted doc; every ask in the same task sends one request. */
export function readDoc(name: string, live = false, afterCurrent = false) {
  const f = flights.get(name);
  if (!f) return;
  if (afterCurrent && f.active > 0) {
    f.liveQueued = true;
    return;
  }
  if (f.scheduled) {
    if (!live) f.live = false;
    return;
  }
  f.scheduled = true;
  f.live = live;
  queueMicrotask(() => { f.scheduled = false; void startDoc(name, f, !!f.live); });
}
/** Mount a reader and fetch unless fresh cached data is already held while live. Returns the release. */
export function holdDoc(name: string, fetch: (signal?: AbortSignal) => Promise<unknown>, opts?: { cancelUnused?: boolean; name?: OpName; request?: unknown; maxAge?: number; revalidate?: boolean; afterCurrent?: boolean; liveObservation?: boolean; onMountRead?: () => void }) {
  let f = flights.get(name); if (!f) flights.set(name, f = { readers: new Set(), started: 0, shown: 0, failed: 0, active: 0, scheduled: false, cleared: 0 });
  const flight = f, reader: DocReader = { fetch, cancelUnused: opts?.cancelUnused, revalidate: opts?.revalidate, afterCurrent: opts?.afterCurrent }; flight.readers.add(reader);
  const entry = docEntry(name);
  if (opts?.name) { entry.name = opts.name; entry.request = opts.request; }
  if (opts?.liveObservation && !entry.liveObservation) {
    entry.liveObservation = true;
    if (entry.signal.peek()?.data || flight.active > 0) invalidateDoc(entry);
  }
  touchDoc(name, entry);
  const positioned = positionRead(entry.name, entry.request) && opts?.maxAge !== 0;
  const mount = () => {
    if (!flight.readers.has(reader) || flights.get(name) !== flight) return;
    const v = entry.signal.peek(), maxAge = opts?.maxAge ?? LEGACY_FRESH_MS;
    const fresh = !!v && v.data !== null && !v.error && !entry.dirty && entry.fetchedAt > 0 &&
      (positioned || (feedState.peek() === 'live' && Date.now() - entry.fetchedAt < maxAge));
    // Another reader's read already on its way (started after any change this entry saw) answers this one too.
    const onItsWay = flight.scheduled || (flight.started > Math.max(flight.shown, flight.failed) && flight.atRevision === entry.dirtySeq);
    if (!fresh && v?.data && !v.stale && configurationObservation(entry.name)) entry.signal.value = { ...v, stale: true };
    if (!fresh && !onItsWay) {
      if (v?.data && (decisionRead(entry.name) || entry.liveObservation)) invalidateDoc(entry);
      const canThrottle = !!opts?.onMountRead && !!v && v.data !== null && !v.error && !v.restored && !entry.dirty &&
        !configurationObservation(entry.name) && !decisionRead(entry.name) && !entry.liveObservation;
      if (opts?.onMountRead && (opts.afterCurrent || canThrottle)) opts.onMountRead();
      else readDoc(name);
    }
  };
  if (positioned && entry.restoring) void entry.restoring.then(mount);
  else mount();
  return () => {
    flight.readers.delete(reader);
    // A Focus switch drops Live's previous flight before the same selection can be mounted again.
    if (liveIndicesRead(name)) releaseDocFlight(name, flight);
    else queueMicrotask(() => releaseDocFlight(name, flight));
  };
}
function discardDocReads() {
  for (const [name, f] of flights) {
    f.shown = f.failed = f.started;
    f.liveQueued = false;
    f.spendLeaves?.clear();
    f.active = 0;
    f.serialActive = false;
    f.cleared++;
    releaseDocFlight(name, f);
  }
}

/** JSON with object keys sorted: equal requests name one read whatever their key order. */
export const canonical = (v: unknown) => JSON.stringify(v, (_k, x) => x && typeof x === 'object' && !Array.isArray(x) ? Object.fromEntries(Object.entries(x).sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0)) : x);
/** The cache key of a read: the operation and its canonical request, shared by every view that asks the same. */
export const opKey = (name: OpName, request: unknown) => name + ':' + canonical(request);

/** A denial from another GitLab CI read supersedes this job list and its in-flight snapshots. */
export function denyGitlabJobList(request: Ops['gitlab_ci_jobs']['request'], status: number) {
  const key = opKey('gitlab_ci_jobs', request), flight = flights.get(key), entry = docs.get(key);
  if (!flight || !entry) return;
  flight.shown = flight.failed = flight.started;
  entry.fetchedAt = 0;
  entry.signal.value = { data: null, error: 'GitLab job observations unavailable', status };
}

const SCOPE: { field: string; of: (c: Change) => string | null | undefined }[] = [
  { field: 'taskId', of: c => c.taskId ?? (c.kind === 'task' ? c.id : null) },
  { field: 'sessionId', of: c => c.sessionId ?? (c.kind === 'session' ? c.id : null) },
  { field: 'hostId', of: c => c.hostId ?? (c.kind === 'host' ? c.id : null) },
  { field: 'artifactId', of: c => c.kind === 'artifact' ? c.id : undefined },
  { field: 'executionId', of: c => c.kind === 'execution' ? c.id : undefined },
  { field: 'experimentId', of: c => c.kind === 'experiment' ? c.id : undefined },
  { field: 'questionId', of: c => c.kind === 'question' ? c.id : undefined },
  { field: 'projectId', of: c => c.kind === 'resource_summary' ? c.id : c.kind === 'definition' && c.id.startsWith('project/') && c.id.length > 8 ? c.id.slice(8) : undefined },
];
const CARD_FIELD: Record<string, string> = { task: 'taskId', conversation: 'sessionId', host: 'hostId', result: 'artifactId', execution: 'executionId', experiment: 'experimentId', question: 'questionId' };
/** Entity cards that count open questions (EntCardTask, EntCardConversation, EntCardProjectCounts). */
const QUESTION_CARDS = new Set(['task', 'conversation', 'project']);
const CARD_OWN: Record<string, (c: Change, id: string) => boolean> = {
  project: (c, id) => c.kind === 'definition' && c.id === 'project/' + id,
  agent: (c, id) => c.kind === 'definition' && c.id === 'agent/' + id,
  pipeline: (c, id) => c.kind === 'definition' && c.id === 'pipeline/' + id,
  pull_request: c => c.kind === 'delivery',
  release: c => c.kind === 'delivery' || c.kind === 'host',
};
let identityKey: () => string | undefined = () => undefined;
/** main.tsx: whose personal settings a setting-change must name to touch this tab's reads. */
export function setIdentity(read: () => string | undefined) { identityKey = read; }

function taskSpendMembership(request: unknown): boolean {
  const lists = (request as Ops['list_membership']['request'] | null)?.lists;
  return lists?.length === 1 && lists[0].name === 'tasks' && lists[0].includeSpend === true;
}

/**
 * Whether a change can alter the reply of name(request): the server names the operation in the change's touches
 * (contracts: each operation's changes), and the change names no other entity than the request does. A setting-change
 * of another known person touches nothing here, and one of a known non-person target no personal read. This is the only invalidation rule; views write none.
 */
export function touchedBy(c: Change, name: OpName, request: unknown, doc?: DocEntry): boolean {
  if (!c.touches?.includes(name)) return false;
  const r = { ...(request && typeof request === 'object' ? request as Record<string, unknown> : {}) };
  if (name === 'list_membership') {
    const request = r as Ops['list_membership']['request'];
    if (taskSpendMembership(request)) {
      const id = affectedRow(c, 'tasks');
      const reply = doc?.signal.peek()?.data as Ops['list_membership']['reply'] | undefined;
      const rows = (reply?.lists[0]?.rows ?? []) as TaskRow[];
      if (id === null || (id !== undefined && request.ids.includes(id))) return true;
      // The first read may have taken its snapshot before the event. Until we
      // have its lineage, let the existing after-current read settle that race.
      return rows.some(row => taskSpendAffected(c, row)) ||
        (reply == null && (c.kind === 'task-spend' || !!c.touches?.includes('list_spend')));
    }
    if (c.kind === 'task-spend') return false;
  }
  // A delivery observation may name only the project, while task_get is keyed by task.
  if (name === 'task_get' && c.kind === 'delivery' && !c.taskId) return true;
  if (name === 'questions_list' && c.kind !== 'question') {
    const task = c.kind === 'task' ? c.id : c.taskId;
    if (typeof r.questionId === 'string') {
      return (typeof r.taskId === 'string' && task === r.taskId) ||
        (r.pendingReceipt === true && c.kind === 'execution' && typeof r.sessionId === 'string' && c.sessionId === r.sessionId);
    }
    // An open question shows only while its task and problem are live (T-FLT-1223): a task's state move or a problem
    // change can add or remove rows of a list of open questions without a question write.
    if (r.state !== undefined && r.state !== 'open') return false;
    if (c.kind === 'problem') return true;
    return c.kind === 'task' && !!c.taskState && (typeof r.taskId !== 'string' || task === r.taskId);
  }
  // A problem change can end or revive the subject of an open question (T-FLT-1223). A problem change names no task or
  // conversation, so the conversation screen and the cards that count open questions reread on any of them.
  if (c.kind === 'problem' && (name === 'session_view' || name === 'entity_card' && QUESTION_CARDS.has(String(r.kind)))) return true;
  if (name === 'session_view' && (c.kind === 'artifact' || c.kind === 'task')) {
    const task = c.kind === 'task' ? c.id : c.taskId;
    return !!task && Array.isArray(r.questionTasks) && r.questionTasks.includes(task);
  }
  if (name === 'session_view' && c.kind === 'question' && Array.isArray(r.questionSessions)) {
    return (!!c.sessionId && r.questionSessions.includes(c.sessionId)) ||
      (Array.isArray(r.questionIds) && r.questionIds.includes(c.id));
  }
  if (name === 'entity_card' && typeof r.kind === 'string') {
    if (typeof r.id !== 'string') return false;
    if (CARD_OWN[r.kind]) return CARD_OWN[r.kind](c, r.id);
    if (CARD_FIELD[r.kind]) r[CARD_FIELD[r.kind]] = r.id;
  }
  if (c.kind === 'board' && typeof r.scopeKind === 'string' && typeof r.scopeId === 'string') {
    return c.id === `${r.scopeKind}:${r.scopeId}`;
  }
  if (name === 'task_get' && c.kind === 'task' && Array.isArray(r.dependencyTasks) && r.dependencyTasks.includes(c.id)) return true;
  // The project marker carries no task even when a linked request changes the task's publishing status.
  const publishingProjectMarker = name === 'publishing_status' && c.kind === 'delivery' && c.taskId === null &&
    typeof r.projectId === 'string' && r.projectId !== '' && c.id === `delivery-state:${r.projectId}`;
  for (const { field, of } of SCOPE) {
    if (field === 'taskId' && publishingProjectMarker) continue;
    const want = r[field], got = of(c);
    if (typeof want === 'string' && got !== undefined && got !== want) return false;
  }
  if (Array.isArray(r.ids) && ![c.taskId, c.sessionId, c.id].some(x => !!x && (r.ids as unknown[]).includes(x))) return false;
  const me = identityKey(), t = c.settingTarget;
  if (c.kind === 'setting-change' && me && t && t.startsWith('person:') && t !== 'person:' && t !== 'person:' + me) return false;
  if (c.kind === 'setting-change' && name.startsWith('person_') && t && t !== 'person:' && !t.startsWith('person:')) return false;
  return true;
}

// An exact decision read learns its task dependencies from the reply. Keep them available after the view closes.
function decisionRequest(name: OpName, request: unknown, data: unknown): unknown {
  if (name === 'session_view') {
    const reply = data as Ops['session_view']['reply'] | null;
    const sessionId = (request as Ops['session_view']['request']).sessionId;
    return { ...(request as object), questionTasks: reply?.questions?.map(question => question.taskId),
      questionIds: reply?.questions?.map(question => question.id),
      questionSessions: [sessionId, reply?.composer?.sessionId] };
  }
  if (name === 'task_get') { // a predecessor's change (acceptance) refreshes the cards that depend on it
    const reply = data as Ops['task_get']['reply'] | null;
    return { ...(request as object), dependencyTasks: reply?.dependencies?.map(d => d.id) };
  }
  if (name === 'questions_list' && (request as Ops['questions_list']['request'])?.questionId) {
    const reply = data as Ops['questions_list']['reply'] | null;
    const question = reply?.questions?.[0];
    return { ...(request as object), taskId: question?.taskId, sessionId: question?.sessionId,
      pendingReceipt: question?.answerReceipt?.deliveryState === 'pending' };
  }
  return request;
}

type Mounted = { name: OpName; request: () => unknown; read: () => void; key?: string; afterCurrent?: boolean; liveObservation?: boolean };
const mounted = new Set<Mounted>();
let opFeed: (() => void) | null = null;
// A hidden tab reads nothing: a read the change stream asks for while the tab is hidden waits, and the tab reads each
// such read once when it shows again (only what changed meanwhile). The stream itself keeps flowing, so nothing is missed.
const hiddenTab = () => typeof document !== 'undefined' && document.visibilityState === 'hidden';
const deferred = new Set<Mounted>();
let interactionLock: Promise<void> | undefined;
let interactionHooksInstalled = false;

function flushLiveReads() {
  if (hiddenTab() || interactionLock) return;
  const due = [...deferred]; deferred.clear();
  for (const x of due) if (mounted.has(x)) x.read();
  for (const [key, e] of lists) void settleChanges(key, e);
}

function installInteractionHooks() {
  if (interactionHooksInstalled || typeof document === 'undefined') return;
  interactionHooksInstalled = true;
  const scope = 'header, table, [data-ui=list-view], [data-ui=reflow-table], [data-ui=tab-bar], .home';
  const control = (target: EventTarget | null) => {
    const element = target instanceof Element && target.closest('button, a[href], input, textarea, select, summary, [role=tab], .t-row.opens, .reflow-row.opens');
    return element && element.closest(scope) ? element : null;
  };
  let hovered: Element | null = null, focused: Element | null = null, pressed: number | null = null;
  let ceiling: ReturnType<typeof setTimeout> | undefined, releaseTimer: ReturnType<typeof setTimeout> | undefined;
  let release: (() => void) | undefined;
  const unlock = () => {
    clearTimeout(ceiling);
    clearTimeout(releaseTimer);
    interactionLock = undefined;
    release?.();
    release = undefined;
    flushLiveReads();
  };
  const update = (engaged: boolean) => {
    const active = !!(hovered || focused || pressed !== null);
    clearTimeout(releaseTimer);
    if (active && engaged && !interactionLock) {
      const lock = Promise.withResolvers<void>();
      interactionLock = lock.promise;
      release = lock.resolve;
      ceiling = setTimeout(unlock, 8000);
    } else if (!active && interactionLock) {
      // Let pointerup's click and focus handlers run before applying queued updates.
      releaseTimer = setTimeout(unlock, 0);
    }
  };
  document.addEventListener('pointerover', event => {
    if (event.pointerType === 'touch') return;
    const next = control(event.target);
    if (hovered === next) return;
    hovered = next;
    update(!!next);
  }, true);
  document.addEventListener('pointerout', event => {
    if (event.pointerType === 'touch' || control(event.relatedTarget)) return;
    hovered = null;
    update(false);
  }, true);
  document.addEventListener('pointerdown', event => {
    if (!control(event.target) || !event.isPrimary) return;
    pressed = event.pointerId;
    update(true);
  }, true);
  const endPress = (event: PointerEvent) => {
    if (pressed !== event.pointerId) return;
    pressed = null;
    if (event.type === 'pointercancel') hovered = null;
    update(false);
  };
  document.addEventListener('pointerup', endPress, true);
  document.addEventListener('pointercancel', endPress, true);
  document.addEventListener('focusin', event => {
    const next = control(event.target);
    if (focused === next) return;
    focused = next;
    update(!!next);
  }, true);
  document.addEventListener('focusout', event => {
    if (control(event.relatedTarget)) return;
    focused = null;
    update(false);
  }, true);
  const reset = () => { hovered = focused = null; pressed = null; unlock(); };
  document.defaultView?.addEventListener('blur', reset);
  document.addEventListener('visibilitychange', reset);
}

const bypassInteraction = (name: OpName, request: unknown) =>
  name === 'nav_counts' || name === 'questions_list' && positionRead(name, request);

function readOrDefer(x: Mounted, queueWhileHidden = true) {
  if (hiddenTab()) { if (queueWhileHidden) deferred.add(x); }
  else if (interactionLock && !bypassInteraction(x.name, x.request())) deferred.add(x);
  else { deferred.delete(x); x.read(); }
}
/** A receipt can remove a known open question, or replace an exact question by id. Feed refreshes related facts. */
function patchQuestion(id: string, reply?: QuestionRow) {
  for (const [key, d] of docs) {
    const shown = d.signal.peek();
    if (!shown?.data || (d.name !== 'questions_list' && d.name !== 'home_view')) continue;
    const data = shown.data as { questions?: QuestionRow[] };
    const rows = data.questions;
    if (!rows) continue;
    const prior = rows.find(row => row.id === id && row.state === 'open');
    if (!prior) continue;
    const list = d.name === 'home_view' || (d.request as Ops['questions_list']['request'])?.state === 'open';
    if (!list && !reply) {
      invalidateDoc(d);
      readDoc(key);
      continue;
    }
    const questions = list ? rows.filter(row => row.id !== id) : rows.map(row => row.id === id ? reply! : row);
    const f = flights.get(key);
    if (f) f.shown = f.started; // A read started before the receipt cannot restore the open question.
    d.dirtySeq++;
    const patched = { ...data, questions };
    d.signal.value = { ...shown, data: patched };
    // The receipt only updates this question. Replay from the original read position.
    persist(key, patched, d.cursor);
  }
}
const navCountKey = opKey('nav_counts', {});

/** Status writes refresh their affected work reads without waiting for SSE or the interaction lock. */
function applyReceipt(name: OpName, body: unknown, reply: unknown) {
  const ids = body as { taskId?: string; sessionId?: string; questionId?: string };
  let change: Change;
  if (name === 'questions_answer') {
    const row = reply as QuestionRow;
    if (row.id && row.state === 'answered') patchQuestion(row.id, row);
    // A fallback count carries no membership. Its authoritative read starts on the receipt.
    readDoc(navCountKey);
    void syncFeed();
    return;
  }
  if (name === 'connections_key_add' && ids.questionId) {
    patchQuestion(ids.questionId);
    readDoc(navCountKey);
    void syncFeed();
    return;
  }
  if (name === 'questions_withdraw') {
    const ids = (reply as Ops['questions_withdraw']['reply']).withdrawn ?? [];
    for (const id of ids) patchQuestion(id);
    readDoc(navCountKey);
    void syncFeed();
    return;
  }
  if (name === 'task_update' || name === 'task_hold' || name === 'task_cancel' || name === 'task_release' || name === 'task_retry' || name === 'task_dependency_set' || name === 'task_accept' || name === 'task_reopen') {
    if (!ids.taskId) return;
    change = { seq: 0, kind: 'task', id: ids.taskId, taskId: ids.taskId, sessionId: null, hostId: null, op: 'update',
      touches: ['home_view', 'daily_summary_view', 'projects_view', 'project_view', 'task_page', 'task_get', 'nav_counts', 'questions_list', 'session_view'] };
  } else if (name === 'session_archive' || name === 'session_unarchive' || name === 'session_update') {
    if (!ids.sessionId) return;
    change = { seq: 0, kind: 'session', id: ids.sessionId, taskId: null, sessionId: ids.sessionId, hostId: null, op: 'update',
      touches: ['home_view', 'daily_summary_view', 'projects_view', 'project_view', 'session_view', 'session_get', 'nav_counts'] };
  } else if (name === 'execution_stop') {
    const row = reply as Ops['execution_stop']['reply'];
    if (!row.executionId) return;
    const session = row.sessionId ? docs.get(opKey('session_get', { sessionId: row.sessionId }))?.signal.peek()?.data as Ops['session_get']['reply'] | undefined : undefined;
    change = { seq: 0, kind: 'execution', id: row.executionId, taskId: session?.taskId ?? null, sessionId: row.sessionId ?? null,
      hostId: row.hostId ?? null, op: 'update',
      touches: ['home_view', 'daily_summary_view', 'session_view', 'nav_counts', 'task_get', 'projects_view', 'project_view'] };
  } else return;
  // A stop receipt always names the execution, but the task link may not be in the stored session detail.
  const unknownTask = change.kind === 'execution' && !!change.sessionId && !change.taskId;
  for (const [key, d] of docs) {
    if (!d.name) continue;
    const data = d.signal.peek()?.data;
    const boundTask = unknownTask && d.name === 'task_get';
    if (!boundTask && !touchedBy(change, d.name, decisionRequest(d.name, d.request, data))) continue;
    invalidateDoc(d);
    if (d.name === 'project_view') {
      for (const reader of mounted) if (reader.key === key) readOrDefer(reader);
    } else {
      readDoc(key);
    }
  }
  for (const [key, e] of lists) {
    if (!(unknownTask && e.kind === 'tasks') && affectedRow(change, e.kind) === undefined) continue;
    e.dirty = true;
    if (e.mounted) void loadList(e.kind, key, e.view, { quiet: true });
  }
  void syncFeed();
}

function watch(m: Mounted) {
  mounted.add(m);
  installInteractionHooks();
  opFeed ??= subscribe({
    // The span store commits independently of the PostgreSQL change cursor. The shared
    // stream keepalive advances the Atlas window, even when only telemetry has arrived.
    pulse: () => {
      for (const x of mounted) if (x.name === 'atlas_view') readOrDefer(x);
    },
    resync: () => {
      readResyncEpoch.value = readResyncEpoch.peek() + 1;
      for (const x of mounted) {
        const f = x.key ? flights.get(x.key) : undefined;
        const d = x.key ? docs.get(x.key) : undefined;
        if (d && (configurationObservation(x.name) || decisionRead(x.name) || x.liveObservation || positionRead(x.name, x.request()))) {
          // A same-identity rebase can keep a read from before the new cursor in flight.
          invalidateDoc(d);
          readOrDefer(x);
        } else if (x.afterCurrent || !f || f.started <= Math.max(f.shown, f.failed)) {
          if (d && x.afterCurrent) invalidateDoc(d, false);
          readOrDefer(x);
        }
      }
      for (const [k, d] of docs) if (!flights.get(k)?.readers.size) invalidateDoc(d);
    },
    changes: cs => {
      for (const x of mounted) {
        const d = x.key ? docs.get(x.key) : undefined;
        const r = decisionRequest(x.name, x.request(), d?.signal.peek()?.data);
        const f = x.key ? flights.get(x.key) : undefined;
        const relevant = cs.filter(c => {
          // Match against the reply that lands, so a first read can catch up
          // without fetching again for another task's leaf.
          if (c.kind === 'task-spend' && f?.serialActive && x.name === 'list_membership' && taskSpendMembership(r)) {
            (f.spendLeaves ??= new Map()).set(c.id, c);
            return false;
          }
          return touchedBy(c, x.name, r, d);
        });
        if (!relevant.length) continue;
        const staleDecision = decisionRead(x.name) &&
          relevant.some(c => c.kind === 'question' || c.kind === 'artifact' || c.kind === 'task');
        if (d && (configurationObservation(x.name) || staleDecision || positionRead(x.name, r))) invalidateDoc(d);
        else if (d && x.afterCurrent) invalidateDoc(d, false);
        readOrDefer(x);
      }
      for (const [k, d] of docs) {
        if (flights.get(k)?.readers.size || !d.name || d.request === undefined) continue;
        const r = decisionRequest(d.name, d.request, d.signal.peek()?.data);
        if (cs.some(c => touchedBy(c, d.name!, r, d))) invalidateDoc(d);
      }
    },
  });
  return () => { mounted.delete(m); deferred.delete(m); };
}
// One throttle per read and quiet window, shared by every mount of that read: two screens' parts that ask the same view
// (Projects' catalogue and summary) reread it once per window, not once per mount in different phases.
const throttleLast = new Map<string, number>();
const sharedThrottles = new Map<string, { t: ReturnType<typeof throttle>; users: number }>();
export function sharedThrottle(key: string, read: () => void, quiet = 0, opts?: { defer?: () => boolean; lastAt?: () => number }) {
  if (!quiet) return { read, stop: () => {} };
  const k = key + '|' + quiet;
  let e = sharedThrottles.get(k);
  if (!e) {
    const record = (at: number) => {
      if (!throttleLast.has(k) && throttleLast.size >= 500) throttleLast.delete(throttleLast.keys().next().value!);
      throttleLast.set(k, at);
    };
    sharedThrottles.set(k, e = { t: throttle(read, quiet, throttleLast.get(k) ?? 0, record, opts?.defer, opts?.lastAt), users: 0 });
  }
  e.users++;
  const entry = e;
  return { read: () => entry.t.read(), stop: () => { if (--entry.users === 0) { entry.t.stop(); sharedThrottles.delete(k); } } };
}
function throttle(read: () => void, quiet = 0, initialLast = 0, onFire?: (at: number) => void, defer?: () => boolean, lastAt?: () => number) {
  if (!quiet) return { read, stop: () => {} };
  let last = initialLast, timer: ReturnType<typeof setTimeout> | undefined;
  const fire = () => {
    if (defer?.()) return;
    last = Date.now();
    onFire?.(last);
    read();
  };
  return {
    read: () => {
      if (timer) return;
      const since = Math.max(last, lastAt?.() ?? 0);
      const wait = since + quiet - Date.now();
      if (wait <= 0) { fire(); return; }
      timer = setTimeout(() => { timer = undefined; fire(); }, wait);
    },
    stop: () => { clearTimeout(timer); timer = undefined; },
  };
}

export type OpOptions<K extends OpName = OpName> = {
  /** Abort in-flight reads when the last reader leaves this request. */
  cancelUnused?: boolean;
  /** Also read every ms: values that move without a change row (host liveness, telemetry, runners). */
  every?: MaybeAccessor<number | undefined>;
  /** Observe the mirror and follow changes once a copy exists. */
  storedOnly?: boolean;
  /** Reread on touches at most once per quiet ms (counters touched by every busy execution). */
  quiet?: MaybeAccessor<number | undefined>;
  /** Fold live refreshes during an active read into one follow-up. */
  afterCurrent?: boolean;
  /** A selected request gets a fresh read even when its cache is recent. */
  revalidate?: boolean;
  /** Fields added to the request for touchedBy only, not the key: the entity a read concerns once its reply named it. */
  scope?: MaybeAccessor<Record<string, unknown> | undefined>;
  /** Require a live change stream and fresh reply before confirming live activity (Problems). */
  liveObservation?: boolean;
  /** Custom read transport for a view that folds incremental refreshes into its cached document. */
  read?: (request: Ops[K]['request'], signal?: AbortSignal) => Promise<Ops[K]['reply']>;
};
export type OpRead<T> = {
  data: T | null;
  /** A revalidated selection still awaits a successful reply, even if data is retained from an earlier read. */
  awaitingReply: boolean;
  restored: boolean;
  stale: boolean;
  error: string | null;
  status: number | null;
  state: Freshness;
  reload: () => void;
  refresh: (opts?: RefreshOptions) => Promise<T>;
};

/**
 * The one way a view reads an operation: useOp(name, request). The cache key is the operation and its canonical request,
 * so two views asking the same share one read; null request: nothing to read yet. It rereads when the server says a
 * change touches the operation (touchedBy), on resync, and every `every` ms; the last value stays visible while it rereads.
 */
export function useOp<K extends OpName>(name: K, request: MaybeAccessor<Ops[K]['request'] | null>, opts: OpOptions<K> = {}): OpRead<Ops[K]['reply']> {
  const resolved = createMemo(() => readValue(request));
  const key = createMemo(() => {
    const req = resolved();
    return req === null ? null : opKey(name, req);
  });
  type Selection = { signal: Cell<Doc | null>; previousReply: number; previousSettlement: number; changed: boolean };
  const selection = createMemo((previous?: Selection | null): Selection | null => {
    const k = key();
    if (!k) return null;
    const entry = docEntry(k);
    entry.name = name;
    entry.request = untrack(resolved);
    const signal = entry.signal;
    // The first mount can show a saved reply while revalidating. A changed selection waits for its new reply.
    const saved = signal.peek();
    return { signal, previousReply: saved?.reply ?? 0, previousSettlement: saved?.settled ?? 0, changed: previous != null };
  });
  const s = () => selection()?.signal;
  const awaitingReply = () => {
    const selected = selection();
    return !!opts.revalidate && selected != null && (selected.signal.value?.reply ?? 0) <= selected.previousReply;
  };
  let reloadFn = () => {};
  createEffect(
    () => [key(), readValue(opts.every), readValue(opts.quiet), generation.value, !opts.storedOnly || !!s()?.value?.data] as const,
    ([k, every, quiet, _generation, available]) => {
      const req = untrack(resolved);
      if (!k || req === null || !available) {
        reloadFn = () => {};
        return;
      }
      const maxAge = opts.revalidate || opts.liveObservation ? 0 : every ? Math.min(LEGACY_FRESH_MS, every) : LEGACY_FRESH_MS;
      const defer = () => {
        if (!hiddenTab() && (!interactionLock || bypassInteraction(name, req))) return false;
        for (const x of mounted) if (x.key === k) deferred.add(x);
        return true;
      };
      const t = sharedThrottle(k, () => readDoc(k, !bypassInteraction(name, req), opts.revalidate || opts.afterCurrent), quiet, { defer, lastAt: () => docs.get(k)?.startedAt ?? 0 });
      const reader = { name, request: () => ({ ...(req as Record<string, unknown>), ...readValue(opts.scope) }), read: t.read, key: k, afterCurrent: opts.afterCurrent, liveObservation: opts.liveObservation };
      const off = watch(reader);
      const release = holdDoc(k, signal => opts.read ? opts.read(req, signal) : op(name, req, name === 'questions_list' && positionRead(name, req) ? { signal: questionsReadSignal() } : { signal }), { cancelUnused: opts.cancelUnused, name, request: req, maxAge, revalidate: opts.revalidate, afterCurrent: opts.afterCurrent, liveObservation: opts.liveObservation, onMountRead: (quiet || opts.afterCurrent) && !opts.revalidate ? t.read : undefined });
      reloadFn = () => { invalidateDoc(docEntry(k)); readDoc(k, false, opts.afterCurrent); };
      // A hidden tab polls nothing; one interaction queues at most one polling read.
      const timer = every ? setInterval(() => readOrDefer(reader, false), every) : 0;
      return () => { reloadFn = () => {}; release(); off(); t.stop(); clearInterval(timer); };
    },
  );
  if (decisionRead(name)) {
    let wasOffline = false;
    createEffect(() => [key(), online.value] as const, ([k, connected]) => {
      if (k && !connected) invalidateDoc(docEntry(k));
      if (k && connected && wasOffline) readDoc(k);
      wasOffline = !connected;
    });
  } else if (opts.liveObservation) {
    let wasDisconnected = false;
    createEffect(() => [key(), online.value && feedState.value === 'live'] as const, ([k, connected]) => {
      if (!connected) {
        if (k) invalidateDoc(docEntry(k));
        wasDisconnected = true;
      } else if (wasDisconnected) {
        wasDisconnected = false;
        if (k) {
          invalidateDoc(docEntry(k));
          readDoc(k);
        }
      }
    });
  }
  return {
    get data() {
      if (selection()?.changed && awaitingReply()) return null;
      return (s()?.value?.data ?? null) as Ops[K]['reply'] | null;
    },
    get awaitingReply() { return awaitingReply(); },
    get restored() { return !!s()?.value?.restored; },
    get stale() { return !!s()?.value?.stale; },
    get error() { return s()?.value?.error ?? null; },
    get status() { return s()?.value?.status ?? null; },
    get state() {
      const selected = selection();
      const value = selected?.signal.value;
      const updating = !!opts.revalidate && !!value?.data && selected != null && !selected.changed
        && (value.settled ?? 0) <= selected.previousSettlement;
      return freshness(!!value?.restored || updating);
    },
    reload: () => reloadFn(),
    // A write's readback must start after its receipt, even when a previous read is still in flight.
    refresh: async (opts = {}) => {
      const k = key(), flight = k ? flights.get(k) : undefined;
      if (!k || !flight?.readers.size) throw new Error('Read is unavailable.');
      invalidateDoc(docEntry(k));
      const result = await startDoc(k, flight, false, opts) as Ops[K]['reply'];
      if (key() !== k) throw new Error('Read is unavailable.');
      return result;
    },
  };
}

/**
 * The read of a screen (docs/designs/fleet-data-layer.md): a view operation (contract view: true) composed on the server
 * from summaries. It shows at once from the read mirror, rereads only when the change stream touches it (quiet: at most
 * once per quiet ms), and never polls: a view has no `every`. A new screen adds a view operation to the contract and reads
 * it here; useOp stays for the reads of screens not moved yet and for one-off detail reads.
 */
export function useView<K extends ViewName & OpName>(name: K, request: MaybeAccessor<Ops[K]['request'] | null>, opts: Pick<OpOptions<K>, 'quiet' | 'scope' | 'revalidate' | 'afterCurrent' | 'read'> = {}): OpRead<Ops[K]['reply']> {
  return useOp(name, request, opts);
}

/** For tests: the stored list under key and a doc. */
export const peek = { generation: () => generation.value, doc: (name: string) => docs.get(name)?.signal.value ?? null, list: (key: string) => lists.get(key)?.state.value ?? null, mount: (kind: Kind, key: string, view: View) => { const e = entry(kind, key, view); e.mounted++; return () => { e.mounted--; }; } };

// Prepared readers share scheduling by normalized request AND access generation.
import type { ProjectResourcesReply, ProjectResourceItemsReply, ResourceProgress, ProjectResourceItemsRequest } from '../../contracts/generated/ops.ts';
type PreparedReply = ProjectResourcesReply | ProjectResourceItemsReply;
export type PreparedState<T> = { data: T | null; progress: ResourceProgress | null; error: string | null; restored: boolean; state: 'idle' | 'loading' | 'ready' | 'preparing' | 'error' | 'disposed' };
type PreparedFetcher<T> = (context: { signal: AbortSignal; knownVersion?: string }) => Promise<T>;
type PreparedEntry<T> = { value: Cell<PreparedState<T>>; fetcher: PreparedFetcher<T>; subscribers: number; visible: number; controller: AbortController | null; request: number; pending: boolean; version?: string; timer?: ReturnType<typeof setInterval>; pollMs?: number; disposed: boolean; refresh(reason?: string): void };
const prepared = new Map<string, PreparedEntry<PreparedReply>>();
export function preparedKey(operation: 'project_resources' | 'project_resource_items', projectId: string, request: Omit<ProjectResourceItemsRequest, 'projectId' | 'knownVersion'> | null = null) {
  const r = request;
  const key = r?.around?.key;
  const position = !key ? null : key.kind === 'tool-position' ? [key.kind, key.encoded] : key.kind === 'tool' ? [key.kind, key.name, key.connection] : key.kind === 'cost' ? [key.kind, key.currency, key.basis] : [key.kind, key.priceId, key.observedAt];
  return JSON.stringify([operation, projectId, r ? [r.category, r.group ? [r.group.currency, r.group.basis] : null, r.query ?? '', r.limit ?? 50, r.cursor ?? null, r.anchor ?? null, r.around ? [position, r.around.direction] : null] : null, accessGeneration()]);
}
function versionParts(version: string) { const split = version.lastIndexOf(':'); return { epoch: version.slice(0, split), revision: BigInt(version.slice(split + 1)) }; }
export function olderPreparedVersion(candidate: string, current?: string) {
  if (!current) return false;
  const a = versionParts(candidate), b = versionParts(current); return a.epoch === b.epoch && a.revision < b.revision;
}
export function acquirePrepared<T extends PreparedReply>(key: string, fetcher: PreparedFetcher<T>, visible = true, interval = PREPARED_POLL_MS) {
  let entry = prepared.get(key) as unknown as PreparedEntry<T> | undefined;
  const syncTimer = (e: PreparedEntry<T>) => {
    const want = !e.disposed && e.visible > 0 ? (e.value.value.state === 'preparing' ? Math.min(interval, PREPARED_PREPARING_MS) : interval) : 0;
    if (want === (e.pollMs ?? 0) && (!want || e.timer)) return;
    clearInterval(e.timer); e.timer = undefined; e.pollMs = want;
    if (want > 0) {
      e.timer = setInterval(() => {
        if (e.visible && !e.disposed && (typeof document === 'undefined' || document.visibilityState === 'visible')) e.refresh('interval');
      }, want);
    }
  };
  if (!entry) {
    const generation = accessGeneration();
    const e: PreparedEntry<T> = { value: cell<PreparedState<T>>({ data: null, progress: null, error: null, restored: false, state: 'idle' }), fetcher, subscribers: 0, visible: 0, controller: null, request: 0, pending: false, disposed: false,
      refresh: reason => {
        if (e.disposed || !e.subscribers) return;
        const live = reason === 'interval' || reason === 'notification' || reason === 'pending';
        if (e.controller) { e.pending = true; return; }
        const c = e.controller = new AbortController(), request = ++e.request;
        e.value.value = { ...e.value.peek(), state: e.value.peek().data ? e.value.peek().state : 'loading' };
        void (async () => {
          try {
            await ensureAccessGeneration(); assertAccessGeneration(generation);
            const result = await e.fetcher({ signal: c.signal, knownVersion: e.version });
            if (live && interactionLock) await interactionLock;
            assertAccessGeneration(generation);
            if (e.disposed || c.signal.aborted || request !== e.request) return;
            if (result.version && olderPreparedVersion(result.version, e.version)) return;
            const previous = e.value.peek();
            if ('kind' in result && result.kind === 'unchanged') {
              e.value.value = { ...previous, progress: result.progress, error: null, state: previous.data ? 'ready' : 'preparing' };
            } else if ('kind' in result && result.kind === 'preparing') {
              e.version = undefined;
              e.value.value = { data: null, progress: result.progress, error: null, restored: false, state: 'preparing' };
            } else {
              e.version = result.version ?? undefined;
              e.value.value = { data: result, progress: result.progress, error: null, restored: false, state: 'ready' };
            }
            syncTimer(e);
          } catch (error) {
            if (!e.disposed && !c.signal.aborted && isAccessCurrent(generation)) {
              e.value.value = { ...e.value.peek(), error: errMsg(error), state: 'error' };
              syncTimer(e);
            }
          } finally {
            if (e.controller === c) e.controller = null;
            if (e.pending && !e.disposed) { e.pending = false; e.refresh('pending'); }
          }
        })();
      } };
    prepared.set(key, (entry = e) as unknown as PreparedEntry<PreparedReply>);
  }
  const e = entry; e.fetcher = fetcher; e.subscribers++; if (visible) e.visible++;
  syncTimer(e);
  if (e.subscribers === 1) e.refresh('mount');
  return { key, value: e.value, refresh: e.refresh, release: () => {
    e.subscribers--; if (visible) e.visible--;
    syncTimer(e);
    if (!e.subscribers) { e.disposed = true; e.pending = false; e.request++; e.controller?.abort(); clearInterval(e.timer); e.timer = undefined; e.pollMs = 0; prepared.delete(key); e.value.value = { data: null, progress: null, error: null, restored: false, state: 'disposed' }; }
  } };
}
onClear.add(() => { for (const e of prepared.values()) { e.disposed = true; e.request++; e.controller?.abort(); clearInterval(e.timer); e.value.value = { data: null, progress: null, error: null, restored: false, state: 'disposed' }; } prepared.clear(); });
const IDLE_PREPARED: PreparedState<never> = { data: null, progress: null, error: null, restored: false, state: 'idle' };
export function usePreparedOp<K extends 'project_resources' | 'project_resource_items'>(name: K, request: MaybeAccessor<Ops[K]['request'] | null>,
  opts: { visible?: MaybeAccessor<boolean>; read?: PreparedFetcher<Ops[K]['reply']> } = {}) {
  const resolved = createMemo(() => readValue(request));
  const key = createMemo(() => {
    const r = resolved();
    return r === null ? null : preparedKey(name, r.projectId, name === 'project_resource_items' ? r as ProjectResourceItemsRequest : null);
  });
  const visible = createMemo(() => readValue(opts.visible) !== false);
  const [reader, setReader] = createSignal<ReturnType<typeof acquirePrepared<Ops[K]['reply']>> | null>(null, { ownedWrite: true });
  let currentReq: Ops[K]['request'] | null = null;
  createEffect(
    () => [key(), visible()] as const,
    ([k, vis]) => {
      currentReq = untrack(resolved);
      if (!k || currentReq === null) { setReader(null); return; }
      const fetcher: PreparedFetcher<Ops[K]['reply']> = c => opts.read ? opts.read(c) : op(name, { ...currentReq!, knownVersion: c.knownVersion }, { signal: c.signal });
      const r = acquirePrepared(k, fetcher, vis); setReader(r);
      const off = watch({ name, request: () => currentReq, read: () => r.refresh('notification') });
      const focus = () => r.refresh('foreground');
      addEventListener('visibilitychange', focus); addEventListener('online', focus);
      return () => { off(); r.release(); removeEventListener('visibilitychange', focus); removeEventListener('online', focus); };
    },
  );
  const current = createMemo(() => {
    const r = reader(), k = key();
    return (r && r.key === k ? r.value.value : null) ?? (IDLE_PREPARED as PreparedState<Ops[K]['reply']>);
  });
  return {
    get data() { return current().data; },
    get progress() { return current().progress; },
    get error() { return current().error; },
    get restored() { return current().restored; },
    get state() { return current().state; },
    refresh: (reason?: string) => reader()?.refresh(reason),
  };
}
