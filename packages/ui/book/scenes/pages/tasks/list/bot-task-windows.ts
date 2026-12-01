import { NOW } from '../../../../clock.ts';
import { botBucket, botTasks, type ManagedTask } from './task-fixture.ts';

type Bucket = 'active' | 'waiting' | 'history';
const groups: Bucket[] = ['active', 'waiting', 'history'];
const groupState = { active: 'in_progress', waiting: 'waiting', history: 'completed' } as const;
const label = { active: 'Active', waiting: 'Waiting', history: 'Historical' };
const anchor = { active: 'T-FLT-8150', waiting: 'T-FLT-8151', history: 'T-FLT-8152' };
const selectionFixtures = new Set(['T-FLT-8148', 'T-FLT-8153', 'T-FLT-8154', 'T-FLT-8155', 'T-FLT-8311']);
const min = 60_000;
const observedAt = Date.parse('2026-12-06T21:08:00Z');
const facts = (updated: string, executionCount: number) => ({
  updatedAt: NOW - Math.max(0, observedAt - Date.parse(updated)), openQuestions: 0, executionCount,
});
const fleetFacts = {
  active: facts('2026-12-06T17:40:00Z', 1),
  waiting: facts('2026-12-06T17:47:00Z', 0),
  history: facts('2026-12-06T20:12:00Z', 1),
};
const fleetCursors = [undefined, 'fixture-bot-task-window-2', 'fixture-bot-task-window-3'] as const;
export type BotTaskScope = 'FLT' | 'ARC';
export const botWindowCursor = (scope: BotTaskScope, loadedPages: number) =>
  scope === 'FLT' ? fleetCursors[loadedPages] : undefined;
export const isBotWindowPosition = (scope: BotTaskScope, pages: number, cursor?: string) =>
  Number.isInteger(pages) && pages >= 1 && pages <= (scope === 'FLT' ? fleetCursors.length : 1)
    && cursor === (scope === 'FLT' ? fleetCursors[pages - 1] : undefined);

const fleetWindows = [[12, 12, 26], [1, 10, 39], [0, 0, 6]].map((counts, page) =>
  groups.flatMap((bucket, group): ManagedTask[] => {
    const originals = page === 0 ? botTasks.filter(item => botBucket(item.state) === bucket)
      .toSorted((a,b) => Number(selectionFixtures.has(b.code)) - Number(selectionFixtures.has(a.code)))
      .slice(0, Math.min(counts[group] - 1, 4)) : [];
    return Array.from({ length: counts[group] }, (_, i) => {
      const original = originals[i - 1];
      if (original) return original;
      const observed = i === 0 && page === 0;
      return {
        code: observed ? anchor[bucket] : page === 2 && i === 0 ? 'T-FLT-8156' : page === 2 && i === 5 ? 'T-FLT-8157'
          : 'T-FLT-' + (99300 + page * 160 + group * 50 + i),
        title: label[bucket] + ' task sample ' + (page * 50 + i + 1),
        project: 'FLT', state: page === 2 && i === 0 ? 'failed' : observed && bucket === 'waiting' ? 'paused' : groupState[bucket],
        updatedAt: NOW - (8 + page * 65 + group * 3 + i) * min,
        openQuestions: bucket === 'waiting' && i % 3 === 0 ? 1 : 0,
        executionCount: bucket === 'history' ? 2 : 1,
        linkKind: observed || page === 2 ? 'created' : (i % 4 === 0 ? 'continued' : 'managed'),
        ...(observed ? fleetFacts[bucket] : {}),
      };
    });
  }));
const archiveTasks: ManagedTask[] = Array.from({ length: 4 }, (_, i) => ({
  code: i === 0 ? 'T-ARC-8158' : 'T-ARC-' + (99300 + i),
  title: 'Historical ARC task sample ' + (i + 1),
  project: 'ARC', state: i === 0 ? 'failed' : 'completed',
  updatedAt: NOW - (14 + i) * min, openQuestions: 0, executionCount: 1, linkKind: 'managed',
  ...(i === 0 ? facts('2026-12-04T22:43:08.331877Z', 7) : {}),
}));

export const botWindowRows = (scope: 'FLT' | 'ARC', pages: number) => scope === 'ARC' ? archiveTasks : fleetWindows.slice(0,pages).flat();
export const botWindowTask = (code: string) => [...fleetWindows.flat(), ...archiveTasks].find(t => t.code === code);
