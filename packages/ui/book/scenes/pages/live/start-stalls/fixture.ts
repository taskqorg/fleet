import { NOW } from '../../../../clock.ts';
import type { LiveIndicesData } from '../../../../../src/index.ts';

export const clock = NOW;
const minute = 60_000;
const hour = 60 * minute;
const end = Date.parse('2026-12-13T08:00:00Z');
const date = (time: number) => new Date(time).toISOString();
const resetAt = Date.parse('2026-12-13T09:30:00Z');
export const quota = 'Waiting for Codex quota, resets 09:30 UTC';

export const stalls = [
  { kind: 'dispatch', code: 'T-DEMO-41', title: 'Review queued changes', reason: quota, resetAt, host: null, age: 74 },
  { kind: 'preparing', code: 'T-DEMO-42', title: 'Verify the release on Windows', reason: 'Preparing · no start received', host: 'windows', age: 67 },
  { kind: 'placement', code: 'T-DEMO-43', title: 'Recheck the verification report', reason: 'No host assigned · eligible hosts are full', host: null, age: 61 },
  { kind: 'handout', code: 'T-DEMO-44', title: 'Replan the dispatch investigation', reason: 'Start hand-off waiting for an account lock', host: 'windows', age: 55 },
].map(({ age, ...stall }, i) => ({ ...stall, taskId: 'fixture-task-' + i, since: clock - age * minute }));

const hours = Array.from({ length: 24 }, (_, i) => date(end - (24 - i) * hour));
const stats = { queuedMs: 15 * minute, agentMs: 45 * minute, humanMs: 11 * minute, deliveryMs: 24 * minute, p50Ms: 95 * minute, p90Ms: 139 * minute };
const lead = hours.map((from, i) => {
  const latest = i === 23;
  const count = latest ? 3 : i % 5 === 0 ? 0 : 1;
  return { from, firstPass: count ? 1 : null, sampleCount: count,
    ...(count ? { lead: stats, cycle: { ...stats, p50Ms: 84 * minute, humanMs: 0 },
      releasesOnly: { sampleCount: 1, firstPass: 1, lead: stats, cycle: { ...stats, p50Ms: 84 * minute, humanMs: 0 } } } : {}),
    milestones: { onSite: count ? 1 : 0, merged: latest ? 2 : 0, done: 0 } };
});
const flow = hours.map((from, i) => {
  const moving = i < 16 ? (i * 5) % 7 + 1 : 0;
  return { from, eligible: 16, closedTasks: i === 23 ? 3 : i % 5 === 0 ? 0 : 1, inferredOpen: 0, excluded: {}, moving, share: moving / 16,
    reasons: [{ reason: 'preparing', tasks: 9 }, { reason: 'no_run_or_wake', tasks: 16 - moving - 9 }].filter(r => r.tasks > 0) };
});
const waste = hours.map((from, i) => ({ from, deliveredUsd: i % 9,
  inProgressUsd: i % 5, failedUsd: i % 3, unattributedUsd: null, releases: lead[i].milestones.onSite, incompleteRuns: 0, releaseCoverageReason: '' }));

export const indices: LiveIndicesData = { from: hours[0], to: date(end), flow, lead, waste, cost: [], notes: [] };
