import type { HostRow, RunnerRun } from '../../../../contracts/generated/ops.ts';
import { liveChartLabels } from '../format.ts';

const minute = 60_000;
export const hostActivityBucket = 60 * minute;
const axisLabel = liveChartLabels('UTC');

export type HostSpan = {
  run: RunnerRun;
  from: number;
  until: number;
  phase: string;
  live: boolean;
  failed: boolean;
  kind: 'task' | 'session' | 'job';
};

export const hostJobsTrackHeight = 34;
export type HostMark = {
  id: string; left: number; width: number; lane: number; span?: HostSpan; bin?: number; tone: string;
  bar?: { height: number; failedHeight: number };
};
type Track = { id: string; name: string; lanes: number; count: number | undefined; marks: HostMark[]; activeIds?: string[] };

export function hostActivity(runs: readonly RunnerRun[], now: number, hours: 24 | 168, toMs: number, jobsCeiling: number, host?: HostRow) {
  const to = Number.isFinite(toMs) ? toMs : Math.floor(now / hostActivityBucket) * hostActivityBucket;
  const window = hours * hostActivityBucket;
  const from = to - window;
  const x = (time: number) => Math.max(0, Math.min(100, 100 * (time - from) / window));
  const phases = new Map(host?.runs?.map(run => [run.id, run]));
  const spans = runs.flatMap((run): HostSpan[] => {
    const current = phases.get(run.id);
    const start = current?.phase === 'preparing' && current.phaseAt ? Date.parse(current.phaseAt) : run.startedAt;
    const live = !!current || run.endedAt == null && (run.state === 'running' || run.state === 'preparing');
    const end = live ? Math.min(now, to) : run.endedAt;
    if (start == null || end == null || !Number.isFinite(start) || !Number.isFinite(end) || start >= to || end < from || end < start) return [];
    const phase = current?.phase ?? run.state;
    return [{ run, from: start, until: end, live, phase, failed: run.state === 'failed',
      kind: run.kind === 'host_job' ? 'job' : run.taskId ? 'task' : run.sessionId ? 'session' : 'job' }];
  }).toSorted((a, b) => a.from - b.from);
  const active = new Map<string, HostSpan[]>();
  const agents = spans.filter(span => span.kind !== 'job');
  const object = (span: HostSpan) => span.run.taskId ?? span.run.sessionId ?? span.run.id;
  for (const span of agents) {
    if (span.live) active.set(object(span), []);
  }
  for (const span of agents) active.get(object(span))?.push(span);

  const pack = (id: string, name: string, spans: HostSpan[], current = false): Track => {
    const ends: number[] = [];
    const marks = spans.map(span => {
      const left = Math.min(99, x(span.from)), until = Math.max(left + 1, x(span.until));
      let lane = ends.findIndex(end => end < left);
      if (lane < 0) lane = ends.length;
      ends[lane] = until;
      return { id: span.run.id, left, width: until - left, lane, span,
        tone: span.failed ? 'error' : span.phase === 'preparing' ? 'prep' : span.kind };
    });
    return { id, name, marks, count: current ? undefined : marks.length, lanes: Math.max(1, ends.length),
      activeIds: current ? spans.filter(span => span.live).map(span => span.run.id) : undefined };
  };
  const tracks: Track[] = [];
  for (const [id, list] of active) {
    const run = list.at(-1)!.run;
    tracks.push(pack(id, run.taskCode || run.sessionCode || (run.taskId ? 'Task' : 'Session'), list, true));
  }
  for (const [kind, title] of [['task', 'Runs'], ['session', 'Sessions']] as const) {
    const rest = agents.filter(span => span.kind === kind && !active.has(object(span)));
    tracks.push(pack(kind, title, rest));
  }

  const jobs = spans.filter(span => span.kind === 'job' && span.from >= from);
  const binAt = (time: number) => from + hostActivityBucket * Math.max(0, Math.min(hours - 1,
    Math.floor((time - from) / hostActivityBucket)));
  const bins = Map.groupBy(jobs, job => binAt(job.from));
  const binMarks = Array.from(bins, ([bin, group]): HostMark => {
    const starts = group.length;
    const failed = group.filter(job => job.failed).length;
    const height = Math.min(hostJobsTrackHeight, Math.max(3, Math.round(hostJobsTrackHeight * starts / jobsCeiling)));
    const failedHeight = failed ? Math.max(1, Math.round(height * failed / starts)) : 0;
    const tickWidth = 100 / hours;
    return { id: String(bin), bin, left: x(bin) + tickWidth / 12, width: tickWidth * 10 / 12, lane: 0,
      tone: failedHeight >= height ? 'error' : 'job', bar: { height: Math.max(height, failedHeight), failedHeight } };
  });
  tracks.push({ id: 'jobs', name: 'Jobs', count: jobs.length, marks: binMarks, lanes: 1 });

  const axis = Array.from({ length: 5 }, (_, i) =>
    (hours === 168 ? axisLabel.day : axisLabel.hour)(from + i * window / 4));
  return { tracks, spans, from, to, window, x, axis, bins, binAt };
}
