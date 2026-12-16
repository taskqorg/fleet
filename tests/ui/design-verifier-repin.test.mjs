import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash, generateKeyPairSync, sign } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { RELEASE_KEY, computePin, drift, install, measure, targets, verifyStage } from '../../deploy/design-verifier/repin.mjs';
import { validateVMConfig } from '../../deploy/design-verifier/vm-backend.mjs';

const sha = b => createHash('sha256').update(b).digest('hex');
const commit = 'c'.repeat(40);
const runtime = { chromium: '1', fontSha256: 'a'.repeat(64), imageSha256: 'b'.repeat(64), lockSha256: 'd'.repeat(64), node: '22', playwright: '2' };

function fixture(version = '1.261216.0') {
  const dir = mkdtempSync(join(tmpdir(), 'repin-'));
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const stage = join(dir, 'stage');
  mkdirSync(stage);
  const archive = `fleet-${version}-linux-amd64.tgz`;
  const body = Buffer.from('invented archive ' + version);
  const sums = Buffer.from(`${sha(body)}  ${archive}\n`);
  writeFileSync(join(stage, archive), body);
  writeFileSync(join(stage, 'SHA256SUMS'), sums);
  writeFileSync(join(stage, 'SHA256SUMS.sig'), sign(null, sums, privateKey));
  writeFileSync(join(stage, 'release.json'), JSON.stringify({ version, commit, target: 'linux-amd64' }));
  writeFileSync(join(stage, 'vm-guest-worker.mjs'), 'worker');
  writeFileSync(join(stage, 'vm-readiness.py'), 'probe');
  for (const [name, bytes] of [['golden.qcow2', 'golden ' + version], ['bios.fd', 'bios'], ['runtime.json', JSON.stringify(runtime)], ['key.pem', publicKey.export({ type: 'spki', format: 'pem' })]])
    writeFileSync(join(dir, name), bytes);
  const args = { stage, golden: join(dir, 'golden.qcow2'), bios: join(dir, 'bios.fd'), runtime: join(dir, 'runtime.json'), key: join(dir, 'key.pem'),
    clientUid: '1001', publicKey: 'e'.repeat(64), baseArtifact: 'artifact-1', bin: join(dir, 'bin'), render: join(dir, 'render'), verifier: join(dir, 'verifier') };
  return { dir, args, archiveSha: sha(body), key: publicKey.export({ type: 'spki', format: 'pem' }) };
}

test('the pin computes every hash itself and its files agree', () => {
  const f = fixture();
  const files = computePin(measure(f.args));
  const launch = JSON.parse(files['launch.json']);
  assert.equal(launch.goldenSha256, sha('golden 1.261216.0'));
  assert.equal(launch.biosSha256, sha('bios'));
  assert.equal(launch.releaseSha256, f.archiveSha);
  assert.equal(launch.guestWorkerSha256, sha('worker'));
  assert.equal(launch.releaseCommit, commit);
  const launchSha = sha(files['launch.json']);
  const capture = JSON.parse(files['capture.json']);
  const installation = JSON.parse(files['capture-installation.json']);
  const backend = JSON.parse(files['vm-backend.json']);
  assert.equal(capture.launchSha256, launchSha);
  assert.equal(installation.launchSha256, launchSha);
  assert.equal(sha(backend.launchManifest), launchSha);
  assert.deepEqual(installation.producer, { commit, version: '1.261216.0', target: 'linux-amd64' });
  assert.deepEqual(capture.producer, installation.producer);
  assert.match(files['image.env'].toString(), new RegExp(`^IMAGE_SHA256=${sha('golden 1.261216.0')}\nRELEASE_SHA256=${f.archiveSha}\nPROBE_SHA256=${sha('probe')}\n$`));
  // The verifier's own validator accepts the generated config for this release.
  const build = { files: { 'pnpm-lock.yaml': '100644:' + runtime.lockSha256 }, node: '22', chromium: '1', playwright: '2' };
  assert.equal(validateVMConfig(backend, build, { commit, target: 'linux-amd64' }).launchSha256, launchSha);
});

test('check mode reports drift, write mode removes it and a new release changes every pinned file', () => {
  const f = fixture();
  const paths = targets(f.args);
  const files = computePin(measure(f.args));
  assert.equal(drift(files, paths).length, 5);
  install(files, paths);
  assert.deepEqual(drift(files, paths), []);
  assert.deepEqual(JSON.parse(readFileSync(paths['capture-installation.json'])).producer.version, '1.261216.0');
  const next = fixture('1.261217.0');
  next.args.bin = f.args.bin; next.args.render = f.args.render; next.args.verifier = f.args.verifier;
  assert.deepEqual(drift(computePin(measure(next.args)), paths).sort(), ['capture-installation.json', 'capture.json', 'image.env', 'launch.json', 'vm-backend.json']);
});

test('an unsigned or altered release is never pinned', () => {
  const f = fixture();
  writeFileSync(join(f.args.stage, 'fleet-1.261216.0-linux-amd64.tgz'), 'tampered');
  assert.throws(() => verifyStage(f.args.stage, f.key), /archive differs/);
  const g = fixture();
  writeFileSync(join(g.args.stage, 'SHA256SUMS'), sha('x') + '  fleet-1.261216.0-linux-amd64.tgz\n');
  assert.throws(() => verifyStage(g.args.stage, g.key), /signature/);
  const h = fixture();
  writeFileSync(join(h.args.runtime), JSON.stringify({ ...runtime, extra: 1 }));
  assert.throws(() => computePin(measure(h.args)), /unexpected fields/);
});

test('the command writes in one run and --check then passes; the README key is the pinned key', () => {
  const f = fixture();
  const script = new URL('../../deploy/design-verifier/repin.mjs', import.meta.url).pathname;
  const argv = ['--stage', f.args.stage, '--golden', f.args.golden, '--bios', f.args.bios, '--runtime', f.args.runtime, '--key', f.args.key,
    '--client-uid', '1001', '--public-key', 'e'.repeat(64), '--base-artifact', 'artifact-1', '--bin', f.args.bin, '--render', f.args.render, '--verifier', f.args.verifier];
  assert.equal(spawnSync('node', [script, '--check', ...argv]).status, 1);
  assert.equal(spawnSync('node', [script, ...argv]).status, 0);
  assert.equal(spawnSync('node', [script, '--check', ...argv]).status, 0);
  assert.ok(readFileSync(new URL('../../deploy/design-verifier/README.md', import.meta.url), 'utf8').includes(RELEASE_KEY.split('\n')[1]));
  for (const sh of ['repin.sh', 'build-golden.sh'])
    assert.equal(spawnSync('sh', ['-n', new URL(`../../deploy/design-verifier/${sh}`, import.meta.url).pathname]).status, 0);
});

test('repin.sh re-pins across a release change, refuses while the broker is busy and detects a damaged active golden', () => {
  const root = mkdtempSync(join(tmpdir(), 'repin-sh-'));
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const keyPem = publicKey.export({ type: 'spki', format: 'pem' });
  const p = (...a) => join(root, ...a);
  for (const d of ['state/renderer', 'opt', 'golden', 'releases', 'bin', 'etc', 'verifier', 'stubs']) mkdirSync(p(d), { recursive: true });
  writeFileSync(p('key.pem'), keyPem); writeFileSync(p('bios.bin'), 'bios'); writeFileSync(p('runtime.json'), JSON.stringify(runtime));
  writeFileSync(p('stubs/systemctl'), `#!/bin/sh\n[ "$1" = restart ] && [ -e "${p('failrestart')}" ] && exit 1\nexit 0\n`, { mode: 0o755 });
  writeFileSync(p('stubs/pgrep'), `#!/bin/sh\n[ -e "${p('busy')}" ]\n`, { mode: 0o755 });
  const release = (version, n) => { // a signed stage with a real archive whose install.sh is a recording stub
    const build = p('build' + n); mkdirSync(join(build, 'deploy/design-verifier'), { recursive: true });
    writeFileSync(join(build, 'deploy/design-verifier/build-inputs.json'), JSON.stringify({ files: { 'pnpm-lock.yaml': '100644:' + runtime.lockSha256 }, node: '22', chromium: '1', playwright: '2' }));
    for (const f of ['repin.sh', 'repin.mjs', 'build-golden.sh'])
      writeFileSync(join(build, 'deploy/design-verifier', f), readFileSync(new URL(`../../deploy/design-verifier/${f}`, import.meta.url)));
    // The recorded switch of `current`, as the real install.sh does. A file named fail makes it fail first.
    writeFileSync(join(build, 'deploy/design-verifier/install.sh'),
      `[ -e "${p('fail')}" ] && exit 1\nln -sfn "$(cd "$(dirname "$0")/../.." && pwd -P)" "${p('current')}"\n`);
    const archive = `fleet-${version}-linux-amd64.tgz`, stage = p('state/renderer', 'sha' + n); mkdirSync(stage);
    assert.equal(spawnSync('tar', ['-czf', join(stage, archive), '-C', build, '.']).status, 0);
    const sums = Buffer.from(`${sha(readFileSync(join(stage, archive)))}  ${archive}\n`);
    writeFileSync(join(stage, 'SHA256SUMS'), sums); writeFileSync(join(stage, 'SHA256SUMS.sig'), sign(null, sums, privateKey));
    writeFileSync(join(stage, 'release.json'), JSON.stringify({ version, commit: String(n).repeat(40), target: 'linux-amd64' }));
    writeFileSync(join(stage, 'vm-guest-worker.mjs'), 'w'); writeFileSync(join(stage, 'vm-readiness.py'), 'r');
    for (const f of ['vm-broker.py', 'vm-preflight.py', 'vm-capture.py', 'vm-capture-host.py']) writeFileSync(join(stage, f), `${f} ${version}`);
    writeFileSync(p('golden', version + '.qcow2'), 'golden ' + version);
  };
  const deploy = version => writeFileSync(p('state/pds18-state.json'), JSON.stringify({ coordinator: { last: { state: 'ok', version } } }));
  const sh = (...args) => spawnSync('sh', [new URL('../../deploy/design-verifier/repin.sh', import.meta.url).pathname, ...args], {
    encoding: 'utf8', env: { ...process.env, VERIFIER_CURRENT: p('current'), ETC_RENDER: p('etc'), RENDER_BIN: p('bin'), RELEASE_KEY_FILE: p('key.pem'), PATH: `${p('stubs')}:${process.env.PATH}`, CLIENT_UID: '1001', PUBLIC_KEY: 'e'.repeat(64),
      BASE_ARTIFACT: 'a1', BASE_IMAGE: 'unused', STATE: p('state'), BIOS: p('bios.bin'), RENDER_OPT: p('opt'), GOLDEN_DIR: p('golden'), VERIFIER_RELEASES: p('releases'),
      PIN_PATHS: `--bin ${p('bin')} --render ${p('etc')} --verifier ${p('verifier')} --runtime ${p('runtime.json')} --key ${p('key.pem')}` } });
  release('1.261216.0', 1); release('1.261217.0', 2);
  writeFileSync(p('opt/image.qcow2'), 'older golden');
  deploy('1.261216.0');
  { const r = sh('--check'); assert.equal(r.status, 1, r.stderr); }
  writeFileSync(p('busy'), '');
  assert.equal(sh().status, 75);
  assert.equal(spawnSync('test', ['-e', p('etc/capture-installation.json')]).status, 1, 'a busy broker changes nothing');
  spawnSync('rm', [p('busy')]);
  assert.equal(sh().status, 0);
  assert.equal(realpathSync(p('current')), realpathSync(p('releases/v1.261216.0')));
  assert.equal(sh('--check').status, 0);
  // The next release: the old pin is stale until re-pinned, and the verifier is switched to the new release.
  deploy('1.261217.0');
  assert.equal(sh('--check').status, 1);
  // A failed activation leaves the pin files written but is still drift, and the next run retries it.
  writeFileSync(p('fail'), '');
  assert.notEqual(sh().status, 0);
  assert.equal(JSON.parse(readFileSync(p('etc/capture-installation.json'))).producer.version, '1.261216.0', 'no pin file is written before the switch');
  assert.equal(realpathSync(p('current')), realpathSync(p('releases/v1.261216.0')));
  assert.equal(sh('--check').status, 1);
  spawnSync('rm', [p('fail')]);
  // A failing verifier restart after the pin is written is drift too, and is retried.
  writeFileSync(p('failrestart'), '');
  assert.notEqual(sh().status, 0);
  assert.equal(sh('--check').status, 1);
  spawnSync('rm', [p('failrestart')]);
  assert.equal(sh().status, 0);
  assert.equal(readFileSync(p('bin/vm-broker.py'), 'utf8'), 'vm-broker.py 1.261217.0');
  assert.equal(realpathSync(p('current')), realpathSync(p('releases/v1.261217.0')));
  assert.equal(JSON.parse(readFileSync(p('etc/capture-installation.json'))).producer.version, '1.261217.0');
  assert.equal(sh('--check').status, 0);
  // A damaged active golden is drift even though the cache and the metadata are intact.
  writeFileSync(p('opt/image.qcow2'), 'corrupt');
  assert.equal(sh('--check').status, 1);
});

test('a runtime that does not match the release build pins is never pinned', () => {
  const f = fixture();
  const m = measure(f.args);
  const build = { files: { 'pnpm-lock.yaml': '100644:' + runtime.lockSha256 }, node: '22', chromium: '1', playwright: '2' };
  assert.ok(computePin({ ...m, build }));
  assert.throws(() => computePin({ ...m, build: { ...build, chromium: '9' } }), /build pins/);
  assert.throws(() => computePin({ ...m, build: { ...build, files: { 'pnpm-lock.yaml': '100644:' + 'f'.repeat(64) } } }), /build pins/);
});
