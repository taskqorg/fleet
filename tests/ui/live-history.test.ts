import assert from 'node:assert/strict';
import { test } from 'node:test';
import type { HostRow } from '../../contracts/generated/ops.ts';
import { currentLiveDisk, hostDiskLow, liveBuckets, liveIntake } from '../../app/src/live-history.ts';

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

// Requirement: T-FLT-1232 the Live intake shows the disk refusal placement applies (review F5).
// Risk: Windows read "Available" while every start there was refused for low disk.
test('Live intake shows the low-disk refusal of the placement poll sample', () => {
  const serverNow = 1_000_000;
  const host = (intake: string, load: Partial<NonNullable<HostRow['load']>>) => ({
    id: 'windows', lastSeenAt: serverNow, intake, executes: true, problems: [], running: 0, slotLimit: 4,
    load: {at: serverNow - 100, ...load},
  }) as unknown as HostRow;
  const low = {diskFree: 92e9, diskTotal: 2e12, diskSampleAt: serverNow - 100};
  const cases: [string, HostRow, number, string][] = [
    ['available host under the floor', host('in', low), serverNow, 'Refused: low disk'],
    ['reserve host under the floor', host('spare', low), serverNow, 'Refused: low disk'],
    ['paused host stays paused', host('out', low), serverNow, 'Paused'],
    ['sample 100 ms before server now, read at the arrival of the reply', host('in', low), serverNow - 100, 'Refused: low disk'],
    ['stale sample', host('in', low), serverNow + 130_000, 'Available'],
    ['enough free space', host('in', {...low, diskFree: 500e9}), serverNow, 'Available'],
    ['reserve with enough space', host('spare', {...low, diskFree: 500e9}), serverNow, 'Reserve'],
  ];
  for (const [label, h, now, want] of cases) assert.equal(liveIntake(h, true, now).text, want, label);
});

// Requirement: T-FLT-1233 review finding 1. A full host works as intended: it reads Full (attention), never "Refuses
// starts" (danger); only a host the server marks refuses_starts for a fault does (OR-56).
test('Live intake: a full host is Full, a faulting host refuses starts', () => {
  const host = (running: number, problems: HostRow['problems']) => ({
    id: 'mac', lastSeenAt: 1, intake: 'in', executes: true, problems, running, slotLimit: 8,
  }) as unknown as HostRow;
  assert.deepEqual(liveIntake(host(8, []), true, 1), {text: 'Full', tone: 'attention'});
  assert.deepEqual(liveIntake(host(2, [{kind: 'refuses_starts', detail: 'mac is missing claude'} as HostRow['problems'][number]]), true, 1), {text: 'Refuses starts', tone: 'danger'});
});
