import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { createHash, generateKeyPairSync, sign } from 'node:crypto';
import { appendFileSync, chmodSync, cpSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, lstatSync, readlinkSync, realpathSync, rmSync, symlinkSync, utimesSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { RELEASE_KEY, computePin, drift, fileSha, install, measure, saveHashCache, targets, useHashCache, verifyStage } from '../../deploy/design-verifier/repin.mjs';
import { validateVMConfig } from '../../deploy/design-verifier/vm-backend.mjs';

const sha = b => createHash('sha256').update(b).digest('hex');
// A real source repository: each release is a commit, and its base bundle is made by the release build's own script.
const gitEnv = { ...process.env, GIT_CONFIG_GLOBAL: '/dev/null', GIT_CONFIG_NOSYSTEM: '1', GIT_AUTHOR_NAME: 'Invented', GIT_AUTHOR_EMAIL: 'invented@example.invalid',
  GIT_COMMITTER_NAME: 'Invented', GIT_COMMITTER_EMAIL: 'invented@example.invalid' };
const git = (cwd, ...args) => { const r = spawnSync('git', args, { cwd, encoding: 'utf8', env: gitEnv }); assert.equal(r.status, 0, r.stderr); return r.stdout.trim(); };
const source = mkdtempSync(join(tmpdir(), 'repin-source-'));
git(source, 'init', '-q');
const baseBundleScript = new URL('../../deploy/design-verifier/base-bundle.sh', import.meta.url).pathname;
// A new commit for one release and its depth-one bundle at out; returns the commit.
function sourceRelease(version, out) {
  writeFileSync(join(source, 'VERSION'), version + ' ' + Math.random());
  git(source, 'add', 'VERSION');
  git(source, 'commit', '-q', '-m', 'release ' + version);
  const commit = git(source, 'rev-parse', 'HEAD');
  const r = spawnSync('sh', [baseBundleScript, source, commit, out], { encoding: 'utf8', env: gitEnv });
  assert.equal(r.status, 0, r.stderr);
  return commit;
}
const runtime = { chromium: '1', fontSha256: 'a'.repeat(64), imageSha256: 'b'.repeat(64), lockSha256: 'd'.repeat(64), node: '22', playwright: '2' };

function fixture(version = '1.261216.0') {
  const dir = mkdtempSync(join(tmpdir(), 'repin-'));
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const stage = join(dir, 'stage');
  mkdirSync(stage);
  const archive = `fleet-${version}-linux-amd64.tgz`;
  const commit = sourceRelease(version, join(dir, 'base.bundle'));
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
    clientUid: '1001', publicKey: 'e'.repeat(64), baseBundle: join(dir, 'base.bundle'), bin: join(dir, 'bin'), render: join(dir, 'render'), verifier: join(dir, 'verifier') };
  return { dir, args, commit, archiveSha: sha(body), key: publicKey.export({ type: 'spki', format: 'pem' }) };
}

test('the pin computes every hash itself and its files agree', () => {
  const f = fixture(), commit = f.commit;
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
  // The coordinator's base is the release's own bundle, by digest: nothing names an artifact.
  assert.deepEqual(installation.baseBundle, { path: f.args.baseBundle, sha256: sha(readFileSync(f.args.baseBundle)) });
  assert.equal('baseArtifact' in installation, false);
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
  // A base bundle of another commit, or no bundle at all, is never pinned.
  const i = fixture(), other = fixture('1.261217.0');
  assert.throws(() => measure({ ...i.args, baseBundle: other.args.baseBundle }), /does not hold release commit/);
  writeFileSync(i.args.baseBundle, 'not a bundle');
  assert.throws(() => measure(i.args), /not a readable git bundle/);
});

test('the command writes in one run and --check then passes; the README key is the pinned key', () => {
  const f = fixture();
  const script = new URL('../../deploy/design-verifier/repin.mjs', import.meta.url).pathname;
  const argv = ['--stage', f.args.stage, '--golden', f.args.golden, '--bios', f.args.bios, '--runtime', f.args.runtime, '--key', f.args.key,
    '--client-uid', '1001', '--public-key', 'e'.repeat(64), '--base-bundle', f.args.baseBundle, '--bin', f.args.bin, '--render', f.args.render, '--verifier', f.args.verifier];
  assert.equal(spawnSync('node', [script, '--check', ...argv]).status, 1);
  assert.equal(spawnSync('node', [script, ...argv]).status, 0);
  assert.equal(spawnSync('node', [script, '--check', ...argv]).status, 0);
  assert.ok(readFileSync(new URL('../../deploy/design-verifier/README.md', import.meta.url), 'utf8').includes(RELEASE_KEY.split('\n')[1]));
  for (const sh of ['repin.sh', 'build-golden.sh', 'base-bundle.sh'])
    assert.equal(spawnSync('sh', ['-n', new URL(`../../deploy/design-verifier/${sh}`, import.meta.url).pathname]).status, 0);
});

// A PDS18-shaped world for the documented command: signed stages as the updater retains them, release archives built
// like deploy/build-release.sh (tar -C stage . => members ./deploy/design-verifier/...) carrying this checkout's
// deploy/design-verifier, the real install.sh, and stubs only for root-only system tools.
function world() {
  const root = realpathSync(mkdtempSync(join(tmpdir(), 'repin-sh-')));
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const p = (...a) => join(root, ...a);
  for (const d of ['state/renderer', 'opt', 'golden', 'base/releases', 'bin', 'etc', 'verifier', 'units', 'stubs', 'runtime', 'tmp', 'render-state/work'])
    mkdirSync(p(d), { recursive: true });
  writeFileSync(p('key.pem'), publicKey.export({ type: 'spki', format: 'pem' }));
  writeFileSync(p('bios.bin'), 'seabios'); writeFileSync(p('runtime/runtime.json'), JSON.stringify(runtime)); writeFileSync(p('runtime/x'), 'rt');
  const stub = (name, body) => writeFileSync(p('stubs', name), `#!/bin/sh\n${body}\n`, { mode: 0o755 });
  // Each systemctl call is logged with the drain and job markers, the installed pin version and the `current` target.
  // The broker is active; a job marked in its state ends after the number of status checks in job-ends-after.
  stub('systemctl', `v=$(sed -n 's/.*"version":"\\([^"]*\\)".*/\\1/p' "${p('etc/capture-installation.json')}" 2>/dev/null)
d=0; [ -e "${p('render-state/repin-drain')}" ] && d=1
j=0; [ -e "${p('render-state/work/job-active')}" ] && j=1
echo "$* | drain=$d job=$j | pin=$v | current=$(readlink "${p('base/current')}")" >> "${p('systemctl.log')}"
if [ "$1" = is-active ] && [ -e "${p('job-ends-after')}" ]; then
  n=$(cat "${p('job-ends-after')}"); n=$((n - 1)); echo $n > "${p('job-ends-after')}"
  [ $n -gt 0 ] || rm -f "${p('render-state/work/job-active')}"
fi
[ "$1" = is-active ] && [ -e "${p('broker-down')}" ] && exit 3
[ "$1" = restart ] && [ -e "${p('fail-restart')}" ] && exit 1
[ "$1 $2" = "enable --now" ] && [ -e "${p('fail-install')}" ] && exit 1
exit 0`);
  stub('id', 'echo 0');
  stub('timeout', 'shift; exec "$@"');
  // A golden image is a file holding the path of its fake root tree; qemu-nbd and mount hand that tree to the build.
  const seed = t => { mkdirSync(join(t, 'etc/cloud'), { recursive: true }); mkdirSync(join(t, 'usr'), { recursive: true }); mkdirSync(join(t, 'opt/fleet-design-runtime'), { recursive: true });
    writeFileSync(join(t, 'etc/passwd'), 'root:x:0:0::/root:/bin/sh\n'); writeFileSync(join(t, 'etc/group'), 'root:x:0:\n');
    writeFileSync(join(t, 'etc/cloud/cloud-init.disabled'), ''); writeFileSync(join(t, 'opt/fleet-design-runtime/runtime.json'), JSON.stringify(runtime)); return t; };
  const image = (file, tree = seed(mkdtempSync(p('trees', 'g')))) => writeFileSync(file, tree);
  mkdirSync(p('trees'));
  stub('qemu-img', `if [ "$1" = convert ]; then cp "$4" "$5"; exit 0; fi
[ "$1" = create ] || exit 0
while [ $# -gt 0 ]; do [ "$1" = -b ] && src=$2; last=$1; shift; done
t=$(mktemp -d "${p('trees')}/o.XXXXXX"); cp -a "$(cat "$src")/." "$t"; printf %s "$t" > "$last"`);
  stub('qemu-nbd', `[ -e "${p('fail-nbd')}" ] && exit 1
case "$1" in --connect=*) for a; do img=$a; done; printf %s "$img" > "${p('nbd.img')}"; echo "$*" >> "${p('nbd.log')}";; esac`);
  stub('mount', `for a; do mp=$a; done; touch "${p('mounted')}"; t="$(cat "$(cat "${p('nbd.img')}")")"; [ -d "$t" ] || t="${p('seed')}"; cp -a "$t/." "$mp"`);
  stub('umount', `rm -f "${p('mounted')}"; t=$(cat "$(cat "${p('nbd.img')}")"); [ -d "$t" ] || exit 0; rm -rf "$t"; mkdir "$t"; cp -a "$1/." "$t"`);
  stub('mountpoint', `[ -e "${p('mounted')}" ]`);
  stub('modprobe', 'exit 0'); stub('udevadm', 'exit 0');
  // The shadow tools: groupadd and useradd refuse an existing id the way the real ones do.
  stub('groupadd', `echo "groupadd $*" >> "${p('accounts.log')}"; o=; while [ $# -gt 0 ]; do case "$1" in --root) r=$2; shift;; -o) o=1;; esac; n=$1; shift; done
[ -z "$o" ] && grep -q ':990:' "$r/etc/group" && exit 4; echo "$n:x:990:" >> "$r/etc/group"`);
  stub('useradd', `echo "useradd $*" >> "${p('accounts.log')}"; while [ $# -gt 0 ]; do case "$1" in --root) r=$2; shift;; esac; n=$1; shift; done
grep -q "^$n:" "$r/etc/passwd" && exit 9; echo "$n:x:990:990::/:/usr/sbin/nologin" >> "$r/etc/passwd"`);
  seed(p('seed')); image(p('base.qcow2'));
  const releases = {};
  const release = (version, n, { drop, marker } = {}) => {
    const build = p('build' + n), dv = join(build, 'deploy/design-verifier');
    mkdirSync(build);
    cpSync(new URL('../../deploy/design-verifier', import.meta.url).pathname, dv, { recursive: true });
    writeFileSync(join(dv, 'build-inputs.json'), JSON.stringify({ files: { 'pnpm-lock.yaml': '100644:' + runtime.lockSha256 }, node: '22', chromium: '1', playwright: '2' }));
    const commitN = sourceRelease(version, join(dv, 'base.bundle'));
    writeFileSync(join(build, 'release.json'), JSON.stringify({ version, previous: '', commit: commitN, target: 'linux-amd64' }));
    // This release's own procedure says that it ran, so the handoff to the newest scripts is observable.
    if (marker) writeFileSync(join(dv, 'repin.sh'), readFileSync(join(dv, 'repin.sh'), 'utf8').replace('set -eu\n', `set -eu\necho "$(cd "$(dirname "$0")" && pwd -P)" >> "${p('handoff.log')}"\n`));
    if (drop) rmSync(join(dv, drop));
    const archive = `fleet-${version}-linux-amd64.tgz`, stage = p('state/renderer', 'sha' + n);
    mkdirSync(stage);
    assert.equal(spawnSync('tar', ['-czf', join(stage, archive), '-C', build, '.']).status, 0);
    const sums = Buffer.from(`${sha(readFileSync(join(stage, archive)))}  ${archive}\n`);
    writeFileSync(join(stage, 'SHA256SUMS'), sums); writeFileSync(join(stage, 'SHA256SUMS.sig'), sign(null, sums, privateKey));
    writeFileSync(join(stage, 'release.json'), JSON.stringify({ version, commit: commitN, target: 'linux-amd64' }));
    for (const f of ['vm-guest-worker.mjs', 'vm-readiness.py', 'vm-broker.py', 'vm-preflight.py', 'vm-capture.py', 'vm-capture-host.py'])
      writeFileSync(join(stage, f), `${f} ${version}`);
    releases[version] = { stage, archive: join(stage, archive), commit: commitN };
  };
  const deploy = version => writeFileSync(p('state/pds18-state.json'), JSON.stringify({ coordinator: { last: { state: 'ok', version } } }));
  // repin.env is written once, as on PDS18, and names no release.
  writeFileSync(p('etc/repin.env'), `CLIENT_UID=1001\nPUBLIC_KEY=${'e'.repeat(64)}\nBASE_IMAGE=${p('base.qcow2')}\n`);
  const env = { ...process.env, PATH: `${p('stubs')}:${process.env.PATH}`, TMPDIR: p('tmp'), NODE: process.execPath, REPIN_ENV: p('etc/repin.env'),
    FLEET_VERIFIER_BASE: p('base'), SYSTEMD_DIR: p('units'), ETC_RENDER: p('etc'), RENDER_BIN: p('bin'), VERIFIER_ETC: p('verifier'), RELEASE_KEY_FILE: p('key.pem'),
    STATE: p('state'), BIOS: p('bios.bin'), RENDER_OPT: p('opt'), GOLDEN_DIR: p('golden/cache'), RUNTIME_DIR: p('runtime'),
    RENDER_STATE: p('render-state'), REPIN_LOCK: p('repin.lock'), HASH_CACHE: p('cache/hashes.json'), DRAIN_WAIT: '30',
    PIN_PATHS: `--key ${p('key.pem')}` };
  for (const k of ['REPIN_HANDOFF', 'CLIENT_UID', 'PUBLIC_KEY', 'BASE_IMAGE', 'BASE_ARTIFACT']) delete env[k];
  // The documented command: /opt/fleet-design-verifier/current/deploy/design-verifier/repin.sh
  const documented = p('base/current/deploy/design-verifier/repin.sh');
  const run = (script, ...args) => spawnSync('sh', [script, ...args], { encoding: 'utf8', env });
  const repin = (...args) => run(documented, ...args);
  // First time only (README): extract the release that carries the scripts and run its own repin.sh.
  const extract = version => {
    mkdirSync(p('base/releases', 'v' + version));
    assert.equal(spawnSync('tar', ['-xzf', releases[version].archive, '-C', p('base/releases', 'v' + version)]).status, 0);
    return p('base/releases', 'v' + version, 'deploy/design-verifier/repin.sh');
  };
  const pinFiles = () => [p('bin/launch.json'), p('bin/capture.json'), p('etc/image.env'), p('verifier/vm-backend.json'), p('etc/capture-installation.json')]
    .map(f => { try { return readFileSync(f, 'utf8'); } catch { return null; } });
  const pinned = () => JSON.parse(readFileSync(p('etc/capture-installation.json'))).producer.version;
  const current = () => { try { return realpathSync(p('base/current')); } catch { return null; } };
  // What the broker, the verifier and the coordinator read: unchanged unless a re-pin completes its swap.
  const live = () => [...pinFiles(), ...['opt/image.qcow2', 'bin/vm-broker.py', 'bin/vm-preflight.py', 'bin/vm-capture.py', 'bin/vm-capture-host.py']
    .map(f => { try { return readFileSync(p(f), 'utf8'); } catch { return null; } }), current()];
  return { p, env, live, release, releases, deploy, run, repin, extract, pinFiles, pinned, current, touch: f => writeFileSync(p(f), ''), rm: f => rmSync(p(f), { force: true }) };
}

test('the documented command re-pins old -> new as one transaction: pin files last, a failed step stays drift and is retried', () => {
  const w = world();
  w.release('1.261216.0', 1); w.release('1.261217.0', 2, { marker: true });
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  w.deploy('1.261216.0');
  const first = w.extract('1.261216.0');
  { const r = w.run(first, '--check'); assert.equal(r.status, 1, r.stderr); }
  { const r = w.run(first); assert.equal(r.status, 0, r.stderr); }
  assert.equal(w.current(), w.p('base/releases/v1.261216.0'));
  // (c) install.sh installs and enables the re-pin timer; the documented command now resolves to a release with repin.sh.
  const log = () => readFileSync(w.p('systemctl.log'), 'utf8');
  assert.match(log(), /^enable --now fleet-design-repin\.timer /m);
  assert.ok(existsSync(w.p('units/fleet-design-repin.timer')) && existsSync(w.p('units/fleet-design-repin.service')));
  assert.match(readFileSync(w.p('units/fleet-design-repin.service'), 'utf8'), /^ExecStart=\/opt\/fleet-design-verifier\/current\/deploy\/design-verifier\/repin\.sh$/m);
  assert.match(readFileSync(w.p('units/fleet-design-repin.timer'), 'utf8'), /^OnUnitActiveSec=/m);
  assert.ok(existsSync(w.p('base/current/deploy/design-verifier/repin.sh')));
  { const r = w.repin('--check'); assert.equal(r.status, 0, r.stderr); }
  // (f) the golden was built into a directory that did not exist, from the previous golden.
  assert.ok(existsSync(w.p('golden/cache/1.261216.0.qcow2')));
  assert.match(readFileSync(w.p('nbd.log'), 'utf8'), /--connect=\/dev\/nbd\d+ /);

  // The next release: the old pin is drift until re-pinned; the old release's command hands off to the new scripts.
  w.deploy('1.261217.0');
  assert.equal(w.repin('--check').status, 1);
  const handoff = readFileSync(w.p('handoff.log'), 'utf8').trim().split('\n');
  assert.ok(handoff.every(d => d.startsWith(w.p('tmp'))), `the new release's own extracted scripts ran: ${handoff}`);
  const before = w.pinFiles();
  // A failed install.sh: nothing is pinned, `current` stays, --check reports drift.
  w.touch('fail-install');
  assert.notEqual(w.repin().status, 0);
  assert.deepEqual(w.pinFiles(), before, 'no pin file is written before install.sh completes');
  assert.equal(w.current(), w.p('base/releases/v1.261216.0'));
  assert.equal(w.repin('--check').status, 1);
  w.rm('fail-install');
  // A failed golden build: everything is staged first, so the old broker files, launch.json, golden and `current` stay.
  rmSync(w.p('golden/cache/1.261217.0.qcow2'), { force: true });
  const old = w.live();
  w.touch('fail-nbd');
  assert.notEqual(w.repin().status, 0);
  assert.deepEqual(w.live(), old, 'a failed build changes nothing the broker, verifier or coordinator reads');
  assert.equal(w.current(), w.p('base/releases/v1.261216.0'));
  assert.equal(existsSync(w.p('render-state/repin-drain')), false, 'the broker was never drained for a failed build');
  assert.equal(w.repin('--check').status, 1);
  w.rm('fail-nbd');
  // A failing verifier restart after the pin is written is drift too.
  w.touch('fail-restart');
  assert.notEqual(w.repin().status, 0);
  assert.equal(w.repin('--check').status, 1);
  w.rm('fail-restart');
  // The timer's next run completes the whole sequence.
  { const r = w.repin(); assert.equal(r.status, 0, r.stderr); }
  { const r = w.repin('--check'); assert.equal(r.status, 0, r.stderr); }
  assert.equal(w.pinned(), '1.261217.0');
  assert.equal(readFileSync(w.p('bin/vm-broker.py'), 'utf8'), 'vm-broker.py 1.261217.0');
  assert.equal(existsSync(w.p('render-state/repin-drain')), false, 'the broker is admitting jobs again');
  assert.equal(w.current(), w.p('base/releases/v1.261217.0'));
  // (a) order: install.sh switched `current` while the old pin was still installed; the pin was in place at restart.
  const lines = log().trim().split('\n');
  const at = (prefix, release) => lines.findIndex(l => l.startsWith(prefix) && l.endsWith(`/v${release}`));
  assert.match(lines[at('enable fleet-design-verifier.service', '1.261216.0')], /\| pin= \|/, 'first run: switched before any pin');
  assert.match(lines[at('restart ', '1.261216.0')], /pin=1\.261216\.0/);
  assert.match(lines[at('enable fleet-design-verifier.service', '1.261217.0')], /pin=1\.261216\.0/, 'next release: switched under the old pin');
  assert.match(lines.at(-1), /^restart .*pin=1\.261217\.0/);
  // (e) --check hashes the golden the broker opens: a damaged active golden is drift and the next run repairs it.
  writeFileSync(w.p('opt/image.qcow2'), 'corrupt');
  assert.equal(w.repin('--check').status, 1);
  assert.equal(w.repin().status, 0);
  assert.equal(w.repin('--check').status, 0);
});

test('a cold --check keeps the installed cache untouched and removes scratch', () => {
  const w = world();
  w.release('1.261216.0', 1); w.deploy('1.261216.0');
  assert.equal(w.run(w.extract('1.261216.0')).status, 0);
  const warm = readFileSync(w.p('cache/hashes.json'), 'utf8');
  const nbdBefore = readFileSync(w.p('nbd.log'), 'utf8');
  assert.equal(w.repin('--check').status, 0);
  assert.equal(readFileSync(w.p('nbd.log'), 'utf8'), nbdBefore, 'warm check must reuse the runtime without mounting');
  assert.equal(readFileSync(w.p('cache/hashes.json'), 'utf8'), warm, 'checking must not update an existing cache');
  rmSync(w.p('cache'), { recursive: true, force: true });
  const before = w.pinFiles();
  const r = w.repin('--check');
  assert.equal(r.status, 0, r.stderr);
  assert.equal(existsSync(w.p('cache')), false, 'checking must not populate the installed cache');
  assert.deepEqual(w.pinFiles(), before);
  assert.deepEqual(readdirSync(w.p('tmp')).filter(name => name.startsWith('repin-check.')), [], 'checking must remove its scratch');
});

test('two consecutive releases re-pin with no repin.env change: the base comes from each signed release', () => {
  const w = world();
  w.release('1.261216.0', 1); w.release('1.261217.0', 2); w.release('1.261218.0', 3);
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  const settings = readFileSync(w.p('etc/repin.env'));
  w.deploy('1.261216.0');
  assert.equal(w.run(w.extract('1.261216.0')).status, 0);
  for (const version of ['1.261217.0', '1.261218.0']) {
    w.deploy(version);
    const r = w.repin();
    assert.equal(r.status, 0, r.stderr);
    assert.equal(w.repin('--check').status, 0);
    const installation = JSON.parse(readFileSync(w.p('etc/capture-installation.json')));
    const bundle = w.p('base/releases', 'v' + version, 'deploy/design-verifier/base.bundle');
    assert.deepEqual(installation.producer.commit, w.releases[version].commit);
    assert.deepEqual(installation.baseBundle, { path: bundle, sha256: sha(readFileSync(bundle)) });
    assert.equal(git(w.p('tmp'), 'bundle', 'list-heads', bundle), `${w.releases[version].commit} refs/heads/release`);
  }
  assert.deepEqual(readFileSync(w.p('etc/repin.env')), settings, 'nobody edited repin.env');
});

test('one re-pin at a time: a second run waits for the lock holder and changes nothing', async () => {
  const w = world();
  w.release('1.261216.0', 1);
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  w.deploy('1.261216.0');
  const first = w.extract('1.261216.0');
  const before = w.live();
  // Another re-pin (a manual run beside the timer) holds the lock.
  const holder = spawn('flock', [w.p('repin.lock'), 'sh', '-c', `touch "${w.p('held')}"; sleep 30`], { stdio: 'ignore', detached: true });
  try {
    for (let i = 0; i < 100 && !existsSync(w.p('held')); i++) await new Promise(r => setTimeout(r, 50));
    assert.ok(existsSync(w.p('held')));
    const r = w.run(first);
    assert.equal(r.status, 75, r.stderr);
    assert.match(r.stderr, /another re-pin is running/);
    assert.deepEqual(w.live(), before);
    assert.equal(existsSync(w.p('golden/cache/1.261216.0.qcow2')), false, 'the second run did not even build');
  } finally { process.kill(-holder.pid, 'SIGKILL'); } // the holder and its child, which shares the lock
  await new Promise(r => holder.exitCode !== null || holder.signalCode ? r() : holder.once('exit', r));
  // The lock goes with its holder: the next run proceeds.
  { const r = w.run(first); assert.equal(r.status, 0, r.stderr); }
});

test('the broker is drained before the swap: a running job finishes first, a job that outlives the wait is retried', () => {
  const w = world();
  w.release('1.261216.0', 1);
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  w.deploy('1.261216.0');
  const first = w.extract('1.261216.0');
  // A job the broker admitted keeps running beyond the wait: nothing is swapped, the drain is lifted, exit 75.
  w.touch('render-state/work/job-active');
  const before = w.live();
  { const r = spawnSync('sh', [first], { encoding: 'utf8', env: { ...w.env, DRAIN_WAIT: '0' } });
    assert.equal(r.status, 75, r.stderr); }
  assert.deepEqual(w.live(), before, 'nothing swapped under a running job');
  assert.equal(existsSync(w.p('render-state/repin-drain')), false, 'the broker admits jobs again');
  assert.ok(existsSync(w.p('golden/cache/1.261216.0.qcow2')), 'the golden was staged before the drain');
  // The job ends after two status checks: the re-pin waited for it, under the drain, and swapped only then.
  writeFileSync(w.p('job-ends-after'), '2');
  { const r = w.run(first); assert.equal(r.status, 0, r.stderr); }
  const lines = readFileSync(w.p('systemctl.log'), 'utf8').trim().split('\n');
  const waits = lines.filter(l => l.startsWith('is-active --quiet fleet-design-vm.service'));
  assert.ok(waits.length >= 2 && waits.every(l => l.includes('drain=1')), lines.join('\n'));
  assert.match(waits[0], /job=1/);
  const switched = lines.findIndex(l => l.startsWith('enable fleet-design-verifier.service') && l.includes('v1.261216.0') && l.includes('drain=1 job=0'));
  const restarted = lines.findIndex(l => l.startsWith('restart fleet-design-vm.service') && l.includes('drain=1 job=0') && l.includes('pin=1.261216.0'));
  assert.ok(switched > lines.indexOf(waits.at(-1)) && restarted > switched, lines.join('\n'));
  assert.equal(existsSync(w.p('render-state/repin-drain')), false);
  // A stale job marker of a stopped broker does not hold the re-pin.
  w.touch('render-state/work/job-active'); w.touch('broker-down');
  writeFileSync(w.p('opt/image.qcow2'), 'damaged'); // drift, so the next run swaps again
  { const r = spawnSync('sh', [w.p('base/current/deploy/design-verifier/repin.sh')], { encoding: 'utf8', env: { ...w.env, DRAIN_WAIT: '0' } });
    assert.equal(r.status, 0, r.stderr); }
});

test('a successful swap prunes to the current and previous release: three releases leave two goldens', () => {
  const w = world();
  w.release('1.261216.0', 1); w.release('1.261217.0', 2); w.release('1.261218.0', 3);
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  w.deploy('1.261216.0');
  assert.equal(w.run(w.extract('1.261216.0')).status, 0);
  w.deploy('1.261217.0');
  assert.equal(w.repin().status, 0);
  // A golden under another name with the bytes launch.json will pin (and the broker will open) is in use: never pruned.
  writeFileSync(w.p('golden/cache/1.261218.0.qcow2'), 'golden of 1.261218.0');
  writeFileSync(w.p('golden/cache/1.261200.0.qcow2'), 'golden of 1.261218.0');
  w.deploy('1.261218.0');
  { const r = w.repin(); assert.equal(r.status, 0, r.stderr); }
  const listing = d => readdirSync(w.p(d)).sort();
  assert.deepEqual(listing('golden/cache').filter(f => f.endsWith('.qcow2')), ['1.261200.0.qcow2', '1.261217.0.qcow2', '1.261218.0.qcow2']);
  assert.deepEqual(listing('base/releases'), ['v1.261217.0', 'v1.261218.0']);
  // Only the in-use copy is extra: without it, exactly two goldens remain.
  assert.equal(listing('golden/cache').filter(f => f.endsWith('.qcow2') && f !== '1.261200.0.qcow2').length, 2);
  // What `current` and launch.json point to is intact.
  assert.equal(w.current(), w.p('base/releases/v1.261218.0'));
  const launch = JSON.parse(readFileSync(w.p('bin/launch.json')));
  assert.equal(sha(readFileSync(w.p('opt/image.qcow2'))), launch.goldenSha256);
  assert.equal(sha(readFileSync(w.p('golden/cache/1.261218.0.qcow2'))), launch.goldenSha256);
  assert.equal(w.repin('--check').status, 0);
  // A re-pin of the same release (drift repair) keeps the previous release for rollback.
  rmSync(w.p('etc/repinned'));
  assert.equal(w.repin().status, 0);
  assert.deepEqual(listing('base/releases'), ['v1.261217.0', 'v1.261218.0']);
  assert.ok(existsSync(w.p('golden/cache/1.261217.0.qcow2')));
});

test('a killed re-pin never leaves the broker drained: signals lift the drain, a stale marker is cleared', async () => {
  const w = world();
  w.release('1.261216.0', 1);
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  w.deploy('1.261216.0');
  const first = w.extract('1.261216.0');
  // SIGTERM (systemctl stop, the unit's timeout) during the drain wait lifts the drain.
  w.touch('render-state/work/job-active');
  const run = spawn('sh', [first], { env: w.env, stdio: 'ignore', detached: true });
  for (let i = 0; i < 400 && !existsSync(w.p('render-state/repin-drain')); i++) await new Promise(r => setTimeout(r, 50));
  assert.ok(existsSync(w.p('render-state/repin-drain')), 'the run drained the broker');
  process.kill(-run.pid, 'SIGTERM');
  await new Promise(r => run.exitCode !== null || run.signalCode ? r() : run.once('exit', r));
  for (let i = 0; i < 100 && existsSync(w.p('render-state/repin-drain')); i++) await new Promise(r => setTimeout(r, 50));
  assert.equal(existsSync(w.p('render-state/repin-drain')), false, 'SIGTERM lifted the drain');
  w.rm('render-state/work/job-active');
  assert.equal(w.run(first).status, 0);
  // SIGKILL between the swap and lifting the drain: the pin is current, but the marker's re-pin is gone. The next
  // run clears it instead of stopping at "pin is current".
  writeFileSync(w.p('render-state/repin-drain'), '999999\n');
  { const r = w.repin(); assert.equal(r.status, 0, r.stderr); assert.match(r.stderr, /stale broker drain/); }
  assert.equal(existsSync(w.p('render-state/repin-drain')), false);
  // A drain held by a live re-pin (the lock holder) is left alone.
  writeFileSync(w.p('render-state/repin-drain'), '1\n');
  const holder = spawn('flock', [w.p('repin.lock'), 'sh', '-c', `touch "${w.p('held')}"; sleep 30`], { stdio: 'ignore', detached: true });
  try {
    for (let i = 0; i < 100 && !existsSync(w.p('held')); i++) await new Promise(r => setTimeout(r, 50));
    w.repin();
    assert.ok(existsSync(w.p('render-state/repin-drain')), 'a running re-pin keeps its drain');
  } finally { process.kill(-holder.pid, 'SIGKILL'); }
});

test('drain timeouts are counted for the coordinator Problem and cleared by a completed re-pin', () => {
  const w = world();
  w.release('1.261216.0', 1);
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  w.deploy('1.261216.0');
  const first = w.extract('1.261216.0');
  w.touch('render-state/work/job-active');
  const record = () => JSON.parse(readFileSync(w.p('etc/repin-blocked.json')));
  let since;
  for (const runs of [1, 2, 3]) {
    const r = spawnSync('sh', [first], { encoding: 'utf8', env: { ...w.env, DRAIN_WAIT: '0' } });
    assert.equal(r.status, 75, r.stderr);
    assert.equal(existsSync(w.p('render-state/repin-drain')), false, 'one bounded wait per run');
    assert.equal(record().runs, runs);
    assert.equal(record().version, '1.261216.0');
    since ??= record().since;
    assert.equal(record().since, since, 'the first blocked run is kept');
  }
  // The coordinator reads exactly this shape (go/coordinator/design_pin_drift.go, designRepinBlocked).
  assert.deepEqual(Object.keys(record()).sort(), ['runs', 'since', 'version']);
  w.rm('render-state/work/job-active');
  assert.equal(w.run(first).status, 0);
  assert.equal(existsSync(w.p('etc/repin-blocked.json')), false);
});

// PDS18 has no jq: a PATH holding every tool of this one except jq (stubs first, as in the world).
function pathWithout(env, ...missing) {
  const dir = mkdtempSync(join(tmpdir(), 'repin-path-'));
  for (const from of env.PATH.split(':')) {
    let names = [];
    try { names = readdirSync(from); } catch { continue; }
    for (const name of names) {
      if (missing.includes(name) || existsSync(join(dir, name))) continue;
      try { symlinkSync(join(from, name), join(dir, name)); } catch {}
    }
  }
  return { ...env, PATH: dir };
}

test('the re-pin and golden build run without jq, and a missing tool is named', () => {
  const w = world();
  w.release('1.261216.0', 1); w.release('1.261217.0', 2);
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  const env = pathWithout(w.env, 'jq');
  assert.notEqual(spawnSync('sh', ['-c', 'command -v jq'], { env }).status, 0, 'jq is absent');
  const run = (script, ...args) => spawnSync('sh', [script, ...args], { encoding: 'utf8', env });
  w.deploy('1.261216.0');
  { const r = run(w.extract('1.261216.0')); assert.equal(r.status, 0, r.stderr); }
  // pds18-state.json is read without jq too, and so is the stage's release.json and the golden build's.
  w.deploy('1.261217.0');
  { const r = run(w.p('base/current/deploy/design-verifier/repin.sh')); assert.equal(r.status, 0, r.stderr); }
  assert.equal(run(w.p('base/current/deploy/design-verifier/repin.sh'), '--check').status, 0);
  assert.equal(w.pinned(), '1.261217.0');
  assert.ok(existsSync(w.p('golden/cache/1.261217.0.qcow2')));
  // A missing tool is named, not reported as a missing stage.
  for (const tool of ['flock', 'node']) {
    const r = spawnSync('sh', [w.p('base/current/deploy/design-verifier/repin.sh')], { encoding: 'utf8', env: pathWithout(w.env, tool) });
    assert.equal(r.status, 1);
    assert.match(r.stderr, new RegExp(`needs ${tool}, which is not on PATH`));
    assert.doesNotMatch(r.stderr, /no signed stage/);
  }
  const r = spawnSync('sh', [new URL('../../deploy/design-verifier/build-golden.sh', import.meta.url).pathname, w.releases['1.261217.0'].stage,
    w.p('base.qcow2'), w.p('golden/x.qcow2')], { encoding: 'utf8', env: pathWithout(w.env, 'qemu-img') });
  assert.equal(r.status, 1);
  assert.match(r.stderr, /needs qemu-img, which is not on PATH/);
});

test('the first re-pin over a hand pin keeps the hand-pinned release as the previous one', () => {
  const w = world();
  w.release('1.261216.4', 4); w.release('1.261217.0', 5); w.release('1.261218.0', 6);
  writeFileSync(w.p('opt/image.qcow2'), 'hand-made golden');
  // Today's hand pin: the release is extracted and `current`, with no repinned or repin-previous record.
  w.extract('1.261216.4');
  symlinkSync(w.p('base/releases/v1.261216.4'), w.p('base/current'));
  mkdirSync(w.p('golden/cache'), { recursive: true });
  writeFileSync(w.p('golden/cache/1.261216.4.qcow2'), 'hand-made golden');
  w.deploy('1.261217.0');
  { const r = w.run(w.extract('1.261217.0')); assert.equal(r.status, 0, r.stderr); }
  assert.equal(readFileSync(w.p('etc/repin-previous'), 'utf8'), '1.261216.4');
  assert.ok(existsSync(w.p('base/releases/v1.261216.4')), 'the hand-pinned release is kept for rollback');
  assert.ok(existsSync(w.p('golden/cache/1.261216.4.qcow2')), 'and its golden');
  // The next release makes 1.261217.0 the previous one; only then is the hand pin pruned.
  w.deploy('1.261218.0');
  assert.equal(w.repin().status, 0);
  assert.deepEqual(readdirSync(w.p('base/releases')).sort(), ['v1.261217.0', 'v1.261218.0']);
});

test('the timer reuses the golden digest while its inode, size and mtime are unchanged', () => {
  const dir = mkdtempSync(join(tmpdir(), 'repin-hash-'));
  const file = join(dir, 'image.qcow2'), cache = join(dir, 'cache/hashes.json');
  writeFileSync(file, 'golden one');
  utimesSync(file, 1_700_000_000, 1_700_000_000); // whole seconds, so the test can restore the mtime exactly
  useHashCache(cache);
  assert.equal(fileSha(file), sha('golden one'));
  saveHashCache();
  // Same inode, size and mtime: the cached digest stands, the file is not read.
  writeFileSync(file, 'golden two');
  utimesSync(file, 1_700_000_000, 1_700_000_000);
  useHashCache(cache);
  assert.equal(fileSha(file), sha('golden one'));
  // A changed mtime (any rewrite) is hashed again.
  utimesSync(file, 1_700_000_000, 1_700_000_005);
  assert.equal(fileSha(file), sha('golden two'));
  // A rename keeps the inode: the staged golden swapped in is not hashed again.
  const moved = join(dir, 'moved.qcow2');
  spawnSync('mv', [file, moved]);
  assert.equal(fileSha(moved), sha('golden two'));
  useHashCache(null);
});

test('the signed-script handoff fails loudly and never falls back to the installed scripts', () => {
  for (const bad of ['missing', 'tampered', 'environment']) {
    const w = world();
    w.release('1.261216.0', 1);
    w.release('1.261217.0', 2, bad === 'missing' ? { drop: 'repin.mjs' } : {});
    writeFileSync(w.p('opt/image.qcow2'), 'older golden');
    w.deploy('1.261216.0');
    assert.equal(w.run(w.extract('1.261216.0')).status, 0);
    const before = w.pinFiles();
    w.deploy('1.261217.0');
    if (bad === 'tampered') appendFileSync(w.releases['1.261217.0'].archive, 'x');
    // Claiming to be the handed-off copy does not let an installed copy skip the signature check.
    const env = bad === 'environment' ? { REPIN_HANDOFF: w.p('base/releases/v1.261216.0/deploy/design-verifier') } : {};
    if (bad === 'environment') appendFileSync(w.releases['1.261217.0'].archive, 'x');
    const r = spawnSync('sh', [w.p('base/current/deploy/design-verifier/repin.sh')], { encoding: 'utf8', env: { ...w.env, ...env } });
    assert.notEqual(r.status, 0, `${bad}: ${r.stdout}`);
    assert.notEqual(r.stderr.trim(), '', `${bad}: the failure is reported`);
    if (bad === 'missing') assert.match(r.stderr, /repin\.mjs/);
    assert.deepEqual(w.pinFiles(), before, `${bad}: nothing was pinned`);
    assert.equal(w.current(), w.p('base/releases/v1.261216.0'), `${bad}: the release was not switched`);
    assert.equal(w.repin('--check').status === 0, false, `${bad}: --check reports drift`);
  }
});

test('repin.sh boots the broker firmware by default; build-golden.sh boots nothing and creates its output directory', () => {
  const broker = readFileSync(new URL('../../deploy/design-verifier/vm-broker.py', import.meta.url), 'utf8');
  const firmware = broker.match(/^BIOS = '([^']+)'$/m)[1];
  const source = readFileSync(new URL('../../deploy/design-verifier/repin.sh', import.meta.url), 'utf8');
  assert.ok(source.includes(`bios=\${BIOS:-${firmware}}`), `repin.sh defaults to the broker's firmware ${firmware}`);
  const builder = readFileSync(new URL('../../deploy/design-verifier/build-golden.sh', import.meta.url), 'utf8');
  assert.doesNotMatch(builder.replace(/^#.*$/gm, ''), /qemu-system|cloud-init|genisoimage|curl|wget/);
  const w = world();
  w.release('1.261216.0', 1);
  const out = w.p('golden/new/dir/1.261216.0.qcow2');
  const r = spawnSync('sh', [build, w.releases['1.261216.0'].stage, w.p('base.qcow2'), out], { encoding: 'utf8', env: w.env });
  assert.equal(r.status, 0, r.stderr);
  assert.ok(existsSync(out));
  // A build that cannot attach the image publishes nothing.
  w.touch('fail-nbd');
  const failed = w.p('golden/other/1.261216.0.qcow2');
  assert.notEqual(spawnSync('sh', [build, w.releases['1.261216.0'].stage, w.p('base.qcow2'), failed], { env: w.env }).status, 0);
  assert.equal(existsSync(failed), false);
});

const build = new URL('../../deploy/design-verifier/build-golden.sh', import.meta.url).pathname;

test('the golden is built from a previous golden with cloud-init disabled and the worker group already there; the build is repeatable', () => {
  const w = world();
  w.release('1.261216.0', 1);
  const prev = seed0(w);
  const run = out => spawnSync('sh', [build, w.releases['1.261216.0'].stage, prev.image, out], { encoding: 'utf8', env: w.env });
  const tree = file => readFileSync(file, 'utf8');
  let r = run(w.p('golden/a.qcow2'));
  assert.equal(r.status, 0, r.stderr);
  const t = tree(w.p('golden/a.qcow2'));
  assert.ok(existsSync(join(t, 'etc/cloud/cloud-init.disabled')), 'cloud-init stays disabled: it is never needed');
  assert.equal(readlinkSync(join(t, 'opt/fleet-design-verifier/current')), '/opt/fleet-design-verifier/releases/v1.261216.0');
  assert.ok(lstatSync(join(t, 'etc/systemd/system/multi-user.target.wants/fleet-design-vm-guest.service')).isSymbolicLink());
  assert.ok(existsSync(join(t, 'etc/systemd/system/fleet-design-vm-worker.socket')));
  assert.equal(existsSync(w.p('accounts.log')), false, 'the existing gid 990 user is left alone: no groupadd, no useradd');
  assert.equal(readFileSync(join(t, 'etc/group'), 'utf8').match(/fleet-render-worker/g).length, 1);
  // The previous golden is untouched, and building again over the result (an older release inside) works.
  assert.equal(existsSync(join(tree(prev.image), 'opt/fleet-design-verifier')), false);
  w.release('1.261217.0', 2);
  r = spawnSync('sh', [build, w.releases['1.261217.0'].stage, w.p('golden/a.qcow2'), w.p('golden/b.qcow2')], { encoding: 'utf8', env: w.env });
  assert.equal(r.status, 0, r.stderr);
  const u = tree(w.p('golden/b.qcow2'));
  assert.deepEqual(readdirSync(join(u, 'opt/fleet-design-verifier/releases')), ['v1.261217.0'], 'the older release is replaced');
  // A guest without the worker user gets it created once.
  const bare = seed0(w, { account: false });
  r = spawnSync('sh', [build, w.releases['1.261216.0'].stage, bare.image, w.p('golden/c.qcow2')], { encoding: 'utf8', env: w.env });
  assert.equal(r.status, 0, r.stderr);
  assert.match(readFileSync(w.p('accounts.log'), 'utf8'), /groupadd .*-g 990 fleet-render-worker\nuseradd .*-u 990/);
});

// A previous golden: cloud-init disabled, and (by default) the worker group and user already present at gid 990.
function seed0(w, { account = true } = {}) {
  const t = mkdtempSync(w.p('trees', 'p'));
  mkdirSync(join(t, 'etc/cloud'), { recursive: true }); mkdirSync(join(t, 'usr')); mkdirSync(join(t, 'opt/fleet-design-runtime'), { recursive: true });
  writeFileSync(join(t, 'etc/cloud/cloud-init.disabled'), ''); writeFileSync(join(t, 'opt/fleet-design-runtime/runtime.json'), JSON.stringify(runtime));
  writeFileSync(join(t, 'etc/passwd'), 'root:x:0:0::/root:/bin/sh\n' + (account ? 'fleet-render-worker:x:990:990::/:/usr/sbin/nologin\n' : ''));
  writeFileSync(join(t, 'etc/group'), 'root:x:0:\n' + (account ? 'fleet-render-worker:x:990:\n' : ''));
  const image = w.p('prev-' + t.split('/').pop() + '.qcow2'); writeFileSync(image, t);
  return { image, tree: t };
}

test('a golden without a renderer runtime is named with its path, and the runtime of the golden itself is used when no renderer is installed', () => {
  const w = world();
  w.release('1.261216.0', 1);
  const prev = seed0(w);
  rmSync(join(prev.tree, 'opt/fleet-design-runtime/runtime.json'));
  const env0 = { ...w.env }; delete env0.RUNTIME_DIR;
  let r = spawnSync('sh', [build, w.releases['1.261216.0'].stage, prev.image, w.p('golden/a.qcow2')], { encoding: 'utf8', env: env0 });
  assert.equal(r.status, 1);
  assert.match(r.stderr, /missing .*\/opt\/fleet-design-runtime\/runtime\.json in /);
  assert.equal(existsSync(w.p('golden/a.qcow2')), false);
  // repin.sh: no installed renderer and no runtime in the golden names both paths before anything is built.
  // repin.env without BASE_IMAGE: the previous golden, the one the broker opens, is the base.
  writeFileSync(w.p('etc/repin.env'), `CLIENT_UID=1001\nPUBLIC_KEY=${'e'.repeat(64)}\n`);
  const env = { ...w.env, RUNTIME_DIR: w.p('no-renderer') };
  writeFileSync(w.p('opt/image.qcow2'), prev.tree);
  w.deploy('1.261216.0');
  r = spawnSync('sh', [w.extract('1.261216.0')], { encoding: 'utf8', env });
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /no renderer runtime\.json: not at \/opt\/fleet-design-runtime\/runtime\.json inside golden .*and not at .*no-renderer\/runtime\.json/);
  assert.equal(existsSync(w.p('golden/cache/1.261216.0.qcow2')), false, 'nothing was built');
  // An installed renderer supplies the runtime itself: a base without one is not a reason to stop.
  { const r2 = spawnSync('sh', [w.p('base/releases/v1.261216.0/deploy/design-verifier/repin.sh')], { encoding: 'utf8', env: { ...env, RUNTIME_DIR: w.p('runtime') } });
    assert.equal(r2.status, 0, r2.stderr); assert.equal(w.pinned(), '1.261216.0');
    rmSync(w.p('golden/cache/1.261216.0.qcow2')); rmSync(w.p('etc/repinned')); rmSync(w.p('etc/repin-previous'), { force: true }); }
  // With the runtime inside the golden, the whole re-pin runs without any installed renderer, and --check agrees.
  writeFileSync(join(prev.tree, 'opt/fleet-design-runtime/runtime.json'), JSON.stringify(runtime));
  r = spawnSync('sh', [w.p('base/releases/v1.261216.0/deploy/design-verifier/repin.sh')], { encoding: 'utf8', env });
  assert.equal(r.status, 0, r.stderr);
  assert.equal(spawnSync('sh', [w.p('base/current/deploy/design-verifier/repin.sh'), '--check'], { encoding: 'utf8', env }).status, 0);
  assert.equal(w.pinned(), '1.261216.0');
});

test('a cached golden without a runtime names its own path first, whatever renderer is installed', () => {
  const w = world();
  w.release('1.261216.0', 1);
  const prev = seed0(w);
  rmSync(join(prev.tree, 'opt/fleet-design-runtime/runtime.json'));
  mkdirSync(w.p('golden/cache'), { recursive: true });
  writeFileSync(w.p('golden/cache/1.261216.0.qcow2'), prev.tree);
  w.deploy('1.261216.0');
  const r = spawnSync('sh', [w.extract('1.261216.0')], { encoding: 'utf8', env: w.env });
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /not at \/opt\/fleet-design-runtime\/runtime\.json inside golden .*installed renderer at .*only replaces it when a golden is built/);
  assert.doesNotMatch(r.stderr, /and not at/, 'a valid installed renderer is not reported missing');
});

test('guest paths: links resolve as bytes inside the guest, the build checks the runtime the same way, /root is never a link, PIN_PATHS never replaces the measured files', () => {
  const w = world();
  w.release('1.261216.0', 1);
  const stage = w.releases['1.261216.0'].stage;
  const extract = (image, dest) => spawnSync('sh', [build, '--extract', image, '/opt/fleet-design-runtime/runtime.json', dest], { encoding: 'utf8', env: w.env });
  // F4: a link to a name that is not UTF-8 reads that file, not the one with the replacement character.
  const a = seed0(w), d = join(a.tree, 'opt/fleet-design-runtime');
  writeFileSync(Buffer.concat([Buffer.from(d + '/'), Buffer.from([0x72, 0xff])]), 'right'); writeFileSync(join(d, 'r\ufffd'), 'wrong');
  rmSync(join(d, 'runtime.json')); symlinkSync(Buffer.from([0x72, 0xff]), join(d, 'runtime.json'));
  const out = w.p('bytes.json');
  const r = extract(a.image, out);
  assert.equal(r.status, 0, r.stderr); assert.equal(readFileSync(out, 'utf8'), 'right');
  // F2: a build with no installed renderer follows the base's absolute runtime link inside the guest, never on the host.
  const env0 = { ...w.env }; delete env0.RUNTIME_DIR;
  const viaGuest = seed0(w), gd = join(viaGuest.tree, 'opt/fleet-design-runtime');
  writeFileSync(join(gd, 'manifest.json'), JSON.stringify(runtime)); rmSync(join(gd, 'runtime.json')); symlinkSync('/opt/fleet-design-runtime/manifest.json', join(gd, 'runtime.json'));
  assert.equal(spawnSync('sh', [build, stage, viaGuest.image, w.p('golden/guest.qcow2')], { encoding: 'utf8', env: env0 }).status, 0);
  const viaHost = seed0(w), hd = join(viaHost.tree, 'opt/fleet-design-runtime');
  writeFileSync(w.p('host-only.json'), JSON.stringify(runtime)); rmSync(join(hd, 'runtime.json')); symlinkSync(w.p('host-only.json'), join(hd, 'runtime.json'));
  const hostOut = w.p('golden/host.qcow2');
  assert.notEqual(spawnSync('sh', [build, stage, viaHost.image, hostOut], { encoding: 'utf8', env: env0 }).status, 0);
  assert.equal(existsSync(hostOut), false);
  // F3: a /root entry that is a link to a host directory is never the guest root.
  const hostRoot = w.p('host-root'); mkdirSync(join(hostRoot, 'etc'), { recursive: true }); mkdirSync(join(hostRoot, 'usr'), { recursive: true });
  mkdirSync(join(hostRoot, 'opt/fleet-design-runtime'), { recursive: true });
  writeFileSync(join(hostRoot, 'etc/passwd'), ''); writeFileSync(join(hostRoot, 'opt/fleet-design-runtime/runtime.json'), 'host');
  const linked = mkdtempSync(w.p('trees', 'l')); symlinkSync(hostRoot, join(linked, 'root'));
  const li = w.p('linked.qcow2'); writeFileSync(li, linked);
  const x = extract(li, w.p('linked.json'));
  assert.notEqual(x.status, 0); assert.match(x.stderr, /no root filesystem/); assert.equal(existsSync(w.p('linked.json')), false);
  // F1: stale PIN_PATHS naming another runtime or golden cannot replace the measured ones.
  const other = w.p('other-runtime.json'); writeFileSync(other, JSON.stringify({ ...runtime, fontSha256: 'f'.repeat(64) }));
  w.env.PIN_PATHS = `--key ${w.p('key.pem')} --runtime ${other} --golden ${w.p('base.qcow2')}`;
  w.deploy('1.261216.0'); writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  const p = w.run(w.extract('1.261216.0'));
  assert.equal(p.status, 0, p.stderr);
  assert.deepEqual(JSON.parse(readFileSync(w.p('etc/capture-installation.json'))).runtime, runtime);
});

test('inherited CLIENT_UID, PUBLIC_KEY and BASE_IMAGE never stand in for repin.env', () => {
  const w = world();
  w.release('1.261216.0', 1);
  w.deploy('1.261216.0');
  writeFileSync(w.p('etc/repin.env'), '');
  const env = { ...w.env, CLIENT_UID: '1001', PUBLIC_KEY: 'e'.repeat(64), BASE_IMAGE: w.p('base.qcow2') };
  const script = w.extract('1.261216.0');
  let r = spawnSync('sh', [script], { encoding: 'utf8', env });
  assert.notEqual(r.status, 0); assert.match(r.stderr, /CLIENT_UID/);
  rmSync(w.p('etc/repin.env'));
  r = spawnSync('sh', [script, '--check'], { encoding: 'utf8', env });
  assert.notEqual(r.status, 0); assert.match(r.stderr, /CLIENT_UID/);
  // BASE_IMAGE from the environment does not override the default base (the golden the broker opens).
  writeFileSync(w.p('etc/repin.env'), `CLIENT_UID=1001\nPUBLIC_KEY=${'e'.repeat(64)}\n`);
  writeFileSync(w.p('opt/image.qcow2'), seed0(w).tree);
  r = spawnSync('sh', [script], { encoding: 'utf8', env: { ...env, BASE_IMAGE: w.p('gone.qcow2'), RUNTIME_DIR: w.p('no-renderer') } });
  assert.equal(r.status, 0, r.stderr);
});

test('a cached golden needs no base image and no installed renderer', () => {
  const w = world();
  w.release('1.261216.0', 1);
  const prev = seed0(w);
  const cached = w.p('golden/cache/1.261216.0.qcow2');
  mkdirSync(w.p('golden/cache'), { recursive: true });
  assert.equal(spawnSync('sh', [build, w.releases['1.261216.0'].stage, prev.image, cached], { env: w.env }).status, 0);
  writeFileSync(w.p('etc/repin.env'), `CLIENT_UID=1001\nPUBLIC_KEY=${'e'.repeat(64)}\nBASE_IMAGE=${w.p('gone.qcow2')}\n`);
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  w.deploy('1.261216.0');
  const r = spawnSync('sh', [w.extract('1.261216.0')], { encoding: 'utf8', env: { ...w.env, RUNTIME_DIR: w.p('no-renderer') } });
  assert.equal(r.status, 0, r.stderr);
  assert.equal(w.pinned(), '1.261216.0');
});

test('repin.sh --check-env accepts the values of the hand pin and names every wrong one', () => {
  const w = world();
  w.release('1.261216.0', 1);
  const script = new URL('../../deploy/design-verifier/repin.sh', import.meta.url).pathname;
  const check = env => spawnSync('sh', [script, '--check-env'], { encoding: 'utf8', env: { ...w.env, ...env } });
  // No hand pin to compare with: never valid. A missing file is never valid, whatever the environment holds.
  let r = check({}); assert.equal(r.status, 1); assert.match(r.stderr, /capture\.json not found/);
  rmSync(w.p('etc/repin.env'));
  r = check({ CLIENT_UID: '1001', PUBLIC_KEY: 'e'.repeat(64) }); assert.equal(r.status, 1); assert.match(r.stderr, /missing or unreadable/);
  writeFileSync(w.p('etc/repin.env'), `CLIENT_UID=1001\nPUBLIC_KEY=${'e'.repeat(64)}\n`);
  // The hand pin: capture.json carries the CLIENT_UID and PUBLIC_KEY the env must repeat.
  writeFileSync(w.p('bin/capture.json'), JSON.stringify({ clientUid: 1001, publicKey: 'e'.repeat(64) }));
  r = check({}); assert.equal(r.status, 0, r.stderr); assert.match(r.stdout, /repin\.env is valid/);
  // Values inherited from the environment never stand in for the file.
  writeFileSync(w.p('etc/repin.env'), '');
  r = check({ CLIENT_UID: '1001', PUBLIC_KEY: 'e'.repeat(64) }); assert.equal(r.status, 1); assert.match(r.stderr, /CLIENT_UID must be/);
  writeFileSync(w.p('etc/repin.env'), `CLIENT_UID=1002\nPUBLIC_KEY=${'f'.repeat(64)}\nBASE_IMAGE=${w.p('missing.qcow2')}\n`);
  r = check({});
  assert.equal(r.status, 1);
  assert.match(r.stderr, /CLIENT_UID 1002 differs from clientUid 1001/);
  assert.match(r.stderr, /PUBLIC_KEY differs/);
  assert.match(r.stderr, /BASE_IMAGE .*missing\.qcow2 does not exist/);
  writeFileSync(w.p('etc/repin.env'), 'CLIENT_UID=abc\nPUBLIC_KEY=xyz\n');
  r = check({});
  assert.match(r.stderr, /CLIENT_UID must be a positive integer/);
  assert.match(r.stderr, /PUBLIC_KEY must be 64 lowercase hex/);
});

test('gid 990 under another name does not fail the build; a failed provisioning step fails it and publishes nothing', () => {
  const w = world();
  w.release('1.261216.0', 1);
  const stage = w.releases['1.261216.0'].stage;
  const prev = seed0(w, { account: false });
  writeFileSync(join(prev.tree, 'etc/group'), 'root:x:0:\nother:x:990:\n');
  const ok = w.p('golden/other-name.qcow2');
  let r = spawnSync('sh', [build, stage, prev.image, ok], { encoding: 'utf8', env: w.env });
  assert.equal(r.status, 0, r.stderr);
  assert.match(readFileSync(join(readFileSync(ok, 'utf8'), 'etc/group'), 'utf8'), /fleet-render-worker:x:990:/);
  assert.match(readFileSync(join(readFileSync(ok, 'utf8'), 'etc/passwd'), 'utf8'), /^fleet-render-worker:/m);
  // Any other provisioning failure (the user id is taken, so useradd refuses) fails the build.
  writeFileSync(join(prev.tree, 'etc/passwd'), 'root:x:0:0::/root:/bin/sh\nfleet-render-worker2:x:0:0::/:/bin/sh\n');
  writeFileSync(w.p('stubs/useradd'), '#!/bin/sh\nexit 9\n', { mode: 0o755 });
  const out = w.p('golden/failed.qcow2');
  r = spawnSync('sh', [build, stage, prev.image, out], { encoding: 'utf8', env: w.env });
  assert.notEqual(r.status, 0);
  assert.equal(existsSync(out), false);
  assert.equal(existsSync(`${out}.new`), false);
});

test('a runtime copy that fails fails the build', { skip: process.getuid() === 0 }, () => {
  const w = world();
  w.release('1.261216.0', 1);
  const prev = seed0(w);
  chmodSync(w.p('runtime/x'), 0);
  const out = w.p('golden/copy.qcow2');
  const r = spawnSync('sh', [build, w.releases['1.261216.0'].stage, prev.image, out], { encoding: 'utf8', env: w.env });
  chmodSync(w.p('runtime/x'), 0o644);
  assert.notEqual(r.status, 0);
  assert.equal(existsSync(out), false);
});

test('the pin measures the golden, not the renderer changed after the golden was staged; a golden link never reads host bytes', () => {
  const w = world();
  w.release('1.261216.0', 1);
  const cached = w.p('golden/cache/1.261216.0.qcow2');
  mkdirSync(w.p('golden/cache'), { recursive: true });
  assert.equal(spawnSync('sh', [build, w.releases['1.261216.0'].stage, seed0(w).image, cached], { env: w.env }).status, 0);
  // The renderer is reinstalled with other bytes (same build pins) before the first write.
  writeFileSync(w.p('runtime/runtime.json'), JSON.stringify({ ...runtime, fontSha256: 'f'.repeat(64) }));
  w.deploy('1.261216.0');
  writeFileSync(w.p('opt/image.qcow2'), 'older golden');
  const r = w.run(w.extract('1.261216.0'));
  assert.equal(r.status, 0, r.stderr);
  assert.deepEqual(JSON.parse(readFileSync(w.p('etc/capture-installation.json'))).runtime, runtime);
  assert.equal(w.repin('--check').status, 0);
  // A runtime.json that links to an absolute host path is refused, not read from the host.
  const t = seed0(w);
  writeFileSync(w.p('host-runtime.json'), JSON.stringify({ ...runtime, chromium: '9' }));
  rmSync(join(t.tree, 'opt/fleet-design-runtime/runtime.json'));
  symlinkSync(w.p('host-runtime.json'), join(t.tree, 'opt/fleet-design-runtime/runtime.json'));
  const dest = w.p('extracted.json');
  const x = spawnSync('sh', [build, '--extract', t.image, '/opt/fleet-design-runtime/runtime.json', dest], { encoding: 'utf8', env: w.env });
  assert.notEqual(x.status, 0);
  assert.equal(existsSync(dest), false);
  // A link to a name ending in a newline reads that file; a symlinked TMPDIR does not reject a valid runtime.
  const u = seed0(w);
  const rtd = join(u.tree, 'opt/fleet-design-runtime');
  writeFileSync(join(rtd, 'real\n'), 'right'); writeFileSync(join(rtd, 'real'), 'wrong');
  rmSync(join(rtd, 'runtime.json')); symlinkSync('real\n', join(rtd, 'runtime.json'));
  const nl = w.p('nl.json');
  const y = spawnSync('sh', [build, '--extract', u.image, '/opt/fleet-design-runtime/runtime.json', nl], { encoding: 'utf8', env: w.env });
  assert.equal(y.status, 0, y.stderr); assert.equal(readFileSync(nl, 'utf8'), 'right');
  // An absolute link in the guest, also through a linked directory, resolves inside the guest.
  const g = seed0(w);
  writeFileSync(join(g.tree, 'opt/fleet-design-runtime/manifest.json'), 'guest');
  symlinkSync('/opt/fleet-design-runtime', join(g.tree, 'opt/rt'));
  rmSync(join(g.tree, 'opt/fleet-design-runtime/runtime.json')); symlinkSync('/opt/fleet-design-runtime/manifest.json', join(g.tree, 'opt/fleet-design-runtime/runtime.json'));
  const ab = w.p('abs.json');
  const q = spawnSync('sh', [build, '--extract', g.image, '/opt/rt/runtime.json', ab], { encoding: 'utf8', env: w.env });
  assert.equal(q.status, 0, q.stderr); assert.equal(readFileSync(ab, 'utf8'), 'guest');
  // The guest rejects '.', '..' or a trailing slash after a regular file; so does the extractor.
  for (const target of ['marker/../manifest.json', 'marker/./manifest.json', 'manifest.json/', 'manifest.json/.', 'manifest.json/..', 'marker/..']) {
    const h = seed0(w), d = join(h.tree, 'opt/fleet-design-runtime');
    writeFileSync(join(d, 'manifest.json'), 'x'); writeFileSync(join(d, 'marker'), '');
    rmSync(join(d, 'runtime.json')); symlinkSync(target, join(d, 'runtime.json'));
    const out2 = w.p('bad.json');
    assert.notEqual(spawnSync('sh', [build, '--extract', h.image, '/opt/fleet-design-runtime/runtime.json', out2], { env: w.env }).status, 0, target);
    assert.equal(existsSync(out2), false);
  }
  symlinkSync(w.p('tmp'), w.p('tmp-link'));
  const z = spawnSync('sh', [build, '--extract', seed0(w).image, '/opt/fleet-design-runtime/runtime.json', w.p('ok.json')], { encoding: 'utf8', env: { ...w.env, TMPDIR: w.p('tmp-link') } });
  assert.equal(z.status, 0, z.stderr);
});

test('a release.json without a valid 40-hex commit is never pinned', () => {
  for (const bad of ['', 'not-a-commit', 'C'.repeat(40), 'c'.repeat(39)]) {
    const f = fixture();
    writeFileSync(join(f.args.stage, 'release.json'), JSON.stringify({ version: '1.261216.0', commit: bad, target: 'linux-amd64' }));
    assert.throws(() => verifyStage(f.args.stage, f.key), /not a linux-amd64 release/);
  }
});

test('a runtime that does not match the release build pins is never pinned', () => {
  const f = fixture();
  const m = measure(f.args);
  const build = { files: { 'pnpm-lock.yaml': '100644:' + runtime.lockSha256 }, node: '22', chromium: '1', playwright: '2' };
  assert.ok(computePin({ ...m, build }));
  assert.throws(() => computePin({ ...m, build: { ...build, chromium: '9' } }), /build pins/);
  assert.throws(() => computePin({ ...m, build: { ...build, files: { 'pnpm-lock.yaml': '100644:' + 'f'.repeat(64) } } }), /build pins/);
});

test('golden provisioning refuses guest write paths that link outside the guest', () => {
  for (const target of ['opt', 'etc/systemd/system', 'etc/passwd', 'opt/fleet-design-runtime']) {
    const w = world();
    w.release('1.261216.0', 1);
    const prev = seed0(w);
    const host = w.p('outside');
    mkdirSync(host, { recursive: true });
    const link = join(prev.tree, target);
    rmSync(link, { recursive: true, force: true });
    mkdirSync(join(link, '..'), { recursive: true });
    symlinkSync(host, link);
    const out = w.p('golden/link.qcow2');
    const r = spawnSync('sh', [build, w.releases['1.261216.0'].stage, prev.image, out], { encoding: 'utf8', env: w.env });
    assert.notEqual(r.status, 0, target);
    assert.match(r.stderr, /guest write path is a symlink|no root filesystem found/, target);
    assert.equal(existsSync(out), false, target);
    assert.deepEqual(readdirSync(host), [], target);
  }
});

test('golden refuses an existing worker with the wrong uid or gid', () => {
  for (const [file, row] of [['group', 'fleet-render-worker:x:991:'], ['passwd', 'fleet-render-worker:x:991:990::/:/bin/sh']]) {
    const w = world(); w.release('1.261216.0', 1); const prev = seed0(w);
    const f = join(prev.tree, 'etc', file);
    writeFileSync(f, readFileSync(f, 'utf8').split('\n').filter(line => !line.startsWith('fleet-render-worker:')).join('\n') + row + '\n');
    const out = w.p('golden/bad-id.qcow2');
    const r = spawnSync('sh', [build, w.releases['1.261216.0'].stage, prev.image, out], {encoding:'utf8', env:w.env});
    assert.notEqual(r.status, 0); assert.match(r.stderr, /must have/); assert.equal(existsSync(out), false);
  }
});
