import { NOW } from '../../../../../clock.ts';
import type { HostGraphRun, HostGraphOutcome, HostGraphSample } from '../../../../../../src/index.ts';

const HOUR = 3_600_000;

export const now = NOW;
const start = now - 24 * HOUR;
const seeds: [number, number | null, HostGraphOutcome, string][] = [
  [-1.4, 0.85, 'succeeded', 'Reindex delivery records'],
  [0.52, 2.65, 'succeeded', 'Refresh project snapshots'],
  [1.15, 1.6, 'stopped', 'Watch release checks'],
  [1.84, 4.9, 'succeeded', 'Read build telemetry'],
  [2.7, 3.4, 'failed', 'Check executor pickup'],
  [3.8, 5.2, 'succeeded', 'Verify pinned source'],
  [4.12, 4.125, 'failed', 'Check tool response'],
  [4.9, 6.2, 'succeeded', 'Collect job timings'],
  [5.3, 8.6, 'succeeded', 'Render results for review'],
  [5.45, 5.8, 'failed', 'Check sign-in expiry'],
  [6, 7.7, 'succeeded', 'Scan worktree diffs'],
  [6.17, 6.48, 'stopped', 'Inspect pending commands'],
  [7.15, 7.7, 'succeeded', 'Capture terminal outputs'],
  [7.85, 10.7, 'succeeded', 'Check fresh browser sessions'],
  [8.14, 8.5, 'failed', 'Verify reference links'],
  [9.65, 12.8, 'succeeded', 'Compare candidate assets'],
  [10.3, 11.65, 'stopped', 'Monitor publish queue'],
  [13.752, 13.765, 'succeeded', 'Parse host response'],
  [14.15, 17.25, 'succeeded', 'Reconcile application metrics'],
  [14.6, 15.82, 'failed', 'Inspect late host heartbeat'],
  [15.43, 16.05, 'succeeded', 'Read coordinator receipts'],
  [16.12, 18.9, 'succeeded', 'Collect environment evidence'],
  [16.28, 16.8, 'stopped', 'Stale assignment diagnostics'],
  [17.1, 19.05, 'succeeded', 'Review isolated build'],
  [18.88, 22.35, 'succeeded', 'Compile fixture and render review frames'],
  [19.05, 20.15, 'failed', 'Check return navigation'],
  [19.83, 20.9, 'succeeded', 'Read timing baselines'],
  [20.25, null, 'running', 'Capture normal route in four sizes and themes'],
  [20.5, 23.3, 'stopped', 'Compare collapsed navigation'],
  [21.03, 21.06, 'succeeded', 'Read host version'],
  [22.2, null, 'running', 'Review retained evidence'],
  [23.07, 23.62, 'failed', 'Verify missing-field handling'],
];
export const runs: HostGraphRun[] = seeds.map(([from, to, outcome, name], index) => ({
  id: 'fixture-run-' + (index + 1), from: start + from * HOUR, to: to === null ? null : start + to * HOUR, outcome, name,
}));

const loads = [12, 33, 59, 52, 85, 101, 119, 138, 90, 47, 28, 15, 0, 19, 42, 74, 83, 91, 72, 63, 104, 67, 78, 62];
const memory = [38, 35, 46, 48, 52, 68, 66, 71, 77, 69, 63, 55, 49, 41, 45, 60, 67, 70, 65, 68, 72, 74, 79, 81];
export const samples: HostGraphSample[] = loads.flatMap<HostGraphSample>((v, i) => {
  const at = i === 23 ? now - 1000 : start + (i + 0.75) * HOUR;
  if (i === 11) return [];
  if (i === 13) return [{ at, quality: 'offline' as const }];
  return [{
    at, quality: i === 10 ? 'stale' as const : 'sampled' as const,
    ...(i === 9 ? {} : { load1: v * 8 / 100, cpus: 8 }),
    ...(i === 15 ? {} : { memFree: 100 - memory[i], memTotal: 100 }),
  }];
});

// Both series are fixture-only, including the deliberate uncovered spans.
export const partialCoverage = Array.from({ length: 24 }, (_, i) => ({
  terminal: i >= 15 && i !== 18,
  active: i >= 15 && i !== 18 && i !== 19,
}));

export const partialSamples = samples.filter(s => s.at < now - 2 * HOUR);
