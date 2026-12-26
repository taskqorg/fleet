import { duration, utcClock, utcDayLabel } from '../../../packages/ui/src/index.ts';
import type { TaskTimeRow } from '../../../contracts/generated/ops.ts';

const hour = 3_600_000;
export const day = 24 * hour;
export const periods = [
  { name: 'Hour', width: hour, intro: 'Last hour', before: 'the hour before' },
  { name: 'Day', width: day, intro: 'Last 24 hours', before: 'the day before' },
  { name: 'Week', width: 7 * day, intro: 'Last 7 days', before: 'the week before' },
  { name: 'Own', width: 0, intro: '', before: 'the same length before' },
];
const stages = [
  ['Waiting', 'for a decision'], ['Writing', 'the change'], ['Review', 'a second look'],
  ['Checks', 'automatic tests'], ['Release', 'putting it live'], ['Proof', 'seen working live'], ['Other', 'time with no recorded step'],
];
const delays = [
  ['Task waited for an answer', 'Waiting'], ['Work stopped before it finished', 'Agent work'],
  ['A check failed', 'Checks'], ['Cause not recorded', 'Agent work'],
];
export const dateTime = (ms: number) => Number.isFinite(ms) && ms >= -62135596800000 ? new Date(ms).toISOString().slice(0, 16) : '';
export const shownTime = (ms: number) => `${utcDayLabel(new Date(ms))}, ${utcClock(ms).slice(0, 5)}`;
export const dur = (ms: number) => duration(ms / 1000).text;
export const count = (n: number) => `${n} task${n === 1 ? '' : 's'}`;
const total = (rows: TaskTimeRow[], value: (row: TaskTimeRow) => number) => rows.reduce((n, r) => n + Math.max(0, value(r)), 0);
const mean = (rows: TaskTimeRow[], value: (row: TaskTimeRow) => number) => rows.length ? total(rows, value) / rows.length : 0;
const whole = (t: TaskTimeRow) => t.totalMs;
export const change = (now: number, before: number) => Math.abs(now - before) < Math.max(1, before * .05)
  ? 'About the same as before' : now < before ? `Better: ${dur(before - now)} faster` : `Worse: ${dur(now - before)} slower`;

export function taskTime(rows: TaskTimeRow[], from: number, to: number) {
  const current = rows.filter(t => t.at >= from && t.at < to);
  const before = rows.filter(t => t.at >= 2 * from - to && t.at < from);
  const compare = Math.min(current.length, before.length) >= 5;
  const avg = mean(current, whole), prior = mean(before, whole);
  const overview = stages.map(([name, sub], i) => {
    const recorded = (rows: TaskTimeRow[]) => rows.some(t => t.stages[i] >= 0);
    const v = (t: TaskTimeRow) => t.stages[i];
    return { name, sub, i, now: recorded(current) ? mean(current, v) : null,
      before: compare && recorded(before) ? mean(before, v) : null };
  }).filter(s => s.now !== null || s.before !== null);
  const longest = Math.max(1, ...overview.map(s => Math.max(s.now ?? 0, s.before ?? 0)));
  const biggest = delays.map(([name, step], i) => {
    const value = (t: TaskTimeRow) => t.delays[i];
    const rows = current.filter(t => value(t) > 0);
    return { name, step, rows, value, lost: total(rows, value), id: `delay-${i}` };
  }).filter(d => d.lost > 0).sort((a, b) => b.lost - a.lost).slice(0, 3);
  const width = to - from, size = width <= 1.5 * day ? 6 : width <= 8 * day ? 7 : 12;
  const bars = Array.from({ length: size }, (_, i) => {
    const start = from + Math.floor(i * width / size), end = from + Math.floor((i + 1) * width / size);
    const rows = current.filter(t => t.at >= start && t.at < end);
    return { start, end, n: rows.length, ms: mean(rows, whole) };
  }).filter(b => b.end > b.start);
  const tallest = Math.max(0, ...bars.map(b => b.ms)), chartTop = Math.max(1, tallest, compare ? prior : 0) * 1.1;
  const drill = (detail: string | null) => {
    const delay = biggest.find(d => d.id === detail);
    if (delay) return { title: delay.name, note: `${dur(delay.lost)} lost in total · ${count(delay.rows.length)}`, heading: 'Tasks held up', rows: delay.rows, value: delay.value };
    const stage = overview.find(s => s.name.toLowerCase() === detail);
    if (stage) return { title: stage.name, note: stage.now === null ? 'No recorded time' : `${dur(stage.now)} average per task`, heading: 'Longest tasks at this step',
      rows: current.filter(t => t.stages[stage.i] >= 0), value: (t: TaskTimeRow) => t.stages[stage.i] };
    if (detail === 'slowest') return { title: 'Slowest tasks', note: `${count(current.length)} finished`, heading: '', rows: current, value: whole };
  };
  return { current, before, compare, avg, prior, overview, longest, biggest, bars, tallest, chartTop, drill };
}
