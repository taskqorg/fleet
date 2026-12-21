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
  assert.deepEqual(groups[3].details, ['No host assigned · Eligible hosts are overloaded', 'mac: overloaded', 'pds: no Claude']);
});

// A row restored from a snapshot saved before `cause` existed still groups, under the server's reason.
test('a stall without a cause does not crash grouping', () => {
  const old = { taskId: 'a', title: 'a', reason: 'Old reason', since: 1, kind: 'idle' } as unknown as WorkStallRow;
  assert.equal(groupStalls([old])[0].cause.text, 'Old reason');
});
