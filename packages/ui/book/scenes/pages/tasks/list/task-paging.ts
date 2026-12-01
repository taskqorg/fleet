import type { Ops } from '../../../../../src/index.ts';
import { NOW } from '../../../../clock.ts';
import { taskPage, type RowModel } from './task-fixture.ts';

// Private task_page read projection. The preview keeps the existing row adapter
// and passes nextAfter back unchanged with the same scope.
type TaskPage = Ops['task_page'];
type Cursor = [string, string, string];
type Page = Pick<TaskPage['reply'], 'total'> & { tasks: RowModel[]; nextAfter: Cursor | null };
export type TaskPageWindow = Page & { scope: string; reads: number; duplicates: number };

const pageSize = 100;
const total = 231;
const minute = 60_000;
const subjects = ['check a route', 'review a result', 'confirm a label', 'compare a list'] as const;
const states = ['in_progress', 'waiting', 'queued', 'completed'] as const;
const existing = taskPage.filter(task => task.project === 'FLT').length;

export const pagingRows: RowModel[] = Array.from({ length: total - existing }, (_, index) => {
  const changedAt = NOW - (index < 110 ? 14 * minute + index * 4000 : 30 * minute + (index - 110) * 10000);
  const state = states[index % states.length];
  return {
    code: 'T-FLT-' + (981000 + index),
    title: 'Fixture readback ' + (index + 1) + ' · ' + subjects[index % subjects.length],
    project: 'FLT', state, changedAt, createdAt: changedAt - 50 * minute, priority: index < 12 ? 'urgent' : 'normal', access: 'read',
    reason: state === 'waiting' ? 'Waiting for a fixture reviewer.' : undefined,
  };
});

const tokens = ['8bca56d18ead', 'f045980cb531'] as const;
const cursor = (scope: string, index: number): Cursor => ['fixture-task-page', scope, tokens[index]];

function readPage(tasks: RowModel[], scope: string, { after }: Pick<TaskPage['request'], 'after'>): Page {
  const index = !after ? 0 : tokens.findIndex((_, i) => cursor(scope, i).every((part, j) => part === after[j])) + 1;
  if (after && index === 0) throw new Error('Cursor does not belong to this fixture scope');
  const start = index * pageSize;
  const end = start + pageSize;
  return {
    // One overlapping boundary row on the terminal page exercises stable deduplication
    // while keeping each response at the contract's 100-row limit.
    tasks: tasks.slice(index === 2 ? start - 1 : start, end),
    nextAfter: end < tasks.length ? cursor(scope, index) : null,
    total: tasks.length,
  };
}

export function firstTaskPage(tasks: RowModel[], scope: string): TaskPageWindow {
  return { ...readPage(tasks, scope, { after: null }), scope, reads: 1, duplicates: 0 };
}

export function nextTaskPage(tasks: RowModel[], window: TaskPageWindow): TaskPageWindow {
  if (!window.nextAfter) return window;
  const next = readPage(tasks, window.scope, { after: window.nextAfter });
  const byCode = new Map(window.tasks.map(task => [task.code, task]));
  for (const task of next.tasks) if (!byCode.has(task.code)) byCode.set(task.code, task);
  return {
    ...next, scope: window.scope, tasks: [...byCode.values()], reads: window.reads + 1,
    duplicates: window.duplicates + window.tasks.length + next.tasks.length - byCode.size,
  };
}
