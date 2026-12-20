import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { build } from 'esbuild';
// @ts-expect-error ESM helper module
import { solidEsbuildPlugin } from '../../packages/ui/scripts/solid-esbuild.mjs';

const pages = ['live', 'hosts', 'runners'] as const;
type Page = typeof pages[number];
type Reader = () => ReturnType<typeof import('../../app/src/store.ts').useOp<'executions_runners'>>;
type Mounted = { read: ReturnType<Reader>; dispose: () => void };

// Exercise each page's actual Store call without rendering unrelated controls.
const pageCalls = pages.map(page => {
  const source = readFileSync(new URL(`../../app/src/views/${page}.tsx`, import.meta.url), 'utf8');
  const calls = [...source.matchAll(/(useOp\('executions_runners',\s*\{\},\s*\{[^}]*\}\));/g)];
  assert.equal(calls.length, 1, `${page} mounts the runners read once`);
  return `${page}: () => ${calls[0][1]}`;
});
const bundle = await build({
  stdin: {
    contents: `
      export { createRoot, flush } from 'solid-js';
      export { registerAccessValidator, ensureAccessGeneration } from './app/src/access.ts';
      export { startFeed, stopFeed } from './app/src/feed.ts';
      import { useOp } from './app/src/store.ts';
      export const readers = { ${pageCalls.join(', ')} };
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
const { createRoot, flush, registerAccessValidator, ensureAccessGeneration, startFeed, stopFeed, readers } =
  await import('data:text/javascript;base64,' + Buffer.from(bundle.outputFiles[0].text).toString('base64')) as
  Pick<typeof import('solid-js'), 'createRoot' | 'flush'> &
  Pick<typeof import('../../app/src/access.ts'), 'registerAccessValidator' | 'ensureAccessGeneration'> &
  Pick<typeof import('../../app/src/feed.ts'), 'startFeed' | 'stopFeed'> &
  { readers: Record<Page, Reader> };

class TestStream extends EventTarget {
  static current: TestStream;
  constructor(_url: string) {
    super();
    TestStream.current = this;
  }
  close() {}
}

const turn = async () => {
  flush();
  await new Promise<void>(resolve => setImmediate(resolve));
  flush();
};
const reply = (data: object, status = 200) => new Response(JSON.stringify(data), {
  status, headers: { 'content-type': 'application/json' },
});

test('a 125-second runners read coalesces polls and reload across page changes', async t => {
  const globals = globalThis as Record<string, unknown>;
  const saved = { fetch: globals.fetch, document: globals.document, EventSource: globals.EventSource };
  const requests: { startedAt: number; settle: (serverNow: number, status?: number) => void }[] = [];
  const document = Object.assign(new EventTarget(), { visibilityState: 'visible' });
  let active = 0;
  let peak = 0;
  Object.assign(globals, {
    document,
    EventSource: TestStream,
    fetch: async (url: string) => {
      if (url.endsWith('/changes_since')) return reply({ cursor: 1, changes: [] });
      assert.match(url, /\/executions_runners$/);
      active++;
      peak = Math.max(peak, active);
      return await new Promise<Response>(resolve => requests.push({
        startedAt: Date.now(),
        settle: (serverNow, status) => {
          active--;
          resolve(reply({ serverNow, runs: [], spend: [] }, status));
        },
      }));
    },
  });

  let mounted: Mounted | undefined;
  function mount(page: Page): Mounted {
    mounted?.dispose();
    return createRoot(dispose => ({ read: readers[page](), dispose }));
  }
  t.after(async () => {
    mounted?.dispose();
    stopFeed();
    Object.assign(globals, saved);
    t.mock.timers.reset();
    await turn();
  });

  registerAccessValidator(async () => ({ identityKey: 'fixture@unit.test', grantsVersion: 'one' }));
  startFeed();
  const gate = ensureAccessGeneration();
  await turn();
  TestStream.current.dispatchEvent(new MessageEvent('ready', { data: JSON.stringify({ cursor: 1 }) }));
  await gate;

  t.mock.timers.enable({ apis: ['Date', 'setInterval'], now: 10_000 });
  const tick = async (ms: number) => { t.mock.timers.tick(ms); await turn(); };
  const poll = 15_000;
  mounted = mount('live');
  await turn();
  assert.equal(requests.length, 1);
  requests[0].settle(1);
  await turn();
  assert.equal(mounted.read.data?.serverNow, 1);

  await tick(poll);
  assert.equal(requests.length, 2, 'the 15-second poll starts a refresh');
  const slow = requests[1];
  for (const page of pages) {
    if (page !== 'live') {
      mounted = mount(page);
      await turn();
      assert.equal(mounted.read.data?.serverNow, 1, 'the next page has the last successful data');
    }
    await tick(poll);
    await tick(poll);
    assert.equal(requests.length, 2, `${page} shares the active refresh instead of submitting another poll`);
  }
  mounted.read.reload();
  await turn();
  assert.equal(requests.length, 2, 'an explicit reload shares the queue while polling is pending');
  await tick(poll);
  await tick(poll);
  await tick(5_000);
  assert.equal(Date.now() - slow.startedAt, 125_000);
  assert.equal(requests.length, 2);
  assert.equal(peak, 1);

  slow.settle(2);
  await turn();
  assert.equal(requests.length, 3, 'the missed ticks and explicit reload produce one follow-up');
  requests[2].settle(3);
  await turn();
  assert.equal(mounted.read.data?.serverNow, 3);
  assert.equal(requests.length, 3);
  assert.equal(peak, 1);

  mounted.read.reload();
  await turn();
  assert.equal(requests.length, 4, 'the Runners retry reads immediately while idle');
  await tick(poll - 5_000);
  assert.equal(requests.length, 4, 'the next poll waits for that retry');
  requests[3].settle(0, 503);
  await turn();
  assert.equal(mounted.read.status, 503);
  assert.equal(mounted.read.data?.serverNow, 3, 'a failed retry retains the last successful read');
  assert.equal(requests.length, 5, 'a failed retry also releases one queued poll');
  requests[4].settle(5);
  await turn();
  assert.equal(mounted.read.data?.serverNow, 5);
  assert.equal(mounted.read.error, null);

  document.visibilityState = 'hidden';
  document.dispatchEvent(new Event('visibilitychange'));
  await tick(poll);
  await tick(poll);
  assert.equal(requests.length, 5, 'polling pauses when the tab is hidden');
  document.visibilityState = 'visible';
  document.dispatchEvent(new Event('visibilitychange'));
  await tick(poll);
  assert.equal(requests.length, 6, 'polling resumes on the ordinary cadence');
  requests[5].settle(6);
  await turn();
  await tick(poll - 1);
  assert.equal(requests.length, 6);
  await tick(1);
  assert.equal(requests.length, 7, 'fast reads keep the 15-second cadence');
  requests[6].settle(7);
  await turn();
  assert.equal(mounted.read.data?.serverNow, 7);
  assert.equal(peak, 1);
});
