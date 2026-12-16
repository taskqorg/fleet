import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash, generateKeyPairSync, sign } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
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
