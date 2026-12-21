import assert from 'node:assert/strict';
import { test } from 'node:test';
import { currentLiveDisk, hostDiskLow, liveBuckets } from '../../app/src/live-history.ts';

test('live history distinguishes empty, missing, truncated and measured-zero buckets', () => {
  const timestamp = (x: {at: number}) => x.at;
  const value = (x: {value: number | null}) => x.value;
  const expect = [
    {label: 'no operation response', items: null, capped: false, tail: [null, null, null]},
    {label: 'complete empty read', items: [], capped: false, tail: [0, 0, 0]},
    {label: 'capped empty buckets', items: [], capped: true, tail: [null, null, null]},
    {label: 'missing current data does not erase earlier observations',
      items: [{at: 95, value: 4}, {at: 115, value: null}], capped: false, tail: [4, 0, null]},
    {label: 'a reported zero stays measured',
      items: [{at: 105, value: null}, {at: 115, value: 0}], capped: false, tail: [0, null, 0]},
    {label: 'observed partial totals stay visible',
      items: [{at: 95, value: 6}, {at: 96, value: null}, {at: 115, value: 0}], capped: true, tail: [6, null, null]},
  ];
  for (const row of expect) {
    assert.deepEqual(liveBuckets(row.items, 120, 10, timestamp, value, row.capped).slice(-3), row.tail, row.label);
  }
});

test('disk Now uses the newest fresh pair and never combines sources', () => {
  const cases = [
    {label: 'newer poll', read: [{at: 299_000, free: 50, total: 100}, {at: 250_000, free: 10, total: 50}], want: {free: 50, total: 100}},
    {label: 'newer inventory', read: [{at: 250_000, free: 50, total: 100}, {at: 299_000, free: 10, total: 50}], want: {free: 10, total: 50}},
    {label: 'stale inventory', read: [{at: 299_000, free: 50, total: 100}, {at: 100_000, free: 10, total: 50}], want: {free: 50, total: 100}},
    {label: 'free-only poll and stale capacity', read: [{at: 299_000, free: 50}, {at: 100_000, free: 10, total: 50}], want: {free: 50}},
    {label: 'invalid pair and confirmed zero', read: [{at: 299_000, free: 0, total: 0}], want: {free: 0}},
    {label: 'no samples', read: [], want: {free: undefined}},
  ];
  for (const row of cases) assert.deepEqual(currentLiveDisk(300_000, ...row.read), row.want, row.label);
});

test('hostDiskLow mirrors the placement floor', () => {
  assert.equal(hostDiskLow(92e9, 2e12), true); // 4.6% free
  assert.equal(hostDiskLow(29e9, 100e9), true);
  assert.equal(hostDiskLow(500e9, 2e12), false);
  assert.equal(hostDiskLow(undefined, 2e12), false);
});
