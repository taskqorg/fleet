// A slow balance_summary must stay single-flight while the feed marks it dirty.
import assert from 'node:assert/strict';
import { after, test, type TestContext } from 'node:test';
import { build } from 'esbuild';
// @ts-expect-error ESM helper module
import { solidEsbuildPlugin } from '../../packages/ui/scripts/solid-esbuild.mjs';

const bundle = await build({
  stdin: {
    contents: `
      export { createRoot, createSignal, flush } from 'solid-js';
      export { registerAccessValidator, ensureAccessGeneration } from './app/src/access.ts';
      export { startFeed, stopFeed, rebaseFeed } from './app/src/feed.ts';
      export { useView } from './app/src/store.ts';
      export { clearAll } from './app/src/offline.ts';
    `,
    resolveDir: process.cwd(),
  },
  bundle: true,
  write: false,
  platform: 'node',
  format: 'esm',
  conditions: ['solid', 'browser'],
  plugins: [solidEsbuildPlugin()],
});
const { createRoot, createSignal, flush, registerAccessValidator, ensureAccessGeneration, startFeed, stopFeed, rebaseFeed, useView, clearAll } =
  await import('data:text/javascript;base64,' + Buffer.from(bundle.outputFiles[0].text).toString('base64')) as
  Pick<typeof import('solid-js'), 'createRoot' | 'createSignal' | 'flush'> &
  Pick<typeof import('../../app/src/access.ts'), 'registerAccessValidator' | 'ensureAccessGeneration'> &
  Pick<typeof import('../../app/src/feed.ts'), 'startFeed' | 'stopFeed' | 'rebaseFeed'> &
  Pick<typeof import('../../app/src/store.ts'), 'useView'> &
  Pick<typeof import('../../app/src/offline.ts'), 'clearAll'>;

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
const clockDocument = Object.assign(new EventTarget(), { visibilityState: 'visible' });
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
    assert.match(url, /\/(balance_summary|project_view)$/);
    const { projectId } = JSON.parse(String(init.body)) as { projectId?: string };
    return await new Promise<Response>(resolve => {
      requests.push({ projectId, reply: (body, status = 200) => resolve(response(body, status)) });
    });
  },
});
const turn = async () => {
  flush();
  await new Promise<void>(resolve => setImmediate(resolve));
  flush();
};
registerAccessValidator(async () => ({ identityKey: 'fixture@unit.test', grantsVersion: 'one' }));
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
