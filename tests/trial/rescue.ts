// The recovery drill for a full host (FLT-137), run by hand on the smoke's disposable world: the real coordinator and
// executor, a stub harness and forge. Every slot of the host is taken; the approved task alone gets one more.
//
//   node tests/trial/rescue.ts      needs go/bin/fleet-{coordinator,executor,gateway}
//
// The other failure mode, a stopped coordinator, is TestInstall/stopped_coordinator in go/update; the procedure for both
// is docs/contracts/fleet-operations.md#emergency-delivery.
import assert from 'node:assert/strict';
import {randomUUID} from 'node:crypto';
import {lit} from '../harness.ts';
import {HOST, MEMBER, REPO, startWorld} from './world.ts';

process.on('SIGTERM', () => process.exit(143));
const w = await startWorld();
const {c, op, ask, until} = w;
const project = 'rescue-stand';
// The machine's free memory is not under test, and inside a capped work scope it is under Fleet's admission floor.
w.hooks.add((path, body) => { if (path === '/api/hosts/poll' && body?.load) Object.assign(body.load, {memFree: 20 * 2 ** 30, memTotal: 30 * 2 ** 30}); });
const sql = (query: string) => c.sql(query).trim();
// The task's run: its state and, while it waits, the reason dispatch gives.
const run = (taskId: string) => sql(`SELECT state || ' | ' || coalesce(data->>'waitDetail', '') FROM execution WHERE kind='agent_run' AND task_id=${lit(taskId)}`);
const task = async (marker: string) => (await op('task_create', {projectId: project, title: `Drill ${marker}`, expectedOutcome: 'Nothing.'})).id as string;
const full = (taskId: string) => until(`the concurrency wait of ${taskId}`, 30_000, () => run(taskId).includes('concurrency limit (1/1 active)'));

try {
  await op('project_create', {id: project, requestId: randomUUID(), content: {
    settings: {id: project, name: 'Rescue stand', contextFiles: ['rules.md'], execution: {forge: true}, integration: {mode: 'pr'},
      repos: [{id: 'main', remote: `https://github.com/${REPO}.git`, forge: 'github'}], environments: [{hostId: HOST, checkoutPath: w.at('checkout')}]},
    contextFiles: [{path: 'rules.md', text: 'invented'}]}});
  await op('hosts_update', {id: HOST, maxConcurrent: 1});
  await task('drill:holder');
  const holder = await w.turn('drill:holder');
  const other = await task('drill:other'), rescue = await task('drill:rescue');
  await full(other);
  await full(rescue);
  console.log(`full    other: ${run(other)}\n        rescue: ${run(rescue)}`);

  const refused = await ask('hosts_update', {id: HOST, rescueTaskId: rescue}, MEMBER);
  assert.equal(refused.status, 404, JSON.stringify(refused.body)); // to them the host does not exist
  assert.match(run(rescue), /concurrency limit/);
  assert.equal((await ask('hosts_update', {id: HOST, rescueTaskId: randomUUID()})).status, 404);
  console.log('refused a person who does not hold the host and an unknown task (404)');

  assert.equal((await op('hosts_update', {id: HOST, rescueTaskId: rescue})).host.rescueTaskId, rescue);
  const recovery = await w.turn('drill:rescue');
  await until('the other task waiting behind both runs', 30_000, () => run(other).includes('concurrency limit (2/1 active)'));
  // A waiting run is stored as preparing too: the ones without a wait reason are the two that hold slots.
  assert.equal(sql(`SELECT count(*) FROM execution WHERE kind='agent_run' AND state IN ('preparing', 'running') AND coalesce(data->>'waitDetail', '')=''`), '2');
  console.log(`granted rescue: ${run(rescue)}\n        other: ${run(other)}`);

  assert.equal((await op('hosts_update', {id: HOST, rescueTaskId: null})).host.rescueTaskId, undefined);
  const recoveryRun = sql(`SELECT id FROM execution WHERE kind='agent_run' AND task_id=${lit(rescue)}`);
  await recovery.tool('fleet', 'worker_done', {outcome: 'succeeded', summary: 'Recovered.'});
  recovery.finish('Recovered.');
  const end = await until('the end of the recovery run', 30_000, () => /^(succeeded|failed|unknown|cancelled)$/.exec(sql(`SELECT state FROM execution WHERE id=${lit(recoveryRun)}`))?.[0]);
  await full(other);
  console.log(`ended   rescue: ${end}\n        other: ${run(other)}`);
  holder.finish('Done.');
  console.log('rescue drill: pass');
} catch (e) {
  console.log(sql(`SELECT kind, state, data->>'waitDetail', data->>'problem' FROM execution`), '\n', sql(`SELECT code, state, title FROM task`));
  throw e;
} finally {
  await w.stop();
}
