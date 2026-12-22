// The runtime of design capture: every job runs in bwrap over the host with the release-pinned Node, Chromium and Playwright.
import { spawn } from 'node:child_process';
import { lstatSync, readFileSync, realpathSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { hostBwrapArgs, hostIdentity, hostPaths, HostPinMismatch, trustedBwrap, verifyHost } from './host-backend.mjs';

const releaseDir = fileURLToPath(new URL('./', import.meta.url));

function trustedPath(path, file) {
  if (realpathSync(path) !== path) throw new Error('The operator path is indirect');
  for (let p = path; p !== '/'; p = dirname(p)) {
    const info = lstatSync(p);
    if (info.uid !== 0 || (info.mode & 0o022) !== 0 || (p === path && file ? !info.isFile() : !info.isDirectory()))
      throw new Error('The operator path is writable or is not a regular file or directory');
  }
  return path;
}

export function readTrusted(path, max) {
  const info = lstatSync(path);
  if (!info.isFile()) throw new Error('The operator input is not a regular file');
  trustedPath(path, true);
  if (info.size > max) throw new Error('The operator input exceeds its size limit');
  return readFileSync(path);
}

function collectWorker(child, { job, bytes, max, timeout }) {
  return new Promise((accept, reject) => {
    let failure, cleanupTimer, cause;
    const clear = () => {
      clearTimeout(timer);
      clearTimeout(cleanupTimer);
    };
    const kill = reason => {
      if (failure) return;
      failure = reason;
      cleanupTimer = setTimeout(() => {
        clear();
        child.stdin.destroy();
        child.stdout.destroy();
        child.stderr.destroy();
        child.unref();
        reject(new Error('Isolated ' + job + ' cleanup unconfirmed', { cause: new Error(failure + (diagnostic ? ': ' + diagnostic : '')) }));
      }, 3000);
      try { child.kill('SIGKILL'); } catch { /* The cleanup deadline still applies. */ }
    };
    const timer = setTimeout(() => kill('watchdog expired'), timeout);
    const chunks = [];
    let size = 0, diagnostic = '';
    // Keep a bounded tail of stderr only as the failure cause; it never reaches a result.
    child.stderr.on('data', chunk => { diagnostic = (diagnostic + chunk).slice(-300); });
    child.stdin.on('error', () => {}); // Subprocess exit supplies the diagnostic.
    child.stdout.on('data', chunk => {
      size += chunk.length;
      if (size > max) kill('output exceeded its limit');
      else chunks.push(chunk);
    });
    child.on('error', error => { cause = error; kill('could not start'); });
    child.on('close', code => {
      clear();
      if (!failure && code === 0) return accept(Buffer.concat(chunks));
      if (!failure && job === 'build' && code === 42) return reject(new Error('A selected dependency fingerprint differs in the isolated toolchain'));
      if (!failure && job === 'build' && code === 43) return reject(new Error('The isolated production build or its output was invalid'));
      reject(new Error('Isolated ' + job + ' ' + (failure ?? 'exited with status ' + code),
        { cause: cause ?? (diagnostic ? new Error(diagnostic) : undefined) }));
    });
    child.stdin.end(bytes);
  });
}

// Every job re-checks the pins and the pinned font list first and refuses loudly when anything differs.
export function designerRuntime() {
  const build = JSON.parse(readTrusted(resolve(releaseDir, 'build-inputs.json'), 8192));
  const scripts = trustedPath(resolve(releaseDir, 'worker'), false);
  const compareFile = trustedPath(resolve(releaseDir, 'compare-png'), true);
  const toolPins = JSON.parse(readTrusted(resolve(releaseDir, '../../config/tool-pins.json'), 65536));
  const fontPins = JSON.parse(readTrusted(resolve(releaseDir, 'host-fonts.json'), 8192));
  const toolchain = JSON.parse(readTrusted(hostPaths.toolchain + '/runtime.json', 8192));
  const runtime = { imageSha256: hostIdentity(toolPins, build), fontSha256: fontPins.inventorySha256, lockSha256: toolchain.lockSha256,
    node: build.node, chromium: build.chromium, playwright: build.playwright };
  const loadPayload = () => { try { return JSON.parse(readTrusted(resolve(releaseDir, 'host-payload.json'), 4 << 20)); }
    catch { throw new HostPinMismatch('the release host-payload.json is absent or unreadable'); } };
  const verify = () => verifyHost({ build, toolPins, fontPins, runtime, scripts, payload: loadPayload() });
  return { build, runtime,
    async run(job, args, bytes, max, timeout) {
      const dirs = await verify();
      const params = hostBwrapArgs(job, { scripts, compareFile, nodeDir: dirs.nodeDir, chromiumDir: dirs.chromiumDir,
        playwrightDir: dirs.playwrightDir, toolchainDir: hostPaths.toolchain, args });
      const child = spawn(trustedBwrap(), params, { env: {}, cwd: '/', stdio: ['pipe', 'pipe', 'pipe'] });
      return collectWorker(child, { job, bytes, max, timeout });
    } };
}
