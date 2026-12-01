const states = ['in_progress', 'waiting', 'queued', 'held', 'paused'] as const;
const labels = ['in progress', 'waiting', 'queued', 'held', 'paused'] as const;
type State = typeof states[number];
type Task = { state: State; execution?: 'running' | 'preparing' };
type Page = { rows: Task[]; totals?: Record<State, number>; offset: number; next?: boolean };

const fleet: Task[] = [
  { state: 'in_progress', execution: 'running' },
  { state: 'in_progress', execution: 'preparing' },
  { state: 'in_progress' }, { state: 'in_progress' }, { state: 'waiting' },
  { state: 'queued' }, { state: 'held' }, { state: 'paused' }, { state: 'paused' }, { state: 'paused' },
];
const northwind: Task[] = [{ state: 'queued' }];
const totals = (rows: Task[]) => Object.fromEntries(states.map(s => [s, rows.filter(row => row.state === s).length])) as Record<State, number>;

export function projectPage(code: string, mode: string | null): Page {
  const source = code === 'FLT' ? fleet : northwind;
  if (mode && !['complete', 'partial', 'short', 'offset', 'stale'].includes(mode))
    return { rows: [], offset: 0 };
  const offset = code === 'FLT' && mode === 'offset' ? 5 : 0;
  const end = code === 'FLT' && mode === 'partial' ? 8 : code === 'FLT' && mode === 'short' ? 5 : source.length;
  return { rows: source.slice(offset, end), totals: totals(source), offset, next: end < source.length };
}

export function summarizeProject(page: Page, stale: boolean) {
  const counts = page.totals;
  const total = counts ? states.reduce((sum, s) => sum + counts[s], 0) : undefined;
  const observed = totals(page.rows);
  const complete = !!counts && page.offset === 0 && page.next === false
    && states.every(s => observed[s] === counts[s]);
  const activity = (state: 'running' | 'preparing', label: string) => {
    const seen = page.rows.filter(row => row.execution === state).length;
    if (complete) return seen + ' ' + state;
    return seen ? '≥' + seen + ' ' + state : label + ' unavailable';
  };
  const window = page.offset
    ? 'Rows ' + (page.offset + 1) + '–' + (page.offset + page.rows.length) + ' of ' + total
    : page.rows.length + ' of ' + total + ' loaded';
  return {
    basis: !counts ? 'Counts unavailable' : stale ? 'Stale · last confirmed'
      : complete ? 'Complete · ' + total + ' loaded' : window + ' · task totals',
    running: activity('running', 'Running'),
    preparing: activity('preparing', 'Preparing'),
    tasks: counts ? states.flatMap((s, i) => counts[s] ? [counts[s] + ' ' + labels[i]] : []) : undefined,
  };
}
