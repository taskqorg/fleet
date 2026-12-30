const assert = require('node:assert/strict');
const { spawn } = require('node:child_process');
const { createHash } = require('node:crypto');
const fs = require('node:fs');
const path = require('node:path');
const readline = require('node:readline');
const { setTimeout: delay } = require('node:timers/promises');

const fixture = JSON.parse(fs.readFileSync(0, 'utf8'));
const { origin, role, stage, queue } = fixture;
const evidence = process.env.QUEUE_EVIDENCE;
const captureDir = process.env.QUEUE_WORK;
const adapter = path.resolve('../../go/executor/project_browser.cjs');
const prefix = `${stage}-${role}`;
const json = (name, body) => fs.writeFileSync(path.join(evidence, name + '.json'), JSON.stringify(body, null, 2) + '\n');
const checksum = bytes => createHash('sha256').update(bytes).digest('hex');
const post = { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' };

async function managedBrowser(run) {
  // The adapter's own CI-only loopback qualification, as in Linux_browser_smoke.
  const cfg = {
    executable: process.env.QUEUE_CHROME, module: process.env.QUEUE_PLAYWRIGHT,
    previewOrigins: [origin], qualifyPageZoom: true, captureDir, timeoutMs: 12000,
  };
  const child = spawn(process.execPath, ['-e', 'require(process.argv.splice(1, 1)[0])', adapter, JSON.stringify(cfg)],
    { stdio: ['pipe', 'pipe', 'inherit'] });
  const exited = new Promise(resolve => child.once('close', (code, signal) => resolve({ code, signal })));
  const lines = readline.createInterface({ input: child.stdout })[Symbol.asyncIterator]();
  child.stdin.on('error', () => {});
  let id = 0;
  async function tool(name, args = {}) {
    child.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: ++id, method: 'tools/call', params: { name, arguments: args } }) + '\n');
    const line = await lines.next();
    assert(!line.done, `adapter exited during ${name}`);
    const reply = JSON.parse(line.value);
    assert.equal(reply.id, id);
    assert(!reply.error && !reply.result?.isError, `${name} failed: ${JSON.stringify(reply.error ?? reply.result)}`);
    const text = reply.result.content[0].text;
    return text === 'Browser closed' ? text : JSON.parse(text);
  }
  try {
    await run(tool);
  } finally {
    child.stdin.end();
    const force = setTimeout(() => child.kill('SIGKILL'), 5000);
    const result = await exited;
    clearTimeout(force);
    json(prefix + '-adapter-exit', result);
    assert.deepEqual(result, { code: 0, signal: null });
  }
}

async function getIdentity() {
  const res = await fetch(origin + '/api/ops/me', post);
  assert.equal(res.status, 200);
  const identity = await res.json();
  assert.equal(identity.email, fixture.email);
  assert.equal(identity.owner, role === 'owner');
  assert.equal(identity.managesPeople, role === 'owner');
  json(prefix + '-identity', identity);
}

async function documentVersion(route, name) {
  const [document, ui, health] = await Promise.all([
    fetch(origin + route), fetch(origin + '/ui-release.json'), fetch(origin + '/api/health'),
  ]);
  const statuses = Object.fromEntries([document, ui, health].map(res => [new URL(res.url).pathname, res.status]));
  json(name + '-versions', { statuses, release: document.headers.get('x-fleet-document-release') });
  for (const [resource, status] of Object.entries(statuses)) assert.equal(status, 200, resource);
  const html = await document.text();
  const release = document.headers.get('x-fleet-document-release');
  const uiRelease = await ui.json(), coordinator = await health.json();
  const observation = { statuses, release, uiRelease, coordinator, indexSHA256: checksum(html), etag: document.headers.get('etag') };
  json(name + '-versions', observation);
  assert.equal(release, [fixture.version, fixture.head, fixture.version, fixture.head].join(':'));
  assert.equal(coordinator.version, fixture.version);
  assert.equal(coordinator.database, 'ok');
  assert.deepEqual(uiRelease, { kind:'bundled', version:fixture.version, backendVersion:fixture.version });
  return observation;
}

const wait = async (read, ready) => {
  const deadline = Date.now() + 12_000;
  let value;
  do {
    value = await read();
    if (ready(value)) return value;
    await delay(200);
  } while (Date.now() < deadline);
  return value;
};

function queueText(snapshot, surface) {
  const text = snapshot.queueText;
  const has = token => assert(text.includes(token), `missing ${JSON.stringify(token)}`);
  has(queue.offline ? 'Connection lost · current permit mode unknown' : 'Automatic permits on');

  const date = (key, ts) => assert(snapshot.times.some(item => item.label === key && item.value === new Date(ts).toISOString()),
    `missing timestamp ${key}`);
  if (queue.sample) {
    date('Memory sample', queue.sample.observedAt);
    if ((surface === 'hosts' || queue.requests.length) && queue.sample.remainingBytes === 0) has('Last observed 0 B');
  } else {
    has('Memory sample Unknown');
    if (surface === 'hosts') has('Available memory\nUnknown');
  }
  if (surface === 'hosts') {
    assert.equal(snapshot.waiting.replace(/\s+/g, ' ').trim(), `Waiting requests ${queue.waitingCount ?? 'Unknown'}`);
  }
  assert.equal(snapshot.holders.length, queue.reservations.length);
  queue.reservations.forEach((reservation, index) => {
    assert(snapshot.holders[index].includes(queue.offline ? 'Last known reservation holder' : 'Reservation holder'));
    assert(snapshot.holders[index].includes(reservation.taskCode ?? 'Unknown'));
  });
  if (queue.outsideReservations) has(`${queue.outsideReservations} reservation outside your access`);
  if (queue.releasedAt != null) date('Release confirmed', queue.releasedAt);
  assert.equal(snapshot.requests.length, queue.requests.length);
  for (const request of queue.requests) {
    has(request.title);
    has(request.taskCode);
    has(request.reason);
    has(request.condition);
    // The host protocol records demand in bytes. This fixture sends exactly 4 GB.
    has('4 GB');
    // The journal's current producer does not attach the work type.
    assert.match(text, /Work type\s+Unknown/);
    if (surface === 'live') has(queue.host);
    assert(snapshot.times.some(item => item.aria === 'Time waiting' && item.value === new Date(request.queuedAt).toISOString()));
    date('Waiting since', request.queuedAt);
  }
  if (queue.waitingCount === 0 && !queue.offline) has('Queue clear.');
  if (queue.offline) assert(!text.includes('Queue clear.'));
}

async function capture(tool, surface, theme, zoom) {
  const route = surface === 'live' ? '/live' : '/system/hosts/' + fixture.host;
  const name = `${prefix}-${surface}-${theme}-${zoom}`;
  const version = await documentVersion(route, name);
  const opened = await tool('navigate', { url: origin + route });
  assert.equal(opened.url, origin + route);
  const evaluate = async expression => (await tool('evaluate', { expression })).result;
  const browserResponse = await evaluate(`(async () => {
    const role = await fetch('/api/ops/me', ${JSON.stringify(post)});
    const projected = await fetch('/api/ops/hosts_resource_queue', {
      ...${JSON.stringify(post)}, body: JSON.stringify(${JSON.stringify(surface === 'live' ? {} : { hostId: fixture.host })})
    });
    return { roleStatus: role.status, identity: await role.json(), status: projected.status, body: await projected.text() };
  })()`);
  assert.equal(browserResponse.roleStatus, 200);
  assert.equal(browserResponse.identity.email, fixture.email);
  assert.equal(browserResponse.status, 200);
  const seen = JSON.parse(browserResponse.body);
  const index = seen.hosts.findIndex(host => host.hostId === fixture.host);
  assert(index >= 0);
  assert.deepEqual(seen.hosts[index], queue, `${name}: HTTP is inconsistent with the agent/coordinator snapshot`);
  fs.writeFileSync(path.join(evidence, name + '-http.json'), browserResponse.body);

  const selector = `[data-resource-queue="${surface}"]`;
  const ready = await wait(() => evaluate(`document.querySelectorAll('${selector}')[${index}]?.innerText ?? ''`),
    text => text.includes(queue.offline ? 'current permit mode unknown' : 'Automatic permits on') &&
      queue.requests.every(item => text.includes(item.title)));
  assert(ready.includes('permit'), `${name}: queue never appeared`);
  if (queue.requests.length) {
    await tool('click', { selector: `${selector} >> nth=${index} >> .rq-request > summary` });
  }
  // Move the actual scrollport to the block and retain the original window.
  const snapshot = await evaluate(`(() => {
    const block = document.querySelectorAll('${selector}')[${index}];
    block.scrollIntoView({block:'center', inline:'nearest'});
    const bounds = e => { const r = e.getBoundingClientRect(); return [r.x,r.y,r.width,r.height]; };
    return {
      width:innerWidth, height:innerHeight, dpr:devicePixelRatio, viewportScale:visualViewport.scale,
      theme:matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light',
      colorScheme:getComputedStyle(document.documentElement).colorScheme,
      background:getComputedStyle(document.body).backgroundColor,
      assets:[...document.querySelectorAll('script[src],link[rel=stylesheet]')].map(e=>e.getAttribute('src') ?? e.getAttribute('href')),
      queueText:block.innerText, bounds:bounds(block), waiting:block.querySelector('.rq-count')?.textContent ?? '',
      holders:[...block.querySelectorAll('.rq-holder')].map(e=>e.innerText),
      requests:[...block.querySelectorAll('.rq-request')].map(e=>({open:e.open, bounds:bounds(e)})),
      times:[...block.querySelectorAll('time')].map(e=>({
        value:e.dateTime,
        label:e.parentElement.tagName === 'DD' ? e.parentElement.previousElementSibling.innerText :
          e.parentElement.innerText.slice(0,-e.innerText.length).trim(),
        aria:e.getAttribute('aria-label')
      })),
      privateMarkers:${JSON.stringify(fixture.private)}.map(text =>
        document.body.textContent.includes(text) || [...document.links].some(e=>e.href.includes(text)))
    };
  })()`);
  json(name + '-dom', { route, version, ...snapshot });
  assert.deepEqual([snapshot.width, snapshot.height, snapshot.dpr, snapshot.viewportScale], [144000/zoom,90000/zoom,zoom/100,1]);
  assert.equal(snapshot.theme, theme);
  assert(snapshot.assets.some(asset => /^\/assets\/main-/.test(asset)));
  assert(snapshot.bounds[2] > 0 && snapshot.bounds[3] > 0);
  assert(snapshot.requests.every(request => request.open && request.bounds[2] > 0 && request.bounds[3] > 0));
  if (role === 'member') {
    assert(snapshot.privateMarkers.every(hit => !hit), `${name}: private work in restricted DOM`);
    assert(fixture.private.every(text => !browserResponse.body.includes(text)), `${name}: private work in restricted HTTP`);
  }
  const screenshot = await tool('screenshot');
  assert(screenshot.width > 0 && screenshot.height > 0);
  const png = fs.readFileSync(screenshot.path);
  const file = name + '.png';
  fs.writeFileSync(path.join(evidence, file), png, { flag:'wx' });
  fs.unlinkSync(screenshot.path);
  fs.rmdirSync(path.dirname(screenshot.path));
  json(name + '-screenshot', { file, width:screenshot.width, height:screenshot.height, sha256:checksum(png) });
  queueText(snapshot, surface);
  console.log(`${name}: native zoom ${zoom}%, ${snapshot.width}×${snapshot.height} CSS px, verified queue and original PNG`);
}

async function main() {
  await getIdentity();
  const themes = fixture.matrix ? ['light','dark'] : ['light'];
  const levels = fixture.matrix ? [100,125,200] : [100];
  const errors = [];
  await managedBrowser(async tool => {
    for (const theme of themes) {
      for (const zoom of levels) {
        for (const surface of ['live','hosts']) {
          try {
            assert.deepEqual(await tool('zoom', {percent:zoom}), { status:'configured', percent:zoom });
            await tool('emulate', { viewport:'desktop', colorScheme:theme });
            await capture(tool, surface, theme, zoom);
          } catch (error) {
            const failure = { surface, theme, zoom, message: error.message };
            errors.push(failure);
            json(prefix + '-errors', errors);
            console.error(`capture failure ${prefix} ${JSON.stringify(failure)}`);
          } finally {
            assert.equal(await tool('close'),'Browser closed');
          }
        }
      }
    }
  });
  if (errors.length) throw Error(`${errors.length} captures failed. See retained browser errors.`);
}

main().catch(error => {
  console.error(`${prefix}: ${error.message}`);
  process.exitCode = 1;
});
