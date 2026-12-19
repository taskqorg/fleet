import assert from 'node:assert/strict';
import { test } from 'node:test';
import { countLiveProjectTasks } from '../../app/src/live-project-counts.ts';

test('a running paused task does not consume a waiting task from Open', () => {
  const projects = countLiveProjectTasks([
    {projectId: 'alpha', state: 'paused', pauseReason: 'paused by operator', activeState: 'running'},
    {projectId: 'alpha', state: 'waiting', pauseReason: null},
    {projectId: 'paused-only', state: 'paused', pauseReason: null},
  ]);
  assert.deepEqual(projects.get('alpha'), {running: 1, open: 1, queued: 0});
  assert.deepEqual(projects.get('paused-only'), {running: 0, open: 1, queued: 0});
});

test('wire Held tasks count once in Queue with or without an active execution', () => {
  const tasks = [
    {projectId: 'alpha', state: 'paused', pauseReason: 'held', activeState: 'running'},
    {projectId: 'alpha', state: 'paused', pauseReason: 'held', activeState: null},
    {projectId: 'alpha', state: 'queued', pauseReason: null, activeState: 'preparing'},
    {projectId: 'alpha', state: 'in_progress', pauseReason: null, activeState: 'preparing'},
    {projectId: 'alpha', state: 'waiting', pauseReason: null, activeState: 'running'},
    {projectId: 'alpha', state: 'in_progress', pauseReason: null, activeState: null},
    {projectId: null, state: 'paused', pauseReason: null},
  ];
  const projects = countLiveProjectTasks(tasks);
  assert.deepEqual(projects.get('alpha'), {running: 2, open: 1, queued: 3});
  assert.deepEqual(projects.get(null), {running: 0, open: 1, queued: 0});
  assert.equal([...projects.values()].reduce((n, row) => n + row.running + row.open + row.queued, 0), tasks.length);
  assert.equal(countLiveProjectTasks([]).size, 0);
});
