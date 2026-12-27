import { strict as assert } from 'node:assert';
import { createHash } from 'node:crypto';
import { readFileSync, realpathSync, statSync } from 'node:fs';
import { dirname, isAbsolute, relative, resolve } from 'node:path';
import { isDeepStrictEqual } from 'node:util';

const commit = /^[a-f0-9]{40}$/;
const digest = /^[a-f0-9]{64}$/;
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');
const nonempty = value => typeof value === 'string' && value.trim().length > 0;
const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);

function populated(value) {
  if (Array.isArray(value) || object(value)) return Object.values(value).some(populated);
  return nonempty(value) || typeof value === 'number' || typeof value === 'boolean';
}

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

function checkRequiredStates(requirements, cases) {
  assert(nonempty(requirements?.source) && Array.isArray(requirements.states) && requirements.states.length,
    'Required states need an approved source and a nonempty list');
  for (const state of requirements.states) {
    assert(nonempty(state?.case) && Number.isInteger(state.step) && state.step > 0 &&
      nonempty(state.action) && nonempty(state.object) && object(state.fields) && Object.keys(state.fields).length,
    'Incomplete required state');
    const at = `${state.case} / step ${state.step} (${state.action}, ${state.object})`;
    const scenario = cases.get(state.case);
    assert(scenario && scenario.required !== false, `Missing required case: ${at}`);
    const step = scenario.steps[state.step - 1];
    assert(step?.area && step.action === state.action && step.object === state.object,
      `Missing required paired step: ${at}`);
    for (const [field, kind] of Object.entries(state.fields)) {
      const location = `${at} / ${field}`;
      assert(['observed', 'empty', 'populated', 'nonzero'].includes(kind), `Unknown observation requirement: ${location}`);
      assert(Object.hasOwn(step.expect, field), `Missing required expectation: ${location}`);
      const value = step.expect[field];
      if (kind === 'empty') {
        assert(!populated(value), `Required expectation must be empty: ${location}`);
        continue;
      }
      assert(populated(value), `Required expectation is empty: ${location}`);
      if (kind === 'observed') continue;
      if (kind === 'nonzero') {
        assert(Number.isFinite(value) && value !== 0, `Required expectation must be a finite nonzero number: ${location}`);
      }
      assert(Object.hasOwn(step.dataSources, field), `Missing required fixture binding: ${location}`);
    }
  }
}

function readHandoff(path) {
  const bytes = readFileSync(path);
  const manifest = JSON.parse(bytes);
  assert([1, 2].includes(manifest.version), 'Unsupported handoff version');
  assert(manifest.managedReplay === undefined || manifest.managedReplay === true, 'Invalid managedReplay flag');
  assert(commit.test(manifest.referenceHead ?? ''), 'Missing reference commit');
  assert(nonempty(manifest.components) && nonempty(manifest.coverage), 'Missing component version or fixture coverage');
  assert(Array.isArray(manifest.files) && Array.isArray(manifest.cases) && manifest.cases.length,
    'Missing handoff files or cases');
  const roles = new Set();
  let requirements;
  for (const file of manifest.files) {
    assert(nonempty(file.role) && !roles.has(file.role), 'Missing or duplicate artifact role');
    const bytes = checkedFile(path, file);
    if (manifest.version === 2 && file.role === 'requirements') requirements = JSON.parse(bytes);
    roles.add(file.role);
  }
  for (const role of ['source', 'recipe', 'fixture']) assert(roles.has(role), `Missing ${role}`);
  if (manifest.version === 2) assert(roles.has('requirements'), 'Missing requirements');
  const areas = manifest.changedAreas ?? [];
  if (Object.hasOwn(manifest, 'changedAreas')) {
    assert(Array.isArray(manifest.changedAreas) && areas.length && areas.every(nonempty) &&
      new Set(areas).size === areas.length, 'Expected distinct changed areas');
  }
  const uncovered = new Set(areas);
  const cases = new Map();
  for (const scenario of manifest.cases) {
    assert(nonempty(scenario.id) && !cases.has(scenario.id), 'Missing or duplicate case ID');
    cases.set(scenario.id, scenario);
    assert(typeof scenario.route === 'string' && /^\/(?!\/)/.test(scenario.route) &&
      ['dark', 'light'].includes(scenario.theme) && Number.isFinite(scenario.zoom) && scenario.zoom > 0 &&
      [scenario.viewport?.width, scenario.viewport?.height].every(n => Number.isInteger(n) && n > 0),
    `Missing capture environment for ${scenario.id}`);
    if (manifest.managedReplay) assert(nonempty(scenario.timeZone), `Missing time zone for ${scenario.id}`);
    assert(scenario.required === undefined || typeof scenario.required === 'boolean', `Invalid required flag for ${scenario.id}`);
    assert(Array.isArray(scenario.steps) && scenario.steps.length, `Missing steps for ${scenario.id}`);
    for (const step of scenario.steps) {
      assert(nonempty(step.action) && nonempty(step.object) && object(step.expect) && Object.keys(step.expect).length &&
        (step.frame === undefined || nonempty(step.frame)), `Incomplete step in ${scenario.id}`);
      if (step.area === undefined && step.dataSources === undefined) continue;
      assert(areas.includes(step.area), `Unknown changed area in ${scenario.id}: ${step.area}`);
      assert(nonempty(step.frame) && typeof scenario.navOpen === 'boolean',
        `Missing frame caption or navigation state for ${step.area} in ${scenario.id}`);
      assert(object(step.dataSources), `Missing data sources for ${step.area} in ${scenario.id}`);
      for (const [key, source] of Object.entries(step.dataSources)) {
        assert(object(source) && [source.fixture, source.reference, source.candidate].every(nonempty) &&
          Object.hasOwn(step.expect, key) && populated(step.expect[key]),
        `Expected fixture and reply locators and a populated expectation for ${scenario.id} / ${step.area} / ${key}`);
      }
      if (scenario.required !== false) uncovered.delete(step.area);
    }
  }
  assert(uncovered.size === 0, `Changed areas lack required comparisons: ${[...uncovered].join(', ')}`);
  assert(manifest.cases.some(scenario => scenario.required !== false), 'Missing required cases');
  if (manifest.version === 2) checkRequiredStates(requirements, cases);
  return { manifest, handoffSha256: sha256(bytes) };
}

function restorationSource(manifest, decision, artifact, sourceSha256) {
  assert(nonempty(decision) && nonempty(artifact) && digest.test(sourceSha256 ?? ''),
    'Supply the originating decision, artifact link and retained source SHA-256');
  assert.deepEqual(manifest.original, { decision, artifact }, 'Handoff names a different original selection');
  assert.equal(manifest.files.find(file => file.role === 'source').sha256, sourceSha256,
    'Handoff source differs from the approved original');
  assert(manifest.cases.every(scenario => typeof scenario.navOpen === 'boolean'), 'Missing navigation state');
  assert(manifest.cases.some(scenario => scenario.required !== false && scenario.navOpen &&
    scenario.viewport.width === 1176 && scenario.viewport.height === 506),
  'Missing required 1176×506 case with navigation open');
  return sourceSha256;
}

const deltaKey = (id, step, field) => JSON.stringify([id, step, field]);

function readDeltas({ manifest, handoffSha256 }, head, path, expectedDigest) {
  const deltas = new Map();
  if (path === undefined && expectedDigest === undefined) return deltas;
  assert(nonempty(path) && digest.test(expectedDigest ?? ''), 'Supply retained approvals and their SHA-256');
  const bytes = readFileSync(path);
  assert.equal(sha256(bytes), expectedDigest, 'Approvals differ from the retained record');
  const approvals = JSON.parse(bytes);
  assert.equal(approvals.head, head, 'Approvals are for another candidate');
  assert.equal(approvals.handoffSha256, handoffSha256, 'Approvals are for another handoff');
  assert(Array.isArray(approvals.deltas) && approvals.deltas.length, 'Missing approved deltas');
  for (const delta of approvals.deltas) {
    assert(nonempty(delta?.decision) && nonempty(delta.case) && Number.isInteger(delta.step) && delta.step > 0 &&
      nonempty(delta.field) && Object.hasOwn(delta, 'from') && Object.hasOwn(delta, 'to'), 'Incomplete approved delta');
    const expect = manifest.cases.find(scenario => scenario.id === delta.case)?.steps[delta.step - 1]?.expect;
    assert(expect && Object.hasOwn(expect, delta.field) && isDeepStrictEqual(expect[delta.field], delta.from),
      'Approved delta does not match a field in the original case');
    assert(!isDeepStrictEqual(delta.from, delta.to), 'Approved delta must name a change');
    const key = deltaKey(delta.case, delta.step, delta.field);
    assert(!deltas.has(key), 'Duplicate approved delta');
    deltas.set(key, delta);
  }
  return deltas;
}

function compare({ manifest, handoffSha256 }, observation, head, { sourceSha256, deltas, baseline = false } = {}) {
  assert(commit.test(head ?? ''), 'Supply the exact candidate commit');
  const observed = JSON.parse(readFileSync(observation));
  assert.equal(observed.head, head, 'Observations are from another commit');
  assert.equal(observed.handoffSha256, handoffSha256, 'Observations used another handoff');
  const restoration = Boolean(manifest.original);
  const side = baseline ? 'reference' : 'candidate';
  if (restoration || manifest.managedReplay || manifest.changedAreas) {
    assert.equal(observed.fixtureSha256, manifest.files.find(file => file.role === 'fixture').sha256,
      `Missing or different fixture digest in ${side} observations`);
  }
  if (sourceSha256 !== undefined) {
    assert.equal(observed.sourceSha256, sourceSha256, 'Reference observations used another source');
  }
  assert(Array.isArray(observed.cases), 'Missing case observations');
  const cases = new Map();
  for (const scenario of observed.cases) {
    assert(nonempty(scenario.id) && !cases.has(scenario.id), 'Missing or duplicate observed case ID');
    cases.set(scenario.id, scenario);
  }
  const findings = [];
  const images = new Set();
  const optionalImages = new Set();
  for (const expected of manifest.cases) {
    const actual = cases.get(expected.id);
    const required = expected.required !== false;
    const selectionImages = manifest.changedAreas && !required ? optionalImages : images;
    const disagreement = baseline ? 'baseline_disagreement' : 'mismatch';
    const finding = (at, detail, details) => findings.push({
      case: expected.id, required, at, detail, kind: disagreement, ...details,
    });
    if (!actual || Object.hasOwn(actual, 'unavailable')) {
      finding('case', nonempty(actual?.unavailable) ? actual.unavailable : 'Missing observation', { kind: 'missing' });
      continue;
    }
    const environment = ['route', 'viewport', 'theme', 'zoom'];
    if (restoration || expected.steps.some(step => step.area !== undefined)) environment.push('navOpen');
    if (manifest.managedReplay) environment.push('timeZone');
    for (const key of environment) {
      if (!isDeepStrictEqual(actual[key], expected[key])) {
        finding(key, 'Capture environment differs or is missing',
          actual[key] == null ? { kind: 'missing' } : undefined);
      }
    }
    if (!Array.isArray(actual.steps) || actual.steps.length !== expected.steps.length) {
      finding('steps', 'Observed sequence differs or is incomplete',
        !Array.isArray(actual.steps) || actual.steps.length < expected.steps.length ? { kind: 'missing' } : undefined);
      continue;
    }
    expected.steps.forEach((step, index) => {
      const got = actual.steps[index];
      const at = `step ${index + 1} (${step.action}, ${step.object})`;
      if (got?.action !== step.action || got.object !== step.object) {
        finding(at, 'Action or object differs', !got ? { kind: 'missing' } : undefined);
        return;
      }
      if (manifest.managedReplay) {
        if (got.readiness?.bodyReady !== true) finding(at, 'Loaded application body was not verified', { kind: 'missing' });
        if (got.readiness?.unexpectedRequests !== 0) finding(at, 'Zero unexpected requests was not verified',
          got.readiness?.unexpectedRequests == null ? { kind: 'missing' } : undefined);
      }
      for (const [key, value] of Object.entries(step.expect)) {
        const source = Object.hasOwn(step.dataSources ?? {}, key) ? step.dataSources[key] : undefined;
        const field = `${at} / ${key}`;
        if (!object(got.values) || !Object.hasOwn(got.values, key)) {
          finding(field, 'Missing observed value', { kind: 'missing' });
          continue;
        }
        const actualValue = got.values[key];
        const approval = deltas?.get(deltaKey(expected.id, index + 1, key));
        const approvedBy = approval && isDeepStrictEqual(approval.to, actualValue) ? approval.decision : undefined;
        if (source !== undefined) {
          if (!populated(actualValue)) {
            if (!approvedBy) {
              finding(field, 'Missing populated value', { kind: 'missing' });
              continue;
            }
          } else {
            const { fixture, response } = got.dataSources?.[key] ?? {};
            const expectedSource = { fixture: source.fixture, response: source[side] };
            if (!nonempty(fixture) || !nonempty(response)) {
              finding(field, 'Missing observed fixture source', { kind: 'missing' });
            } else if (fixture !== expectedSource.fixture || response !== expectedSource.response) {
              finding(field, 'Observed fixture source differs', { from: expectedSource, to: { fixture, response } });
            }
          }
        }
        if (!isDeepStrictEqual(actualValue, value)) {
          finding(field, 'Observed value differs', { from: value, to: actualValue, approvedBy });
        }
      }
      if (step.frame !== undefined) {
        try {
          assert.equal(got.frame?.caption, step.frame, 'Frame caption differs or is missing');
          const bytes = checkedFile(observation, got.frame);
          assert(bytes.subarray(0, 8).equals(Buffer.from('89504e470d0a1a0a', 'hex')), 'Expected an original PNG');
          if (step.area === undefined) {
            assert(!selectionImages.has(got.frame.sha256), 'Duplicate selected frame');
            selectionImages.add(got.frame.sha256);
          }
        } catch (error) {
          finding(at, `Frame: ${error.message}`,
            !nonempty(got.frame?.path) || error.code === 'ENOENT' ? { kind: 'missing' } : undefined);
        }
      }
    });
  }
  return { head, referenceHead: manifest.referenceHead, handoffSha256,
    ok: !findings.some(f => f.required && !f.approvedBy), findings };
}

try {
  const [command, handoff, reference, candidate, expectedDigest, head, decision, artifact, originalHash,
    approvals, approvalsHash] = process.argv.slice(2);
  assert(handoff && ['handoff', 'compare', 'restore'].includes(command),
    'Usage: fdesign-check.mjs handoff MANIFEST | compare MANIFEST REFERENCE CANDIDATE RETAINED_SHA256 HEAD' +
    ' | restore MANIFEST ORIGINAL CANDIDATE RETAINED_SHA256 HEAD DECISION ARTIFACT ORIGINAL_SHA256 [APPROVALS APPROVALS_SHA256]');
  const bundle = readHandoff(handoff);
  let report = { ok: true, handoffSha256: bundle.handoffSha256 };
  if (command !== 'handoff') {
    assert.equal(bundle.handoffSha256, expectedDigest, 'Handoff differs from the retained manifest');
    assert(command === 'restore' || !Object.hasOwn(bundle.manifest, 'original'), 'Use restore for a restoration handoff');
    const sourceSha256 = command === 'restore' ? restorationSource(bundle.manifest, decision, artifact, originalHash) : undefined;
    const deltas = command === 'restore' ? readDeltas(bundle, head, approvals, approvalsHash) : undefined;
    const baseline = compare(bundle, reference, bundle.manifest.referenceHead, { sourceSha256, baseline: true });
    if (command === 'restore') report.original = { decision, artifact, sourceSha256 };
    if (bundle.manifest.changedAreas && head === bundle.manifest.referenceHead &&
        realpathSync(reference) === realpathSync(candidate)) {
      report = { ...report, ok: baseline.ok, baseline, referenceOnly: true };
    } else {
      const implementation = compare(bundle, candidate, head, { deltas });
      report = { ...report, ok: baseline.ok && implementation.ok, baseline, implementation };
    }
  }
  console.log(JSON.stringify(report, null, 2));
  if (!report.ok) process.exitCode = 1;
} catch (error) {
  console.log(JSON.stringify({ ok: false, error: error.message }));
  process.exitCode = 1;
}
