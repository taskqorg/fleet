import { test } from 'node:test';
import assert from 'node:assert/strict';
import { liveStallReason } from '../../app/src/live-stall.ts';

// T-FLT-1122: Live (normal and wall rows share it) names the offline host and its last-seen time.
test('a host-offline stall shows its reason, not the generic label', () => {
  const reason = 'Host offline · Host owner-mac offline, last seen 2026-12-16 00:51 UTC';
  assert.equal(liveStallReason({ kind: 'host_offline', reason }), reason);
  assert.equal(liveStallReason({ kind: 'running', reason }), 'Task stalled');
  assert.equal(liveStallReason({ kind: 'question', reason }), 'Answer overdue');
});
