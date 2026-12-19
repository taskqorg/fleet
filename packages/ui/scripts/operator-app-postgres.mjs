import { execFileSync } from 'node:child_process';
import { accessSync, constants, readFileSync, readdirSync, realpathSync, statSync } from 'node:fs';
import { homedir } from 'node:os';
import { delimiter, dirname, join, resolve } from 'node:path';

const tools = ['initdb', 'pg_ctl', 'pg_isready', 'psql'];

function executable(dir, tool) {
  const file = join(dir, tool);
  try {
    accessSync(file, constants.X_OK);
    if (statSync(file).isFile()) return realpathSync(file);
  } catch (error) {
    if (!['ENOENT', 'ENOTDIR', 'EACCES', 'EPERM'].includes(error.code)) throw error;
  }
}

function serverToolsMatch([initdb, pgCtl]) {
  return Boolean(initdb && pgCtl && dirname(initdb) === dirname(pgCtl));
}

function systemInstallations(dir) {
  try {
    return readdirSync(dir).filter(version => /^\d+(?:\.\d+)*$/.test(version))
      .sort((a, b) => b.localeCompare(a, 'en', { numeric: true }))
      .map(version => join(dir, version, 'bin'));
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
    return [];
  }
}

// Match the test cluster location selected by tests/harness.ts.
function clusterMajor(cwd, env, homeDir) {
  const data = env.FLEET_TRIAL_PGDATA || env.FLEET_TEST_PGDATA || join(homeDir ?? homedir(), '.cache/fleet-test/pg');
  let major;
  try {
    major = readFileSync(resolve(cwd, data, 'PG_VERSION'), 'utf8').trim();
  } catch (error) {
    if (error.code === 'ENOENT') return;
    throw error;
  }
  if (!/^[1-9]\d*(?:\.\d+)?$/.test(major)) throw new Error('Invalid PostgreSQL test cluster PG_VERSION');
  return major;
}

function installationMajor(pgCtl, cwd, env) {
  let version;
  try {
    version = execFileSync(pgCtl, ['--version'], {
      cwd, env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'], timeout: 3000,
    });
  } catch {
    return;
  }
  const match = /\bPostgreSQL\)\s+(\d+)(?:\.(\d+))?/.exec(version);
  if (match) return Number(match[1]) >= 10 ? match[1] : match[2] && `${match[1]}.${match[2]}`;
}

// Only the local operator app child needs PostgreSQL. Starting it requires a compatible server installation.
export function operatorAppPostgresEnv(cwd, {
  env = process.env,
  platform = process.platform,
  managedBrowser = false,
  postgresDir = '/usr/lib/postgresql',
  homeDir,
} = {}) {
  if (platform !== 'linux' || managedBrowser) return;

  const major = clusterMajor(cwd, env, homeDir);
  const compatible = pair => pair.every(Boolean) && serverToolsMatch(pair) &&
    (!major || installationMajor(pair[1], cwd, env) === major);
  const complete = dir => compatible(tools.map(tool => executable(dir, tool)));

  const path = env.PATH ?? '/usr/bin:/bin';
  const dirs = path.split(delimiter).map(dir => resolve(cwd, dir));
  const found = tools.map(tool => {
    for (const dir of dirs) {
      const file = executable(dir, tool);
      if (file) return file;
    }
  });
  if (compatible(found)) return;

  const installed = major ? [join(postgresDir, major, 'bin')] : systemInstallations(postgresDir);
  const bin = dirs.find(complete) ?? installed.find(complete);
  if (bin) return { ...env, PATH: [bin, path].join(delimiter) };

  const [initdb, pgCtl, pgIsReady, psql] = found;
  if (major && pgIsReady && psql) {
    // Let the harness check its socket. A stopped cluster still needs its own server tools.
    return { ...env, FLEET_ADVISORY_PG_REUSE_MAJOR: major };
  }
  if (major) throw new Error(`No compatible tools for the existing PostgreSQL ${major} test cluster`);
  if (initdb && pgCtl && !serverToolsMatch(found)) {
    throw new Error('initdb and pg_ctl resolve to different PostgreSQL installations');
  }
}
