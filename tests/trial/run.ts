// The smoke: the real coordinator, executor and gateway once through the paths whose failure costs most
// (tests/README.md). One fresh database on the machine's test PostgreSQL, a stub harness and a stub forge (world.ts); the
// steps run in order, share their data, and the first failure ends the run.
//
//   node tests/trial/run.ts      needs go/bin/fleet-{coordinator,executor,gateway}, the app bundle (pnpm run app:bundle)
//                                and Playwright's Chromium (S9)
//
// Environment (all optional): FLEET_TRIAL_SERVER, FLEET_TEST_PGDATA and FLEET_TEST_PGPORT as in tests/harness.ts;
// FLEET_TRIAL_NAME, a database of its own when several runs share one checkout; FLEET_TRIAL_VERBOSE=1 shows the
// executor's log.
// Prints the time of each step and one line `trial-run setup_ms=… tests_ms=… teardown_ms=… total_ms=… result=pass|fail`.
import assert from 'node:assert/strict';
import {randomUUID} from 'node:crypto';
import {readFileSync, writeFileSync} from 'node:fs';
import {join} from 'node:path';
import type {ExecutionsRunnersReply} from '../../contracts/generated/ops.ts';
import {hostCommand, lit} from '../harness.ts';
import {readGrant} from './grant.ts';
import {reads} from './reads.ts';
import {HOST, MEMBER, OWNER, REPO, startWorld} from './world.ts';

const t0 = performance.now();
process.on('SIGTERM', () => process.exit(143)); // run the fixture's exit handlers on the CI deadline
console.log('trial: starting setup');
const w = await startWorld();
const {c, op, ask, until} = w;
const t1 = performance.now();
let failed = false;
async function step(name: string, fn: () => Promise<void>) {
  if (failed) return;
  const at = performance.now();
  console.log(`trial: starting ${name}`);
  try { await fn(); console.log(`ok   ${name} ${Math.round(performance.now() - at)} ms`); }
  catch (e) { failed = true; console.log(`FAIL ${name} ${Math.round(performance.now() - at)} ms\n`, e); }
}

// Project B is not granted to MEMBER; every text of it holds MARK, so a reply that holds MARK shows B.
const B = 'trial-b', MARK = 'zebrawood';
const HOUR_MS = 3_600_000;
const sql = (query: string) => c.sql(query).trim();
const state = (executionId: string) => sql(`SELECT state FROM execution WHERE id=${lit(executionId)}`);
// succeeds: the run ended, and well; else the error says why it did not.
const succeeds = async (executionId: string) => {
  const end = await until(`the end of run ${executionId}`, 60_000, () => /^(succeeded|failed|unknown|cancelled)$/.exec(state(executionId))?.[0]);
  assert.equal(end, 'succeeded', end === 'succeeded' ? '' : sql(`SELECT data FROM execution WHERE id=${lit(executionId)}`).replace(/.*("problem|"error|"report)/s, '$1').slice(0, 2000));
};
const count = (query: string) => Number(sql(`SELECT count(*) FROM ${query}`));
// What the executor really sent, and the start commands it was given, for S5 to send once more.
const sent: {path: string, executionId: string, raw: Buffer}[] = [], given = new Map<string, any>(), again: any[] = [];
w.hooks.add((path, body, raw) => {
  if (/\/(events|receipts)$/.test(path)) sent.push({path: path.replace('/api/hosts/', ''), executionId: body.executionId, raw});
  if (path === '/api/hosts/poll') return reply => { for (const x of reply.commands ?? []) if (x.kind === 'start') given.set(x.executionId, x); reply.commands = [...reply.commands ?? [], ...again.splice(0)]; return reply; };
});
// A second host: it holds a poll while the coordinator stops, and has a command of its own beside the subscription host's.
const IDLE = {platform: 'darwin', load: {memFree: 15 * 2 ** 30, memTotal: 30 * 2 ** 30}, capabilities: ['native-fork'], stores: [], problems: []};
const idleSecret = (await op('hosts_register', {id: 'idle-host'})).secret;
const idlePoll = (query = '') => w.host('poll' + query, IDLE, idleSecret);
let first = {taskId: '', code: '', sessionId: '', executionId: '', artifactId: ''};

await step('S1 start: health while the startup work waits on a lock, a stop within 10 s, and a second start on the same database', async () => {
  const health = async () => { const r = await fetch(c.base + '/api/health', {signal: AbortSignal.timeout(3_000)}); return [r.status, (await r.json()).database]; };
  assert.deepEqual(await health(), [200, 'ok']);
  await until('the stream', 10_000, () => w.changes.ready());
  const held = idlePoll('?wait=25s'); held.catch(() => {});
  await until('the held poll', 10_000, () => count(`host_observation WHERE id='idle-host'`) === 1);
  w.ok('poll', await idlePoll()); // a whole poll later the first one is past its reads and waits
  assert.deepEqual(await health(), [200, 'ok']);
  await w.halt('SIGTERM', 10_000);
  w.ok('the poll that was held at the stop', await held);
  const locker = w.session();
  try {
    await locker.query('BEGIN; LOCK TABLE task IN ACCESS EXCLUSIVE MODE;');
    const start = w.start(); start.catch(() => {});
    // Any blocked coordinator query proves startup is running under contention. A named query can
    // time out at pool admission when other startup reads hit this lock first.
    await locker.query(`DO $$ BEGIN
      WHILE NOT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND usename = 'fleet_app' AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))
      LOOP PERFORM pg_sleep(0.02), pg_stat_clear_snapshot(); END LOOP; END $$;`);
    assert.deepEqual(await health(), [200, 'ok']);
    await locker.query('ROLLBACK;');
    await start;
  } finally { await locker.end(); }
});

await step('S4 main chain: a queued task is started, run by the executor, returns a file, is accepted, and the stream reports it', async () => {
  await op('project_create', {id: B, requestId: randomUUID(), content: {
    settings: {id: B, name: 'Zebrawood', contextFiles: ['rules.md'], execution: {forge: true}, integration: {mode: 'pr'},
      repos: [{id: 'main', remote: `https://github.com/${REPO}.git`, forge: 'github'}], environments: [{hostId: HOST, checkoutPath: w.at('checkout')}]},
    contextFiles: [{path: 'rules.md', text: MARK}]}});
  // Fleet starts a queued task by itself; a session_start beside it would be a second run of the task.
  // Simulate low free space on the disposable executor's poll. Dispatch writes the real refusal and later starts the same run.
  const lowDisk = (path: string, body: any) => {
    if (path === '/api/hosts/poll' && body) {
      body.load = {...body.load, diskFree: 1, diskTotal: 100e9, diskSampleAt: Date.now()};
    }
  };
  w.hooks.add(lowDisk);
  const placement = {hostId: HOST, harness: 'codex', model: 'gpt-6.2-sol'};
  const task = await op('task_create', {projectId: B, title: `Make a ${MARK} file, smoke:file`, expectedOutcome: 'One file.', placement});
  assert.deepEqual(task.placement, placement);
  try {
    await until('the recorded disk refusal for the task run', 30_000, () => count(`route_decision r JOIN execution e ON e.id=r.execution_id
      WHERE e.task_id=${lit(task.id)} AND e.host_id IS NULL AND r.candidates @> '[{"host":"${HOST}","cause":"host:${HOST}:disk_budget"}]'`) > 0);
    const queued = await op('task_get', {taskId: task.id});
    assert.deepEqual(queued.placement, placement);
    assert.match(queued.waitReason, /disk|free space/i);

  } finally {
    w.hooks.delete(lowDisk);
  }
  const turn = await w.turn('smoke:file');
  const seriesArgs = {metric: 'tasks_completed', hours: 24, toMs: Math.floor(Date.now() / HOUR_MS) * HOUR_MS};
  const taskHistory = await turn.tool('fleet', 'live_host_history', {hostId: HOST, hours: 24, toMs: seriesArgs.toMs});
  assert.equal(taskHistory.hourly.points.length, 24);
  const activityArgs = {hostId: HOST, hours: 24, toMs: seriesArgs.toMs, activityVersion: 1};
  const agentActivity = await turn.tool('fleet', 'live_host_history', activityArgs);
  const webActivity = await op('live_host_history', {...activityArgs, projectIds: [B]});
  assert.deepEqual(agentActivity.activity, webActivity.activity);
  const agentSeries = await turn.tool('fleet', 'analytics_series', seriesArgs);
  const webSeries = await op('analytics_series', {...seriesArgs, projectIds: [B]});
  assert.deepEqual(agentSeries.scope.projectIds, [B]);
  assert.equal(agentSeries.revision, webSeries.revision);
  const point = agentSeries.points.at(-1);
  const agentExpansion = await turn.tool('fleet', 'analytics_series_expand', {
    metric: seriesArgs.metric, fromMs: point.observation.fromMs, revision: point.revision,
  });
  assert.deepEqual(agentExpansion.point, point);
  await assert.rejects(turn.tool('fleet', 'analytics_series', {...seriesArgs, projectIds: ['desiign']}), /outside the session focus/);
  const liveRequest = {window: {from: seriesArgs.toMs - 24 * HOUR_MS, to: seriesArgs.toMs}, triad: true};
  const agentLive = await turn.tool('fleet', 'analytics_live_indices', liveRequest);
  const webLive = await op('analytics_live_indices', {...liveRequest, projectId: B});
  assert.deepEqual(agentLive.scope, webLive.scope);
  const closedHours = (reply: any) => [reply.flow, reply.lead, reply.cost, reply.waste];
  assert.deepEqual(closedHours(agentLive), closedHours(webLive));
  await assert.rejects(turn.tool('fleet', 'analytics_live_indices', {...liveRequest, projectIds: ['desiign', B]}), /outside the session focus/);
  const livePrefs = await op('person_settings_get', {});
  await op('person_settings_set', {focus: ['desiign'], ignored: [B]});
  try {
    const ignoredLive = await turn.tool('fleet', 'analytics_live_indices', liveRequest);
    assert.deepEqual(ignoredLive.scope.excludeProjectIds, [B]);
    assert.equal(ignoredLive.recentAgentWorkMs, 0);
    assert.ok(ignoredLive.flow.every((hour: any) => hour.eligible === 0 && hour.closedTasks === 0));
  } finally {
    await op('person_settings_set', {focus: livePrefs.focus, ignored: livePrefs.ignored});
  }
  const [executionId, sessionId] = sql(`SELECT id, session_id FROM execution WHERE kind='agent_run' AND task_id=${lit(task.id)}`).split('|');
  await until('the confirmed start', 5_000, () => count(`execution WHERE id=${lit(executionId)} AND started_at IS NOT NULL`) === 1);
  const detail = await op('task_get', {taskId: task.id});
  assert.deepEqual(detail.placement, placement);
  const actual = detail.executions.find((run: any) => run.id === executionId);
  assert.deepEqual([actual.hostId, actual.harness, actual.model], [placement.hostId, placement.harness, placement.model]);

  const startSeries = {...seriesArgs, metric: 'executions_started', projectIds: [B]};
  assert.ok((await turn.tool('fleet', 'analytics_series', startSeries)).recent15m.value > 0);
  const prefs = await op('person_settings_get', {});
  await op('person_settings_set', {focus: ['desiign'], ignored: [B]});
  try {
    assert.equal((await turn.tool('fleet', 'analytics_series', startSeries)).recent15m.value, 0);
    await assert.rejects(turn.tool('fleet', 'analytics_series_expand', {
      metric: seriesArgs.metric, fromMs: point.observation.fromMs, revision: point.revision,
    }), /Point revision changed/);
  } finally {
    await op('person_settings_set', {focus: prefs.focus, ignored: prefs.ignored});
  }
  writeFileSync(join(turn.output, 'result.txt'), `invented ${MARK} result`);
  await turn.tool('fleet', 'worker_done', {outcome: 'succeeded', summary: `The ${MARK} file is ready.`});
  turn.finish(`The ${MARK} file is ready.`);
  await succeeds(executionId);
  const artifactId = await until('the returned file in the store', 20_000, async () => (await op('artifact_list', {executionId})).artifacts?.find((a: any) => a.state === 'stored')?.id);
  const {deliveredResult, code} = await until('the delivered result', 20_000, async () => { const t = await op('task_get', {taskId: task.id}); return t.deliveredResult && t; });
  assert.deepEqual(deliveredResult.artifactIds, [artifactId]);
  assert.equal((await op('task_accept', {taskId: task.id, resultId: deliveredResult.resultId})).state, 'completed');
  await until('the accepted task and its run on the stream', 5_000, () => [task.id, executionId, sessionId].every(id => w.changes.seen.some(e => e.id === id)));
  const at = w.changes.seen.find(e => e.id === executionId).seq, resumed = w.stream(OWNER, at);
  await until('the changes after a cursor', 5_000, () => resumed.seen.some(e => e.id === task.id));
  await resumed.close();
  assert.ok(!resumed.seen.some(e => e.seq === w.changes.seen[0].seq), 'a resumed stream does not start over');
  first = {taskId: task.id, code, sessionId, executionId, artifactId};
  // A script step of a project's pipeline: dispatched to the host, run by the executor, and the run ends with its output.
  await op('definition_draft_put', {kind: 'pipeline', id: 'coding-task', baseRevision: 1, content: {pipeline: {id: 'coding-task', version: 2,
    steps: [{id: 'write', kind: 'script', command: `echo '{}' > "$FLEET_OUTPUT_DIR/output.json"`}]}}});
  const {runId} = await op('pipeline_run_create', {pipelineId: 'coding-task', projectId: B, requestId: randomUUID(), draft: true});
  await succeeds(runId);
});

let second = {taskId: '', sessionId: '', executionId: ''};
await step('S5 repeat: the same start, event batch, receipt, answer and finished command, sent again, change nothing', async () => {
  const newest = sql(`SELECT max(event_seq) FROM event WHERE execution_id=${lit(first.executionId)}`); // a later event of the run may still come
  const rows = () => sql(`SELECT (SELECT md5(string_agg(concat(id, event_seq, type, payload), '' ORDER BY event_seq)) FROM event WHERE execution_id=${lit(first.executionId)} AND event_seq <= ${newest}), state, started_at, ended_at, data->>'report' FROM execution WHERE id=${lit(first.executionId)}`);
  const before = rows(), repeats = sent.filter(x => x.executionId === first.executionId);
  assert.ok(['events', 'receipts'].every(p => repeats.some(x => x.path === p)));
  const last = repeats.findLast(x => x.path === 'receipts');
  for (const x of repeats) { // a receipt the run has passed is refused; the last one and every event batch are taken again
    const {status} = await w.host(x.path, x.raw);
    assert.ok(status === 200 || status === 409 && x.path === 'receipts' && x !== last, `${x.path} again: ${status}`);
  }
  const {commandId} = JSON.parse(last!.raw.toString()), event = {seq: Number(newest), type: 'x', timestamp: 1, data: {}};
  assert.deepEqual([
    (await w.host('receipts', {commandId, executionId: first.executionId, status: 'invented'})).status,
    (await w.host('events', {executionId: first.executionId, events: [{...event, id: 'other'}]})).status,
  ], [400, 409], 'an unknown status, and another event under a stored number');
  assert.equal(rows(), before);
  again.push(given.get(first.executionId)); // the executor finds it finished: w.turns is counted at the end

  const requestId = randomUUID(), title = `Repeat ${MARK}`;
  const same = async (name: string, body: object, id: string) => { const all = [...await Promise.all(Array.from({length: 8}, () => op(name, body))), await op(name, body)]; assert.equal(new Set(all.map(x => x[id])).size, 1, name); return all.find(x => x.executionId) ?? all[0]; };
  const {id: taskId} = await same('task_create', {projectId: B, requestId, title, held: true}, 'id');
  assert.equal(count(`task WHERE title=${lit(title)}`), 1);
  assert.equal((await op('task_get', {taskId})).placement, undefined);
  const held = await op('task_create', {projectId: B, title: 'Invented held placement', held: true, placement: {hostId: HOST},
    expectedOutcome: 'The check after installation is not part of this task. Verify the Tasks page after installation. The check is made elsewhere.'});
  assert.equal(held.liveCheckHint, undefined);
  const edited = await op('task_update', {taskId: held.id, placement: {harness: 'codex', model: 'gpt-6.2-sol'}});
  assert.deepEqual(edited.placement, {hostId: HOST, harness: 'codex', model: 'gpt-6.2-sol'});
  assert.equal((await ask('task_update', {taskId: held.id, placement: {harness: 'claude'}})).status, 400);
  const cleared = await op('task_update', {taskId: held.id, placement: {hostId: '', harness: ''}});
  assert.deepEqual(cleared.placement, {model: 'gpt-6.2-sol'});
  const cancelled = await op('task_cancel', {taskId: held.id});
  assert.equal(cancelled.state, 'cancelled');
  assert.deepEqual(cancelled.placement, cleared.placement);
  assert.equal(count(`execution WHERE task_id=${lit(held.id)}`), 0);
  const promisedCheck = 'After installation, open the Tasks page in a real browser and verify that it loads.';
  const waitingPlacement = await op('task_create', {projectId: B, title: 'Invented queued placement', held: true,
    placement: {hostId: 'idle-host'}, expectedOutcome: `${promisedCheck} The browser check for the Hosts page is covered separately.`});
  assert.equal(waitingPlacement.created, true);
  assert.match(waitingPlacement.liveCheckHint, /completionRequirements\.liveCheck.*at installation/);
  assert.ok(waitingPlacement.liveCheckHint.includes(`“${promisedCheck}”`));
  const released = await op('task_release', {taskId: waitingPlacement.id});
  assert.equal(released.state, 'queued');
  assert.equal(released.liveCheckHint, waitingPlacement.liveCheckHint);
  const waitingRun = await until('the required host cannot take the task', 20_000, async () => {
    const detail = await op('task_get', {taskId: waitingPlacement.id});
    return detail.waitReason && detail.executions.find((x: any) => x.state === 'preparing' && !x.hostId);
  });
  const stoppedPlacement = await op('task_cancel', {taskId: waitingPlacement.id});
  assert.equal(stoppedPlacement.state, 'cancelled');
  assert.equal(state(waitingRun.id), 'cancelled');
  assert.equal(count(`command WHERE execution_id=${lit(waitingRun.id)} AND kind='start'`), 0);
  const {sessionId, executionId} = await same('session_start', {requestId, projectId: B, profileId: 'coding-worker', text: 'smoke:repeat'}, 'sessionId');
  const turn = await w.turn('smoke:repeat');
  const {id: questionId} = await turn.tool('fleet', 'question_ask', {requestId: randomUUID(), text: `May the ${MARK} work be published?`});
  turn.finish('Waiting for the answer.');
  await succeeds(executionId);
  await Promise.all([1, 2].map(() => op('question_answer', {questionId, answer: 'smoke:publish now'})));
  await w.turn('smoke:publish');
  assert.equal(count(`execution WHERE kind='agent_run' AND session_id=${lit(sessionId)}`), 2, 'one run for nine starts, one for two answers');
  second = {taskId, sessionId, executionId: sql(`SELECT id FROM execution WHERE kind='agent_run' AND session_id=${lit(sessionId)} AND id<>${lit(executionId)}`)};
});

await step('S7 publish: the first receipt is lost; one push, one pull request, one receipt that names the remote head', async () => {
  const turn = await w.turn('smoke:publish');
  writeFileSync(join(turn.cwd, 'work.txt'), 'invented\n');
  w.git(turn.cwd, 'add', 'work.txt'); w.git(turn.cwd, 'commit', '-qm', 'work');
  let receipts = 0;
  const lose = (path: string) => path !== '/api/hosts/publishing/record' ? undefined : (reply: any) => ++receipts === 1 ? undefined : reply;
  w.hooks.add(lose);
  await turn.tool('project-publishing', 'publish_draft', {requestId: 'smoke-publish', title: `The ${MARK} change`, body: 'Invented.'});
  await until('the receipt sent again', 30_000, () => receipts >= 2);
  w.hooks.delete(lose);
  turn.finish('Published.');
  await succeeds(second.executionId);
  const branch = 'fleet/' + second.sessionId, head = w.git(w.at('remote.git'), 'rev-parse', 'refs/heads/' + branch);
  assert.equal(head, w.git(turn.cwd, 'rev-parse', 'HEAD'), 'the remote has the commit of the run\'s own worktree');
  assert.equal(w.git(w.at('checkout'), 'status', '--porcelain'), '', 'the checkout is untouched');
  assert.equal(readFileSync(w.at('bin/push.log'), 'utf8').trim().split('\n').length, 1, 'one push');
  assert.equal(JSON.parse(readFileSync(w.at('bin/pulls.json'), 'utf8')).length, 1, 'one pull request');
  const records = (await op('publishing_status', {projectId: B})).records;
  assert.deepEqual(records.map((r: any) => [r.branch, r.number, r.headSha]), [[branch, 1, head]]);
});

let ids: Record<string, unknown> = {};
await step('S2 read sweep: every read operation of the contracts answers on the data of the run, none with a server error', async () => {
  const now = Date.now(), iso = (ms: number) => new Date(ms).toISOString(), botId = randomUUID();
  await op('bot_settings_save', {botId, projectId: B, baseRevision: 0, settings: {name: `${MARK} manager`, purpose: MARK, profileId: 'pm'}});
  c.sql(`INSERT INTO telegram_room(id,chat_id,kind,title,project_hint) VALUES('trial-room',-1,'group',${lit(MARK + ' room')},${lit(B)});
    INSERT INTO telegram_link(code,email) VALUES(${lit(MARK + '-link')},${lit(OWNER)})`);
  ids = {projectId: B, taskId: first.taskId, code: first.code, sessionId: first.sessionId, conversationId: first.sessionId, executionId: first.executionId, previous: first.executionId, artifactId: first.artifactId,
    botId, hostId: HOST, host: HOST, key: {session: first.sessionId}, scopeId: first.taskId, rowIds: [first.taskId], messageId: sql(`SELECT id FROM message WHERE session_id=${lit(first.sessionId)} LIMIT 1`),
    questionId: sql('SELECT id FROM question LIMIT 1'), roomId: 'trial-room', window: {from: now - 864e5, to: now + 1}, from: iso(now - 864e5), until: iso(now + 1), query: MARK, q: MARK, text: 'see ' + first.code, harness: 'codex', view: 'home_view', number: 1, branch: 'main'};
  const all = reads(ids), wrong: string[] = []; let answered = 0, held = 0;
  await Promise.all(all.map(async ({name, body}) => {
    const r = await ask(name, body), text = JSON.stringify(r.body);
    if (r.status >= 500) wrong.push(`${name} ${JSON.stringify(body)}: ${r.status} ${text}`);
    if (r.status === 200) { answered++; if (text.toLowerCase().includes(MARK)) held++; } else if (process.env.FLEET_TRIAL_VERBOSE) console.log(`     ${name}: ${r.status} ${text.slice(0, 160)}`);
  }));
  console.log(`     ${all.length} reads, ${answered} answered 200, ${held} show project B`);
  assert.deepEqual(wrong, []);
  assert.ok(answered >= all.length * 0.75, 'the sweep reads real rows, not refusals');
  assert.ok(held >= 20, 'the sweep reaches project B, or S3 proves nothing');

  const ownerRunners: ExecutionsRunnersReply = await op('executions_runners', {});
  const memberRunners: ExecutionsRunnersReply = await op('executions_runners', {}, MEMBER);
  const taskRun = ownerRunners.runs.find(run => run.id === first.executionId);
  const standalone = ownerRunners.runs.find(run => run.id === second.executionId);
  assert.ok(taskRun && standalone);
  assert.deepEqual([taskRun.projectId, taskRun.taskId, standalone.projectId, standalone.taskId, standalone.sessionId],
    [B, first.taskId, B, null, second.sessionId]);
  assert.ok(memberRunners.runs.every(run => run.projectId !== B && run.id !== first.executionId && run.id !== second.executionId));
  const excludeProjectIds = [B];
  const allowed = new Set((await op('executions_list', {excludeProjectIds, limit: 500})).executions.map((run: {id: string}) => run.id));
  for (const run of [taskRun, standalone]) {
    assert.equal(allowed.has(run.id), !excludeProjectIds.includes(run.projectId ?? '-'), 'ignore works for an execution with or without a task');
  }

  // Replay the task produced by S4 across a UTC midnight, then restore its real acceptance timestamp.
  const accepted = sql(`SELECT accepted_at FROM task WHERE id=${lit(first.taskId)}`);
  const midnight = Math.floor(now / (24 * HOUR_MS)) * 24 * HOUR_MS - 24 * HOUR_MS;
  const request = {projectIds: [B], metric: 'tasks_completed', hours: 24, toMs: midnight + HOUR_MS};
  const before = await op('analytics_series', request);
  assert.equal(before.points.length, 24);
  const setAcceptance = (at: string) => c.sql(`UPDATE task SET accepted_at=${lit(at)} WHERE id=${lit(first.taskId)}`);
  const oldPoint = before.points.at(-1);
  const expand = {projectIds: [B], metric: request.metric, fromMs: midnight, revision: oldPoint.revision};
  try {
    setAcceptance(iso(midnight));
    const after = await op('analytics_series', request);
    const point = after.points.at(-1);
    assert.equal(after.current.coverage, 'partial');
    assert.equal(after.current.toMs, after.asOfMs);
    assert.equal(after.recent15m.coverage, 'complete');
    assert.equal(after.recent15m.fromMs, after.asOfMs - 15 * 60_000);
    assert.equal(after.recent15m.toMs, after.asOfMs);
    assert.equal(after.points.at(-2).observation.toMs, midnight);
    assert.equal(after.points.at(-2).observation.value, 0);
    assert.deepEqual(point.observation, {fromMs: midnight, toMs: midnight + HOUR_MS, value: 1, sampleCount: 1, coverage: 'complete'});
    assert.equal(point.evidenceKey, oldPoint.evidenceKey);
    assert.notEqual(point.revision, oldPoint.revision);
    assert.equal((await op('analytics_series', request)).revision, after.revision);
    assert.equal((await ask('analytics_series_expand', expand)).status, 409);
    expand.revision = point.revision;
    assert.deepEqual((await op('analytics_series_expand', expand)).tasks, [{taskId: first.taskId}]);
    const detail = await op('analytics_series_expand', {...expand, detail: {mode: 'same_object', taskId: first.taskId}});
    const run = detail.detail.items.find((x: any) => x.kind === 'execution');
    assert.deepEqual([run.projectId, run.taskId, run.executionId, run.hostId, run.harness], [B, first.taskId, first.executionId, HOST, 'codex']);
    assert.ok(Date.parse(run.at) >= midnight + HOUR_MS, 'object links cross UTC hours');
    const refusal = detail.detail.items.find((x: any) => x.kind === 'disk_refusal');
    assert.deepEqual([refusal.projectId, refusal.taskId, refusal.executionId, refusal.hostId, refusal.status],
      [B, first.taskId, first.executionId, HOST, 'disk_budget']);
    const sameHour = await op('analytics_series_expand', {...expand, detail: {mode: 'same_hour'}});
    assert.equal(sameHour.detail.mode, 'same_hour');
    assert.ok(!sameHour.detail.items.some((x: any) => x.executionId === first.executionId));
    // Replay the retained dispatch decision within this hour for the reverse host read.
    const [decision, decisionAt] = sql(`SELECT id,at FROM route_decision WHERE execution_id=${lit(first.executionId)}
      AND candidates @> '[{"host":"${HOST}","cause":"host:${HOST}:disk_budget"}]' ORDER BY id LIMIT 1`).split('|');
    const reverse = {...expand, detail: {mode: 'same_hour', hostId: HOST}};
    try {
      c.sql(`UPDATE route_decision SET at=${lit(iso(midnight))} WHERE id=${lit(decision)}`);
      const host = (await op('analytics_series_expand', reverse)).detail;
      assert.equal(host.mode, 'same_object');
      assert.ok(host.items.some((x: any) => x.taskId === first.taskId && x.executionId === first.executionId && x.hostId === HOST));
    } finally {
      c.sql(`UPDATE route_decision SET at=${lit(decisionAt)} WHERE id=${lit(decision)}`);
    }
    assert.equal((await ask('analytics_series_expand', {...reverse, detail: {...reverse.detail, hostId: 'missing-trial-host'}})).status, 404);
    const memberRequest = {...request, projectIds: ['desiign']};
    const memberPoint = (await op('analytics_series', memberRequest, MEMBER)).points.at(-1);
    assert.equal((await ask('analytics_series_expand', {...reverse, projectIds: memberRequest.projectIds,
      revision: memberPoint.revision}, MEMBER)).status, 404);

    const week = await op('analytics_series', {...request, hours: 168});
    assert.deepEqual(week.points.slice(-24), after.points);
    const observation = async (projectIds: string[], excludeProjectIds: string[] = [], person = OWNER) =>
      (await op('analytics_series', {...request, projectIds, excludeProjectIds}, person)).points.at(-1).observation;
    const outside = await observation(['desiign']);
    assert.deepEqual([outside.value, outside.outside], [0, 1]);
    const multi = await observation(['desiign', B]);
    assert.deepEqual([multi.value, multi.outside], [1, undefined]);
    const all = await observation([]);
    assert.deepEqual([all.value, all.outside], [1, undefined]);
    const ignoredAll = await observation([], [B]);
    assert.deepEqual([ignoredAll.value, ignoredAll.outside], [0, undefined]);
    const ignoredFocus = await observation([B], [B]);
    assert.deepEqual([ignoredFocus.value, ignoredFocus.outside], [0, undefined]);
    const own = await observation(['desiign'], [], MEMBER);
    assert.deepEqual([own.value, own.outside], [0, undefined]);
    const window = {from: request.toMs - 24 * HOUR_MS, to: request.toMs};
    const getLive = (ids: string[], person = OWNER) => op('analytics_live_indices', {window, triad: true, projectIds: ids}, person);
    const a = await getLive(['desiign']);
    assert.equal(a.scopeVersion, 1);
    assert.equal(a.asOfMs, a.recentAgentWorkAt);
    assert.equal(a.flow.at(-1).closedTasks, 0);
    assert.equal(a.flow.at(-1).outsideClosedTasks, 1);
    const both = await getLive([B, 'desiign', B]);
    assert.deepEqual(both.scope.projectIds, ['desiign', B]);
    assert.equal(both.flow.at(-1).outsideClosedTasks, undefined);
    assert.equal(both.flow.at(-1).closedTasks, 1);
    assert.equal(both.cost.at(-1).completedTasks, 1);
    assert.equal((await getLive(['desiign'])).flow.at(-1).outsideClosedTasks, 1);
    assert.equal((await getLive(['desiign'], MEMBER)).flow.at(-1).outsideClosedTasks, undefined);
    assert.equal((await ask('analytics_live_indices', {window, projectIds: [B]}, MEMBER)).status, 404);
    for (const selection of [{projectIds: []}, {excludeProjectIds: []}]) {
      assert.equal((await ask('analytics_live_indices', {window, projectId: B, ...selection})).status, 400);
    }
    const long = await op('analytics_live_indices', {window: {...window, from: request.toMs - 168 * HOUR_MS}, triad: true, projectIds: [B, 'desiign']});
    for (const series of ['flow', 'cost', 'waste']) assert.deepEqual(long[series].slice(-24), both[series]);
    assert.deepEqual(long.lead?.filter((hour: any) => Date.parse(hour.from) >= window.from), both.lead);

    const prefs = await op('person_settings_get', {});
    const createdAt = sql(`SELECT created_at FROM task WHERE id=${lit(first.taskId)}`);
    c.sql(`UPDATE task SET created_at=${lit(iso(midnight - HOUR_MS))} WHERE id=${lit(first.taskId)}`);
    try {
      const time = await op('analytics_task_time', {window, projectIds: [B, 'desiign']});
      assert.ok(time.tasks.some((row: any) => row.id === first.taskId));
      const settingReadFrom = w.changes.seen.length;
      await op('person_settings_set', {focus: ['desiign'], ignored: [B]});
      await until('the Ignore change invalidates Live and Time reads', 5_000, () => w.changes.seen.slice(settingReadFrom).some(c =>
        c.kind === 'setting-change' && c.touches?.includes('analytics_live_indices') && c.touches?.includes('analytics_task_time')));
      const saved = await op('analytics_series', {...request, projectIds: ['desiign']});
      assert.equal(saved.points.at(-1).observation.outside, undefined);
      assert.deepEqual(saved.scope.excludeProjectIds, [B]);
      const savedLive = await getLive(['desiign']);
      assert.deepEqual(savedLive.scope.excludeProjectIds, [B]);
      assert.equal(savedLive.flow.at(-1).outsideClosedTasks, undefined);
      for (const ids of [[], [B, 'desiign']]) {
        const live = await getLive(ids);
        assert.equal(live.flow.at(-1).closedTasks, 0);
        assert.equal(live.cost.at(-1).completedTasks, 0);
        const time = await op('analytics_task_time', {window, projectIds: ids});
        assert.ok(!time.tasks.some((row: any) => row.id === first.taskId));
      }
      assert.equal((await observation([])).value, 0);
      assert.equal((await ask('analytics_series_expand', expand)).status, 409);
      const outsideExpansion = {...expand, projectIds: ['desiign'], group: 'outside', revision: saved.points.at(-1).outsideRevision};
      assert.deepEqual((await op('analytics_series_expand', outsideExpansion)).tasks, []);
      assert.equal((await ask('analytics_series_expand', {...outsideExpansion, detail: {mode: 'same_object', taskId: first.taskId}})).status, 404);
      assert.deepEqual((await op('analytics_series_expand', {...outsideExpansion, detail: {mode: 'same_hour'}})).detail.items, []);

    } finally {
      await op('person_settings_set', {focus: prefs.focus, ignored: prefs.ignored});
      c.sql(`UPDATE task SET created_at=${lit(createdAt)} WHERE id=${lit(first.taskId)}`);
    }
    assert.equal((await ask('analytics_series', {...request, projectIds: ['unknown-series-project']})).status, 404);
    assert.equal((await ask('analytics_series', request, MEMBER)).status, 404);
    assert.equal((await ask('analytics_series_expand', expand, MEMBER)).status, 404);
    c.sql(`UPDATE task SET project_id=NULL WHERE id=${lit(first.taskId)}`);
    assert.equal((await getLive(['-'])).flow.at(-1).closedTasks, 1);
    const unassigned = await observation(['-']);
    assert.deepEqual([unassigned.value, unassigned.outside], [1, undefined]);
    const excludedUnassigned = await observation([], ['-']);
    assert.deepEqual([excludedUnassigned.value, excludedUnassigned.outside], [0, undefined]);
  } finally {
    c.sql(`UPDATE task SET project_id=${lit(B)}, accepted_at=${lit(accepted)} WHERE id=${lit(first.taskId)}`);
  }

  // Keep a real executor-written identity and make its recorded interval cross the 24 h boundary.
  // A second host's newer rows exhaust the runner feed while this host's history stays readable.
  const activityEnd = Math.floor(now / HOUR_MS) * HOUR_MS;
  const activityHour = activityEnd - 24 * HOUR_MS;
  const fixturePrefix = 'trial-live-activity-load-';
  const originalTimes = sql(`SELECT started_at,ended_at FROM execution WHERE id=${lit(first.executionId)}`).split('|');
  try {
    c.sql(`UPDATE execution SET started_at=${lit(iso(activityHour - 600_000))}, ended_at=${lit(iso(activityHour + 600_000))}
      WHERE id=${lit(first.executionId)}`);
    c.sql(`INSERT INTO execution (id,kind,state,observation,project_id,host_id,started_at,ended_at)
      SELECT ${lit(fixturePrefix)} || n, e.kind,e.state,e.observation,e.project_id,'trial-other-host',
        now()-interval '30 minutes',now()-interval '29 minutes'
      FROM execution e CROSS JOIN generate_series(1,510) AS n WHERE e.id=${lit(first.executionId)}`);
    const feed: ExecutionsRunnersReply = await op('executions_runners', {});
    assert.equal(feed.runs.length, 500);
    assert.ok(!feed.runs.some(row => row.id === first.executionId));
    const request = {hostId: HOST, toMs: activityEnd, activityVersion: 1, projectIds: [B]};
    for (const hours of [24, 168]) {
      const {activity} = await op('live_host_history', {...request, hours});
      const run = activity.rows.find((row: {id: string}) => row.id === first.executionId);
      assert.deepEqual([activity.fromMs, activity.toMs, run.startedAt, run.endedAt],
        [activityEnd - hours * HOUR_MS, activityEnd, activityHour - 600_000, activityHour + 600_000]);
      assert.ok(activity.rows.every((row: {id: string}) => !row.id.startsWith(fixturePrefix)));
      const detail = await op('live_host_history', {...request, hours, activityHourMs: activityHour});
      assert.ok(detail.activity.rows.some((row: {id: string}) => row.id === first.executionId));
    }
    const denseHour = activityHour + HOUR_MS;
    const insert = (ids: string, from: number | null, end: number, kind: string) => c.sql(`
      INSERT INTO execution (id,kind,state,observation,project_id,host_id,task_id,started_at,ended_at)
      SELECT ${lit(fixturePrefix)} || n, '${kind}'::execution_kind,e.state,e.observation,e.project_id,e.host_id,e.task_id,
        ${from == null ? 'NULL' : lit(iso(from))},${lit(iso(end))}
      FROM execution e CROSS JOIN generate_series(${ids}) AS n WHERE e.id=${lit(first.executionId)}`);
    insert('511,570', denseHour + 600_000, denseHour + 720_000, 'agent_run');
    insert('571,571', null, denseHour + 2 * HOUR_MS, 'host_job');
    const overview = (await op('live_host_history', {...request, hours: 24})).activity;
    assert.equal(overview.rows.filter((row: {id: string}) => row.id.startsWith(fixturePrefix)).length, 60);
    const bucket = (hourMs: number, track: string) => overview.tracks.find((row: any) => row.hourMs === hourMs && row.track === track);
    assert.deepEqual([bucket(activityHour, 'task').starts, bucket(activityHour, 'task').overlaps], [0, 1]);
    assert.deepEqual([bucket(denseHour + HOUR_MS, 'job').coverage, bucket(denseHour + HOUR_MS, 'job').starts], ['complete', 0]);
    assert.deepEqual([bucket(denseHour + 2 * HOUR_MS, 'job').coverage, bucket(denseHour + 2 * HOUR_MS, 'job').untimed], ['missing', 1]);
    const detailRequest = {...request, hours: 24, activityHourMs: denseHour};
    const firstPage = (await op('live_host_history', detailRequest)).activity;
    const secondPage = (await op('live_host_history', {...detailRequest, activityAfter: firstPage.next})).activity;
    assert.deepEqual([firstPage.rows.length, secondPage.rows.length, secondPage.next], [50, 10, undefined]);
    insert('572,572', denseHour + 600_000, denseHour + 720_000, 'agent_run');
    assert.equal((await op('live_host_history', detailRequest)).activity.rows[0].id, fixturePrefix + '572');
    const untimed = (await op('live_host_history', {...detailRequest, activityHourMs: denseHour + 2 * HOUR_MS})).activity.rows[0];
    assert.deepEqual([untimed.id, untimed.startedAt, untimed.timed], [fixturePrefix + '571', undefined, false]);
    assert.equal((await ask('live_host_history', {...request, hours: 24}, MEMBER)).status, 404);
    const excluded = await op('live_host_history', {...request, hours: 24, excludeProjectIds: [B]});
    assert.equal(excluded.activity.rows.length, 0);
  } finally {
    c.sql(`DELETE FROM execution WHERE id LIKE ${lit(fixturePrefix + '%')}`);
    c.sql(`UPDATE execution SET started_at=${lit(originalTimes[0])}, ended_at=${lit(originalTimes[1])}
      WHERE id=${lit(first.executionId)}`);
  }

  // Replay an executor-written start at a closed UTC boundary, then restore the record.
  const starts = {hostId: HOST, hours: 24, toMs: midnight + HOUR_MS};
  const hostHistory = async (args: object, person = OWNER) =>
    (await op('live_host_history', {...starts, ...args}, person)).hourly;
  const startedAt = sql(`SELECT started_at FROM execution WHERE id=${lit(first.executionId)}`);
  const setStart = (at: string) => c.sql(`UPDATE execution SET started_at=${lit(at)} WHERE id=${lit(first.executionId)}`);
  try {
    let point = (await hostHistory({projectIds: [B]})).points.at(-1);
    assert.equal(point.starts, 0);
    setStart(iso(midnight));
    const day = await hostHistory({projectIds: [B]});
    point = day.points.at(-1);
    assert.deepEqual([point.fromMs, point.toMs, point.starts, point.startsByHarness.codex], [midnight, midnight + HOUR_MS, 1, 1]);
    assert.equal(point.expectedMinutes, 60);
    assert.equal(point.cpuLoadPct, undefined, 'disabled telemetry is a gap');
    const week = await hostHistory({hours: 168, projectIds: [B]});
    assert.equal(week.points.length, 168);
    assert.deepEqual(week.points.slice(-24), day.points);
    const obs = async (args: object, person = OWNER) => (await hostHistory(args, person)).points.at(-1);
    assert.equal((await obs({})).starts, 1);
    assert.deepEqual((await obs({projectIds: ['desiign', B]})).startsByHarness, {codex: 1});
    assert.equal((await obs({projectIds: ['desiign']})).outsideStarts, 1);
    assert.equal((await obs({projectIds: ['-']})).outsideStarts, 1);
    assert.equal((await obs({excludeProjectIds: [B]})).starts, 0);
    assert.equal((await obs({projectIds: [B], excludeProjectIds: [B]})).starts, 0);
    c.sql(`UPDATE execution SET project_id=NULL WHERE id=${lit(first.executionId)}`);
    try {
      assert.equal((await obs({projectIds: ['-']})).starts, 1);
      assert.equal((await obs({excludeProjectIds: ['-']})).starts, 0);
    } finally {
      c.sql(`UPDATE execution SET project_id=${lit(B)} WHERE id=${lit(first.executionId)}`);
    }
    const priorName = sql(`SELECT payload->>'name' FROM host WHERE host_id=${lit(HOST)}`);
    const label = 'renamed-trial-host';
    const setHost = (holder: string, name: string) => c.sql(`UPDATE host SET holder=${lit(holder)},
      payload=jsonb_set(payload,'{name}',to_jsonb(${lit(name)}::text)) WHERE host_id=${lit(HOST)}`);
    try {
      setHost(MEMBER, label); // same registered host ID, with a new label and a limited holder
      assert.deepEqual((await hostHistory({projectIds: [B]})).points, day.points);
      const narrower = await op('live_host_history', {...starts, projectIds: ['desiign']}, MEMBER);
      assert.equal(narrower.hourly.points.at(-1).outsideStarts, 0);
      assert.equal(narrower.hourly.capacity, undefined);
      assert.equal(narrower.resourceError, 'Resource history requires full access');
      assert.equal((await ask('live_host_history', {...starts, projectIds: [B]}, MEMBER)).status, 404);
      assert.equal((await ask('live_host_history', {...starts, hostId: label})).status, 404);
    } finally {
      setHost(OWNER, priorName);
    }
    assert.equal((await ask('live_host_history', {...starts, toMs: starts.toMs + 1})).status, 400);
    // The deployed request shape applies saved exclusions to its totals too.
    setStart(iso(Math.floor(Date.now() / 60_000) * 60_000 - 60_000));
    const prefs = await op('person_settings_get', {});
    const legacyLast = async (args = {}) =>
      (await op('live_host_history', args)).hosts.find((h: any) => h.hostId === HOST).buckets.at(-1);
    const cursor = w.changes.seen.length;
    await op('person_settings_set', {focus: ['desiign'], ignored: [B]});
    try {
      await until('the feed invalidates host history for the saved scope', 10_000, () =>
        w.changes.seen.slice(cursor).some(c => c.kind === 'setting-change' && c.touches?.includes('live_host_history')));
      assert.equal((await legacyLast()).starts, 0);
      assert.equal((await legacyLast()).outsideStarts, 0);
      c.sql(`UPDATE execution SET project_id='hello-world' WHERE id=${lit(first.executionId)}`);
      assert.equal((await legacyLast()).starts, 0);
      assert.equal((await legacyLast()).outsideStarts, 1);
      assert.equal((await legacyLast({projectIds: []})).starts, 1);
      const memberPrefs = await op('person_settings_get', {}, MEMBER);
      try {
        setHost(MEMBER, priorName);
        c.sql(`UPDATE execution SET project_id='desiign' WHERE id=${lit(first.executionId)}`);
        await op('person_settings_set', {email: MEMBER, focus: ['desiign', B]});
        const memberLast = async () =>
          (await op('live_host_history', {}, MEMBER)).hosts.find((h: any) => h.hostId === HOST).buckets.at(-1);
        assert.equal((await memberLast()).starts, 1, 'a stale Focus ID does not suppress the authorized host history');
        await op('person_settings_set', {email: MEMBER, focus: [B]});
        const stale = await memberLast();
        assert.deepEqual([stale.starts, stale.outsideStarts], [0, 1], 'an entirely stale Focus stays empty');
      } finally {
        setHost(OWNER, priorName);
        await op('person_settings_set', {email: MEMBER, focus: memberPrefs.focus});
      }
    } finally {
      c.sql(`UPDATE execution SET project_id=${lit(B)} WHERE id=${lit(first.executionId)}`);
      await op('person_settings_set', {focus: prefs.focus, ignored: prefs.ignored});
    }
  } finally {
    setStart(startedAt);
  }

  // Replay the real S4 execution and the two persisted Codex receipts across a closed UTC midnight.
  // Age them into archive eligibility and let the ordinary coordinator job compact them.
  const ageMidnight = midnight - 3 * 24 * HOUR_MS, id = lit(first.executionId);
  const time = (offset: number) => lit(iso(ageMidnight + offset * 60_000));
  assert.equal(count(`event WHERE execution_id=${id} AND type='usage.observation'`), 2, 'S5 retries kept two observations');
  const model = sql(`SELECT model FROM execution_spend WHERE execution_id=${id}`);
  assert.ok(model);
  for (const unit of ['input_tokens', 'output_tokens', 'cache_read_tokens', 'cache_write_tokens']) {
    await op('price_add', {subject: model, unit, price: 0.00001, currency: 'USD', source: 'owner', effectiveFrom: ageMidnight - 2 * HOUR_MS});
  }
  c.sql(`UPDATE execution SET started_at=${time(-25)}, ended_at=${time(15)}, last_seen_at=${time(15)} WHERE id=${id};
    WITH receipts AS (SELECT id, row_number() OVER (ORDER BY event_seq) AS n FROM event WHERE execution_id=${id} AND type='usage.observation')
    UPDATE event v SET updated_at=${time(10)}::timestamptz,
      at=CASE WHEN r.n=1 THEN ${time(-5)}::timestamptz ELSE ${time(5)}::timestamptz END
    FROM receipts r WHERE r.id=v.id`);
  const historical = {projectIds: [B], hours: 168, toMs: ageMidnight + HOUR_MS};
  const series = (metric: string, extra = {}, person = OWNER) => op('analytics_series', {...historical, metric, ...extra}, person);
  const two = (reply: any) => reply.points.slice(-2).map((p: any) => p.observation);
  const started = await series('executions_started');
  assert.deepEqual(two(started).map((o: any) => o.value), [1, 0]);
  assert.deepEqual(two(await series('executions_working')).map((o: any) => o.value), [1, 1]);
  assert.deepEqual(two(await series('executions_failed')).map((o: any) => o.value), [0, 0]);
  c.sql(`UPDATE execution SET state='failed' WHERE id=${id}`);
  try {
    assert.deepEqual(two(await series('executions_failed')).map((o: any) => o.value), [0, 1]);
  } finally {
    c.sql(`UPDATE execution SET state='succeeded' WHERE id=${id}`);
  }
  const tokenStarts = two(await series('tokens_started'));
  assert.deepEqual(tokenStarts[0].tokens, {input: 31880, output: 261, cacheRead: 45179, cacheWrite: 0, incompleteExecutions: 0});
  assert.equal(tokenStarts[0].value, 32141);
  assert.deepEqual(tokenStarts[0].untimedTokens, {input: 0, output: 0, cacheRead: 0, cacheWrite: 0, incompleteExecutions: 0});
  const observed = await series('tokens_observed');
  assert.deepEqual(two(observed).map((o: any) => [o.fromMs, o.value, o.tokens.cacheRead]), [
    [ageMidnight - HOUR_MS, 23872, 10752], [ageMidnight, 8269, 34427],
  ]);
  const spend = two(await series('spend_started'))[0];
  const summary = await op('spend_summary', {window: {from: ageMidnight - HOUR_MS, to: ageMidnight}, by: 'project', projectIds: [B]});
  const usdFor = (basis: string) => summary.totals.cost.find((c: any) => c.currency === 'USD' && c.basis === basis)?.value ?? null;
  assert.ok(summary.totals.cost.some((c: any) => c.currency === 'USD' && c.value > 0), JSON.stringify(summary.totals.cost));
  assert.equal(spend.money.subscriptionUsd, usdFor('subscription'));
  assert.equal(spend.money.measuredProviderUsd, usdFor('measured'));
  assert.equal(spend.money.estimatedProviderUsd, usdFor('estimated'));
  assert.deepEqual(spend.untimedMoney, spend.money);
  assert.deepEqual(two(await series('spend_observed')).map((o: any) => o.coverage), ['missing', 'missing']);
  c.sql(`UPDATE execution SET observation='unconfirmed' WHERE id=${id}`);
  try {
    const provisional = two(await series('tokens_started'))[0];
    assert.deepEqual([provisional.value, provisional.coverage], [32141, 'partial']);
    assert.equal(two(await series('spend_started'))[0].coverage, 'partial');
  } finally {
    c.sql(`UPDATE execution SET observation='confirmed' WHERE id=${id}`);
  }
  const seriesPoint = observed.points.at(-1);
  const executionExpand = {...historical, metric: 'tokens_observed', fromMs: ageMidnight, revision: seriesPoint.revision};
  const {hours: _hours, toMs: _toMs, ...executionEvidence} = executionExpand;
  assert.deepEqual((await op('analytics_series_expand', executionEvidence)).executions, [{executionId: first.executionId}]);
  const executionDetail = await op('analytics_series_expand', {...executionEvidence,
    detail: {mode: 'same_object', executionId: first.executionId}});
  assert.ok(executionDetail.detail.items.some((x: any) => x.executionId === first.executionId && x.taskId === first.taskId));

  const withoutB = {projectIds: ['desiign']};
  const focusedStarts = await series('executions_started', withoutB);
  const startedOutside = focusedStarts.points.at(-2);
  assert.equal(startedOutside.observation.outside, 1);
  const outsideStarts = {...withoutB, metric: 'executions_started', fromMs: startedOutside.observation.fromMs,
    group: 'outside', revision: startedOutside.outsideRevision};
  assert.deepEqual((await op('analytics_series_expand', outsideStarts)).executions, [{executionId: first.executionId}]);
  const outsideDetail = await op('analytics_series_expand', {...outsideStarts,
    detail: {mode: 'same_object', executionId: first.executionId}});
  assert.ok(outsideDetail.detail.items.some((x: any) => x.executionId === first.executionId && x.projectId === B));
  assert.equal(two(await series('executions_started', withoutB, MEMBER))[0].outside, undefined);
  await op('person_settings_set', {focus: ['desiign'], ignored: []});
  try {
    const chartWindow = {from: ageMidnight - HOUR_MS, to: ageMidnight};
    const focused = await op('analytics_live_indices', {triad: true, window: chartWindow, projectIds: ['desiign']});
    const all = await op('analytics_live_indices', {triad: true, window: chartWindow, projectIds: []});
    assert.ok(focused.cost[0].known == null);
    assert.ok(all.cost[0].known);
    await op('person_settings_set', {focus: ['desiign'], ignored: [B]});
    const ignoredStarts = (await series('executions_started', withoutB)).points.at(-2);
    assert.equal(ignoredStarts.observation.outside, undefined);
    assert.deepEqual((await op('analytics_series_expand', {...outsideStarts, revision: ignoredStarts.outsideRevision})).executions ?? [], []);
    assert.equal(two(await series('tokens_started'))[0].value, 0);
    assert.equal((await ask('analytics_series_expand', executionEvidence)).status, 409);
    const indices = await op('analytics_live_indices', {projectIds: [B], window: {from: ageMidnight - HOUR_MS, to: ageMidnight}});
    assert.ok(indices.cost[0].known == null);
  } finally {
    await op('person_settings_set', {focus: [], ignored: []});
  }
  await w.registerStore('pds18');
  await until('archived usage receipts', 20_000, () =>
    count(`event WHERE execution_id=${id} AND type='usage.observation' AND archive_sha256 IS NOT NULL`) === 2);
  assert.equal((await series('tokens_observed')).revision, observed.revision, 'archiving preserves every closed hour');
  c.sql(`UPDATE execution_totals SET tokens_input=1 WHERE execution_id=${id}`);
  try {
    const corrected = two(await series('tokens_observed'));
    assert.deepEqual(corrected.map((o: any) => [o.coverage, o.tokens.input]), [['partial', null], ['partial', null]]);
    assert.equal((await ask('analytics_series_expand', executionEvidence)).status, 409);
  } finally {
    c.sql(`SELECT fleet_write_tokens(${id})`);
  }
});

await step('S3 separation: no credentials, another host and a person without project B get and change nothing of it; a read grant cannot write', async () => {
  const all = reads(ids), status = async (path: string, body: unknown, headers: Record<string, string>) => (await w.call(path, body, headers)).status;
  const mine = await op('task_create', {projectId: 'desiign', title: 'Depends on a hidden task', dependsOn: [first.taskId], held: true});
  const wrong: string[] = [];
  await Promise.all(all.map(async ({name, body}) => {
    const r = await ask(name, body, MEMBER);
    if (r.status >= 500 || JSON.stringify(r.body).toLowerCase().includes(MARK)) wrong.push(`${name}: ${r.status} ${JSON.stringify(r.body).slice(0, 400)}`);
    const bare = await status('/api/ops/' + name, body, {});
    if (bare !== 401) wrong.push(`${name} without credentials: ${bare}`);
  }));
  const seen = JSON.stringify(await op('task_get', {taskId: mine.id}, MEMBER));
  if (seen.toLowerCase().includes(MARK)) wrong.push('the dependency shows the hidden task: ' + seen);
  assert.deepEqual(wrong, []);
  const outside = w.stream(MEMBER);
  await until('the member stream', 5_000, () => outside.ready());

  const rows = () => sql(`SELECT md5(string_agg(t::text, '' ORDER BY t.id)) FROM task t WHERE project_id=${lit(B)}`) + count(`message WHERE project_id=${lit(B)}`) + count(`session WHERE project_id=${lit(B)}`);
  const before = rows();
  for (const [name, body] of Object.entries({
    task_create: {projectId: B, title: 'x'}, task_update: {taskId: second.taskId, title: 'x'}, task_cancel: {taskId: second.taskId},
    session_start: {requestId: randomUUID(), projectId: B, profileId: 'pm', text: 'x'}, message_send: {sessionId: first.sessionId, requestId: randomUUID(), text: 'x'},
    question_answer: {questionId: ids.questionId, answer: 'x'}, publishing_publish_draft: {projectId: B, requestId: 'x', title: 'x', body: 'x', sourceExecutionId: second.executionId},
  })) { const r = await ask(name, body, MEMBER); assert.ok([403, 404].includes(r.status), `${name} by a person without the project: ${r.status} ${JSON.stringify(r.body)}`); }
  assert.equal(rows(), before);
  await op('task_update', {taskId: second.taskId, priority: 'background'});
  const last = await op('task_update', {taskId: mine.id, priority: 'background'});
  await until('the member\'s own change', 5_000, () => outside.seen.some(e => e.id === last.id));
  await outside.close();
  assert.ok(!outside.seen.some(e => e.id === second.taskId || e.projectId === B), 'the stream of a person without the project');

  const browser = w.as(OWNER), get = {sessionId: first.sessionId};
  assert.deepEqual(await Promise.all([
    {'x-fleet-person': OWNER}, {...browser, authorization: browser.authorization.slice(0, -1)}, {...browser, authorization: browser.authorization.replace('Bearer', 'Basic')}, {authorization: browser.authorization}, w.as('nobody@trial.test'),
  ].map(h => status('/api/ops/session_get', get, h as any))), [401, 401, 401, 401, 403]);
  const other = (await op('hosts_register', {id: 'other-host'})).secret, poll = {platform: 'linux', capabilities: [], stores: [], problems: []};
  const receipt = {commandId: given.get(first.executionId).id, executionId: first.executionId, status: 'failed'};
  assert.deepEqual([
    (await w.host('poll', poll, 'wrong')).status, (await w.host('poll', poll, c.secret)).status, (await w.host('events', {executionId: first.executionId, events: []}, 'wrong')).status, // 401 keeps the executor's outbox rows
    (await w.host('poll', {...poll, hostId: HOST}, other)).status, (await w.host('receipts', receipt, other)).status,
    (await w.host('events', {executionId: first.executionId, events: [{id: 'x', seq: 99, type: 'x', timestamp: 1, data: {}}]}, other)).status,
    await status('/api/hosts/poll', poll, {authorization: 'Bearer ' + other, 'x-fleet-person': OWNER}),
  ], [401, 401, 401, 403, 403, 403, 403]);

  const db = w.session();
  await db.query(`CREATE TABLE smoke_note(id int); DO $$ BEGIN CREATE ROLE fleet_smoke_grant LOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $$;
    GRANT USAGE ON SCHEMA public TO fleet_smoke_grant; GRANT SELECT, INSERT ON smoke_note TO fleet_smoke_grant;`);
  const database = await db.query('SELECT current_database();');
  await db.query(`GRANT CONNECT ON DATABASE ${database} TO fleet_smoke_grant;`);
  const grant = await readGrant(w.dir, database, 'fleet_smoke_grant');
  try {
    assert.deepEqual((await grant.query('SELECT count(*) FROM smoke_note')).body, {columns: ['count'], rows: [[0]], rowCount: 1, rowsAffected: 0});
    const {status, state} = await grant.query('WITH x AS (INSERT INTO smoke_note VALUES (1) RETURNING id) SELECT id FROM x');
    assert.deepEqual([status, state], [400, '25006']);
    assert.equal(await db.query('SELECT count(*) FROM smoke_note;'), '0');
  } finally { await grant.stop(); await db.query('DROP TABLE smoke_note;'); await db.end(); }
});

await step('subscription: a conversation whose subscription is paused goes on under another one, but never under one the project excludes', async () => {
  // This host is the smoke itself: it polls and answers, no executor runs.
  const hostId = 'subscription-host', secret = (await op('hosts_register', {id: hostId})).secret, project = 'hello-world';
  const post = async (path: string, body: object) => w.ok(path, await w.host(path, body, secret));
  const poll = (query = '') => post('poll' + query, IDLE), command = (pick: (x: any) => boolean) => hostCommand(poll, pick);
  await poll(); // Fleet starts a run on a host it has heard from
  const [preferred, other] = [await op('account_create', {name: 'trial-preferred', harness: 'codex'}), await op('account_create', {name: 'trial-other', harness: 'codex'})];
  const login = (a: any) => ({accountId: a.id, binding: a.name + '-login', platform: 'darwin', readiness: 'ready', nativeLoginObserved: true, quota: 'unknown', reason: 'auth-verified'});
  for (const a of [preferred, other]) await post('accounts', login(a));
  w.ok('accounts', await w.host('accounts', login(preferred), idleSecret));
  const start = (on = hostId) => op('session_start', {requestId: randomUUID(), text: 'smoke:none', projectId: project, profileId: 'pm', hostId: on, account: preferred.name});
  w.ok('poll', await idlePoll());
  const run = await start(), beside = await start('idle-host');
  await until('a start command for each host', 20_000, () => count(`command WHERE kind='start' AND status='pending' AND execution_id IN (${lit(run.executionId)}, ${lit(beside.executionId)})`) === 2);
  const got: any[] = [];
  const own = await hostCommand(async q => { const reply = w.ok('poll', await idlePoll(q)); got.push(...reply.commands); return reply; }, x => x.executionId === beside.executionId);
  assert.ok(own && got.every(x => x.executionId === beside.executionId), 'a host gets its own command and none of another host');
  for (const status of ['started', 'completed']) w.ok('receipts', await w.host('receipts', {commandId: own.id, executionId: beside.executionId, status}, idleSecret));
  const first = await command(x => x.executionId === run.executionId);
  assert.equal(first?.payload.account, preferred.name + '-login');
  for (const status of ['started', 'completed']) await post('receipts', {commandId: first.id, executionId: run.executionId, status, nativeSessionId: 'invented-thread'});
  await op('account_update', {accountId: preferred.id, intake: 'paused'});
  const {id: next} = await op('message_send', {sessionId: run.sessionId, requestId: randomUUID(), text: 'smoke:none'});
  const second = await command(x => x.executionId === next);
  assert.deepEqual([second?.payload.account, second?.payload.nativeSessionId ?? null], [other.name + '-login', null]);
  for (const status of ['started', 'completed']) await post('receipts', {commandId: second.id, executionId: next, status});
  // The queue and a native continuation both take the constrained host, even though another host has a login.
  const constrained = await op('task_create', {projectId: project, title: 'Invented continuation placement', placement: {hostId, model: 'gpt-6.2-sol'}});
  const queued = await until('the constrained task run', 20_000, async () =>
    (await op('task_get', {taskId: constrained.id})).executions.find((x: any) => x.kind === 'agent_run'));
  const constrainedStart = await command(x => x.executionId === queued.id);
  assert.equal(constrainedStart.payload.model, 'gpt-6.2-sol');
  await post('receipts', {commandId: constrainedStart.id, executionId: queued.id, status: 'started'});
  await op('message_send', {sessionId: queued.sessionId, requestId: randomUUID(), text: 'Invented continuation', delivery: 'queue'});
  await post('receipts', {commandId: constrainedStart.id, executionId: queued.id, status: 'completed', nativeSessionId: 'invented-task-thread'});
  const continued = await command(x => x.sessionId === queued.sessionId && x.executionId !== queued.id);
  assert.equal(continued.payload.model, 'gpt-6.2-sol');
  const retained = await op('task_get', {taskId: constrained.id});
  assert.deepEqual(retained.placement, {hostId, model: 'gpt-6.2-sol'});
  assert.equal(retained.executions.find((x: any) => x.id === continued.executionId).hostId, hostId);
  for (const status of ['started', 'completed']) {
    await post('receipts', {commandId: continued.id, executionId: continued.executionId, status});
  }
  const fork = await op('session_fork', {sessionId: queued.sessionId, requestId: randomUUID(), strategy: 'context'});
  assert.equal(sql(`SELECT task_id FROM session WHERE id=${lit(fork.sessionId)}`), constrained.id);
  await op('task_cancel', {taskId: constrained.id});
  await op('balance_set', {item: {kind: 'project', id: project}, field: 'only', value: {subscriptions: [preferred.id]}});
  const {executionId} = await start();
  const decision = await until('the decision to wait', 20_000, async () => (await op('route_decisions', {executionId})).decisions.at(-1));
  assert.equal(decision.winner ?? null, null);
  assert.match(decision.candidates.find((x: any) => x.subscription?.id === other.id)?.skipped, /Project placement excludes/);
  // Old transcripts (T-FLT-1378): an archived bot conversation keeps an id that only one of its runs still records, and
  // the id of its folder; without the bot nothing holds them.
  const ids = ['invented-older-thread', run.sessionId], drop = async () => (await post('inventory', {sessions: [], transcripts: [...ids, 'invented-nobody']})).transcriptsDrop.sort();
  sql(`UPDATE execution SET data = data || '{"nativeSessionId": "invented-older-thread"}' WHERE id=${lit(run.executionId)}`);
  sql(`INSERT INTO bot(id, project_id, director, revision, memory_revision, paused) VALUES ('invented-bot', ${lit(project)}, ${lit(OWNER)}, 1, 1, true)`);
  sql(`UPDATE session SET bot_id='invented-bot', archived_at=now() WHERE id=${lit(run.sessionId)}`);
  assert.deepEqual(await drop(), ['invented-nobody']);
  sql(`UPDATE session SET bot_id=NULL WHERE id=${lit(run.sessionId)}`);
  assert.deepEqual(await drop(), [...ids, 'invented-nobody'].sort());
  sql(`UPDATE session SET archived_at=NULL WHERE id=${lit(run.sessionId)}; DELETE FROM bot WHERE id='invented-bot'`);
});

await step('S8 contention: more writers than connections wait on one lock; health and the host poll answer, health also with every connection taken, then all finish', async () => {
  const deadlocks = () => Number(sql('SELECT deadlocks FROM pg_stat_database WHERE datname=current_database()')), before = deadlocks();
  const wake = randomUUID();
  const holder = w.session();
  await holder.query(`BEGIN; SELECT pg_advisory_xact_lock(hashtextextended('fleet:write', 0)), pg_advisory_xact_lock(hashtextextended(${lit('execution:' + second.executionId)}, 0));`);
  const event = (i: number) => w.host('events', {executionId: second.executionId, events: [{id: 'c' + i, seq: 1000 + i, type: 'item.completed', timestamp: i, data: {item: {text: String(i)}}}]}).then(r => w.ok('events', r));
  let writers: Promise<any[]>, events: Promise<any[]> = Promise.resolve([]);
  try {
    writers = Promise.all([
      ...Array.from({length: 24}, (_, i) => op('task_create', {projectId: B, title: `Contention ${i}`, held: true})),
      ...Array.from({length: 8}, (_, i) => event(i)),
    ]);
    writers.catch(() => {});
    c.sql(`INSERT INTO task_wake(id,kind,source_id,task_id,project_id) VALUES(${lit(wake)},'task',${lit(second.taskId)},${lit(second.taskId)},${lit(B)})`);
    await holder.query(`DO $$ BEGIN WHILE (SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pg_backend_pid() = ANY(pg_blocking_pids(pid))) = 0
      LOOP PERFORM pg_sleep(0.02), pg_stat_clear_snapshot(); END LOOP; END $$;`);
    const healthy = async (enough: (writes: {waiters: number, poolInUse: number}) => boolean) => {
      for (const end = Date.now() + 20_000; ;) {
        const r = await fetch(c.base + '/api/health', {signal: AbortSignal.timeout(3_000)}), {database, writes} = await r.json();
        assert.deepEqual([r.status, database], [200, 'ok'], JSON.stringify(writes));
        if (enough(writes)) return;
        assert.ok(Date.now() < end, JSON.stringify(writes));
      }
    };
    await healthy(x => x.waiters > 16); // the coordinator has 16 write connections
    w.ok('poll', await w.host('poll', {platform: 'linux', capabilities: [], stores: [], problems: []}));
    events = Promise.all(Array.from({length: 16}, (_, i) => event(8 + i))); // each waits for the run's lock on a connection of its own
    events.catch(() => {});
    await healthy(x => x.poolInUse === 16);
  } finally { await holder.end(); } // disconnecting rolls back the lock-only transaction
  await writers; await events;
  await until('the due task wake', 20_000, () => count(`task_wake WHERE id=${lit(wake)} AND disposition IS NULL AND next_attempt_at <= now()`) === 0);
  assert.equal(count(`task_wake WHERE id=${lit(wake)} AND attempts > 0`), 0, 'the wake did not fail');
  assert.equal(count(`event WHERE execution_id=${lit(second.executionId)} AND event_seq BETWEEN 1000 AND 1023`), 24);
  assert.equal(deadlocks(), before, 'no deadlock');
});

await step('S9 page: Live, Conversations and Tasks open in Chromium with data and without a page error', async () => {
  const {chromium} = await import('playwright');
  const chrome = await chromium.launch();
  try {
    const page = await chrome.newPage(), errors: string[] = [];
    page.on('pageerror', e => errors.push(String(e)));
    page.on('response', r => { if (r.status() >= 500) errors.push(`${r.status()} ${r.url()}`); });
    await page.goto(w.site + '/');
    await page.waitForURL(w.site + '/live');
    await page.locator('[data-ui=live]').waitFor({timeout: 20_000});
    await page.goto(w.site + '/conversations');
    await page.getByText(MARK, {exact: false}).first().waitFor({timeout: 20_000});
    await page.goto(w.site + '/tasks');
    await page.getByText('Contention 1', {exact: false}).first().waitFor({timeout: 20_000});
    assert.deepEqual(errors, []);
    assert.equal((await (await fetch(w.site + '/ui-release.json')).json()).kind, 'bundled', 'the page is the app of this build');
  } finally { await chrome.close(); }
});

await step('S6 kill: coordinator and executor die during a run; it ends once, a run that ended meanwhile is known, and the queued message and the recorded answer each start one run', async () => {
  const start = (text: string) => op('session_start', {requestId: randomUUID(), projectId: B, profileId: 'pm', text});
  const [held, short] = [await start('smoke:held'), await start('smoke:short')];
  const [turn, brief] = [await w.turn('smoke:held'), await w.turn('smoke:short')];
  await op('session_update', {sessionId: held.sessionId, projectIds: ['desiign', B]});
  const toMs = Math.floor(Date.now() / HOUR_MS) * HOUR_MS, fromMs = toMs - HOUR_MS;
  const series = {projectIds: ['desiign'], metric: 'tasks_completed', hours: 24, toMs};
  const accepted = sql(`SELECT accepted_at FROM task WHERE id=${lit(first.taskId)}`);
  const started = sql(`SELECT started_at FROM execution WHERE id=${lit(first.executionId)}`);
  const seriesPrefs = await op('person_settings_get', {});
  const setAcceptance = (at: string) => c.sql(`UPDATE task SET accepted_at=${lit(at)} WHERE id=${lit(first.taskId)}`);
  const setStart = (at: string) => c.sql(`UPDATE execution SET started_at=${lit(at)} WHERE id=${lit(first.executionId)}`);
  const clockFrom = fromMs - 2 * HOUR_MS;
  try {
    setAcceptance(new Date(fromMs).toISOString());
    setStart(new Date(clockFrom).toISOString());
    const clock = {...series, metric: 'executions_started', toMs: clockFrom + HOUR_MS};
    const clockPoints = async () => (await Promise.all([
      turn.tool('fleet', 'analytics_series', clock),
      op('analytics_series', clock),
      op('analytics_series', clock, MEMBER),
    ])).map(reply => reply.points.at(-1));
    const [agentClock, webClock, memberClock] = await clockPoints();
    assert.deepEqual(agentClock, webClock);
    assert.equal(agentClock.observation.outside, 1);
    assert.equal(memberClock.observation.outside, undefined);
    const readPoint = async () => (await turn.tool('fleet', 'analytics_series', series)).points.at(-1);
    const before = await readPoint();
    assert.equal(before.observation.outside, 1);
    const expand = {projectIds: series.projectIds, metric: series.metric, fromMs, group: 'outside'};
    const beforeDetail = await turn.tool('fleet', 'analytics_series_expand', {...expand, revision: before.outsideRevision,
      detail: {mode: 'same_object', taskId: first.taskId}});
    assert.ok(beforeDetail.detail.items.some((x: any) => x.executionId === first.executionId && x.harness === 'codex'));
    await op('person_settings_set', {focus: ['desiign'], ignored: [B]});
    const after = await readPoint();
    assert.deepEqual(after, (await op('analytics_series', series)).points.at(-1));
    assert.equal(after.observation.outside, undefined);
    const [ignoredAgentClock, ignoredWebClock] = await clockPoints();
    assert.deepEqual(ignoredAgentClock, ignoredWebClock);
    assert.equal(ignoredAgentClock.observation.outside, undefined);
    const clockExpand = {...expand, metric: clock.metric, fromMs: clockFrom, revision: agentClock.outsideRevision};
    await assert.rejects(turn.tool('fleet', 'analytics_series_expand', clockExpand), /revision changed/i);
    assert.deepEqual((await op('analytics_series_expand', {
      ...clockExpand, revision: ignoredWebClock.outsideRevision,
    })).executions ?? [], []);
    await assert.rejects(turn.tool('fleet', 'analytics_series_expand', {...expand, revision: before.outsideRevision}), /revision changed/i);
    const outside = await turn.tool('fleet', 'analytics_series_expand', {...expand, revision: after.outsideRevision});
    assert.deepEqual(outside.tasks, []);
    await assert.rejects(turn.tool('fleet', 'analytics_series_expand', {...expand, revision: after.outsideRevision,
      detail: {mode: 'same_object', taskId: first.taskId}}), /not in this point and group/);
    const hour = await turn.tool('fleet', 'analytics_series_expand', {...expand, revision: after.outsideRevision, detail: {mode: 'same_hour'}});
    assert.deepEqual(hour.detail.items, []);
  } finally {
    await op('person_settings_set', {focus: seriesPrefs.focus, ignored: seriesPrefs.ignored});
    await op('session_update', {sessionId: held.sessionId, projectIds: []});
    setAcceptance(accepted);
    setStart(started);
  }
  await until('both runs started', 20_000, () => [held, short].every(x => state(x.executionId) === 'running'));
  // The owner-directed agent may see both projects. Focus A alone leaves B in the complement until it is ignored.
  const focus = ['desiign'];
  const hostRequest = {hostId: HOST, hours: 24, toMs: Math.floor(Date.now() / HOUR_MS) * HOUR_MS, projectIds: focus};
  const prefs = await op('person_settings_get', {});
  await op('session_update', {sessionId: held.sessionId, projectIds: [...focus, B]});
  try {
    const before = (await turn.tool('fleet', 'live_host_history', hostRequest)).hourly;
    assert.ok(before.recent15m.outsideStarts > 0);
    assert.ok(before.recent15m.outsideStartsByHarness.codex > 0);
    await op('person_settings_set', {focus, ignored: [B]});
    for (const read of [() => turn.tool('fleet', 'live_host_history', hostRequest), () => op('live_host_history', hostRequest)]) {
      const {hourly} = await read();
      assert.equal(hourly.recent15m.outsideStarts, 0);
      assert.equal(hourly.recent15m.outsideStartsByHarness, undefined);
      assert.deepEqual(hourly.capacity, before.capacity);
    }
    const all = await turn.tool('fleet', 'live_host_history', {...hostRequest, projectIds: []});
    assert.equal(all.hourly.recent15m.starts, 0);
  } finally {
    await op('person_settings_set', {focus: prefs.focus, ignored: prefs.ignored});
    await op('session_update', {sessionId: held.sessionId, projectIds: []});
  }
  await op('message_send', {sessionId: held.sessionId, requestId: randomUUID(), text: 'smoke:next', delivery: 'queue'});
  // The answer is recorded for the busy conversation and has not started a run when everything dies.
  const {id: questionId} = await brief.tool('fleet', 'question_ask', {projectId: B, requestId: randomUUID(), text: `May the ${MARK} check go on?`});
  const answer = () => op('question_answer', {questionId, answer: 'smoke:answered'});
  await answer();
  await until('the recorded answer', 20_000, () => count(`task_wake WHERE id=${lit('reply:' + questionId)} AND disposition='ordinary message recorded'`) === 1);
  await Promise.all([w.halt('SIGKILL', 5_000), w.killExecutor()]);
  brief.finish('Ended while Fleet was down.');
  await w.start();
  await answer();
  const history = await op('live_host_history', {hostId: HOST, hours: 24, toMs: Math.floor(Date.now() / HOUR_MS) * HOUR_MS, projectIds: [B]});
  assert.ok(history.hourly.recent15m.starts >= 2, 'starts survive coordinator restart');
  let listed = false;
  const watch = (path: string, body: any) => { if (path === '/api/hosts/poll') listed ||= JSON.stringify(body.activeExecutions ?? []).includes(held.executionId); };
  w.hooks.add(watch);
  w.startExecutor();
  await until('the live run in the host poll', 30_000, () => listed);
  w.hooks.delete(watch);
  await succeeds(short.executionId);
  assert.equal(state(held.executionId), 'running');
  turn.finish('Ended after the restart.');
  await succeeds(held.executionId);
  (await w.turn('smoke:answered')).finish();
  (await w.turn('smoke:next')).finish();
  const next = sql(`SELECT id FROM execution WHERE kind='agent_run' AND session_id=${lit(held.sessionId)} AND id<>${lit(held.executionId)}`);
  await succeeds(next);
  await succeeds(sql(`SELECT id FROM execution WHERE kind='agent_run' AND session_id=${lit(short.sessionId)} AND id<>${lit(short.executionId)}`));
  await until('the changes after the restart on the stream', 5_000, () => w.changes.seen.some(e => e.id === next));
  const turns = w.turns.map(t => /smoke:\w+/.exec(t.text.slice(t.text.lastIndexOf('smoke:')))?.[0]).sort();
  assert.deepEqual(turns, ['smoke:answered', 'smoke:file', 'smoke:held', 'smoke:next', 'smoke:publish', 'smoke:repeat', 'smoke:short'], 'each turn ran once');

  // Wait facts on Live: stated with and without a question, and gone once the task's next run takes over.
  const waiting = await op('task_create', {projectId: B, title: `Wait on a ${MARK} check, smoke:wait`, expectedOutcome: 'A wait.'});
  const run = await w.turn('smoke:wait');
  const shown = async () => (await op('live_tasks', {projectIds: [B]})).open.find((t: any) => t.id === waiting.id)?.wait?.facts;
  const observed = {condition: 'observation window', observeUntil: '2027-01-01T00:00:00Z'};
  const stateWait = (requestId: string, wait?: object) => run.tool('fleet', 'task_wait_set', {requestId, wait});
  const ask = (condition: string, nextAction?: string) => run.tool('fleet', 'question_ask', {requestId: condition, text: `${condition}?`, blocker: 'technical', wait: {condition, nextAction}});
  assert.equal(await shown(), undefined, 'nothing is made up for a task that stated nothing');
  await stateWait('window', observed);
  await stateWait('window', observed);
  assert.deepEqual(await shown(), observed);
  await assert.rejects(stateWait('window', {condition: 'other'}), /identity conflict/);
  const {id: blockerId} = await ask('first blocker');
  assert.deepEqual(await shown(), {condition: 'first blocker'}, 'a newer question replaces the statement');
  assert.equal((await ask('second blocker', 'check '.repeat(20))).reused, true);
  await stateWait('window', observed); // a late repeat
  assert.deepEqual(await shown(), {condition: 'second blocker', nextAction: 'check '.repeat(13).trimEnd() + '…'}, 'a long label is cut, not refused');
  run.finish('Waiting.');
  const [waitRun] = sql(`SELECT id FROM execution WHERE kind='agent_run' AND task_id=${lit(waiting.id)}`).split('\n');
  await succeeds(waitRun);
  await op('question_answer', {questionId: blockerId, answer: 'smoke:resume'});
  const resumed = await w.turn('smoke:resume');
  assert.equal(await shown(), undefined, 'work resumed: the old facts are gone');
  await resumed.tool('fleet', 'task_wait_set', {requestId: 'proof', wait: {condition: 'live check', reviewAt: '2027-01-02T00:00:00Z'}});
  assert.deepEqual(await shown(), {condition: 'live check', reviewAt: '2027-01-02T00:00:00Z'});
  await resumed.tool('fleet', 'task_wait_set', {requestId: 'proof-done'});
  assert.equal(await shown(), undefined);
  resumed.finish();
});

const t2 = performance.now();
console.log('trial: starting teardown');
await w.stop();
const t3 = performance.now();
console.log(`trial-run setup_ms=${Math.round(t1 - t0)} tests_ms=${Math.round(t2 - t1)} teardown_ms=${Math.round(t3 - t2)} total_ms=${Math.round(t3 - t0)} result=${failed ? 'fail' : 'pass'}`);
process.exit(failed ? 1 : 0);
