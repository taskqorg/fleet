import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, readFileSync, statSync, symlinkSync, utimesSync, writeFileSync } from 'node:fs';
import { spawnSync } from 'node:child_process';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { hashTree, hostBwrapArgs, hostSourceArgs, hostPaths, HostPinMismatch, trustedBwrap, verifyHost, verifyPayload, PayloadCache } from '../../deploy/design-verifier/host-backend.mjs';
import { validateScratch } from '../../deploy/design-verifier/designer-allocation.mjs';

// A real tool store in a temp dir: the host check reads and hashes every payload byte (T-FLT-1217).
hostPaths.tools = mkdtempSync(join(tmpdir(), 'tools-'));
const scriptsDir = mkdtempSync(join(tmpdir(), 'scripts-'));
const chromiumSha = 'a'.repeat(64), playwrightSha = 'b'.repeat(128), lock = 'c'.repeat(64), nodeSha = '9'.repeat(64);
const build = { node: '26.13.1', chromium: '158.0.8127.88', playwright: '1.65.1', files: { 'pnpm-lock.yaml': '100644:' + lock } };
const toolPins = { targets: { 'linux-amd64': { node: { version: build.node, sha256: nodeSha, entry: 'node-v26.13.1-linux-x64/bin/node' }, chromium: { version: build.chromium, sha256: chromiumSha },
  playwright: { version: build.playwright, sha512: playwrightSha } } } };
const fontPins = { version: 1, packages: { 'fonts-ubuntu': '0.869', 'fonts-liberation': '1:2.1.5-3' }, inventorySha256: 'd'.repeat(64) };
const nodeDir = `${hostPaths.tools}/node/${nodeSha}/node-v26.13.1-linux-x64`;
const present = new Set([`${nodeDir}/bin/node`, `${hostPaths.tools}/chromium/${chromiumSha}/chrome-headless-shell-linux64/chrome-headless-shell`,
  `${hostPaths.tools}/playwright/${playwrightSha}/package/index.mjs`, `${hostPaths.tools}/playwright/${playwrightSha}/package/package.json`]);
const put = (path, text) => { mkdirSync(dirname(path), { recursive: true }); writeFileSync(path, text); };
for (const path of present) put(path, 'payload ' + path);
put(scriptsDir + '/render.mjs', 'render script');
const payload = { version: 1, pins: { node: nodeSha, chromium: chromiumSha, playwright: playwrightSha }, trees: {
  node: hashTree(nodeDir), chromium: hashTree(`${hostPaths.tools}/chromium/${chromiumSha}`),
  playwright: hashTree(`${hostPaths.tools}/playwright/${playwrightSha}`), scripts: hashTree(scriptsDir) } };
const good = {
  real: path => path,
  exists: path => present.has(path), nodeVersion: async () => build.node,
  chromiumVersion: async () => 'Google Chrome for Testing ' + build.chromium, playwrightVersion: () => build.playwright,
  fontVersion: name => fontPins.packages[name], fontInventory: () => fontPins.inventorySha256,
};
const verify = (over = {}, extra = {}) => verifyHost({ build, toolPins, fontPins, runtime: { lockSha256: lock }, scripts: scriptsDir, payload, observe: { ...good, ...over }, ...extra });

const paths = { nodeDir: '/t/node/z', scripts: '/rel/worker', compareFile: '/rel/compare-png', chromiumDir: '/t/chromium/x', playwrightDir: '/t/playwright/y/package', toolchainDir: '/opt/fleet-design-host' };
const pairs = (args, flag) => args.flatMap((a, i) => a === flag ? [args.slice(i + 1, i + 3)] : []);

const fakeStat = (over = {}) => path => {
  const entry = { uid: 0, mode: path === hostPaths.bwrap ? 0o100750 : 0o40755, file: path === hostPaths.bwrap, ...over[path] };
  if (entry.absent) throw Object.assign(new Error('ENOENT'), { code: 'ENOENT' });
  return { uid: entry.uid, mode: entry.mode, isFile: () => entry.file };
};
test('bwrap arguments: read-only host binds, no network, own pid namespace, scratch only', () => {
  for (const job of ['build', 'render', 'compare']) {
    const args = hostBwrapArgs(job, { ...paths, args: ['--probe'] });
    const last = args.indexOf('--');
    assert.deepEqual(args.slice(last - 2, last), ['--remount-ro', '/'], 'the sandbox root is sealed after every mount');
    for (const flag of ['--unshare-all', '--new-session', '--die-with-parent', '--clearenv']) assert.ok(args.includes(flag), flag);
    assert.ok(!args.includes('--share-net') && !args.includes('--bind') && !args.includes('--dev-bind'), 'no writable or shared host bind');
    assert.deepEqual(args.slice(args.indexOf('--cap-drop'), args.indexOf('--cap-drop') + 2), ['--cap-drop', 'ALL']);
    assert.deepEqual(pairs(args, '--ro-bind')[0], ['/usr', '/usr']);
    assert.deepEqual(pairs(args, '--tmpfs').map(p => p[0]), ['/work', '/tmp', '/run']);
    assert.ok(!args.some(a => ['/home', '/root', '/var/lib', '/opt/fleet-agent'].includes(a)), 'no secret path');
    assert.ok(!args.includes('--no-sandbox'));
    assert.equal(args.includes('--disable-userns'), job !== 'render', 'only Chromium keeps nested user namespaces');
  }
  const render = hostBwrapArgs('render', { ...paths, args: ['--probe'] });
  assert.deepEqual(render.slice(render.indexOf('--') + 1), ['/opt/fleet-design-runtime/node/bin/node', '/trusted/render.mjs', '--probe']);
  assert.deepEqual(pairs(render, '--ro-bind').slice(-4), [['/rel/worker', '/trusted'], ['/t/node/z', '/opt/fleet-design-runtime/node'], ['/t/chromium/x', '/opt/fleet-design-runtime/chromium'],
    ['/t/playwright/y/package', '/opt/fleet-design-runtime/playwright']]);
  const build_ = hostBwrapArgs('build', { ...paths, args: ['[]'] });
  assert.deepEqual(pairs(build_, '--ro-bind').slice(-3), [['/rel/worker', '/trusted'], ['/t/node/z', '/opt/fleet-design-runtime/node'], ['/opt/fleet-design-host/node_modules', '/opt/fleet-design-runtime/node_modules']]);
  assert.ok(!build_.includes('/t/chromium/x'), 'the build sees no browser');
  const compare = hostBwrapArgs('compare', paths);
  assert.deepEqual(compare.slice(-7), ['--ro-bind', '/rel/compare-png', '/trusted-compare', '--remount-ro', '/', '--', '/trusted-compare']);
  assert.deepEqual(compare.slice(-2), ['--', '/trusted-compare']);
  assert.ok(!compare.includes('/t/node/z'), 'the comparator sees no Node');
  assert.throws(() => hostBwrapArgs('render', { ...paths, nodeDir: undefined }), HostPinMismatch);

  // The renderer's own bwrap: pinned, root-owned, never /usr/bin/bwrap.
  assert.equal(hostPaths.bwrap, '/opt/fleet-design-host/bin/bwrap');
  assert.equal(trustedBwrap(hostPaths.bwrap, { stat: fakeStat(), real: path => path }), hostPaths.bwrap);
  const refused = [
    [{ [hostPaths.bwrap]: { absent: true } }, undefined, /is absent/],
    [{ [hostPaths.bwrap]: { file: false } }, undefined, /not a regular file/],
    [{}, () => '/usr/bin/bwrap', /through a symlink/],
    [{ [hostPaths.bwrap]: { uid: 999 } }, undefined, /not root-owned and read-only/],
    [{ [hostPaths.bwrap]: { mode: 0o100770 } }, undefined, /not root-owned and read-only/],
    [{ [hostPaths.bwrap]: { mode: 0o100752 } }, undefined, /not root-owned and read-only/],
    [{ [hostPaths.bwrap]: { mode: 0o100755 } }, undefined, /usable by other users/],
    [{ [hostPaths.bwrap]: { mode: 0o100751 } }, undefined, /usable by other users/],
    [{ [hostPaths.bwrap]: { mode: 0o100740 } }, undefined, /not executable by its owner and group/],
    [{ '/opt/fleet-design-host/bin': { uid: 999 } }, undefined, /writable parent \/opt\/fleet-design-host\/bin/],
    [{ '/opt': { mode: 0o41777 } }, undefined, /writable parent \/opt;/],
  ];
  for (const [over, real, message] of refused) {
    assert.throws(() => trustedBwrap(hostPaths.bwrap, { stat: fakeStat(over), real: real ?? (path => path) }),
      error => error instanceof HostPinMismatch && message.test(error.message), String(message));
  }
  // The profile attaches to the path, so only fleet-render may run the copy.
  assert.match(readFileSync('deploy/design-verifier/fleet-design-bwrap.apparmor', 'utf8'), new RegExp(`^profile fleet-design-bwrap ${hostPaths.bwrap} `, 'm'));
  assert.match(readFileSync('deploy/design-verifier/install-host-renderer.sh', 'utf8'), /install -m 0750 -o root -g fleet-render \/usr\/bin\/bwrap /);

  // The source import: read-only system, no network, only the scratch writable.
  const source = hostSourceArgs('/tmp/job', ['/usr/bin/git', 'init'], { PATH: '/usr/bin' });
  for (const flag of ['--unshare-all', '--unshare-user', '--disable-userns', '--clearenv', '--die-with-parent'])
    assert.ok(source.includes(flag), flag);
  assert.ok(!source.includes('--share-net'));
  assert.deepEqual(source.slice(source.indexOf('--ro-bind'), source.indexOf('--ro-bind') + 3), ['--ro-bind', '/usr', '/usr']);
  const binds = source.flatMap((a, i) => a === '--bind' ? [source[i + 1]] : []);
  assert.deepEqual(binds, ['/tmp/job']);
  assert.ok(source.indexOf('--remount-ro') > source.indexOf('--bind'), 'the root is sealed after the last mount');
  assert.deepEqual(source.slice(-2), ['/usr/bin/git', 'init']);

  // The import scratch is a private bounded tmpfs.
  const info = { isDirectory: () => true, uid: 123, mode: 0o40700 };
  const fs = { type: 0x01021994, bsize: 4096, blocks: 65536 };
  const mounts = '50 1 0:35 / /job rw - tmpfs tmpfs rw,size=262144k\n';
  assert.equal(validateScratch('/job', '/job', info, fs, mounts, 123), '/job');
  assert.throws(() => validateScratch('/job', '/job', info, { ...fs, blocks: 65537 }, mounts, 123), /tmpfs/);
  assert.throws(() => validateScratch('/job', '/job', info, fs, mounts.replace('tmpfs', 'ext4'), 123), /tmpfs/);
  assert.throws(() => validateScratch('/job', '/job', { ...info, mode: 0o40777 }, fs, mounts, 123), /tmpfs/);
  assert.throws(() => validateScratch('/job', '/job/link', info, fs, mounts, 123), /tmpfs/);
  assert.throws(() => validateScratch('/job', '/job', info, fs, mounts.replace('0:35 / /job', '0:35 /shared /job'), 123), /tmpfs/);
  assert.throws(() => validateScratch('/job', '/job', info, fs, mounts + '51 1 0:35 / /other rw - tmpfs tmpfs rw\n', 123), /tmpfs/);
  // Host capture service: the 0700 job directory sits on the unit's private tmpfs, which must hold nothing else.
  const hostMounts = '50 1 0:35 / /tmp rw - tmpfs tmpfs rw,size=262144k\n';
  assert.equal(validateScratch('/tmp/job', '/tmp/job', info, fs, hostMounts, 123, true), '/tmp/job');
  assert.throws(() => validateScratch('/tmp/job', '/tmp/job', info, fs, hostMounts, 123), /tmpfs/);
  assert.throws(() => validateScratch('/tmp/job', '/tmp/job', info, fs, hostMounts.replace('tmpfs tmpfs', 'ext4 ext4'), 123, true), /tmpfs/);
  assert.throws(() => validateScratch('/tmp/job', '/tmp/job', { ...info, uid: 5 }, fs, hostMounts, 123, true), /tmpfs/);

  // The real sandbox, where bwrap works.
  if (spawnSync('/usr/bin/bwrap', ['--unshare-all', '--ro-bind', '/usr', '/usr', '--symlink', 'usr/bin', '/bin',
    '--symlink', 'usr/lib', '/lib', '--symlink', 'usr/lib64', '/lib64', '/usr/bin/true']).status !== 0) return;
  const sandbox = hostBwrapArgs('fonts', { scripts: join(process.cwd(), 'deploy/design-verifier/worker'), nodeDir: dirname(dirname(process.execPath)), args: [] });
  const cut = sandbox.indexOf('--');
  const probe = (target, ...rest) => spawnSync('/usr/bin/bwrap', [...sandbox.slice(0, cut + 1), '/usr/bin/touch', target, ...rest], { env: {}, encoding: 'utf8' });
  assert.notEqual(probe('/escape').status, 0, 'the root is not writable');
  assert.equal(probe('/work/ok').status, 0);
  assert.equal(probe('/tmp/ok').status, 0);
});

const tree = () => { const root = mkdtempSync(join(tmpdir(), 'payload-')); put(root + '/bin/tool', 'tool bytes'); put(root + '/lib/a.so', 'library'); return root; };
const manifestOf = root => ({ version: 1, trees: { node: hashTree(root) } });

test('a payload with one byte changed is refused, before any pinned binary runs', async t => {
  const root = tree(), manifest = manifestOf(root);
  verifyPayload(manifest, { node: root });
  writeFileSync(root + '/lib/a.so', 'librarz');
  assert.throws(() => verifyPayload(manifest, { node: root }, new PayloadCache()), /node file lib\/a\.so is [a-f0-9]{64}, the release pins [a-f0-9]{64}/);
  let ran = 0;
  const bad = { ...good, chromiumVersion: async () => { ran++; return ''; }, nodeVersion: async () => { ran++; return ''; } };
  const broken = { ...payload, trees: { ...payload.trees, chromium: { ...payload.trees.chromium, [Object.keys(payload.trees.chromium)[0]]: 'e'.repeat(64) } } };
  await assert.rejects(verify({}, { payload: broken, observe: bad }), /Host renderer pin mismatch: chromium file/);
  assert.equal(ran, 0);
  // The rewrite can land in the same ctime tick as the first write; the cache must not have kept a digest that fresh.
  {
    const root = tree(), manifest = manifestOf(root), cache = new PayloadCache(), file = root + '/bin/tool';
    utimesSync(file, 1_700_000_000, 1_700_000_000); // whole seconds, so the reset below is exact
    verifyPayload(manifest, { node: root }, cache);
    const before = statSync(file);
    writeFileSync(file, 'TOOL BYTES');
    utimesSync(file, 1_700_000_000, 1_700_000_000);
    assert.equal(statSync(file).size, before.size);
    assert.equal(statSync(file).mtimeMs, before.mtimeMs);
    assert.throws(() => verifyPayload(manifest, { node: root }, cache), /node file bin\/tool/);
  }
  {
    const root = tree(), manifest = manifestOf(root);
    put(root + '/extra', 'x');
    assert.throws(() => verifyPayload(manifest, { node: root }), /node file extra is present, the release pins no such file/);
    const other = tree(), m2 = manifestOf(other);
    writeFileSync(other + '/bin/tool', 'tool bytes'); // same bytes, rewritten: still fine
    verifyPayload(m2, { node: other });
    symlinkSync('/etc/passwd', other + '/link');
    assert.throws(() => verifyPayload(m2, { node: other }), /node file link/);
    assert.throws(() => verifyPayload({ ...m2, trees: { node: {} } }, { node: other }), /lists no node file/);
    assert.throws(() => verifyPayload({ version: 1 }, { node: other }), /missing or invalid/);
  }
  {
    const root = tree(), manifest = manifestOf(root), cache = new PayloadCache(), file = root + '/bin/tool';
    utimesSync(file, 1_700_000_000, 1_700_000_000);
    const now = Date.now;
    t.mock.method(Date, 'now', () => now() + 60_000); // the fresh files count as settled, so they are cached
    verifyPayload(manifest, { node: root }, cache);
    assert.equal(verifyPayload(manifest, { node: root }, cache).hits, 2);
    const before = statSync(file, { bigint: true });
    // Rewrite until the kernel's ctime clock has moved on: a settled file is always older than one tick.
    do {
      writeFileSync(file, 'TOOL BYTES');
      utimesSync(file, 1_700_000_000, 1_700_000_000);
    } while (statSync(file, { bigint: true }).ctimeNs === before.ctimeNs);
    const after = statSync(file, { bigint: true });
    assert.deepEqual([after.ino, after.size, after.mtimeNs], [before.ino, before.size, before.mtimeNs]);
    assert.throws(() => verifyPayload(manifest, { node: root }, cache), /node file bin\/tool/);
  }
});
