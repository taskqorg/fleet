import type { HostRow, LiveHostActivity, LiveHostActivityRow } from '../../../../contracts/generated/ops.ts';
import { liveChartLabels } from '../format.ts';

const minute = 60_000;
export const hostActivityBucket = 60 * minute;
const axisLabel = liveChartLabels('UTC');

export type HostSpan = {
  run: LiveHostActivityRow;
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

export function hostActivity(activity: LiveHostActivity | undefined, now: number, hours: 24 | 168, toMs: number, host?: HostRow) {
  const to = Number.isFinite(toMs) ? toMs : Math.floor(now / hostActivityBucket) * hostActivityBucket;
  const window = hours * hostActivityBucket;
  const from = to - window;
  const x = (time: number) => Math.max(0, Math.min(100, 100 * (time - from) / window));
  const phases = new Map(host?.runs?.map(run => [run.id, run]));
  const spans = (activity?.rows ?? []).flatMap((run): HostSpan[] => {
    if (!run.timed || run.startedAt == null) return [];
    const current = phases.get(run.id);
    const live = run.endedAt == null;
    const end = run.endedAt ?? Math.min(now, to);
    if (run.startedAt >= to || end <= from || end < run.startedAt) return [];
    const kind = run.track === 'task' || run.track === 'session' ? run.track : 'job';
    return [{ run, from: run.startedAt, until: end, live, phase: current?.phase ?? run.state, failed: run.state === 'failed', kind }];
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
      const left = x(span.from), until = x(span.until);
      let lane = ends.findIndex(end => end < left);
      if (lane < 0) lane = ends.length;
      ends[lane] = until;
      return { id: span.run.id, left, width: until - left, lane, span,
        tone: span.failed ? 'error' : span.phase === 'preparing' ? 'prep' : span.kind };
    });
    return { id, name, marks, count: current || !activity ? undefined : activity.tracks
      .filter(bucket => bucket.track === id).reduce((count, bucket) => count + bucket.total, 0), lanes: Math.max(1, ends.length),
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

  const binAt = (time: number) => from + hostActivityBucket * Math.max(0, Math.min(hours - 1,
    Math.floor((time - from) / hostActivityBucket)));
  const jobBuckets = activity?.tracks.filter(bucket => bucket.track === 'job') ?? [];
  const jobsScale = 60; // Same visual scale in the day and week views. Details give the exact counts.
  const binMarks = jobBuckets.filter(bucket => bucket.total > 0).map(({ hourMs: bin, starts, failedStarts }): HostMark => {
    const height = starts ? Math.min(hostJobsTrackHeight, Math.max(3, Math.round(hostJobsTrackHeight * starts / jobsScale))) : 0;
    const failedHeight = failedStarts ? Math.max(1, Math.round(height * failedStarts / starts)) : 0;
    const tickWidth = 100 / hours;
    return { id: String(bin), bin, left: x(bin) + tickWidth / 12, width: tickWidth * 10 / 12, lane: 0,
      tone: !height ? 'untimed' : failedHeight >= height ? 'error' : 'job', bar: { height, failedHeight } };
  });
  tracks.push({ id: 'jobs', name: 'Jobs', count: activity && jobBuckets.reduce((count, bucket) => count + bucket.total, 0), marks: binMarks, lanes: 1 });

  const axis = Array.from({ length: 5 }, (_, i) =>
    (hours === 168 ? axisLabel.day : axisLabel.hour)(from + i * window / 4));
  return { tracks, spans, from, to, window, x, axis, binAt };
}
