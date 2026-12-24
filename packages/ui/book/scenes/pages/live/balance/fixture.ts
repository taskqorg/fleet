import type { BalanceLineData } from '../../../../../src/index.ts';

const running = [{ kind: 'Codex', account: 'main', count: 4 }, { kind: 'Antigravity', account: null, count: 2 }];
const out = ['Mac out until 18:00', 'Codex second out (99% used, reset 20:00)'];
export const attention: BalanceLineData = {
  now: 'Next: Codex main. Antigravity needs sign-in.',
  running, out, needsOwner: ['Finish Antigravity sign-in'],
};
import type { LiveIndicesData } from '../../../../../src/index.ts';
import replay from './observed.json';

export const observed: LiveIndicesData = {
  ...replay,
  flow: replay.flow as LiveIndicesData['flow'],
  cost: replay.cost as LiveIndicesData['cost'],
};

// Option A replay. Flow is retained telemetry. Stage and spend samples are invented.
const leadStats = (rows: number[][]) => {
  const ranked = rows.map(([queuedMs, agentMs, humanMs, deliveryMs]) => ({
    queuedMs, agentMs, humanMs, deliveryMs, p50Ms: queuedMs + agentMs + humanMs + deliveryMs,
  })).sort((a, b) => a.p50Ms - b.p50Ms);
  return {...ranked[Math.floor((ranked.length - 1) / 2)], p90Ms: ranked[Math.ceil(ranked.length * .9) - 1].p50Ms};
};
observed.lead = [];
observed.waste = [];
for (const [i, {from}] of observed.flow.entries()) {
  const count = i % 17 === 0 ? 0 : [2, 1, 0, 3, 0, 2, 1, 4, 0, 2, 1, 3][i % 12];
  let firstPasses = 0;
  const samples = Array.from({length: count}, (_, j) => {
    const n = i * 5 + j;
    const first = (i + j) % 5 > 1;
    if (first) firstPasses++;
    return [5 + n * 13 % 43, 14 + n * 37 % 85, first ? (n % 4 ? 10 + n % 15 : 0) : 55 + n * 23 % 126,
      8 + n * 19 % 49].map(minutes => minutes * 60_000);
  });
  if (count) {
    const summary = {
      sampleCount: count, lead: leadStats(samples), cycle: leadStats(samples.map(([a, b, , d]) => [a, b, 0, d])),
      firstPass: firstPasses / count,
    };
    observed.lead.push({from, ...summary, milestones: {onSite: count, merged: 0, done: 0}, releasesOnly: summary});
  }
  const cents = (value: number) => Math.round(value * 100) / 100;
  observed.waste.push({
    from, billedUsd: 0.05, deliveredUsd: cents((6 + i * 7 % 19) * count / 3), inProgressUsd: cents(2.2 + i * 19 % 32 / 3),
    failedUsd: cents(i % 5 === 0 ? 1.6 + i * 13 % 17 / 4 : i % 3 === 0 ? .8 : 0), releases: Math.ceil(count / 2),
    unattributedUsd: null, incompleteRuns: 0, releaseCoverageReason: '',
  });
}
