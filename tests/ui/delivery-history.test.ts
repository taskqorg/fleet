import assert from 'node:assert/strict';
import { test } from 'node:test';
import { build } from 'esbuild';
// @ts-expect-error ESM helper module
import { solidEsbuildPlugin } from '../../packages/ui/scripts/solid-esbuild.mjs';
import type { HistoryPr } from '../../app/src/views/delivery-model.tsx';

const bundle = await build({
  stdin: {
    contents: "export { bucketsOf, fromHistory, totalMark } from './app/src/views/delivery-model.tsx';",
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
const { bucketsOf, fromHistory, totalMark } = await import('data:text/javascript;base64,' + Buffer.from(bundle.outputFiles[0].text).toString('base64')) as typeof import('../../app/src/views/delivery-model.tsx');

test('unknown delivery timing stays merged and is counted as unmeasured (delivery health; risk: gaps appear as installs in progress)', () => {
  const merged = '2026-11-26T08:00:00Z', released = '2026-11-26T08:01:00Z';
  const observed = '2026-11-26T08:02:00Z', installsFrom = '2026-11-24T00:00:00Z';
  const pr: HistoryPr = {
    number: 1, title: 'Example', url: 'https://example.test/pull/1', opened: merged, merged, released,
    headSha: '1'.repeat(40), mergeSha: '2'.repeat(40),
    durations: {}, installed: {}, queueRuns: 0, queueRemovals: 0, flakes: 0,
  };
  const bucket = bucketsOf('24h', Date.parse(observed)).at(-1)!;
  for (const release of ['v1.2.3', 'ui-1.2.2-v1.2.3']) {
    const pending = { ...pr, release };
    const unknown = { ...pending, timingUnknown: true };
    const installed = release.startsWith('ui-') ? { uiOnSite: observed } : { installed: { coordinator: observed } };
    const measured = { ...pending, ...installed, durations: { total: 120_000 } };
    assert.equal(fromHistory(pending, installsFrom).stage, 'installing');
    assert.equal(fromHistory(unknown, installsFrom).stage, 'merged');
    assert.equal(fromHistory({ ...unknown, ...installed }, installsFrom).stage, 'installed');
    assert.equal(totalMark([pending], bucket, Date.parse(installsFrom)).missing, 'not installed yet');
    assert.equal(totalMark([unknown], bucket, Date.parse(installsFrom)).missing, 'delivery timing unknown');
    assert.equal(totalMark([measured, pending, unknown], bucket, Date.parse(installsFrom)).some, '1 of 2 measured');
  }
});
