import { lifeOf, states } from '../../../../../../src/index.ts';
import { NOW } from '../../../../../clock.ts';
import { readTaskExecution } from '../task-execution.tsx';
import { taskPage } from '../task-fixture.ts';

const minute = 60_000;
const loaded = [
  { code: 'T-FLT-8148', waitReason: 'awaiting result', latest: 6 },
  { code: 'T-FLT-8300', latest: 17 },
  { code: 'T-FLT-8301', waitReason: 'awaiting result', stage: 'pr_ci', latest: 22 },
  { code: 'T-FLT-8302', waitReason: 'awaiting result', latest: 24 },
  { code: 'T-FLT-8304', latest: 31 },
  { code: 'T-FLT-96703' },
  { code: 'T-FLT-8186', latest: 56 },
  { code: 'T-NWK-22', latest: 8 },
].map(({ code, latest, ...observation }) => ({
  ...taskPage.find(task => task.code === code)!,
  ...observation,
  lastStartedAt: latest === undefined ? undefined : NOW - latest * minute,
  stateAt: NOW - (latest === undefined ? 8 : Math.max(1, latest - 2)) * minute,
}));

type WorkRow = typeof loaded[number];
const active = (t: WorkRow) => readTaskExecution(t.code)?.basis === 'current';
const workOrder: Record<string, number> = { in_progress: 0, waiting: 1, held: 1, queued: 2 };
const delivering = new Set(['pr_ci', 'mq_wait', 'mq_ci', 'releasing', 'installing']);

export const workLife = (t: WorkRow) => lifeOf.task[t.state];
export const workLabel = (t: WorkRow) => states.task[t.state].label;

export const qualifyingWork = (focus: string | null) => loaded
  .filter(t => (!focus || t.project === focus) && (t.waitReason !== 'awaiting result' || active(t) || !!t.stage && delivering.has(t.stage)))
  .sort((a, b) => Number(active(b)) - Number(active(a))
    || (workOrder[a.state] ?? 3) - (workOrder[b.state] ?? 3)
    || (a.startedAt ?? Infinity) - (b.startedAt ?? Infinity) || a.title.localeCompare(b.title));

export const projectFocus = (focus: string | null) => focus === 'FLT' || focus === 'NWK' ? focus : null;
