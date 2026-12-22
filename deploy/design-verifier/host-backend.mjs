import { execFile, execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { closeSync, constants, fstatSync, lstatSync, openSync, readdirSync, readFileSync, readlinkSync, readSync, realpathSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { promisify } from 'node:util';
import { RendererUnavailable } from './provider.mjs';
export { fontInventory } from './worker/fonts.mjs';

// Host renderer backend: bwrap over the host filesystem, no VM and no container (tight.md D4).
// Chromium, Playwright and Node come from the release pins; the browser keeps its own sandbox.
// The system /usr/bin/node stays for Fleet code mode; the renderer never runs it.
export const hostPaths = {
  tools: '/opt/fleet-agent/releases/tools',
  toolchain: '/opt/fleet-design-host',
  // The verifier's own copy of /usr/bin/bwrap: the AppArmor profile fleet-design-bwrap attaches to this path only, so
  // Chromium's sandbox works inside it while Ubuntu's user namespace restriction stays for every other process (tight.md D4).
  bwrap: '/opt/fleet-design-host/bin/bwrap',
};
// Where the unchanged worker scripts expect the runtime inside the sandbox.
const inside = '/opt/fleet-design-runtime';
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');
const hex = (value, length) => typeof value === 'string' && new RegExp(`^[a-f0-9]{${length}}$`).test(value);

// The pinned Node install directory in the release tool store: <tools>/node/<pinned sha256>/<top directory of the entry>.
// Undefined when the pin has no usable sha256 or entry (the pin check then refuses).
export function pinnedNodeDir(toolPins, tools = hostPaths.tools) {
  const n = toolPins?.targets?.['linux-amd64']?.node;
  const top = typeof n?.entry === 'string' && n.entry.endsWith('/bin/node') ? n.entry.slice(0, -'/bin/node'.length) : undefined;
  if (!hex(n?.sha256, 64) || !top || !/^[A-Za-z0-9._-]+$/.test(top) || top.startsWith('.')) return undefined;
  return join(tools, 'node', n.sha256, top);
}

// A pin mismatch is a renderer outage: it names the pin and what differs, and the check asks for action.
export class HostPinMismatch extends RendererUnavailable {
  constructor(message) { super('Host renderer pin mismatch: ' + message, 'host-pin'); }
}
const mismatch = (what, expected, actual) => new HostPinMismatch(`${what} is ${actual ?? 'absent'}, the release pins ${expected}`);

// Pure: the exact bwrap argument list of one job. Only read-only binds and two small private scratch tmpfs.
// The pinned Node directory is bound at /opt/fleet-design-runtime/node for every job but compare.
export function hostBwrapArgs(job, { scripts, compareFile, chromiumDir, playwrightDir, toolchainDir, nodeDir, args = [] }) {
  const params = [
    '--unshare-all', '--unshare-user', '--uid', '1000', '--gid', '1000', '--cap-drop', 'ALL',
    '--new-session', '--die-with-parent', '--clearenv',
    '--ro-bind', '/usr', '/usr',
    '--symlink', 'usr/bin', '/bin', '--symlink', 'usr/lib', '/lib', '--symlink', 'usr/lib64', '/lib64', '--symlink', 'usr/sbin', '/sbin',
    ...['/etc/fonts', '/etc/ld.so.cache', '/etc/ld.so.conf', '/etc/ld.so.conf.d', '/etc/passwd', '/etc/group', '/etc/nsswitch.conf',
      '/etc/localtime', '/etc/alternatives', '/var/cache/fontconfig'].flatMap(path => ['--ro-bind-try', path, path]),
    '--proc', '/proc', '--dev', '/dev',
    '--size', '268435456', '--tmpfs', '/work', '--chmod', '01777', '/work',
    '--size', '134217728', '--tmpfs', '/tmp', '--chmod', '01777', '/tmp',
    '--size', '4194304', '--tmpfs', '/run', '--chmod', '0755', '/run',
    '--setenv', 'HOME', '/tmp', '--setenv', 'TMPDIR', '/tmp', '--setenv', 'TZ', 'UTC',
    '--setenv', 'LANG', 'C.UTF-8', '--setenv', 'PATH', '/usr/local/bin:/usr/bin:/bin',
    '--chdir', '/work',
  ];
  if (job !== 'render') params.push('--disable-userns');
  // The tmpfs root is created writable; after every mount it is made read-only, so only /work, /tmp and /run stay writable.
  const sealed = () => ['--remount-ro', '/'];
  if (job === 'compare') return [...params, '--ro-bind', compareFile, '/trusted-compare', ...sealed(), '--', '/trusted-compare'];
  if (!nodeDir) throw new HostPinMismatch('the pinned Node directory is unknown');
  params.push('--ro-bind', scripts, '/trusted', '--ro-bind', nodeDir, inside + '/node');
  if (job === 'render') params.push('--ro-bind', chromiumDir, inside + '/chromium', '--ro-bind', playwrightDir, inside + '/playwright');
  else if (job === 'build') params.push('--ro-bind', toolchainDir + '/node_modules', inside + '/node_modules');
  return [...params, ...sealed(), '--', inside + '/node/bin/node', '/trusted/' + job + '.mjs', ...args];
}

// Pure: bwrap arguments for the designer's source import (git and tar over the uploaded bundle): read-only system, no network,
// only the job's scratch directory writable, and the user namespace sealed.
export function hostSourceArgs(scratch, command, env = {}) {
  return ['--unshare-all', '--unshare-user', '--uid', '1000', '--gid', '1000', '--cap-drop', 'ALL', '--disable-userns',
    '--new-session', '--die-with-parent', '--clearenv',
    '--ro-bind', '/usr', '/usr', '--symlink', 'usr/bin', '/bin', '--symlink', 'usr/lib', '/lib', '--symlink', 'usr/lib64', '/lib64',
    ...['/etc/passwd', '/etc/group', '/etc/nsswitch.conf', '/etc/alternatives', '/etc/ld.so.cache'].flatMap(path => ['--ro-bind-try', path, path]),
    '--proc', '/proc', '--dev', '/dev', '--bind', scratch, scratch, '--remount-ro', '/', '--chdir', scratch,
    ...Object.entries(env).flatMap(([key, value]) => ['--setenv', key, value]),
    '--', ...command];
}

// The pinned bwrap, checked before every use: a regular file at its real path, owned by root, not writable by group or
// others and not usable by others (root:fleet-render 0750: the profile attaches to the path, so no other user may run it),
// with every parent directory root-owned and not writable by group or others. `stat` is lstat; tests pass their own.
export function trustedBwrap(path = hostPaths.bwrap, { stat = lstatSync, real = realpathSync } = {}) {
  const refuse = why => new HostPinMismatch(`the sandbox ${path} ${why}; run install-host-renderer.sh`);
  let info;
  try { info = stat(path); } catch { throw refuse('is absent'); }
  if (!info.isFile()) throw refuse('is not a regular file');
  if (real(path) !== path) throw refuse('is reached through a symlink');
  for (let p = path; ; p = dirname(p)) {
    const i = p === path ? info : stat(p);
    if (i.uid !== 0 || (i.mode & 0o022) !== 0) throw refuse(p === path ? 'is not root-owned and read-only' : `has a writable parent ${p}`);
    if (p === '/') break;
  }
  if ((info.mode & 0o007) !== 0) throw refuse('is usable by other users');
  if ((info.mode & 0o110) !== 0o110) throw refuse('is not executable by its owner and group');
  return path;
}

// The inventory is computed inside the sandbox (worker/fonts.mjs), over the mounts Chromium gets.
export async function sandboxFontInventory(scripts, nodeDir) {
  const args = hostBwrapArgs('fonts', { scripts, nodeDir, args: ['--print-font-inventory'] });
  const { stdout } = await promisify(execFile)(trustedBwrap(), args, { env: {}, timeout: 30_000 });
  const inventory = stdout.trim();
  if (!hex(inventory, 64)) throw new HostPinMismatch('the sandbox font inventory is unreadable');
  return inventory;
}

export function validateFontPins(pins) {
  const ok = pins && typeof pins === 'object' && pins.version === 1 && hex(pins.inventorySha256, 64) &&
    pins.packages && typeof pins.packages === 'object' && !Array.isArray(pins.packages) && Object.keys(pins.packages).length > 0 &&
    Object.entries(pins.packages).every(([name, version]) => /^[a-z0-9][a-z0-9+.-]+$/.test(name) && typeof version === 'string' && version);
  if (!ok) throw new HostPinMismatch('the release font pin list is invalid');
  return pins;
}

// Refuse unless the designer font inventory equals the release's pinned list: every package version and the file inventory.
export function checkFonts(pins, { inventory, version }) {
  validateFontPins(pins);
  for (const [name, expected] of Object.entries(pins.packages)) {
    const actual = version(name);
    if (actual !== expected) throw mismatch(`font package ${name}`, expected, actual);
  }
  const actual = inventory();
  if (actual !== pins.inventorySha256) throw mismatch('font file inventory sha256', pins.inventorySha256, actual);
}

// Refuse unless Chromium, Node and Playwright are exactly the release pins. `tools` is the release tool store
// (<tools>/<tool>/<pinned sha>/…); the directory name is the pin, so a different download cannot sit under it.
export function checkToolPins(build, toolPins, { nodeVersion, chromiumVersion, playwrightVersion, exists, real }) {
  const t = toolPins?.targets?.['linux-amd64'];
  if (!t || t.chromium?.version !== build.chromium || t.playwright?.version !== build.playwright || t.node?.version !== build.node ||
      !hex(t.chromium?.sha256, 64) || !hex(t.playwright?.sha512, 128) || !pinnedNodeDir(toolPins))
    throw new HostPinMismatch('config/tool-pins.json does not match the signed build inputs');
  const nodeDir = pinnedNodeDir(toolPins);
  if (!exists(nodeDir + '/bin/node')) throw mismatch('Node', nodeDir, undefined);
  const chromiumDir = join(hostPaths.tools, 'chromium', t.chromium.sha256), playwrightDir = join(hostPaths.tools, 'playwright', t.playwright.sha512);
  if (!exists(chromiumDir + '/chrome-headless-shell-linux64/chrome-headless-shell')) throw mismatch('Chromium', chromiumDir, undefined);
  if (!exists(playwrightDir + '/package/index.mjs')) throw mismatch('Playwright', playwrightDir, undefined);
  // The pinned directory must be the real one: a symlinked digest directory or parent would mount another location.
  const root = real(hostPaths.tools);
  for (const [name, dir, want] of [['Node', nodeDir, pinnedNodeDir(toolPins, root)],
    ['Chromium', chromiumDir, join(root, 'chromium', t.chromium.sha256)], ['Playwright', playwrightDir, join(root, 'playwright', t.playwright.sha512)]]) {
    const actual = real(dir);
    if (actual !== want) throw mismatch(`${name} release path`, want, actual);
  }
  if (nodeVersion !== build.node) throw mismatch('Node version', build.node, nodeVersion);
  if (!chromiumVersion?.endsWith(' ' + build.chromium)) throw mismatch('Chromium version', build.chromium, chromiumVersion);
  if (playwrightVersion !== build.playwright) throw mismatch('Playwright version', build.playwright, playwrightVersion);
  return { nodeDir, chromiumDir, playwrightDir: playwrightDir + '/package' };
}

// Byte-level integrity of the pinned payload (T-FLT-1217). The release manifest host-payload.json lists every file of the
// pinned Node, Chromium and Playwright trees and of the designer scripts with its sha256 (a symlink as '->target'). Before every
// job each file is read and hashed, and the tree may hold nothing else. There is no skip, flag or environment to turn it off.
// The only cache is the in-memory PayloadCache: a file's digest is reused only while its inode, size, mtime and ctime are all
// unchanged (ctime cannot be reset from userland, so a rewritten file whose mtime was put back is hashed again). Linux stamps
// ctime from a clock that advances only every few milliseconds, so two writes in one tick look the same: a digest is cached only
// when the file's last change was over a second before hashing began. Any later write then gets another ctime.
export class PayloadCache {
  entries = new Map();
  stats = { files: 0, hits: 0, hashed: 0, bytes: 0 };
}
export const payloadCache = new PayloadCache();
const stamp = st => [st.ino, st.size, st.mtimeNs, st.ctimeNs].join(':');
const settledMs = 1000n;

function fileDigest(path, before, cache) {
  const key = stamp(before), hit = cache.entries.get(path);
  if (hit?.key === key) { cache.stats.hits++; return hit.digest; }
  const settled = BigInt(Date.now()) - before.ctimeMs > settledMs;
  const fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW);
  try {
    const hash = createHash('sha256'), buffer = Buffer.allocUnsafe(1 << 20);
    for (let n; (n = readSync(fd, buffer, 0, buffer.length, null)) > 0;) hash.update(buffer.subarray(0, n));
    if (stamp(fstatSync(fd, { bigint: true })) !== key) throw new HostPinMismatch(`${path} changed while it was being verified`);
    const digest = hash.digest('hex');
    if (settled) cache.entries.set(path, { key, digest });
    cache.stats.hashed++; cache.stats.bytes += Number(before.size);
    return digest;
  } finally { closeSync(fd); }
}

// The actual content of one tree: { relative path: sha256 | '->target' }. Anything but files, directories and symlinks refuses.
export function hashTree(root, cache = new PayloadCache(), name = root) {
  const tree = {};
  const walk = (dir, prefix) => {
    for (const entry of readdirSync(dir).sort()) {
      const path = join(dir, entry), rel = prefix + entry, st = lstatSync(path, { bigint: true });
      if (st.isDirectory()) walk(path, rel + '/');
      else if (st.isSymbolicLink()) tree[rel] = '->' + readlinkSync(path);
      else if (st.isFile()) { cache.stats.files++; tree[rel] = fileDigest(path, st, cache); }
      else throw new HostPinMismatch(`${name} holds ${rel}, which is neither a file, a directory nor a symlink`);
    }
  };
  if (!lstatSync(root).isDirectory()) throw new HostPinMismatch(`${name} ${root} is not a directory`);
  walk(root, '');
  return tree;
}

// Refuse unless every tree equals the release manifest byte for byte: a changed, extra or missing file names itself.
export function verifyPayload(manifest, roots, cache = payloadCache) {
  if (manifest?.version !== 1 || typeof manifest.trees !== 'object' || !manifest.trees)
    throw new HostPinMismatch('the release host-payload.json is missing or invalid');
  for (const [name, root] of Object.entries(roots)) {
    const expected = manifest.trees[name];
    if (!expected || typeof expected !== 'object' || !Object.keys(expected).length) throw new HostPinMismatch(`the release host-payload.json lists no ${name} file`);
    let actual;
    try { actual = hashTree(root, cache, name); } catch (e) {
      throw e instanceof HostPinMismatch ? e : new HostPinMismatch(`${name} ${root} cannot be read: ${e.code ?? e.message}`);
    }
    for (const [rel, want] of Object.entries(expected))
      if (actual[rel] !== want) throw mismatch(`${name} file ${rel}`, want, actual[rel]);
    for (const rel of Object.keys(actual)) if (!(rel in expected)) throw mismatch(`${name} file ${rel}`, 'no such file', 'present');
  }
  return cache.stats;
}

// Pure: the manifest binds its trees to the very pins of config/tool-pins.json.
export function checkPayloadPins(manifest, toolPins) {
  const t = toolPins?.targets?.['linux-amd64'], p = manifest?.pins;
  if (!p || p.node !== t?.node?.sha256 || p.chromium !== t?.chromium?.sha256 || p.playwright !== t?.playwright?.sha512)
    throw new HostPinMismatch('the release host-payload.json is not for the pins of config/tool-pins.json');
}

const run = promisify(execFile);
const out = async (file, args) => (await run(file, args, { env: {}, timeout: 10_000 })).stdout.trim();

// Real-host observations for the checks above; tests pass their own.
export const hostObservations = {
  real: path => realpathSync(path),
  exists: path => { try { return lstatSync(path).isFile(); } catch { return false; } },
  nodeVersion: async dir => (await out(dir + '/bin/node', ['--version'])).replace(/^v/, ''),
  chromiumVersion: dir => out(dir + '/chrome-headless-shell-linux64/chrome-headless-shell', ['--version']),
  playwrightVersion: dir => JSON.parse(readFileSync(dir + '/package/package.json', 'utf8')).version,
  fontVersion: name => { try { return execFileSync('/usr/bin/dpkg-query', ['-W', '-f=${Version}', name], { env: {}, encoding: 'utf8' }).trim(); } catch { return undefined; } },
};

// Full pin check of one host: tools, then the toolchain lock, then the fonts. Throws HostPinMismatch with the difference.
export async function verifyHost({ build, toolPins, fontPins, runtime, scripts, payload, observe = hostObservations }) {
  const t = toolPins?.targets?.['linux-amd64'];
  const dirs = t && hex(t.chromium?.sha256, 64) && hex(t.playwright?.sha512, 128)
    ? { chromium: join(hostPaths.tools, 'chromium', t.chromium.sha256), playwright: join(hostPaths.tools, 'playwright', t.playwright.sha512) }
    : {};
  const found = { exists: observe.exists, real: observe.real };
  // Bytes first: no pinned binary runs (not even for --version) until every payload file matches the release manifest.
  const nodeRoot = pinnedNodeDir(toolPins);
  if (!dirs.chromium || !dirs.playwright || !nodeRoot) throw new HostPinMismatch('config/tool-pins.json does not match the signed build inputs');
  checkPayloadPins(payload, toolPins);
  verifyPayload(payload, { node: nodeRoot, chromium: dirs.chromium, playwright: dirs.playwright, scripts });
  if (dirs.chromium && observe.exists(dirs.chromium + '/chrome-headless-shell-linux64/chrome-headless-shell')) found.chromiumVersion = await observe.chromiumVersion(dirs.chromium);
  if (dirs.playwright && observe.exists(dirs.playwright + '/package/package.json')) found.playwrightVersion = observe.playwrightVersion(dirs.playwright);
  const nodeDir = pinnedNodeDir(toolPins);
  if (nodeDir && observe.exists(nodeDir + '/bin/node')) found.nodeVersion = await observe.nodeVersion(nodeDir);
  const dirsOut = checkToolPins(build, toolPins, found);
  if (runtime?.lockSha256 !== build.files?.['pnpm-lock.yaml']?.split(':')[1])
    throw mismatch('toolchain lock sha256', build.files?.['pnpm-lock.yaml']?.split(':')[1], runtime?.lockSha256);
  const inventory = await (observe.fontInventory ?? (() => sandboxFontInventory(scripts, dirsOut.nodeDir)))();
  checkFonts(fontPins, { inventory: () => inventory, version: observe.fontVersion });
  return dirsOut;
}

// The pinned identity: stands in for the OCI image digest in the runtime evidence (same keys as every backend).
export const hostIdentity = (toolPins, build) => {
  const t = toolPins.targets['linux-amd64'];
  return sha256(JSON.stringify({ chromium: t.chromium.sha256, playwright: t.playwright.sha512, node: build.node }));
};
