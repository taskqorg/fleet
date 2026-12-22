// A project's PostgreSQL read grant as an agent uses it (S3): the real gateway, a run token, and SSH to the server.
import {execFileSync, spawn} from 'node:child_process';
import {createHash} from 'node:crypto';
import {once} from 'node:events';
import {mkdirSync, writeFileSync} from 'node:fs';
import {join} from 'node:path';
import {freePort, pgdata, pgport, root} from '../harness.ts';

// readGrant: one sql_query through a read grant for the database role user of database. The role itself may write: what
// refuses a write is the grant. Answers the status, the reply and the SQLSTATE header.
export async function readGrant(dir: string, database: string, user: string) {
  const at = (...p: string[]) => join(dir, 'gateway', ...p), sha = (s: string) => createHash('sha256').update(s).digest('hex');
  for (const d of ['keys', 'state', 'access/trial']) mkdirSync(at(d), {recursive: true, mode: 0o700});
  execFileSync('ssh-keygen', ['-q', '-t', 'ed25519', '-N', '', '-C', '', '-f', at('access/trial/id')]);
  writeFileSync(at('access/trial/pw'), 'invented\n', {mode: 0o600});
  execFileSync('go', ['build', '-o', at('sshd'), join(root, 'tests/trial/stub/sshd/main.go')], {cwd: join(root, 'go'), env: {...process.env, CGO_ENABLED: '0'}, stdio: 'inherit'});
  const sshd = spawn(at('sshd'), [at('access/trial/id.pub'), join(pgdata, '.s.PGSQL.' + pgport)], {stdio: ['ignore', 'pipe', 'inherit']});
  const [address, ...hostKey] = String((await once(sshd.stdout, 'data'))[0]).trim().split(' ');
  const listen = `127.0.0.1:${await freePort()}`;
  writeFileSync(at('snapshot.json'), JSON.stringify({schema: 2, generated_ms: 1, usageTokenSha256: sha('invented-usage'),
    providers: {'project-postgres': {baseUrl: 'http://unused.invalid', transport: 'postgres', tools: {sql_query: {method: 'POST', path: '/sql_query', unit: 'calls'}}}},
    connections: {'trial-postgres': {provider: 'project-postgres', tools: ['sql_query'], intake: 'all', keys: [], blocked: [], access: {
      grant: 'grant:trial', level: 'read', user: 'trial', key: 'trial/id', hops: [{address, hostKey: hostKey.join(' ')}], dbUser: user, password: 'trial/pw', database}}},
    tokens: [{sha256: sha('invented-run'), executionId: 'trial', experimentId: '', directedBy: '', projectId: 'trial-b', connections: ['trial-postgres']}]}), {mode: 0o600});
  writeFileSync(at('config.json'), JSON.stringify({listen, snapshot: at('snapshot.json'), keys_dir: at('keys'), state_dir: at('state')}), {mode: 0o600});
  const gateway = spawn(join(root, 'go/bin/fleet-gateway'), ['serve', at('config.json')], {stdio: ['ignore', 'ignore', 'inherit']});
  for (const end = Date.now() + 10_000; ;) {
    try { await fetch(`http://${listen}/healthz`); break; } catch (e) { if (gateway.exitCode !== null || Date.now() > end) throw e; await once(gateway, 'exit', {signal: AbortSignal.timeout(50)}).catch(() => {}); }
  }
  const query = async (text: string) => {
    const r = await fetch(`http://${listen}/v1/call/trial-postgres/sql_query`, {method: 'POST', signal: AbortSignal.timeout(10_000), headers: {authorization: 'Bearer invented-run', 'content-type': 'application/json'}, body: JSON.stringify({sql: text})});
    return {status: r.status, state: r.headers.get('x-fleet-call-sql-state'), body: await r.json() as any};
  };
  return {query, stop: async () => { for (const p of [gateway, sshd]) if (p.exitCode === null) { p.kill('SIGKILL'); await once(p, 'exit'); } }};
}
