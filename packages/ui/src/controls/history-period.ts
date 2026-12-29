export type HistoryRange = { since: number; until: number };
export type HistorySelection = { first: number; last: number };
export type HistoryInterval = { events: number; errors: number };

export const historyBucketCount = 60;
export const historyMinute = 60_000;
export const historyDay = 24 * 60 * historyMinute;
export const historyDefaultSpan = 5 * historyMinute;
export const historyWidth = (range: HistoryRange) => range.until - range.since;
// The summary groups the floor of each stored timestamp. A bucket boundary at
// a fractional millisecond therefore starts at the next whole millisecond.
export const historyEdge = (range: HistoryRange, i: number) =>
  range.since + Math.ceil(i * historyWidth(range) / historyBucketCount);
export const historySelectionRange = (range: HistoryRange, selection: HistorySelection): HistoryRange => ({
  since: historyEdge(range, selection.first),
  until: historyEdge(range, selection.last + 1),
});

export function historySpan(ms: number): string {
  if (ms % historyDay === 0) return `${ms / historyDay}d`;
  const hour = 60 * historyMinute;
  if (ms % hour === 0) return `${ms / hour}h`;
  if (ms % historyMinute === 0) return `${ms / historyMinute}m`;
  if (ms < historyMinute) return `${+((ms / 1000).toFixed(3))}s`;
  const [unit, suffix] = ms >= historyDay ? [historyDay, 'd'] : ms >= hour ? [hour, 'h'] : [historyMinute, 'm'];
  return `≈${+(ms / unit).toFixed(1)}${suffix}`;
}

/** Compact elapsed time per interval, including the remainder of each unit. */
export function historyBucketSpan(ms: number): string {
  const hour = 60 * historyMinute;
  const days = Math.floor(ms / historyDay), hours = Math.floor(ms % historyDay / hour);
  const minutes = Math.floor(ms % hour / historyMinute), seconds = +(ms % historyMinute / 1000).toFixed(2);
  return [days && `${days}d`, hours && `${hours}h`, minutes && `${minutes}m`, seconds && `${seconds}s`].filter(Boolean).join('') || '<0.01s';
}
