import assert from 'node:assert/strict';
import test from 'node:test';
import type { ProblemRow } from '../../contracts/generated/ops.ts';
import { needsAttention, problemDestination, snoozeRequest } from '../../app/src/views/problem-signals.ts';

test('System excludes snoozed, closed and informational Problems, then prioritizes severity and stalled work', () => {
  const row = (code: string, changes: Partial<ProblemRow> = {}) => ({
    code, phase: 'new', state: 'open', severity: 'normal', ownerBotId: 'fixture-bot', ...changes,
  }) as ProblemRow;
  const rows = [
    row('normal-new'),
    row('normal-stuck', { phase: 'stuck' }),
    row('info-stuck', { severity: 'info', phase: 'stuck' }),
    row('critical-closed', { severity: 'critical', state: 'closed' }),
    row('critical-snoozed', { severity: 'critical', phase: 'snoozed', ownerBotId: null }),
    row('normal-unowned', { ownerBotId: null }),
    row('critical-working', { severity: 'critical', phase: 'working' }),
    row('critical-stuck', { severity: 'critical', phase: 'stuck' }),
  ];
  assert.deepEqual(needsAttention(rows).map(p => p.code), [
    'critical-stuck', 'critical-working', 'normal-stuck', 'normal-unowned', 'normal-new',
  ]);
});

test('Open uses the producer’s resource fields or the Problem conversation route', () => {
  const code = 'P-12';
  assert.deepEqual(problemDestination({ code, data: { hostId: 'host/1' } }), {
    label: 'Open host', href: '/system/hosts/host%2F1',
  });
  assert.deepEqual(problemDestination({ code, data: { connection: 'team/github', keyId: 'fixture-key' } }), {
    label: 'Open connection', href: '/system/connections/team%2Fgithub',
  });
  for (const data of [undefined, null, { hostId: 123, connection: null }, { url: '/runners' }]) {
    assert.deepEqual(problemDestination({ code, data }), {
      label: 'Open problem', href: '/system/problems/P-12',
    });
  }
});

test('Snooze sends UTC deadlines for timed actions and omits the deadline until cleared', () => {
  const id = 'fixture';
  const now = Date.parse('2026-12-08T06:00:00Z');
  assert.deepEqual(snoozeRequest(id, now, 1), {
    id, phase: 'snoozed', snoozedUntil: '2026-12-09T06:00:00.000Z',
  });
  assert.deepEqual(snoozeRequest(id, now, 7), {
    id, phase: 'snoozed', snoozedUntil: '2026-12-15T06:00:00.000Z',
  });
  assert.deepEqual(snoozeRequest(id, now), { id, phase: 'snoozed' });
});
