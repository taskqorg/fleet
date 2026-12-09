import assert from 'node:assert/strict';
import {execFileSync, spawn} from 'node:child_process';
import {once} from 'node:events';
import {test} from 'node:test';
import {setTimeout as delay} from 'node:timers/promises';
import {pgdata, pgport, startCoordinator} from '../harness.ts';

// T-FLT-777: a blocked startup settlement must leave the real coordinator's updater health check available.
test('coordinator serves health while startup task settlement is blocked', {timeout: 25_000}, async () => {
  const c = await startCoordinator({name: 'startup-settlement'});
  try {
    const db = c.sql('SELECT current_database()').trim();
    const pg = ['-X', '-h', pgdata, '-p', pgport, '-U', 'postgres', '-d', db, '-v', 'ON_ERROR_STOP=1'];
    const locker = spawn('psql', pg,
      {stdio: ['pipe', 'ignore', 'inherit'], env: {...process.env, PGAPPNAME: 'fleet-test-settlement-lock'}});
    const closed = once(locker, 'close');
    let restart: Promise<void> | undefined;
    try {
      locker.stdin.write('BEGIN; LOCK TABLE task IN ACCESS EXCLUSIVE MODE;\n');
      const waitFor = async (query: string, failure: string) => {
        for (const end = Date.now() + 5_000; Date.now() < end; await delay(25)) {
          if (execFileSync('psql', [...pg, '-Atc', query], {encoding: 'utf8'}).trim() === 't') return;
        }
        assert.fail(failure);
      };
      await waitFor(`SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a USING (pid)
        WHERE a.datname = current_database() AND a.application_name = 'fleet-test-settlement-lock'
          AND l.relation = 'task'::regclass AND l.mode = 'AccessExclusiveLock' AND l.granted)`,
        'fixture did not acquire the task table lock');
      restart = c.restart();
      void restart.catch(() => {}); // The lock is released before awaiting a restart that cannot serve.
      const settleBlocked = `SELECT EXISTS (SELECT 1 FROM pg_stat_activity a
        JOIN pg_stat_activity b ON b.pid = ANY(pg_blocking_pids(a.pid))
        WHERE a.datname = current_database() AND a.query LIKE '-- name: TaskStartupSettlementIDs%'
          AND b.application_name = 'fleet-test-settlement-lock')`;
      await waitFor(settleBlocked, 'startup settlement did not block on the fixture');
      const health = await fetch(c.base + '/api/health', {signal: AbortSignal.timeout(3_000)});
      assert.equal(health.status, 200);
      assert.equal((await health.json()).database, 'ok');
      assert.equal(execFileSync('psql', [...pg, '-Atc', settleBlocked], {encoding: 'utf8'}).trim(), 't');
    } finally {
      locker.stdin.end('ROLLBACK;\n');
      await closed;
      await restart;
    }
  } finally {
    await c.stop();
  }
});
