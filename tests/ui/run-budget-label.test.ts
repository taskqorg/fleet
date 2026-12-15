// The run budget label of /live and the task page (docs/contracts/task-lifecycle.md#run-budget, T-FLT-1062).
import assert from 'node:assert/strict';
import test from 'node:test';
import { liveWorkStatus, runBudgetText } from '../../app/src/task-facts.ts';

test('the reached run budget reads "run budget reached (N runs)", absent without a count', () => {
  assert.equal(runBudgetText(15), 'run budget reached (15 runs)');
  assert.equal(runBudgetText(null), undefined);
  assert.equal(runBudgetText(undefined), undefined);
});

test('the Live work-status line leads with the budget and keeps the run work after it', () => {
  assert.equal(liveWorkStatus(15, undefined), 'run budget reached (15 runs)');
  assert.equal(liveWorkStatus(15, 'Nothing landed since start, 2 hours'), 'run budget reached (15 runs) · Nothing landed since start, 2 hours');
  assert.equal(liveWorkStatus(null, 'Nothing landed since start, 2 hours'), 'Nothing landed since start, 2 hours');
  assert.equal(liveWorkStatus(undefined, undefined), undefined);
});
