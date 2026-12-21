import { execFile, execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { lstatSync, readdirSync, readFileSync, readlinkSync, realpathSync } from 'node:fs';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { RendererUnavailable } from './provider.mjs';

// Host renderer backend: bwrap over the host filesystem, no VM and no container (tight.md D4).
// Chromium, Playwright and Node come from the release pins; the browser keeps its own sandbox.
export const hostPaths = {
  tools: '/opt/fleet-agent/releases/tools',
  node: '/usr/bin/node',
  toolchain: '/opt/fleet-design-host',
  // Every place fontconfig reads fonts or configuration from inside the sandbox.
  // The only host trees the sandbox binds, so the only places a font or its link target can be seen from inside.
  visible: ['/usr/', '/etc/fonts/', '/etc/ld.so.conf.d/'],
  fontRoots: ['/usr/share/fonts', '/usr/local/share/fonts', '/usr/share/fontconfig', '/etc/fonts'],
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
  else params.push('--ro-bind', toolchainDir + '/node_modules', inside + '/node_modules');
  return [...params, '--', node, '/trusted/' + job + '.mjs', ...args];
}

// Walk without following links. A regular file is hashed by content, a symlink by its target text, so a retargeted
// link or an added file anywhere under a font root changes the inventory. A missing root contributes nothing.
// A root reached through a symlink, or a link that leaves the bound trees or dangles, shows other fonts inside the
// sandbox than on the host: refuse it instead of hashing what the sandbox cannot see.
function fontEntries(dir, visible, out = []) {
  let real;
  try { real = realpathSync(dir); } catch (error) { if (error.code === 'ENOENT') return out; throw error; }
  if (real !== dir) throw new HostPinMismatch(`font root ${dir} is a symlink to ${real}; the sandbox does not see that target`);
  for (const name of readdirSync(dir)) {
    const path = join(dir, name), info = lstatSync(path);
    if (info.isDirectory()) fontEntries(path, visible, out);
    else if (info.isSymbolicLink()) {
      let target;
      try { target = realpathSync(path); } catch { throw new HostPinMismatch(`font link ${path} is dangling`); }
      if (!visible.some(prefix => target.startsWith(prefix))) throw new HostPinMismatch(`font link ${path} points to ${target}, outside the sandbox mounts`);
      out.push([path, true]);
    } else if (info.isFile()) out.push([path, false]);
  }
  return out;
}

// sha256 over "<sha256>  <path>\n" lines (regular file) or "link  <path> -> <target>\n" lines (symlink),
// in byte order of the path, over every font root.
export function fontInventory(roots = hostPaths.fontRoots, read = readFileSync, visible = hostPaths.visible) {
  const lines = roots.flatMap(root => fontEntries(root, visible)).sort(([a], [b]) => Buffer.compare(Buffer.from(a), Buffer.from(b)))
    .map(([path, link]) => link ? 'link  ' + path + ' -> ' + readlinkSync(path) + '\n' : sha256(read(path)) + '  ' + path + '\n');
  return sha256(lines.join(''));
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

const run = promisify(execFile);
const out = async (file, args) => (await run(file, args, { env: {}, timeout: 10_000 })).stdout.trim();

// Real-host observations for the checks above; tests pass their own.
export const hostObservations = {
  exists: path => { try { return lstatSync(path).isFile(); } catch { return false; } },
  nodeVersion: async () => (await out(hostPaths.node, ['--version'])).replace(/^v/, ''),
  chromiumVersion: dir => out(dir + '/chrome-headless-shell-linux64/chrome-headless-shell', ['--version']),
  playwrightVersion: dir => JSON.parse(readFileSync(dir + '/package/package.json', 'utf8')).version,
  fontVersion: name => { try { return execFileSync('/usr/bin/dpkg-query', ['-W', '-f=${Version}', name], { env: {}, encoding: 'utf8' }).trim(); } catch { return undefined; } },
};

// Full pin check of one host: tools, then the toolchain lock, then the fonts. Throws HostPinMismatch with the difference.
export async function verifyHost({ build, toolPins, fontPins, runtime, observe = hostObservations }) {
  const t = toolPins?.targets?.['linux-amd64'];
  const dirs = t && hex(t.chromium?.sha256, 64) && hex(t.playwright?.sha512, 128)
    ? { chromium: join(hostPaths.tools, 'chromium', t.chromium.sha256), playwright: join(hostPaths.tools, 'playwright', t.playwright.sha512) }
    : {};
  const found = { exists: observe.exists };
  if (dirs.chromium && observe.exists(dirs.chromium + '/chrome-headless-shell-linux64/chrome-headless-shell')) found.chromiumVersion = await observe.chromiumVersion(dirs.chromium);
  if (dirs.playwright && observe.exists(dirs.playwright + '/package/package.json')) found.playwrightVersion = observe.playwrightVersion(dirs.playwright);
  found.nodeVersion = await observe.nodeVersion();
  const dirsOut = checkToolPins(build, toolPins, found);
  if (runtime?.lockSha256 !== build.files?.['pnpm-lock.yaml']?.split(':')[1])
    throw mismatch('toolchain lock sha256', build.files?.['pnpm-lock.yaml']?.split(':')[1], runtime?.lockSha256);
  checkFonts(fontPins, { inventory: observe.fontInventory ?? (() => fontInventory()), version: observe.fontVersion });
  return dirsOut;
}

// The pinned identity: stands in for the OCI image digest in the runtime evidence (same keys as every backend).
export const hostIdentity = (toolPins, build) => {
  const t = toolPins.targets['linux-amd64'];
  return sha256(JSON.stringify({ chromium: t.chromium.sha256, playwright: t.playwright.sha512, node: build.node }));
};
