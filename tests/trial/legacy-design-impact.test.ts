import assert from 'node:assert/strict';
import {randomUUID} from 'node:crypto';
import {test} from 'node:test';
import {lit, startCoordinator} from '../harness.ts';

test('T-FLT-961 declares design impact on a legacy Fleet task and preserves its requirements', {timeout: 25_000}, async t => {
  const c = await startCoordinator({name: 'legacy-impact'});
  t.after(c.stop);
  const owner = 'owner@trial.test';
  async function op(name: string, body: object, status = 200) {
    const response = await fetch(`${c.base}/api/ops/${name}`, {
      method: 'POST', signal: t.signal, headers: {
        authorization: `Bearer ${c.secret}`, 'x-fleet-person': owner, 'content-type': 'application/json',
      }, body: JSON.stringify(body),
    });
    const result = await response.json();
    assert.equal(response.status, status, JSON.stringify(result));
    return result;
  }
  await op('project_create', {requestId: randomUUID(), id: 'fleet', content: {
    // No designer: the released task must not start a design run before the acceptance request (T-FLT-1125 default roles).
    settings: {id: 'fleet', name: 'Fleet', contextFiles: ['rules.md'], roles: {designer: 'none'}},
    contextFiles: [{path: 'rules.md', text: 'Invented legacy declaration fixture.'}],
  }});

  for (const earlier of [[], ['Keep the report', {earlier: ['review', 'review']}]]) {
    const taskId = randomUUID();
    c.sql(`INSERT INTO task (id,project_id,title,state,state_before_pause,pause_reason,held_by,completion_requirements)
      VALUES (${lit(taskId)},'fleet','Invented legacy task','paused','queued','held',${lit(owner)},${lit(earlier)});`);
    const before = await op('task_get', {taskId});
    assert.deepEqual(before.completionRequirements, earlier);
    const requirements = earlier.length ? {visualImpact: 'visual', legacyRequirements: earlier} : {visualImpact: 'visual'};
    for (let attempt = 0; attempt < 2; attempt++) {
      const updated = await op('task_update', {taskId, visualImpact: 'visual'});
      assert.deepEqual(updated.completionRequirements, requirements);
    }
    const read = await op('task_get', {taskId});
    assert.deepEqual(read.completionRequirements, requirements);
    assert.equal(read.visualStage, 'design');
    assert.equal(read.state, 'paused');
    assert.equal(read.heldBy, owner);
    if (earlier.length) {
      await op('task_release', {taskId});
      const refusal = await op('task_request_acceptance', {taskId}, 409);
      assert.equal(refusal.message, 'awaiting completion policy correction (authorized task operator)');
    }
  }
});
