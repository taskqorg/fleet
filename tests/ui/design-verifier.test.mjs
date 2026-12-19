import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtempSync, mkdirSync, readFileSync, rmSync, unlinkSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { runInNewContext } from 'node:vm';
import { designCredentialIsPrivate, fleetDesignChecks, fleetDesignGitHub } from '../../packages/ui/scripts/design-github-checks.mjs';
import { appId, DesignBlocked, githubCandidates, repo, repositoryId } from '../../deploy/design-verifier/provider.mjs';
import { changesExport, openRepository, validateArchiveTree } from '../../deploy/design-verifier/git.mjs';
import { openAsyncRepository, runGitProcess } from '../../deploy/design-verifier/git-isolated.mjs';
import { receiptStore } from '../../deploy/design-verifier/receipts.mjs';
import { evaluate, evaluateShared, PENDING_LIMIT_MS, settlePending } from '../../deploy/design-verifier/verifier.mjs';
import { openSite } from '../../deploy/design-verifier/worker/site.mjs';
import { registerImageOpenSelector } from '../../deploy/design-verifier/worker/image-journey.mjs';
import { loadPolicy, measureImpact, selectedCase, unsealedClock } from '../../deploy/design-verifier/parity.mjs';

test('the pinned Playwright handle query runs the opener engine beyond main-world interception', async () => {
  const require = createRequire(import.meta.url);
  const requirePlaywright = createRequire(require.resolve('playwright/package.json'));
  const core = dirname(requirePlaywright.resolve('playwright-core/package.json'));
  const { Selectors: ClientSelectors } = require(join(core, 'lib/client/selectors.js'));
  const { Selectors: ServerSelectors } = require(join(core, 'lib/server/selectors.js'));
  const { ElementHandle: ClientHandle } = require(join(core, 'lib/client/elementHandle.js'));
  const { ElementHandle: ServerHandle } = require(join(core, 'lib/server/dom.js'));
  const { FrameSelectors } = require(join(core, 'lib/server/frameSelectors.js'));
  const clientSelectors = new ClientSelectors({});
  await registerImageOpenSelector(clientSelectors);
  const { selectorEngines } = clientSelectors._withSelectorOptions({});
  const [definition] = selectorEngines;
  const serverSelectors = new ServerSelectors(selectorEngines);
  const signal = '/_fleet_image_open/' + 'a'.repeat(32);
  const sent = [];
  let click;
  class HTMLElement {}
  const engine = runInNewContext(definition.source, {
    HTMLElement,
    window: { addEventListener: (_type, fn) => { click = fn; }, removeEventListener: () => { click = undefined; } },
    XMLHttpRequest: class {
      open(method, path, async) { assert.deepEqual([method, path, async], ['POST', signal, false]); }
      send() { sent.push(signal); }
    },
  });
  const main = { injectedScript() { assert.fail('candidate main world intercepted the opener binding'); } };
  const delivered = { _context: main };
  const utility = {
    injectedScript: async () => ({
      evaluateHandle: async (query, args) => ({
        asElement: () => query({ querySelector: (parsed, root) => {
          assert.equal(root, opener);
          assert.equal(parsed.parts.length, 1);
          return engine.queryAll(root, parsed.parts[0].body)[0];
        } }, args) ? delivered : null,
      }),
    }),
  };
  const frame = {
    _page: { browserContext: { _options: {}, selectors: () => serverSelectors } },
    _context: async world => world === 'utility' ? utility : main,
    _mainContext: async () => main,
  };
  frame.selectors = new FrameSelectors(frame);
  const opener = Object.assign(new HTMLElement(), {
    _frame: frame, isConnected: true, dispatchEvent() { assert.fail('candidate intercepted an event'); },
  });
  const handle = { _elementChannel: { querySelector: async ({ selector }) => ({
    element: { _object: await ServerHandle.prototype.querySelector.call(opener, selector) },
  }) } };
  assert.equal(await ClientHandle.prototype.$.call(handle, definition.name + '=' + signal), delivered);
  assert.deepEqual(sent, []);
  click({ isTrusted: false, composedPath: () => [opener] });
  click({ isTrusted: true, composedPath: () => [new HTMLElement()] });
  assert.deepEqual(sent, []);
  click({ isTrusted: true, composedPath: () => [opener] });
  assert.deepEqual(sent, [signal]);
  assert.equal(click, undefined);
});

test('image policy registration preserves the legacy policy used by the rollback release', async t => {
  const fixture = { start: '/conversations/C-TST-1', target: '/conversations/C-TST-1',
    recipe: 'a'.repeat(64), sourceSha256: 'b'.repeat(64),
    responses: [{ op: 'session_view', request: { sessionId: 'invented' }, reply: { head: {} }, required: true }] };
  const scope = 'pages/conversations/example:default';
  const v1 = Buffer.from(JSON.stringify({ version: 1, paths: [], cases: { [scope]: { ...fixture, flow: 'direct', landmark: 'main' } } }));
  const files = new Map([['/etc/fleet-design-verifier/parity.json', v1]]);
  const read = path => {
    if (!files.has(path)) throw Object.assign(new Error('fixture absent'), { code: 'ENOENT' });
    return files.get(path);
  };
  const legacy = loadPolicy(read);
  const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aZ9sAAAAASUVORK5CYII=';
  const v2 = '/etc/fleet-design-verifier/parity-v2.json';
  const image = { ...fixture, flow: 'image-open', surface: 'conversation', entry: 'thumbnail',
    resultTitle: 'Invented', resultCode: 'R-TST-1', image: 'sample',
    responses: [...fixture.responses, { op: 'entity_refs', request: {}, reply: {}, required: true }] };
  const policy = { version: 2, paths: [], cases: { ...legacy.cases, 'pages/conversations/example:image-open': image },
    images: { sample: { path: '/api/results/invented', png, sha256: 'f86b5f3ad5f392fbfcd6915312c28ffeccd37adbd20bd5d02e4095c89711f26c' } } };
  files.set(v2, Buffer.from(JSON.stringify(policy)));
  const registered = loadPolicy(read);
  assert.notEqual(registered.hash, legacy.hash);
  assert.equal(registered.cases['pages/conversations/example:image-open'].flow, 'image-open');
  // The previous release only reads parity.json. Its input should be byte-for-byte identical.
  assert.deepEqual(read('/etc/fleet-design-verifier/parity.json'), v1);
  for (const cases of [registered.cases, JSON.parse(read('/etc/fleet-design-verifier/parity.json')).cases]) {
    const site = await openSite({ '/index.html': Buffer.from('<main>Legacy</main>').toString('base64') }, cases[scope]);
    t.after(() => site.close());
    assert.equal(await (await fetch(site.origin + fixture.start)).text(), '<main>Legacy</main>');
    assert.deepEqual(await (await fetch(site.origin + '/api/ops/session_view',
      { method: 'POST', body: JSON.stringify(fixture.responses[0].request) })).json(), { head: {} });
    assert.deepEqual(site.unmet(), []);
  }
  files.set(v2, v1);
  assert.throws(() => loadPolicy(read), /Invalid protected app route policy/);
  files.delete(v2);
  assert.equal(loadPolicy(read).hash, legacy.hash);
});

// Both protected parity and designer replay must open the approved Details panel.
test('task-details renderer opens Details for protected and designer captures', async () => {
  const source = readFileSync(new URL('../../deploy/design-verifier/worker/render.mjs', import.meta.url), 'utf8');
  const match = source.match(/if \(scenario\.flow === 'task-details'\) \{[\s\S]*?\n      \}/);
  assert.ok(match, 'task-details is not gated on designer');
  for (const designer of [false, true]) {
    const actions = [];
    const page = { locator(selector) {
      assert.equal(selector, '[data-ui=detail]');
      return { getByRole(role, options) {
        assert.equal(options.name, 'Details');
        return { click: async () => actions.push(role + ':click'), waitFor: async () => actions.push(role + ':visible') };
      } };
    } };
    await runInNewContext('(async () => { ' + match[0] + ' })()', { page, scenario: { flow: 'task-details' }, designer });
    assert.deepEqual(actions, ['tab:click', 'tabpanel:visible']);
  }
});

// T-FLT-1139: the version-2 loader accepts the task-details flow with the strictness of the other flows.
test('version-2 policy loads task-details and rejects malformed ones', () => {
  const route = '/projects/TST/tasks/T-TST-1';
  const base = { start: route, target: route, flow: 'task-details', landmark: 'main',
    recipe: 'a'.repeat(64), sourceSha256: 'b'.repeat(64),
    responses: [{ op: 'task_get', request: {}, reply: {}, required: true }, { op: 'boot', request: {}, reply: {}, required: true }] };
  const load = changed => loadPolicy(() => JSON.stringify({ version: 2, paths: [],
    cases: { 'pages/tasks/app-shell:details': { ...base, ...changed } } }));
  assert.equal(load({}).cases['pages/tasks/app-shell:details'].flow, 'task-details');
  for (const changed of [
    { target: '/projects/TST/tasks/T-TST-2' }, { start: '/conversations/C-TST-1', target: '/conversations/C-TST-1' },
    { start: route + '/extra', target: route + '/extra' }, { start: route + '?tab=details', target: route + '?tab=details' },
    { start: '/projects/TST/tasks/INVALID', target: '/projects/TST/tasks/INVALID' },
    { recipe: 'bad' }, { sourceSha256: 'bad' }, { responses: [{ op: 'boot', reply: {}, required: true }] },
    { start: '/projects/TST/tasks', target: '/projects/TST/tasks' }, { landmark: '' },
    { responses: base.responses.slice(1) }, { responses: base.responses.slice(0, 1) },
    { responses: base.responses.map(r => ({ ...r, required: false })) },
  ]) assert.throws(() => load(changed), /Invalid protected app route policy/, JSON.stringify(changed));
});

// T-FLT-1128 acceptance 4: exact lines keep working for rendered-app files, including allowlisted ones outside
// app/src, and override the rule; an outside file the app only imports can map to no visual case.
test('exact parity lines override the rendered-app rule', async () => {
  const scope = 'pages/conversations/example:default';
  const scenario = { start: '/conversations/C-TST-1', target: '/conversations/C-TST-1', flow: 'direct', landmark: 'main',
    recipe: 'a'.repeat(64), sourceSha256: 'b'.repeat(64),
    responses: [{ op: 'session_view', request: { sessionId: 'invented' }, reply: { head: {} }, required: true }] };
  const before = '100644:' + '1'.repeat(64), after = '100644:' + '2'.repeat(64);
  const line = (path, cases) => ({ path, before, after, cases, reason: 'fixture line' });
  const lines = [line('app/sw.js', [scope]), line('package.json', [scope]), line('packages/ui/src/tokens.ts', [scope]),
    line('docs/design-system/tokens.md', [scope]), line('app/src/README.md', [scope]), line('contracts/shared.ts', []),
    line('contracts/visual.ts', [scope])];
  const policy = Buffer.from(JSON.stringify({ version: 1, paths: lines, cases: { [scope]: scenario } }));
  const read = path => {
    if (path === '/etc/fleet-design-verifier/parity.json') return policy;
    throw Object.assign(new Error('fixture absent'), { code: 'ENOENT' });
  };
  const head = 'c'.repeat(40);
  const git = { diffBase: async () => 'd'.repeat(40), fingerprint: async rev => rev === head ? after : before };
  const measure = async paths => ({ ...(await measureImpact({ head }, paths, git, {}, read)).paths });
  const mapped = ['app/sw.js', 'package.json', 'packages/ui/src/tokens.ts', 'docs/design-system/tokens.md', 'app/src/README.md'];
  assert.deepEqual(await measure(mapped), Object.fromEntries(mapped.map(path => [path, [scope]])));
  assert.deepEqual(await measure(['app/README.md', 'contracts/shared.ts']), { 'app/README.md': [], 'contracts/shared.ts': [] });
  await assert.rejects(measure(['contracts/visual.ts']), /normal app fixture does not execute this visual input: contracts\/visual\.ts/);
  await assert.rejects(measure(['app/src/a.tsx']), /no matching content mapping for app\/src\/a\.tsx/);
});

// T-FLT-1128: the Git worker walks the exact head's tree, not the working copy.
test('the verifier repository lists outside files the app imports at one head', async t => {
  const path = mkdtempSync(join(tmpdir(), 'fleet-app-imports-'));
  t.after(() => rmSync(path, { recursive: true, force: true }));
  const run = (...args) => execFileSync('git', args, { cwd: path, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
  run('init', '-q', '-b', 'main');
  run('config', 'user.email', 'verifier-fixture@example.invalid');
  run('config', 'user.name', 'Verifier fixture');
  for (const dir of ['app/src', 'contracts', 'deploy']) mkdirSync(join(path, dir), { recursive: true });
  writeFileSync(join(path, 'app/src/main.tsx'), "import { x } from '../../contracts/shared';\nexport default x;\n");
  writeFileSync(join(path, 'contracts/shared.ts'), "export const x = 1;\n");
  writeFileSync(join(path, 'deploy/run.mjs'), "import '../contracts/other.ts';\n");
  writeFileSync(join(path, 'contracts/other.ts'), "export {};\n");
  run('add', '.');
  run('commit', '-qm', 'fixture');
  const head = run('rev-parse', 'HEAD');
  const git = openRepository(path);
  execFileSync('git', ['fetch', '-q', '--no-tags', path, '+refs/heads/*:refs/heads/*'], { cwd: git.dir, stdio: 'ignore' });
  // The isolated Git worker fails closed when a descendant outlives it: the parser must leave no child process.
  const children = () => spawnSync('pgrep', ['-P', String(process.pid)], { encoding: 'utf8' }).stdout.split('\n').filter(Boolean).sort();
  const before = children();
  assert.deepEqual(await git.appImports(head), ['contracts/shared.ts']);
  assert.deepEqual(children(), before);
  assert.deepEqual(await openAsyncRepository(path).appImports(head), ['contracts/shared.ts']);
  // T-FLT-1136: an unparsable source hides its imports, so the change needs design review and the reason names the file.
  writeFileSync(join(path, 'app/src/bad.tsx'), "import '../../contracts/other.ts'; const = ;\n");
  run('add', '.');
  run('commit', '-qm', 'unparsable');
  execFileSync('git', ['fetch', '-q', '--no-tags', path, '+refs/heads/*:refs/heads/*'], { cwd: git.dir, stdio: 'ignore' });
  await assert.rejects(git.appImports(run('rev-parse', 'HEAD')), error => error instanceof DesignBlocked && /app\/src\/bad\.tsx/.test(error.message));
});

// T-FLT-1136: `.gitattributes` is nonvisual by rule because the verifier blocks every candidate whose attributes can change
// the bytes `git archive` exports. Merge and diff attributes pass; each content-changing attribute blocks, naming the file.
test('Git attributes that change exported bytes need design review on every candidate', async t => {
  for (const line of ['a export-ignore', 'a export-subst', '* text', '*.css eol=crlf', 'a crlf', 'a -text', 'a ident',
    'a filter=lfs', 'a working-tree-encoding=UTF-16', '[attr]crlfy text eol=crlf', '  "a b" ident'])
    assert.equal(changesExport('# note\n' + line + '\n'), true, line);
  for (const text of ['docs/design-system/decisions.md merge=union\n', '*.png binary\n*.go diff=golang\n', '# text eol=crlf\n',
    'text merge=union\n', 'a linguist-generated textual=1\n', ''])
    assert.equal(changesExport(text), false, text);

  const path = mkdtempSync(join(tmpdir(), 'fleet-git-attributes-'));
  t.after(() => rmSync(path, { recursive: true, force: true }));
  const run = (...args) => execFileSync('git', args, { cwd: path, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
  run('init', '-q', '-b', 'main');
  run('config', 'user.email', 'verifier-fixture@example.invalid');
  run('config', 'user.name', 'Verifier fixture');
  mkdirSync(join(path, 'app/src'), { recursive: true });
  mkdirSync(join(path, 'go'));
  writeFileSync(join(path, 'app/src/main.css'), 'a { color: red; }\n');
  const commit = (file, text) => {
    writeFileSync(join(path, file), text);
    run('add', '.');
    run('commit', '-qm', file);
    return run('rev-parse', 'HEAD');
  };
  const git = openRepository(path);
  const fetch = () => execFileSync('git', ['fetch', '-q', '--no-tags', path, '+refs/heads/*:refs/heads/*'], { cwd: git.dir, stdio: 'ignore' });
  const merge = commit('.gitattributes', 'docs/design-system/decisions.md merge=union\n');
  const crlf = commit('.gitattributes', '*.css text eol=crlf\n');
  // The threat is real: this attribute rewrites the app's CSS in the archive the render build reads.
  assert.match(run('archive', '--format=tar', crlf), /color: red; \}\r\n/);
  run('branch', 'crlf');
  run('reset', '-q', '--hard', merge);
  const nested = commit('go/.gitattributes', 'ui.go ident\n');
  fetch();
  assert.deepEqual(await git.appImports(merge), []);
  validateArchiveTree((...args) => execFileSync('git', args, { cwd: git.dir }), merge, {});
  for (const [head, file] of [[crlf, '.gitattributes'], [nested, 'go/.gitattributes']]) {
    const named = error => error instanceof DesignBlocked && error.message.endsWith(': ' + file);
    await assert.rejects(git.appImports(head), named);
    await assert.rejects(openAsyncRepository(path).appImports(head), error => error.message.endsWith(': ' + file));
    assert.throws(() => validateArchiveTree((...args) => execFileSync('git', args, { cwd: git.dir }), head, {}), DesignBlocked);
  }
});

// T-FLT-181: exercise the real Git diff, complete queue membership, disk receipts and Check Run adapter together.
// Fixture GitHub replies cannot qualify a live provider installation.
test('the verifier gives each original head its own receipt and fences the cumulative merge group', async t => {
  const path = mkdtempSync(join(tmpdir(), 'fleet-design-verifier-'));
  t.after(() => rmSync(path, { recursive: true, force: true }));
  const gitCommand = (dir, ...args) => execFileSync('git', args, { cwd: dir, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
  const work = (...args) => gitCommand(path, ...args);
  const commit = (file, body) => {
    writeFileSync(join(path, file), body);
    work('add', file);
    work('commit', '-qm', body);
    return work('rev-parse', 'HEAD');
  };
  work('init', '-q', '-b', 'main');
  work('config', 'user.email', 'verifier-fixture@example.invalid');
  work('config', 'user.name', 'Verifier fixture');
  const base = commit('README.md', 'base');
  work('switch', '-qc', 'first');
  const first = commit('README.md', 'first');
  work('switch', '-qc', 'unknown', base);
  const visualPath = 'app/src/standalone.tsx';
  mkdirSync(join(path, 'app/src'), { recursive: true });
  const second = commit(visualPath, 'export const unmapped = 1; // unmapped app change');
  work('switch', '-qc', 'second', base);
  mkdirSync(join(path, 'go/coordinator/queries'), { recursive: true });
  mkdirSync(join(path, 'docs'));
  commit('go/coordinator/telegram.go', 'backend Go change');
  commit('go/coordinator/queries/telegram.sql', 'backend SQL change');
  commit('docs/telegram.md', 'backend documentation change');
  mkdirSync(join(path, 'scripts'));
  commit('scripts/host-secret.sh', 'nonvisual script change');
  mkdirSync(join(path, 'deploy'));
  commit('deploy/standalone.sh', 'deployment change outside the rendered app');
  mkdirSync(join(path, 'tests'));
  const safeSecond = commit('tests/standalone.test.mjs', 'only test evidence');
  work('switch', '-qc', 'queue', base);
  work('merge', '-q', '--no-ff', 'first', '-m', 'Fleet first merge');
  const queuedFirst = work('rev-parse', 'HEAD');
  work('merge', '-q', '--no-ff', 'second', '-m', 'Fleet second merge');
  const head = work('rev-parse', 'HEAD');
  const ref = 'refs/heads/gh-readonly-queue/main/pr-2-' + queuedFirst;
  work('switch', 'first');
  const fresh = commit('README.md', 'first newer');

  const git = openRepository(path);
  gitCommand(git.dir, 'fetch', '-q', '--no-tags', path, '+refs/heads/*:refs/heads/*');
  const refRow = (ref, sha) => ({ ref, object: { type: 'commit', sha } });
  const pr = (number, oid) => ({ number, state: 'open', head: { sha: oid, ref: 'lane-' + number, repo: { id: repositoryId } },
    base: { sha: base, ref: 'main', repo: { id: repositoryId } } });
  const prs = [pr(1, first), pr(2, safeSecond), pr(3, second)];
  const merge = (sha, parent, original) => ({ sha, parents: [{ sha: parent }, { sha: original }],
    committer: { id: 19864447 }, commit: { verification: { verified: true } } });
  const runs = new Map();
  let runId = 0;
  let groupTrusted = true;
  let queueMemberLimit = 2;
  const mergeRule = { type: 'merge_queue', parameters: { merge_method: 'MERGE' } };
  let effectiveRules = () => [mergeRule];
  let mutateQueuePage = result => result;
  const api = async (endpoint, options) => {
    if (endpoint === '/graphql') {
      const restricted = options.body.query.includes('configuration');
      const cursor = options.body.variables.cursor;
      const members = prs.slice(0, queueMemberLimit);
      const hasNextPage = !cursor && members.length > 1;
      return mutateQueuePage({ ...(restricted && { errors: [{ type: 'FORBIDDEN', path: ['repository', 'mergeQueue', 'configuration'] }] }),
        data: { repository: { databaseId: repositoryId, nameWithOwner: 'taskqorg/fleet',
          mergeQueue: { entries: { totalCount: members.length, pageInfo: { hasNextPage, endCursor: 'page-two' },
            nodes: (cursor ? members.slice(1) : members.slice(0, 1)).map(({ number, head: { sha } }) => ({
              id: 'queued-' + number, pullRequest: { number, headRefOid: sha, baseRefName: 'main', state: 'OPEN' },
            })) } } } } }, cursor);
    }
    const request = new URL(endpoint, 'https://api.github.com');
    const pathname = request.pathname.slice(repo.length);
    if (pathname === '/rules/branches/main') return effectiveRules(request.searchParams.get('page'));
    if (pathname === '/pulls') return prs;
    if (pathname === '/pulls/1') return prs[0];
    if (pathname === '/pulls/2') return prs[1];
    if (pathname === '/pulls/3') return prs[2];
    if (pathname === '/git/matching-refs/heads/gh-readonly-queue/main/') return [refRow(ref, head)];
    if (pathname === '/git/ref/heads/main') return refRow('refs/heads/main', base);
    if (pathname === '/git/ref/' + ref.slice(5)) return refRow(ref, head);
    if (pathname === '/commits/' + queuedFirst) return merge(queuedFirst, base, first);
    if (pathname === '/commits/' + head) {
      const record = merge(head, queuedFirst, safeSecond);
      record.commit.verification.verified = groupTrusted;
      return record;
    }
    if (pathname === '/check-runs' || pathname.startsWith('/check-runs/')) {
      if (!options) return runs.get(Number(pathname.split('/').at(-1)));
      const current = options.method === 'PATCH' ? runs.get(Number(pathname.split('/').at(-1))) :
        { id: ++runId, app: { id: appId }, conclusion: null };
      Object.assign(current, options.body);
      runs.set(current.id, current);
      return current;
    }
    const sha = /^\/commits\/([a-f0-9]{40})\/check-runs$/.exec(pathname)?.[1];
    assert(sha, 'unhandled mock endpoint ' + endpoint);
    const current = [...runs.values()].findLast(run => run.head_sha === sha);
    return { total_count: current ? 1 : 0, check_runs: current ? [current] : [] };
  };
  const provider = githubCandidates(api);
  const checks = fleetDesignChecks(api, appId);
  const receipts = await receiptStore(path, 'd'.repeat(40), checks);
  const deps = { provider, git: openAsyncRepository(path), checks, receipts };
  const [firstPR, secondPR, unknown, group] = await provider.snapshot();
  const slots = join(path, 'git-fetch');
  writeFileSync(slots, 'fixture obstructs the first mkdir');
  const unavailable = await evaluate(group, deps);
  assert.equal(unavailable.conclusion, null);
  assert.equal(unavailable.evidenceState, 'unknown');
  assert.match(unavailable.reason, /could not confirm provider or local evidence/);
  unlinkSync(slots);
  const retried = await evaluate(group, deps);
  assert.equal(retried.conclusion, null);
  assert.match(retried.reason, /Waiting for a protected check on an original PR head/);
  assert.equal((await evaluate(firstPR, deps)).conclusion, 'success');
  assert.equal((await evaluate(group, deps)).conclusion, null);
  // T-FLT-441: the production impact reader receives ENOENT for both policy versions.
  let policyReads = 0;
  const withoutPolicy = { ...deps, runner: {
    impact: (event, paths, git, evidence) => measureImpact(event, paths, git, evidence, () => {
      policyReads++;
      throw Object.assign(new Error('fixture absent'), { code: 'ENOENT' });
    }),
  } };
  const backend = await evaluate(secondPR, withoutPolicy);
  assert.equal(backend.conclusion, 'success');
  assert.equal(backend.classification, 'nonvisual');
  assert.match(backend.reason, /no changed paths require protected normal-route review/);
  const grouped = await evaluate(group, withoutPolicy);
  assert.equal(grouped.conclusion, 'success');
  assert.equal(grouped.classification, 'nonvisual');
  assert.equal(policyReads, 0);
  // Prose in an app prefix needs no policy file; any other app path still waits for one.
  const noPolicyFile = () => { throw Object.assign(new Error('fixture absent'), { code: 'ENOENT' }); };
  assert.deepEqual((await measureImpact({}, ['app/README.md', 'packages/ui/src/README.md'], {}, {}, noPolicyFile)).paths,
    { 'app/README.md': [], 'packages/ui/src/README.md': [] });
  await assert.rejects(measureImpact({}, ['app/README.md', 'app/src/a.tsx'], {}, {}, noPolicyFile), /impact policy is absent/);
  const missingPolicy = await evaluate(unknown, withoutPolicy);
  assert.equal(missingPolicy.conclusion, null);
  assert.equal(missingPolicy.evidenceState, 'unknown');
  assert.equal(missingPolicy.reason, 'Protected normal-route impact policy is absent for ' + visualPath);
  assert.equal(policyReads, 2);
  assert.equal(grouped.head, head);
  assert.equal(grouped.appId, appId);
  const retained = JSON.parse(readFileSync(join(path, 'receipts', grouped.externalId + '.json'), 'utf8'));
  assert.equal(retained.evidence.queue.mergeMethod, 'MERGE');
  assert.equal((await evaluate(group, deps)).checkRunId, grouped.checkRunId);
  const candidate = await provider.readCandidate(group, git);
  const conflictingRule = { type: 'merge_queue', parameters: { merge_method: 'SQUASH' } };
  let ruleReads = 0;
  effectiveRules = () => [ruleReads++ === 0 ? mergeRule : conflictingRule];
  const drifted = await evaluate(group, deps);
  assert.equal(ruleReads, 2);
  assert.equal(drifted.conclusion, null);
  assert.notEqual(drifted.checkRunId, grouped.checkRunId);
  assert.match(drifted.reason, /one effective MERGE queue rule/);

  for (const rules of [[], [{ type: 'merge_queue' }], [conflictingRule], [mergeRule, mergeRule]]) {
    effectiveRules = () => rules;
    const pending = await evaluate(group, deps);
    assert.equal(pending.conclusion, null);
    assert.match(pending.reason, /one effective MERGE queue rule/);
  }
  effectiveRules = page => page === '1'
    ? [mergeRule, ...Array.from({ length: 99 }, () => ({ type: 'deletion' }))]
    : [conflictingRule];
  assert.equal((await evaluate(group, deps)).conclusion, null);
  effectiveRules = () => { throw Object.assign(new Error('Forbidden'), { status: 403 }); };
  assert.equal((await evaluate(group, deps)).conclusion, null);

  effectiveRules = () => [mergeRule];

  mutateQueuePage = (result, cursor) => cursor ? { ...result, errors: [{ type: 'FORBIDDEN' }] } : result;
  assert.match((await evaluate(group, deps)).reason, /did not confirm the live merge queue/);
  // Queue-unconfirmed retry path: the same expiry rule concludes it.
  const queueExpired = await evaluate(group, { ...deps, now: () => Date.now() + 16 * 60_000 });
  assert.equal(queueExpired.conclusion, 'action_required');
  assert.match(queueExpired.reason, /did not confirm the live merge queue.*no conclusion after 15 min/);
  mutateQueuePage = (result, cursor) => {
    if (cursor) result.data.repository.mergeQueue.entries.totalCount++;
    return result;
  };
  assert.match((await evaluate(group, deps)).reason, /inconsistent merge queue count/);
  mutateQueuePage = result => result;

  queueMemberLimit = 1;
  await assert.rejects(provider.assertCurrent(group, candidate), /left the queue/);
  queueMemberLimit = 2;
  groupTrusted = false;
  assert.equal((await evaluate(group, deps)).conclusion, null);
  const unconfigured = await evaluate(unknown, { ...deps, fleet: { evidence: async () => {
    assert.fail('Unknown impact must not request owner evidence');
  } } });
  assert.equal(unconfigured.conclusion, null);
  assert.equal(unconfigured.evidenceState, 'unknown');
  assert.match(unconfigured.reason, /impact review is unconfigured/);
  const unmapped = await evaluate(unknown, { ...deps, runner: {
    impact: event => ({ ...event, paths: {} }),
  } });
  assert.equal(unmapped.conclusion, null);
  assert.match(unmapped.reason, /visual impact is unverified/);
  const nonvisual = await evaluate(unknown, { ...deps, runner: {
    impact: (event, paths) => ({ ...event, paths: Object.fromEntries(paths.map(path => [path, []])) }),
  } });
  assert.equal(nonvisual.conclusion, 'success');
  assert.equal(nonvisual.classification, 'nonvisual');
  const stopped = new AbortController(); stopped.abort();
  let stoppedWrites = 0;
  await assert.rejects(evaluate(unknown, { ...deps, signal: stopped.signal,
    checks: { publish: async () => { stoppedWrites++; } } }), /Verifier stopped/);
  assert.equal(stoppedWrites, 0);
  const gitStop = new AbortController();
  const stalled = { ...deps.git, ensure: () => runGitProcess(process.execPath,
    ['-e', 'setTimeout(() => {}, 10000)'], { signal: gitStop.signal }) };
  const pendingGit = evaluate(unknown, { ...deps, git: stalled, signal: gitStop.signal,
    checks: { publish: async () => { stoppedWrites++; } } });
  setTimeout(() => gitStop.abort(), 150);
  await assert.rejects(pendingGit, /Verifier stopped/);
  assert.equal(stoppedWrites, 0);
  const during = new AbortController();
  await assert.rejects(evaluate(unknown, { ...deps, signal: during.signal,
    checks: { publish: async (_head, _id, _conclusion, _summary, assertCurrent) => {
      during.abort(); await assertCurrent(); stoppedWrites++;
    } } }), /Verifier stopped/);
  assert.equal(stoppedWrites, 0);


  const pendingRenderer = await evaluate(unknown, { ...deps, rendererPending: true });
  assert.equal(pendingRenderer.conclusion, null);
  assert.match(pendingRenderer.reason, /temporarily unavailable/);
  const outage = cases => ({ impact: (event, paths) => ({ ...event, policy: {}, paths: Object.fromEntries(paths.map(path => [path, cases])) }),
    policyIsCurrent: () => true });
  const nonvisualDown = await evaluate(unknown, { ...deps, outage: outage([]), rendererFailure: 'probe failed' });
  assert.equal(nonvisualDown.conclusion, 'success'); // a nonvisual change stays nonvisual during an outage
  assert.equal(nonvisualDown.classification, 'nonvisual');
  const down = await evaluate(unknown, { ...deps, outage: outage(['pages/conversations/detail:default']), rendererFailure: 'Isolated renderer runtime or Chromium probe failed: Protected VM identity does not match this signed release' });
  assert.equal(down.conclusion, 'action_required');
  assert.match(down.reason, /Visual parity is unavailable: .*Protected VM identity does not match/);
  // T-FLT-1128: prose in an app prefix reads the policy while the renderer is absent; an exact line selecting a
  // visual case keeps the check pending instead of passing as nonvisual.
  const proseGit = { ...deps.git, changes: async () => ['app/src/README.md'] };
  const proseVisual = await evaluate(unknown, { ...deps, git: proseGit, rendererPending: true, outage: outage(['pages/conversations/detail:default']) });
  assert.equal(proseVisual.conclusion, null);
  assert.match(proseVisual.reason, /temporarily unavailable/);
  const proseNoLine = await evaluate(unknown, { ...deps, git: proseGit, rendererPending: true, outage: outage([]) });
  assert.equal(proseNoLine.conclusion, 'success');
  assert.equal(proseNoLine.classification, 'nonvisual');
  // An outside file is nonvisual unless the head's import walk reaches it; reached, it needs protected review.
  const outsideGit = imports => ({ ...deps.git, changes: async () => ['contracts/shared.ts'], appImports: async () => imports });
  const outsideFree = await evaluate(unknown, { ...deps, git: outsideGit([]) });
  assert.equal(outsideFree.conclusion, 'success');
  assert.equal(outsideFree.classification, 'nonvisual');
  const outsideImported = await evaluate(unknown, { ...deps, git: outsideGit(['contracts/shared.ts']) });
  assert.equal(outsideImported.conclusion, null);
  assert.match(outsideImported.reason, /impact review is unconfigured/);
  // Failure table: Git and Fleet failures are not renderer outages and stay pending.
  const gitDown = await evaluate(unknown, { ...deps, git: { ...deps.git, ensure: async () => { throw new Error('git exploded'); } } });
  assert.equal(gitDown.conclusion, null);
  const fleetDown = await evaluate(unknown, { ...deps, runner: { impact: (event, paths) => ({ ...event, policy: {}, paths: { [paths[0]]: ['pages/conversations/detail:default'] } }) },
    fleet: { evidence: async () => { throw new Error('Fleet returned 503'); } } });
  assert.equal(fleetDown.conclusion, null);
  // The 15-minute clock is the verifier's own record per head (the mock runs carry no started_at).
  await evaluate(unknown, { ...deps, rendererPending: true }); // opens the run the clock below measures
  const later = Date.now() + 16 * 60_000;
  const expired = await evaluate(unknown, { ...deps, rendererPending: true, now: () => later });
  assert.equal(expired.conclusion, 'action_required');
  assert.match(expired.reason, /temporarily unavailable.*no conclusion after 15 min/);
  const kept = await evaluate(unknown, { ...deps, rendererPending: true, now: () => later + 1000 });
  assert.equal(kept.checkRunId, expired.checkRunId);
  assert.equal(kept.conclusion, 'action_required');
  // A different cause after the conclusion opens a new pending run with a new clock.
  const changed = await evaluate(unknown, { ...deps, now: () => later + 2000 });
  assert.equal(changed.conclusion, null);
  assert.match(changed.reason, /unconfigured/);
  assert.notEqual(changed.checkRunId, expired.checkRunId);
  // A direct conclusion (renderer outage) ends the pending run: a later new wait cause opens a new clock.
  const outageDown = await evaluate(unknown, { ...deps, outage: outage(['pages/conversations/detail:default']),
    rendererFailure: 'probe failed', now: () => later + 3000 });
  assert.equal(outageDown.conclusion, 'action_required');
  const afterDown = await evaluate(unknown, { ...deps, now: () => later + 3000 + 16 * 60_000 });
  assert.equal(afterDown.conclusion, null);
  assert.match(afterDown.reason, /unconfigured/);
  // A failed local readback after a direct conclusion still ends the pending record.
  const rbNow = later + 40 * 60_000;
  await evaluate(unknown, { ...deps, rendererPending: true, now: () => rbNow });
  await assert.rejects(evaluate(unknown, { ...deps, outage: outage(['pages/conversations/detail:default']), rendererFailure: 'probe failed',
    now: () => rbNow, receipts: { ...deps.receipts, recordReadback: async () => { throw new Error('disk full'); } } }), /disk full/);
  assert.equal(await deps.receipts.readPending(unknown.head), null);
  const runner = {
    impact: (event, paths) => ({ ...event, policy: {}, paths: { [paths[0]]: ['pages/conversations/detail:default'] } }),
  };
  const absent = await evaluate(unknown, { ...deps, runner, fleet: { evidence: async () => null } });
  assert.equal(absent.conclusion, 'failure');
  assert.equal(absent.evidenceState, 'absent');
  const stale = await evaluate(unknown, { ...deps, runner, fleet: { evidence: async () => {
    throw new DesignBlocked('Incompatible selected decision');
  } } });
  assert.equal(stale.conclusion, 'failure');
  assert.equal(stale.evidenceState, 'blocked');
  assert.notEqual(stale.externalId, absent.externalId);
  prs[0] = pr(1, fresh);
  await assert.rejects(evaluate(firstPR, deps), /source, head or base changed/);
  const [newEvent] = await provider.snapshot();
  const newResult = await evaluate(newEvent, deps);
  assert.equal(newResult.head, fresh);
  assert.equal(newResult.conclusion, 'success');
});

test('the isolated app origin serves only the registered routes and exact fixture requests', async () => {
  const site = await openSite({ '/index.html': Buffer.from('<div id="app"></div>').toString('base64') }, {
    start: '/library/bots/B-FLT-1', target: '/conversations/C-FLT-1', forbiddenOps: ['sessions_list'],
    responses: [{ op: 'session_view', request: { sessionId: 'fixture', limit: 2 }, reply: { title: 'Fixture' }, required: true }],
  });
  try {
    assert.deepEqual(site.unmet(), ['session_view']);
    assert.equal((await fetch(site.origin + '/library/bots/B-FLT-1')).status, 200);
    assert.equal((await fetch(site.origin + '/conversations/C-FLT-1')).status, 200);
    assert.equal((await fetch(site.origin + '/conversations/another')).status, 404);
    const post = (op, request) => fetch(site.origin + '/api/ops/' + op, { method: 'POST', body: JSON.stringify(request) });
    assert.equal((await post('session_view', { sessionId: 'another', limit: 2 })).status, 404);
    assert.deepEqual(await (await post('session_view', { limit: 2, sessionId: 'fixture' })).json(), { title: 'Fixture' });
    assert.deepEqual(site.unmet(), []);
    assert.deepEqual([...site.missing], ['session_view']);
    const stream = await fetch(site.origin + '/api/stream?cursor=0');
    const reader = stream.body.getReader();
    assert.match(Buffer.from((await reader.read()).value).toString(), /event: ready/);
    await reader.cancel();
  } finally {
    await site.close();
  }
});

test('only a root-owned systemd credential accepts the service ACL mode', () => {
  const systemdFile = '/run/credentials/fleet-design-verifier.service/github-app.pem';
  const credential = mode => ({ uid: 0, gid: 0, mode, isFile: () => true });
  assert.equal(designCredentialIsPrivate(systemdFile, credential(0o440)), true);
  assert.equal(designCredentialIsPrivate(systemdFile, { ...credential(0o440), uid: 1000 }), false);
  assert.equal(designCredentialIsPrivate('/somewhere/github-app.pem', credential(0o440)), false);
  assert.equal(designCredentialIsPrivate(systemdFile, credential(0o460)), false);
  assert.equal(designCredentialIsPrivate(systemdFile, credential(0o444)), false);
  assert.equal(designCredentialIsPrivate('/somewhere/github-app.pem', credential(0o600)), true);
});

test('a restarted issuer reacquires a short-lived installation token and closes only its own access', async () => {
  const auth = { issued: 0, revoked: [] };
  const options = {
    connect: async () => ({ token: ++auth.issued, expires: Date.now() + 90_000, authenticatedAt: 1, keyFingerprint: 'fixture' }),
    send: async (endpoint, token, request) => {
      if (request?.method === 'DELETE') auth.revoked.push(token);
      return endpoint === '/fixture' ? token : null;
    },
  };
  let client = fleetDesignGitHub({}, options);
  assert.equal(await client('/fixture'), 1);
  assert.equal(await client('/fixture'), 1);
  await client.close();
  assert.equal(client.authentication(), undefined);
  client = fleetDesignGitHub({}, options);
  assert.equal(await client('/fixture'), 2);
  await client.close();
  assert.deepEqual(auth, { issued: 2, revoked: [1, 2] });
});

test('stopping during token renewal never starts the check write and revokes a late token', async () => {
  const stop = new AbortController(), calls = [];
  let started, finish;
  const entered = new Promise(resolve => { started = resolve; });
  const client = fleetDesignGitHub({}, { signal: stop.signal,
    connect: async () => { started(); return new Promise(resolve => { finish = resolve; }); },
    send: async (path, token, options) => { calls.push({ path, token, method: options.method }); },
  });
  const write = client('/repos/taskqorg/fleet/check-runs', { method: 'POST', body: {} });
  await entered; stop.abort();
  await assert.rejects(write);
  finish({ token: 'late-fixture', expires: Date.now() + 90_000 });
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(calls, [{ path: '/installation/token', token: 'late-fixture', method: 'DELETE' }]);
});

test('stopping a stalled provider request releases the poll and revokes its token', async () => {
  const stop = new AbortController(), calls = [];
  let entered;
  const started = new Promise(resolve => { entered = resolve; });
  const client = fleetDesignGitHub({}, { signal: stop.signal,
    connect: async () => ({ token: 'fixture', expires: Date.now() + 90_000 }),
    send: async (path, token, options) => {
      calls.push({ path, token, method: options.method });
      if (options.method !== 'DELETE') { entered(); return new Promise(() => {}); }
    },
  });
  const request = client('/fixture'); await started; stop.abort();
  await assert.rejects(request);
  await client.close();
  assert.deepEqual(calls.at(-1), { path: '/installation/token', token: 'fixture', method: 'DELETE' });
});

test('GitHub renews and reads under independent budgets with the service stop signal', async t => {
  const stop = new AbortController();
  const timeout = t.mock.method(AbortSignal, 'timeout');
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    assert.equal(url, 'https://api.github.com/fixture');
    assert.equal(options.signal.aborted, false);
    return { ok: true, status: 200, json: async () => ({ ready: true }) };
  });
  const api = fleetDesignGitHub({}, { signal: stop.signal, connect: async (_, signal) => {
    assert.equal(signal, stop.signal);
    assert.equal(timeout.mock.callCount(), 0);
    return { token: 'invented', expires: Date.now() + 120_000 };
  } });
  assert.deepEqual(await api('/fixture'), { ready: true });
  assert.deepEqual(timeout.mock.calls.map(call => call.arguments[0]), [30_000, 30_000]);
});

test('stopping cancels an in-flight Fleet evidence request', async t => {
  const { fleetVerifierClient } = await import('../../deploy/design-verifier/fleet.mjs');
  const dir = mkdtempSync(join(tmpdir(), 'fleet-evidence-stop-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  writeFileSync(join(dir, 'fleet-access.json'), JSON.stringify({ clientId: 'invented-id', clientSecret: 'invented-secret' }), { mode: 0o600 });
  const stop = new AbortController();
  let entered;
  const started = new Promise(resolve => { entered = resolve; });
  const client = await fleetVerifierClient(dir, (_url, options) => new Promise((_, reject) => {
    entered(); options.signal.addEventListener('abort', () => reject(options.signal.reason), { once: true });
  }), { signal: stop.signal });
  const probe = client.probe(); await started; stop.abort();
  await assert.rejects(probe);
});

test('token revocation is bounded even when the provider transport stalls', async () => {
  const client = fleetDesignGitHub({}, {
    connect: async () => ({ token: 'fixture', expires: Date.now() + 90_000 }),
    send: async (_path, _token, options) => options.method === 'DELETE' ? new Promise(() => {}) : {},
  });
  await client('/fixture');
  const started = Date.now();
  await assert.rejects(client.close(), /revocation|timeout|abort/i);
  assert.ok(Date.now() - started < 5000);
});

test('final Fleet stop observation uses a fresh bounded signal', async t => {
  const { fleetVerifierClient } = await import('../../deploy/design-verifier/fleet.mjs');
  const dir = mkdtempSync(join(tmpdir(), 'fleet-stop-observation-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  writeFileSync(join(dir, 'fleet-access.json'), JSON.stringify({ clientId: 'invented', clientSecret: 'invented' }), { mode: 0o600 });
  const stop = new AbortController(); stop.abort(); const calls = [];
  const timeout = t.mock.method(AbortSignal, 'timeout');
  const client = await fleetVerifierClient(dir, async (url, options) => {
    calls.push({ url, body: JSON.parse(options.body), aborted: options.signal.aborted });
    return { ok: true, json: async () => ({ ok: true }) };
  }, { signal: stop.signal });
  await assert.rejects(client.observe({ kind:'provider', state:'unknown', revision:'a'.repeat(40) }));
  await client.observe({ kind:'provider', state:'unknown', revision:'a'.repeat(40) }, { signal: AbortSignal.timeout(1000) });
  assert.equal(calls.length, 1); assert.equal(calls[0].aborted, false); assert.equal(calls[0].body.state, 'unknown');
  assert.deepEqual(timeout.mock.calls.map(call => call.arguments[0]), [30_000, 1_000, 30_000]);
});

test('lost mint response emits uncertainty without claiming token revocation', async () => {
  const { mintDesignToken } = await import('../../packages/ui/scripts/design-github-checks.mjs');
  const lines = [], original = console.error;
  console.error = line => lines.push(String(line));
  try {
    await assert.rejects(mintDesignToken(async () => { throw Error('connection lost'); }, '/fixture', 'redacted', {}));
    assert.match(lines[0], /issuance outcome unconfirmed/);
    assert.doesNotMatch(lines[0], /revoked/);
    lines.length = 0;
    await assert.rejects(mintDesignToken(async () => { throw Object.assign(Error('refused'), { status:403 }); }, '/fixture', 'redacted', {}));
    assert.equal(lines.length, 0);
    await assert.rejects(mintDesignToken(async () => { throw Object.assign(Error('server failed'), { status:503 }); }, '/fixture', 'redacted', {}));
    assert.match(lines[0], /issuance outcome unconfirmed/);
  } finally { console.error = original; }
});

test('plain errors from different sites are different causes', async () => {
  const { causeKey } = await import('../../deploy/design-verifier/provider.mjs');
  const a = () => new Error('HTTP 503');
  const b = () => new Error('HTTP 503');
  assert.notEqual(causeKey(a()), causeKey(b()));
  assert.equal(causeKey(Object.assign(new Error('x'), { key: 'named' })), 'named');
});

test('a cause key names no line number, so a redeploy that moves code keeps the cause', async () => {
  const { causeKey, siteOf, VerificationWait } = await import('../../deploy/design-verifier/provider.mjs');
  const frame = line => `Error: x\n    at async Object.snapshot (file:///opt/fleet/deploy/design-verifier/provider.mjs:${line}:7)\n    at poll (file:///opt/fleet/s.mjs:1:1)`;
  assert.equal(siteOf(frame(59)), siteOf(frame(171)));
  assert.equal(siteOf(frame(59)), 'provider.mjs#Object.snapshot');
  assert.equal(siteOf('Error: x\n    at file:///opt/fleet/deploy/design-verifier/git.mjs:12:3'), 'git.mjs#anonymous');
  const moved = (line, error) => Object.assign(error, { stack: frame(line) });
  assert.equal(causeKey(moved(59, new TypeError('a'))), causeKey(moved(171, new TypeError('b'))));
  const keyless = () => new VerificationWait('waiting');
  assert.doesNotMatch(keyless().key, /:\d+/);
  assert.equal(keyless().key, 'VerificationWait@design-verifier.test.mjs#keyless');
  // A wait site names its cause; options and a cause are both accepted.
  const inner = new Error('inner');
  const named = new VerificationWait('w', { key: 'named', cause: inner });
  assert.equal(named.key, 'named'); assert.equal(named.cause, inner);
  assert.equal(new VerificationWait('w', 'k', inner).cause, inner);
});

test('every wait site in the verifier names its cause key', () => {
  const root = new URL('../../deploy/design-verifier/', import.meta.url);
  for (const file of ['provider.mjs', 'git.mjs', 'git-isolated.mjs', 'parity.mjs', 'vm-backend.mjs', 'verifier.mjs', 'renderer-state.mjs']) {
    const text = readFileSync(new URL(file, root), 'utf8');
    for (const match of text.matchAll(/new (?:VerificationWait|RendererUnavailable|QueueModeUnconfirmed)\(([^;]*?)\)[;)]/gs)) {
      if (match[0].includes('VerificationWait(message, key)')) continue;
      assert.match(match[1], /^(?:[^,]|\([^)]*\))+,\s*(?:'[a-z-]+:?'|\{ key: |typeof reply\.key)/, `${file}: ${match[0].slice(0, 120)}`);
    }
    for (const match of text.matchAll(/requireFact\(([^,]*),/g)) if (match[1] !== 'key') assert.match(match[1], /^'[a-z-]+'$/, `${file}: ${match[0]}`);
  }
});

test('an over-limit summary keeps its whole clock note', async t => {
  const { withSuffix } = await import('../../deploy/design-verifier/verifier.mjs');
  const long = 'x'.repeat(600);
  const cut = withSuffix(long, ' (the pending clock is unavailable)');
  assert.equal(cut.length, 400);
  assert.ok(cut.endsWith(' (the pending clock is unavailable)'));
  assert.equal(withSuffix('short', ' (note)'), 'short (note)');
  const path = mkdtempSync(join(tmpdir(), 'fleet-pending-long-'));
  t.after(() => rmSync(path, { recursive: true, force: true }));
  const receipts = await receiptStore(path, 'e'.repeat(40), {});
  const head = 'c'.repeat(40);
  assert.equal((await settlePending(receipts, head, 'k', long, 1_000_000)).conclusion, null);
  const expired = await settlePending(receipts, head, 'k', long, 1_000_000 + PENDING_LIMIT_MS);
  assert.equal(expired.conclusion, 'action_required');
  assert.ok(expired.reason.endsWith(`(no conclusion after ${PENDING_LIMIT_MS / 60_000} min)`), expired.reason);
  const broken = { ...receipts, readPending: async () => { throw new Error('disk'); } };
  assert.ok((await settlePending(broken, head, 'k', long, 1_000_000)).reason.endsWith('(the pending clock is unavailable)'));
});

test('the pending rule keys causes by equality, keeps one run clock, and never outlives its record', async t => {
  const path = mkdtempSync(join(tmpdir(), 'fleet-pending-'));
  t.after(() => rmSync(path, { recursive: true, force: true }));
  const receipts = await receiptStore(path, 'e'.repeat(40), {});
  const head = 'a'.repeat(40), M = PENDING_LIMIT_MS, t0 = 1_000_000;
  const settle = async (key, now) => { const r = await settlePending(receipts, head, key, 'wait ' + key, now); await r.confirm(); return r; };
  // foo.ts and foo.tsx are different causes: after foo.tsx concluded, foo.ts opens a new run.
  assert.equal((await settle('impact-unmapped:app/src/foo.tsx', t0)).conclusion, null);
  assert.equal((await settle('impact-unmapped:app/src/foo.tsx', t0 + M)).conclusion, 'action_required');
  assert.equal((await settle('impact-unmapped:app/src/foo.tsx', t0 + M + 1)).conclusion, 'action_required');
  assert.equal((await settle('impact-unmapped:app/src/foo.ts', t0 + M + 2)).conclusion, null);
  // A cause change inside an open run keeps its clock, so the run still ends within the limit.
  assert.equal((await settle('b', t0 + M + 2 + M / 2)).conclusion, null);
  const last = await settle('c', t0 + M + 2 + M);
  assert.equal(last.conclusion, 'action_required');
  assert.match(last.reason, /wait c.*no conclusion after 15 min/);
  // A conclusion GitHub refused is not saved: a new cause then still ends the same open run.
  const open = 'd'.repeat(40);
  await settlePending(receipts, open, 'one', 'wait one', t0);
  const refused = await settlePending(receipts, open, 'one', 'wait one', t0 + M); // confirm() never called
  assert.equal(refused.conclusion, 'action_required');
  assert.equal((await settlePending(receipts, open, 'two', 'wait two', t0 + M + 1)).conclusion, 'action_required');
  // After A expired, B's clock is saved before B's run is published; a refused B publication
  // leaves A's confirmed conclusion in place, and an unconfirmed B run still ends within the limit.
  const swap = 'b'.repeat(40);
  await (await settlePending(receipts, swap, 'A', 'wait A', t0)).confirm();
  await (await settlePending(receipts, swap, 'A', 'wait A', t0 + M)).confirm();
  assert.equal((await settlePending(receipts, swap, 'B', 'wait B', t0 + M + 1)).conclusion, null); // confirm() never called
  const backToA = await settlePending(receipts, swap, 'A', 'wait A', t0 + M + 2);
  assert.equal(backToA.conclusion, 'action_required');
  assert.match(backToA.reason, /wait A.*no conclusion after 15 min/);
  const bExpired = await settlePending(receipts, swap, 'B', 'wait B', t0 + 2 * M + 1);
  assert.equal(bExpired.conclusion, 'action_required');
  assert.match(bExpired.reason, /wait B.*no conclusion after 15 min/);
  // A stored record is validated: an older {since} record keeps its start, an unusable one concludes at once.
  const { writeFileSync: write } = await import('node:fs');
  const old = 'c'.repeat(40);
  write(join(path, 'pending', old + '.json'), JSON.stringify({ key: 'k', since: t0, reason: 'r' }));
  assert.equal((await settlePending(receipts, old, 'k', 'wait', t0 + M)).conclusion, 'action_required');
  for (const body of ['null', '{"key":"k","run":"x"}', '{broken', JSON.stringify({ key: 'k', run: t0 + 10 * M }),
    JSON.stringify({ key: 'k', run: t0, expired: true })]) {
    write(join(path, 'pending', old + '.json'), body);
    assert.match((await settlePending(receipts, old, 'k', 'wait', t0)).reason, /pending clock is unavailable/);
  }
  // Storage that cannot be read concludes at once.
  const broken = { readPending: async () => { throw Object.assign(new Error('denied'), { code: 'EACCES' }); } };
  assert.equal((await settlePending(broken, head, 'k', 'wait k', t0)).conclusion, 'action_required');
  // After A expired, a refused clock write for B concludes B at once instead of opening an unclocked run.
  const unwritable = { readPending: async () => ({ key: 'A', run: t0, reason: 'wait A (no conclusion after 15 min)', expired: true }),
    writePending: async () => { throw Object.assign(new Error('read-only'), { code: 'EROFS' }); } };
  for (const now of [t0 + M + 1, t0 + 3 * M]) {
    const r = await settlePending(unwritable, head, 'B', 'wait B', now);
    assert.equal(r.conclusion, 'action_required');
    assert.match(r.reason, /wait B.*pending clock is unavailable/);
  }
  // A changing candidate list leaves the concluded shared-head check on one run.
  const published = [];
  const checks = { publish: async (h, id, conclusion, summary) => { published.push({ id, conclusion, summary });
    return { checkRunId: 1, externalId: id, head: h, conclusion }; } };
  const provider = { assertCurrent: async () => {} };
  const sharedHead = 'f'.repeat(40);
  const three = ['1', '2', '3'].map(number => ({ kind: 'pull_request', number, head: sharedHead }));
  let now = t0;
  const shared = candidates => evaluateShared(sharedHead, candidates, { provider, receipts, checks, now: () => now });
  assert.equal((await shared(three)).conclusion, null);
  now = t0 + M;
  assert.equal((await shared(three)).conclusion, 'action_required');
  await shared(three.slice(1));
  assert.equal(published.at(-1).conclusion, 'action_required');
  assert.equal(published.at(-1).id, published.at(-2).id);
  assert.match(published.at(-1).summary, /multiple active provider identities.*no conclusion after 15 min/);
  // A clock-error conclusion keeps no unusable record: the next poll reads a clean slate.
  const broke = 'e'.repeat(40);
  write(join(path, 'pending', broke + '.json'), '{broken');
  const one = [{ kind: 'pull_request', number: '9', head: broke }];
  assert.match((await evaluateShared(broke, one, { provider, receipts, checks, now: () => t0 })).reason, /pending clock is unavailable/);
  assert.equal(await receipts.readPending(broke), null);
});

test('an unsealed owner selection fills the case recipe and source hash by code', () => {
  const zero = '0'.repeat(64), recipeHash = 'a'.repeat(64), source = 'b'.repeat(64);
  const policy = { cases: { 'pages/live/app-shell:default': { flow: 'open', recipe: zero, sourceSha256: zero, start: '/live', target: '/live' } } };
  const entry = selection => ({ original: { recipe: recipeHash }, sourceSha256: source,
    recipe: { sha256: recipeHash, timeZone: 'UTC', locale: 'en-US' }, admission: { found: { selection } } });
  const unsealed = entry({ kind: 'unsealed', sha256: source, questionId: 'q' });
  const s = selectedCase(policy, 'pages/live/app-shell:default', unsealed);
  assert.equal(s.recipe, recipeHash);
  assert.equal(s.sourceSha256, source);
  assert.equal(unsealed.recipe.clock, unsealedClock);
  // A sealed selection still has to equal the policy's own pins, so the placeholder never matches it.
  assert.throws(() => selectedCase(policy, 'pages/live/app-shell:default', {
    ...entry({ kind: 'sealed', sha256: source, questionId: 'q' }), recipe: { timeZone: 'UTC', locale: 'en-US', clock: 1 } }), /No protected normal-route fixture/);
  // A scope the policy has no case for stays blocked.
  assert.throws(() => selectedCase(policy, 'pages/live/app-shell:wall', entry({ kind: 'unsealed', sha256: source, questionId: 'q' })), DesignBlocked);
});
