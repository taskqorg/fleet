import { NOW } from '../../../../clock.ts';

export const clock = NOW;
const HOUR = 3_600_000;
const latest = clock - HOUR;
const iso = (t: number) => new Date(t).toISOString();
export const resetAt = clock + 82 * 60_000;
export const balanceNow = 'Waiting for Codex quota, resets 20:22';

export const stalls = [
  { taskId: 'a2222222-2222-4222-8222-222222222222', code: 'T-TST-2', title: 'Review the Windows build',
    kind: 'preparing', hostId: 'windows', reason: 'Windows · Waiting for runner to start', since: clock - 66 * 60_000 },
  { taskId: 'a1111111-1111-4111-8111-111111111111', code: 'T-TST-1', title: 'Verify the delivery handoff',
    kind: 'dispatch_quota', hostId: null, harness: 'codex', resetAt,
    reason: 'No host assigned · Codex quota resets 20:22', since: clock - 61 * 60_000 },
  { taskId: 'a3333333-3333-4333-8333-333333333333', code: 'T-TST-3', title: 'Check queue recovery after release',
    kind: 'preparing', hostId: null, reason: 'No host assigned · Waiting for a compatible host', since: clock - 57 * 60_000 },
];

export const flow = Array.from({ length: 24 }, (_, i) => {
  const moving = i < 20 ? [1, 4, 5, 3, 2, 5][i % 6] : 0;
  return { from: iso(latest - (23 - i) * HOUR), eligible: 16, moving, inferredOpen: 0,
    reasons: [{ reason: 'preparing', tasks: 3 }, { reason: 'no_run_or_wake', tasks: 13 - moving }],
    excluded: {}, share: moving / 16 };
});
const leadStats = { queuedMs: HOUR, agentMs: HOUR / 2, humanMs: HOUR / 4, deliveryMs: HOUR / 2, p50Ms: HOUR * 2.25, p90Ms: HOUR * 4 };
export const lead = flow.flatMap((point, i) => i % 3 === 2 ? [{
  from: point.from, sampleCount: 3, lead: leadStats,
  cycle: { ...leadStats, p50Ms: HOUR * 2 }, firstPass: 2 / 3,
  milestones: { onSite: 2, merged: 1, done: 0 },
  releasesOnly: { sampleCount: 2, firstPass: 1, lead: leadStats, cycle: leadStats },
}] : []);

export const balance = {
  running: 0, queued: 16, hostsOut: 0,
  line: { now: balanceNow, waitingForQuota: true, running: [], out: [], needsOwner: [] },
};

export const indices = {
  from: flow[0].from, to: iso(latest + HOUR), flow, lead,
  recentAgentWorkMs: 29 * 60_000,
  cost: [], notes: [], taskCloses: flow.map((point, i) => ({
    from: point.from, completedTasks: i === 23 ? 3 : i === 22 ? 1 : 0,
  })),
  waste: flow.map((point, i) => ({
    from: point.from, deliveredUsd: i < 20 ? 2 + i % 4 : 0, inProgressUsd: i < 20 ? 1 : 0,
    failedUsd: i % 6 === 3 ? 1 : 0, unattributedUsd: 0, incompleteRuns: 0,
    releases: i < 20 ? i % 4 + 1 : 0, releaseCoverageReason: '',
  })),
};
