// Entity store (docs/designs/fleet-view-urls-and-list-path.md §2) against a fake /api/ops: live updates and read rate.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { build } from 'esbuild';
import { registerAccessValidator, registerAccessBaseline, ensureAccessGeneration, invalidateAccess } from '../../app/src/access.ts';
registerAccessValidator(async () => ({ identityKey: 'unit@fixture.test', grantsVersion: 'one' }));
registerAccessBaseline(async () => ({ cursor: 0, activate() {}, dispose() {} }));
await ensureAccessGeneration();
import { loadList, nextPage, applyChanges, peek, holdDoc, opKey, readDoc, sharedThrottle } from '../../app/src/store.ts';
import { atlasFullRefreshMs, dayMs, readAtlasWindow, type AtlasRefreshState, type AtlasReply, type AtlasRequest } from '../../app/src/views/atlas/refresh.ts';
import type { Fact } from '../../app/src/views/atlas/model.ts';
import { clearAll } from '../../app/src/offline.ts';

type Call = { name: string; body: any };
let calls: Call[] = [];
let answer: (name: string, body: any) => Promise<any> = async () => ({});
const realFetch = async (url: string, init: any) => {
  const name = url.split('/api/ops/')[1], body = JSON.parse(init.body);
  calls.push({ name, body });
  const { httpStatus: status = 200, ...data } = await answer(name, body) ?? {};
  return new Response(JSON.stringify(data), { status, headers: { 'content-type': 'application/json' } });
};
(globalThis as any).fetch = realFetch;
const row = (id: string, title = id) => ({ id, title, sortKey: ['1', -Number(id.replace(/\D/g, '') || 0), id] });
const idsOf = (key: string) => peek.list(key)!.rows.map(r => r.id);
const page = (rows: any[], nextAfter: unknown = null) => ({ tasks: rows, counts: { queued: rows.length }, total: rows.length, groups: [], nextAfter });
const deferred = () => { let ok!: (v: any) => void; const p = new Promise(r => ok = r); return { p, ok }; };
const taskChange = (seq: number, id: string) => ({ seq, kind: 'task' as const, id, taskId: id, sessionId: null, hostId: null, op: 'U', touches: [] });
const membership = (rows: any[], counts: Record<string, number>) => ({ lists: [{ name: 'tasks', rows, counts, groups: [] }] });
const turn = () => new Promise<void>(resolve => setImmediate(resolve));
const docData = (name: string) => (peek.doc(name) as any)?.data;

test('feed IDs delivered while a snapshot is in flight are reconciled once after it lands', async () => {
  // Requirement: cursor fencing. Risk: losing commits delivered during a read or treating opaque
  // change sequence IDs as monotone. This batch is delivered in feed order, with decreasing IDs.
  await clearAll();
  const P = { view: 'tasks' } as const;
  const unmount = peek.mount('tasks', 'refresh', P);
  try {
    const slow = deferred();
    answer = async name => name === 'task_page' ? slow.p : membership([row('t2'), row('t3')], { queued: 3 });
    const loading = loadList('tasks', 'refresh', P);
    await new Promise(r => setImmediate(r));
    calls = [];
    await applyChanges([taskChange(21, 't2'), taskChange(19, 't3'), taskChange(18, 't2')]);
    assert.equal(calls.length, 0, 'the active snapshot is allowed to finish');
    slow.ok(page([row('t1')]));
    await loading;
    assert.deepEqual(calls.map(c => [c.name, c.body.ids]), [['list_membership', ['t2', 't3']]]);
    assert.deepEqual(idsOf('refresh'), ['t3', 't2', 't1']);
    assert.equal(peek.list('refresh')!.counts.queued, 3);
  } finally { unmount(); }

  // A newer answer is never overwritten by an older one.
  {
    const waiting: ((value: unknown) => void)[] = [];
    const fetch = () => new Promise(ok => waiting.push(ok));
    const name = 'shared-doc-' + Math.random(), focus = holdDoc(name, fetch), projects = holdDoc(name, fetch);
    try {
      await turn(); assert.equal(waiting.length, 1, 'two mounts in one task send one request');
      for (let i = 0; i < 100; i++) readDoc(name);
      await turn(); assert.equal(waiting.length, 2, 'one feed batch reaching every reader sends one request, beside the running one');
      waiting[1]({ v: 'newer' }); await turn(); assert.equal(docData(name).v, 'newer');
      waiting[0]({ v: 'older' }); await turn(); assert.equal(docData(name).v, 'newer', 'the older answer arriving later is discarded');
      focus(); focus(); readDoc(name); await turn(); assert.equal(waiting.length, 3, 'a repeated release does not drop the remaining reader');
      projects(); await turn(); waiting[2]({ v: 'after release' }); await turn();
      assert.equal(docData(name).v, 'newer', 'an answer after the last release is discarded');
      readDoc(name); await turn(); assert.equal(waiting.length, 3, 'no reads once every reader released');
    } finally { focus(); projects(); }
  }

  // A History filter change cancels an obsolete count once its last reader leaves.
  {
    const result = deferred();
    const key = opKey('history_summary', { filter: { query: 'obsolete' } });
    let signal: AbortSignal | undefined;
    const primary = holdDoc(key, s => { signal = s; return result.p; }, { cancelUnused: true });
    const shared = holdDoc(key, s => { signal = s; return result.p; }, { cancelUnused: true });
    await turn();
    primary();
    await turn();
    assert.equal(signal?.aborted, false, 'the shared read is still needed');
    shared();
    await turn();
    assert.equal(signal?.aborted, true, 'the last reader cancels the request');
    result.ok({ events: 21 });
    await turn();
    assert.equal(docData(key), undefined, 'a superseded reply never repopulates the old count');
  }

  // Live loses its warmed reply and outstanding requests at a Focus change, even when the old key returns.
  {
    const a = opKey('analytics_live_indices', {triad: true, projectIds: ['a'], excludeProjectIds: ['c']});
    const b = opKey('analytics_live_indices', {triad: true, projectIds: ['b'], excludeProjectIds: ['c']});
    const ignoredB = opKey('analytics_live_indices', {triad: true, projectIds: ['a'], excludeProjectIds: ['b', 'c']});
    const delays = [deferred(), deferred(), deferred(), deferred(), deferred()];
    const releases: (() => void)[] = [];
    const mount = (key: string, step: number) => {
      const release = holdDoc(key, () => delays[step].p, { revalidate: true, maxAge: 0 });
      releases.push(release);
      return release;
    };
    try {
      const first = mount(a, 0);
      delays[0].ok({ v: 'warm' }); await turn();
      assert.equal(docData(a).v, 'warm');
      // A read started before the switch must be fenced even if A is selected again immediately.
      first();
      const oldA = mount(a, 1); await turn();
      oldA();
      const oldB = mount(b, 2); await turn();
      oldB();
      const newA = mount(a, 3);
      assert.equal(docData(a), undefined);
      delays[1].ok({ v: 'late A' }); delays[2].ok({ v: 'late B' }); await turn();
      assert.equal(docData(a), undefined);
      assert.equal(docData(b), undefined);
      delays[3].ok({ v: 'current A' }); await turn();
      assert.equal(docData(a).v, 'current A');
      newA();
      mount(ignoredB, 4); await turn();
      assert.equal(docData(ignoredB), undefined);
      invalidateAccess('fixture grants or actor changed');
      delays[4].ok({ v: 'previous access' }); await turn();
      assert.equal(docData(ignoredB), undefined);
      await ensureAccessGeneration();
    } finally { releases.forEach(release => release()); }
  }

  // A late list answer of the old access scope brings no row back.
  {
    // Requirement: only the current access scope can populate a list. Risk: an old authorized
    // reply arrives after an access reset and restores a row or counts the new scope cannot see.
    await clearAll();
    const view = { view: 'tasks', group: 'none' } as const;
    const unmount = peek.mount('tasks', 'access-list', view);
    try {
      answer = async () => page([row('old-private')]);
      await loadList('tasks', 'access-list', view);
      const pending = deferred(), asked = deferred();
      answer = async () => { asked.ok(undefined); return pending.p; };
      const syncing = applyChanges([taskChange(72, 'old-private')]);
      await asked.p;
      invalidateAccess('fixture grant change');
      assert.equal(peek.list('access-list'), null);
      await nextPage('access-list'); // an old viewport edge can still fire while access is closed
      await ensureAccessGeneration();
      const visible = row('new-visible');
      answer = async () => page([visible], visible.sortKey);
      await loadList('tasks', 'access-list', view);
      const authorized = peek.list('access-list');
      pending.ok(membership([row('old-private', 'late private title')], { queued: 72 }));
      await syncing;
      assert.equal(peek.list('access-list'), authorized);
      assert.deepEqual(idsOf('access-list'), ['new-visible']);
      assert.equal(authorized!.counts.queued, 1);
      answer = async () => page([row('new-next')]);
      await nextPage('access-list');
      assert.deepEqual(idsOf('access-list'), ['new-visible', 'new-next'], 'the reopened list can still page');
    } finally { unmount(); }
  }

  // A list open while entries arrive has no gap (OR-65). Node resolves Solid to its server build, where nothing reacts,
  // so the paging code is bundled with the browser's.
  {
    const { outputFiles } = await build({ bundle: true, write: false, format: 'esm', conditions: ['browser'], stdin: { resolveDir: process.cwd(), loader: 'ts',
      contents: "export { createPages } from './packages/ui/src/pages.ts'; export { createRoot, createSignal, flush } from 'solid-js';" } });
    const { createPages, createRoot, createSignal, flush } = await import('data:text/javascript;base64,' + Buffer.from(outputFiles[0].text).toString('base64'));
    const from = (newest: number) => { const rows = Array.from({ length: Math.min(50, newest) }, (_, i) => newest - i); return { rows, next: newest > 50 ? newest - 49 : null }; };
    let hold: Promise<unknown> | undefined;
    await createRoot(async (dispose: () => void) => {
      const [first, setFirst] = createSignal(from(100));
      const pages = createPages({ first, fetch: async (c: number) => { await hold; return from(c - 1); }, key: String, range: (n: number) => [n, n] });
      const arrive = (newest: number) => { setFirst(from(newest)); flush(); };
      const read = async () => { pages.more(); flush(); await turn(); flush(); };
      const down = (newest: number, oldest: number) => Array.from({ length: newest - oldest + 1 }, (_, i) => newest - i);
      flush();
      await read();
      assert.deepEqual(pages.rows, down(100, 1));
      arrive(130); arrive(160);
      assert.deepEqual(pages.rows, down(160, 1), 'two moves of the first page leave no gap');
      arrive(260);
      assert.deepEqual(pages.rows, down(260, 211), 'after a jump of more than a page the list starts again');
      const slow = deferred(); hold = slow.p;
      pages.more(); flush(); arrive(290); slow.ok(undefined); await turn(); flush();
      assert.deepEqual(pages.rows, down(290, 161), 'the first page moved while the older one was read');
      dispose();
    });
  }
});

test('mounts of one read share its quiet window: a change burst rereads it once per window, not once per mount', async () => {
  // Requirement: data layer, one read per screen. Risk: two parts of a screen that ask the same view (Projects'
  // catalogue and summary) each throttle on their own and reread it twice per window on a busy system.
  let reads = 0;
  const a = sharedThrottle('projects_view:{}', () => reads++, 50), b = sharedThrottle('projects_view:{}', () => reads++, 50);
  a.read(); b.read(); await new Promise(r => setTimeout(r, 10)); a.read(); b.read();
  await new Promise(r => setTimeout(r, 80));
  assert.equal(reads, 2, 'one read at once, one at the end of the window');
  a.stop(); b.read(); await new Promise(r => setTimeout(r, 80));
  assert.equal(reads, 3, 'the other mount keeps the window');
  b.stop();

  // Polls do not pile up behind a slow read.
  const slow: ((value: unknown) => void)[] = [];
  const release = holdDoc('slow-poll', () => new Promise(ok => slow.push(ok)), { afterCurrent: true });
  await turn();
  for (let i = 0; i < 8; i++) readDoc('slow-poll', false, true);
  await turn(); assert.equal(slow.length, 1, 'polls wait for the running read');
  slow[0]({}); await turn(); release();

  // Atlas live refresh asks for the 15-minute window after a complete whole-day reply, joins without gaps or
  // duplicates, drops facts older than 24 h, and falls back to the whole day on partial/stale/periodic/fixed reads.
  {
    const base = Date.UTC(2026, 11, 31, 12, 0, 0);
    const fact = (id: string, at: number, source: Fact['source'] = 'history', verb = 'finished'): Fact =>
      ({ id, source, at, kind: 'run', verb, outcome: 'ok' });
    const complete = (at: number, facts: Fact[]): AtlasReply => ({
      at, facts,
      sources: (['history', 'tools', 'coordinator'] as const).map(source => {
        const matching = facts.filter(f => f.source === source);
        return {
          source, state: 'complete', count: matching.length,
          ...(matching.length ? { latestAt: Math.max(...matching.map(f => f.at)) } : {}),
        };
      }),
    });
    const state: AtlasRefreshState = { base: null, fullAt: 0, goodAt: 0 };
    const seen: AtlasRequest[] = [];
    let clock = base;
    let nextReplies: AtlasReply[] = [
      complete(base, [
        fact('history:1', base - dayMs + 30_000), // expires after 1 min
        fact('history:2', base - 60_000, 'history', 'started'), // stays and gets updated
        fact('span:1', base - 30 * 60_000, 'tools'), // middle of day: kept without gap
      ]),
    ];
    const fetchReply = async (req: AtlasRequest) => {
      seen.push(req);
      const reply = nextReplies.shift();
      assert.ok(reply, 'unexpected atlas_view request');
      return reply;
    };

    const first = await readAtlasWindow(state, { day: true, projectIds: ['p1'] }, false, fetchReply, () => clock);
    assert.deepEqual(seen, [{ day: true, projectIds: ['p1'] }]);
    assert.equal(first.facts.length, 3);

    // Next refresh within 10 min asks for the short window (day absent) and joins by id (newer wins, >24h drops).
    clock = base + 60_000;
    nextReplies = [
      complete(clock, [
        fact('history:2', base - 60_000, 'history', 'finished'), // newer version of existing id
        fact('history:3', clock - 5_000),
      ]),
    ];
    const joined = await readAtlasWindow(state, { day: true, projectIds: ['p1'] }, false, fetchReply, () => clock);
    assert.deepEqual(seen.at(-1), { projectIds: ['p1'] });
    assert.deepEqual(joined.facts.map(f => [f.id, f.verb]).sort(), [
      ['history:2', 'finished'],
      ['history:3', 'finished'],
      ['span:1', 'finished'],
    ]);
    assert.equal(joined.sources.find(s => s.source === 'history')?.count, 2);
    assert.equal(joined.sources.find(s => s.source === 'tools')?.count, 1);

    // Any non-complete source in the short reply falls back to the whole day at once.
    clock = base + 2 * 60_000;
    const partialReply: AtlasReply = {
      at: clock, facts: [fact('history:4', clock - 1_000)],
      sources: [
        { source: 'history', state: 'partial', count: 1, latestAt: clock - 1_000 },
        { source: 'tools', state: 'complete', count: 0 },
        { source: 'coordinator', state: 'complete', count: 0 },
      ],
    };
    const recovered = complete(clock, [fact('history:4', clock - 1_000)]);
    nextReplies = [partialReply, recovered];
    const afterPartial = await readAtlasWindow(state, { day: true, projectIds: ['p1'] }, false, fetchReply, () => clock);
    assert.deepEqual(seen.slice(-2), [{ projectIds: ['p1'] }, { day: true, projectIds: ['p1'] }]);
    assert.equal(afterPartial, recovered);

    // At 10 minutes since the last whole-day read, it reads the whole day again.
    clock = base + 2 * 60_000 + atlasFullRefreshMs;
    nextReplies = [complete(clock, [fact('history:5', clock - 1_000)])];
    await readAtlasWindow(state, { day: true, projectIds: ['p1'] }, false, fetchReply, () => clock);
    assert.deepEqual(seen.at(-1), { day: true, projectIds: ['p1'] });

    // A fixed or past window keeps the whole-day read.
    clock += 60_000;
    nextReplies = [complete(clock, [fact('history:6', clock - 1_000)])];
    await readAtlasWindow(state, { day: true, projectIds: ['p1'] }, true, fetchReply, () => clock);
    assert.deepEqual(seen.at(-1), { day: true, projectIds: ['p1'] });
    nextReplies = [complete(clock - 60_000, [fact('history:6', clock - 61_000)])];
    await readAtlasWindow(state, { day: true, until: clock - 60_000, projectIds: ['p1'] }, false, fetchReply, () => clock);
    assert.deepEqual(seen.at(-1), { day: true, until: clock - 60_000, projectIds: ['p1'] });
  }
});
