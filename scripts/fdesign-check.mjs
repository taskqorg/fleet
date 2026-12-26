import { strict as assert } from 'node:assert';
import { createHash } from 'node:crypto';
import { readFileSync, realpathSync, statSync } from 'node:fs';
import { dirname, isAbsolute, relative, resolve } from 'node:path';

const commit = /^[a-f0-9]{40}$/;
const digest = /^[a-f0-9]{64}$/;
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');
const nonempty = value => typeof value === 'string' && value.trim().length > 0;
const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);

function checkedFile(document, file) {
  assert(nonempty(file?.path) && !isAbsolute(file.path), 'Expected a relative artifact path');
  assert(digest.test(file.sha256 ?? ''), `Missing SHA-256 for ${file.path}`);
  const root = realpathSync(dirname(document));
  const path = realpathSync(resolve(root, file.path));
  const outside = relative(root, path);
  assert(outside && outside !== '..' && !outside.startsWith('../') && !isAbsolute(outside),
    `Artifact escapes its bundle: ${file.path}`);
  assert(statSync(path).isFile(), `Artifact must be a regular file: ${file.path}`);
  const bytes = readFileSync(path);
  assert.equal(sha256(bytes), file.sha256, `Artifact changed: ${file.path}`);
  return bytes;
}

function readHandoff(path) {
  const bytes = readFileSync(path);
  const manifest = JSON.parse(bytes);
  assert.equal(manifest.version, 1, 'Unsupported handoff version');
  assert(commit.test(manifest.referenceHead ?? ''), 'Missing reference commit');
  assert(nonempty(manifest.components) && nonempty(manifest.coverage), 'Missing component version or fixture coverage');
  assert(Array.isArray(manifest.files) && Array.isArray(manifest.cases) && manifest.cases.length,
    'Missing handoff files or cases');
  const roles = new Set();
  for (const file of manifest.files) {
    assert(nonempty(file.role) && !roles.has(file.role), 'Missing or duplicate artifact role');
    checkedFile(path, file);
    roles.add(file.role);
  }
  for (const role of ['source', 'recipe', 'fixture']) assert(roles.has(role), `Missing ${role}`);
  const cases = new Set();
  for (const scenario of manifest.cases) {
    assert(nonempty(scenario.id) && !cases.has(scenario.id), 'Missing or duplicate case ID');
    cases.add(scenario.id);
    assert(typeof scenario.route === 'string' && /^\/(?!\/)/.test(scenario.route) &&
      ['dark', 'light'].includes(scenario.theme) && Number.isFinite(scenario.zoom) && scenario.zoom > 0 &&
      [scenario.viewport?.width, scenario.viewport?.height].every(n => Number.isInteger(n) && n > 0),
    `Missing capture environment for ${scenario.id}`);
    assert(scenario.required === undefined || typeof scenario.required === 'boolean', `Invalid required flag for ${scenario.id}`);
    assert(Array.isArray(scenario.steps) && scenario.steps.length, `Missing steps for ${scenario.id}`);
    for (const step of scenario.steps) {
      assert(nonempty(step.action) && nonempty(step.object) && object(step.expect) && Object.keys(step.expect).length &&
        (step.frame === undefined || nonempty(step.frame)), `Incomplete step in ${scenario.id}`);
    }
  }
  assert(manifest.cases.some(scenario => scenario.required !== false), 'Missing required cases');
  return { manifest, handoffSha256: sha256(bytes) };
}

function compare({ manifest, handoffSha256 }, observation, head) {
  assert(commit.test(head ?? ''), 'Supply the exact candidate commit');
  const observed = JSON.parse(readFileSync(observation));
  assert.equal(observed.head, head, 'Observations are from another commit');
  assert.equal(observed.handoffSha256, handoffSha256, 'Observations used another handoff');
  assert(Array.isArray(observed.cases), 'Missing case observations');
  const cases = new Map();
  for (const scenario of observed.cases) {
    assert(nonempty(scenario.id) && !cases.has(scenario.id), 'Missing or duplicate observed case ID');
    cases.set(scenario.id, scenario);
  }
  const findings = [];
  const images = new Set();
  for (const expected of manifest.cases) {
    const actual = cases.get(expected.id);
    const required = expected.required !== false;
    const finding = (at, detail) => findings.push({ case: expected.id, required, at, detail });
    if (!actual || Object.hasOwn(actual, 'unavailable')) {
      finding('case', nonempty(actual?.unavailable) ? actual.unavailable : 'Missing observation');
      continue;
    }
    for (const key of ['route', 'viewport', 'theme', 'zoom']) {
      try {
        assert.deepEqual(actual[key], expected[key]);
      } catch {
        finding(key, 'Capture environment differs or is missing');
      }
    }
    if (!Array.isArray(actual.steps) || actual.steps.length !== expected.steps.length) {
      finding('steps', 'Observed sequence differs or is incomplete');
      continue;
    }
    expected.steps.forEach((step, index) => {
      const got = actual.steps[index];
      const at = `step ${index + 1} (${step.action}, ${step.object})`;
      if (got?.action !== step.action || got.object !== step.object) {
        finding(at, 'Action or object differs');
        return;
      }
      for (const [key, value] of Object.entries(step.expect)) {
        if (!object(got.values) || !Object.hasOwn(got.values, key)) {
          finding(`${at} / ${key}`, 'Missing observed value');
          continue;
        }
        try {
          assert.deepEqual(got.values[key], value);
        } catch {
          finding(`${at} / ${key}`, 'Observed value differs');
        }
      }
      if (step.frame !== undefined) {
        try {
          assert.equal(got.frame?.caption, step.frame, 'Frame caption differs or is missing');
          const bytes = checkedFile(observation, got.frame);
          assert(bytes.subarray(0, 8).equals(Buffer.from('89504e470d0a1a0a', 'hex')), 'Expected an original PNG');
          assert(!images.has(got.frame.sha256), 'Duplicate selected frame');
          images.add(got.frame.sha256);
        } catch (error) {
          finding(at, `Frame: ${error.message}`);
        }
      }
    });
  }
  return { head, referenceHead: manifest.referenceHead, handoffSha256, ok: !findings.some(f => f.required), findings };
}

try {
  const [command, handoff, reference, candidate, expectedDigest, head] = process.argv.slice(2);
  assert(handoff && (command === 'handoff' || command === 'compare'),
    'Usage: fdesign-check.mjs handoff MANIFEST | compare MANIFEST REFERENCE CANDIDATE RETAINED_SHA256 HEAD');
  const bundle = readHandoff(handoff);
  let report = { ok: true, handoffSha256: bundle.handoffSha256 };
  if (command === 'compare') {
    assert.equal(bundle.handoffSha256, expectedDigest, 'Handoff differs from the retained manifest');
    const baseline = compare(bundle, reference, bundle.manifest.referenceHead);
    const implementation = compare(bundle, candidate, head);
    report = { ...report, ok: baseline.ok && implementation.ok, baseline, implementation };
  }
  console.log(JSON.stringify(report, null, 2));
  if (!report.ok) process.exitCode = 1;
} catch (error) {
  console.log(JSON.stringify({ ok: false, error: error.message }));
  process.exitCode = 1;
}
