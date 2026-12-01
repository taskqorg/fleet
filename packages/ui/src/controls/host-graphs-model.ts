export const HOUR = 3_600_000;
export const BINS = 24;
export const terminalOutcomes = ['succeeded', 'failed', 'stopped'] as const;
export const outcomes = ['running', ...terminalOutcomes] as const;
export type Outcome = typeof outcomes[number];
export type RunCoverage = { terminal: boolean; active: boolean };
export type HostGraphRun = {
  id: string;
  name: string;
  from: number;
  to: number | null;
  outcome: Outcome;
  taskCode?: string;
};
export type Sample = {
  at: number;
  quality: 'sampled' | 'stale' | 'offline';
  load1?: number;
  cpus?: number;
  memFree?: number;
  memTotal?: number;
};
export const labels: Record<Outcome, string> = {
  running: 'Running', succeeded: 'Successful', failed: 'Failed', stopped: 'Stopped',
};
export const windowStart = (now: number) => now - BINS * HOUR;
export const pos = (at: number, now: number) => (at - windowStart(now)) / (BINS * HOUR) * 100;

export function history(runs: readonly HostGraphRun[], now: number) {
  const left = windowStart(now), laneEnds: number[] = [];
  return runs
    .filter(run => Number.isFinite(run.from) && (run.to === null ? run.outcome === 'running' : Number.isFinite(run.to)))
    .map(run => ({ run, from: Math.max(left, run.from), to: Math.min(now, run.to ?? now) }))
    .filter(run => run.to > run.from)
    .sort((a, b) => a.from - b.from || a.run.from - b.run.from || a.run.id.localeCompare(b.run.id))
    .map(({ run, from, to }) => {
      const free = laneEnds.findIndex(end => end <= from);
      const lane = free === -1 ? laneEnds.length : free;
      laneEnds[lane] = to;
      return { ...run, lane, left: pos(from, now), width: (to - from) / (BINS * HOUR) * 100 };
    });
}

export function compareBins(runs: readonly HostGraphRun[], samples: readonly Sample[], now: number, coverage?: readonly RunCoverage[]) {
  return Array.from({ length: BINS }, (_, i) => {
    const from = windowStart(now) + i * HOUR, to = from + HOUR;
    const counts = { succeeded: 0, failed: 0, stopped: 0 };
    let active = 0;
    for (const run of runs) {
      if (!Number.isFinite(run.from) || (run.to !== null && (!Number.isFinite(run.to) || run.to <= run.from))) continue;
      if (run.from < to && (run.to === null ? run.outcome === 'running' : run.to >= to)) active++;
      if (run.outcome !== 'running' && run.to !== null && run.to >= from && run.to < to) counts[run.outcome]++;
    }
    const inBin = samples.filter(s => s.at >= from && s.at < to).sort((a, b) => b.at - a.at);
    const latest = inBin[0];
    const offline = inBin.find(s => s.quality === 'offline')?.at;
    const sample = (value: (s: Sample) => number | null) => {
      if (latest?.quality === 'offline') return { quality: 'offline' as const, value: null, at: latest.at };
      const source = inBin.find(s => s.quality !== 'offline' && (offline === undefined || s.at > offline) && value(s) !== null);
      return source ? { quality: source.quality === 'stale' || latest?.quality === 'stale' ? 'stale' as const : 'sampled' as const, value: value(source), at: source.at }
        : { quality: latest?.quality === 'stale' ? 'stale' as const : 'missing' as const, value: null, at: latest?.at ?? null };
    };
    const load = sample(s => s.cpus && Number.isFinite(s.cpus) && s.cpus > 0 && s.load1 != null && Number.isFinite(s.load1) && s.load1 >= 0 ? 100 * s.load1 / s.cpus : null);
    const memory = sample(s => s.memTotal && Number.isFinite(s.memTotal) && s.memTotal > 0 && s.memFree != null && Number.isFinite(s.memFree) && s.memFree >= 0 && s.memFree <= s.memTotal
      ? 100 * (1 - s.memFree / s.memTotal) : null);
    return {
      from, to, load, memory,
      terminal: !coverage || coverage[i]?.terminal ? counts : null,
      active: !coverage || coverage[i]?.active ? active : null,
    };
  });
}
