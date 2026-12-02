import type { Harness, Life } from '../../../../../src/index.ts';
import { NOW } from '../../../../fixtures.ts';

const minute = 60_000;
const hour = 60 * minute;

type Stall = { reason: string; since: number; tone: 'danger' | 'attention' };
type Task = { code: string; title: string; state: Life; stall?: Stall; started?: number; attempts?: number; agent?: Harness };

// Invented presentation data. The coordinator will own which tasks and timestamps qualify.
export const tasks: readonly Task[] = [
  { code: 'T-DEMO-274', title: 'Verify the Linux release', state: 'queued',
    stall: { reason: 'No eligible runner', since: NOW - 43 * minute, tone: 'danger' } },
  { code: 'T-DEMO-263', title: 'Review the nightly backup report', state: 'waiting', started: NOW - 4 * hour, attempts: 2, agent: 'codex',
    stall: { reason: 'No recent activity', since: NOW - 2 * hour, tone: 'danger' } },
  { code: 'T-DEMO-268', title: 'Confirm the publish window', state: 'waiting', started: NOW - 10 * hour, agent: 'claude',
    stall: { reason: 'Answer overdue', since: NOW - 6 * hour, tone: 'attention' } },
  { code: 'T-DEMO-272', title: 'Check the summary', state: 'working', started: NOW - 8 * minute, agent: 'codex' },
  { code: 'T-DEMO-277', title: 'Prepare release notes', state: 'waiting', started: NOW - hour, agent: 'codex' },
];
