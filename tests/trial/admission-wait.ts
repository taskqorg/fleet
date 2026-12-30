// T-FLT-1888. Run only through admission-wait.sh on a disposable Linux guest.
import assert from 'node:assert/strict';
import {execFileSync} from 'node:child_process';
import {randomUUID} from 'node:crypto';
import {appendFileSync, constants, existsSync, readFileSync, writeFileSync} from 'node:fs';
import {join} from 'node:path';
import {fileURLToPath} from 'node:url';
import {DatabaseSync} from 'node:sqlite';
import {setTimeout as delay} from 'node:timers/promises';
import {lit} from '../harness.ts';
import {HOST, MEMBER, REPO, startWorld, type Turn} from './world.ts';

const evidence = process.env.WAIT_EVIDENCE!;
assert.ok(evidence && process.env.WAIT_LOOPBACK_ONLY === '1');
const short = process.env.WAIT_MODE === 'short';
assert.ok(short || process.env.WAIT_MODE === 'observe');
const minute = 60_000;
const project = 'admission-wait-stand', group = 'admission-wait';
const w = await startWorld(dir => ({
  DBUS_SESSION_BUS_ADDRESS: process.env.DBUS_SESSION_BUS_ADDRESS!,
  FLEET_HEAVY_COMMAND_JOURNAL: join(dir, 'data', 'admission.sqlite'),
  FLEET_HEAVY_GO_BYTES: String(704 * 2 ** 20),
  FLEET_HEAVY_SCRATCH_PG_SUITE_BYTES: String(32 * 2 ** 20),
}));
const {c, op, ask, until} = w;
const sql = (query: string) => c.sql(query).trim();
const json = (query: string) => JSON.parse(sql(query));
const record = (file: string, data: object) => {
  const line = JSON.stringify({utc: new Date().toISOString(), ...data});
  appendFileSync(join(evidence, file), line + '\n');
  console.log(file, line);
};

type Ticket = {id: string, generation: number};
type Invocation = Ticket & {name: string, recordPath: string, launcher: number, launches: string, gate: string};
type Run = {task: string, id: string, session: string, turn: Turn};
const queue = () => json(`SELECT state FROM heavy_command_group WHERE id=${lit(group)}`);
const entry = (call: Ticket) => queue().Entries.find((e: any) => e.ID === call.id && e.Generation === call.generation);
const row = (run: Run) => json(`SELECT row_to_json(r) FROM (
  SELECT id,session_id,task_id,host_id,state,observation,problem,started_at,ended_at,
    data->>'stopRequested' AS stop, data->>'automaticStop' AS automatic_stop
  FROM execution WHERE id=${lit(run.id)}) r`);
const stat = (pid: number) => {
  try {
    const raw = readFileSync(`/proc/${pid}/stat`, 'utf8').trim();
    const fields = raw.slice(raw.lastIndexOf(') ') + 2).split(' ');
    return {pid, identity: fields[19], state: fields[0], stat: raw,
      cgroup: readFileSync(`/proc/${pid}/cgroup`, 'utf8').trim()};
  } catch (error: any) {
    if (error.code === 'ENOENT' || error.code === 'ESRCH') return null;
    throw error;
  }
};

const readJournal = (call: Ticket) => {
  const db = new DatabaseSync(w.at('data', 'admission.sqlite'), {readOnly: true});
  try {
    return db.prepare(`SELECT request_id,generation,round,state,scope,pid,process_identity,start_intent_at,closing_at,changed_at,demand,answer
      FROM heavy_command_reservation WHERE request_id=? AND generation=? ORDER BY round`).all(call.id, call.generation) as any[];
  } finally { db.close(); }
};
const scope = (path: string) => {
  try {
    return {
      events: readFileSync(join(path, 'cgroup.events'), 'utf8').trim(),
      procs: readFileSync(join(path, 'cgroup.procs'), 'utf8').trim(),
    };
  } catch (error: any) {
    if (error.code === 'ENOENT' && !existsSync(path)) return {absent: true};
    throw error;
  }
};
const oneLaunch = (call: Invocation) => readFileSync(call.launches, 'utf8').trim().split('\n').map(Number);
const liveLaunch = (call: Invocation) => {
  if (!existsSync(call.launches)) return;
  const launches = oneLaunch(call);
  assert.equal(launches.length, 1, call.name);
  const journals = readJournal(call);
  const live = journals.filter(r => r.pid);
  assert.equal(live.length, 1, call.name);
  const journal = live[0];
  const process = stat(launches[0]);
  assert.ok(process && !['Z', 'X'].includes(process.state));
  assert.equal(process.pid, journal.pid);
  assert.equal(process.identity, journal.process_identity);
  assert.equal(process.cgroup, '0::' + journal.scope.slice('/sys/fs/cgroup'.length));
  assert.equal(journal.state, 'start-intent');
  const cgroup = scope(journal.scope);
  assert.match(cgroup.events!, /(^|\n)populated 1(\n|$)/);
  return {call: call.id, launches, journal, process, cgroup};
};

async function unassigned(name: string) {
  return (await op('task_create', {projectId: project, title: `WAIT fixture ${name}`,
    expectedOutcome: 'Disposable native turn', placement: {hostId: HOST, harness: 'codex', model: 'gpt-6.2-sol'}})).id;
}

async function running(name: string): Promise<Run> {
  const task = await unassigned(name);
  const turn = await w.turn(`WAIT fixture ${name}`, 90_000);
  const run = await until(`${name} run with start receipt`, 30_000, () => {
    const raw = sql(`SELECT id,session_id FROM execution WHERE kind='agent_run'
      AND state='running' AND started_at IS NOT NULL AND task_id=${lit(task)}`);
    if (raw) {
      const [id, session] = raw.split('|');
      return {id, session, task, turn};
    }
  });
  assert.ok(stat(turn.pid));
  return run;
}

async function launch(run: Run, name: string, kind: 'go' | 'scratch-pg', hold = true): Promise<Invocation> {
  const recordPath = join(run.turn.output, `${name}.invocation`);
  const launches = w.at(`${name}.launches`), gate = w.at(`${name}.gate`);
  if (hold) execFileSync('mkfifo', [gate]);
  const {pid} = await run.turn.tool('wait-fixture', 'launch', {
    argv: ['--record', recordPath, kind, '--', '/bin/bash', '-ec',
      'printf "%s\\n" "$$" >> "$1"; if [[ -p "$2" ]]; then (read -r _ < "$2") & wait "$!"; fi',
      'wait-fixture', launches, gate],
  });
  const ticket = await until(`${name} invocation`, 15_000, () =>
    existsSync(recordPath) ? JSON.parse(readFileSync(recordPath, 'utf8')) as Ticket : undefined);
  assert.ok(ticket.id);
  assert.equal(ticket.generation, 1);
  return {...ticket, name, recordPath, launches, gate, launcher: pid};
}
const parked = (call: Ticket) => json(`SELECT coalesce(json_agg(w), '[]') FROM heavy_command_wait w
  WHERE request_id=${lit(call.id)} AND generation=${call.generation}`);
const settled = (call: Ticket) => until(`settlement of ${call.id}`, 30_000, () => entry(call)?.State === 'settled');
const releaseGate = (call: Invocation) => writeFileSync(call.gate, 'release\n', {flag: constants.O_WRONLY | constants.O_NONBLOCK});
const events = () => json(`SELECT coalesce(json_agg(e ORDER BY seq), '[]') FROM heavy_command_group_event e WHERE group_id=${lit(group)}`);
const start = (call: Invocation) => until(`one scoped launch of ${call.name}`, 50_000, () => liveLaunch(call));
const status = (run: Run, call: Invocation) => run.turn.tool('wait-fixture', 'recover', {argv: ['--recover', call.recordPath]});

async function finish(run: Run) {
  await run.turn.tool('fleet', 'worker_done', {outcome: 'succeeded', summary: 'Disposable WAIT observation complete.'});
  run.turn.finish('Disposable WAIT observation complete.');
  await until('confirmed turn completion', 30_000, () => row(run).state === 'succeeded');
}

const nativeTimes = (run: Run) => json(`SELECT json_build_object('executionStart',started_at,
  'lastNativeEvent',(SELECT max(updated_at) FROM event WHERE execution_id=e.id AND fleet_run_activity(type,delta,payload)),
  'lastClosedDelta',(SELECT max(coalesce(updated_at,event_at)) FROM closed_delta_identity WHERE execution_id=e.id
  AND event_type NOT IN ('protocol.write','limit_reading','steer.result','resource.observation')))
  FROM execution e WHERE id=${lit(run.id)}`);

function ageNativeEvents(run: Run, minutes: number) {
  assert.ok(short);
  const original = nativeTimes(run);
  const anchor = json(`SELECT to_json(clock_timestamp() - make_interval(mins => ${minutes}, secs => 1))`);
  sql(`BEGIN;
    UPDATE execution SET started_at=${lit(anchor)} WHERE id=${lit(run.id)};
    UPDATE event SET updated_at=${lit(anchor)} WHERE execution_id=${lit(run.id)};
    UPDATE closed_delta_identity SET updated_at=${lit(anchor)} WHERE execution_id=${lit(run.id)};
    COMMIT;`);
  return {minutes, original, seeded: nativeTimes(run)};
}

async function rulesPass(run: Run, expected: boolean) {
  // The span store is off. A fresh, unparked control produces a durable
  // Problem in the same PostgreSQL rules transaction that judges the waiter.
  const control = expected ? run.id : randomUUID();
  if (!expected) {
    sql(`INSERT INTO execution(id,kind,state,observation,project_id,started_at,last_seen_at,data)
      VALUES (${lit(control)},'agent_run','running','confirmed',${lit(project)},now()-interval '31 minutes',now(),'{}');`);
  }
  try {
    const read = await until('PostgreSQL rules pass writes the positive control', 25_000, () => {
      const problems = json(`SELECT coalesce(json_agg(p),'[]') FROM
        (SELECT cause,rule,source,state,opened_at,data->>'executionId' AS execution
         FROM problem WHERE source='rules' AND rule='stuck' AND state='open'
         AND data->>'executionId' IN (${lit(control)},${lit(run.id)})) p`);
      if (problems.some((p: any) => p.execution === control)) return problems;
    });
    record('short-rules.ndjson', {stage: 'pass', execution: run.id, control, problems: read,
      nativeTimes: nativeTimes(run), expectedStuck: expected});
    assert.equal(read.some((p: any) => p.execution === run.id), expected);
  } finally {
    if (!expected) sql(`DELETE FROM execution WHERE id=${lit(control)};`);
  }
}

function waitBindingControls(run: Run, call: Invocation) {
  assert.ok(short);
  const path = fileURLToPath(new URL('../../go/coordinator/queries/rules.sql', import.meta.url));
  const query = readFileSync(path, 'utf8').split('-- name: RulesStuckExecutions :many\n')[1]
    .split(';\n')[0].replace('sqlc.arg(stuck_secs)', '1800');
  const host = lit(HOST), request = lit(call.id);
  for (const [label, mutation, expected] of [
    ['matching active host', '', false],
    ['stale host', `UPDATE host_observation SET last_seen_at=now()-interval '6 minutes' WHERE id=${host};`, true],
    ['missing active list', `UPDATE host_observation SET payload=payload-'activeExecutions' WHERE id=${host};`, true],
    ['different host', `INSERT INTO host_observation(id,last_seen_at,payload)
      SELECT 'other-wait-host',last_seen_at,payload FROM host_observation WHERE id=${host};
      UPDATE heavy_command_wait SET host_id='other-wait-host' WHERE request_id=${request};`, true],
    ['recent resumption', `UPDATE heavy_command_wait SET resumed_at=now() WHERE request_id=${request};`, false],
    ['old resumption', `UPDATE heavy_command_wait SET resumed_at=now()-interval '31 minutes' WHERE request_id=${request};`, true],
  ] as const) {
    // Psql runs this against a copy of the transaction's current rows.
    // Rollback leaves every participant's live binding and timestamp intact.
    const result = json(`BEGIN; ${mutation} SELECT coalesce(json_agg(r),'[]') FROM (${query}) r WHERE r.id=${lit(run.id)}; ROLLBACK;`);
    record('short-rules.ndjson', {stage: 'binding control', label, execution: run.id, request: call.id, result, expectedStuck: expected});
    assert.equal(result.some((r: any) => r.idle >= 1800), expected, label);
  }
}

const launcherLog = (call: Invocation) => ({name: call.name, ticket: {id: call.id, generation: call.generation},
  launcher: stat(call.launcher), entry: entry(call), wait: parked(call), journal: readJournal(call)});

try {
  await op('project_create', {id: project, requestId: randomUUID(), content: {settings: {
    id: project, name: 'WAIT stand', contextFiles: ['rules.md'], execution: {forge: true}, integration: {mode: 'pr'},
    repos: [{id: 'main', remote: `https://github.com/${REPO}.git`, forge: 'github'}],
    environments: [{hostId: HOST, checkoutPath: w.at('checkout')}],
  }, contextFiles: [{path: 'rules.md', text: 'Invented isolated fixture.'}]}});
  await op('hosts_update', {id: HOST, maxConcurrent: 2});
  const holder = await running('holder');
  const waiter = await running('waiter');
  const queued = await unassigned('queued-behind-both');
  const capacity = () => sql(`SELECT data->>'waitDetail' FROM execution WHERE kind='agent_run' AND task_id=${lit(queued)}`);
  await until('both execution slots occupied', 30_000, () => capacity().includes('concurrency limit (2/2 active)'));

  const preview = await op('heavy_command_group_preview', {groupId: group, hosts: [HOST]});
  await op('heavy_command_group_change', {groupId: group, hosts: [HOST], action: 'create', requestId: randomUUID(),
    revision: 0, planToken: preview.planToken});
  // MaxBypass has no public mutator. Use the durable queue's supported positive value
  // so the exercise distinguishes one successful bypass from unlimited or strict FIFO.
  sql(`UPDATE heavy_command_group SET state=jsonb_set(state,'{MaxBypass}','1') WHERE id=${lit(group)}`);
  const plan = await op('heavy_command_group_preview', {groupId: group});
  assert.equal(plan.hosts[0].readiness, 'observed');
  await op('heavy_command_group_change', {groupId: group, action: 'enable', requestId: randomUUID(),
    revision: plan.revision, planToken: plan.planToken, verifiedVersion: plan.hosts[0].version,
    evidence: 'Fixture only, no production activation'});
  record('setup.ndjson', {coordinatorPID: c.pid, executorPID: w.executorPID(), host: plan.hosts[0],
    maxBypass: queue().MaxBypass, capacity: capacity(), holder: row(holder), waiter: row(waiter), queued});

  const reserve = await launch(holder, 'holder', 'go');
  const held = await start(reserve);
  const command = await launch(waiter, 'waiter', 'go');
  const busy = await until('real busy observation and wait projection', 45_000, () => events().find((e: any) =>
    e.entry.ID === command.id && e.entry.Responses?.[HOST]?.Result === 'busy' &&
    e.entry.Hosts[HOST].Bytes <= e.entry.Responses[HOST].Free &&
    e.entry.Hosts[HOST].Bytes > e.entry.Responses[HOST].Remaining && parked(command).some((r: any) => !r.resumed_at)));
  const firstSmall = await launch(holder, 'first-small', 'scratch-pg', false);
  await settled(firstSmall);
  assert.equal(oneLaunch(firstSmall).length, 1);
  assert.equal(entry(command).Bypasses, 1);
  const later = [await launch(holder, 'second-small', 'scratch-pg', false), await launch(holder, 'third-small', 'scratch-pg', false)];
  await until('younger work fenced after one bypass', 30_000, () =>
    later.every(call => parked(call).some((r: any) => !r.resumed_at)));
  const pendingWork = join(waiter.turn.cwd, 'wait-fixture-work.txt');
  const work = `Uncommitted fixture work for ${waiter.id}\n`;
  writeFileSync(pendingWork, work, {flag: 'wx'});
  const local = await waiter.turn.tool('fleet', 'execution_status', {executionId: waiter.id});
  assert.equal(local.executionId, waiter.id);
  assert.equal(local.state, 'running');
  const denied = await ask('heavy_command_group_preview', {groupId: group}, MEMBER);
  assert.equal(denied.status, 403);
  const foreignTicket = await status(waiter, reserve);
  assert.notEqual(foreignTicket.code, 0);
  assert.match(foreignTicket.stderr, /Heavy command unavailable/);

  function observe(label: string, elapsedMs: number) {
    const query = json(`SELECT json_build_object('dbUtc',clock_timestamp(),
      'heartbeat',(SELECT json_build_object('at',last_seen_at,'active',payload->'activeExecutions') FROM host_observation WHERE id=${lit(HOST)}),
      'eventTypes',(SELECT coalesce(json_agg(e),'[]') FROM (
        SELECT type,count(*),max(updated_at) AS latest FROM event WHERE execution_id=${lit(waiter.id)} GROUP BY type ORDER BY type) e),
      'problems',(SELECT coalesce(json_agg(p),'[]') FROM (
        SELECT cause,rule,source,state,opened_at FROM problem
        WHERE data->>'executionId'=${lit(waiter.id)} OR data->>'taskId'=${lit(waiter.task)}
          OR cause LIKE ${lit('%' + waiter.id + '%')} OR cause LIKE ${lit('%' + waiter.task + '%')}) p),
      'task',(SELECT json_build_object('id',id,'state',state) FROM task WHERE id=${lit(waiter.task)}),
      'commands',(SELECT count(*) FROM command WHERE kind='start' AND execution_id=${lit(waiter.id)}),
      'executions',(SELECT count(*) FROM execution WHERE kind='agent_run' AND session_id=${lit(waiter.session)}))`);
    const holderWork = liveLaunch(reserve);
    const wait = launcherLog(command);
    const native = stat(waiter.turn.pid);
    const passes = later.map(launcherLog);
    const state = row(waiter);
    const snapshot = {elapsedMs, query, execution: state, native, holderWork, capacity: capacity(), wait, passes,
      uncommittedWork: readFileSync(pendingWork, 'utf8')};
    record(label + '.json', snapshot);
    assert.ok(native && !['Z', 'X'].includes(native.state));
    assert.equal(state.state, 'running');
    assert.equal(state.observation, 'confirmed');
    assert.equal(state.stop, null);
    assert.equal(state.problem, null);
    assert.equal(state.session_id, waiter.session);
    assert.equal(snapshot.uncommittedWork, work);
    assert.equal(query.task.state, 'in_progress');
    assert.equal(query.commands, 1);
    assert.equal(query.executions, 1);
    assert.ok(query.heartbeat.active.includes(waiter.id) && query.heartbeat.active.includes(holder.id));
    assert.ok(Date.now() - Date.parse(query.heartbeat.at) < minute);
    assert.deepEqual(query.problems, []);
    assert.match(snapshot.capacity, /concurrency limit \(2\/2 active\)/);
    assert.equal(holderWork?.process.identity, held.process.identity);
    assert.ok(wait.wait.some((r: any) => !r.resumed_at && r.execution_id === waiter.id && r.host_id === HOST));
    assert.ok(wait.launcher && !wait.journal.some(r => r.pid) && !existsSync(command.launches));
    assert.equal(wait.entry.Bypasses, 1);
    assert.ok(passes.every((s, i) => s.wait.some((r: any) => !r.resumed_at) && !existsSync(later[i].launches)));
    return snapshot;
  }

  const t0 = performance.now();
  record('readiness.ndjson', {busy, sessionRead: {id: local.executionId, state: local.state},
    otherPerson: denied.status, otherExecution: foreignTicket, firstSmall: launcherLog(firstSmall)});
  const initial = observe('wait-start', 0);
  for (const [label, minutes] of [['wait-after-30m', 30], ['wait-after-60m', 62]] as const) {
    if (short) {
      const age = ageNativeEvents(waiter, minutes);
      record('short-rules.ndjson', {stage: 'seeded elapsed age', ...age, request: entry(command), wait: parked(command)});
      await rulesPass(waiter, false);
    } else {
      for (let left; (left = t0 + minutes * minute - performance.now()) > 0;) await delay(left);
    }
    const result = observe(short ? `short-aged-${minutes}m` : label, Math.floor(performance.now() - t0));
    assert.equal(result.native?.identity, initial.native?.identity);
    assert.equal(result.wait.launcher?.identity, initial.wait.launcher?.identity);
    const events = (view: typeof initial) => short
      ? view.query.eventTypes.map(({type, count}: any) => ({type, count}))
      : view.query.eventTypes;
    assert.deepEqual(events(result), events(initial), 'native events changed during the quiet window');
  }
  if (short) waitBindingControls(waiter, command);

  const after = await waiter.turn.tool('fleet', 'execution_status', {executionId: waiter.id});
  assert.deepEqual([after.executionId, after.state], [waiter.id, 'running']);
  record('readiness.ndjson', {afterWindow: {id: after.executionId, state: after.state}});

  // Cancel younger requests that never launched. The original waiter is still parked.
  for (const call of later) {
    process.kill(call.launcher, 'SIGTERM');
    await settled(call);
    assert.ok(!existsSync(call.launches));
    record('recovery.ndjson', {stage: 'cancelled-before-launch', invocation: launcherLog(call)});
  }
  releaseGate(reserve);
  await settled(reserve);
  const launched = await start(command);
  assert.deepEqual(parked(command).map((r: any) => Boolean(r.resumed_at)), [true]);
  if (short) await rulesPass(waiter, false);
  record('recovery.ndjson', {stage: 'one-start', holder: launcherLog(reserve), launched});

  // Lose a committed status response for this already launched ticket. The
  // rollback from the caller's point of view is a transport error, not a state edit.
  let dropped = false;
  const lose = (path: string, body: any) => {
    if (path === '/api/hosts/heavy-command' && body?.action === 'status' && body?.ticket?.requestId === command.id) {
      return (reply: any) => {
        assert.equal(reply.state, 'granted');
        assert.equal(reply.continuation, command.id);
        assert.equal(body.ticket.generation, command.generation);
        dropped = true;
        record('recovery.ndjson', {stage: 'committed-reply-dropped', request: body.ticket, reply, launched: liveLaunch(command)});
        return undefined;
      };
    }
  };
  w.hooks.add(lose);
  const lost = await status(waiter, command);
  w.hooks.delete(lose);
  assert.ok(dropped && lost.code !== 0);
  record('recovery.ndjson', {stage: 'caller-observed-transport-loss', lost});

  const oldExecutor = stat(w.executorPID()!);
  const restartedAt = Date.now();
  await w.killExecutor();
  w.startExecutor();
  await until('new executor heartbeat', 45_000, () => sql(`SELECT 1 FROM host_observation WHERE id=${lit(HOST)}
    AND last_seen_at > to_timestamp(${restartedAt}::float8/1000) AND payload->'activeExecutions' ? ${lit(waiter.id)}`) === '1');
  assert.ok(oldExecutor && !stat(oldExecutor.pid));
  const replacement = stat(w.executorPID()!);
  assert.ok(replacement && oldExecutor.identity !== replacement.identity);
  const recovered = await status(waiter, command);
  assert.equal(recovered.code, 0);
  assert.deepEqual(JSON.parse(recovered.stdout), {State: 'granted', Launch: 'running'});
  assert.deepEqual(liveLaunch(command)?.launches, launched.launches);
  assert.equal(liveLaunch(command)?.process.identity, launched.process.identity);
  assert.equal(readFileSync(pendingWork, 'utf8'), work);
  record('recovery.ndjson', {stage: 'same-process-after-restart', oldExecutor, replacement, recovered, launched: liveLaunch(command)});

  let release: object | undefined;
  const inspectRelease = (path: string, body: any) => {
    if (path !== '/api/hosts/heavy-command' || body?.action !== 'report' ||
        body?.answer?.result !== 'released' || body?.ticket?.requestId !== command.id) return;
    const journal = readJournal(command).find(r => r.pid);
    const cgroup = scope(journal.scope);
    const remaining = stat(launched.process.pid);
    release = {stage: 'release-proof-before-coordinator-ack', ticket: body.ticket, answer: body.answer,
      journal, cgroup, remaining, coordinator: entry(command)};
    record('recovery.ndjson', release);
    assert.equal(journal.state, 'released');
    assert.equal(journal.generation, command.generation);
    assert.equal(journal.round, launched.journal.round);
    assert.ok(cgroup.absent || /(^|\n)populated 0(\n|$)/.test(cgroup.events!));
    assert.ok(!remaining || remaining.identity !== launched.process.identity || remaining.state === 'Z');
  };
  w.hooks.add(inspectRelease);
  releaseGate(command);
  await settled(command);
  w.hooks.delete(inspectRelease);
  assert.ok(release);
  const final = await status(waiter, command);
  assert.equal(final.code, 0);
  assert.deepEqual(JSON.parse(final.stdout), {State: 'settled', Launch: 'recorded'});
  record('recovery.ndjson', {stage: 'settled-same-generation', final, invocation: launcherLog(command)});

  const history = events();
  writeFileSync(join(evidence, 'coordinator-events.json'), JSON.stringify(history, null, 2) + '\n');
  for (const call of [reserve, command, firstSmall]) {
    assert.equal(history.filter((e: any) => e.entry.ID === call.id && e.entry.State === 'granted').length, 1);
    assert.equal(oneLaunch(call).length, 1);
  }
  const holderRelease = history.find((e: any) => e.entry.ID === reserve.id && e.entry.State === 'settled');
  const waiterGrant = history.find((e: any) => e.entry.ID === command.id && e.entry.State === 'granted');
  assert.ok(holderRelease.seq < waiterGrant.seq);
  assert.ok(queue().Entries.every((e: any) => e.State === 'settled'));
  assert.equal(sql('SELECT count(*) FROM heavy_command_wait WHERE resumed_at IS NULL'), '0');
  await finish(waiter);
  const next = await w.turn('queued-behind-both');
  const queuedRun = await until('queued turn starts once after freeing a slot', 30_000, () => {
    const raw = sql(`SELECT id,session_id FROM execution WHERE kind='agent_run' AND state='running' AND task_id=${lit(queued)}`);
    if (raw) {
      const [id, session] = raw.split('|');
      return {id, session, task: queued, turn: next};
    }
  });
  if (short) {
    record('short-rules.ndjson', {stage: 'unparked positive control', ...ageNativeEvents(queuedRun, 31)});
    await rulesPass(queuedRun, true);
  }
  await finish(queuedRun);
  await finish(holder);
  record('result.json', {result: 'pass', mode: short ? 'short seeded age' : 'continuous', holder: row(holder), waiter: row(waiter), queued: row(queuedRun), ticket: command.id,
    generation: command.generation, holderRelease: holderRelease.seq, waiterGrant: waiterGrant.seq});
} finally {
  await w.stop();
}
