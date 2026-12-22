import assert from 'node:assert/strict';
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, statSync, symlinkSync, utimesSync, writeFileSync } from 'node:fs';
import { execFileSync, spawnSync } from 'node:child_process';
import { fontInventory } from '../../deploy/design-verifier/worker/fonts.mjs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { checkFonts, hashTree, hostBwrapArgs, hostSourceArgs, hostPaths, HostPinMismatch, pinnedNodeDir, trustedBwrap, validateFontPins, verifyHost, verifyPayload, PayloadCache } from '../../deploy/design-verifier/host-backend.mjs';
import { batchBlobs } from '../../deploy/design-verifier/designer-source.mjs';
import { RendererUnavailable } from '../../deploy/design-verifier/provider.mjs';

// A real tool store in a temp dir: the host check reads and hashes every payload byte (T-FLT-1217).
const releaseTools = hostPaths.tools;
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

test('a matching host passes and names the pinned tool directories', async () => {
  assert.deepEqual(await verify(), { nodeDir, chromiumDir: `${hostPaths.tools}/chromium/${chromiumSha}`,
    playwrightDir: `${hostPaths.tools}/playwright/${playwrightSha}/package` });
});

test('every pin difference is a loud refusal that names what differs', async () => {
  const cases = [
    [{ nodeVersion: async () => '26.13.0' }, /Node version is 26\.13\.0, the release pins 26\.13\.1/],
    [{ exists: path => present.has(path) && !path.includes('/node/') }, /Node is absent, the release pins .*\/node\/9{64}\/node-v26\.13\.1-linux-x64/],
    [{ real: path => path.includes('/node/') ? '/usr' : path }, /Node release path is \/usr, the release pins .*\/node\/9{64}\/node-v26\.13\.1-linux-x64/],
    [{ chromiumVersion: async () => 'Google Chrome for Testing 158.0.1' }, /Chromium version/],
    [{ playwrightVersion: () => '1.65.0' }, /Playwright version is 1\.65\.0/],
    [{ exists: path => present.has(path) && !path.includes('/chromium/') }, /Chromium is absent/],
    [{ exists: path => present.has(path) && !path.includes('/playwright/') }, /Playwright is absent/],
    [{ fontVersion: name => name === 'fonts-ubuntu' ? '0.870' : fontPins.packages[name] }, /font package fonts-ubuntu is 0\.870, the release pins 0\.869/],
    [{ fontVersion: name => name === 'fonts-liberation' ? undefined : fontPins.packages[name] }, /font package fonts-liberation is absent/],
    [{ fontInventory: () => 'e'.repeat(64) }, /font file inventory sha256/],
    [{ real: path => path.includes('/chromium/') ? path.replace(/^.*?\/chromium\//, '/elsewhere/chromium/') : path }, /Chromium release path is \/elsewhere\/chromium\/a{64}, the release pins .*\/chromium\/a{64}/],
    [{ real: path => path.includes('/playwright/') ? '/elsewhere/pw' : path }, /Playwright release path is \/elsewhere\/pw/],
  ];
  for (const [over, message] of cases) {
    const error = await verify(over).then(() => undefined, e => e);
    assert.ok(error instanceof HostPinMismatch && error instanceof RendererUnavailable, String(over));
    assert.match(error.message, message);
    assert.match(error.message, /^Host renderer pin mismatch: /);
  }
  await assert.rejects(verify({}, { runtime: { lockSha256: 'f'.repeat(64) } }), /toolchain lock sha256/);
  await assert.rejects(verify({}, { build: { ...build, chromium: '159.0.0.1' } }), /tool-pins\.json does not match/);
  await assert.rejects(verify({}, { toolPins: { targets: {} } }), HostPinMismatch);
  for (const node of [{ version: build.node, sha256: nodeSha }, { version: build.node, sha256: 'x', entry: 'node-v26.13.1-linux-x64/bin/node' },
    { version: build.node, sha256: nodeSha, entry: '../escape/bin/node' }]) {
    const pins = { targets: { 'linux-amd64': { ...toolPins.targets['linux-amd64'], node } } };
    await assert.rejects(verify({}, { toolPins: pins }), /tool-pins\.json does not match/);
  }
});

test('the font pin list is validated', () => {
  for (const bad of [null, {}, { ...fontPins, version: 2 }, { ...fontPins, packages: {} }, { ...fontPins, inventorySha256: 'x' },
    { ...fontPins, packages: { 'Bad Name': '1' } }]) assert.throws(() => validateFontPins(bad), HostPinMismatch);
  assert.throws(() => checkFonts(fontPins, { inventory: () => 'e'.repeat(64), version: n => fontPins.packages[n] }), /inventory/);
});

const paths = { nodeDir: '/t/node/z', scripts: '/rel/worker', compareFile: '/rel/compare-png', chromiumDir: '/t/chromium/x', playwrightDir: '/t/playwright/y/package', toolchainDir: '/opt/fleet-design-host' };
const pairs = (args, flag) => args.flatMap((a, i) => a === flag ? [args.slice(i + 1, i + 3)] : []);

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
    assert.ok(!args.some(a => ['/home', '/root', '/var/lib', '/opt/fleet-agent', '/etc/fleet-design-verifier'].includes(a)), 'no secret path');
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
});

test('the unit runs the release-pinned Node, and host-fonts.json is the README table', () => {
  const pins = JSON.parse(readFileSync('config/tool-pins.json', 'utf8'));
  const unit = readFileSync('deploy/design-verifier/fleet-design-verifier.service', 'utf8');
  assert.equal(unit.match(/^ExecStart=(\S+) /m)[1], pinnedNodeDir(pins, releaseTools) + '/bin/node');
  assert.equal(pinnedNodeDir(pins, releaseTools), `${releaseTools}/node/${pins.targets['linux-amd64'].node.sha256}/node-v${pins.targets['linux-amd64'].node.version}-linux-x64`);
  assert.doesNotMatch(unit.replace(/^#.*$/gm, ''), /\/usr\/bin\/node/);
  const fonts = JSON.parse(readFileSync('deploy/design-verifier/host-fonts.json', 'utf8'));
  const readme = readFileSync('deploy/design-verifier/README.md', 'utf8');
  const table = Object.fromEntries([...readme.matchAll(/^\| `([a-z0-9+.-]+)` \| `([^`]+)` \|$/gm)].map(m => [m[1], m[2]]));
  assert.deepEqual(table, fonts.packages);
  assert.ok(readme.includes('`inventorySha256` is `' + fonts.inventorySha256 + '`'));
});

test('the unit runs as fleet-render on the host backend and nothing disables the browser sandbox', async () => {
  const { readFileSync } = await import('node:fs');
  const unit = readFileSync('deploy/design-verifier/fleet-design-verifier.service', 'utf8');
  assert.match(unit, /^User=fleet-render$/m);
  assert.match(unit, /^Environment=FLEET_DESIGN_RENDERER_BACKEND=host$/m);
  assert.match(unit, /^MemoryMax=2G$/m);
  assert.doesNotMatch(unit, /DynamicUser=yes/);
  for (const file of ['worker/render.mjs', 'host-backend.mjs']) assert.doesNotMatch(readFileSync('deploy/design-verifier/' + file, 'utf8').replace(/'--no-sandbox'\)/g, ''), /--no-sandbox['"]/);
  assert.match(readFileSync('deploy/design-verifier/worker/render.mjs', 'utf8'), /chromiumSandbox: true/);
});


const roots = () => {
  const base = mkdtempSync(join(tmpdir(), 'roots-'));
  const made = ['usr-share-fonts', 'usr-local-fonts', 'etc-fonts'].map(name => { const d = join(base, name); mkdirSync(d); return d; });
  writeFileSync(join(made[0], 'a.ttf'), 'a'); writeFileSync(join(made[2], 'fonts.conf'), 'conf');
  symlinkSync(join(made[0], 'a.ttf'), join(made[0], 'link.ttf'));
  return { base, made };
};

test('the inventory covers every font root, links followed as the sandbox resolves them', () => {
  const { made } = roots(), first = fontInventory(made);
  assert.equal(first, fontInventory(made));
  const holes = {
    'a font in the local root': r => writeFileSync(join(r[1], 'x.ttf'), 'x'),
    'a changed fontconfig file': r => writeFileSync(join(r[2], 'fonts.conf'), 'alias'),
    'a changed font behind a link': r => writeFileSync(join(r[0], 'a.ttf'), 'changed'),
    'a dangling link': r => symlinkSync(join(r[0], 'nowhere'), join(r[1], 'l.ttf')),
  };
  for (const [name, change] of Object.entries(holes)) {
    const { made: r } = roots(), before = fontInventory(r);
    change(r);
    assert.notEqual(fontInventory(r), before, name);
  }
  assert.equal(fontInventory([join(made[0], 'missing')]), fontInventory([]), 'an absent root contributes nothing');
});

test('a symlinked font root whose target the sandbox does not mount changes the inventory', () => {
  // Host: /usr/share/fonts -> /var/lib/fleet-fonts. The sandbox binds /usr but not /var/lib, so there the link dangles.
  const { base } = roots(), moved = join(base, 'moved');
  mkdirSync(moved); writeFileSync(join(moved, 'b.ttf'), 'b');
  const pinned = fontInventory([moved]);
  // Inside the sandbox the same root path resolves to a missing /var/lib target: it dangles.
  const dangling = join(base, 'dangling'); symlinkSync(join(base, 'gone'), dangling);
  assert.notEqual(fontInventory([dangling]), pinned, 'the unmounted target gives another inventory, so the pin check refuses');
  assert.notEqual(fontInventory([dangling]), fontInventory([]), 'it is a broken line, not silence');
});

test('the fonts job runs in the sandbox with only the read-only binds and no host font path of its own', () => {
  const args = hostBwrapArgs('fonts', { ...paths, args: ['--print-font-inventory'] });
  assert.deepEqual(args.slice(args.indexOf('--') + 1), ['/opt/fleet-design-runtime/node/bin/node', '/trusted/fonts.mjs', '--print-font-inventory']);
  assert.ok(args.includes('--unshare-all') && args.includes('--disable-userns'));
  assert.ok(!args.includes('/opt/fleet-design-runtime/node_modules') && !args.includes('/t/chromium/x'));
});

test('the unit runs as fleet-render on the host backend and nothing disables the browser sandbox', async () => {
  const { readFileSync } = await import('node:fs');
  const unit = readFileSync('deploy/design-verifier/fleet-design-verifier.service', 'utf8');
  assert.match(unit, /^User=fleet-render$/m);
  assert.match(unit, /^Environment=FLEET_DESIGN_RENDERER_BACKEND=host$/m);
  assert.match(unit, /^MemoryMax=2G$/m);
  assert.doesNotMatch(unit, /DynamicUser=yes/);
  for (const file of ['worker/render.mjs', 'host-backend.mjs']) assert.doesNotMatch(readFileSync('deploy/design-verifier/' + file, 'utf8'), /['"]--no-sandbox['"]/);
  assert.match(readFileSync('deploy/design-verifier/worker/render.mjs', 'utf8'), /chromiumSandbox: true/);
});

test('every Chromium launch that takes or checks a design original passes the shared pixel flags', async () => {
  const { readFileSync } = await import('node:fs');
  const { pixelFlags } = await import('../../deploy/design-verifier/worker/chromium-flags.mjs');
  const render = readFileSync('deploy/design-verifier/worker/render.mjs', 'utf8');
  assert.match(render, /const options = \{[^}]*\bargs: pixelFlags,/);
  assert.deepEqual(render.match(/chromium\.launch\([^)]*\)/g), ['chromium.launch(options)']);
  const browser = readFileSync('go/executor/project_browser.cjs', 'utf8');
  assert.ok(browser.includes(`const pixelFlags = [${pixelFlags.map(flag => `'${flag}'`).join(', ')}];`), 'the project browser repeats the list');
  const launches = browser.match(/chromium\.launch\(\{[^}]*\}|spawn\(executable,\[[^\]]*\]/g);
  assert.equal(launches.length, 2);
  for (const launch of launches) assert.match(launch, /args:pixelFlags,|\.\.\.pixelFlags,/);
});

// The verifier's own bwrap (tight.md D4, owner option A 2026-12-22): pinned, root-owned, never /usr/bin/bwrap.
const fakeStat = (over = {}) => path => {
  const entry = { uid: 0, mode: path === hostPaths.bwrap ? 0o100750 : 0o40755, file: path === hostPaths.bwrap, ...over[path] };
  if (entry.absent) throw Object.assign(new Error('ENOENT'), { code: 'ENOENT' });
  return { uid: entry.uid, mode: entry.mode, isFile: () => entry.file };
};
test('the host backend runs only its pinned bwrap copy and checks it is root-owned and read-only', () => {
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
      error => error instanceof HostPinMismatch && error instanceof RendererUnavailable && message.test(error.message), String(message));
  }
  const backend = readFileSync('deploy/design-verifier/host-backend.mjs', 'utf8');
  assert.doesNotMatch(backend, /['"]\/usr\/bin\/bwrap['"]/);
  assert.match(backend, /execFile\)\(trustedBwrap\(\), args/);
  const parity = readFileSync('deploy/design-verifier/parity.mjs', 'utf8');
  const hostRuntime = parity.slice(parity.indexOf('function hostRuntime('), parity.indexOf('export function designerRuntime('));
  assert.match(hostRuntime, /const bwrap = trustedBwrap\(\);[\s\S]*spawn\(bwrap, params/);
  assert.doesNotMatch(hostRuntime, /\/usr\/bin\/bwrap/);
});

test('the AppArmor profile attaches only to the pinned copy and gives the job only what Chromium needs', () => {
  const profile = readFileSync('deploy/design-verifier/fleet-design-bwrap.apparmor', 'utf8');
  const rules = profile.split('\n').filter(line => !/^\s*#/.test(line)).join('\n');
  const headers = [...rules.matchAll(/^profile (\S+)(?: (\S+))? flags=\(([^)]*)\) \{$/gm)].map(m => m.slice(1));
  assert.deepEqual(headers, [['fleet-design-bwrap', hostPaths.bwrap, 'attach_disconnected,mediate_deleted'],
    ['fleet-design-sandbox', undefined, 'attach_disconnected,mediate_deleted']]);
  assert.doesNotMatch(rules, /unconfined|\/usr\/bin\/bwrap|include if exists/);
  const [outer, inner] = rules.split(/^profile fleet-design-sandbox /m);
  // bwrap itself sets up namespaces; every process it starts is stacked with the sandbox profile (no-new-privs allows only a stack).
  assert.match(outer, /^ {2}allow capability,$/m);
  assert.match(outer, /^ {2}allow userns,$/m);
  assert.deepEqual([...outer.matchAll(/^ {2}allow [a-z]*ix .*$/gm)].map(m => m[0]), ['  allow pix /** -> &fleet-design-bwrap//&fleet-design-sandbox,']);
  // Inside: user namespaces plus sys_admin and sys_chroot (Chromium's namespace sandbox); no other capability, and it stays stacked.
  assert.match(inner, /^ {2}allow userns,$/m);
  assert.deepEqual([...inner.matchAll(/^ {2}(?:allow |deny |audit )*capability[^,]*,$/gm)].map(m => m[0].trim()),
    ['allow capability sys_admin,', 'allow capability sys_chroot,', 'deny capability sys_ptrace,']);
  assert.deepEqual([...inner.matchAll(/^ {2}allow [a-z]*ix .*$/gm)].map(m => m[0]), ['  allow pix /** -> &fleet-design-sandbox,']);
});

test('the installer copies bwrap root:fleet-render 0750, loads the profile and never lifts the userns restriction', () => {
  const script = readFileSync('deploy/design-verifier/install-host-renderer.sh', 'utf8');
  // Only fleet-render may run the copy: the profile attaches to the path, so another user could otherwise use it.
  assert.match(script, /install -m 0750 -o root -g fleet-render \/usr\/bin\/bwrap "\$base\/bin\/bwrap\.new"/);
  assert.match(script, /!= root:fleet-render:750 \]/);
  assert.doesNotMatch(script, /-m 07[0-7][1-7] [^\n]*bwrap/);
  assert.ok(script.indexOf('[ "$base" = /opt/fleet-design-host ]') < script.indexOf('/usr/bin/bwrap "$base/bin/bwrap.new"'), 'the path check runs before the copy');
  assert.match(script, /apparmor_parser -Q -K "\$dv\/fleet-design-bwrap\.apparmor"/);
  assert.match(script, /install -m 0644 -o root -g root "\$dv\/fleet-design-bwrap\.apparmor" "\$profile"/);
  assert.match(script, /^apparmor_parser -r "\$profile"$/m, 'reloaded on every run');
  assert.match(script, /^profile=\/etc\/apparmor\.d\/fleet-design-bwrap$/m);
  assert.doesNotMatch(script, /sysctl|apparmor_restrict_unprivileged_userns=0|unprivileged_userns_clone/);
  // The copy and profile come before the toolchain step, whose early exit would otherwise skip them.
  assert.ok(script.indexOf('# 4. Own bwrap') < script.indexOf('# 5. Toolchain') && script.indexOf('# 5. Toolchain') < script.indexOf('exit 0'));
});

// The Node running these tests stands in for the pinned one: its install directory is bound like the release's.
const localNode = dirname(dirname(process.execPath));
// Real bwrap: the same font root, present on the host and absent inside the sandbox, must change the inventory.
const bwrapWorks = spawnSync('/usr/bin/bwrap', ['--unshare-all', '--ro-bind', '/usr', '/usr', '--symlink', 'usr/bin', '/bin',
  '--symlink', 'usr/lib', '/lib', '--symlink', 'usr/lib64', '/lib64', '/usr/bin/true']).status === 0;
test('a symlinked font root is hashed as the sandbox sees it, not the host tree', { skip: !bwrapWorks }, () => {
  const scripts = join(process.cwd(), 'deploy/design-verifier/worker');
  const inSandbox = args => spawnSync('/usr/bin/bwrap', args, { env: {}, encoding: 'utf8' }).stdout.trim();
  const args = hostBwrapArgs('fonts', { scripts, nodeDir: localNode, args: ['--print-font-inventory'] });
  const normal = inSandbox(args);
  assert.match(normal, /^[0-9a-f]{64}$/);
  // Host layout: /etc/fonts is a link to a tree outside the binds (here the sandbox has no /var/lib/fleet-fonts at all).
  const i = args.indexOf('/etc/fonts');
  const moved = [...args.slice(0, i - 1), '--symlink', '/var/lib/fleet-fonts', '/etc/fonts', ...args.slice(i + 2)];
  const hidden = inSandbox(moved);
  assert.match(hidden, /^[0-9a-f]{64}$/);
  assert.notEqual(hidden, normal, 'the sandbox lost the fonts the host still has');
  assert.equal(inSandbox(args), normal, 'deterministic');
});

test('the sealed sandbox root is read-only; scratch stays writable (real bwrap)', { skip: !bwrapWorks }, () => {
  const scripts = join(process.cwd(), 'deploy/design-verifier/worker');
  const args = hostBwrapArgs('fonts', { scripts, nodeDir: localNode, args: [] });
  const cut = args.indexOf('--');
  const probe = (target, ...rest) => spawnSync('/usr/bin/bwrap', [...args.slice(0, cut + 1), '/usr/bin/touch', target, ...rest], { env: {}, encoding: 'utf8' });
  assert.notEqual(probe('/escape').status, 0, 'the root is not writable');
  assert.equal(probe('/work/ok').status, 0);
  assert.equal(probe('/tmp/ok').status, 0);
});

// Byte-level integrity of the pinned payload (T-FLT-1217).
const tree = () => { const root = mkdtempSync(join(tmpdir(), 'payload-')); put(root + '/bin/tool', 'tool bytes'); put(root + '/lib/a.so', 'library'); return root; };
const manifestOf = root => ({ version: 1, trees: { node: hashTree(root) } });

test('a payload with one byte changed is refused, before any pinned binary runs', async () => {
  const root = tree(), manifest = manifestOf(root);
  verifyPayload(manifest, { node: root });
  writeFileSync(root + '/lib/a.so', 'librarz');
  assert.throws(() => verifyPayload(manifest, { node: root }, new PayloadCache()), /node file lib\/a\.so is [a-f0-9]{64}, the release pins [a-f0-9]{64}/);
  let ran = 0;
  const bad = { ...good, chromiumVersion: async () => { ran++; return ''; }, nodeVersion: async () => { ran++; return ''; } };
  const broken = { ...payload, trees: { ...payload.trees, chromium: { ...payload.trees.chromium, [Object.keys(payload.trees.chromium)[0]]: 'e'.repeat(64) } } };
  await assert.rejects(verify({}, { payload: broken, observe: bad }), /Host renderer pin mismatch: chromium file/);
  assert.equal(ran, 0);
});

// The rewrite can land in the same ctime tick as the first write; the cache must not have kept a digest that fresh.
test('a changed file of the same size with its mtime reset is refused, even right after it was verified', () => {
  const root = tree(), manifest = manifestOf(root), cache = new PayloadCache(), file = root + '/bin/tool';
  utimesSync(file, 1_700_000_000, 1_700_000_000); // whole seconds, so the reset below is exact
  verifyPayload(manifest, { node: root }, cache);
  const before = statSync(file);
  writeFileSync(file, 'TOOL BYTES');
  utimesSync(file, 1_700_000_000, 1_700_000_000);
  assert.equal(statSync(file).size, before.size);
  assert.equal(statSync(file).mtimeMs, before.mtimeMs);
  assert.throws(() => verifyPayload(manifest, { node: root }, cache), /node file bin\/tool/);
});

test('a cached file rewritten with its size and mtime kept is hashed again and refused', t => {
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
});

test('extra, missing and symlinked files are refused', () => {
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
});

test('an unchanged payload passes and the second pass is served by the cache', () => {
  // Checked-in files: a digest is cached only once the file has been unchanged for a second.
  const root = 'deploy/design-verifier/worker', manifest = manifestOf(root), cache = new PayloadCache();
  const files = Object.keys(manifest.trees.node).length;
  const first = { ...verifyPayload(manifest, { node: root }, cache) };
  assert.deepEqual([first.files, first.hits, first.hashed], [files, 0, files]);
  const second = verifyPayload(manifest, { node: root }, cache);
  assert.equal(second.files - first.files, files);
  assert.equal(second.hits, files, 'every file is a cache hit');
  assert.equal(second.hashed, first.hashed, 'no byte was hashed again');
  assert.equal(second.bytes, first.bytes);
});

test('nothing disables the payload check: no flag, no environment, no observe hook', () => {
  const src = readFileSync('deploy/design-verifier/host-backend.mjs', 'utf8');
  const body = src.slice(src.indexOf('export async function verifyHost'), src.indexOf('// The pinned identity'));
  assert.match(body, /verifyPayload\(payload,/);
  assert.doesNotMatch(src.slice(src.indexOf('class PayloadCache'), src.indexOf('const run = promisify')), /process\.env|skip/i);
  assert.match(readFileSync('deploy/design-verifier/parity.mjs', 'utf8'), /payload: loadPayload\(\)/);
});

test('a blob batch is split by its declared sizes and anything else is refused', () => {
  const a = 'a'.repeat(40), b = 'b'.repeat(40);
  const out = Buffer.from(`${a} blob 3\nx\ny\n${b} blob 0\n\n`);
  assert.deepEqual(batchBlobs(out, [a, b]).map(String), ['x\ny', '']);
  assert.deepEqual(batchBlobs(Buffer.alloc(0), []), []);
  for (const [bytes, ids] of [[out, [a]], [out, [b, a]], [out.subarray(0, -1), [a, b]], [Buffer.from(`${a} missing\n`), [a]], [Buffer.from(`${a} tree 1\nx\n`), [a]], [Buffer.from(`${a} blob 9\nx\n`), [a]]])
    assert.throws(() => batchBlobs(bytes, ids), /unexpected blob batch/);
});

test('source import runs in a sealed bwrap: read-only system, no network, only the scratch writable', () => {
  const args = hostSourceArgs('/tmp/job', ['/usr/bin/git', 'init'], { PATH: '/usr/bin' });
  for (const flag of ['--unshare-all', '--unshare-user', '--disable-userns', '--clearenv', '--die-with-parent'])
    assert.ok(args.includes(flag), flag);
  assert.ok(!args.includes('--share-net'));
  assert.deepEqual(args.slice(args.indexOf('--ro-bind'), args.indexOf('--ro-bind') + 3), ['--ro-bind', '/usr', '/usr']);
  const binds = args.flatMap((a, i) => a === '--bind' ? [args[i + 1]] : []);
  assert.deepEqual(binds, ['/tmp/job']);
  assert.ok(args.indexOf('--remount-ro') > args.indexOf('--bind'), 'the root is sealed after the last mount');
  assert.deepEqual(args.slice(-2), ['/usr/bin/git', 'init']);
});
