import { spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { lstatSync, readFileSync, realpathSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { captureMatrix } from '../../packages/ui/scripts/capture-scene.mjs';
import { designCheckDigest } from '../../packages/ui/scripts/design-github-checks.mjs';
import { sourcePath } from './git.mjs';
import { proseApp, renderedApp } from '../../packages/ui/scripts/design-impact.mjs';
import { DesignBlocked, ImpactUnmapped, RendererBusy, RendererUnavailable, VerificationWait } from './provider.mjs';
import { imageScenarioOK, isImageFlow, resolveImages, validateImages } from './worker/image-journey.mjs';
import { hostBwrapArgs, hostIdentity, hostPaths, HostPinMismatch, trustedBwrap, verifyHost } from './host-backend.mjs';
import { historyCaseOK, isHistoryCase } from './designer-fixture.mjs';
import { imageEvidence } from './designer-replay.mjs';

import { dependencyWire } from './worker/dependencies.mjs';

const releaseDir = fileURLToPath(new URL('./', import.meta.url));
const legacyPolicyFile = '/etc/fleet-design-verifier/parity.json';
const imagePolicyFile = '/etc/fleet-design-verifier/parity-v2.json';
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');
const digest = value => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value);
const fingerprint = value => value === null || typeof value === 'string' && /^100(?:644|755):[a-f0-9]{64}$/.test(value);
// Fixed clock of the reviewed route fixtures (scripts/app-originals-fixture.ts), used when a policy case sets none.
export const unsealedClock = Date.parse('2026-11-01T00:00:00Z') + 60_000;
const scopeKey = value => typeof value === 'string' && /^[a-z0-9/-]+:[a-z0-9-]+$/.test(value);
const renderedSource = /^(?:app\/src\/|packages\/(?:ui|view-url)\/|docs\/design-system\/)/;
const conversationRoute = /^\/(?:conversations|home)\/[^/?]+/;
const botRoute = /^\/library\/bots\/[^/?]+/;
const appRoute = path => typeof path === 'string' && /^\/(?:home|live|history|conversations|projects|lab|library|system)(?:[/?]|$)/.test(path) &&
  !/[\\#\x00-\x20]/.test(path) && path === new URL(path, 'https://fleet-parity.invalid').href.slice('https://fleet-parity.invalid'.length);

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

function scenarioOK(key, s) {
  if (!s || !digest(s.recipe) || !digest(s.sourceSha256) || !appRoute(s.start) || !appRoute(s.target) ||
      !Array.isArray(s.responses) || !s.responses.length ||
      s.responses.some(f => !/^[a-z_]{1,60}$/.test(f?.op ?? '') || !Object.hasOwn(f, 'request') || !Object.hasOwn(f, 'reply')) ||
      !s.responses.some(f => f.required === true) ||
      s.forbiddenOps !== undefined && (!Array.isArray(s.forbiddenOps) || s.forbiddenOps.some(op => !/^[a-z_]{1,60}$/.test(op)))) return false;
  if (isHistoryCase(key, s)) return historyCaseOK(key, s);
  if (isImageFlow(s.flow)) return imageScenarioOK(s);
  if (typeof s.landmark !== 'string' || !s.landmark) return false;
  switch (s.flow) {
    case 'bot':
    case 'back':
      return botRoute.test(s.start) && (conversationRoute.test(s.target) || botRoute.test(s.target)) &&
        (s.flow !== 'back' || typeof s.backLandmark === 'string' && !!s.backLandmark);
    case 'direct':
    case 'standalone':
      return conversationRoute.test(s.start) && conversationRoute.test(s.target);
    case 'open':
      return s.start === s.target;
    default:
      return false;
  }
}

function readPolicy(read) {
  try { return { raw: read(imagePolicyFile, 1024 * 1024), expectedVersion: 2 }; }
  catch (err) { if (err.code !== 'ENOENT') throw err; }
  return { raw: read(legacyPolicyFile, 1024 * 1024), expectedVersion: 1 };
}

export function loadPolicy(read = readTrusted) {
  const { raw, expectedVersion } = readPolicy(read);
  const { version, paths, cases, images = {} } = JSON.parse(raw);
  if (version !== expectedVersion || !Array.isArray(paths) || !cases || Array.isArray(cases) || typeof cases !== 'object' ||
      Object.entries(cases).some(([key, scenario]) => !scopeKey(key) || !scenarioOK(key, scenario) ||
        version === 1 && isImageFlow(scenario.flow)))
    throw new Error('Invalid protected app route policy');
  validateImages(images);
  for (const scenario of Object.values(cases)) if (isImageFlow(scenario.flow)) resolveImages(scenario, images);
  const mapping = new Map();
  for (const row of paths) {
    if (!sourcePath(row?.path) || !fingerprint(row.before) || !fingerprint(row.after) || row.before === row.after ||
        !Array.isArray(row.cases) || row.cases.some(key => !Object.hasOwn(cases, key)) ||
        typeof row.reason !== 'string' || !row.reason.trim())
      throw new Error('Invalid protected impact path');
    const key = JSON.stringify([row.path, row.before, row.after]);
    if (mapping.has(key)) throw new Error('Duplicate protected impact path');
    mapping.set(key, row);
  }
  return { hash: sha256(raw), mapping, cases, images };
}

// The policy case a selected original is compared through. An unsealed owner selection carries no hand-written recipe:
// Fleet derives it per task from the selected pictures and the case takes it (and the selection's source hash) by code,
// so the policy's own recipe and sourceSha256 are placeholders. Sealed selections must equal the policy values.
export function selectedCase(policy, key, entry) {
  const { original, sourceSha256, recipe } = entry;
  let s = policy.cases[key];
  if (s && entry.admission.found.selection?.kind === 'unsealed') {
    const { clock = unsealedClock, ...rest } = s;
    if (Number.isSafeInteger(clock)) {
      s = { ...rest, recipe: original.recipe, sourceSha256 };
      entry.recipe = { ...recipe, clock };
    }
  }
  if (!s || s.recipe !== original.recipe || s.sourceSha256 !== sourceSha256 ||
      entry.recipe.timeZone !== 'UTC' || entry.recipe.locale !== 'en-US' || !Number.isSafeInteger(entry.recipe.clock))
    throw new DesignBlocked('No protected normal-route fixture matches the selected recipe for ' + key);
  return s;
}

export function collectLocalWorker(child, { job, bytes, max, timeout, signal, onUnconfirmed, cleanupTimeout = 3000 }) {
  return new Promise((accept, reject) => {
    let failure, cleanupTimer, startError;
    const clear = () => {
      clearTimeout(timer);
      clearTimeout(cleanupTimer);
      signal?.removeEventListener('abort', abort);
    };
    const kill = reason => {
      if (failure) return;
      failure = reason;
      cleanupTimer = setTimeout(() => {
        clear();
        child.stdin.destroy();
        child.stdout.destroy();
        child.stderr?.destroy();
        child.unref();
        reject(new VerificationWait('Isolated ' + job + ' cleanup unconfirmed', 'worker-cleanup:' + job,
          new Error(failure + (diagnostic ? ': ' + diagnostic : ''))));
        onUnconfirmed?.();
      }, cleanupTimeout);
      try { child.kill('SIGKILL'); } catch { /* The cleanup deadline still applies. */ }
    };
    const abort = () => kill('stopped');
    const timer = setTimeout(() => kill('watchdog expired'), timeout);
    const chunks = [];
    let size = 0, diagnostic = '';
    // Keep a bounded tail of stderr only as the failure cause; it never reaches a result or a check.
    child.stderr?.on('data', chunk => { diagnostic = (diagnostic + chunk).slice(-300); });
    child.stdin.on('error', () => {}); // Subprocess exit supplies the diagnostic.
    child.stdout.on('data', chunk => {
      size += chunk.length;
      if (size > max) kill('output exceeded its limit');
      else chunks.push(chunk);
    });
    child.on('error', error => { startError = error; kill('could not start'); });
    child.on('close', (code) => {
      clear();
      if (!failure && code === 0) return accept(Buffer.concat(chunks));
      if (!failure && job === 'build' && code === 42) return reject(new DesignBlocked('A selected dependency fingerprint differs in the isolated toolchain'));
      if (!failure && job === 'build' && code === 43) return reject(new DesignBlocked('The isolated production build or its output was invalid'));
      reject(new VerificationWait('Isolated ' + job + ' ' + (failure ?? 'exited with status ' + code), 'worker-exit:' + job,
        startError ?? (diagnostic ? new Error(diagnostic) : undefined)));
    });
    signal?.addEventListener('abort', abort, { once: true });
    if (signal?.aborted) abort();
    child.stdin.end(bytes);
  });
}

// Host backend: bwrap over the host filesystem with the release-pinned Node, Chromium and Playwright.
// Every job re-checks the pins and the pinned font list first and refuses loudly when anything differs.
function hostRuntime(build, signal, onUnconfirmed, observe) {
  const scripts = trustedPath(resolve(releaseDir, 'worker'), false);
  const compareFile = trustedPath(resolve(releaseDir, 'compare-png'), true);
  const toolPins = JSON.parse(readTrusted(resolve(releaseDir, '../../config/tool-pins.json'), 65536));
  const fontPins = JSON.parse(readTrusted(resolve(releaseDir, 'host-fonts.json'), 8192));
  const toolchain = JSON.parse(readTrusted(hostPaths.toolchain + '/runtime.json', 8192));
  const runtime = { imageSha256: hostIdentity(toolPins, build), fontSha256: fontPins.inventorySha256, lockSha256: toolchain.lockSha256,
    node: build.node, chromium: build.chromium, playwright: build.playwright };
  const loadPayload = () => { try { return JSON.parse(readTrusted(resolve(releaseDir, 'host-payload.json'), 4 << 20)); }
    catch { throw new HostPinMismatch('the release host-payload.json is absent or unreadable'); } };
  const verify = () => verifyHost({ build, toolPins, fontPins, runtime, scripts, payload: loadPayload(), observe });
  const runtimeBytes = Buffer.from(JSON.stringify(runtime));
  return { runtime, runtimeSha256: sha256(runtimeBytes),
    async run(job, args, bytes, max, timeout) {
      const dirs = await verify();
      const params = hostBwrapArgs(job, { scripts, compareFile, nodeDir: dirs.nodeDir, chromiumDir: dirs.chromiumDir,
        playwrightDir: dirs.playwrightDir, toolchainDir: hostPaths.toolchain, args });
      const bwrap = trustedBwrap();
      if (signal?.aborted) throw new VerificationWait('Isolated worker stopped', 'worker-stopped');
      const child = spawn(bwrap, params, { env: {}, cwd: '/', stdio: ['pipe', 'pipe', 'pipe'] });
      return collectLocalWorker(child, { job, bytes, max, timeout, signal, onUnconfirmed });
    } };
}

// The designer's renderer: bwrap over the host, release pins checked per job.
export function designerRuntime() {
  const build = JSON.parse(readTrusted(resolve(releaseDir, 'build-inputs.json'), 8192));
  return { build, ...hostRuntime(build) };
}

export async function measureImpact(event, paths, git, evidence, read = readTrusted) {
  let policy;
  // Prose needs no policy: with no policy file it is nonvisual.
  if (paths.every(proseApp)) {
    try { readPolicy(read); }
    catch (err) { if (err.code === 'ENOENT') return { ...event, paths: Object.fromEntries(paths.map(path => [path, []])) }; }
  }
  try { policy = loadPolicy(read); }
  catch (err) {
    if (err.code === 'ENOENT') throw new VerificationWait('Protected normal-route impact policy is absent for ' + paths[0], 'impact-policy-absent:' + paths[0]);
    throw new VerificationWait('The protected route policy could not be loaded', 'impact-policy-unreadable');
  }
  evidence.policy = policy.hash;
  const base = await git.diffBase(event);
  const pathsToCases = Object.create(null);
  const unmapped = [];
  const measured = evidence.impact = [];
  for (const path of paths) {
    const before = await git.fingerprint(base, path), after = await git.fingerprint(event.head, path);
    const row = policy.mapping.get(JSON.stringify([path, before, after]));
    if (!row && proseApp(path)) { pathsToCases[path] = []; measured.push({ path, before, after, cases: [], reason: 'prose' }); continue; }
    if (!row) unmapped.push(path);
    measured.push({ path, before, after, ...(row && { cases: row.cases, reason: row.reason }) });
    if (row) {
      if (row.cases.length && !renderedSource.test(path) && !renderedApp(path))
        throw new DesignBlocked('The normal app fixture does not execute this visual input: ' + path);
      pathsToCases[path] = row.cases;
    }
  }
  if (unmapped.length) throw new ImpactUnmapped('Protected impact has no matching content mapping for ' + unmapped.join(', '), 'impact-unmapped:' + unmapped[0]);
  return { ...event, paths: pathsToCases, policy };
}

// Failure table: a failed isolated-renderer job (probe, render, compare) is a renderer outage and concludes
// action_required. Build, Fleet, Git and input failures, busy, blocked and stopped runs keep their own handling.
// A malformed renderer reply is a renderer failure, never a pending check.
export const rendererReply = (text, valid) => {
  let value;
  try { value = JSON.parse(text); } catch { throw new RendererUnavailable('Isolated renderer returned an unreadable reply', 'renderer-reply-unreadable'); }
  if (!valid(value)) throw new RendererUnavailable('Isolated renderer returned an incomplete reply', 'renderer-reply-incomplete');
  return value;
};

const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);
const strings = value => Array.isArray(value) && value.every(item => typeof item === 'string');
// The exact worker reply shapes: a blocked frame with its route evidence, or observed routes with a PNG.
// An image flow's unblocked frame carries the exact journey observation for that flow; other flows carry none.
export const renderedFrame = (frame, flow) => object(frame) && (frame.blocked !== undefined
  ? object(frame.blocked) && strings(frame.blocked.observed)
  : strings(frame.observed) && typeof frame.png === 'string' && frame.png !== '' &&
    (isImageFlow(flow) ? imageEvidence(flow, frame.imageJourney) : frame.imageJourney === undefined));
const whole = value => Number.isSafeInteger(value) && value >= 0;
export const comparison = reply => object(reply) && whole(reply.differingPixels) &&
  (reply.differingPixels === 0 ? reply.bounds === undefined
    : object(reply.bounds) && ['X', 'Y', 'Width', 'Height'].every(key => whole(reply.bounds[key])));

export const policyIsCurrent = hash => sha256(readPolicy(readTrusted).raw) === hash;

export function rendererJobs(run, signal) {
  return async (job, ...rest) => {
    try { return await run(job, ...rest); }
    catch (error) {
      if (job === 'build' || error instanceof RendererBusy || error instanceof DesignBlocked || signal?.aborted) throw error;
      throw new RendererUnavailable(error?.message ?? 'renderer job failed', { key: 'renderer-job-failed', cause: error });
    }
  };
}

export function parityRunner({ signal, onUnconfirmed, observe } = {}) {
  const build = JSON.parse(readTrusted(resolve(releaseDir, 'build-inputs.json'), 8192));
  const host = hostRuntime(build, signal, onUnconfirmed, observe);
  const { runtime } = host;
  const run = rendererJobs(host.run, signal);
  return {
    async probe() {
      const result = await run('render', ['--probe'], undefined, 1024, 25_000);
      const probe = JSON.parse(result);
      if (probe.chromium !== runtime.chromium || probe.node !== runtime.node)
        throw new VerificationWait('Isolated Chromium or Node did not match the release pin', 'runtime-pin');
      return runtime;
    },
    policyIsCurrent,
    impact: measureImpact,
    async measure(event, git, policy, selected, evidence, readOriginal) {
      for (const [path, expected] of Object.entries(build.files)) {
        if (await git.fingerprint(event.head, path) !== expected)
          throw new DesignBlocked('The candidate changed a signed build input: ' + path);
      }
      const scenarios = [...selected].map(([key, entry]) => {
        const s = selectedCase(policy, key, entry);
        return isImageFlow(s.flow) ? { ...s, ...resolveImages(s, policy.images) } : s;
      });
      const flows = new Set(scenarios.map(s => s.flow));
      if (['bot', 'back'].some(flow => flows.has(flow)) &&
          ['bot', 'standalone', 'back'].some(flow => !flows.has(flow)))
        throw new DesignBlocked('The bot journey requires click, standalone direct entry and Back cases');
      const tree = await git.measureInputs(event.head, [...selected.values()].map(s => s.recipe));
      evidence.treeInputs = tree;
      if (tree.some(item => item.changed.length)) throw new DesignBlocked('The candidate differs from selected recipe inputs');
      let dependencies;
      try { dependencies = dependencyWire(tree.flatMap(item => item.dependencies)); }
      catch (error) { throw new DesignBlocked(error.message); }
      const archive = await git.archive(event.head, build.files);
      evidence.archiveSha256 = sha256(archive);
      const artifacts = await run('build', [dependencies], archive, 24 * 1024 * 1024, 60_000);
      const app = JSON.parse(artifacts);
      evidence.appSha256 = sha256(artifacts);
      evidence.runtime = runtime;
      evidence.rendered = [];
      const parity = [];
      for (const [index, [key, { admission, member, original, recipe }]] of [...selected].entries()) {
        const scenario = scenarios[index];
        const rendered = rendererReply(await run('render', [], JSON.stringify({
          files: app.files, main: app.main, scenario, matrix: captureMatrix, clock: recipe.clock,
        }), 32 * 1024 * 1024, 65_000), reply => reply?.chromium === runtime.chromium && Array.isArray(reply.frames) &&
          reply.frames.length === captureMatrix.length && reply.frames.every(frame => renderedFrame(frame, scenario.flow)));
        const measured = { scopeKey: key, recipe: original.recipe, recipeSha256: recipe.sha256, flow: scenario.flow,
          selectedSourceSha256: admission.found.sourceSha256, decision: admission.review.digest, frames: [],
          selection: admission.found.selection ?? { kind: 'sealed', sha256: admission.review.digest, questionId: admission.review.questionId } };
        if (isImageFlow(scenario.flow)) {
          const { surface, entry, image, thumbnail } = scenario;
          measured.imageJourney = { surface, entry, imageSha256: image.sha256, ...(thumbnail && { thumbnailSha256: thumbnail.sha256 }) };
        }
        evidence.rendered.push(measured);
        for (const [i, { viewport, theme, width, height }] of captureMatrix.entries()) {
          const frame = rendered.frames[i];
          const selectedFrame = original.frames[i];
          const cell = { viewport, theme, width, height, originalSha256: selectedFrame.sha256, routes: frame.observed };
          measured.frames.push(cell);
          if (frame.blocked) {
            cell.routeFailure = frame.blocked;
            continue;
          }
          if (frame.imageJourney) cell.imageJourney = frame.imageJourney;
          const actual = Buffer.from(frame.png, 'base64');
          cell.actualSha256 = sha256(actual);
          const bytes = await readOriginal(member, admission, selectedFrame);
          const { differingPixels, bounds } = rendererReply(await run('compare', [], JSON.stringify({ width, height,
            original: bytes.toString('base64'), actual: frame.png }), 1024, 10_000), comparison);
          if (!Number.isSafeInteger(differingPixels) || differingPixels < 0 || differingPixels > width * height)
            throw new RendererUnavailable('Isolated image comparison did not return a valid pixel count', 'renderer-pixel-count');
          cell.differingPixels = differingPixels;
          if (bounds) cell.bounds = bounds;
        }
        parity.push({ scopeKey: key, recipe: original.recipe, receipt: designCheckDigest({
          candidate: event, policy: policy.hash, archive: evidence.archiveSha256, app: evidence.appSha256, runtime, measured,
        }), appMatches: measured.frames.every(frame => frame.differingPixels === 0),
        originalSha256: measured.frames.map(frame => frame.originalSha256) });
      }
      if (evidence.rendered.some(result => result.frames.some(frame => frame.routeFailure)))
        throw new DesignBlocked('A normal app route or required fixture request did not match the protected journey');
      if (evidence.rendered.some(result => result.frames.some(frame => frame.differingPixels !== 0)))
        throw new DesignBlocked('Normal app PNGs differ from the selected originals');
      return { ...event, cases: parity };
    },
  };
}
