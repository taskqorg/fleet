import { execFile, execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { lstatSync, readdirSync, readFileSync, readlinkSync } from 'node:fs';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { RendererUnavailable } from './provider.mjs';
export { fontInventory } from './worker/fonts.mjs';

// Host renderer backend: bwrap over the host filesystem, no VM and no container (tight.md D4).
// Chromium, Playwright and Node come from the release pins; the browser keeps its own sandbox.
export const hostPaths = {
  tools: '/opt/fleet-agent/releases/tools',
  node: '/usr/bin/node',
  toolchain: '/opt/fleet-design-host',
  // Every place fontconfig reads fonts or configuration from inside the sandbox.
};
// Where the unchanged worker scripts expect the runtime inside the sandbox.
const inside = '/opt/fleet-design-runtime';
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');
const hex = (value, length) => typeof value === 'string' && new RegExp(`^[a-f0-9]{${length}}$`).test(value);

// A pin mismatch is a renderer outage: it names the pin and what differs, and the check asks for action.
export class HostPinMismatch extends RendererUnavailable {
  constructor(message) { super('Host renderer pin mismatch: ' + message, 'host-pin'); }
}
const mismatch = (what, expected, actual) => new HostPinMismatch(`${what} is ${actual ?? 'absent'}, the release pins ${expected}`);

// Pure: the exact bwrap argument list of one job. Only read-only binds and two small private scratch tmpfs.
export function hostBwrapArgs(job, { scripts, compareFile, chromiumDir, playwrightDir, toolchainDir, node = hostPaths.node, args = [] }) {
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
  if (job === 'compare') return [...params, '--ro-bind', compareFile, '/trusted-compare', '--', '/trusted-compare'];
  params.push('--ro-bind', scripts, '/trusted');
  if (job === 'render') params.push('--ro-bind', chromiumDir, inside + '/chromium', '--ro-bind', playwrightDir, inside + '/playwright');
  else if (job === 'build') params.push('--ro-bind', toolchainDir + '/node_modules', inside + '/node_modules');
  return [...params, '--', node, '/trusted/' + job + '.mjs', ...args];
}

// The inventory is computed inside the sandbox (worker/fonts.mjs), over the mounts Chromium gets.
export async function sandboxFontInventory(scripts, node = hostPaths.node) {
  const args = hostBwrapArgs('fonts', { scripts, node, args: ['--print-font-inventory'] });
  const { stdout } = await promisify(execFile)('/usr/bin/bwrap', args, { env: {}, timeout: 30_000 });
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
export function checkToolPins(build, toolPins, { nodeVersion, chromiumVersion, playwrightVersion, exists }) {
  const t = toolPins?.targets?.['linux-amd64'];
  if (!t || t.chromium?.version !== build.chromium || t.playwright?.version !== build.playwright || t.node?.version !== build.node ||
      !hex(t.chromium?.sha256, 64) || !hex(t.playwright?.sha512, 128))
    throw new HostPinMismatch('config/tool-pins.json does not match the signed build inputs');
  const chromiumDir = join(hostPaths.tools, 'chromium', t.chromium.sha256), playwrightDir = join(hostPaths.tools, 'playwright', t.playwright.sha512);
  if (!exists(chromiumDir + '/chrome-headless-shell-linux64/chrome-headless-shell')) throw mismatch('Chromium', chromiumDir, undefined);
  if (!exists(playwrightDir + '/package/index.mjs')) throw mismatch('Playwright', playwrightDir, undefined);
  if (nodeVersion !== build.node) throw mismatch('Node ' + hostPaths.node, build.node, nodeVersion);
  if (!chromiumVersion?.endsWith(' ' + build.chromium)) throw mismatch('Chromium version', build.chromium, chromiumVersion);
  if (playwrightVersion !== build.playwright) throw mismatch('Playwright version', build.playwright, playwrightVersion);
  return { chromiumDir, playwrightDir: playwrightDir + '/package' };
}

// The updater records every cached tool payload in `<dir>/.fleet-checksums` (go/update/harnesses.go, harnessChecksums):
// `<sha256> <octal perm> "<path>"` per file, `link "<target>" "<path>"` per symlink, in walk order. Recompute it the same
// way: any changed, added or removed file, mode or link differs from what the updater verified at install.
export function treeChecksums(dir, read = readFileSync) {
  const lines = [];
  const walk = (path, rel) => {
    for (const name of readdirSync(path).sort((a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)))) {
      const full = join(path, name), at = rel ? rel + '/' + name : name, info = lstatSync(full);
      if (info.isDirectory()) walk(full, at);
      else if (at === '.fleet-checksums' || (!rel && name === '.fleet-checksums')) continue;
      else if (info.isSymbolicLink()) lines.push(`link ${JSON.stringify(readlinkSync(full))} ${JSON.stringify(at)}\n`);
      else if (info.isFile()) lines.push(`${sha256(read(full))} ${(info.mode & 0o777).toString(8)} ${JSON.stringify(at)}\n`);
      else throw new HostPinMismatch(`${full} is not a regular file`);
    }
  };
  walk(dir, '');
  return lines.join('');
}

// The first line in which the installed tree differs from what the updater recorded, or undefined.
export function firstChecksumDifference(recorded, actual) {
  const a = recorded.split('\n'), b = actual.split('\n');
  for (let i = 0; i < Math.max(a.length, b.length); i++) if (a[i] !== b[i]) return (a[i] || b[i] || '').replace(/^\S+ \S+ /, '').slice(0, 120);
  return undefined;
}

// The recorded sha256 of one file of a tool payload.
export const recordedSha = (recorded, rel) => recorded.split('\n').map(l => l.match(/^([0-9a-f]{64}) [0-7]+ (".*")$/)).find(m => m && JSON.parse(m[2]) === rel)?.[1];

const run = promisify(execFile);
const out = async (file, args) => (await run(file, args, { env: {}, timeout: 10_000 })).stdout.trim();

// Real-host observations for the checks above; tests pass their own.
export const hostObservations = {
  // Cached ten minutes per directory: the payloads are read-only and root-owned, and the full hash reads about 200 MiB.
  recorded: dir => readFileSync(dir + '/.fleet-checksums', 'utf8'),
  tree: (() => {
    const seen = new Map();
    return dir => {
      const hit = seen.get(dir);
      if (hit && Date.now() - hit.at < 600_000) return hit.value;
      const value = treeChecksums(dir);
      seen.set(dir, { at: Date.now(), value });
      return value;
    };
  })(),
  fileSha: path => sha256(readFileSync(path)),
  exists: path => { try { return lstatSync(path).isFile(); } catch { return false; } },
  nodeVersion: async () => (await out(hostPaths.node, ['--version'])).replace(/^v/, ''),
  chromiumVersion: dir => out(dir + '/chrome-headless-shell-linux64/chrome-headless-shell', ['--version']),
  playwrightVersion: dir => JSON.parse(readFileSync(dir + '/package/package.json', 'utf8')).version,
  fontVersion: name => { try { return execFileSync('/usr/bin/dpkg-query', ['-W', '-f=${Version}', name], { env: {}, encoding: 'utf8' }).trim(); } catch { return undefined; } },
};

// Full pin check of one host: tools, then the toolchain lock, then the fonts. Throws HostPinMismatch with the difference.
export async function verifyHost({ build, toolPins, fontPins, runtime, scripts, observe = hostObservations }) {
  const t = toolPins?.targets?.['linux-amd64'];
  const dirs = t && hex(t.chromium?.sha256, 64) && hex(t.playwright?.sha512, 128)
    ? { chromium: join(hostPaths.tools, 'chromium', t.chromium.sha256), playwright: join(hostPaths.tools, 'playwright', t.playwright.sha512) }
    : {};
  const found = { exists: observe.exists };
  // Payload integrity first: nothing from a tool directory is executed before its files match the updater's record.
  for (const [name, dir] of Object.entries(dirs)) {
    if (!observe.exists(dir + (name === 'chromium' ? '/chrome-headless-shell-linux64/chrome-headless-shell' : '/package/package.json'))) continue;
    let recorded;
    try { recorded = observe.recorded(dir); } catch { throw mismatch(`${name} payload checksums`, dir + '/.fleet-checksums', undefined); }
    const changed = firstChecksumDifference(recorded, await observe.tree(dir));
    if (changed !== undefined) throw new HostPinMismatch(`${name} payload differs from the updater's checksums at ${changed}`);
  }
  // The system Node must be byte-identical to the pinned release Node recorded by the updater.
  if (t?.node?.entry && hex(t.node.sha256, 64)) {
    const nodeDir = join(hostPaths.tools, 'node', t.node.sha256);
    let want;
    try { want = recordedSha(observe.recorded(nodeDir), t.node.entry); } catch { /* reported below */ }
    if (!want) throw mismatch('pinned Node payload checksums', nodeDir + '/.fleet-checksums', undefined);
    const have = observe.fileSha(hostPaths.node);
    if (have !== want) throw mismatch(`Node ${hostPaths.node} sha256`, want, have);
  }
  if (dirs.chromium && observe.exists(dirs.chromium + '/chrome-headless-shell-linux64/chrome-headless-shell')) found.chromiumVersion = await observe.chromiumVersion(dirs.chromium);
  if (dirs.playwright && observe.exists(dirs.playwright + '/package/package.json')) found.playwrightVersion = observe.playwrightVersion(dirs.playwright);
  found.nodeVersion = await observe.nodeVersion();
  const dirsOut = checkToolPins(build, toolPins, found);
  if (runtime?.lockSha256 !== build.files?.['pnpm-lock.yaml']?.split(':')[1])
    throw mismatch('toolchain lock sha256', build.files?.['pnpm-lock.yaml']?.split(':')[1], runtime?.lockSha256);
  const inventory = await (observe.fontInventory ?? (() => sandboxFontInventory(scripts)))();
  checkFonts(fontPins, { inventory: () => inventory, version: observe.fontVersion });
  return dirsOut;
}

// The pinned identity: stands in for the OCI image digest in the runtime evidence (same keys as every backend).
export const hostIdentity = (toolPins, build) => {
  const t = toolPins.targets['linux-amd64'];
  return sha256(JSON.stringify({ chromium: t.chromium.sha256, playwright: t.playwright.sha512, node: build.node }));
};
