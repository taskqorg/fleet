import { test } from 'node:test';
import assert from 'node:assert/strict';
import { groupStalls, liveStallReason } from '../../app/src/live-stall.ts';
import type { WorkStallRow } from '../../contracts/generated/ops.ts';

// T-FLT-1122: Live (normal and wall rows share it) names the offline host and its last-seen time.
test('a host-offline stall shows its reason, not the generic label', () => {
  const reason = 'Host offline · Host owner-mac offline, last seen 2026-12-16 00:51 UTC';
  assert.equal(liveStallReason({ kind: 'host_offline', reason }), reason);
  assert.equal(liveStallReason({ kind: 'question', reason }), 'Answer overdue');
});

// T-FLT-1233: an unknown kind keeps the server's real reason, never "Task stalled".
test('an unknown stall kind keeps the server reason', () => {
  assert.equal(liveStallReason({ kind: 'running', reason: 'The run waits: quota' }), 'The run waits: quota');
  assert.equal(liveStallReason({ kind: 'running', reason: '' }), 'Stalled, cause not recorded');
});

const row = (taskId: string, cause: WorkStallRow['cause'], since: number, reason = 'x', kind: string = cause): WorkStallRow => ({ taskId, title: taskId, reason, since, kind, cause });

test('stalls group once per cause, the oldest cause first, tasks oldest first', () => {
  const groups = groupStalls([
    row('a', 'idle', 30), row('b', 'start_refused', 20, 'No host assigned · Eligible hosts are overloaded · Host refusals: mac: overloaded · pds: no Claude'),
    row('c', 'idle', 10), row('d', 'start_refused', 40, 'No host assigned · Eligible hosts are overloaded · Host refusals: mac: overloaded · pds: no Claude'),
    row('e', 'other', 5, 'Odd reason', 'future_kind'), row('f', 'other', 6, 'Another reason', 'other_kind'),
  ]);
  assert.deepEqual(groups.map(g => [g.cause.text, g.rows.map(r => r.taskId)]), [
    ['Odd reason', ['e']], ['Another reason', ['f']], ['No recent activity', ['c', 'a']], ['Starts refused', ['b', 'd']],
  ]);
  // The server's main reason stays beside the cause; the per-host refusals sit apart, behind the disclosure.
  assert.deepEqual(groups[3].reasons, ['No host assigned · Eligible hosts are overloaded']);
  assert.deepEqual(groups[3].refusals, ['mac: overloaded', 'pds: no Claude']);
});

// A row restored from a snapshot saved before `cause` existed still groups, under the server's reason.
test('a stall without a cause does not crash grouping', () => {
  const old = { taskId: 'a', title: 'a', reason: 'Old reason', since: 1, kind: 'idle' } as unknown as WorkStallRow;
  assert.equal(groupStalls([old])[0].cause.text, 'Old reason');
});

// A start gated before placement is its own cause, named for what it waits on, amber when a person decides; it never
// reads "Starts refused" nor lists host refusals, even when the server appended the candidates' skips to its reason.
test('a gated start is not a host refusal', () => {
  const appendix = ' · Host refusals: mac: no claude subscription applies';
  const groups = groupStalls([
    row('p', 'start_permission', 1, 'No host assigned · Waiting for permission to start' + appendix),
    row('a', 'start_access', 2, 'No host assigned · site-agents has no claude subscription in fleet' + appendix),
    row('g', 'start_pending', 3, 'No host assigned · Waiting for a coordinator that can prepare checkout origin verification'),
  ]);
  assert.deepEqual(groups.map(g => [g.cause.text, g.cause.tone, g.refusals.length]), [
    ['Starts wait for permission', 'attention', 0], ['Starts wait for access', 'danger', 0], ['Starts wait for a prerequisite', 'attention', 0],
  ]);
  assert.deepEqual(groups[0].reasons, ['No host assigned · Waiting for permission to start']);
});

// The main reason (a quota reset time) is kept for each refused start beside the host refusals.
test('a refused start keeps its main reason beside the refusals', () => {
  const quota = 'Waiting for quota: claude resets at 14:00 UTC';
  const [group] = groupStalls([row('q', 'start_refused', 1, quota + ' · Host refusals: mac: quota')]);
  assert.deepEqual([group.cause.text, group.reasons, group.refusals], ['Starts refused', [quota], ['mac: quota']]);
});
