export const minimumTasks = 10;
export const periods = [
  { id: 'day', label: 'UTC day' },
  { id: '7d', label: '7d' },
  { id: '30d', label: '30d' },
  { id: '90d', label: '90d' },
];
export const dates: Record<string, string> = {
  day: '9 Dec 2026 UTC',
  '7d': '3–9 Dec 2026 UTC',
  '30d': '10 Nov–9 Dec 2026 UTC',
  '90d': '11 Sep–9 Dec 2026 UTC',
};

// Invented completed-task observations. USD is the subscription list-price estimate here. Unknown API time
// is represented by null and remains unknown when rolled up.
export const configurations = [
  { profile: 'Delivery worker', revision: '18', model: 'gpt-6.2-sol', splits: [
    { harness: 'Codex', host: 'Linux East', tasks: 18, runs: 22, usd: 115.2, api: 148, elapsed: 720, recovery: 3 },
    { harness: 'Codex', host: 'Linux West', tasks: 6, runs: 9, usd: 38.4, api: 68, elapsed: 240, recovery: 2 },
  ] },
  { profile: 'Delivery worker', revision: '18', model: 'gpt-6.2-astra', splits: [
    { harness: 'Codex', host: 'Linux East', tasks: 12, runs: 15, usd: 126, api: 96, elapsed: 360, recovery: 2 },
    { harness: 'ACP', host: 'Linux West', tasks: 4, runs: 5, usd: 38, api: 32, elapsed: 120, recovery: 1 },
  ] },
  { profile: 'Independent verification worker', revision: '6', model: 'claude-sonnet-4-6', splits: [
    { harness: 'Claude Code', host: 'Linux West', tasks: 4, runs: 7, usd: 34.4, api: null, elapsed: 96, recovery: 2 },
  ] },
] as const;

export function comparisonRows(period: string, project: string | null, split: string) {
  if (project !== 'fleet' || period === 'day') return [];
  const scale = period === '90d' ? 4 : period === '30d' ? 2 : 1;
  return configurations.flatMap(({ profile, revision, model, splits }) => {
    const buckets = new Map<string, { tasks: number; runs: number; usd: number; api: number | null; elapsed: number; recovery: number }>();
    for (const sample of splits) {
      const label = split === 'both' ? `${sample.harness} · ${sample.host}` :
        split === 'harness' ? sample.harness : split === 'host' ? sample.host : '';
      const row = buckets.get(label) ?? { tasks: 0, runs: 0, usd: 0, api: 0, elapsed: 0, recovery: 0 };
      row.tasks += sample.tasks * scale;
      row.runs += sample.runs * scale;
      row.usd += sample.usd * scale;
      row.api = row.api === null || sample.api === null ? null : row.api + sample.api * scale;
      row.elapsed += sample.elapsed * scale;
      row.recovery += sample.recovery * scale;
      buckets.set(label, row);
    }
    return [...buckets].map(([label, row]) => ({ profile, revision, model, label, ...row }));
  }).sort((a, b) => a.profile.localeCompare(b.profile) || a.model.localeCompare(b.model) || a.label.localeCompare(b.label));
}
