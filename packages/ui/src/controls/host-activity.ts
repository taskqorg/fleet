import type { HostRow, RunnerRun } from '../../../../contracts/generated/ops.ts';
import { clock } from '../format.ts';

const minute = 60_000;
export const hostActivityWindow = 120 * minute;
export const hostActivityBucket = 3 * minute;
const rowsInWindow = hostActivityWindow / hostActivityBucket;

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

export function hostActivity(runs: readonly RunnerRun[], now: number, host?: HostRow) {
  const from = now - hostActivityWindow;
  const x = (time: number) => Math.max(0, Math.min(100, 100 * (time - from) / hostActivityWindow));
  const phases = new Map(host?.runs?.map(run => [run.id, run]));
  const spans = runs.flatMap((run): HostSpan[] => {
    const current = phases.get(run.id);
    const start = current?.phase === 'preparing' && current.phaseAt ? Date.parse(current.phaseAt) : run.startedAt;
    const live = !!current || run.endedAt == null && (run.state === 'running' || run.state === 'preparing');
    const end = live ? now : run.endedAt ?? (start != null && run.wallMs != null ? start + run.wallMs : undefined);
    if (start == null || end == null || !Number.isFinite(start) || !Number.isFinite(end) || start > now || end < from || end < start) return [];
    const phase = current?.phase ?? run.state;
    return [{ run, from: start, until: end, live, phase, failed: run.state === 'failed',
      kind: run.taskId ? 'task' : run.sessionId ? 'session' : 'job' }];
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
    if (rest.length) tracks.push(pack(kind, title, rest));
  }

  const jobs = spans.filter(span => span.kind === 'job' && span.from >= from);
  const binAt = (time: number) => from + hostActivityBucket * Math.max(0, Math.min(rowsInWindow - 1,
    Math.floor((time - from) / hostActivityBucket)));
  const bins = Map.groupBy(jobs, job => binAt(job.from));
  const maxStarts = Math.max(1, ...Array.from(bins.values(), group => group.length));
  const binMarks = Array.from(bins, ([bin, group]): HostMark => {
    const starts = group.length;
    const failed = group.filter(job => job.failed).length;
    const height = Math.max(3, Math.round(hostJobsTrackHeight * starts / maxStarts));
    const failedHeight = failed ? Math.max(5, Math.round(height * failed / starts)) : 0;
    const tickWidth = 100 / rowsInWindow;
    return { id: String(bin), bin, left: x(bin) + tickWidth / 12, width: tickWidth * 10 / 12, lane: 0,
      tone: failedHeight >= height ? 'error' : 'job', bar: { height: Math.max(height, failedHeight), failedHeight } };
  });
  tracks.push({ id: 'jobs', name: 'Jobs', count: jobs.length, marks: binMarks, lanes: 1 });

  const axis = Array.from({ length: 5 }, (_, i) => i === 4 ? 'now' : clock(from + i * hostActivityWindow / 4).slice(0, 5));
  return { tracks, spans, from, x, axis, bins, binAt };
}
