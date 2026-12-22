import assert from 'node:assert/strict';
import { test } from 'node:test';
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { handoffOption, validateSource } from '../../deploy/design-verifier/designer-handoff.mjs';
import { captureRequest, checkCaptureInputs, writeCaptureResult } from '../../deploy/design-verifier/designer-job.mjs';
import { designerSource, hash, packOverlay, verifyRequestedSource } from '../../deploy/design-verifier/designer-source.mjs';
import { appOriginalsFixture } from '../../scripts/app-originals-fixture.ts';
import { captureMatrix } from '../../packages/ui/scripts/capture-scene.mjs';

test('retained source and the guest job receipt bind the requested original bytes', async t => {
  const root = mkdtempSync(join(tmpdir(), 'fleet-retain-source-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const base = 'b'.repeat(40), baseBytes = Buffer.from('fixture bundle'), patch = Buffer.from('fixture patch');
  const overlayBytes = Buffer.from(JSON.stringify({version:1,base,files:[]}) + '\n');
  const cases = appOriginalsFixture.cases.map((item, index) => ({ scopeKey: item.scopeKey, recipe: 'a'.repeat(64),
    recipeFile: `case-${index + 1}-recipe.json`, recipeSha256: 'b'.repeat(64),
    frames: captureMatrix.map(({ viewport, theme, width, height }) => ({ viewport, theme, width, height,
      file: `case-${index + 1}-${viewport}-${theme}.png`, sha256: 'c'.repeat(64), bytes: 200, routes: [item.scenario.target] })) }));
  const fixture = structuredClone(appOriginalsFixture);
  const manifest = { version: 1, kind: 'fleet-normal-app', base, baseTree: '1'.repeat(40), tree: '2'.repeat(40), paths: [], archiveSha256: '3'.repeat(64), appSha256: '4'.repeat(64), runtime: { imageSha256: '5'.repeat(64), fontSha256: '6'.repeat(64), lockSha256: '7'.repeat(64), node: 'v22', chromium: '140', playwright: '1.56' }, producer: { commit: base, version: 'v1', target: 'linux-amd64' },
    baseBundleSha256: hash(baseBytes), overlaySha256: hash(overlayBytes), patchSha256: hash(patch),
    fixtureSha256: hash(JSON.stringify(fixture) + '\n'), fixture, cases };
  const request = { base, baseSha256: hash(baseBytes), overlaySha256: manifest.overlaySha256,
    verifySource: async input => { assert.deepEqual(input.overlayBytes,overlayBytes); assert.deepEqual(input.patch,patch); } };
  const build = (value, names = ['base.bundle', 'overlay.json', 'overlay.patch', 'replay.json']) => {
    writeFileSync(join(root, 'base.bundle'), baseBytes); writeFileSync(join(root, 'overlay.json'), overlayBytes); writeFileSync(join(root, 'overlay.patch'), patch);
    writeFileSync(join(root, 'replay.json'), JSON.stringify(value));
    return execFileSync('/usr/bin/tar', ['--format=ustar', '-cf', '-', '-C', root, ...names]);
  };
  const check = (tar, expectedCases = cases) => validateSource(tar, { sourceSha256: hash(tar), producer: manifest.producer, cases: expectedCases }, request);
  const source = build(manifest);
  const measured = await check(source);
  const job = { version: 1, project: 'fleet', task: 'a1111111-1111-4111-8111-111111111111',
    session: 'c1111111-1111-4111-8111-111111111111', execution: 'e1111111-1111-4111-8111-111111111111',
    job: 'e2222222-2222-4222-8222-222222222222', nonce: 'd'.repeat(64), base, baseSha256: request.baseSha256,
    overlaySha256: request.overlaySha256, fixtureSha256: measured.fixtureSha256 };
  const requestBytes = Buffer.from(JSON.stringify(job) + '\n');
  const fixtureBytes = Buffer.from(JSON.stringify(fixture) + '\n');
  assert.deepEqual(captureRequest(requestBytes), job);
  assert.throws(() => captureRequest(JSON.stringify({ ...job, job: job.execution })), /Invalid Fleet designer/);
  assert.deepEqual(checkCaptureInputs(job, baseBytes, overlayBytes, fixtureBytes), { overlay: JSON.parse(overlayBytes), fixture });
  assert.throws(() => checkCaptureInputs(job, baseBytes, Buffer.from('{}'), fixtureBytes), /inputs differ/);

  const members = ['handoff.json', 'source.tar', ...cases.flatMap(item => [item.recipeFile, ...item.frames.map(frame => frame.file)])];
  for (const member of members) writeFileSync(join(root, member), member === 'source.tar' ? source : 'archive packaging fixture');
  await writeCaptureResult(root, root, job, requestBytes, { producer: manifest.producer, sourceSha256: hash(source), cases }, measured);
  const capture = readFileSync(join(root, 'capture.tar'));
  const receipt = JSON.parse(readFileSync(join(root, 'receipt.json')));
  assert.equal(receipt.requestSha256, hash(requestBytes));
  assert.deepEqual(receipt.request, job);
  assert.deepEqual(receipt.capture, { name: 'capture.tar', bytes: capture.length, sha256: hash(capture) });
  assert.deepEqual(receipt.source, { sha256: hash(source), baseTree: measured.baseTree, tree: measured.tree,
    patchSha256: measured.patchSha256, archiveSha256: measured.archiveSha256 });
  assert.deepEqual(execFileSync('/usr/bin/tar', ['-tf', join(root, 'capture.tar')], { encoding: 'utf8' }).trim().split('\n'), members);
  // One build for the bytes and their digest: two tars of rewritten files differ when a second passes between them.
  const unverified = build(manifest);
  await assert.rejects(validateSource(unverified, { sourceSha256: hash(unverified), producer: manifest.producer, cases }, { ...request, verifySource: undefined }), /Trusted isolated/);
  const extraFrame = structuredClone(manifest); extraFrame.cases[0].frames[0].extra = 'unexpected';
  await assert.rejects(check(build(extraFrame), extraFrame.cases), /fixture and cases/);
  for (const key of ['width', 'height', 'bytes', 'routes']) {
    const incomplete = structuredClone(manifest); delete incomplete.cases[0].frames[0][key];
    await assert.rejects(check(build(incomplete), incomplete.cases), /fixture and cases/);
  }
  for (const [key, value] of [['version', 'v2'], ['target', 'different-platform']]) {
    const mismatch = structuredClone(manifest); mismatch.producer[key] = value;
    await assert.rejects(check(build(mismatch)), /replay|differs/);
  }
  for (const field of ['tree', 'baseTree', 'runtime', 'archiveSha256', 'appSha256']) {
    const incomplete = { ...manifest }; delete incomplete[field];
    await assert.rejects(check(build(incomplete)), /replay manifest/);
  }
  await assert.rejects(check(build(manifest, ['replay.json'])), /complete replay/);
  const wrongPatch = { ...manifest, patchSha256: 'e'.repeat(64) };
  await assert.rejects(check(build(wrongPatch)), /differs/);
  const wrongFrame = structuredClone(cases); wrongFrame[0].frames[0].sha256 = 'f'.repeat(64);
  await assert.rejects(check(build(manifest), wrongFrame), /differs/);
  const wrongFixture = structuredClone(manifest); wrongFixture.fixture.cases.reverse();
  wrongFixture.fixtureSha256 = hash(JSON.stringify(wrongFixture.fixture) + '\n');
  await assert.rejects(check(build(wrongFixture)), /cases/);

  // The handoff matches this designer request and names only the expected capture files.
  {
    const sha = c => c.repeat(64), base = 'b'.repeat(40);
    const request = { nonce: sha('a'), base, baseSha256: sha('c'), overlaySha256: sha('d'),
      session: 'c1111111-1111-4111-8111-111111111111', execution: 'e1111111-1111-4111-8111-111111111111' };
    const handoff = { version: 1, nonce: request.nonce, session: request.session, execution: request.execution, base, producer: { commit: base, version: 'v1', target: 'linux-amd64' },
      baseBundleSha256: request.baseSha256, overlaySha256: request.overlaySha256,
      source: 'source.tar', sourceSha256: sha('e'), cases: [{ scopeKey: 'pages/tasks/app-shell:details',
        recipe: sha('f'), recipeFile: 'case-1-recipe.json', recipeSha256: sha('e'),
        frames: captureMatrix.map(({ viewport, theme, width, height }) => ({ viewport, theme, width, height,
          file: `case-1-${viewport}-${theme}.png`, sha256: sha('d'), bytes: 123, routes: ['/tasks/T-TST-1'] })) }] };
    assert.equal(handoffOption(handoff, request).sourceSha256, sha('e'));
    assert.throws(() => handoffOption(handoff, { ...request, nonce: sha('b') }), /differs/);
    assert.throws(() => handoffOption(handoff, { ...request, overlaySha256: sha('a') }), /differs/);
    handoff.cases[0].frames[0].file = '../other.png';
    assert.throws(() => handoffOption(handoff, request), /frame/);
  }

  // The import rebuilds exactly the named draft files on the exact base, and refuses any other source.
  {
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
  }
});
