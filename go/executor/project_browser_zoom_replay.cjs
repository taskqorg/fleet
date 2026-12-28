// One zoom replay inside the private network unit: builds arrive in the request, Playwright answers
// every page request from memory, and nothing listens or connects.
const fs = require('node:fs');
const path = require('node:path');
const net = require('node:net');
const os = require('node:os');
const readline = require('node:readline');
const { isDeepStrictEqual } = require('node:util');
const cfg = JSON.parse(process.argv[1]);
const {chromium} = require(cfg.module);
const origin = 'http://localhost';
const types = {'.html':'text/html; charset=utf-8','.js':'text/javascript; charset=utf-8','.mjs':'text/javascript; charset=utf-8',
  '.css':'text/css; charset=utf-8','.json':'application/json','.svg':'image/svg+xml','.png':'image/png','.jpg':'image/jpeg',
  '.webp':'image/webp','.ico':'image/x-icon','.woff2':'font/woff2','.wasm':'application/wasm'};

// The kernel boundary this worker relies on: no interface but loopback, and the caller's probe port unreachable.
async function isolation(probePort) {
  const interfaces = Object.keys(os.networkInterfaces());
  if (interfaces.some(name => name !== 'lo')) throw Error('network-not-private');
  const reached = await new Promise(resolve => {
    const socket = net.connect({host:'127.0.0.1',port:probePort});
    socket.once('connect', () => { socket.destroy(); resolve(true); });
    socket.once('error', () => resolve(false));
  });
  if (reached) throw Error('host-loopback-reachable');
  return {netns:fs.readlinkSync('/proc/self/ns/net'), interfaces};
}

function answer(build, request, misses) {
  const url = new URL(request.url());
  const data = request.postData();
  let body = data;
  try { body = data === null ? null : JSON.parse(data); } catch {}
  if (url.origin === origin) {
    const reply = build.replies.find(r => r.path === url.pathname &&
      (r.request === undefined || isDeepStrictEqual(r.request, body)));
    if (reply) return {status:reply.status ?? 200, contentType:reply.contentType ?? 'application/json',
      body:typeof reply.body === 'string' ? reply.body : JSON.stringify(reply.body)};
    if (request.method() === 'GET') {
      let name = decodeURIComponent(url.pathname.slice(1)) || 'index.html';
      // A route of a single page app has no file of its own; an unanswered API call stays a miss.
      if (!Object.hasOwn(build.files, name) && !path.extname(name) && !name.startsWith('api/')) name = 'index.html';
      if (Object.hasOwn(build.files, name)) return {status:200,
        contentType:types[path.extname(name)] ?? 'application/octet-stream', body:Buffer.from(build.files[name],'base64')};
    }
  }
  if (misses.length < 50) misses.push({method:request.method(), url:url.origin === origin ? url.pathname + url.search : url.origin, request:body});
  return {status:503, contentType:'text/plain', body:'not in the replay'};
}

async function frame(build, request, percent, misses) {
  const profile = fs.mkdtempSync(path.join(os.tmpdir(), 'profile-'));
  // Chromium's own page zoom preference, not CSS zoom, device scale or pinch.
  fs.mkdirSync(path.join(profile,'Default'));
  if (percent !== 100) fs.writeFileSync(path.join(profile,'Default','Preferences'),
    JSON.stringify({partition:{default_zoom_level:{x:Math.log(percent / 100) / Math.log(1.2)}}}));
  const context = await chromium.launchPersistentContext(profile, {
    executablePath:cfg.executable, chromiumSandbox:true, viewport:request.viewport, colorScheme:request.colorScheme,
    reducedMotion:'reduce', timezoneId:'UTC', serviceWorkers:'block', acceptDownloads:false,
    args:['--disable-partial-raster'],
  });
  try {
    await context.route('**/*', route => route.fulfill(answer(build, route.request(), misses)));
    await context.routeWebSocket('**/*', socket => socket.close());
    const page = context.pages()[0] ?? await context.newPage();
    const response = await page.goto(origin + request.path, {waitUntil:'load'});
    if (!response?.ok()) throw Error('page-not-served');
    if (request.waitFor) await page.locator(request.waitFor).first().waitFor();
    await page.evaluate(() => document.fonts.ready.then(() => null));
    const metrics = await page.evaluate(() => ({cssWidth:innerWidth, cssHeight:innerHeight,
      devicePixelRatio, visualViewportScale:visualViewport.scale,
      scrollWidth:document.documentElement.scrollWidth, clientWidth:document.documentElement.clientWidth}));
    // Without a clip Chromium returns the physical window, whatever the zoom.
    const {data} = await (await context.newCDPSession(page)).send('Page.captureScreenshot', {format:'png'});
    return {percent, ...metrics, browser:context.browser()?.version(), png:data};
  } finally {
    await context.close();
    fs.rmSync(profile,{recursive:true,force:true});
  }
}

async function replay(request) {
  const network = await isolation(request.probePort);
  const builds = [];
  for (const build of request.builds) {
    const frames = [], misses = [];
    // The second 100 proves the reset: a fresh profile measures as the first one did.
    for (const percent of [100,125,200,100]) frames.push(await frame(build, request, percent, misses));
    builds.push({frames, misses});
  }
  return {...network, builds};
}

(async () => {
  let reply;
  for await (const line of readline.createInterface({input:process.stdin, crlfDelay:Infinity})) {
    try { reply = await replay(JSON.parse(line)); }
    // Only the first line of the failure: it can name a selector or a step, never page content.
    catch (error) { reply = {error:String(error.message).split('\n')[0].slice(0,200)}; }
    break;
  }
  process.stdout.write(JSON.stringify(reply ?? {error:'no-request'}), () => process.exit(0));
})();
