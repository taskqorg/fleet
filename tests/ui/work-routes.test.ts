import assert from 'node:assert/strict';
import { test } from 'node:test';

// Requirement: a standalone record keeps the actual source route and nested list.
// Risk: closing or opening a related record replaces the history entry that owns the source.
test('work routes keep their source over nested hops, replacement and Back', async () => {
  const listeners: (() => void)[] = [];
  const entries = [{ url: new URL('https://fleet.example/questions?q=owner&sort=asked'), state: null as unknown }];
  let position = 0;
  const write = (state: unknown, url?: string) => ({ url: url ? new URL(url, entries[position].url) : entries[position].url, state });
  const mocks = {
    window: { addEventListener: (_: string, listener: () => void) => listeners.push(listener) },
    location: new Proxy({} as URL, { get: (_, key) => Reflect.get(entries[position].url, key) }),
    history: {
      get state() { return entries[position].state; },
      replaceState: (state: unknown, _: string, url?: string) => { entries[position] = write(state, url); },
      pushState(state: unknown, _: string, url: string) { entries.splice(position + 1, entries.length, write(state, url)); position++; },
      back() { position--; listeners.at(-1)!(); },
      forward() { position++; listeners.at(-1)!(); },
    },
    document: { querySelector: () => ({ scrollTop: 0, querySelectorAll: () => [] }) },
    HTMLAnchorElement: class {},
  };
  for (const [key, value] of Object.entries(mocks)) Object.defineProperty(globalThis, key, { configurable: true, value });
  try {
    const { closeWork, navigate, routeFrames, workParent } = await import('../../app/src/router.ts');
    const [source] = routeFrames();
    navigate('/questions/Q-FLT-1');
    const [, question] = routeFrames();
    assert.equal(source.url.peek(), '/questions?q=owner&sort=asked');
    assert.equal(workParent('/home'), '/questions?q=owner&sort=asked');
    navigate('/projects/tasks/T-FLT-1', { retainSource: true });
    const task = routeFrames().at(-1);
    assert.deepEqual(routeFrames().slice(0, -1), [source, question]);
    navigate('/projects/FLT/tasks/T-FLT-1', { replace: true });
    assert.equal(routeFrames().at(-1), task);
    assert.equal(workParent('/home'), '/questions/Q-FLT-1');

    history.back();
    assert.deepEqual(routeFrames(), [source, question]);
    history.forward();
    assert.deepEqual(routeFrames().slice(0, -1), [source, question]);
    closeWork('/home');

    navigate('/conversations/new');
    const start = routeFrames().at(-1);
    navigate('/conversations/C-FLT-1', { replace: true });
    assert.equal(routeFrames().at(-1), start);
    closeWork('/conversations');
    assert.deepEqual(routeFrames(), [source, question]);
    closeWork('/home');
    assert.deepEqual(routeFrames(), [source]);
    assert.equal(location.search, '?q=owner&sort=asked');

    // A new document starts with only its active record. Persisted history remains usable.
    source.selection.value = 'question-2';
    navigate('/questions/Q-FLT-2');
    const reloadModule = '../../app/src/router.ts?work-route-reload';
    const cold = await import(reloadModule) as typeof import('../../app/src/router.ts');
    assert.equal(cold.routeFrames().length, 1);
    assert.equal(cold.workParent('/home'), '/questions?q=owner&sort=asked');
    cold.closeWork('/home');
    const [rebuiltSource] = cold.routeFrames();
    assert.notEqual(rebuiltSource, source);
    assert.equal(rebuiltSource.url.peek(), '/questions?q=owner&sort=asked');
    // The lazy view may mount after routing has restored the source.
    assert.equal(rebuiltSource.selection.peek(), 'question-2');
    assert.equal(rebuiltSource.returning.peek()?.snapshot.selected, 'question-2');

    cold.navigate('/questions/Q-FLT-3');
    history.back();
    cold.navigate('/conversations?group=none');
    const [catalogue] = cold.routeFrames();
    catalogue.selection.value = 'conversation-1';
    cold.navigate('/conversations/C-FLT-1');
    history.back();
    assert.equal(catalogue.returning.peek()?.url, '/conversations?group=none');
    history.back();
    const [previousSource] = cold.routeFrames();
    assert.equal(previousSource, catalogue);
    assert.equal(previousSource.returning.peek()?.url, '/questions?q=owner&sort=asked');
    assert.equal(previousSource.returning.peek()?.snapshot.selected, 'question-2');
  } finally {
    for (const key of Object.keys(mocks)) Reflect.deleteProperty(globalThis, key);
  }
});

test('a return to the top resets a retained scroller', async () => {
  const { capturePane, restorePane } = await import('../../app/src/route-return.ts');
  const list = { className: 'vl', scrollTop: 0, scrollHeight: 1200, clientHeight: 400 };
  const pane = { ...list, className: 'work-route', querySelectorAll: () => [list] };
  const mocks = {
    document: { querySelector: () => pane },
    HTMLAnchorElement: class {},
    MutationObserver: class { observe() {} disconnect() {} },
    addEventListener: () => {},
    removeEventListener: () => {},
  };
  for (const [key, value] of Object.entries(mocks)) Object.defineProperty(globalThis, key, { configurable: true, value });
  try {
    const snapshot = capturePane();
    assert.ok(snapshot);
    list.scrollTop = 480;
    restorePane(pane as unknown as HTMLElement, snapshot)();
    assert.equal(list.scrollTop, 0);
  } finally {
    for (const key of Object.keys(mocks)) Reflect.deleteProperty(globalThis, key);
  }
});
