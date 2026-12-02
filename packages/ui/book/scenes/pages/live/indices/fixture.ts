import type { LiveIndicesData } from '../../../../../src/index.ts';
import replay from './observed.json';

export const observed: LiveIndicesData = {
  ...replay,
  flow: replay.flow as LiveIndicesData['flow'],
  cost: replay.cost as LiveIndicesData['cost'],
};

// Option A replay. Flow is retained telemetry. Stage and spend samples are invented.
const median = (values: number[], percentile = .5) =>
  values.toSorted((a, b) => a - b)[Math.ceil(values.length * percentile) - 1];
const leadStats = (rows: number[][]) => {
  const totals = rows.map(row => row.reduce((a, b) => a + b, 0));
  return {
    queuedMs: median(rows.map(row => row[0])), agentMs: median(rows.map(row => row[1])),
    humanMs: median(rows.map(row => row[2])), deliveryMs: median(rows.map(row => row[3])),
    p50Ms: median(totals), p90Ms: median(totals, .9),
  };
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
  if (count) observed.lead.push({
    from, lead: leadStats(samples), cycle: leadStats(samples.map(([a, b, , d]) => [a, b, 0, d])),
    firstPass: firstPasses / count,
  });
  const cents = (value: number) => Math.round(value * 100) / 100;
  observed.waste.push({
    from, deliveredUsd: cents((6 + i * 7 % 19) * count / 3), inProgressUsd: cents(2.2 + i * 19 % 32 / 3),
    failedUsd: cents(i % 5 === 0 ? 1.6 + i * 13 % 17 / 4 : i % 3 === 0 ? .8 : 0), releases: Math.ceil(count / 2),
    unattributedUsd: null, incompleteRuns: 0, releaseCoverageReason: '',
  });
}
