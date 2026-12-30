// T-FLT-1910 reproduction in the disposable CI PostgreSQL fixture.
// The host simulates memory readings and cleanup. Both servers run the real queue.
import assert from 'node:assert/strict';
import {randomUUID} from 'node:crypto';
import {lit} from '../harness.ts';
import {HOST, MEMBER, REPO, startWorld, type World} from './world.ts';

const upgrade = process.argv.includes('--upgrade');
if (upgrade) {
  assert.equal(process.env.FLEET_CHECK_SCRATCH, '1');
  assert.ok(process.env.FLEET_TRIAL_SERVER?.endsWith('/wait-base-coordinator'));
}
const gib = 2 ** 30;
const groupId = 'wait-bypass';
const ticket = (requestId: string, round: number) => ({requestId, generation: 1, round});
const issued = (reply: {work: {action: string, ticket: ReturnType<typeof ticket>}[]}, requestId: string, action: string) =>
  reply.work.find(work => work.ticket.requestId === requestId && work.action === action)?.ticket.round ?? 0;

async function createAndEnable(w: World, twoHosts = false) {
  const {c, op, until} = w;
  const projectId = 'admission-wait-regression';
  await op('project_create', {id: projectId, requestId: randomUUID(), content: {settings: {
    id: projectId, name: 'WAIT regression', contextFiles: ['rules.md'], execution: {forge: true}, integration: {mode: 'pr'},
    repos: [{id: 'main', remote: `https://github.com/${REPO}.git`, forge: 'github'}],
    environments: [{hostId: HOST, checkoutPath: w.at('checkout')}],
  }, contextFiles: [{path: 'rules.md', text: 'Invented isolated fixture.'}]}});
  const task = await op('task_create', {projectId, title: 'WAIT bypass fixture', expectedOutcome: 'Disposable WAIT check',
    placement: {hostId: HOST, harness: 'codex', model: 'gpt-6.2-sol'}});
  await w.turn('WAIT bypass fixture');
  const executionId = await until('running execution with receipt', 30_000, () =>
    c.sql(`SELECT id FROM execution WHERE task_id=${lit(task.id)} AND kind='agent_run' AND state='running' AND started_at IS NOT NULL`).trim());
  const group = (name: string, fields: object = {}) => op('heavy_command_group_' + name, {groupId, ...fields});
  const other = 'wait-other-host';
  const hosts = [HOST];
  let otherSecret: string | undefined;
  if (twoHosts) {
    const origin = await group('preview', {hosts});
    otherSecret = (await op('hosts_register', {id: other})).secret;
    w.ok('observe second host', await w.host('poll', {
      hostId: other, platform: 'linux', version: origin.hosts[0].version, capabilities: [],
      stores: [], problems: [], activeExecutions: [], projectRoots: [], gitConnections: [],
    }, otherSecret));
    hosts.push(other);
  }
  const plan = await group('preview', {hosts});
  const created = await group('change', {
    action: 'create', hosts, requestId: 'create', revision: plan.revision, planToken: plan.planToken,
  });
  assert.equal(created.result.mode, 'disabled');
  const observed = await group('preview');
  assert.equal(observed.hosts[0].readiness, 'observed');
  const enable = {
    action: 'enable', requestId: 'enable', revision: observed.revision, planToken: observed.planToken,
    verifiedVersion: observed.hosts[0].version, evidence: 'Disposable CI host',
  };
  const enabled = await group('change', enable);
  assert.equal(enabled.result.mode, 'enabled');
  const exchange = async (message: object, secondHost = false) => w.ok('heavy-command', await w.host(
    'heavy-command', {hostId: secondHost ? other : HOST, ...message}, secondHost ? otherSecret : undefined));
  const state = () => JSON.parse(c.sql(`SELECT state FROM heavy_command_group WHERE id=${lit(groupId)}`));
  return {
    exchange, state,
    entry: (id: string) => state().Entries.find((e: {ID: string}) => e.ID === id),
    events: () => c.sql(`SELECT seq, entry FROM heavy_command_group_event WHERE group_id=${lit(groupId)} ORDER BY seq`),
    replayEnable: async () => {
      const replay = await group('change', enable);
      assert.equal(replay.replayed, true);
      assert.deepEqual(replay.result, enabled.result);
    },
    submit: (id: string, gibibytes: number, multiHost = false) => exchange({
      action: 'submit', executionId, ticket: ticket(id, 0), continuation: id,
      demands: (multiHost ? hosts : [HOST]).map(hostId => ({hostId, bytes: gibibytes * gib, unknown: false})),
    }),
    report: (id: string, round: number, result: 'busy' | 'prepared' | 'unmeasured' | 'released',
      remaining = 7, freshness: 'current' | 'legacy' | 'legacy-expired' | 'expired' | 'overlong' = 'current',
      secondHost = false) => {
      const observedAt = Date.now();
      return exchange({action: 'report', ticket: ticket(id, round), answer: {
        result, condition: 'Invented CI host reply', free: remaining * gib, remaining: remaining * gib, limitedBy: '',
        observedAt: result === 'released' || result === 'unmeasured' ? 0
          : observedAt - (freshness === 'legacy-expired' || freshness === 'overlong' ? 121_000 : 1000),
        ...((result === 'busy' || result === 'prepared') && !freshness.startsWith('legacy')
          ? {freshUntil: freshness === 'expired' ? observedAt - 1 : observedAt + 119_000} : {}),
      }}, secondHost);
    },
    stop: (id: string) => exchange({action: 'stop', executionId, ticket: ticket(id, 0)}),
  };
}

async function verifyUpgrade(w: World) {
  const legacy = await createAndEnable(w);
  assert.equal(legacy.state().MaxBypass, 0);
  assert.equal(issued(await legacy.submit('old', 8), 'old', 'prepare'), 1);
  assert.equal(issued(await legacy.submit('fit', 7), 'fit', 'prepare'), 0);
  await legacy.report('old', 1, 'busy', 7, 'legacy');
  assert.equal(issued(await legacy.report('old', 1, 'released'), 'fit', 'prepare'), 0);
  const before = legacy.state(), history = legacy.events();
  assert.deepEqual(before.Entries.map((e: {Round: number}) => e.Round), [1, 0]);
  console.log('WAIT base: created and enabled; MaxBypass=0; rounds [1,0] after acknowledged Busy cleanup');

  await w.halt('SIGTERM', 10_000);
  delete process.env.FLEET_TRIAL_SERVER;
  await w.start();
  await legacy.replayEnable();
  assert.deepEqual(legacy.state(), before);
  assert.equal(issued(await legacy.exchange({action: 'poll'}), 'fit', 'prepare'), 1);
  const adopted = legacy.state();
  assert.deepEqual({...adopted, Entries: [adopted.Entries[0], before.Entries[1]]}, {...before, MaxBypass: 1});
  assert.ok(legacy.events().startsWith(history));
  assert.equal(issued(await legacy.report('fit', 1, 'prepared'), 'fit', 'start'), 1);
  assert.equal(legacy.entry('old').Bypasses, 1);
  await legacy.stop('fit');
  await legacy.report('fit', 1, 'released');
  await legacy.stop('old');
  await legacy.report('old', 2, 'released');
  assert.deepEqual(legacy.state().Entries.map((e: {State: string}) => e.State), ['settled', 'settled']);
  await legacy.replayEnable();
  console.log('WAIT upgrade: preserved stored tickets, history and enable receipt');
}

async function verifyBypass(queue: Awaited<ReturnType<typeof createAndEnable>>, round: number) {
  assert.equal(issued(await queue.report('old', round, 'busy'), 'fit', 'prepare'), 0);
  assert.equal(issued(await queue.report('old', round, 'released'), 'fit', 'prepare'), 1);
  assert.equal(issued(await queue.report('fit', 1, 'busy', 6), 'fit', 'start'), 0);
  await queue.report('fit', 1, 'released');
  assert.equal(queue.entry('old').Bypasses, 0);
  assert.equal(issued(await queue.exchange({action: 'resample'}), 'old', 'prepare'), ++round);
  await queue.report('old', round, 'busy', 7, 'legacy');
  assert.equal(issued(await queue.report('old', round, 'released'), 'fit', 'prepare'), 2);
  assert.equal(issued(await queue.report('fit', 2, 'prepared'), 'fit', 'start'), 2);
  assert.equal(queue.entry('old').Bypasses, 1);
  assert.equal(issued(await queue.submit('next', 3), 'next', 'prepare'), 0);
  assert.equal(issued(await queue.stop('fit'), 'fit', 'release'), 2);
  assert.equal(issued(await queue.report('fit', 2, 'released'), 'old', 'prepare'), ++round);
  assert.equal(issued(await queue.report('old', round, 'busy'), 'next', 'prepare'), 0);
  assert.equal(issued(await queue.report('old', round, 'released'), 'next', 'prepare'), 0);
  assert.equal(issued(await queue.exchange({action: 'resample'}), 'old', 'prepare'), ++round);
  const olderGrant = await queue.report('old', round, 'prepared', 8);
  assert.equal(issued(olderGrant, 'old', 'start'), round);
  assert.equal(issued(olderGrant, 'next', 'prepare'), 1);
  await queue.stop('next');
  await queue.report('next', 1, 'released');
  await queue.stop('old');
  await queue.report('old', round, 'released');
  assert.deepEqual(['old', 'fit', 'next'].map(id => queue.entry(id).State), ['settled', 'settled', 'settled']);
}

async function verifyCurrent(w: World) {
  const fresh = await createAndEnable(w, true);
  assert.equal(fresh.state().MaxBypass, 1);
  assert.equal(issued(await fresh.submit('both-hosts', 8, true), 'both-hosts', 'prepare'), 1);
  assert.equal(issued(await fresh.exchange({action: 'poll'}, true), 'both-hosts', 'prepare'), 1);
  await fresh.submit('smaller', 7);
  await fresh.report('both-hosts', 1, 'busy');
  await fresh.report('both-hosts', 1, 'unmeasured', 0, 'current', true);
  assert.equal(issued(await fresh.report('both-hosts', 1, 'released'), 'smaller', 'prepare'), 0);
  await fresh.report('both-hosts', 1, 'released', 0, 'current', true);
  assert.equal(issued(await fresh.exchange({action: 'poll'}), 'smaller', 'prepare'), 0);
  assert.equal(fresh.entry('both-hosts').Reason, 'unmeasured');
  assert.equal(issued(await fresh.stop('smaller'), 'both-hosts', 'prepare'), 2);
  await fresh.stop('both-hosts');
  await fresh.report('both-hosts', 2, 'released');
  await fresh.report('both-hosts', 2, 'released', 0, 'current', true);
  assert.equal(fresh.entry('both-hosts').State, 'settled');
  assert.equal(issued(await fresh.submit('old', 8), 'old', 'prepare'), 1);
  await fresh.submit('fit', 7);
  await fresh.report('old', 1, 'unmeasured');
  assert.equal(issued(await fresh.report('old', 1, 'released'), 'fit', 'prepare'), 0);
  assert.equal(issued(await fresh.exchange({action: 'resample'}), 'old', 'prepare'), 2);
  await fresh.report('old', 2, 'busy', 7, 'expired');
  assert.equal(issued(await fresh.report('old', 2, 'released'), 'fit', 'prepare'), 0);
  assert.equal(issued(await fresh.exchange({action: 'resample'}), 'old', 'prepare'), 3);
  await fresh.report('old', 3, 'busy', 7, 'legacy-expired');
  assert.equal(issued(await fresh.report('old', 3, 'released'), 'fit', 'prepare'), 0);
  assert.equal(issued(await fresh.exchange({action: 'resample'}), 'old', 'prepare'), 4);
  await fresh.report('old', 4, 'busy', 7, 'overlong');
  assert.equal(issued(await fresh.report('old', 4, 'released'), 'fit', 'prepare'), 0);
  assert.equal(issued(await fresh.exchange({action: 'resample'}), 'old', 'prepare'), 5);
  await verifyBypass(fresh, 5);
  assert.equal((await w.ask('heavy_command_group_preview', {groupId}, MEMBER)).status, 403);
  console.log('WAIT candidate: Unmeasured and expired Busy fenced younger; refusal spent zero, grant spent one; older went next');
}

const w = await startWorld();
try {
  if (upgrade) await verifyUpgrade(w);
  else await verifyCurrent(w);
} finally {
  await w.stop();
}
