import assert from 'node:assert/strict';
import { test } from 'node:test';
import { build } from 'esbuild';
// @ts-expect-error ESM helper module
import { solidEsbuildPlugin } from '../../packages/ui/scripts/solid-esbuild.mjs';
import type { HostUpdateEntry } from '../../contracts/generated/ops.ts';
import type { Page } from '../../packages/ui/src/infinite.tsx';

const bundle = await build({
  stdin: {
    contents: `
      export { createRoot, createSignal, flush } from 'solid-js';
      export { createPages } from './packages/ui/src/infinite.tsx';
      export { createListEnd } from './packages/ui/src/list-end.ts';
      export { updateRows } from './app/src/views/host-updates.tsx';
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
const { createRoot, createSignal, flush, createPages, createListEnd, updateRows } =
  await import('data:text/javascript;base64,' + Buffer.from(bundle.outputFiles[0].text).toString('base64')) as
  Pick<typeof import('solid-js'), 'createRoot' | 'createSignal' | 'flush'> &
  Pick<typeof import('../../packages/ui/src/infinite.tsx'), 'createPages'> &
  typeof import('../../packages/ui/src/list-end.ts') &
  Pick<typeof import('../../app/src/views/host-updates.tsx'), 'updateRows'>;

function quietPage(seq: number): Page<HostUpdateEntry, number> {
  return {
    rows: [{
      seq, version: `1.0.${seq}`, state: 'ok', at: '2026-12-01T00:00:00Z',
      components: [{ component: 'tool/example', version: '1' }], brought: [],
    }],
    next: seq > 1 ? seq - 1 : null,
  };
}

test('a folded Host Updates list stops after two automatic requests and can resume', async t => {
  const calls: number[] = [];
  const pending: (() => void)[] = [];
  const { pages, end } = createRoot(dispose => {
    t.after(dispose);
    const pages = createPages({
      first: () => quietPage(10),
      fetch: cursor => new Promise(resolve => {
        calls.push(cursor);
        pending.push(() => resolve(quietPage(cursor)));
      }),
      key: row => String(row.seq),
    });
    return { pages, end: createListEnd(() => pages) };
  });
  const finishPage = async () => {
    const finish = pending.shift();
    assert.ok(finish);
    finish();
    await Promise.resolve();
    flush();
  };
  assert.equal(updateRows(pages.rows).length, 1);
  end.intersect(true);
  flush();
  assert.deepEqual(calls, [9]);
  assert.equal(end.showMore(), false);
  await finishPage();
  await finishPage();
  assert.deepEqual(calls, [9, 8]);
  assert.deepEqual(updateRows(pages.rows).map(row => row.n), [3]);
  assert.equal(pages.loading, false);
  assert.equal(end.showMore(), true);
  end.intersect(true);
  flush();
  assert.deepEqual(calls, [9, 8], 'an intersecting notification does not renew the allowance');

  end.loadMore();
  flush();
  assert.deepEqual(calls, [9, 8, 7]);
  assert.equal(end.showMore(), true, 'the focused button stays mounted during the manual load');
  await finishPage();
  await finishPage();
  await finishPage();
  assert.deepEqual(calls, [9, 8, 7, 6, 5]);
  assert.deepEqual(updateRows(pages.rows).map(row => row.n), [6]);
  assert.equal(end.showMore(), true);

  end.intersect(false);
  flush();
  assert.equal(end.showMore(), false);
  end.intersect(true);
  flush();
  await finishPage();
  await finishPage();
  assert.deepEqual(calls, [9, 8, 7, 6, 5, 4, 3]);
  assert.equal(end.showMore(), true);

  end.loadMore();
  flush();
  await finishPage();
  await finishPage();
  assert.deepEqual(calls, [9, 8, 7, 6, 5, 4, 3, 2, 1]);
  assert.equal(pages.done, true);
  assert.equal(end.showMore(), false);
});

test('cursor pages stop on a repeated cursor or a page that adds no row keys', async t => {
  const cases = [
    { name: 'same cursor, new row', replies: [{ rows: ['older'], next: 1 }], rows: ['first', 'older'] },
    { name: 'cursor cycle', replies: [{ rows: ['older'], next: 2 }, { rows: ['oldest'], next: 1 }], rows: ['first', 'older', 'oldest'] },
    { name: 'advancing cursor, duplicate rows', replies: [{ rows: ['first', 'first'], next: 2 }], rows: ['first'] },
    { name: 'advancing cursor, empty page', replies: [{ rows: [], next: 2 }], rows: ['first'] },
  ];
  for (const entry of cases) await t.test(entry.name, async t => {
    const calls: number[] = [];
    const { pages, setFilter } = createRoot(dispose => {
      t.after(dispose);
      const [filter, setFilter] = createSignal(0);
      const pages = createPages({
        first: () => ({ rows: ['first'], next: 1 }),
        fetch: async cursor => {
          calls.push(cursor);
          return entry.replies[cursor - 1];
        },
        key: row => row,
        reset: filter,
      });
      return { pages, setFilter };
    });
    flush();
    for (const _reply of entry.replies) {
      pages.more();
      await Promise.resolve();
      flush();
    }
    assert.equal(pages.done, true);
    assert.deepEqual(pages.rows, entry.rows);
    pages.more();
    assert.deepEqual(calls, entry.replies.map((_, i) => i + 1));
    setFilter(1);
    flush();
    assert.equal(pages.done, false);
    assert.deepEqual(pages.rows, ['first']);
    pages.more();
    assert.equal(calls.at(-1), 1);
    await Promise.resolve();
    flush();
  });
});
