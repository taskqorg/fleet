import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, join } from 'node:path';
import test from 'node:test';
import { operatorAppPostgresEnv } from '../../packages/ui/scripts/operator-app-postgres.mjs';

const tools = ['initdb', 'pg_ctl', 'pg_isready', 'psql'];

function fixture(t) {
  const cwd = mkdtempSync(join(tmpdir(), 'fleet-operator-postgres-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  return { cwd, platform: 'linux', homeDir: cwd, postgresDir: join(cwd, 'system') };
}

function install(bin, version, commands = tools) {
  mkdirSync(bin, { recursive: true });
  for (const command of commands) {
    const script = `#!/bin/sh\nif [ "$1" = --version ]; then printf '%s\\n' '${command} (PostgreSQL) ${version}.4'; else printf '%s' '${version}'; fi\n`;
    writeFileSync(join(bin, command), script, { mode: 0o700 });
  }
}

test('operator app keeps working PATH and leaves other platforms and managed browser alone', t => {
  const { cwd, ...options } = fixture(t);
  const ready = join(cwd, 'ready');
  install(ready, 16);
  const env = Object.freeze({ PATH: ready });
  assert.equal(operatorAppPostgresEnv(cwd, { ...options, env }), undefined);

  const incomplete = Object.freeze({ PATH: join(cwd, 'absent') });
  install(join(options.postgresDir, '16', 'bin'), 16);
  assert.equal(operatorAppPostgresEnv(cwd, { ...options, env: incomplete, platform: 'darwin' }), undefined);
  assert.equal(operatorAppPostgresEnv(cwd, { ...options, env: incomplete, managedBrowser: true }), undefined);
});

test('operator app runs initdb and pg_ctl from one complete installation with a partial PATH', t => {
  const { cwd, ...options } = fixture(t);
  const first = join(cwd, 'first');
  const second = join(cwd, 'second');
  install(first, 15, ['initdb']);
  install(second, 17, ['pg_ctl']);
  install(join(options.postgresDir, '18', 'bin'), 18, ['initdb']);
  install(join(options.postgresDir, '9', 'bin'), 9);
  const bin = join(options.postgresDir, '16', 'bin');
  install(bin, 16);

  const env = Object.freeze({ PATH: [first, second].join(delimiter), OTHER: 'retained' });
  const before = process.env.PATH;
  const child = operatorAppPostgresEnv(cwd, { ...options, env });
  assert.deepEqual(child, { ...env, PATH: [bin, env.PATH].join(delimiter) });
  assert.equal(execFileSync('initdb', [], { cwd, env: child, encoding: 'utf8' }), '16');
  assert.equal(execFileSync('pg_ctl', [], { cwd, env: child, encoding: 'utf8' }), '16');
  assert.equal(execFileSync('initdb', [], { cwd, env, encoding: 'utf8' }), '15');
  assert.equal(execFileSync('pg_ctl', [], { cwd, env, encoding: 'utf8' }), '17');
  const configured = join(cwd, 'configured');
  install(configured, 14);
  const configuredEnv = { PATH: [first, configured].join(delimiter) };
  const configuredChild = operatorAppPostgresEnv(cwd, { ...options, env: configuredEnv });
  assert.equal(execFileSync('initdb', [], { cwd, env: configuredChild, encoding: 'utf8' }), '14');
  assert.equal(execFileSync('pg_ctl', [], { cwd, env: configuredChild, encoding: 'utf8' }), '14');
  assert.equal(process.env.PATH, before);
});

test('operator app surfaces missing PostgreSQL and refuses mixed symlink targets without a fallback', t => {
  const { cwd, ...options } = fixture(t);
  const empty = join(cwd, 'empty');
  mkdirSync(empty);
  const missing = { PATH: empty };
  assert.equal(operatorAppPostgresEnv(cwd, { ...options, env: missing }), undefined);
  assert.equal(spawnSync('initdb', [], { cwd, env: missing }).error?.code, 'ENOENT');

  const mixed = join(cwd, 'mixed');
  const pg15 = join(cwd, '15');
  const pg17 = join(cwd, '17');
  install(mixed, 17, ['psql', 'pg_isready']);
  install(pg15, 15, ['initdb']);
  install(pg17, 17, ['pg_ctl']);
  symlinkSync(join(pg15, 'initdb'), join(mixed, 'initdb'));
  symlinkSync(join(pg17, 'pg_ctl'), join(mixed, 'pg_ctl'));
  assert.throws(() => operatorAppPostgresEnv(cwd, { ...options, env: { PATH: mixed } }),
    /initdb and pg_ctl resolve to different PostgreSQL installations/);
});


test('an existing test cluster selects its own major for trial, test and default data directories', t => {
  const { cwd, ...options } = fixture(t);
  const pg16 = join(options.postgresDir, '16', 'bin');
  const pg17 = join(options.postgresDir, '17', 'bin');
  install(pg16, 16);
  install(pg17, 17);
  const trial = join(cwd, 'trial');
  const other = join(cwd, 'other');
  const normal = join(cwd, '.cache', 'fleet-test', 'pg');
  for (const [dir, version] of [[trial, '16'], [other, '17'], [normal, '16']]) {
    mkdirSync(dir, { recursive: true });
    writeFileSync(join(dir, 'PG_VERSION'), version + '\n');
  }
  const cases = [
    { PATH: '', FLEET_TRIAL_PGDATA: 'trial', FLEET_TEST_PGDATA: other },
    { PATH: '', FLEET_TEST_PGDATA: trial },
    { PATH: pg17 },
  ];
  for (const env of cases) {
    const child = operatorAppPostgresEnv(cwd, { ...options, env });
    assert.ok(child);
    assert.equal(execFileSync('pg_ctl', ['--version'], { cwd, env: child, encoding: 'utf8' }).trim(), 'pg_ctl (PostgreSQL) 16.4');
  }
  assert.equal(operatorAppPostgresEnv(cwd, { ...options, env: { PATH: pg16 } }), undefined);
  assert.equal(readFileSync(join(trial, 'PG_VERSION'), 'utf8'), '16\n');
  assert.equal(readFileSync(join(other, 'PG_VERSION'), 'utf8'), '17\n');
  assert.equal(readFileSync(join(normal, 'PG_VERSION'), 'utf8'), '16\n');
});

test('an existing test cluster without matching tools reports its version without changing data', t => {
  const { cwd, ...options } = fixture(t);
  const bin = join(options.postgresDir, '17', 'bin');
  install(bin, 17, ['initdb', 'pg_ctl']);
  const pgdata = join(cwd, 'retained');
  mkdirSync(pgdata);
  const marker = join(pgdata, 'PG_VERSION');
  writeFileSync(marker, '16\n');
  assert.throws(() => operatorAppPostgresEnv(cwd, { ...options, env: { PATH: bin, FLEET_TEST_PGDATA: pgdata } }),
    /existing PostgreSQL 16 test cluster/);
  assert.equal(readFileSync(marker, 'utf8'), '16\n');
});

test('the advisory harness reuses a ready cluster with client tools and refuses to start it when stopped', t => {
  const { cwd, ...options } = fixture(t);
  const clients = join(cwd, 'clients');
  const pgdata = join(cwd, 'shared test cluster');
  const port = '54999';
  mkdirSync(clients);
  mkdirSync(pgdata);
  writeFileSync(join(pgdata, 'PG_VERSION'), '16\n');
  writeFileSync(join(clients, 'pg_isready'), `#!/bin/sh
[ "$#" = 6 ] && [ "$1" = -h ] && [ "$2" = "$QA_EXPECTED_SOCKET" ] &&
[ "$3" = -p ] && [ "$4" = "$QA_EXPECTED_PORT" ] && [ "$5" = -U ] &&
[ "$6" = postgres ] && [ "$QA_CLUSTER_STATE" = ready ]
`, { mode: 0o700 });
  // Stop at the first client command before the harness builds configuration or launches a coordinator.
  writeFileSync(join(clients, 'psql'), `#!/bin/sh
[ "$1" = -h ] && [ "$2" = "$QA_EXPECTED_SOCKET" ] &&
[ "$3" = -p ] && [ "$4" = "$QA_EXPECTED_PORT" ] && exit 93
exit 94
`, { mode: 0o700 });

  const env = Object.freeze({
    PATH: clients, FLEET_TRIAL_PGDATA: pgdata, FLEET_TRIAL_PGPORT: port,
    FLEET_TEST_PGDATA: join(cwd, 'unused'), FLEET_TEST_PGPORT: '54998',
    QA_EXPECTED_SOCKET: pgdata, QA_EXPECTED_PORT: port,
  });
  const probe = `import { startCoordinator } from ${JSON.stringify(new URL('../harness.ts', import.meta.url).href)};
try {
  await startCoordinator();
  process.exitCode = 100;
} catch (error) {
  console.log(JSON.stringify({ status: error.status ?? null, message: error.message }));
}`;
  const run = (state, path = clients) => {
    const childEnv = { ...env, PATH: path, QA_CLUSTER_STATE: state };
    const resolved = operatorAppPostgresEnv(cwd, { ...options, env: childEnv }) ?? childEnv;
    assert.equal(resolved.PATH, path);
    return JSON.parse(execFileSync(process.execPath, ['--input-type=module', '-e', probe],
      { cwd, env: resolved, encoding: 'utf8', timeout: 5000 }));
  };

  assert.equal(run('ready').status, 93);
  assert.match(run('stopped').message, /existing PostgreSQL 16 test cluster/);

  const wrongServer = join(cwd, 'wrong-server');
  install(wrongServer, 17, ['initdb', 'pg_ctl']);
  const mixedPath = [clients, wrongServer].join(delimiter);
  assert.equal(run('ready', mixedPath).status, 93);
  assert.match(run('stopped', mixedPath).message, /existing PostgreSQL 16 test cluster/);
  assert.equal(readFileSync(join(pgdata, 'PG_VERSION'), 'utf8'), '16\n');
});
