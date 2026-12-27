// Offline example. The probe below replays synthetic events, so its output is evidence for the checker only.
import { strict as assert } from 'node:assert';
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { copyFileSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const checker = fileURLToPath(new URL('./fdesign-check.mjs', import.meta.url));
const root = fileURLToPath(new URL('..', import.meta.url));
const head = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: root, encoding: 'utf8' }).trim();
const dir = mkdtempSync(join(tmpdir(), 'fdesign-pilot-'));
const sha256 = file => createHash('sha256').update(readFileSync(join(dir, file))).digest('hex');
const writeJSON = (file, data) => writeFileSync(join(dir, file), JSON.stringify(data, null, 2) + '\n');
const call = (...args) => {
  const result = spawnSync(process.execPath, [checker, ...args], { cwd: dir, encoding: 'utf8' });
  if (result.error) throw result.error;
  return { status: result.status, ...JSON.parse(result.stdout) };
};

const fixture = {
  window: ['2026-12-18T12:00:00Z', '2026-12-18T18:00:00Z'],
  pullRequest: 2316,
  task: { code: 'T-FLT-1158', active: true, accessible: true },
  landedAt: '2026-12-18T14:22:53Z',
  queuedAt: '2026-12-18T14:00:00Z',
  run: {
    id: 50292412358,
    attempt: 1,
    jobs: [{ name: 'go', queuedAt: '2026-12-18T14:00:12Z', startedAt: '2026-12-18T14:00:14Z', finishedAt: '2026-12-18T14:22:53Z' }],
  },
  hosts: [
    { id: 'host-a', cpu: [0, 30], ram: [35, 40], disk: [90, 90], slots: 0 },
    { id: 'host-b', cpu: [null, 11], ram: [null, 42], disk: [null, 75], slots: null },
    { id: 'host-c', cpu: [12, null], ram: [48, null], disk: [65, null], slots: 2 },
  ],
};
const queue = '#2316';
const target = 'https://forge.example.invalid/fleet/actions/runs/50292412358/attempts/1';
const expectHover = {
  task: 'T-FLT-1158', active: true, queueMs: 1373000, waitMs: 2000, job: 'go', jobMs: 1359000,
  runId: 50292412358, attempt: 1, testDetail: null, target,
};
const desktop = { route: '/live', viewport: { width: 1440, height: 900 }, theme: 'dark', zoom: 100 };
const step = (action, object, expect, frame) => ({ action, object, expect, frame });
const cases = [
  { ...desktop, id: 'queue', steps: [
    step('open', queue, { window: ['2026-12-18T12:00:00Z', '2026-12-18T18:00:00Z'], pinned: false }),
    step('hover', queue, expectHover, 'Queue #2316 after hover'),
    step('pin', queue, { pinned: true, ...expectHover }),
    step('change interval', queue, { pinned: false, pointVisible: false }),
    step('return to interval', queue, { pointVisible: true, focus: 'Queue chart' }),
    step('task finishes', queue, { active: false, task: 'T-FLT-1158' }),
    step('access revoked', queue, { task: null, taskHref: null }),
  ] },
  { ...desktop, id: 'hosts', steps: [
    step('open', 'Hosts', { ids: ['host-a', 'host-b', 'host-c'], slots: [0, null, 2],
      cpu: [[0, 30], [null, 11], [12, null]], ram: [[35, 40], [null, 42], [48, null]],
      disk: [[90, 90], [null, 75], [65, null]] }),
  ] },
  { ...desktop, id: 'true-zoom', zoom: 200, required: false, steps: [
    step('open', 'Queue chart', { clipped: false }),
  ] },
];

function queueProbe(data) {
  const [job] = data.run.jobs;
  const elapsed = (start, end) => Date.parse(end) - Date.parse(start);
  const detail = {
    task: data.task.accessible ? data.task.code : null,
    active: data.task.active,
    queueMs: elapsed(data.queuedAt, data.landedAt),
    waitMs: elapsed(job.queuedAt, job.startedAt),
    job: job.name, jobMs: elapsed(job.startedAt, job.finishedAt),
    runId: data.run.id, attempt: data.run.attempt, testDetail: job.tests ?? null,
    target: `https://forge.example.invalid/fleet/actions/runs/${data.run.id}/attempts/${data.run.attempt}`,
  };
  const view = { window: data.window, pinned: false, focus: 'Queue chart' };
  const visible = () => view.window[0] <= data.queuedAt && data.queuedAt < view.window[1];
  const opened = { window: view.window, pinned: view.pinned };
  view.pinned = visible();
  const pinned = { pinned: view.pinned, ...detail };
  view.window = [data.window[1], '2026-12-19T00:00:00Z'];
  view.pinned = view.pinned && visible();
  const changed = { pinned: view.pinned, pointVisible: visible() };
  view.window = data.window;
  const returned = { pointVisible: visible(), focus: view.focus };
  const task = { ...data.task, active: false };
  const finished = { active: task.active, task: task.code };
  task.accessible = false;
  const revoked = {
    task: task.accessible ? task.code : null,
    taskHref: task.accessible ? `/tasks/${task.code}` : null,
  };
  return [opened, detail, pinned, changed, returned, finished, revoked];
}

try {
  writeJSON('fixture.json', fixture);
  copyFileSync(fileURLToPath(import.meta.url), join(dir, 'replay.mjs'));
  writeFileSync(join(dir, 'recipe.txt'), 'From the Fleet checkout, run node scripts/fdesign-pilot.mjs.\n');
  // The same one-pixel PNG is deliberately used for both candidates. It supplies no visual proof.
  writeFileSync(join(dir, 'hover.png'), Buffer.from(
    'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jP1sAAAAASUVORK5CYII=', 'base64'));
  const files = Object.entries({ fixture: 'fixture.json', source: 'replay.mjs', recipe: 'recipe.txt' })
    .map(([role, path]) => ({ role, path, sha256: sha256(path) }));
  writeFileSync(join(dir, 'legacy-requirements.txt'), 'Version 1 accepted arbitrary additional artifact roles.\n');
  writeJSON('handoff.json', {
    version: 1, referenceHead: head, components: `offline replay at ${head}`,
    coverage: 'Synthetic Queue PR/task/run/job relation and three hosts with zeroes and gaps. No historical replies or browser equivalence.',
    files: [...files, { role: 'requirements', path: 'legacy-requirements.txt', sha256: sha256('legacy-requirements.txt') }],
    cases,
  });
  const handoff = call('handoff', 'handoff.json');
  assert.equal(handoff.status, 0, JSON.stringify(handoff));
  const frame = { path: 'hover.png', sha256: sha256('hover.png'), caption: 'Queue #2316 after hover' };
  const data = JSON.parse(readFileSync(join(dir, 'fixture.json')));
  const hostValues = { ids: data.hosts.map(host => host.id) };
  for (const key of ['slots', 'cpu', 'ram', 'disk']) hostValues[key] = data.hosts.map(host => host[key]);
  const values = [queueProbe(data), [hostValues]];
  const observations = cases.slice(0, 2).map(({ steps, ...scenario }, caseIndex) => ({
    ...scenario, steps: steps.map(({ action, object, frame: caption }, stepIndex) => ({
      action, object, values: values[caseIndex][stepIndex], frame: caption ? frame : undefined,
    })),
  }));
  observations.push({ id: 'true-zoom', unavailable: 'Offline replay has no browser zoom measurement' });

  const check = (name, cases) => {
    writeJSON(name, { head, handoffSha256: handoff.handoffSha256, cases });
    return call('compare', 'handoff.json', 'preserved.json', name, handoff.handoffSha256, head);
  };
  const positive = check('preserved.json', observations);
  assert.equal(positive.status, 0, JSON.stringify(positive));
  assert.equal(positive.implementation.findings.length, 1);

  const broken = structuredClone(observations);
  for (const { values } of broken[0].steps.slice(1, 3)) {
    delete values.job;
    delete values.attempt;
  }
  assert.deepEqual(broken[0].steps[1].frame, observations[0].steps[1].frame);
  const negative = check('lost.json', broken);
  assert.equal(negative.status, 1, JSON.stringify(negative));
  assert.deepEqual(negative.implementation.findings.filter(f => f.required).map(f => f.at.split(' / ').at(-1)),
    ['job', 'attempt', 'job', 'attempt']);

  const unavailable = check('unavailable.json', observations.slice(1));
  assert.equal(unavailable.status, 1);
  assert(unavailable.implementation.findings.some(f => f.case === 'queue' && f.detail === 'Missing observation'));

  // Invented evidence for the restoration contract. Historical captures are not a common-data pair.
  const original = { decision: 'Q-example-original', artifact: 'https://fleet.example.invalid/results/R-example-original' };
  const sourceSha256 = sha256('replay.mjs');
  const fixtureSha256 = sha256('fixture.json');
  const narrow = { ...desktop, id: 'narrow-live', viewport: { width: 1176, height: 506 }, navOpen: true };
  const originalValues = { openHosts: ['host-a'], rightColumnMin: '30rem', visibleDeliveryStage: 'PR checks',
    runGroups: { running: 2, preparing: 2 } };
  const restoration = {
    version: 1, referenceHead: head, original, components: 'Offline restoration replay',
    coverage: 'Invented narrow desktop observation for the restoration contract', files,
    cases: [{ ...narrow, steps: [step('open', 'Live', originalValues)] }],
  };
  writeJSON('restore.json', restoration);
  const restore = (name, source, values, manifest = 'restore.json', ...approval) => {
    const metadata = { head, handoffSha256: sha256(manifest), fixtureSha256 };
    const observed = values => [{ ...narrow, steps: [{ action: 'open', object: 'Live', values }] }];
    writeJSON('original.json', { ...metadata, sourceSha256: source.sha256, cases: observed(source.values) });
    writeJSON(name, { ...metadata, cases: observed(values) });
    return call('restore', manifest, 'original.json', name, metadata.handoffSha256, head,
      original.decision, original.artifact, sourceSha256, ...approval);
  };
  const source = { sha256: sourceSha256, values: originalValues };
  const approvedValues = { ...originalValues, openHosts: [] };
  writeJSON('approvals.json', { head, handoffSha256: sha256('restore.json'), deltas: [
    { decision: 'Q-example-closed-hosts', case: narrow.id, step: 1, field: 'openHosts', from: ['host-a'], to: [] },
  ] });
  const approval = ['approvals.json', sha256('approvals.json')];
  const approved = restore('approved.json', source, approvedValues, 'restore.json', ...approval);
  assert.equal(approved.status, 0, JSON.stringify(approved));
  assert.deepEqual(approved.implementation.findings.map(f => f.approvedBy), ['Q-example-closed-hosts']);

  const revised = { ...approvedValues, rightColumnMin: '22.5rem', visibleDeliveryStage: null,
    runGroups: { running: 4, preparing: 0 } };
  const adjacent = restore('adjacent.json', source, revised, 'restore.json', ...approval);
  assert.equal(adjacent.status, 1, JSON.stringify(adjacent));
  assert.deepEqual(adjacent.implementation.findings.filter(f => !f.approvedBy).map(f => f.at.split(' / ').at(-1)),
    ['rightColumnMin', 'visibleDeliveryStage', 'runGroups']);

  const wrongReplay = restore('wrong-replay.json', { ...source, values: revised }, revised);
  assert.equal(wrongReplay.status, 1, JSON.stringify(wrongReplay));
  assert.equal(wrongReplay.baseline.ok, false);
  writeJSON('revised-source.json', revised);
  const revisedHash = sha256('revised-source.json');
  writeJSON('substitution.json', { ...restoration,
    files: files.map(file => file.role === 'source' ? { ...file, path: 'revised-source.json', sha256: revisedHash } : file),
    cases: [{ ...narrow, steps: [step('open', 'Live', revised)] }],
  });
  const substituted = restore('substituted.json', { sha256: revisedHash, values: revised }, revised, 'substitution.json');
  assert.equal(substituted.status, 1, JSON.stringify(substituted));
  assert.match(substituted.error, /^Handoff source differs from the approved original/);

  // Both states exercise one area. An area-only check cannot detect a dropped state.
  const area = 'Inventory';
  const reply = { fixture: 'fixture.json#/hosts', reference: 'inventory.items', candidate: 'inventory.items' };
  const inventory = (id, action, expect, dataSources) => ({
    ...desktop, id, navOpen: true,
    steps: [{ ...step(action, area, expect, `Inventory after ${action}`), area, dataSources }],
  });
  const scope = [
    inventory('available', 'open',
      { entries: ['host-a', 'host-b', 'host-c'], excluded: [], notice: 'Inventory available' }, { entries: reply }),
    inventory('filtered', 'filter', { count: 3 }, { count: reply }),
  ];
  writeJSON('requirements.json', {
    source: 'https://fleet.example.invalid/tasks/T-example-inventory',
    states: [
      { case: 'available', step: 1, action: 'open', object: area,
        fields: { entries: 'populated', excluded: 'empty', notice: 'observed' } },
      { case: 'filtered', step: 1, action: 'filter', object: area, fields: { count: 'nonzero' } },
    ],
  });
  const scopedManifest = {
    version: 2, referenceHead: head, components: 'Offline inventory replay', coverage: 'Synthetic inventory',
    files: [...files, { role: 'requirements', path: 'requirements.json', sha256: sha256('requirements.json') }],
    changedAreas: [area],
  };
  const inventoryValues = [
    { entries: data.hosts.map(host => host.id), excluded: [], notice: data.hosts.length ? 'Inventory available' : '' },
    { count: data.hosts.length },
  ];
  const checkScope = (cases, values) => {
    writeJSON('scope.json', { ...scopedManifest, cases });
    const handoffSha256 = sha256('scope.json');
    const observed = cases.map(({ steps: [step], ...scenario }, index) => ({
      ...scenario,
      steps: [{
        action: step.action, object: step.object, values: values[index],
        frame: { ...frame, caption: step.frame },
        dataSources: Object.fromEntries(Object.entries(step.dataSources).map(([key, source]) => [
          key, { fixture: source.fixture, response: source.reference },
        ])),
      }],
    }));
    const metadata = { handoffSha256, fixtureSha256, cases: observed };
    const candidateHead = head === 'f'.repeat(40) ? 'e'.repeat(40) : 'f'.repeat(40);
    writeJSON('scope-reference.json', { ...metadata, head });
    writeJSON('scope-candidate.json', { ...metadata, head: candidateHead });
    return call('compare', 'scope.json', 'scope-reference.json', 'scope-candidate.json', handoffSha256, candidateHead);
  };
  const covered = checkScope(scope, inventoryValues);
  const emptyScope = structuredClone(scope);
  emptyScope[0].steps[0].expect.entries = [];
  delete emptyScope[0].steps[0].dataSources.entries;
  const emptyPair = checkScope(emptyScope, [{ ...inventoryValues[0], entries: [] }, inventoryValues[1]]);
  const missingNoticeScope = structuredClone(scope);
  missingNoticeScope[0].steps[0].expect.notice = '';
  const missingNotice = checkScope(missingNoticeScope, [{ ...inventoryValues[0], notice: '' }, inventoryValues[1]]);
  const omittedState = checkScope(scope.slice(0, 1), inventoryValues);
  const unboundScope = structuredClone(scope);
  delete unboundScope[0].steps[0].dataSources.entries;
  const omittedBinding = checkScope(unboundScope, inventoryValues);

  console.log(JSON.stringify({ positive, negative, unavailable, approved, adjacent, wrongReplay, substituted,
    covered, emptyPair, missingNotice, omittedState, omittedBinding }, null, 2));
  assert.equal(covered.status, 0, JSON.stringify(covered));
  for (const [result, message] of [
    [emptyPair, /^Required expectation is empty: available/],
    [missingNotice, /^Required expectation is empty: available.*notice$/],
    [omittedState, /^Missing required case: filtered/],
    [omittedBinding, /^Missing required fixture binding: available/],
  ]) {
    assert.equal(result.status, 1, JSON.stringify(result));
    assert.match(result.error, message);
  }
} finally {
  rmSync(dir, { recursive: true, force: true });
}
