// What the smoke (run.ts) runs against: the real coordinator and executor on one fresh database, with a stub harness and
// a stub forge (stub/), a memory object store, and a proxy between executor and coordinator that can lose a reply.
import {execFileSync, spawn, type ChildProcess} from 'node:child_process';
import {EventEmitter, once} from 'node:events';
import {chmodSync, copyFileSync, mkdirSync, mkdtempSync, rmSync, writeFileSync} from 'node:fs';
import http from 'node:http';
import {createServer, type Socket} from 'node:net';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {createInterface} from 'node:readline';
import {pgdata, pgport, root, startCoordinator} from '../harness.ts';
import {fakeS3} from '../s3-fake.ts';

export const OWNER = 'owner@trial.test', MEMBER = 'member@trial.test', HOST = 'trial-host', REPO = 'trial/example';
export type Reply = {status: number, body: any};
export type Turn = {text: string, cwd: string, output: string, pid: number, finish: (reply?: string) => void, tool: (server: string, name: string, args: object) => Promise<any>};
export type Hook = (path: string, body: any, raw: Buffer) => ((reply: any) => any) | void;

const git = (cwd: string, ...args: string[]) => execFileSync('git', ['-c', 'user.name=trial', '-c', 'user.email=trial@trial.test', '-c', 'commit.gpgsign=false', ...args], {cwd, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe']}).trim();

export async function startWorld(executorEnv: (dir: string) => Record<string, string> = () => ({}), pollWait = '2s') {
  const dir = mkdtempSync(join(tmpdir(), 'fleet-smoke-')), at = (...p: string[]) => join(dir, ...p);
  for (const d of ['bin', 'home', 'native', 'codex', 'data', 'stores', 'forge', 'checkout']) mkdirSync(at(d), {mode: 0o700});
  for (const name of ['codex', 'gh']) { copyFileSync(join(root, `tests/trial/stub/${name}.mjs`), at('bin', name)); chmodSync(at('bin', name), 0o755); }
  copyFileSync(join(root, 'tests/trial/stub/git'), at('bin/git')); chmodSync(at('bin/git'), 0o755);
  writeFileSync(at('bin/real-git'), execFileSync('sh', ['-c', 'command -v git'], {encoding: 'utf8'}).trim());
  writeFileSync(at('bin/package.json'), '{"type":"module"}');
  writeFileSync(at('forge/hosts.yml'), 'github.com:\n  user: trial-publisher\n', {mode: 0o600});
  git(dir, 'init', '-q', '--bare', '-b', 'main', 'remote.git');
  git(at('checkout'), 'init', '-q', '-b', 'main');
  writeFileSync(at('checkout/README.md'), 'invented\n');
  git(at('checkout'), 'add', '.'); git(at('checkout'), 'commit', '-qm', 'first');
  git(at('checkout'), 'push', '-q', at('remote.git'), 'main');
  git(at('checkout'), 'remote', 'add', 'origin', `https://github.com/${REPO}.git`);
  git(at('checkout'), 'update-ref', 'refs/remotes/origin/main', 'main');

  // Every wait: the condition is read again at each event of the run (a change on the stream, a finished host request, a
  // turn) until it holds or its deadline passes.
  const events = new EventEmitter().setMaxListeners(0), tick = () => events.emit('tick');
  async function until<T>(what: string, ms: number, read: () => T | Promise<T>): Promise<NonNullable<T>> {
    let late = false; const timer = setTimeout(() => { late = true; tick(); }, ms);
    try {
      for (;;) {
        const next = new Promise(r => events.once('tick', r)), v = await read();
        if (v) return v;
        if (late) throw Error(`${what}: not within ${ms} ms`);
        await next;
      }
    } finally { clearTimeout(timer); }
  }

  const s3 = await fakeS3();
  const c = await startCoordinator({name: 'smoke', env: {
    FLEET_STORE_SECRETS: at('stores'), FLEET_STORE_ENDPOINT_HOSTS: '127.0.0.1', FLEET_DEFAULT_ARTIFACT_LOCATIONS: HOST,
    FLEET_CF_ACCESS_FILE: at('unused'), FLEET_BUGSINK_DSN: '', FLEET_LOST_AFTER_MS: '60000', FLEET_RESOURCE_READS: 'on',
  }});

  // The coordinator's process, with streams that wait for it while it is down.
  let down = false;
  const halt = (signal: NodeJS.Signals, ms: number) => { down = true; return c.halt(signal, ms); };
  const start = async () => { await c.start(); down = false; events.emit('up'); };

  async function call(path: string, body: unknown, headers: Record<string, string>): Promise<Reply> {
    const r = await fetch(c.base + path, {method: 'POST', signal: AbortSignal.timeout(20_000), headers: {'content-type': 'application/json', ...headers}, body: Buffer.isBuffer(body) ? new Uint8Array(body) : JSON.stringify(body)});
    const text = await r.text();
    try { return {status: r.status, body: JSON.parse(text)}; } catch { return {status: r.status, body: text}; }
  }
  const as = (person: string) => ({authorization: 'Bearer ' + c.secret, 'x-fleet-person': person});
  const ok = (what: string, r: Reply) => { if (r.status !== 200) throw Error(`${what}: ${r.status} ${JSON.stringify(r.body)}`); return r.body; };
  const ask = (name: string, body: unknown, person = OWNER) => call('/api/ops/' + name, body, as(person));
  const op = async (name: string, body: unknown, person = OWNER) => ok(name, await ask(name, body, person));

  // The committed changes a person is sent; it reconnects from its last one, as the app does.
  function stream(person: string, cursor?: number) {
    const seen: any[] = [], ac = new AbortController(); let ready = false;
    const done = (async () => { while (!ac.signal.aborted) { try {
      const r = await fetch(c.base + '/api/stream' + (cursor === undefined ? '' : '?cursor=' + cursor), {headers: as(person), signal: ac.signal});
      if (!r.ok) throw Error('stream ' + r.status);
      let event = '';
      for await (const line of createInterface({input: (await import('node:stream')).Readable.fromWeb(r.body as any)})) {
        if (line.startsWith('event:')) event = line.slice(6).trim();
        else if (!line) event = '';
        else if (line.startsWith('data:')) { const d = JSON.parse(line.slice(5)); if (event === 'ready') { ready = true; cursor ??= d.cursor; } else if (!event) { seen.push(d); cursor = d.seq; } tick(); }
      }
    } catch {} if (!ac.signal.aborted) await new Promise(r => { events.once(down ? 'up' : 'tick', r); ac.signal.addEventListener('abort', r); }); } })();
    return {seen, ready: () => ready, close: async () => { ac.abort(); await done; }};
  }

  // Turns of the stub harness, played by the smoke.
  const turns: Turn[] = [], sockets = new Set<Socket>();
  const player = createServer(s => {
    sockets.add(s); s.on('error', () => {}).on('close', () => sockets.delete(s));
    let answer: ((line: string) => void) | undefined; const tell = (o: object) => s.write(JSON.stringify(o) + '\n');
    createInterface({input: s}).on('error', () => {}).on('line', line => {
      if (answer) return answer(line);
      turns.push({...JSON.parse(line), finish: (reply = 'done') => tell({reply}), tool: async (...call) => {
        const {result, error} = JSON.parse(await new Promise<string>(r => { answer = r; tell({call}); }));
        if (error) throw Error(error);
        return result;
      }});
      tick();
    });
  });
  await new Promise<void>(r => player.listen(0, '127.0.0.1', r));
  writeFileSync(at('bin/port'), String((player.address() as any).port));
  const turn = (marker: string, ms = 60_000) => until(`a turn with "${marker}"`, ms, () => turns.find(t => t.text.includes(marker)));

  // Between executor and coordinator. The host reports no load: whether this machine is busy is not under test, and a
  // busy host takes no run. A hook sees each request; the function it answers rewrites the reply, or loses it (undefined).
  const hooks = new Set<Hook>();
  const proxy = http.createServer(async (req, res) => {
    const chunks: Buffer[] = []; for await (const x of req) chunks.push(x as Buffer);
    const raw = Buffer.concat(chunks), path = req.url!.split('?')[0];
    let body: any; try { body = JSON.parse(raw.toString()); } catch {}
    const rewrites = [...hooks].map(h => h(path, body, raw)).filter(x => x !== undefined) as ((r: any) => any)[];
    let sent = raw;
    if (body?.load) { body.load.load1 = 0; sent = Buffer.from(JSON.stringify(body)); }
    // A host's first polls lack the capabilities it is still probing; until they are all there, no poll is held. After
    // that a poll is held briefly: a command a held poll finds busy is handed out only when the poll ends.
    const probing = !body?.capabilities?.some((x: string) => x.startsWith('publishing:'));
    const url = path === '/api/hosts/poll' ? path + (probing ? '' : `?wait=${pollWait}`) : req.url;
    const up = http.request(c.base + url, {method: req.method, headers: {...req.headers, 'accept-encoding': 'identity', 'content-length': sent.length}}, async r => {
      const parts: Buffer[] = []; try { for await (const x of r) parts.push(x as Buffer); } catch { return res.destroy(); }
      let out: any = Buffer.concat(parts);
      for (const f of rewrites) { const v = f(JSON.parse(out.toString())); if (v === undefined) { res.destroy(); return tick(); } out = Buffer.from(JSON.stringify(v)); }
      const {'content-length': _, 'transfer-encoding': __, ...headers} = r.headers;
      res.writeHead(r.statusCode!, {...headers, 'content-length': out.length}); res.end(out, tick);
    });
    up.on('error', () => res.destroy()); res.on('close', () => up.destroy()); up.end(sent);
  });
  await new Promise<void>(r => proxy.listen(0, '127.0.0.1', r));

  const token: string = (await op('hosts_register', {id: HOST})).secret;
  writeFileSync(at('host-secret'), token, {mode: 0o600});
  const host = (path: string, body: unknown, secret = token) => call('/api/hosts/' + path, body, {authorization: 'Bearer ' + secret});
  const endpoint = 'http://127.0.0.1:' + s3.port;
  const registerStore = async (id: string) => ok('store', await host('stores', {hostId: HOST, store: {id, bucket: 'fleet', endpoint, localEndpoint: endpoint, accessKeyId: 'invented', secretAccessKey: 'invented'}}));
  await registerStore('trial-store');

  let executor: ChildProcess;
  const fixtureExecutorEnv = executorEnv(dir);
  const executorPID = () => executor.pid;
  const startExecutor = () => { executor = spawn(join(root, 'go/bin/fleet-executor'), [], {cwd: dir, detached: true, stdio: ['ignore', 'ignore', process.env.FLEET_TRIAL_VERBOSE ? 'inherit' : 'ignore'], env: {
    PATH: at('bin') + ':' + process.env.PATH, HOME: at('home'), LANG: 'C.UTF-8', ...(process.env.XDG_RUNTIME_DIR ? {XDG_RUNTIME_DIR: process.env.XDG_RUNTIME_DIR} : {}),
    FLEET_DATA_DIR: at('data'), FLEET_COORDINATOR_URL: `http://127.0.0.1:${(proxy.address() as any).port}`, FLEET_HOST_ID: HOST, FLEET_HOST_SECRET_FILE: at('host-secret'),
    FLEET_CF_ACCESS_FILE: at('unused'), FLEET_BUGSINK_DSN: '', FLEET_NATIVE_HOME: at('native'), FLEET_CODEX_HOME: at('codex'), FLEET_CODEX_BIN: at('bin/codex'),
    FLEET_FORGE_CONFIG_DIR: at('forge'), FLEET_FORGE_REPOSITORIES: 'github.com/' + REPO,
    ...fixtureExecutorEnv,
  }}); };
  const killExecutor = async () => { if (executor?.exitCode === null && executor.signalCode === null) { executor.kill('SIGKILL'); await once(executor, 'exit'); } };
  process.on('exit', () => executor?.kill('SIGKILL')); // also after a crash of the smoke itself
  startExecutor();
  const changes = stream(OWNER);

  // The app's origin for a browser: the coordinator, with the credentials Cloudflare Access adds on the host.
  const site = http.createServer((req, res) => {
    const up = http.request(c.base + req.url, {method: req.method, headers: {...req.headers, ...as(OWNER)}}, r => { res.writeHead(r.statusCode!, r.headers); r.pipe(res); });
    up.on('error', () => res.destroy()); res.on('close', () => up.destroy()); req.pipe(up);
  });
  await new Promise<void>(r => site.listen(0, '127.0.0.1', r));

  // One psql session: a transaction held open while the smoke works.
  const session = () => {
    const p = spawn('psql', ['-X', '-At', '-h', pgdata, '-p', pgport, '-U', 'postgres', '-d', c.sql('SELECT current_database()').trim(), '-v', 'ON_ERROR_STOP=1'], {
      stdio: ['pipe', 'pipe', 'inherit'],
      // End a blocked SQL statement before the client's 30 s deadline. EOF alone cannot interrupt it.
      env: {...process.env, PGOPTIONS: '-c statement_timeout=25000'},
    });
    const closed = new AbortController();
    p.on('error', err => closed.abort(err));
    p.stdin.on('error', err => closed.abort(err));
    const ended = new Promise<void>(resolve => p.once('close', (code, signal) => {
      closed.abort(Error(`psql session closed (${signal ?? code})`));
      resolve();
    }));
    let out = '', n = 0; const more = new EventEmitter();
    p.stdout.on('data', b => { out += b; more.emit('data'); });
    return {
      query: async (text: string) => {
        const mark = `--${++n}--`, signal = AbortSignal.any([closed.signal, AbortSignal.timeout(30_000)]);
        signal.throwIfAborted();
        out = '';
        p.stdin.write(`${text}\n\\echo ${mark}\n`);
        while (!out.includes(mark)) await once(more, 'data', {signal});
        return out.slice(0, out.indexOf(mark)).trim();
      },
      end: async () => { p.stdin.end(); await ended; },
    };
  };

  const stop = async () => {
    await changes.close(); await killExecutor();
    for (const s of sockets) s.destroy(); // the stub harness ends with its connection
    player.close(); s3.close();
    for (const x of [proxy, site]) { x.close(); x.closeAllConnections(); }
    await c.halt('SIGKILL', 5_000); await c.stop();
    try { rmSync(dir, {recursive: true, force: true, maxRetries: 5}); } catch {} // podman, which the executor probes for, can leave folders under home that only it may remove
  };
  return {dir, at, c, halt, start, git, until, tick, call, as, ask, op, ok, stream, changes, turns, turn, hooks, host, registerStore, startExecutor, killExecutor, executorPID, session, site: `http://127.0.0.1:${(site.address() as any).port}`, stop};
}
export type World = Awaited<ReturnType<typeof startWorld>>;
