// Re-pin the protected design-verifier VM to one signed Fleet release. Computes every hash itself.
//   node repin.mjs [--check] --stage DIR --golden FILE --bios FILE --client-uid N --public-key HEX --base-artifact ID [paths]
// DIR is the updater's retained stage of the release (<state>/renderer/<archive sha>/): release.json, SHA256SUMS,
// SHA256SUMS.sig, the signed archive and the staged components. The signature is checked before anything is read.
// Write mode replaces the five files atomically, the coordinator's installation file last; --check writes nothing
// and exits 1 when any installed file differs from what this release needs.
import { createHash, createPublicKey, verify } from 'node:crypto';
import { closeSync, existsSync, openSync, readFileSync, readSync, renameSync, writeFileSync, mkdirSync } from 'node:fs';
import { dirname, join } from 'node:path';

// The public key the native updater verifies releases with (deploy/design-verifier/README.md).
export const RELEASE_KEY = `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAeT+0MVUmjUvvItJGhR3rUqW5PBzvE8QbD9Uq/wjAHlQ=
-----END PUBLIC KEY-----
`;
const sha = bytes => createHash('sha256').update(bytes).digest('hex');
const hex = (v, n) => typeof v === 'string' && new RegExp(`^[a-f0-9]{${n}}$`).test(v);
// Streamed: a golden may be several GiB, beyond what readFileSync accepts.
function fileSha(path) {
  const hash = createHash('sha256'), buffer = Buffer.allocUnsafe(1 << 20), fd = openSync(path, 'r');
  try { for (let n; (n = readSync(fd, buffer, 0, buffer.length, null)) > 0;) hash.update(buffer.subarray(0, n)); }
  finally { closeSync(fd); }
  return hash.digest('hex');
}

export function verifyStage(dir, key = RELEASE_KEY) {
  const sums = readFileSync(join(dir, 'SHA256SUMS'));
  if (!verify(null, sums, createPublicKey(key), readFileSync(join(dir, 'SHA256SUMS.sig'))))
    throw new Error('SHA256SUMS signature does not verify');
  const release = JSON.parse(readFileSync(join(dir, 'release.json'), 'utf8'));
  if (!/^[0-9]+\.[0-9]+\.[0-9]+$/.test(release.version) || !hex(release.commit, 40) || release.target !== 'linux-amd64')
    throw new Error('release.json is not a linux-amd64 release');
  const name = `fleet-${release.version}-linux-amd64.tgz`;
  const line = sums.toString().split('\n').map(l => l.split(/\s+/)).find(([, file]) => file === name);
  if (!line || !hex(line[0], 64)) throw new Error(`${name} is not in the signed sums`);
  const archiveSha = fileSha(join(dir, name));
  if (archiveSha !== line[0]) throw new Error('archive differs from the signed sums');
  return { release: { version: release.version, commit: release.commit, target: release.target }, archiveSha };
}

const runtimeKeys = ['chromium', 'fontSha256', 'imageSha256', 'lockSha256', 'node', 'playwright'];
const json = value => Buffer.from(JSON.stringify(value) + '\n');

// Pure: measured facts in, the five protected files out (name -> bytes).
export function computePin(m) {
  const runtime = JSON.parse(m.runtimeBytes);
  if (Object.keys(runtime).sort().join() !== runtimeKeys.join()) throw new Error('runtime.json has unexpected fields');
  for (const k of ['goldenSha', 'biosSha', 'workerSha', 'probeSha', 'archiveSha'])
    if (!hex(m[k], 64)) throw new Error(`${k} is not a SHA-256`);
  if (!hex(m.publicKey, 64) || !Number.isInteger(m.clientUid) || m.clientUid <= 0) throw new Error('invalid capture client');
  // The verifier rejects a config whose runtime differs from the release's build pins (vm-backend.mjs).
  if (m.build && (m.build.files?.['pnpm-lock.yaml']?.split(':')[1] !== runtime.lockSha256 ||
      ['node', 'chromium', 'playwright'].some(k => m.build[k] !== runtime[k])))
    throw new Error('the installed renderer runtime does not match this release\'s build pins; reinstall the renderer first');
  const { version, commit, target } = m.release;
  const launch = json({ version: 1, goldenSha256: m.goldenSha, biosSha256: m.biosSha, releaseSha256: m.archiveSha,
    guestWorkerSha256: m.workerSha, runtimeSha256: sha(m.runtimeBytes), releaseCommit: commit });
  const launchSha = sha(launch);
  const producer = { commit, version, target };
  return {
    'launch.json': launch,
    'image.env': Buffer.from(`IMAGE_SHA256=${m.goldenSha}\nRELEASE_SHA256=${m.archiveSha}\nPROBE_SHA256=${m.probeSha}\n`),
    'capture.json': json({ version: 1, host: 'pds18-native', clientUid: m.clientUid, publicKey: m.publicKey,
      launchSha256: launchSha, producer, runtime }),
    'vm-backend.json': json({ version: 1, releaseCommit: commit, runtime, launchManifest: launch.toString() }),
    'capture-installation.json': json({ host: 'pds18-native', baseArtifact: m.baseArtifact, producer, runtime, launchSha256: launchSha }),
  };
}

export function measure(a) {
  const { release, archiveSha } = verifyStage(a.stage, a.key ? readFileSync(a.key, 'utf8') : RELEASE_KEY);
  return { release, archiveSha, goldenSha: fileSha(a.golden), biosSha: fileSha(a.bios),
    workerSha: fileSha(join(a.stage, 'vm-guest-worker.mjs')),
    // ponytail: the stock probe is the staged readiness helper; change here if the broker pins another file.
    probeSha: fileSha(join(a.stage, 'vm-readiness.py')),
    runtimeBytes: readFileSync(a.runtime), clientUid: Number(a.clientUid), publicKey: a.publicKey, baseArtifact: a.baseArtifact,
    build: a.buildPins ? JSON.parse(readFileSync(a.buildPins, 'utf8')) : undefined };
}

export function targets(a) {
  return { 'launch.json': join(a.bin, 'launch.json'), 'capture.json': join(a.bin, 'capture.json'),
    'image.env': join(a.render, 'image.env'), 'vm-backend.json': join(a.verifier, 'vm-backend.json'),
    'capture-installation.json': join(a.render, 'capture-installation.json') };
}
const writeOrder = ['launch.json', 'capture.json', 'image.env', 'vm-backend.json', 'capture-installation.json'];

export function drift(files, paths) {
  return writeOrder.filter(n => !existsSync(paths[n]) || !readFileSync(paths[n]).equals(files[n]));
}

export function install(files, paths) {
  for (const name of writeOrder) {
    mkdirSync(dirname(paths[name]), { recursive: true });
    const tmp = `${paths[name]}.new`;
    writeFileSync(tmp, files[name], { mode: 0o644 });
    renameSync(tmp, paths[name]);
  }
}

export function parseArgs(argv) {
  const a = { bin: '/opt/fleet-render-vm/bin', render: '/etc/fleet-render-vm', verifier: '/etc/fleet-design-verifier',
    runtime: '/opt/fleet-design-renderer/rootfs/opt/fleet-design-runtime/runtime.json', check: false };
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === '--check') { a.check = true; continue; }
    const key = argv[i].replace(/^--/, '').replace(/-([a-z])/g, (_, c) => c.toUpperCase());
    if (!argv[i].startsWith('--') || argv[i + 1] === undefined) throw new Error(`bad argument ${argv[i]}`);
    a[key] = argv[++i];
  }
  for (const k of ['stage', 'golden', 'bios', 'clientUid', 'publicKey', 'baseArtifact'])
    if (!a[k]) throw new Error(`--${k.replace(/[A-Z]/g, c => '-' + c.toLowerCase())} is required`);
  return a;
}

if (import.meta.url === `file://${process.argv[1]}`) {
  try {
    if (process.argv[2] === '--verify') { // repin.sh --verify DIR: signature and archive check only
      const { release } = verifyStage(process.argv[3], process.argv[4] ? readFileSync(process.argv[4], 'utf8') : RELEASE_KEY);
      console.log(release.version);
      process.exit(0);
    }
    const a = parseArgs(process.argv.slice(2));
    const files = computePin(measure(a));
    const paths = targets(a);
    const stale = drift(files, paths);
    if (a.check) {
      if (stale.length) { console.error(`pin differs from release ${JSON.parse(files['capture-installation.json']).producer.version}: ${stale.join(', ')}`); process.exit(1); }
      console.log('pin is current');
    } else {
      install(files, paths);
      console.log(`pinned ${JSON.parse(files['capture-installation.json']).producer.version}: ${stale.length ? stale.join(', ') : 'nothing changed'}`);
    }
  } catch (error) { console.error(error.message); process.exit(2); }
}
