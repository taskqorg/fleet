import assert from 'node:assert/strict';
import { test } from 'node:test';
import { hostHistoryPoints, hostHistoryValue } from '../../app/src/views/host-history.ts';

test('host history preserves heartbeat gaps, absent metrics and measured zero', () => {
  const to = Date.parse('2026-12-03T12:00:00Z');
  const at = (minutes: number) => new Date(to + minutes * 60_000).toISOString();
  const points = [
    { at: at(-7), swapInPages: 0, load1: 6, cpus: 4, memFree: 10, memTotal: 40 },
    { at: at(-6), swapOutPages: 0 },
    { at: at(-5), swapInPages: 24 },
    { at: at(-2), swapInPages: 12 },
  ];
  assert.deepEqual(hostHistoryPoints(points, p => p.swapInPages), [
    { at: Date.parse(at(-7)), end: Date.parse(at(-6)), v: 0 },
    { at: Date.parse(at(-5)), end: Date.parse(at(-4)), v: 24 },
    { at: Date.parse(at(-2)), end: Date.parse(at(-1)), v: 12 },
  ]);
  assert.equal(hostHistoryValue.load(points[0]), 150);
  assert.equal(hostHistoryValue.ram(points[0]), 75);
  assert.equal(hostHistoryValue.swap({ at: at(-1), swapUsed: 0, swapTotal: 8 }), 0);
  assert.equal(hostHistoryValue.swap({ at: at(-1), swapUsed: 0, swapTotal: 0 }), undefined);
});
