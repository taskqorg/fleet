import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { chmodSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { designerSource, packOverlay, hash, verifyRequestedSource } from '../../deploy/design-verifier/designer-source.mjs';
import { checkFixture } from '../../deploy/design-verifier/designer-fixture.mjs';
import { validateCases, validateReplay } from '../../deploy/design-verifier/designer-replay.mjs';
import { loadPolicy } from '../../deploy/design-verifier/parity.mjs';
import { openSite } from '../../deploy/design-verifier/worker/site.mjs';
import { captureMatrix } from '../../packages/ui/scripts/capture-scene.mjs';
import { appOriginalsFixture, historyFixture, liveFixture, projectSetupFixture, systemAccessFixture } from '../../scripts/app-originals-fixture.ts';

test('private import captures detached worktree without writing its Git metadata and replays exactly', t => {
  const root = mkdtempSync(join(tmpdir(), 'fleet-originals-'));
  const repo = join(root, 'repo');
  const checkout = join(root, 'checkout');
  mkdirSync(repo);
  let gitCwd = repo;
  const git = (args, input) => execFileSync('/usr/bin/git', args, { cwd: gitCwd, input, stdio: ['pipe', 'pipe', 'pipe'] })
    .toString().trim();
  git(['init', '-q']);
  mkdirSync(join(repo, 'app/src'), { recursive: true });
  const path = 'app/src/draft.tsx';
  writeFileSync(join(repo, path), 'export const title = "Base";\n');
  git(['add', path]);
  git(['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'Parent']);
  writeFileSync(join(repo, path), 'export const title = "Base"; // with parent\n');
  git(['add', path]);
  git(['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', 'commit', '-qm', 'Base']);
  const base = git(['rev-parse', 'HEAD']);
  const baseTree = git(['rev-parse', 'HEAD^{tree}']);
  const bare = join(root, 'depth-one.git');
  git(['init', '--bare', '-q', bare]);
  execFileSync('/usr/bin/git', ['--git-dir', bare, 'fetch', '--depth=1', '--no-tags', 'file://' + repo,
    base + ':refs/heads/release'], { stdio: 'pipe' });
  const bundle = join(root, 'base.bundle');
  execFileSync('/usr/bin/git', ['--git-dir', bare, 'bundle', 'create', bundle, 'refs/heads/release'], { stdio: 'ignore' });
  git(['worktree', 'add', '--detach', checkout, base]);
  gitCwd = checkout;
  writeFileSync(join(checkout, path), 'export const title = "Draft";\n');
  // Simulate the Design preset: the linked Git directory is not writable.
  const protect = dir => { for (const name of readdirSync(dir)) { const p = join(dir, name); const st = lstatSync(p);
    if (st.isDirectory()) protect(p); else if (st.isFile()) chmodSync(p, 0o400); } chmodSync(dir, 0o500); };
  const unprotect = dir => { chmodSync(dir, 0o700); for (const name of readdirSync(dir)) { const p = join(dir, name); const st = lstatSync(p);
    if (st.isDirectory()) unprotect(p); else if (st.isFile()) chmodSync(p, 0o600); } };
  assert.ok(lstatSync(join(checkout, '.git')).isFile());
  const dotgit = join(repo, '.git');
  protect(dotgit);
  t.after(() => { unprotect(dotgit); rmSync(root, { recursive: true, force: true }); });
  const before = git(['status', '--porcelain']);
  const overlay = packOverlay(checkout, base, [path]);
  const draft = designerSource(readFileSync(bundle), overlay, {});
  assert.equal(draft.baseTree, baseTree);
  assert.deepEqual(draft.paths, [path]);
  assert.equal(git(['status', '--porcelain']), before);
  const replay = designerSource(readFileSync(bundle), { version: 1, base, files: [] }, {}, draft);
  assert.equal(replay.tree, draft.tree);
  assert.equal(hash(replay.archive), hash(draft.archive));
  assert.equal(draft.fingerprints[path], hash('export const title = "Draft";\n'));
  const overlayBytes = Buffer.from(JSON.stringify(overlay) + '\n');
  const bound = { baseBundle: readFileSync(bundle), overlayBytes, patch: draft.patch,
    replay: { base, baseTree, tree: draft.tree, paths: draft.paths, overlaySha256: hash(overlayBytes), archiveSha256: hash(draft.archive) } };
  verifyRequestedSource(bound, {}, root);
  assert.throws(() => verifyRequestedSource({ ...bound, replay: { ...bound.replay, paths: [] } }, {}, root), /reconstruct/);
  assert.throws(() => verifyRequestedSource({ ...bound, patch: Buffer.from('unrelated patch') }, {}, root), /reconstruct/);
  const otherOverlay = Buffer.from(JSON.stringify({ ...overlay, files: [] }) + '\n');
  assert.throws(() => verifyRequestedSource({ ...bound, overlayBytes: otherOverlay }, {}, root), /digest/);
  assert.throws(() => verifyRequestedSource({ ...bound, overlayBytes: otherOverlay,
    replay: { ...bound.replay, overlaySha256: hash(otherOverlay) } }, {}, root), /reconstruct/);
  assert.throws(() => designerSource(readFileSync(bundle), overlay, { [path]: '100644:' + '0'.repeat(64) }), /protected path/);
  assert.throws(() => designerSource(readFileSync(bundle), { version: 1, base: '1'.repeat(40), files: [] }, {}));
  const changed = Buffer.from(draft.patch.toString().replace('title = "Draft"', 'title = "Changed"'));
  assert.throws(() => designerSource(readFileSync(bundle), { version: 1, base, files: [] }, {}, { ...draft, patch: changed }), /different Git tree/);
  assert.throws(() => packOverlay(checkout, base, ['../outside']), /Unsupported draft path/);
});

const quietHistoryFixture = structuredClone(historyFixture);
for (const { scenario } of quietHistoryFixture.cases) {
  for (const row of scenario.responses) {
    if (row.op === 'history_view' && !row.request.section) row.request.excludeSection = 'system';
  }
}

test('the designer fixture uses exact synthetic requests on real paths', async () => {
  for (const { scenario } of [...appOriginalsFixture.cases, ...projectSetupFixture.cases, ...historyFixture.cases, ...quietHistoryFixture.cases]) {
    const files = { '/index.html': Buffer.from('<script type="module" src="/assets/main-test.js"></script>').toString('base64'),
      '/assets/main-test.js': Buffer.from('export const fixture = true').toString('base64') };
    const site = await openSite(files, scenario, true);
    try {
      const html = await fetch(site.origin + scenario.start);
      assert.equal(html.status, 200);
      const home = await fetch(site.origin + '/home');
      assert.equal(home.status, 200);
      assert.match(home.headers.get('content-type'), /^text\/html/);
      const js = await fetch(site.origin + '/assets/main-test.js');
      assert.equal(js.status, 200);
      assert.match(js.headers.get('content-type'), /^text\/javascript/);
      const call = (op, request) => fetch(site.origin + '/api/ops/' + op, { method: 'POST', body: JSON.stringify(request) });
      for (const { op, request, reply, required } of scenario.responses) {
        if (!required) continue;
        const result = await call(op, request);
        assert.equal(result.status, 200);
        assert.deepEqual(await result.json(), reply);
      }
      assert.deepEqual(site.unmet(), []);
      assert.equal((await call('boot', { unexpected: true })).status, 404);
      assert.deepEqual([...site.missing], ['boot']);
      assert.deepEqual([...site.unmatched], ['boot:{"unexpected":true}']);
      if (scenario.target === '/history') {
        const quiet = scenario.responses.some(row => row.request.excludeSection === 'system');
        assert.equal((await call('history_view', quiet ? {} : { excludeSection: 'system' })).status, 404);
        assert.equal((await fetch(site.origin + '/history?section=system')).status, 404);
      }
    } finally {
      await site.close();
    }
  }
});

test('History keeps its own route, fixture reads and four cells in designer replay and protected policy', () => {
  const entry = new URL('../../deploy/design-verifier/designer.mjs', import.meta.url);
  const fixture = JSON.parse(execFileSync(process.execPath, [entry.pathname, 'fixture', 'history']));
  assert.deepEqual(fixture, historyFixture);
  const [home, filtered] = fixture.cases;
  assert.equal(home.scenario.start, '/history');
  assert.equal(home.scenario.target, '/history');
  assert.equal(filtered.scenario.start, '/history?section=lab');
  assert.equal(filtered.scenario.target, '/history?kind=run&outcome=failed');
  for (const existing of [appOriginalsFixture, projectSetupFixture, liveFixture, systemAccessFixture]) checkFixture(existing);

  const sha = 'a'.repeat(64);
  const policy = data => loadPolicy(() => JSON.stringify({ version: 2, paths: [],
    cases: Object.fromEntries(data.cases.map(({ scopeKey, scenario }) => [scopeKey, { ...scenario, recipe: sha, sourceSha256: sha }])),
  }));
  assert.deepEqual(Object.keys(policy(fixture).cases), fixture.cases.map(item => item.scopeKey));
  checkFixture(quietHistoryFixture);
  const quietPolicy = policy(quietHistoryFixture);
  assert.deepEqual(Object.keys(quietPolicy.cases), quietHistoryFixture.cases.map(item => item.scopeKey));
  for (const change of [
    item => { item.scopeKey = 'pages/projects/setup:overview'; },
    item => { item.scenario.target = '/projects/TST/setup'; },
    item => { item.scenario.landmark = '[data-ui=app-shell]'; },
    item => { item.scenario.responses = item.scenario.responses.filter(row => row.request.section !== 'lab'); },
    item => { item.scenario.responses.find(row => row.request.outcome === 'failed').reply.entries[0].outcome = 'ok'; },
  ]) {
    const copy = structuredClone(fixture);
    change(copy.cases[1]);
    assert.throws(() => checkFixture(copy), /History must use its canonical route/);
    assert.throws(() => policy(copy), /Invalid protected app route policy/);
  }
  for (const change of [
    item => { item.scenario.start = '/history?section=system'; },
    item => { delete item.scenario.responses.find(row => row.request.outcome === 'failed').request.excludeSection; },
    item => { item.scenario.responses.find(row => row.request.outcome === 'failed').request.before = 42; },
    item => { item.scenario.responses.find(row => row.request.outcome === 'failed').reply.entries[0].section = 'system'; },
    item => { item.scenario.responses.find(row => row.request.excludeSection).required = false; },
  ]) {
    const copy = structuredClone(quietHistoryFixture);
    change(copy.cases[1]);
    assert.throws(() => checkFixture(copy), /History must use its canonical route/);
    assert.throws(() => policy(copy), /Invalid protected app route policy/);
  }

  const cases = fixture.cases.map((item, index) => ({
    scopeKey: item.scopeKey, recipe: sha, recipeFile: `case-${index + 1}-recipe.json`, recipeSha256: sha,
    frames: captureMatrix.map(cell => ({
      ...cell, file: `case-${index + 1}-${cell.viewport}-${cell.theme}.png`, sha256: sha, bytes: 123, routes: [item.scenario.target],
    })),
  }));
  assert.ok(validateCases(cases, fixture));
  assert.ok(validateCases(cases, quietHistoryFixture));
  cases[0].frames[0].routes = ['/projects/TST/setup'];
  assert.equal(validateCases(cases, fixture), false);
  cases[0].frames[0].routes = ['/history'];
  cases[1].frames.pop();
  assert.equal(validateCases(cases, fixture), false);
});

test('Project Setup producer and replay bind the two canonical cases and their exact synthetic reads', () => {
  const entry = new URL('../../deploy/design-verifier/designer.mjs', import.meta.url);
  const fixture = JSON.parse(execFileSync(process.execPath, [entry.pathname, 'fixture', 'setup']));
  assert.deepEqual(fixture, projectSetupFixture);
  const [overview, selected] = fixture.cases;
  assert.equal(overview.scenario.target, '/projects/TST/setup');
  assert.match(selected.scenario.target, /^\/projects\/TST\/setup\?grant=grant%3A[0-9a-f-]+$/);
  for (const item of fixture.cases) checkFixture({ ...fixture, cases: [item] });

  const read = (item, op) => item.scenario.responses.find(row => row.op === op);
  const badFixture = (change, error) => {
    const copy = structuredClone(fixture);
    change(copy.cases[1]);
    assert.throws(() => checkFixture(copy), error);
  };
  const setRoute = (item, path) => { item.scenario.start = item.scenario.target = path; };
  for (const route of [
    '/projects/TST/access', '/projects/TST/setup/other', '/projects/tst/setup',
    selected.scenario.target.replace('%3A', ':'), selected.scenario.target + '&facet=setup',
    selected.scenario.target + '&grant=another', selected.scenario.target + '#access',
  ]) badFixture(item => setRoute(item, route), /canonical project route/);
  badFixture(item => { item.scenario.start = overview.scenario.start; }, /canonical project route/);
  badFixture(item => { item.scopeKey = 'pages/projects/setup:other'; }, /scope and landmark/);
  badFixture(item => { item.scenario.landmark = overview.scenario.landmark; }, /scope and landmark/);
  badFixture(item => { read(item, 'project_list').reply.projects[0].code = 'WRG'; }, /bind the route code/);
  badFixture(item => { read(item, 'project_context').reply.id = 'other-project'; }, /project context/);
  badFixture(item => { delete read(item, 'project_context').reply.settings; }, /project context/);
  badFixture(item => { read(item, 'access_grants').reply.grants[0].projectId = 'other-project'; }, /Files grant/);
  badFixture(item => { read(item, 'access_grants').reply.grants[0].id = 'wrong-grant'; }, /Files grant/);
  badFixture(item => { read(item, 'access_grants').reply.grants[0].kind = 'postgres'; }, /Files grant/);
  badFixture(item => { delete read(item, 'access_grants').reply.grants[0].scope.paths; }, /Files grant/);
  badFixture(item => { read(item, 'access_grants').reply.grants = []; }, /Files grant/);
  badFixture(item => { read(item, 'access_grants').request.projectId = 'other-project'; }, /invalid or duplicate read/);
  badFixture(item => { read(item, 'project_view').request.extra = true; }, /invalid or duplicate read/);
  badFixture(item => { read(item, 'project_list').required = false; }, /invalid or duplicate read/);
  badFixture(item => { item.scenario.responses.push(read(item, 'project_context')); }, /invalid or duplicate read/);
  badFixture(item => { item.scenario.responses.push({ op: 'project_update', request: {}, reply: {}, required: false }); }, /invalid or duplicate read/);
  badFixture(item => { item.scenario.responses = item.scenario.responses.filter(row => row.op !== 'project_apps'); }, /missing a required read/);
  badFixture(item => { read(item, 'access_grants').reply.grants[0].scope.paths.push('/fixture/other'); }, /same project and grant/);
  badFixture(item => {
    setRoute(item, item.scenario.target.replace('/TST/', '/ALT/'));
    read(item, 'project_list').reply.projects[0].code = 'ALT';
  }, /same project and grant/);

  const sha = 'a'.repeat(64), base = 'b'.repeat(40);
  const runtime = { imageSha256: sha, fontSha256: sha, lockSha256: sha, node: 'fixture', chromium: 'fixture', playwright: 'fixture' };
  const replayFor = fixture => ({ version: 1, kind: 'fleet-normal-app', base, baseTree: base, tree: base, paths: [],
    producer: { commit: base, version: 'fixture', target: 'linux-amd64' }, runtime,
    archiveSha256: sha, appSha256: sha, baseBundleSha256: sha, overlaySha256: sha, patchSha256: sha,
    fixtureSha256: hash(JSON.stringify(fixture) + '\n'), fixture,
    cases: fixture.cases.map((item, index) => ({
      scopeKey: item.scopeKey, recipe: sha, recipeFile: `case-${index + 1}-recipe.json`, recipeSha256: sha,
      frames: captureMatrix.map(cell => ({
        ...cell, file: `case-${index + 1}-${cell.viewport}-${cell.theme}.png`, sha256: sha, bytes: 123, routes: [item.scenario.target],
      })),
    })),
  });
  const rejectReplay = (index, change, error) => {
    const copy = structuredClone(fixture);
    change(copy.cases[index]);
    assert.throws(() => validateReplay(replayFor(copy)), error);
  };
  const omit = (item, op) => { item.scenario.responses = item.scenario.responses.filter(row => row.op !== op); };
  for (const index of [0, 1]) {
    // Rebuild the fixture digest and frame routes so admission must reject the data itself.
    for (const code of ['ALL', 'A1B', 'PIT', 'POT']) rejectReplay(index, item => {
      setRoute(item, item.scenario.target.replace('/TST/', `/${code}/`));
      read(item, 'project_list').reply.projects[0].code = code;
    }, /canonical project route/);
    rejectReplay(index, item => {
      const grant = read(item, 'access_grants').reply.grants[0];
      grant.id = grant.id.replace('-4111-', '-5111-');
      if (index === 1) setRoute(item, '/projects/TST/setup?grant=' + encodeURIComponent(grant.id));
    }, /canonical project route|Files grant/);
    rejectReplay(index, item => { read(item, 'project_list').reply.projects[0].id = 'bad/project'; }, /bind the route code/);
    rejectReplay(index, item => { delete read(item, 'boot').reply.cursor; }, /boot identity or cursor/);
    rejectReplay(index, item => { read(item, 'boot').reply.cursor = null; }, /boot identity or cursor/);
    for (const field of ['state', 'server']) rejectReplay(index, item => {
      delete read(item, 'access_grants').reply.grants[0][field];
    }, /Files grant/);
    rejectReplay(index, item => { read(item, 'project_apps').reply.apps.push({ projectId: 'other-project' }); }, /unrelated project view data/);
    rejectReplay(index, item => { read(item, 'project_view').reply.waiting.push({ projectId: 'other-project' }); }, /unrelated project view data/);
    rejectReplay(index, item => {
      read(item, 'projects_view').reply.catalogue.push({ projectId: 'other-project', questions: 1, working: 0, inFlight: 0 });
    }, /unrelated project view data/);
    rejectReplay(index, item => { delete read(item, 'project_view').reply.conversations; }, /incomplete or unrelated/);
    rejectReplay(index, item => { delete read(item, 'project_context').reply.contentSha; }, /project context/);
    rejectReplay(index, item => { read(item, 'project_context').reply.content.settings.id = 'other-project'; }, /project context/);
    rejectReplay(index, item => { read(item, 'boot').reply.settings = {}; }, /boot reply/);
    rejectReplay(index, item => { read(item, 'boot').reply.settings.rowPins = { conversations: false }; }, /boot reply/);
    rejectReplay(index, item => {
      delete read(item, 'boot').reply.settings;
      omit(item, 'person_settings_get');
    }, /settings source/);
    rejectReplay(index, item => {
      delete read(item, 'boot').reply.settings;
      read(item, 'person_settings_get').reply.focus = {};
    }, /person_settings_get reply/);
    rejectReplay(index, item => {
      read(item, 'person_settings_get').reply.email = 'other@example.invalid';
    }, /settings source/);
    for (const steps of ['read ok', ['read ok', 1]]) rejectReplay(index, item => {
      read(item, 'access_grants').reply.grants[0].probe.steps = steps;
    }, /access_grants reply/);
    rejectReplay(index, item => { read(item, 'nav_counts').reply.sections = null; }, /nav_counts reply/);
    rejectReplay(index, item => { delete read(item, 'system_versions').reply.ui.version; }, /system_versions reply/);
    rejectReplay(index, item => { read(item, 'changes_since').reply.changes = [null]; }, /changes_since reply/);
    rejectReplay(index, item => { read(item, 'me').reply.managesPeople = 'true'; }, /me reply/);
  }
  const bootOnly = structuredClone(fixture);
  for (const item of bootOnly.cases) {
    omit(item, 'person_settings_get');
    delete read(item, 'access_grants').reply.grants[0].probe;
  }
  validateReplay(replayFor(bootOnly));
  const fallbackOnly = structuredClone(fixture);
  for (const item of fallbackOnly.cases) {
    delete read(item, 'boot').reply.settings;
    read(item, 'access_grants').reply.grants[0].probe.steps = ['Synthetic read succeeds'];
  }
  validateReplay(replayFor(fallbackOnly));
  const manifest = replayFor(fixture);
  assert.equal(validateReplay(manifest), manifest);
  execFileSync(process.execPath, [entry.pathname, 'validate-replay'], { input: JSON.stringify(manifest) });
  manifest.cases[1].frames[0].routes = [overview.scenario.target];
  assert.throws(() => validateReplay(manifest), /Replay fixture and cases differ/);
  rejectReplay(1, item => setRoute(item, item.scenario.target + '&extra=true'), /canonical project route/);
});
