// One request inside the private network unit. A replay: builds arrive in the request, Playwright answers every page
// request from memory, and nothing listens or connects. A live zoom: full Chrome serves the adapter's DevTools and
// reaches one granted origin, both only through this request's own socket.
const fs = require('node:fs');
const path = require('node:path');
const net = require('node:net');
const os = require('node:os');
const {spawn} = require('node:child_process');
const {createHash} = require('node:crypto');
const { isDeepStrictEqual } = require('node:util');
const cfg = JSON.parse(process.argv[1]);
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

function zoomProfile(percent) {
  const profile = fs.mkdtempSync(path.join(os.tmpdir(), 'profile-'));
  // Chromium's own page zoom preference, not CSS zoom, device scale or pinch.
  fs.mkdirSync(path.join(profile,'Default'));
  if (percent !== 100) fs.writeFileSync(path.join(profile,'Default','Preferences'),
    JSON.stringify({partition:{default_zoom_level:{x:Math.log(percent / 100) / Math.log(1.2)}}}));
  return profile;
}

async function frame(build, request, percent, misses) {
  const profile = zoomProfile(percent);
  const context = await require(cfg.module).chromium.launchPersistentContext(profile, {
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

const previewViewports = {desktop:{width:1440,height:900}, mobile:{width:390,height:844}};
const previewFields = {
  viewport:['size'], visible:['selector'], text:['selector','value'],
  attribute:['selector','name','value'], click:['selector'], png:[],
};
const previewToken = value => typeof value === 'string' && /^[a-zA-Z0-9_-]{1,64}$/.test(value);
const previewSHA = value => createHash('sha256').update(value).digest('hex');
const previewObject = (obj, keys) => obj && typeof obj === 'object' && !Array.isArray(obj) &&
  Object.keys(obj).length === keys.length && keys.every(key => Object.hasOwn(obj,key));

function previewRequest(input) {
  if (!previewObject(input,['colorScheme','scenes']) || !['dark','light'].includes(input.colorScheme) ||
      !Array.isArray(input.scenes) || input.scenes.length !== 3) throw Error('invalid-preview-request');
  const names = new Set();
  return input.scenes.map(scene => {
    if (!previewObject(scene,['name','html','sha256','steps']) || !previewToken(scene.name) || names.has(scene.name) ||
        typeof scene.html !== 'string' || !Array.isArray(scene.steps) || !scene.steps.length ||
        scene.steps.at(-1)?.op !== 'png') throw Error('invalid-preview-scene');
    names.add(scene.name);
    const html = Buffer.from(scene.html,'base64');
    if (!html.length || html.length > 4 * 1024 * 1024 || previewSHA(html) !== scene.sha256)
      throw Error('preview-html-digest-or-size');
    const steps = scene.steps.map(step => {
      const fields = step && Object.hasOwn(previewFields,step.op) && previewFields[step.op];
      if (!fields || !previewObject(step,['op',...fields]) ||
          ('size' in step && !Object.hasOwn(previewViewports,step.size)) ||
          ('selector' in step && (typeof step.selector !== 'string' || !step.selector.trim() || step.selector.includes('>>'))) ||
          ('name' in step && (typeof step.name !== 'string' || !/^(aria-|data-)[a-z0-9-]+$/.test(step.name))) ||
          ('value' in step && typeof step.value !== 'string')) throw Error('invalid-preview-step');
      return step;
    });
    return {name:scene.name, sha256:scene.sha256, html, steps};
  });
}

async function previewStep(page, step) {
  const target = step.selector === undefined ? null : page.locator('css='+step.selector);
  switch(step.op) {
    case 'viewport':
      await page.setViewportSize(previewViewports[step.size]);
      return {viewport:page.viewportSize()};
    case 'visible':
      await target.waitFor({state:'visible'});
      if (!await target.evaluate(el => {
        if (!el.checkVisibility({opacityProperty:true, visibilityProperty:true, contentVisibilityAuto:true})) return false;
        const box=el.getBoundingClientRect();
        const x=(Math.max(0,box.left)+Math.min(innerWidth,box.right))/2;
        const y=(Math.max(0,box.top)+Math.min(innerHeight,box.bottom))/2;
        return x>=box.left && x<box.right && y>=box.top && y<box.bottom && el.contains(document.elementFromPoint(x,y));
      })) throw Error('not-visible');
      return {visible:true};
    case 'text':
    case 'attribute': {
      const actual=step.op==='text' ? await target.innerText() : await target.getAttribute(step.name);
      if (actual!==step.value) throw Error('state-mismatch');
      return {value:actual};
    }
    case 'click':
      await target.click();
      return {clicked:true};
    case 'png': {
      await page.evaluate(() => document.fonts.ready.then(() => null));
      const png=await page.screenshot({animations:'disabled'});
      return {sha256:previewSHA(png), png:png.toString('base64'), viewport:page.viewportSize()};
    }
  }
}

async function privatePreview(request) {
  const cancelled=new AbortController();
  const cancel=()=>cancelled.abort();
  process.stdin.once('end',cancel);
  process.stdin.once('error',cancel);
  process.stdin.resume();
  const network=await isolation(request.probePort);
  const scenes=previewRequest(request.preview);
  cancelled.signal.throwIfAborted();
  const browser=await require(cfg.module).chromium.launch({
    executablePath:cfg.executable, chromiumSandbox:true, args:['--disable-partial-raster'],
  });
  const stop=()=>browser.close().catch(()=>{});
  cancelled.signal.addEventListener('abort',stop,{once:true});
  let status='complete';
  try {
    cancelled.signal.throwIfAborted();
    await previewReply({...network,browser:browser.version()});
    for (const scene of scenes) {
      cancelled.signal.throwIfAborted();
      const context=await browser.newContext({
        viewport:previewViewports.desktop, colorScheme:request.preview.colorScheme, timezoneId:'UTC',
        reducedMotion:'reduce', serviceWorkers:'block', acceptDownloads:false,
      });
      let index=-1;
      const started=performance.now();
      try {
        const page=await context.newPage();
        await context.routeWebSocket('**/*',socket=>socket.close());
        await context.route('**/*',route=>{
          const req=route.request();
          if (req.url()!==origin+'/' || req.method()!=='GET' || !req.isNavigationRequest() ||
              req.frame()!==page.mainFrame()) return route.abort();
          return route.fulfill({body:scene.html,headers:{
            'content-type':'text/html; charset=utf-8',
            'content-security-policy':"sandbox allow-scripts; default-src 'none'; img-src data:; font-src data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
          }});
        });
        if (!(await page.goto(origin+'/',{waitUntil:'load'}))?.ok()) throw Error('preview-not-served');
        await previewReply({step:{scene:scene.name,sha256:scene.sha256,op:'open',elapsedMs:Math.round(performance.now()-started)}});
        for (index=0;index<scene.steps.length;index++) {
          cancelled.signal.throwIfAborted();
          const step=scene.steps[index], start=performance.now();
          const result=await previewStep(page,step);
          if (page.url().split('#',1)[0]!==origin+'/') throw Error('preview-left-document');
          await previewReply({step:{scene:scene.name,index,op:step.op,result,elapsedMs:Math.round(performance.now()-start)}});
        }
      } catch(error) {
        cancelled.signal.throwIfAborted();
        const known=['not-visible','state-mismatch','preview-left-document','preview-not-served'];
        await previewReply({step:{scene:scene.name,index,op:scene.steps[index]?.op ?? 'open',
          error:known.includes(error.message) ? error.message : error.name==='TimeoutError' ? 'timeout' : 'browser-step-failed'}});
        status='partial';
        break;
      } finally {
        await context.close();
      }
    }
  } finally {
    cancelled.signal.removeEventListener('abort',stop);
    process.stdin.off('end',cancel);
    process.stdin.off('error',cancel);
    await browser.close();
  }
  cancelled.signal.throwIfAborted();
  return {status};
}

function previewReply(message) {
  return new Promise((resolve,reject) => {
    process.stdout.write(JSON.stringify(message)+'\n', error=>error ? reject(error) : resolve());
  });
}

// Full Chrome for the adapter's page. Its only way out is this proxy, and the adapter dials the one granted
// origin whatever arrives, so no socket of a page or of the browser reaches anything else.
async function live(request, rest) {
  const network = await isolation(request.probePort);
  const {origin, percent} = request.live;
  const target = new URL(origin);
  const authority = target.hostname + ':' + (target.port || (target.protocol === 'https:' ? 443 : 80));
  let link;
  const proxy = net.createServer(client => {
    let head = Buffer.alloc(0);
    const read = chunk => {
      head = Buffer.concat([head, chunk]);
      const end = head.indexOf('\r\n\r\n');
      if (end < 0) { if (head.length > 16384) client.destroy(); return; }
      client.off('data', read);
      const line = head.subarray(0, head.indexOf('\r\n')).toString();
      if (line === 'CONNECT ' + authority + ' HTTP/1.1') {
        client.write('HTTP/1.1 200 Connection Established\r\n\r\n');
        link.open(client, head.subarray(end + 4));
      } else if (target.protocol === 'http:' && line.split(' ')[1]?.startsWith(origin + '/')) link.open(client, head);
      else client.end('HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n');
    };
    client.on('data', read);
    client.on('error', () => {});
  });
  await new Promise(resolve => proxy.listen(0, '127.0.0.1', resolve));
  const profile = zoomProfile(percent);
  const chrome = spawn(cfg.executable, ['--headless', '--password-store=basic', '--use-mock-keychain', '--no-first-run',
    '--no-default-browser-check', '--disable-partial-raster', '--disable-background-networking', '--window-size=1440,900',
    '--proxy-server=http://127.0.0.1:' + proxy.address().port, '--proxy-bypass-list=<-loopback>',
    '--remote-debugging-port=0', '--remote-debugging-address=127.0.0.1', '--user-data-dir=' + profile, 'about:blank'],
  // Its own process group: helpers that outlive the browser process would write the profile again.
  {stdio:'ignore', detached:true});
  const kill = () => { try { process.kill(-chrome.pid, 'SIGKILL'); } catch {} };
  const remove = () => fs.rmSync(profile, {recursive:true, force:true, maxRetries:20, retryDelay:100});
  let ended = false;
  const end = () => {
    if (ended) return;
    ended = true;
    link?.destroy();
    const finish = () => { kill(); remove(); process.exit(0); };
    if (chrome.exitCode !== null || chrome.signalCode) finish();
    else { chrome.once('exit', finish); kill(); }
  };
  chrome.on('error', () => {});
  process.stdin.on('end', end);
  process.stdin.on('error', end);
  process.stdout.on('error', end);
  let port, devtools;
  for (let left = 600; !devtools; left--) {
    if (!left || chrome.exitCode !== null || chrome.signalCode) {
      kill();
      remove();
      throw Error('chrome-not-started');
    }
    await new Promise(resolve => setTimeout(resolve, 50));
    try { [port, devtools] = fs.readFileSync(path.join(profile,'DevToolsActivePort'), 'utf8').split('\n'); }
    catch (error) { if (error.code !== 'ENOENT') throw error; }
  }
  chrome.once('exit', end);
  process.stdout.write(JSON.stringify({...network, devtools}) + '\n');
  link = unitLink(process.stdin, process.stdout, rest, () => net.connect({host:'127.0.0.1', port:Number(port)}), 2);
}

(async () => {
  let reply;
  try {
    const [line, rest] = await unitLine(process.stdin);
    const request = JSON.parse(line);
    if (Object.hasOwn(request,'profile')) {
      try { await questionsReplay(request,rest); }
      catch { await previewReply({error:'questions-replay-refused'}); }
      process.exit(0);
    }
    if (request.live) return await live(request, rest);
    reply = request.preview ? await privatePreview(request) : await replay(request);
    // Only the first line of the failure: it can name a selector or a step, never page content.
  } catch (error) { reply = {error:String(error.message).split('\n')[0].slice(0,200)}; }
  process.stdout.write(JSON.stringify(reply) + '\n', () => process.exit(0));
})();
