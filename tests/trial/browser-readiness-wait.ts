// One-time base/head evidence for T-FLT-1917 using the real coordinator and its migrated PostgreSQL.
import assert from 'node:assert/strict';
import {randomUUID} from 'node:crypto';
import {lit} from '../harness.ts';
import {HOST, REPO, startWorld} from './world.ts';

assert.equal(process.env.FLEET_CHECK_SCRATCH, '1');
const base = process.argv.includes('--base');
if (base) assert.ok(process.env.FLEET_TRIAL_SERVER?.endsWith('/readiness-base-coordinator'));

const groupId = 'readiness-wait';
const peer = 'readiness-peer';
const passive = 'passive-readiness';
const active = 'execution-command';
const gib = 2 ** 30;
const ticket = (requestId: string, round = 0) => ({requestId, generation: 1, round});
const w = await startWorld();
try {
  const {c, op, until} = w;
  const projectId = 'readiness-wait-proof';
  await op('project_create', {id: projectId, requestId: randomUUID(), content: {settings: {
    id: projectId, name: 'Readiness wait proof', contextFiles: ['rules.md'], execution: {forge: true}, integration: {mode: 'pr'},
    repos: [{id: 'main', remote: `https://github.com/${REPO}.git`, forge: 'github'}],
    environments: [{hostId: HOST, checkoutPath: w.at('checkout')}],
  }, contextFiles: [{path: 'rules.md', text: 'Invented isolated fixture.'}]}});
  const task = await op('task_create', {projectId, title: 'Readiness wait fixture', expectedOutcome: 'Disposable admission proof',
    placement: {hostId: HOST, harness: 'codex', model: 'gpt-6.2-sol'}});
  await w.turn('Readiness wait fixture');
  const executionId = await until('running execution with receipt', 30_000, () =>
    c.sql(`SELECT id FROM execution WHERE task_id=${lit(task.id)} AND kind='agent_run' AND state='running' AND started_at IS NOT NULL`).trim());

  const origin = await op('heavy_command_group_preview', {groupId, hosts: [HOST]});
  const peerSecret = (await op('hosts_register', {id: peer})).secret;
  w.ok('observe peer', await w.host('poll', {
    hostId: peer, platform: 'linux', version: origin.hosts[0].version, capabilities: [],
    stores: [], problems: [], activeExecutions: [], projectRoots: [], gitConnections: [],
  }, peerSecret));
  const hosts = [HOST, peer];
  const plan = await op('heavy_command_group_preview', {groupId, hosts});
  await op('heavy_command_group_change', {
    groupId, action: 'create', hosts, requestId: 'create', revision: plan.revision, planToken: plan.planToken,
  });
  const observed = await op('heavy_command_group_preview', {groupId});
  const enabled = await op('heavy_command_group_change', {
    groupId, action: 'enable', requestId: 'enable', revision: observed.revision, planToken: observed.planToken,
    verifiedVersion: origin.hosts[0].version, evidence: 'Disposable Linux CI hosts',
  });
  assert.equal(enabled.result.mode, 'enabled');

  const call = (message: object, fromPeer = false) =>
    w.host('heavy-command', {hostId: fromPeer ? peer : HOST, ...message}, fromPeer ? peerSecret : undefined);
  const exchange = async (message: {action: string; [field: string]: unknown}) => w.ok(message.action, await call(message));
  const submit = {
    action: 'submit', ticket: ticket(passive), continuation: passive,
    demands: [{hostId: HOST, bytes: gib, unknown: false}],
  };
  const worldState = () => JSON.parse(c.sql(`SELECT state FROM heavy_command_group WHERE id=${lit(groupId)}`));
  const events = (id: string) => c.sql(`SELECT entry->>'State' FROM heavy_command_group_event
    WHERE group_id=${lit(groupId)} AND entry->>'ID'=${lit(id)} ORDER BY seq`).trim();
  const wait = (id: string) => c.sql(`SELECT execution_id, host_id, project_id, resumed_at IS NOT NULL FROM heavy_command_wait
    WHERE group_id=${lit(groupId)} AND request_id=${lit(id)} AND generation=1`).trim();

  if (base) {
    const rejected = await call(submit);
    assert.equal(rejected.status, 409, JSON.stringify(rejected.body));
    assert.match(rejected.body.message, /execution no longer owns the heavy command/);
    assert.equal((worldState().Entries ?? []).length, 0);
    assert.equal(events(passive), '');
    console.log('Base reproduced: passive submit returned 409 and rolled back the queue and group event');
  } else {
    assert.equal((await call({...submit, continuation: 'incorrect'})).status, 400);
    const passiveReport = (result: 'prepared' | 'released') => ({
      action: 'report', ticket: ticket(passive, 1),
      answer: {result, condition: 'Invented host observation', free: 4 * gib, remaining: 3 * gib, limitedBy: '',
        observedAt: Date.now(), freshUntil: Date.now() + 30_000},
    });
    const issued = (reply: {work: {action: string; ticket: ReturnType<typeof ticket>}[]}, id: string, action: string) =>
      reply.work.find(item => item.ticket.requestId === id && item.action === action)?.ticket;

    const preparing = await exchange(submit);
    assert.equal(preparing.state, 'preparing');
    assert.equal(preparing.continuation, passive);
    assert.deepEqual(issued(preparing, passive, 'prepare'), ticket(passive, 1));
    assert.equal((await call({action: 'status', ticket: ticket(passive)}, true)).status, 404);
    assert.equal((await call({action: 'stop', ticket: ticket(passive)}, true)).status, 404);
    assert.equal((await call(passiveReport('prepared'), true)).status, 409);

    const activeRequest = {executionId, ticket: ticket(active)};
    const queued = await exchange({...submit, ...activeRequest, continuation: active});
    assert.equal(queued.state, 'waiting');
    assert.equal(issued(queued, active, 'prepare'), undefined);
    assert.equal(wait(active), `${executionId}|${HOST}|${projectId}|f`);

    const granted = await exchange(passiveReport('prepared'));
    assert.deepEqual(issued(granted, passive, 'start'), ticket(passive, 1));
    assert.deepEqual(issued(granted, active, 'prepare'), ticket(active, 1));
    assert.equal((await exchange({action: 'status', ticket: ticket(passive)})).state, 'granted');
    const stopping = await exchange({action: 'stop', ticket: ticket(passive)});
    assert.equal(stopping.state, 'draining');
    assert.deepEqual(issued(stopping, passive, 'release'), ticket(passive, 1));
    await exchange(passiveReport('released'));
    assert.equal((await exchange({action: 'status', ticket: ticket(passive)})).state, 'settled');

    assert.deepEqual(issued(await exchange({...passiveReport('prepared'), ticket: ticket(active, 1)}), active, 'start'),
      ticket(active, 1));
    assert.equal(wait(active), `${executionId}|${HOST}|${projectId}|t`);
    await exchange({action: 'stop', ...activeRequest});
    await exchange({...passiveReport('released'), ticket: ticket(active, 1)});

    const entry = worldState().Entries.find((item: {ID: string}) => item.ID === passive);
    assert.equal(entry.BrowserReadiness, true);
    assert.equal(entry.Execution, `browser-readiness:${passive}`);
    assert.equal(entry.State, 'settled');
    assert.equal(entry.Released[HOST], true);
    assert.equal(events(passive), 'preparing\ngranted\ndraining\nsettled');
    assert.equal(c.sql(`SELECT count(*) FROM heavy_command_wait
      WHERE group_id=${lit(groupId)} AND request_id=${lit(passive)}`).trim(), '0');
    console.log('Candidate verified: passive prepare/grant/release, stored queue and events, host and continuation fences, no passive wait, execution wait resumed');
  }
} finally {
  await w.stop();
}
