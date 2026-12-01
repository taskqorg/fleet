import { question as contextualQuestion, task as contextualTask } from './context-fixture.ts';
import { isFinished as isFinishedState, readTaskPriority, states, type Stage, type StateOf, type TaskPriority } from '../../../../../src/index.ts';
import { NOW } from '../../../../clock.ts';

import type { Ops } from '../../../../../src/index.ts';
import { projectFacetFixture } from './project/data.ts';
import { projectId as harborId } from './project/model.ts';
import { archiveId } from './project/paths.ts';

export type Operation = 'Pause' | 'Release' | 'Continue' | 'Cancel';
export type Surface = 'catalogue' | 'project' | 'bot';
type TaskState = StateOf<'task'>;
type Access = 'write' | 'read';
export type CoreTask = {
  code: string;
  title: string;
  project: string;
  state: TaskState;
  reason?: string;
};
export type PageTask = CoreTask & {
  startedAt?: number;
  updatedAt: number;
  createdAt: number;
  priority: TaskPriority;
  agent?: string;
  host?: string;
  executions?: number;
  delivery?: Stage;
  spend: number | null;
  unconfirmed?: boolean;
  access: Access;
  beforePause?: TaskState;
};
export type ManagedTask = CoreTask & {
  priority?: TaskPriority;
  updatedAt: number;
  openQuestions: number;
  executionCount: number;
  linkKind: 'managed' | 'created' | 'continued';
};
export type RowModel = CoreTask & {
  changedAt?: number;
  createdAt?: number;
  priority?: TaskPriority;
  agent?: string;
  host?: string;
  attempts?: number;
  questions?: number;
  linkKind?: ManagedTask['linkKind'];
  delivery?: Stage;
  spend?: number | null;
  unconfirmed?: boolean;
  access: Access | 'not-in-list';
  beforePause?: TaskState;
};

const min = 60_000;
const pageTask = (code: string, title: string, state: TaskState, age: number, extra: Partial<PageTask> = {}): PageTask => ({
  code, title, project: 'FLT', state, startedAt: NOW - age * min, updatedAt: NOW - (age / 3) * min,
  createdAt: NOW - (age + 15) * min, priority: 'normal', agent: 'codex', host: 'managed Linux', executions: 1, spend: null, access: 'write', ...extra,
});

// Invented task responses. Each operation gets only its own projection.
export const taskPage: PageTask[] = [
  pageTask('T-FLT-8137', contextualQuestion.title.replace('Accept the result of: ', ''), 'waiting', 75, { access: 'read', executions: undefined }),
  pageTask(contextualTask.code, contextualTask.title, 'held', 9, { access: 'read', executions: undefined, agent: undefined, host: undefined, priority: 'urgent' }),
  pageTask('T-FLT-8148', 'UI verification for the task return path', 'in_progress', 26, { executions: 2, spend: 0.34, priority: 'background' }),
  pageTask('T-FLT-8153', 'UI verification for the confirmation copy', 'held', 41, { reason: 'Waiting for the project lead to confirm the wording.', executions: 0, agent: undefined, host: undefined, priority: 'urgent' }),
  pageTask('T-FLT-8154', 'UI verification for the results links', 'completed', 138, { executions: 2, spend: 0.81, delivery: 'merged' }),
  pageTask('T-FLT-8155', 'UI verification for a disconnected runner', 'in_progress', 52, { reason: 'The runner has stopped reporting.', unconfirmed: true, access: 'read', executions: undefined }),
  pageTask('T-FLT-8186', 'Review the runner summary', 'paused', 84, { reason: 'Paused for the next maintenance window.', beforePause: 'in_progress' }),
  pageTask('T-FLT-96703', 'Queue the next browser readback', 'queued', 8, { access: 'read', executions: 0, startedAt: undefined }),
  pageTask('T-FLT-96704', 'Check the browser readback after a failed run', 'failed', 86, { access: 'read', reason: 'The fixture run exited before saving its result.' }),
  pageTask('T-FLT-96705', 'Cancel the duplicate browser readback', 'cancelled', 92, { access: 'read' }),
  pageTask('T-NWK-22', 'UI verification for the delivery dashboard', 'in_progress', 15, { project: 'NWK', access: 'read', spend: 0.17 }),
  ...[
    'queued work on a phone', 'delivery links', 'an empty project', 'project switcher', 'long titles in grouped lists',
    'keyboard-only navigation', 'saved views', 'a retry after reconnect', 'pinned rows', 'the narrow list layout',
    'waiting on a dependency', 'an unavailable optional value', 'task shares', 'a suspended conversation',
    'the last run summary', 'task priority', 'the detail header', 'the library return path', 'task codes in search',
    'archived results', 'a changed query', 'task timestamps', 'a restricted project', 'a reordered list',
    'state counters', 'the project preview', 'the final readback', 'a released task', 'a completed check',
    'the work queue', 'scroll after returning', 'the fallback focus',
  ].map((subject, index) => pageTask(`T-FLT-${8300 + index}`, `UI verification for ${subject}`, index % 8 === 4 ? 'waiting' : 'in_progress', 96 + index * 5, {
    updatedAt: NOW - (18 + index) * min,
    reason: index % 8 === 4 ? 'Waiting for a reviewer.' : undefined,
  })),
];

export const botTasks: ManagedTask[] = taskPage.filter(t => t.project === 'FLT' && t.code !== contextualTask.code && t.code !== 'T-FLT-8137' && !t.code.startsWith('T-FLT-9670')).map((t, index) => ({
  code: t.code, title: t.title, project: t.project, state: t.state, reason: t.reason,
  updatedAt: t.updatedAt, priority: t.priority, executionCount: t.code === 'T-FLT-8155' ? 1 : t.executions ?? 0,
  openQuestions: t.code === 'T-FLT-8153' ? 1 : 0,
  linkKind: index % 6 === 1 ? 'continued' : index % 6 === 2 ? 'created' : 'managed',
}));

export function scopedPage(code: string | undefined, params: URLSearchParams): RowModel[] | undefined {
  const projectId = code === 'TST' ? harborId : code === 'ARC' ? archiveId : undefined;
  if (!projectId || !code) return undefined;
  const reply = projectFacetFixture('task_page', { filter: { projectId: [projectId] } },
    { role: params.get('role') === 'reader' ? 'reader' : 'holder', state: params.get('fixture'), fixtures: [] });
  const records = (reply?.data as Ops['task_page']['reply'] | undefined)?.tasks ?? [];
  return records.flatMap(t => {
    const state = t.state === 'paused' && t.pauseReason === 'held' ? 'held' : t.state;
    if (!t.code || !Object.hasOwn(states.task, state)) return [];
    return [{
      code: t.code, title: t.title, project: code, state: state as TaskState,
      reason: t.pauseReason === 'held' ? 'Held by ' + (t.heldByName ?? 'the fixture holder') : t.waitReason ?? undefined,
      changedAt: Date.parse(t.updatedAt), createdAt: Date.parse(t.createdAt), priority: readTaskPriority(t.priority),
      attempts: typeof t.executions === 'number' ? t.executions : undefined, spend: null, access: 'read',
    }];
  });
}

export const overviewExecutions = [
  { title: 'Verify browser return state', startedAt: NOW - 26 * min },
  { title: 'Recheck the delivered result', startedAt: NOW - 62 * min },
];

export const botBucket = (s: TaskState) =>
  s === 'queued' || s === 'in_progress' ? 'active'
    : s === 'waiting' || s === 'held' || s === 'paused' ? 'waiting'
      : 'history';

export const isFinished = (s: TaskState) => isFinishedState('task', s);

export function projectRow(task: PageTask): RowModel {
  const { code, title, project, state, reason, updatedAt, createdAt, priority, agent, host, executions, delivery, spend, unconfirmed, access, beforePause } = task;
  return { code, title, project, state, reason, changedAt: updatedAt, createdAt, priority, agent, host, attempts: executions, delivery, spend, unconfirmed, access, beforePause };
}

export function botRow(task: ManagedTask): RowModel {
  const { code, title, project, state, reason, updatedAt, priority, executionCount, openQuestions, linkKind } = task;
  return { code, title, project, state, reason, changedAt: updatedAt, priority, attempts: executionCount, questions: openQuestions, linkKind, access: 'not-in-list' };
}

export function eligibility(task: RowModel, action: Operation, stale: boolean) {
  if (task.access === 'not-in-list') return 'Open the project task to check available actions.';
  if (task.access === 'read') return 'This caller has read-only access to the task.';
  if (stale) return 'Refresh the task list before changing work.';
  if (isFinished(task.state)) return 'The task is finished.';
  if (action === 'Pause' && (task.state === 'held' || task.state === 'paused')) return 'The task is already on hold.';
  if (action === 'Release' && task.state !== 'held') return 'The task is not held.';
  if (action === 'Continue' && task.state !== 'paused' && task.state !== 'held') return 'The task is not paused.';
  return undefined;
}
