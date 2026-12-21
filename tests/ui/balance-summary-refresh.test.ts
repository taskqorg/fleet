// Opt-in Store views retain one read and one trailing refresh during live changes.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { after, test, type TestContext } from 'node:test';
import { build } from 'esbuild';
import type { OpRead } from '../../app/src/store.ts';
import type { WorkStallsViewReply, WorkStallsViewRequest } from '../../contracts/generated/ops.ts';
// @ts-expect-error ESM helper module
import { solidEsbuildPlugin } from '../../packages/ui/scripts/solid-esbuild.mjs';

// Bind the fixture to Live's real read and preparation deadline without mounting its other panels.
const live = readFileSync(new URL('../../app/src/views/live.tsx', import.meta.url), 'utf8');
const liveStallsCall = live.match(/^\s*const stalls = (useView\('work_stalls_view'[^;]+);/m)?.[1];
const livePreparingDeadline = live.match(/^  (let refreshedPreparation:[\s\S]*?^  \}\);)/m)?.[1];
assert.ok(liveStallsCall && livePreparingDeadline, 'Live stalls read and preparation deadline must be wired');

const bundle = await build({
  stdin: {
    contents: `
      export { createRoot, createSignal, flush } from 'solid-js';
      export { registerAccessValidator, ensureAccessGeneration, invalidateAccess } from './app/src/access.ts';
      export { startFeed, stopFeed, rebaseFeed } from './app/src/feed.ts';
      export { useView } from './app/src/store.ts';
      export { clearAll } from './app/src/offline.ts';
      import { createEffect } from 'solid-js';
      import { useView } from './app/src/store.ts';
      export function useLiveStalls(scopeIds, now) {
        const stalls = ${liveStallsCall};
        ${livePreparingDeadline}
        return stalls;
      }
    `,
    resolveDir: process.cwd(),
    loader: 'ts',
  },
  bundle: true,
  write: false,
  platform: 'node',
  format: 'esm',
  conditions: ['solid', 'browser'],
  plugins: [solidEsbuildPlugin()],
});
const { createRoot, createSignal, flush, registerAccessValidator, ensureAccessGeneration, invalidateAccess, startFeed, stopFeed, rebaseFeed, useView, useLiveStalls, clearAll } =
  await import('data:text/javascript;base64,' + Buffer.from(bundle.outputFiles[0].text).toString('base64')) as
  Pick<typeof import('solid-js'), 'createRoot' | 'createSignal' | 'flush'> &
  Pick<typeof import('../../app/src/access.ts'), 'registerAccessValidator' | 'ensureAccessGeneration' | 'invalidateAccess'> &
  Pick<typeof import('../../app/src/feed.ts'), 'startFeed' | 'stopFeed' | 'rebaseFeed'> &
  Pick<typeof import('../../app/src/store.ts'), 'useView'> &
  Pick<typeof import('../../app/src/offline.ts'), 'clearAll'> &
  { useLiveStalls: (scopeIds: () => WorkStallsViewRequest, now: () => number) => OpRead<WorkStallsViewReply> };

class TestStream extends EventTarget {
  static current: TestStream;
  onmessage: ((event: MessageEvent) => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(_url: string) {
    super();
    TestStream.current = this;
  }
  emit(type: string, body: unknown) {
    const event = new MessageEvent(type, { data: JSON.stringify(body) });
    if (type === 'message') this.onmessage?.(event);
    this.dispatchEvent(event);
  }
  close() {}
}

const globals = globalThis as Record<string, unknown>;
class ClockDocument extends EventTarget {
  visibilityState = 'visible';
  get hidden() { return this.visibilityState !== 'visible'; }
}
const clockDocument = new ClockDocument();
const quiet = 2_000;
const serialRefresh = { quiet, afterCurrent: true };
let seq = 1;
const requests: { projectId?: string; reply: (body: object, status?: number) => void }[] = [];
const response = (body: object, status: number) => new Response(JSON.stringify(body), {
  status, headers: { 'content-type': 'application/json' },
});
const saved = { fetch: globals.fetch, document: globals.document, EventSource: globals.EventSource,
  requestAnimationFrame: globals.requestAnimationFrame, cancelAnimationFrame: globals.cancelAnimationFrame };
Object.assign(globals, {
  document: clockDocument,
  EventSource: TestStream,
  requestAnimationFrame: (fn: (time: number) => void) => { fn(0); return 0; },
  cancelAnimationFrame: () => {},
  fetch: async (url: string, init: RequestInit) => {
    if (url.endsWith('/changes_since')) return response({ cursor: seq, changes: [] }, 200);
    assert.match(url, /\/(balance_summary|project_view|work_stalls_view)$/);
    const { projectId, projectIds } = JSON.parse(String(init.body)) as { projectId?: string; projectIds?: string[] };
    return await new Promise<Response>(resolve => {
      requests.push({ projectId: projectId ?? projectIds?.[0], reply: (body, status = 200) => resolve(response(body, status)) });
    });
  },
});
const turn = async () => {
  flush();
  await new Promise<void>(resolve => setImmediate(resolve));
  flush();
};
const fixtureIdentity = { identityKey: 'fixture@unit.test', grantsVersion: 'one' };
registerAccessValidator(async () => fixtureIdentity);
startFeed();
const initial = ensureAccessGeneration();
await turn();
TestStream.current.emit('ready', { cursor: seq });
await initial;
after(() => {
  stopFeed();
  Object.assign(globals, saved);
});

function show(visible: boolean) {
  clockDocument.visibilityState = visible ? 'visible' : 'hidden';
  clockDocument.dispatchEvent(new Event('visibilitychange'));
}
async function touch(projectId?: string) {
  for (let i = 0; i < 12; i++) {
    TestStream.current.emit('message', {
      seq: ++seq, kind: projectId ? 'definition' : 'execution',
      id: projectId ? 'project/' + projectId : 'run-' + seq, op: 'U',
      taskId: null, sessionId: null, hostId: null, touches: [projectId ? 'project_view' : 'balance_summary'],
    });
  }
  await turn();
}
async function touchStalls() {
  for (let i = 0; i < 12; i++) {
    const taskId = `stall-${++seq}`;
    TestStream.current.emit('message', {
      seq, kind: 'task', id: taskId, op: 'U', taskId, sessionId: null, hostId: null, touches: ['work_stalls_view'],
    });
  }
  await turn();
}
function stallSnapshot(taskId: string, nextPreparingAt?: number): WorkStallsViewReply {
  return { stalls: [{ taskId, title: 'Fixture task', reason: 'Preparing', since: Date.now() - 1_000, kind: 'preparing', cause: 'start_refused' }],
    ...(nextPreparingAt === undefined ? {} : { nextPreparingAt }) };
}
const summary = (running: number) => ({
  running, queued: 0, hostsOut: 0, groups: [],
  line: { now: 'Fixture balance', running: [], out: [], needsOwner: [] },
});
const project = (description: string) => ({
  description, waiting: [], waitingTotal: 0, decisions: [], inWork: [], inWorkTotal: 0,
  pipelines: [], results: [], resultsTotal: 0, conversations: [], conversationsTotal: 0,
  delivery: [], merged: 0, lastMergedAt: null,
});

async function timerFixture(t: TestContext) {
  await clearAll();
  requests.length = 0;
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: 10_000 });
  t.after(() => { show(true); t.mock.timers.reset(); });
  return async (ms = quiet) => { t.mock.timers.tick(ms); await turn(); };
}

test('balance summary runs one follow-up after a slow read across multiple feed bursts', async t => {
  const tick = await timerFixture(t);
  const { read, dispose } = createRoot(dispose => {
    const read = useView('balance_summary', {}, serialRefresh);
    useView('balance_summary', {}, serialRefresh);
    return { read, dispose };
  });
  try {
    await turn();
    assert.equal(requests.length, 1, 'both mounts share the initial request');
    await tick();
    await touch();
    assert.equal(requests.length, 1, 'change bursts do not overlap the slow request');
    await tick();
    await touch();
    assert.equal(requests.length, 1, 'another quiet window does not start a duplicate');

    requests[0].reply(summary(1));
    await turn();
    await tick();
    assert.equal(requests.length, 2, 'one queued refresh runs after the slow response');
    requests[1].reply(summary(2));
    await turn();
    assert.equal(read.data?.running, 2, 'the trailing request supplies the fresh summary');
    await tick(quiet * 4);
    assert.equal(requests.length, 2, 'no new events means no further reads');
  } finally {
    dispose();
    await turn();
  }
});

test('remounting balance summary joins its pending refresh for the same key', async t => {
  const tick = await timerFixture(t);
  const mount = () => createRoot(dispose => ({ read: useView('balance_summary', {}, serialRefresh), dispose }));
  const first = mount();
  let second: ReturnType<typeof mount> | undefined;
  try {
    await turn();
    requests[0].reply(summary(30));
    await turn();
    await tick();
    await touch();
    assert.equal(requests.length, 2, 'the cached summary has a pending refresh');

    first.dispose();
    await turn();
    second = mount();
    await turn();
    assert.equal(second.read.data?.running, 30);
    await tick();
    await touch();
    assert.equal(requests.length, 2, 'the remounted view cannot overlap the original refresh');

    requests[1].reply(summary(31));
    await turn();
    await tick();
    assert.equal(requests.length, 3, 'the remounted view runs one trailing refresh');
    requests[2].reply(summary(32));
    await turn();
    assert.equal(second.read.data?.running, 32);
    await tick(quiet * 3);
    assert.equal(requests.length, 3);
  } finally {
    first.dispose();
    second?.dispose();
    for (const request of requests) request.reply(summary(0));
    await turn();
  }
});

test('clearing memory lets balance summary reload before an old read settles', async t => {
  const tick = await timerFixture(t);
  const { read, dispose } = createRoot(dispose => ({ read: useView('balance_summary', {}, serialRefresh), dispose }));
  try {
    await turn();
    await tick();
    await touch();
    assert.equal(requests.length, 1, 'the old read has a queued refresh');
    await clearAll();
    await turn();
    assert.equal(requests.length, 2, 'the cleared view does not wait for the old read');

    requests[1].reply(summary(41));
    await turn();
    requests[0].reply(summary(40));
    await turn();
    await tick(quiet * 3);
    assert.equal(read.data?.running, 41);
    assert.equal(requests.length, 2, 'the cleared pending refresh does not run');
  } finally {
    dispose();
    for (const request of requests) request.reply(summary(0));
    await turn();
  }
});

test('a rejected balance refresh retains its data and defers feed work while hidden', async t => {
  const tick = await timerFixture(t);
  const { read, dispose } = createRoot(dispose => ({ read: useView('balance_summary', {}, serialRefresh), dispose }));
  try {
    await turn();
    requests[0].reply(summary(10));
    await turn();
    await tick();
    await touch();
    assert.equal(requests.length, 2);
    show(false);
    await touch();
    requests[1].reply({ message: 'Fixture failure' }, 500);
    await tick(quiet * 3);
    assert.equal(read.data?.running, 10);
    assert.ok(read.error);
    assert.equal(requests.length, 2, 'the hidden view starts no requests');

    show(true);
    await turn();
    await tick();
    assert.equal(requests.length, 3, 'one observed change survives the failure and visibility change');
    requests[2].reply({ message: 'Fixture still failing' }, 500);
    await turn();
    await tick(quiet * 4);
    assert.equal(requests.length, 3, 'a failed follow-up does not start a retry loop');

    await touch();
    assert.equal(requests.length, 4, 'the next feed change can still refresh the failed view');
    requests[3].reply(summary(11));
    await turn();
    assert.equal(read.data?.running, 11);
    assert.equal(read.error, null);
  } finally {
    dispose();
    await turn();
  }
});

test('an authorized feed rebase leaves one balance refresh due behind a pending read', async t => {
  const tick = await timerFixture(t);
  const { read, dispose } = createRoot(dispose => ({ read: useView('balance_summary', {}, serialRefresh), dispose }));
  try {
    await turn();
    await tick();
    await rebaseFeed();
    await turn();
    assert.equal(requests.length, 1, 'a cursor rebase does not overlap the active read');
    requests[0].reply(summary(20));
    await turn();
    await tick();
    assert.equal(requests.length, 2, 'the active read cannot cover the new feed cursor');
    requests[1].reply(summary(21));
    await turn();
    assert.equal(read.data?.running, 21);
  } finally {
    dispose();
    await turn();
  }
});

test('switching a view key keeps the new result and rereads a dirty key when revisited', async t => {
  const tick = await timerFixture(t);
  const [selected, select] = createSignal('project-a');
  const { read, dispose } = createRoot(dispose => ({
    read: useView('project_view', () => ({ projectId: selected() }), serialRefresh), dispose,
  }));
  try {
    await turn();
    requests[0].reply(project('Cached project A'));
    await turn();
    await tick();
    await touch('project-a');
    await tick();
    await touch('project-a');
    assert.deepEqual(requests.map(r => r.projectId), ['project-a', 'project-a']);

    select('project-b');
    await turn();
    assert.deepEqual(requests.map(r => r.projectId), ['project-a', 'project-a', 'project-b']);
    requests[2].reply(project('Current project B'));
    await turn();
    requests[1].reply(project('Former project A'));
    await turn();
    await tick();
    assert.deepEqual(requests.map(r => r.projectId), ['project-a', 'project-a', 'project-b'],
      'the former key cannot send its follow-up once unmounted');
    assert.equal(read.data?.description, 'Current project B');

    select('project-a');
    await turn();
    await tick();
    assert.deepEqual(requests.map(r => r.projectId), ['project-a', 'project-a', 'project-b', 'project-a'],
      'revisiting the dirty key does not reuse the earlier cached result as fresh');
    requests[3].reply(project('Fresh project A'));
    await turn();
    assert.equal(read.data?.description, 'Fresh project A');
  } finally {
    dispose();
    await turn();
  }
});

test('Live stalls coalesces SSE and a preparation deadline behind one slow read', async t => {
  const tick = await timerFixture(t);
  const [now, setNow] = createSignal(Date.now());
  const { read, dispose } = createRoot(dispose => ({
    read: useLiveStalls(() => ({ projectIds: ['fleet'] }), now), dispose,
  }));
  const displayed = () => read.data?.stalls[0]?.taskId;
  const deadline = Date.now() + 1_000;
  try {
    await turn();
    assert.equal(requests.length, 1);
    requests[0].reply(stallSnapshot('cached', deadline));
    await turn();
    assert.equal(displayed(), 'cached');

    await touchStalls();
    assert.equal(requests.length, 2, 'first SSE burst refreshes the cached data');
    await touchStalls();
    await tick(1_000);
    setNow(Date.now());
    await turn();
    await touchStalls();
    assert.equal(requests.length, 2, 'SSE and the preparation deadline cannot overlap the pending read');
    assert.equal(displayed(), 'cached', 'the last scoped rows remain visible');
    assert.equal(read.stale, true, 'the deadline requires a current result');

    requests[1].reply(stallSnapshot('earlier-read', deadline));
    await turn();
    assert.equal(requests.length, 3, 'all invalidations cause a single trailing read with no quiet window');
    assert.equal(read.stale, true, 'the earlier response cannot validate a later deadline');
    requests[2].reply(stallSnapshot('current'));
    await turn();
    assert.equal(displayed(), 'current');
    assert.equal(read.stale, false);
    await tick(8_000);
    setNow(Date.now());
    await turn();
    assert.equal(requests.length, 3, 'a settled result does not cause another timer read');
  } finally {
    dispose();
    for (const request of requests) request.reply(stallSnapshot('drained'));
    await turn();
  }
});

test('Live stalls changing scope never restores the response from an abandoned scope', async t => {
  const tick = await timerFixture(t);
  const [projectId, select] = createSignal('project-a');
  const [now, setNow] = createSignal(Date.now());
  const { read, dispose } = createRoot(dispose => ({
    read: useLiveStalls(() => ({ projectIds: [projectId()] }), now), dispose,
  }));
  const displayed = () => read.data?.stalls[0]?.taskId;
  const deadline = Date.now() + 1_000;
  try {
    await turn();
    requests[0].reply(stallSnapshot('cached-a', deadline));
    await turn();
    await touchStalls();
    await tick(1_000);
    setNow(Date.now());
    await turn();
    await touchStalls();
    assert.deepEqual(requests.map(r => r.projectId), ['project-a', 'project-a']);

    select('project-b');
    await turn();
    assert.deepEqual(requests.map(r => r.projectId), ['project-a', 'project-a', 'project-b']);
    assert.equal(displayed(), undefined, 'the old scope cannot populate a new scope');
    requests[2].reply(stallSnapshot('current-b'));
    await turn();
    requests[1].reply(stallSnapshot('abandoned-a'));
    await turn();
    assert.equal(displayed(), 'current-b');
    assert.equal(requests.length, 3, 'an unmounted scope cannot send its trailing read');

    select('project-a');
    await turn();
    assert.deepEqual(requests.map(r => r.projectId), ['project-a', 'project-a', 'project-b', 'project-a']);
    assert.equal(displayed(), 'cached-a', 'the abandoned response cannot replace the scoped cache');
    assert.equal(read.stale, true);
    requests[3].reply(stallSnapshot('current-a'));
    await turn();
    assert.equal(displayed(), 'current-a');
    assert.equal(read.stale, false);
    assert.equal(requests.length, 4);
  } finally {
    dispose();
    for (const request of requests) request.reply(stallSnapshot('drained'));
    await turn();
  }
});

test('Live stalls keeps each scope in its request while access validation delays dispatch', async t => {
  await timerFixture(t);
  const identity = Promise.withResolvers<typeof fixtureIdentity>();
  registerAccessValidator(() => identity.promise);
  invalidateAccess('fixture scope switch');
  const accessReady = ensureAccessGeneration();
  const [projectId, select] = createSignal('project-a');
  const { read, dispose } = createRoot(dispose => ({
    read: useLiveStalls(() => ({ projectIds: [projectId()] }), () => Date.now()), dispose,
  }));
  const displayed = () => read.data?.stalls[0]?.taskId;
  try {
    await turn();
    select('project-b');
    await turn();
    assert.equal(requests.length, 0, 'both reads must wait for access before fetch');

    identity.resolve(fixtureIdentity);
    await turn();
    TestStream.current.emit('ready', { cursor: seq });
    await accessReady;
    await turn();
    assert.equal(requests.length, 2, 'the two scoped reads have started and neither has answered');

    select('project-a');
    await turn();
    const scopes = requests.map(r => r.projectId);
    // A server builds each reply for the scope it actually received, not the scope associated with the local flight.
    requests[1].reply(stallSnapshot('reply-' + requests[1].projectId));
    await turn();
    assert.equal(displayed(), undefined, 'the second reply must not populate the active first scope');
    requests[0].reply(stallSnapshot('reply-' + requests[0].projectId));
    await turn();
    assert.deepEqual({ scopes, activeTask: displayed() }, {
      scopes: ['project-a', 'project-b'], activeTask: 'reply-project-a',
    });
  } finally {
    dispose();
    identity.resolve(fixtureIdentity);
    await turn();
    TestStream.current.emit('ready', { cursor: seq });
    await accessReady;
    registerAccessValidator(async () => fixtureIdentity);
    for (const request of requests) request.reply(stallSnapshot('drained'));
    await turn();
  }
});

test('a pending Live stalls refresh waits while hidden and a failed follow-up does not loop', async t => {
  const tick = await timerFixture(t);
  const { read, dispose } = createRoot(dispose => ({
    read: useLiveStalls(() => ({ projectIds: ['fleet'] }), () => Date.now()), dispose,
  }));
  try {
    await turn();
    requests[0].reply(stallSnapshot('cached'));
    await turn();
    await touchStalls();
    await touchStalls();
    show(false);
    requests[1].reply({ message: 'Fixture failure' }, 500);
    await turn();
    assert.equal(requests.length, 2, 'hidden tab does not start the pending read');
    assert.equal(read.data?.stalls[0]?.taskId, 'cached');
    assert.ok(read.error);

    show(true);
    await turn();
    assert.equal(requests.length, 3, 'visibility releases the pending read once');
    requests[2].reply({ message: 'Fixture follow-up failure' }, 500);
    await tick(8_000);
    assert.equal(requests.length, 3, 'failure alone does not queue another refresh');

    await touchStalls();
    assert.equal(requests.length, 4, 'new evidence can still trigger a read');
    requests[3].reply(stallSnapshot('current'));
    await turn();
    assert.equal(read.data?.stalls[0]?.taskId, 'current');
    assert.equal(read.error, null);
  } finally {
    dispose();
    for (const request of requests) request.reply(stallSnapshot('drained'));
    await turn();
  }
});
