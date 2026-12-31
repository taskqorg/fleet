// Manual candidate check on a disposable Linux runner. All question data and image bytes are synthetic.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { copyFile, mkdir, mkdtemp, readFile, readdir, rmdir, stat, unlink, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import { networkInterfaces } from 'node:os';
import { dirname, extname, join, resolve } from 'node:path';
import { createInterface } from 'node:readline';
import { setTimeout as delay } from 'node:timers/promises';

const chrome = process.env.FLEET_BROWSER_SMOKE_EXECUTABLE;
const playwright = process.env.FLEET_BROWSER_SMOKE_PLAYWRIGHT;
const candidate = process.env.FLEET_BROWSER_CANDIDATE_SHA;
const evidence = process.env.FLEET_BROWSER_EVIDENCE_DIR;
assert.equal(process.platform, 'linux');
assert(Object.values(networkInterfaces()).flat().every(item => item.internal));
assert(chrome && playwright && /^[0-9a-f]{40}$/.test(candidate) && evidence);
const root = process.cwd();
const scratch = await mkdtemp(join(process.env.TMPDIR, 'questions-native-'));
const captures = join(scratch, 'captures');
await mkdir(captures);
const clock = Date.parse('2030-01-01T00:15:00Z');
const questionID = '10000000-0000-4000-8000-000000001945';
const code = 'Q-TST-1945';
const route = '/questions/' + code;
const note = 'Check the synthetic comparison labels';
const person = { email: 'reviewer@example.invalid', name: 'Fixture reviewer', roles: ['operator'],
  owner: false, grantsVersion: 1, changeLogRetentionDays: 7 };
const settings = { email: person.email, timezone: 'UTC', panels: {}, navCounters: {}, listGroups: {},
  lastViews: { questions: route }, navCollapsed: false, railPinned: false, order: 'list',
  pins: [], views: [], focus: [], focusPresets: [], ignored: [], widths: {}, rowPins: {} };
const frames = [
  { id: '10000000-0000-4000-8000-000000000001', code: 'R-TST-1', title: 'Baseline frame', color: '#305a64' },
  { id: '10000000-0000-4000-8000-000000000002', code: 'R-TST-2', title: 'Candidate frame', color: '#624f39' },
];
const project = { id: 'browser-fixture', code: 'TST', name: 'Browser fixture' };
const question = {
  id: questionID, code, projectId: project.id, askedBy: 'Fixture author',
  askedAt: new Date(clock - 60_000).toISOString(), kind: 'agent_question', state: 'open',
  text: 'Review the synthetic comparison',
  answer: null, answeredAt: null, answeredBy: null, answerEligibility: 'eligible',
  executionId: null, sessionId: null, taskId: null,
  options: ['fixture-comparison', 'Request changes'],
  choiceCard: { decision: 'Review the synthetic comparison', onSilence: 'Leave the question open.',
    unsealed: true, options: [
      { value: 'fixture-comparison', label: 'Accept draft', effect: 'Keep the draft in this fixture.',
        imageArtifactIds: [], draftArtifactIds: [], comparison: {
          version: 'v1', scene: 'Synthetic scene', context: 'Fixed comparison',
          controlNote: 'The two frames use the same generated geometry with different colors and labels. The original image ' +
            'opens from its own comparison side. The figure contains a large background, diagonal lines and a border. ' +
            'The review starts with a written note and a nonzero position in the question. The note is a draft for ' +
            'this exercise and is never sent. Opening or closing the image must preserve the position in the question.',
          interval: '00:00–00:15 UTC',
          eventCount: 3, errorCount: 1,
          reference: { label: frames[0].title, artifactId: frames[0].id },
          candidate: { label: frames[1].title, artifactId: frames[1].id },
        } },
      { value: 'Request changes', label: 'Request changes', effect: 'Return to the fixture author.' },
    ] },
};
const entities = [{ id: questionID, kind: 'question', code, title: question.text, state: 'open' },
  ...frames.map(({ id, code, title }) => ({ id, kind: 'result', code, title, state: 'stored', mediaType: 'image/svg+xml' }))];
const replies = {
  boot: { person: 'known', me: person, settings, cursor: 0 },
  me: person,
  person_settings_get: settings,
  nav_counts: { focused: false, outside: 0, sections: {} },
  project_list: { projects: [project] },
  projects_view: { catalogue: [], lines: [], delivery: [], waiting: [], waitingTotal: 0 },
  changes_since: { changes: [], cursor: 0 },
  system_versions: { coordinator: { version: 'fixture' }, ui: { version: 'fixture' },
    hosts: [], serverNow: clock, staleAfterMs: 600_000 },
};
const dist = join(root, 'dist/app');
const html = (await readFile(join(dist, 'index.html'), 'utf8'))
  .replace('<head>', '<head><script>Date.now=()=>' + clock + ';</script>');
const audit = { reads: [], unexpected: [], answerAttempts: 0 };
const mime = { '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml',
  '.png': 'image/png', '.webmanifest': 'application/manifest+json', '.woff2': 'font/woff2' };
function send(response, status, type, body) {
  response.writeHead(status, { 'content-type': type, 'cache-control': 'no-store',
    'content-security-policy': "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; manifest-src 'self'" });
  response.end(body);
}
function json(response, status, body) { send(response, status, 'application/json', JSON.stringify(body)); }
function missing(response, request, path) {
  audit.unexpected.push([request.method, path]);
  json(response, 404, { statusCode: 404, message: 'Unmapped synthetic fixture request' });
}
function svg({ title, color }) {
  return `<svg xmlns="http://www.w3.org/2000/svg" width="1440" height="900" viewBox="0 0 1440 900">
    <rect width="1440" height="900" fill="${color}"/>
    <path d="M0 0L1440 900M1440 0L0 900" stroke="#dbe7e8" stroke-width="8"/>
    <text x="84" y="120" fill="#fff" font-size="64">${title}</text>
  </svg>`;
}
async function handle(request, response) {
  const path = new URL(request.url, 'http://127.0.0.1').pathname;
  if (request.method === 'GET') {
    if (['/questions', route, '/live', '/home'].includes(path)) return send(response, 200, 'text/html', html);
    if (path === '/api/stream') {
      response.writeHead(200, { 'content-type': 'text/event-stream' });
      response.write('event: ready\ndata: {"cursor":0}\n\n');
      return;
    }
    if (/^\/api\/results\/[0-9a-f-]+(?:\/preview)?$/.test(path)) {
      const frame = frames.find(item => item.id === path.split('/')[3]);
      if (frame) return send(response, 200, 'image/svg+xml', svg(frame));
    }
    if (path === '/ui-release.json') return json(response, 200, { version: 'fixture' });
    if (path === '/sw.js') return send(response, 200, 'text/javascript', await readFile(join(dist, 'sw.js')));
    if (path === '/favicon.ico') return send(response, 204, 'image/x-icon', '');
    if (/^\/(assets|icons|manifests)\/[a-zA-Z0-9_.-]+$/.test(path)) {
      const data = await readFile(join(dist, path)).catch(() => null);
      if (data) return send(response, 200, mime[extname(path)] || 'application/octet-stream', data);
    }
  }
  if (request.method === 'POST') {
    if (path === '/api/errors') return json(response, 200, {});
    if (/^\/api\/ops\/[a-z_]+$/.test(path)) {
      const op = path.split('/').at(-1);
      const chunks = [];
      for await (const chunk of request) chunks.push(chunk);
      const args = JSON.parse(Buffer.concat(chunks).toString());
      if (op === 'questions_answer') audit.answerAttempts++;
      let body = replies[op];
      if (op === 'questions_list' && (!args.questionId || args.questionId === questionID)) body = { questions: [question] };
      if (op === 'entity_resolve' && args.code === code) body = { code, currentCode: code, id: questionID, type: 'Q', superseded: false };
      if (op === 'entity_refs' && Array.isArray(args.refs)) {
        const items = args.refs.map((ref, index) => {
          const entity = entities.find(row => row.id === ref.id || row.code === ref.code);
          return entity && { ...entity, ref: index };
        });
        if (items.every(Boolean)) body = { items };
      }
      if (op === 'person_settings_set' && Object.keys(args).length === 1 && args.lastViews?.questions === route) body = settings;
      if (body) {
        audit.reads.push(op);
        return json(response, 200, body);
      }
    }
  }
  return missing(response, request, path);
}
const server = createServer((request, response) => handle(request, response).catch(error => {
  audit.unexpected.push(['fixture-error', error.message]);
  response.writeHead(500).end();
}));
await new Promise((open, reject) => {
  server.once('error', reject);
  server.listen(0, '127.0.0.1', open);
});
const origin = 'http://127.0.0.1:' + server.address().port;
const source = await readFile(join(root, 'go/executor/project_browser.cjs'), 'utf8');
const zoomUnit = await readFile(join(root, 'go/executor/project_browser_zoom_unit.cjs'));
const split = source.lastIndexOf('\n', Math.floor(source.length / 2)) + 1;
const config = JSON.stringify({ module: playwright, executable: chrome,
  previewOrigins: [origin], captureDir: captures, timeoutMs: 12_000, qualifyPageZoom: true });
const adapter = spawn(process.execPath, ['--import', 'data:text/javascript;base64,' + zoomUnit.toString('base64'),
  '-e', "eval(process.argv.splice(1, 2).join(''))", source.slice(0, split), source.slice(split), config],
{ cwd: scratch, env: { PATH: process.env.PATH, HOME: scratch, TMPDIR: scratch }, stdio: ['pipe', 'pipe', 'inherit'] });
const exited = new Promise((done, reject) => {
  adapter.once('exit', (status, signal) => done({ status, signal }));
  adapter.once('error', reject);
});
void exited.catch(() => {});
const repliesFromAdapter = createInterface({ input: adapter.stdout })[Symbol.asyncIterator]();

let serial = 0;
async function call(name, args = {}) {
  const id = ++serial;
  adapter.stdin.write(JSON.stringify({ jsonrpc: '2.0', id, method: 'tools/call', params: { name, arguments: args } }) + '\n');
  const line = await repliesFromAdapter.next();
  assert(!line.done, name + ' did not return a reply');
  const reply = JSON.parse(line.value);
  assert.equal(reply.id, id);
  assert(!reply.error, name + ': ' + reply.error?.message);
  const result = reply.result.content[0].text;
  return name === 'close' ? result : JSON.parse(result);
}
const evaluate = async expression => (await call('evaluate', { expression })).result;
async function waitFor(expression, description) {
  const deadline = Date.now() + 8_000;
  do {
    if (await evaluate(expression)) return;
    await delay(75);
  } while (Date.now() < deadline);
  assert.fail(description);
}
const q = JSON.stringify;
const detail = '[data-question-detail]';
const comparison = detail + ' .qcard-comparison';
const panel = comparison + ' section[aria-label="Candidate frame"]';
const crop = panel + ' .qcard-comparison-frame';
const original = panel + ' button[aria-label="Open original · Candidate frame"]';
const opener = comparison + '[data-design-review="closed"] button[data-ui="button"][aria-expanded="false"]';
const field = detail + ` input.qcard-answer[aria-label=${q('Request rework: ' + question.choiceCard.decision)}]`;
const buttonFocused = text => `document.activeElement?.matches(${q(comparison + ' button')}) &&
  document.activeElement.textContent.trim() === ${q(text)}`;
const candidateImage = '/api/results/' + frames[1].id;
const report = { candidate, fixture: 'synthetic-questions-native-return', samples: [] };
const sha = data => createHash('sha256').update(data).digest('hex');
report.adapterSHA256 = sha(source);
async function capture(name) {
  const image = await call('screenshot');
  assert.deepEqual([image.width, image.height], [1440, 900]);
  const statInfo = await stat(image.path);
  assert(statInfo.isFile());
  const path = resolve(evidence, name + '.png');
  await copyFile(image.path, path);
  await unlink(image.path);
  await rmdir(dirname(image.path));
  return { filename: name + '.png', sha256: sha(await readFile(path)) };
}
const snapshot = () => evaluate(`(() => {
  const pane = document.querySelector(${q(crop)});
  const active = document.activeElement;
  return {
    route: location.pathname, focus: active?.getAttribute('aria-label') ?? active?.textContent.trim(),
    scroll: document.querySelector(${q(detail)}).scrollTop,
    draft: document.querySelector(${q(field)})?.value,
    pan: [pane?.scrollLeft, pane?.scrollTop], side: pane?.closest('section')?.dataset.current,
    scale: document.querySelector(${q(comparison + ' output')})?.textContent,
    image: pane?.querySelector('img') && new URL(pane.querySelector('img').src).pathname,
  };
})()`);

async function openComparison() {
  // Button renders the visible label in a span. The action must target the button.
  await waitFor(`(() => {
    const buttons = document.querySelectorAll(${q(opener)});
    return buttons.length === 1 && buttons[0].textContent.trim() === 'Open comparison';
  })()`, 'The compact comparison must have one Open comparison button');
  await call('click', { selector: opener });
  await waitFor(buttonFocused('Back to question'), 'Opening the comparison did not focus the Back control');
}

async function measure(percent, reset) {
  const sample = { percent, reset };
  report.samples.push(sample);
  if (!reset) assert.deepEqual(await call('zoom', { percent }), { status: 'configured', percent });
  await call('emulate', { viewport: 'desktop', colorScheme: 'dark' });
  assert.equal((await call('navigate', { url: origin + route })).url, origin + route);
  await waitFor(`document.querySelector(${q(comparison)})?.textContent.includes('Synthetic scene')`, 'Synthetic question did not load');
  sample.geometry = await evaluate('[innerWidth,innerHeight,Math.round(devicePixelRatio*100),visualViewport.scale]');
  assert.deepEqual(sample.geometry, [144000 / percent, 90000 / percent, percent, 1]);
  if (percent === 100) {
    sample.compact = await capture(reset ? 'reset' : 'baseline');
    return;
  }
  await openComparison();
  await call('fill', { selector: field, value: note });
  const touch = { pointerType: 'touch', isTrusted: true };
  sample.zoomTouch = (await call('tap', { selector: comparison + ' button[aria-label="Zoom in"]' })).result;
  assert.deepEqual(sample.zoomTouch, { pointerdown: touch, pointerup: touch });
  assert.equal(await evaluate(`document.querySelector(${q(comparison + ' output')})?.textContent`), '125%');
  const sideControl = comparison + ' .qcard-comparison-choice';
  const singleSide = await evaluate(`document.querySelector(${q(sideControl)})?.getBoundingClientRect().width > 0`);
  if (singleSide) {
    const switchSide = sideControl + ' button[aria-pressed="false"]';
    assert.equal(await evaluate(`document.querySelector(${q(switchSide)})?.textContent.trim()`), 'Candidate frame');
    sample.touch = (await call('tap', { selector: switchSide })).result;
    assert.deepEqual(sample.touch, { pointerdown: touch, pointerup: touch });
    assert.equal(await evaluate(`document.querySelector(${q(panel)}).dataset.current`), 'true');
  }
  await waitFor(`document.querySelector(${q(crop + ' img')})?.naturalWidth === 1440`, 'Candidate frame did not load');
  // Set a deliberate nonzero starting position. Return assertions do not restore it.
  await evaluate(`(() => {
    const button = document.querySelector(${q(original)});
    button.scrollIntoView({block:'center'});
    button.focus({preventScroll:true});
    const port = document.querySelector(${q(detail)});
    if (!port.scrollTop && port.scrollHeight > port.clientHeight) port.scrollTop = 20;
    document.querySelector(${q(crop)}).scrollTo(40, 40);
    return true;
  })()`);
  await waitFor(`document.querySelector(${q(crop)}).scrollLeft > 0 && document.querySelector(${q(crop)}).scrollTop > 0`, 'Image pan did not move');
  sample.before = await snapshot();
  assert(sample.before.scroll > 0, 'The check must start with nonzero question scroll');
  assert.equal(sample.before.focus, 'Open original · Candidate frame');
  assert.equal(sample.before.draft, note);
  assert.equal(sample.before.scale, '125%');
  assert.equal(sample.before.image, candidateImage);
  sample.expanded = await capture(percent + '-expanded');

  await call('press', { key: 'Enter' });
  await waitFor(`(() => {
    const stage = document.querySelector('.qiv-stage');
    const image = stage?.querySelector('img');
    return image?.naturalWidth === 1440 && image.naturalHeight === 900 &&
      new URL(image.src).pathname === ${q(candidateImage)} && document.activeElement === stage;
  })()`, 'The correct original did not open with viewer focus');
  sample.viewer = await capture(percent + '-original');
  await call('press', { key: 'Escape' });
  await waitFor(`!document.querySelector('.qiv-stage') && document.activeElement === document.querySelector(${q(original)})`, 'Viewer did not return focus');
  sample.after = await snapshot();
  assert.deepEqual(sample.after, sample.before);

  // Keep the measured position while moving keyboard focus to the collapse action.
  await evaluate(`(() => {
    const buttons = document.querySelectorAll(${q(comparison + ' button')});
    const back = [...buttons].find(button => button.textContent.trim() === 'Back to question');
    back.focus({ preventScroll: true });
    return true;
  })()`);
  assert.equal(await evaluate(buttonFocused('Back to question')), true);
  sample.beforeCollapse = await snapshot();
  assert.deepEqual({ ...sample.beforeCollapse, focus: sample.before.focus }, sample.before);
  await call('press', { key: 'Enter' });
  await waitFor(buttonFocused('Open comparison'), 'Collapse did not restore the opener');
  assert.equal(await evaluate(`document.querySelector(${q(field)})?.value`), note);
  await openComparison();
  await waitFor(`document.querySelector(${q(crop + ' img')})?.naturalWidth === 1440 &&
    document.querySelector(${q(crop)})?.scrollLeft > 0`, 'Reopened frame did not restore its crop');
  sample.reopened = await snapshot();
  assert.deepEqual(sample.reopened, sample.beforeCollapse);
  sample.returned = await capture(percent + '-returned');
}

try {
  for (const [percent, reset] of [[100, false], [125, false], [200, false], [100, true]]) {
    try { await measure(percent, reset); }
    finally { assert.equal(await call('close'), 'Browser closed'); }
  }
  assert(audit.reads.includes('questions_list'));
  assert.deepEqual(audit.unexpected, []);
  assert.equal(audit.answerAttempts, 0);
} catch (error) {
  report.failure = String(error);
  throw error;
} finally {
  adapter.stdin.end();
  const timer = setTimeout(() => adapter.kill('SIGKILL'), 5_000);
  try { report.adapterExit = await exited; }
  finally { clearTimeout(timer); }
  server.closeAllConnections();
  await new Promise(close => server.close(close));
  report.remainingProfiles = (await readdir(scratch)).filter(name => name.startsWith('fleet-browser-'));
  report.audit = audit;
  await writeFile(join(evidence, 'questions-native-return.json'), JSON.stringify(report, null, 2) + '\n');
}
assert.deepEqual(report.adapterExit, { status: 0, signal: null });
assert.deepEqual(report.remainingProfiles, []);
