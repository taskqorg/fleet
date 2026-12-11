// Requirement: hosts_list rereads use quiet (5000 ms) and share the 5 s poll so one open app sends at most ~12 calls/min.
// Risk: change bursts (host/execution/command) fire unthrottled rereads on top of the 5 s poll (~30+ calls/min), or a
// second mounted hosts_list reader omits quiet and bypasses the shared throttle.
import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { join, relative, resolve } from 'node:path';
import { after, test } from 'node:test';
import { build } from 'esbuild';
// @ts-expect-error ESM helper module
import { solidEsbuildPlugin } from '../../packages/ui/scripts/solid-esbuild.mjs';

const bundle = await build({
  stdin: {
    contents: `
      export { createRoot, flush } from 'solid-js';
      export { registerAccessValidator, ensureAccessGeneration } from './app/src/access.ts';
      export { startFeed, stopFeed, feedState } from './app/src/feed.ts';
      export { useOp } from './app/src/store.ts';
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

const { createRoot, flush, registerAccessValidator, ensureAccessGeneration, startFeed, stopFeed, feedState, useOp, clearAll } =
  await import('data:text/javascript;base64,' + Buffer.from(bundle.outputFiles[0].text).toString('base64')) as
  Pick<typeof import('solid-js'), 'createRoot' | 'flush'> &
  Pick<typeof import('../../app/src/access.ts'), 'registerAccessValidator' | 'ensureAccessGeneration'> &
  Pick<typeof import('../../app/src/feed.ts'), 'startFeed' | 'stopFeed' | 'feedState'> &
  Pick<typeof import('../../app/src/store.ts'), 'useOp'> &
  Pick<typeof import('../../app/src/offline.ts'), 'clearAll'>;

class FakeEventSource {
  static latest: FakeEventSource | null = null;
  listeners = new Map<string, Set<(e: { data: string }) => void>>();
  onmessage: ((e: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  closed = false;
  constructor(_url: string) { FakeEventSource.latest = this; }
  addEventListener(type: string, fn: (e: { data: string }) => void) {
    let set = this.listeners.get(type);
    if (!set) this.listeners.set(type, set = new Set());
    set.add(fn);
  }
  emit(type: string, payload: unknown) {
    const ev = { data: JSON.stringify(payload) };
    if (type === 'message') this.onmessage?.(ev);
    for (const fn of this.listeners.get(type) ?? []) fn(ev);
  }
  close() { this.closed = true; }
}

const drain = async () => {
  for (let i = 0; i < 6; i++) await Promise.resolve();
};

let hostCalls = 0;
let seq = 1;
const savedFetch = globalThis.fetch;
const savedEventSource = (globalThis as Record<string, unknown>).EventSource;
const savedRaf = (globalThis as Record<string, unknown>).requestAnimationFrame;
const savedCancelRaf = (globalThis as Record<string, unknown>).cancelAnimationFrame;

(globalThis as Record<string, unknown>).EventSource = FakeEventSource;
(globalThis as Record<string, unknown>).requestAnimationFrame = (cb: (t: number) => void) => { cb(0); return 0; };
(globalThis as Record<string, unknown>).cancelAnimationFrame = () => {};
(globalThis as Record<string, unknown>).fetch = async (url: string) => {
  const name = String(url).split('/api/ops/')[1];
  if (name === 'hosts_list') hostCalls++;
  return new Response(JSON.stringify({ hosts: [], serverNow: Date.now(), staleAfterMs: 60_000 }), {
    status: 200,
    headers: { 'content-type': 'application/json' },
  });
};

registerAccessValidator(async () => ({ identityKey: 'unit@fixture.test', grantsVersion: 'one' }));
startFeed();
const open = ensureAccessGeneration();
await drain();
FakeEventSource.latest!.emit('ready', { cursor: 1 });
await open;

const emitHostTouch = () => {
  FakeEventSource.latest!.emit('message', {
    seq: ++seq,
    kind: 'execution',
    id: 'exec-' + seq,
    op: 'U',
    taskId: null,
    sessionId: null,
    hostId: 'h1',
    touches: ['hosts_list'],
  });
};

test('hosts_list with quiet: 5000 shares the 5 s poll and sends at most 12 calls per minute under change bursts', async t => {
  t.after(() => { t.mock.timers.reset(); });
  await clearAll();
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'] });
  hostCalls = 0;

  const dispose = createRoot(end => {
    // Concurrent mounts from System (hosts.tsx), AccountDetail (accounts.tsx) and ConnectFlow (local-agents.tsx).
    useOp('hosts_list', {}, { every: 5000, quiet: 5000 });
    useOp('hosts_list', {}, { every: 5000, quiet: 5000 });
    useOp('hosts_list', {}, { quiet: 5000 });
    return end;
  });
  try {
    flush();
    await drain();
    assert.equal(hostCalls, 1, 'concurrent mounts share one initial hosts_list read');

    // Minute 1 after mount: 60 changes (1/s) plus two 5 s poll intervals.
    hostCalls = 0;
    for (let s = 1; s <= 60; s++) {
      t.mock.timers.tick(1000);
      await drain();
      emitHostTouch();
      await drain();
    }
    assert.ok(hostCalls >= 11 && hostCalls <= 12, `expected 11-12 hosts_list calls in minute 1, got ${hostCalls}`);

    // Minute 2 steady state: still at most 12 calls/min.
    hostCalls = 0;
    for (let s = 1; s <= 60; s++) {
      t.mock.timers.tick(1000);
      await drain();
      emitHostTouch();
      await drain();
    }
    assert.ok(hostCalls >= 11 && hostCalls <= 12, `expected 11-12 hosts_list calls in minute 2, got ${hostCalls}`);
  } finally {
    dispose();
    flush();
    await drain();
  }
});

test('hosts_list without quiet fires unthrottled rereads on top of the 5 s poll', async t => {
  t.after(() => { t.mock.timers.reset(); });
  await clearAll();
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'] });
  hostCalls = 0;

  const dispose = createRoot(end => {
    useOp('hosts_list', {}, { every: 5000 });
    return end;
  });
  try {
    flush();
    await drain();
    hostCalls = 0;

    // 1 change every 2 s (30 changes/min) plus the 5 s poll.
    for (let s = 1; s <= 60; s++) {
      t.mock.timers.tick(1000);
      await drain();
      if (s % 2 === 0) {
        emitHostTouch();
        await drain();
      }
    }
    assert.ok(hostCalls >= 30, `expected >= 30 unthrottled hosts_list calls/min, got ${hostCalls}`);
  } finally {
    dispose();
    flush();
    await drain();
  }
});

test('alternating routes every 5.5 s keeps the five-second quiet window and stays at most 12 calls/min', async t => {
  t.after(() => { t.mock.timers.reset(); });
  await clearAll();
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'] });
  hostCalls = 0;

  const mountRoute = () => {
    const end = createRoot(dispose => {
      useOp('hosts_list', {}, { every: 5000, quiet: 5000 });
      return dispose;
    });
    flush();
    return end;
  };

  let dispose = mountRoute();
  try {
    await drain();
    assert.equal(hostCalls, 1, 'initial mount sends one read');

    hostCalls = 0;
    let sinceSwitch = 0;
    for (let step = 1; step <= 120; step++) {
      t.mock.timers.tick(500);
      await drain();
      sinceSwitch += 500;
      if (sinceSwitch >= 5500) {
        sinceSwitch = 0;
        dispose();
        flush();
        await drain();
        dispose = mountRoute();
        await drain();
      }
      if (step % 2 === 0) {
        emitHostTouch();
        await drain();
      }
    }
    assert.ok(hostCalls >= 11 && hostCalls <= 12, `expected 11-12 hosts_list calls/min across route switches, got ${hostCalls}`);

    // Repeat while the change stream is reconnecting (not 'live'): remounts still honor the 5 s quiet window.
    feedState.value = 'connecting';
    hostCalls = 0;
    sinceSwitch = 0;
    for (let step = 1; step <= 120; step++) {
      t.mock.timers.tick(500);
      await drain();
      sinceSwitch += 500;
      if (sinceSwitch >= 5500) {
        sinceSwitch = 0;
        dispose();
        flush();
        await drain();
        dispose = mountRoute();
        await drain();
      }
    }
    assert.ok(hostCalls >= 11 && hostCalls <= 12, `expected 11-12 hosts_list calls/min across route switches while reconnecting, got ${hostCalls}`);
  } finally {
    feedState.value = 'live';
    dispose();
    flush();
    await drain();
  }
});

test('a queued hosts_list reread does not fire while the tab is hidden and flushes once visible again', async t => {
  const savedDocument = (globalThis as Record<string, unknown>).document;
  const listeners = new Map<string, Set<() => void>>();
  let visibilityState: 'visible' | 'hidden' = 'visible';
  (globalThis as Record<string, unknown>).document = {
    get visibilityState() { return visibilityState; },
    addEventListener(type: string, fn: () => void) {
      let set = listeners.get(type);
      if (!set) listeners.set(type, set = new Set());
      set.add(fn);
    },
    defaultView: { addEventListener() {} },
  };
  t.after(() => {
    t.mock.timers.reset();
    (globalThis as Record<string, unknown>).document = savedDocument;
  });
  await clearAll();
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'] });
  hostCalls = 0;

  const dispose = createRoot(end => {
    useOp('hosts_list', {}, { every: 5000, quiet: 5000 });
    return end;
  });
  try {
    flush();
    await drain();
    assert.equal(hostCalls, 1);

    // Queue a throttled reread inside the 5000 ms quiet window, then hide the tab before it expires.
    t.mock.timers.tick(1000);
    await drain();
    emitHostTouch();
    await drain();
    assert.equal(hostCalls, 1, 'reread is queued until the quiet window elapses');

    visibilityState = 'hidden';
    for (const fn of listeners.get('visibilitychange') ?? []) fn();
    t.mock.timers.tick(15_000);
    await drain();
    assert.equal(hostCalls, 1, 'queued reread and poll do not fire while hidden');

    visibilityState = 'visible';
    for (const fn of listeners.get('visibilitychange') ?? []) fn();
    await drain();
    assert.equal(hostCalls, 2, 'deferred reread flushes once when the tab becomes visible');
  } finally {
    dispose();
    flush();
    await drain();
  }
});

after(() => {
  stopFeed();
  globalThis.fetch = savedFetch;
  (globalThis as Record<string, unknown>).EventSource = savedEventSource;
  (globalThis as Record<string, unknown>).requestAnimationFrame = savedRaf;
  (globalThis as Record<string, unknown>).cancelAnimationFrame = savedCancelRaf;
});

function callExpressionAt(text: string, start: number): string {
  let depth = 0;
  for (let i = start; i < text.length; i++) {
    if (text[i] === '(') depth++;
    else if (text[i] === ')' && --depth === 0) return text.slice(start, i + 1);
  }
  return text.slice(start);
}

test('every hosts_list useOp caller in app/src sets quiet >= 5000', () => {
  const root = resolve(import.meta.dirname, '../..');
  const walk = (dir: string): string[] => {
    const out: string[] = [];
    for (const ent of readdirSync(dir, { withFileTypes: true })) {
      const abs = join(dir, ent.name);
      if (ent.isDirectory()) out.push(...walk(abs));
      else if (/\.(ts|tsx)$/.test(ent.name)) out.push(abs);
    }
    return out;
  };
  const calls: string[] = [];
  const missing: string[] = [];
  for (const file of walk(join(root, 'app/src'))) {
    const text = readFileSync(file, 'utf8');
    for (const match of text.matchAll(/useOp\(\s*['"]hosts_list['"]\s*,/g)) {
      const expr = callExpressionAt(text, match.index!);
      const rel = relative(root, file);
      calls.push(`${rel}: ${expr}`);
      const quiet = expr.match(/quiet\s*:\s*([0-9_]+)/);
      if (!quiet || Number(quiet[1].replaceAll('_', '')) < 5000) {
        missing.push(`${rel}: ${expr}`);
      }
    }
  }
  assert.ok(calls.length > 0, 'expected at least one hosts_list useOp caller in app/src');
  assert.deepEqual(missing, [], `hosts_list callers without quiet >= 5000: ${missing.join('; ')}`);
});
