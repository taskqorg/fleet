// Trusted MCP adapter: page operations stay inside the project origin grant.
const fs = require('node:fs');
const path = require('node:path');
const readline = require('node:readline');
const net = require('node:net');
const { AsyncLocalStorage } = require('node:async_hooks');
const { createHash, createHmac, randomBytes, randomUUID } = require('node:crypto');
const { crc32 } = require('node:zlib');
const runFile = require('node:util').promisify(require('node:child_process').execFile);
const cfg = JSON.parse(process.argv[1]);
const playwright = require(cfg.module);
const {chromium, errors} = playwright;
const damOrigin = cfg.damVerification && cfg.production?.origin === 'https://revilio.com'
  ? cfg.production.origin : undefined;
let browser, context, page, launched;
const viewports = {desktop:{width:1440,height:900}, mobile:{width:390,height:844}, 'nav-open':{width:1176,height:506}, '2k':{width:2560,height:1440}};
let activeScene;
// Repeats deploy/design-verifier/worker/chromium-flags.mjs: a picture taken here can become a design original.
const pixelFlags = ['--disable-partial-raster'];
const timeout=cfg.timeoutMs || 60000;
const problems = {
  deniedOrigin: ['denied', 'origin-denied', 'Use a granted URL. Close the private scene first if one is open.'],
  deniedTool: ['denied', 'tool-or-route-denied', 'Use a tool and route allowed by the current grant.'],
  deniedCapture: ['denied', 'capture-denied', 'Open an opted-in site, private scene, or granted loopback preview in a fresh browser.'],
  diagnosticOpen: ['denied', 'browser-already-open', 'Close the browser before starting request outcome capture.'],
  zoomOpen: ['denied', 'browser-already-open', 'Close the browser before configuring page zoom.'],
  replayPage: ['denied', 'replay-waits-on-open-browser', 'Close the open browser before starting another replay.'],
  zoomOrigin: ['denied', 'zoom-production-only', 'Close the browser to drop the configured zoom before opening anything but the granted production site.'],
  authority: ['denied', 'authority-changed', 'Verify the project browser grant before opening the page again.'],
  noPage: ['failed', 'page-not-open', 'Open a granted URL or private scene first.'],
  closed: ['failed', 'target-closed', 'Open the page again and inspect its state before another action.'],
  crash: ['failed', 'page-crashed', 'Open the page again and inspect its state before another action.'],
  scope: ['denied', 'page-outside-scope', 'Open a granted page and inspect its state before another action.'],
  launch: ['failed', 'launch-failed', 'Check project-browser host readiness before opening the page again.'],
  protocol: ['failed', 'browser-protocol-failed', 'Open the page again and inspect its state before another action.'],
  disconnected: ['failed', 'browser-disconnected', 'Open the page again and inspect its state before another action.'],
  timeout: ['timed out', 'operation-timeout', 'Inspect page state before deciding whether to issue a new action.'],
  navigationTimeout: ['timed out', 'navigation-timeout', 'Check the destination and inspect page state before another action.'],
  navigation: ['failed', 'navigation-failed', 'Check the destination and inspect page state before another action.'],
  evaluate: ['failed', 'page-evaluation-failed', 'Check the expression and inspect page state before another action.'],
  interact: ['failed', 'page-interaction-failed', 'Open the page and verify the target before another action.'],
  missing: ['failed', 'target-not-found', 'Nothing matched within five seconds. The page is still open. Read it, then wait or correct the selector.'],
  touch: ['failed', 'touch-unverified', 'Inspect the target and record the touch check as unverified.'],
  tab: ['denied', 'tab-unavailable', 'Use a unique same-origin link with the original granted page active.'],
  read: ['failed', 'page-read-failed', 'Open the page again and verify that it has rendered.'],
  capture: ['failed', 'capture-failed', 'Check preview readiness and the capture target before capturing again.'],
  emulate: ['failed', 'emulation-failed', 'Open the page again and check its viewport and color scheme.'],
  scene: ['failed', 'scene-open-failed', 'Check the scene build and recipe before opening it again.'],
  rejected: ['denied', 'site-access-rejected', 'Verify project site access before opening the page again.'],
  invalid: ['failed', 'invalid-arguments', 'Correct the tool arguments before another call.'],
  close: ['failed', 'cleanup-failed', 'Check project-browser host readiness before opening the page again.'],
  unknown: ['failed', 'unclassified', 'Inspect the tool arguments and open a granted page before another action.']
};
class BrowserProblem extends Error {
  constructor(reason, beforeAction = false) {
    super(reason);
    this.reason = reason;
    this.beforeAction = beforeAction;
  }
}
class BrowserLaunchProblem extends BrowserProblem {
  constructor(launchCause, stderrTail = '') {
    super('launch');
    this.launchCause = launchCause;
    this.stderrTail = stderrTail;
  }
}
// Keep the last 64 KiB of Chromium stderr; only a redacted 2 KiB tail leaves, and only to private logs.
const stderrLimit = 64 * 1024, stderrShown = 2048;
let stderrChunks = [], stderrSize = 0, launchDir = '';
function collectStderr(chunk) {
  stderrChunks.push(chunk);
  stderrSize += chunk.length;
  while (stderrSize > stderrLimit && stderrChunks.length > 1) stderrSize -= stderrChunks.shift().length;
}
function privatePaths() {
  const os = require('node:os'), values = [launchDir, process.env.HOME, os.homedir(), os.tmpdir(), cfg.executable, cfg.ownedExecutor];
  try { values.push(os.userInfo().homedir); } catch {}
  if (typeof cfg.executable === 'string' && cfg.executable) values.push(path.dirname(cfg.executable));
  return values.filter(value => typeof value === 'string' && value.length > 1 && value !== path.sep);
}
function stderrTail() {
  let text = Buffer.concat(stderrChunks).subarray(-stderrLimit).toString('utf8');
  // Redact secrets, the profile, home directories and the executable path before the tail is cut.
  for (const value of [...secrets, ...privatePaths()].sort((a,b)=>b.length-a.length)) text = text.split(value).join('[redacted]');
  return text.replace(/[\u0000-\u0009\u000b-\u001f\u007f]/g, '?').trim().slice(-stderrShown);
}
let browserFault;
// Set while Chromium is being started and connected: a timeout then is a browser that did not start, not a slow page.
let starting;
const crashedPages = new WeakSet();
function bounded(promise, onTimeout) {
 let timer;return Promise.race([promise,new Promise((_,reject)=>{timer=setTimeout(()=>{
   onTimeout?.();
   reject(new BrowserProblem('timeout'));
 },timeout);})]).finally(()=>clearTimeout(timer));
}
const operationClock = new AsyncLocalStorage();
function browserOperation(req, abort, progress) {
  if(!process.env.FLEET_HEAVY_CONTROL) return bounded(call(req,abort.signal,progress),()=>abort.abort());
  let timer, runningSince, remaining=timeout, finished=false;
  const clock = {
    signal: abort.signal,
    pause() {
      if(!timer)return;
      clearTimeout(timer);
      timer=undefined;
      remaining=Math.max(0,remaining-(performance.now()-runningSince));
    },
    resume() {
      if(finished || timer)return;
      runningSince=performance.now();
      timer=setTimeout(()=>{
        abort.abort();
        rejectTimeout(new BrowserProblem('timeout'));
      },remaining);
    }
  };
  let rejectTimeout;
  const expiry=new Promise((_,reject)=>{rejectTimeout=reject;});
  clock.resume();
  return Promise.race([operationClock.run(clock,()=>call(req,abort.signal,progress)),expiry]).finally(()=>{
    finished=true;
    clock.pause();
  });
}
const previews = new Set(cfg.previewOrigins);
const matrixEnabled = cfg.captureMatrix === true && previews.size > 0 && !damOrigin;
// Only the isolated full-Chrome smoke supplies this configuration. No project binding or tool argument sets it.
const qualifyPageZoom = cfg.qualifyPageZoom === true && !cfg.production && !cfg.privateScenes && !matrixEnabled;
let pageZoom = 100;
// The granted read-only Fleet verification target zooms in full Chrome inside the private network unit. liveZoom:
// the next production browser is that one; zoomUnit: its open link.
const liveZoomQualified = typeof cfg.zoomReplaySocket === 'string' && cfg.production?.managed === true &&
  cfg.production.fleetReadOnly === true && !damOrigin;
let liveZoom = false, zoomUnit;
const allowed = new Set(previews);
// Real zoom of local builds runs in the private network unit, so it goes with the loopback preview grant.
const replaySocket = typeof cfg.zoomReplaySocket === 'string' && previews.size > 0 && !damOrigin ? cfg.zoomReplaySocket : '';
if (cfg.production) allowed.add(cfg.production.origin);
const secrets = new Set();
const authority = new Map();
let readinessProbe, legacyFleet;
function readAuthority(grant) {
  if (new URL(grant.origin).origin !== grant.origin) throw Error('browser production origin invalid');
  // The owning executor passes only the selected project's authority over private IPC.
  let access;
  try {
    access = JSON.parse(fs.readFileSync(3, 'utf8'));
  } finally {
    fs.closeSync(3);
  }
  legacyFleet = !access.production;
  if (!legacyFleet && access.production.origin !== grant.origin) throw Error('browser authority unavailable');
  const headers = legacyFleet
    ? [{name:'CF-Access-Client-Id',value:access.clientId},{name:'CF-Access-Client-Secret',value:access.clientSecret}]
    : access.production.headers;
  readinessProbe = legacyFleet
    ? {path:'/api/ops/me',method:'POST',identityField:'email',expectedIdentity:'site-agents'}
    : access.production.readinessProbe;
  if ((!grant.managed && !headers.length) || !readinessProbe) throw Error('browser authority unavailable');
  for (const {name,value} of headers) {
    if (typeof value !== 'string' || !value || /[\u0000-\u001f\u007f]/.test(value)) throw Error('browser authority unavailable');
    authority.set(name.toLowerCase(), {name,value});
    secrets.add(value);
  }
}
function redactedJSON(value) {
  const text = JSON.stringify(value);
  if (!secrets.size) return text;
  const escaped = [...secrets].sort((a,b)=>b.length-a.length).map(text => text.replace(/[.*+?^$(){}|[\]\\]/g, '\\$&'));
  const pattern = new RegExp(escaped.join('|'), 'g');
  // Redact values and object keys before JSON escaping can disguise a match. Preserve valid JSON.
  return text.replace(/"(?:[^"\\]|\\.)*"|-?\d[\d.eE+-]*|true|false|null/g, token => {
    const value = String(JSON.parse(token));
    const clean = value.replace(pattern, '[redacted]');
    return clean === value ? token : JSON.stringify(clean);
  });
}
function requestOrigin(url) {
  try {
    const parsed = new URL(url);
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') return parsed.origin;
  } catch {}
}
function permitted(url) { return allowed.has(requestOrigin(url)); }
function isSceneURL(raw) {
  return typeof raw === 'string' && activeScene?.documentURL === raw.split('#', 1)[0];
}

// The pinned Playwright driver has the same client API and uses length-prefixed
// JSON over stdio. Running the driver in the ticket scope puts even the profile
// Playwright creates before exec under admission. Chromium still uses CDP pipes.
async function sceneBrowser(scene, options, signal) {
  if (!process.env.FLEET_HEAVY_CONTROL) return chromium.launch(options);
  const child = require('node:child_process').spawn(process.env.FLEET_HEAVY_EXECUTOR,
    ['heavy-local','--browser-scratch','chrome','--',process.execPath,path.join(path.dirname(require.resolve(cfg.module)), 'cli.js'),'run-driver'],
    {stdio:['pipe','pipe','ignore']});
  child.on('error',()=>child.stdout.destroy());
  child.stdin.on('error',()=>{});
  scene.stop = () => { child.stdin.destroy(); child.kill('SIGTERM'); };
  signal.addEventListener('abort', scene.stop, {once:true});
  try {
    signal.throwIfAborted();
    const [ready, rest] = await unitLine(child.stdout);
    if (ready !== 'admission-ready') throw new BrowserProblem('launch');
    signal.throwIfAborted();
    const connection = new playwright._connection.constructor();
    connection.onmessage = message => {
      const data = Buffer.from(JSON.stringify(message));
      const header = Buffer.alloc(4);
      header.writeUInt32LE(data.length);
      child.stdin.write(header);
      child.stdin.write(data);
    };
    child.stdout.once('close', () => connection.close('scene driver ended'));
    let pending = Buffer.alloc(0);
    const receive = data => {
      pending = Buffer.concat([pending, data]);
      while (pending.length >= 4) {
        const size = pending.readUInt32LE(0);
        if (pending.length < 4 + size) return;
        const frame = pending.subarray(4, 4 + size);
        pending = pending.subarray(4 + size);
        connection.dispatch(JSON.parse(frame));
      }
    };
    child.stdout.on('data', receive);
    receive(rest);
    child.stdout.resume();
    const scoped = await connection.initializePlaywright();
    return await scoped.chromium.launch(options);
  } finally {
    signal.removeEventListener('abort', scene.stop);
  }
}

async function openScene(args, signal) {
  const {name, recipeDigest, htmlSha256} = args;
  const digest = value => typeof value === 'string' && /^[a-f0-9]{64}$/.test(value);
  if (!cfg.privateScenes || Object.keys(args).length !== 3 ||
      typeof name !== 'string' || !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$/.test(name) ||
      !digest(recipeDigest) || !digest(htmlSha256)) throw new BrowserProblem('invalid', true);
  const {stdout} = await runFile(cfg.ownedExecutor, ['mcp', 'project-browser', 'read-scene', name, htmlSha256],
    {maxBuffer: 8 << 20, signal});
  const bundle = JSON.parse(stdout);
  const {digest: storedDigest, html: storedHTML, ...recipe} = JSON.parse(bundle.recipe);
  const hash = value => createHash('sha256').update(value).digest('hex');
  const html = Buffer.from(bundle.html,'base64');
  if (recipe.version !== 1 || typeof recipe.path !== 'string' || !/^\/[a-z0-9_/-]*$/i.test(recipe.path) ||
      storedDigest !== recipeDigest || storedHTML !== htmlSha256 || hash(html) !== htmlSha256 ||
      hash('fleet:preview-recipe:v1\0' + JSON.stringify(recipe)) !== recipeDigest ||
      !html.includes('data-preview-recipe="' + recipeDigest + '"')) throw new BrowserProblem('scene', true);

  await close();
  signal.throwIfAborted();
  const scene = {documentURL:'https://fleet-scene.invalid/' + randomUUID()};
  activeScene = scene;
  productionContext = false;
  usedProduction = false;
  const isolated = await sceneBrowser(scene, {
    executablePath:path.join(process.env.PATH.split(path.delimiter)[0],'fleet-scene-chromium'),
    chromiumSandbox:true, args:pixelFlags, timeout,
  }, signal);
  if (activeScene !== scene) {
    await isolated.close();
    throw Error('private scene closed during launch');
  }
  browser = isolated;
  context = await browser.newContext({deviceScaleFactor:1, serviceWorkers:'block', acceptDownloads:false});
  const current = await context.newPage();
  page = current;
  observePage(current);
  await applyEmulation(current);
  await context.route('**/*', async route => {
    const request = route.request();
    if (request.url() !== scene.documentURL || request.method() !== 'GET' ||
        !request.isNavigationRequest() || request.frame() !== current.mainFrame()) return route.abort();
    // An opaque origin keeps storage and privileged APIs away from scene code. The kernel
    // network fence also covers APIs that do not use intercepted HTTP requests.
    return route.fulfill({body:html,headers:{
      'content-type':'text/html; charset=utf-8',
      'cache-control':'no-store',
      'content-security-policy':"sandbox allow-scripts; default-src 'none'; img-src data:; font-src data:; style-src 'unsafe-inline'; script-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
      'x-content-type-options':'nosniff',
    }});
  });
  await context.routeWebSocket('**/*',socket=>socket.close());
  const url = scene.documentURL + '#' + recipe.path;
  await current.goto(url,{waitUntil:'domcontentloaded',timeout});
  requireScopedPage(current);
  if (await current.locator('body').getAttribute('data-preview-recipe',{timeout}) !== recipeDigest)
    throw Error('wrong private scene document');
  return textResult({url,recipeDigest,htmlSha256});
}
let damFrame;
const damVerificationPath = '/site/verification';
const damPages = new Map([
  [damVerificationPath, []],
  ['/review/index', ['project_id', 'model_id', 'person_id']],
  ['/review/view', ['id', 'project_id', 'model_id']],
  ['/model/list', []],
  ['/video/view', ['id', 'verification_producer_id']],
  ['/project/view', ['id', 'verification_producer_id']],
  ['/project/missing', ['id', 'verification_producer_id']],
]);
function damURL(raw) {
  if (!damOrigin || typeof raw !== 'string' || !raw.startsWith(damOrigin + '/')) return;
  const url = new URL(raw);
  // Admit only literal paths and queries, including before Chromium normalizes navigation input.
  if (raw !== damOrigin + url.pathname + url.search || /[%\\]/.test(raw)) return;
  return url;
}
function damPage(raw) {
  const url = damURL(raw);
  const keys = damPages.get(url?.pathname);
  if (!keys) return;
  const seen = new Set();
  if (url.search) {
    for (const field of url.search.slice(1).split('&')) {
      const match = /^([a-z_]+)=([1-9][0-9]*)$/.exec(field);
      if (!match || !keys.includes(match[1]) || seen.has(match[1])) return;
      seen.add(match[1]);
    }
  }
  if (keys[0] === 'id' && !seen.has('id')) return;
  if (url.pathname.startsWith('/project/') && !seen.has('verification_producer_id')) return;
  return url;
}
function damRequestKind(sessionId, event, raw = event.request.url) {
  if (event.request.method !== 'GET' || sessionId !== primarySession || event.frameId !== damFrame) return;
  const type = event.resourceType;
  if (type === 'Document' && damPage(raw)) return 'document';
  const url = damURL(raw);
  if (!url || url.search) return;
  const asset = /^\/assets\/[a-f0-9]+\/(?:[a-zA-Z0-9_-]+\/)*[a-zA-Z0-9_.-]+\.(css|js)$/.exec(url.pathname)?.[1];
  if (type === 'Stylesheet' && (asset === 'css' || url.pathname === '/css/site.css')) return 'style';
  if (type === 'Script' && (asset === 'js' || url.pathname === '/js/review.js')) return 'script';
}
function inlineDisposition(value) {
  return /^inline(?:\s*;|\s*$)/i.test(value);
}
function damResponseAllowed(kind, sessionId, event) {
  if (event.responseErrorReason) return false;
  const headers = event.responseHeaders ?? [];
  if (headers.some(({name,value}) => name.toLowerCase() === 'content-disposition' && !inlineDisposition(value))) return false;
  if ([301,302,303,307,308].includes(event.responseStatusCode)) {
    const locations = headers.filter(({name}) => name.toLowerCase() === 'location');
    if (locations.length !== 1) return false;
    const target = locations[0].value;
    const absolute = target.startsWith('/') ? damOrigin + target : target;
    return damRequestKind(sessionId, event, absolute) === kind;
  }
  const types = headers.filter(({name}) => name.toLowerCase() === 'content-type');
  if (types.length !== 1) return false;
  const mime = types[0].value.split(';')[0].trim().toLowerCase();
  if (kind === 'document') return mime === 'text/html' ||
    (mime === 'text/plain' && damPage(event.request.url)?.pathname === damVerificationPath);
  if (kind === 'style') return mime === 'text/css';
  return ['text/javascript','application/javascript','application/x-javascript'].includes(mime);
}
let control, primaryTarget, primarySession, profileDir, initialResolve, initialReject, closing, nextCommand = 0;
let usedProduction = false;
let productionContext = false;
let tab;
// Session settings from `emulate`: reapplied to every page this session opens, including after a preview/production context switch.
let emulation;
async function applyEmulation(current) {
  if (!emulation) return;
  await current.setViewportSize(viewports[emulation.viewport]);
  await current.emulateMedia({colorScheme:emulation.colorScheme,reducedMotion:'reduce'});
}
let generationCheck, generationTimer;
let requestOutcomes, requestOutcomeFrame;

// Bound the reply and the in-flight state together. A read releases completed slots.
const requestOutcomeLimit = 256;
function initialRequestId(capture, networkId) {
  return createHmac('sha256',capture.seed).update(primarySession + ':' + networkId).digest('hex').slice(0,32);
}
const diagnosticReads = new Map([['/home','GET /{screen...}'], ['/ui-release.json','GET /ui-release.json']]);
function diagnosticOperation({url, method}) {
  const {pathname} = new URL(url);
  if (method === 'GET') {
    if (/^\/api\/results\/[^/]+$/.test(pathname)) return 'GET /api/results/{id}';
    return diagnosticReads.get(pathname);
  }
  if (method === 'POST' && pathname === '/api/tools') return 'POST /api/tools';
  if (method !== 'POST' || !pathname.startsWith('/api/ops/')) return;
  const name = pathname.slice('/api/ops/'.length);
  if (Object.hasOwn(cfg.requestOutcomeOps,name)) return name;
}
function observedTraceId(headers) {
  const header = Object.entries(headers).find(([name]) => name.toLowerCase() === 'traceparent');
  if (typeof header?.[1] !== 'string') return;
  const fields = /^00-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}$/.exec(header[1].trim());
  if (fields && !/^0+$/.test(fields[1]) && !/^0+$/.test(fields[2])) return fields[1];
}
function finishRequest(capture, requestId, timestamp, outcome, status) {
  const request = capture.pending.get(requestId);
  if (!request) return;
  capture.pending.delete(requestId);
  capture.completed.push({
    operation:request.operation, requestId:request.id, startedAtMs:request.startedAtMs,
    durationMs:Math.max(0, Math.round((timestamp - request.timestamp) * 1000)),
    navigationStartedAtMs:capture.navigationStartedAtMs, outcome,
    ...(request.traceId ? {traceId:request.traceId} : {}),
    ...(Number.isInteger(status) ? {status} : {}),
  });
}
function observeNetwork({method, params:event, sessionId}) {
  const capture = requestOutcomes;
  if (!capture || closing || !requestOutcomeFrame || sessionId !== primarySession) return;
  const requestId = event.requestId;
  if (method === 'Network.requestWillBeSent') {
    // Chromium reuses a network ID on redirects. Finish the approved hop before selecting the next.
    if (event.redirectResponse) finishRequest(capture,requestId,event.timestamp,'response',event.redirectResponse.status);
    if (event.frameId !== requestOutcomeFrame || requestOrigin(event.request.url) !== capture.origin) return;
    const navigation = event.type === 'Document';
    if (!navigation && (!['Fetch','XHR'].includes(event.type) || requestOrigin(event.documentURL) !== capture.origin)) return;
    const startedAtMs = Math.round(event.wallTime * 1000);
    if (navigation) capture.navigationStartedAtMs = startedAtMs;
    if (capture.pending.size + capture.completed.length >= requestOutcomeLimit) {
      capture.omitted++;
      return;
    }
    const operation = navigation ? 'document_navigation' : diagnosticOperation(event.request);
    const traceId = !navigation && operation && !event.redirectResponse ? observedTraceId(event.request.headers) : undefined;
    capture.pending.set(requestId,{
      id:event.redirectResponse ? randomBytes(16).toString('hex') : initialRequestId(capture, requestId),
      operation:operation ?? 'same_origin_fetch', traceId, startedAtMs, timestamp:event.timestamp,
    });
    return;
  }
  const request = capture.pending.get(requestId);
  if (!request) return;
  if (method === 'Network.responseReceived') request.status = event.response.status;
  else if (method === 'Network.loadingFailed') {
    finishRequest(capture,requestId,event.timestamp,event.canceled === true ? 'cancelled' : 'error',request.status);
  } else if (method === 'Network.loadingFinished') {
    if (Number.isInteger(request.status)) finishRequest(capture,requestId,event.timestamp,'response',request.status);
    else {
      capture.pending.delete(requestId);
      capture.incomplete++;
    }
  }
}
async function requestOutcomeTool(args) {
  if (!cfg.requestOutcomeOps || damOrigin) throw new BrowserProblem('deniedTool', true);
  if (args?.action === 'start' && Object.keys(args).length === 2 && typeof args.origin === 'string') {
    if (!allowed.has(args.origin)) throw new BrowserProblem('deniedOrigin', true);
    if (browser || launched || closing) throw new BrowserProblem('diagnosticOpen', true);
    requestOutcomes = {origin:args.origin, seed:randomBytes(32), pending:new Map(), completed:[], incomplete:0, omitted:0};
    return textResult({started:true});
  }
  if (args?.action !== 'read' || Object.keys(args).length !== 1 || !requestOutcomes) {
    throw new BrowserProblem('invalid', true);
  }
  const capture = requestOutcomes;
  if (capture.origin === cfg.production?.origin) {
    try { await requireGeneration(); }
    catch { throw new BrowserProblem('authority', true); }
  }
  const result = textResult({
    requests:capture.completed, pending:capture.pending.size, incomplete:capture.incomplete, omitted:capture.omitted,
  });
  capture.completed = [];
  capture.incomplete = capture.omitted = 0;
  return result;
}
function requestTraceId(sessionId, event, origin) {
  const capture = requestOutcomes;
  if (capture?.origin !== origin || origin !== cfg.requestOutcomeTraceOrigin ||
      sessionId !== primarySession || !requestOutcomeFrame || event.frameId !== requestOutcomeFrame ||
      !event.networkId || event.redirectedRequestId ||
      !['Fetch','XHR'].includes(event.resourceType) || authority.has('traceparent') ||
      Object.keys(event.request.headers).some(name => name.toLowerCase() === 'traceparent')) return;
  const name = diagnosticOperation(event.request);
  if (!name || !(diagnosticReads.has(new URL(event.request.url).pathname) || cfg.requestOutcomeOps[name] === true)) return;
  const tracked = capture.pending.get(event.networkId);
  if (tracked?.operation === name) return initialRequestId(capture,event.networkId);
  // Fetch can pause before Network reports the requesting document. Require Chromium's
  // same-origin fetch metadata on this path and derive the same opaque ID either way.
  if (!tracked && requestOrigin(page?.url()) === origin &&
      capture.pending.size + capture.completed.length < requestOutcomeLimit &&
      Object.entries(event.request.headers).some(([name,value]) => name.toLowerCase() === 'sec-fetch-site' && value === 'same-origin')) {
    return initialRequestId(capture,event.networkId);
  }
}

// The Go binary asks: it answers only to the run's own owner (dialMCPOwner), while the socket's folder is one a
// run's shells can write.
function ownerGeneration() {
  return runFile(cfg.ownedExecutor, ['mcp', 'project-browser', 'generation'], {timeout}).then(() => true, () => false);
}
const reportedPaths=new Map();
function recordWithOwner(action, payload) {
  return new Promise(resolve=>{
    let socket;
    try { socket=net.createConnection(process.env.FLEET_MCP_OWNER); } catch { return resolve({}); }
    let response='';
    socket.setTimeout(timeout,()=>socket.destroy());
    socket.on('connect',()=>socket.write(JSON.stringify({action,generation:process.env.FLEET_MCP_GENERATION,...payload})+'\n'));
    socket.on('data',chunk=>{ response+=chunk; });
    socket.on('error',()=>resolve({}));
    socket.on('close',()=>{
      try { resolve(JSON.parse(response) ?? {}); }
      catch { resolve({}); }
    });
  });
}
// reportCall: tell the owner the run's browser loaded url, a page of the managed target, with a successful
// document response. Acceptance matches these paths against the pages the task requested; the launch probe is
// never one. Awaited, so a page counts before the tool answers; a concurrent call for the same path waits for the
// same report, and a lost report is retried on the next load. A single-page app that answers 200 for an unknown
// route still counts as loaded: the worker's evidence shows the page itself.
async function reportCall(url) {
  if(!cfg.checkGeneration||!process.env.FLEET_MCP_OWNER)return;
  let path;
  try { path=new URL(url).pathname; } catch { return; }
  if(!path||path.length>512)return;
  if(!reportedPaths.has(path)) {
    if(reportedPaths.size>=64)return;
    reportedPaths.set(path,recordWithOwner('browser-call',{path}).then(reply=>reply.recorded===true));
  }
  const report=reportedPaths.get(path);
  if(!await report && reportedPaths.get(path)===report)reportedPaths.delete(path);
}
async function requireGeneration() {
  if(!cfg.checkGeneration)return;
  const socket=control;
  generationCheck ??= ownerGeneration().finally(()=>{ generationCheck=undefined; });
  if(!await generationCheck) {
    if(productionContext && control===socket)failClosed('authority');
    throw new BrowserProblem('authority');
  }
}
const pending = new Map();
const tabSessions = new Map();
const captureDocuments = new Map();
const tabRetired = new BrowserProblem('closed');
async function close() {
  if(closing)return closing;
  closing=(async()=>{
    clearInterval(generationTimer);
    const owned=context, child=launched, directory=profileDir, socket=control;
    const scene=activeScene;
    const isolated=activeScene && browser;
    activeScene=undefined;
    requestOutcomeFrame=undefined;
    pageZoom=100;
    liveZoom=false;
    const unit=zoomUnit;
    zoomUnit=undefined;
    if (requestOutcomes) {
      requestOutcomes.incomplete += requestOutcomes.pending.size;
      requestOutcomes.pending.clear();
    }
    browser=context=page=launched=profileDir=tab=undefined;
    tabSessions.clear();
    captureDocuments.clear();
    for(const {reject} of pending.values())reject(new BrowserProblem('closed'));
    pending.clear();
    // The owned dependency wrapper can exit before its Chromium group has stopped.
    const disconnected=socket && socket.readyState===WebSocket.OPEN
      ? new Promise(resolve=>socket.addEventListener('close',resolve,{once:true})) : undefined;
    let failed=false;
    try {
      try {if(owned)await bounded(owned.close());}catch {failed=true;}
      try {if(isolated)await bounded(isolated.close());}catch {failed=true;}
      if(child && child.exitCode===null && !child.signalCode) {
        try {
          await bounded(new Promise((resolve,reject)=>{child.once('exit',resolve);child.once('error',()=>reject(Error('browser-close-failed')));child.kill('SIGTERM');}));
        }catch {child.kill('SIGKILL');failed=true;}
      }
      unit?.close();
      if(disconnected)try {await bounded(disconnected);}catch {failed=true;}
    } finally {
      scene?.stop?.();
      control=undefined;
      // Chromium resumes paused requests on detach. Do not detach a live interceptor.
      if(!disconnected)socket?.close();
    }
    if(directory)await fs.promises.rm(directory,{recursive:true,force:true,maxRetries:20,retryDelay:100});
    if(failed)throw new BrowserProblem('close');
  })();
  try {await closing;}finally{closing=undefined;}
}
function targetSend(sessionId,method,params={}) {
  const ownerTab=tabSessions.get(sessionId);
  if (ownerTab?.retiring) return Promise.reject(tabRetired);
  return new Promise((resolve,reject)=>{
    const id=++nextCommand;
    const timer=setTimeout(()=>{pending.delete(id);reject(new BrowserProblem('timeout'));failClosed('timeout');},timeout);
    pending.set(id,{method,ownerTab,resolve:value=>{clearTimeout(timer);resolve(value);},reject:error=>{clearTimeout(timer);reject(error);}});
    try {control.send(JSON.stringify({id,method,params,...(sessionId?{sessionId}:{})}));}
    catch {const waiter=pending.get(id);pending.delete(id);waiter.reject(new BrowserProblem('protocol'));}
  });
}
async function paused(sessionId,event) {
  if(closing)return; // Leave requests paused until the owned browser exits.
  const ownerTab=tabSessions.get(sessionId);
  if (ownerTab?.retiring) return; // Closing the tab discards its paused requests.
  const request=event.request;
  const origin = requestOrigin(request.url);
  const production = origin === cfg.production?.origin;
  const blocked = () => targetSend(sessionId,'Fetch.failRequest',{requestId:event.requestId,errorReason:'BlockedByClient'});
  if(!allowed.has(origin) || (ownerTab && origin!==ownerTab.origin) ||
      ((cfg.production?.managed || damOrigin) && production !== productionContext))
    return blocked();
  if (production && cfg.production.fleetReadOnly && !['GET','HEAD'].includes(request.method) &&
      cfg.requestOutcomeOps[diagnosticOperation(request)] !== true) return blocked();
  if (ownerTab?.destination) {
    if (sessionId!==ownerTab.session || event.resourceType!=='Document' ||
        event.responseStatusCode || event.responseErrorReason) return blocked();
    const url=new URL(request.url);
    url.hash='';
    if (url.href!==ownerTab.destination) return blocked();
    ownerTab.destination=undefined;
  }
  let kind;
  if (damOrigin && production) {
    kind = damRequestKind(sessionId,event);
    if (!kind) return blocked();
  }
  const response = event.responseStatusCode || event.responseErrorReason;
  if (kind && response && !damResponseAllowed(kind,sessionId,event)) return blocked();
  const authenticated = production && (!kind || kind === 'document');
  const privateHeaders = [...authority.values()];
  const containsAuthority = (name,value) => privateHeaders.some(secret => name.includes(secret.value) || String(value).includes(secret.value));
  if(response) {
    const original = event.responseHeaders ?? [];
    const responseHeaders = original.filter(({name,value})=>{
      const lower = name.toLowerCase();
      return !lower.startsWith('cf-access-') && !authority.has(lower) && !containsAuthority(name,value) &&
        !(lower==='set-cookie' && (kind || /^\s*CF_Authorization=/i.test(value)));
    });
    if(responseHeaders.length===original.length)
      return targetSend(sessionId,'Fetch.continueResponse',{requestId:event.requestId});
    return targetSend(sessionId,'Fetch.continueResponse',{requestId:event.requestId,responseCode:event.responseStatusCode,...(event.responseStatusText?{responsePhrase:event.responseStatusText}:{}),responseHeaders});
  }
  const traceId = production && requestTraceId(sessionId,event,origin);
  const requestHeaders=Object.entries(request.headers)
    .filter(([name,value])=>{
      const lower = name.toLowerCase();
      if(lower.startsWith('cf-access-client-') || authority.has(lower)) return false;
      if (kind && ['authorization','cookie','referer','range'].includes(lower)) return false;
      return (production && !kind) || !containsAuthority(name,value);
    })
    .map(([name,value])=>({name,value:String(value)}));
  if(production) {
    const socket=control;
    await requireGeneration();
    if(closing || control!==socket || ownerTab?.retiring)return;
    usedProduction = true;
    if(authenticated) requestHeaders.push(...privateHeaders);
    if(traceId) requestHeaders.push({name:'traceparent',value:`00-${traceId}-${randomBytes(8).toString('hex')}-01`});
  }
  // CDP overrides only this request; redirected requests are paused and checked again.
  await targetSend(sessionId,'Fetch.continueRequest',{requestId:event.requestId,headers:requestHeaders,...(production?{interceptResponse:true}:{})});
}
async function attached(event, parentSession) {
  if(closing)return;
  const parentTab=tabSessions.get(parentSession);
  const candidate=tab;
  if (parentTab?.retiring) return;
  const {sessionId,targetInfo}=event;
  if(targetInfo.type==='service_worker') {await targetSend(null,'Target.closeTarget',{targetId:targetInfo.targetId});return;}
  if(targetInfo.type==='page') {
    if (!primaryTarget) {
      primaryTarget=targetInfo.targetId;
      primarySession=sessionId;
    } else if (candidate?.created && targetInfo.targetId===(await candidate.created).targetId && candidate===tab && !closing) {
      candidate.session=sessionId;
      tabSessions.set(sessionId,candidate);
    } else {
      await targetSend(null,'Target.closeTarget',{targetId:targetInfo.targetId});
      return;
    }
  }
  if (parentTab) tabSessions.set(sessionId,parentTab);
  // Children (including out-of-process frames/workers) must be intercepted before resuming.
  await targetSend(sessionId,'Target.setAutoAttach',{autoAttach:true,waitForDebuggerOnStart:true,flatten:true});
  const observe = requestOutcomes && sessionId === primarySession &&
    (!cfg.production?.managed || (requestOutcomes.origin === cfg.production.origin) === productionContext);
  const documentRelease = cfg.captureObservations && cfg.production?.fleetReadOnly && productionContext && targetInfo.type==='page';
  const damPage = damOrigin && productionContext && sessionId === primarySession;
  if (damPage || observe || documentRelease) {
    const {frameTree} = await targetSend(sessionId,'Page.getFrameTree');
    if (observe) requestOutcomeFrame = frameTree.frame.id;
    if (damPage && !observe) damFrame = frameTree.frame.id;
    if (documentRelease) captureDocuments.set(sessionId,{frame:frameTree.frame.id});
    if (observe || documentRelease) {
      // Request metadata only. Do not enable preservation of network payloads.
      await targetSend(sessionId,'Network.enable',{maxTotalBufferSize:0,maxResourceBufferSize:0,maxPostDataSize:0});
    }
  }
  if(cfg.production && ['page','iframe'].includes(targetInfo.type))await targetSend(sessionId,'Network.setCacheDisabled',{cacheDisabled:true});
  await targetSend(sessionId,'Fetch.enable',{patterns:[{urlPattern:'*',requestStage:'Request'}]});
  await targetSend(sessionId,'Runtime.runIfWaitingForDebugger');
  if(targetInfo.targetId===primaryTarget)initialResolve();
  if(tabSessions.get(sessionId)===tab && tab?.session===sessionId)tab.intercepted();
}
const fetchResolutions = new Set(['Fetch.continueRequest','Fetch.continueResponse','Fetch.failRequest']);
async function targetMessage(event) {
  const message=JSON.parse(event.data);
  if('id' in message) {
    const waiter=pending.get(message.id);if(!waiter)return;
    pending.delete(message.id);
    // A navigation can destroy an intercepted request before Chromium handles its resolution.
    // This reply means there is no request left to release. Other errors still fail closed.
    if(message.error && !(fetchResolutions.has(waiter.method) &&
      message.error.code === -32602 && message.error.message === 'Invalid InterceptionId.')) {
      waiter.reject(new BrowserProblem('protocol'));
    } else waiter.resolve(message.result);
  } else if(message.method==='Fetch.requestPaused') await paused(message.sessionId,message.params);
  else if(message.method==='Target.attachedToTarget') await attached(message.params,message.sessionId);
  else if(message.method==='Target.detachedFromTarget') {
    tabSessions.delete(message.params.sessionId);
    captureDocuments.delete(message.params.sessionId);
  } else if(message.method?.startsWith('Network.')) {
    if (message.method==='Network.responseReceived') recordDocumentRelease(message.sessionId,message.params);
    observeNetwork(message);
  }
}
function recordDocumentRelease(session, {frameId,loaderId,type,response}) {
  const document = captureDocuments.get(session);
  if (!document || document.frame !== frameId || type !== 'Document' || !loaderId ||
      requestOrigin(response.url) !== cfg.production.origin || response.status < 200 || response.status >= 300 ||
      response.fromServiceWorker || response.fromDiskCache) return;
  const release = Object.entries(response.headers).find(([name])=>name.toLowerCase()==='x-fleet-document-release')?.[1];
  if (typeof release === 'string' && release.length <= 128 && /^[0-9.]+:[0-9a-f]{40}:[0-9.]+:[0-9a-f]{40}$/.test(release)) {
    Object.assign(document,{loader:loaderId,release});
  }
}
function failClosed(reason = 'protocol') {
  if(closing)return;
  browserFault ??= reason;
  if(initialReject)initialReject(new BrowserProblem(reason));
  // The origin fence may already be down on transport loss.
  launched?.kill('SIGKILL');
  zoomUnit?.close();
  close().catch(()=>{});
}
async function prepareBrowser(production) {
  try { await open(production); }
  catch (error) {
    if (error instanceof BrowserProblem) throw error;
    throw new BrowserProblem('launch');
  }
}

async function connectZoomUnit(socketPath, signal, pageOpen = false, profile) {
  if (!process.env.FLEET_HEAVY_CONTROL) return net.connect({path:socketPath, signal});
  signal?.throwIfAborted();
  const {Duplex} = require('node:stream');
  const child = require('node:child_process').spawn(process.env.FLEET_HEAVY_EXECUTOR,
    ['zoom-transport',socketPath,...(profile ? [profile] : [])], {stdio:['pipe','pipe','ignore']});
  child.on('error',()=>child.stdout.destroy());
  child.stdin.on('error',()=>{});
  const stop = () => { child.stdin.destroy(); child.kill('SIGTERM'); };
  signal?.addEventListener('abort', stop, {once:true});
  child.once('exit', () => signal?.removeEventListener('abort', stop));
  try {
    const waiting = unitLine(child.stdout);
    // Requests are processed in order. An open page can hold the last
    // reservation while its only way to close is behind this replay.
    let ready, rest;
    if (pageOpen) {
      try { [ready, rest] = await bounded(waiting, stop); }
      catch (error) {
        if (error instanceof BrowserProblem && error.reason === 'timeout') throw new BrowserProblem('replayPage', true);
        throw error;
      }
    } else [ready, rest] = await waiting;
    if (ready !== 'admission-ready' || rest.length) throw Error('zoom-admission-unavailable');
    signal?.throwIfAborted();
    const stream = Duplex.from({readable:child.stdout, writable:child.stdin});
    stream.once('close', stop);
    return stream;
  } catch (error) {
    stop();
    throw error;
  }
}

async function launchChromium() {
  const owned=Boolean(process.env.FLEET_MCP_GENERATION);
  const admitted=Boolean(process.env.FLEET_HEAVY_CONTROL);
  const executable=owned ? cfg.ownedExecutor : cfg.executable;
  const signal=operationClock.getStore()?.signal;
  signal?.throwIfAborted();
  if(!executable)throw Error('browser-owned-dependency-unready');
  if(admitted && !owned)throw Error('browser-admission-launch-unavailable');
  const temp=require('node:os').tmpdir();
  profileDir=admitted ? path.join(temp,'fleet-browser-'+randomUUID()) : fs.mkdtempSync(path.join(temp,'fleet-browser-'));
  if (!admitted && pageZoom !== 100) {
    const profile = path.join(profileDir,'Default');
    const level = Math.log(pageZoom / 100) / Math.log(1.2);
    fs.mkdirSync(profile,{mode:0o700});
    fs.writeFileSync(path.join(profile,'Preferences'),JSON.stringify({
      partition:{default_zoom_level:{x:level}}
    }),{mode:0o600,flag:'wx'});
  }
  starting='no DevTools endpoint before timeout';
  // Match Playwright's credential-store isolation; macOS must not open the user's Keychain.
  const flags=['--headless','--password-store=basic','--use-mock-keychain','--no-first-run','--no-default-browser-check','--remote-debugging-port=0','--remote-debugging-address=127.0.0.1',...pixelFlags,'--user-data-dir='+profileDir,'about:blank'];
  const spawn=require('node:child_process').spawn;
  const launchArgs=cfg.ownerBrowserLaunch
    ? ['owner-heavy-browser',String(pageZoom),...flags]
    : ['heavy-local','chrome','--',executable,'heavy-browser',profileDir,String(pageZoom),...flags];
  launched=admitted
    ? spawn(process.env.FLEET_HEAVY_EXECUTOR,launchArgs,{stdio:['ignore','pipe','pipe']})
    : spawn(executable,flags,{stdio:['ignore','ignore','pipe'],...(owned?{argv0:'fleet-browser-chromium'}:{})});
  launched.on('error',()=>failClosed('launch'));
  stderrChunks=[];stderrSize=0;launchDir=profileDir;
  launched.stderr?.on('data',collectStderr);
  launched.stderr?.on('error',()=>{});
  const endpointFile=path.join(profileDir,'DevToolsActivePort');
  const child=launched;
  const cancelLaunch=()=>child.kill('SIGTERM');
  signal?.addEventListener('abort',cancelLaunch,{once:true});
  let watcher;
  let stop;
  let exit;
  let spawnError;
  let endpoint;
  try {
    if(admitted) {
      const output=readline.createInterface({input:child.stdout});
      const lines=output[Symbol.asyncIterator]();
      const clock=operationClock.getStore();
      try {
        clock?.pause();
        const grant=await lines.next();
        signal?.throwIfAborted();
        clock?.resume();
        if(grant.done || grant.value!=='admission-ready')throw new BrowserLaunchProblem('browser admission failed');
        const ready=await lines.next();
        if(ready.done || ready.value!=='profile-ready')throw new BrowserLaunchProblem('admitted browser did not create a profile');
      } finally {
        clock?.resume();
        output.close();
        child.stdout.resume();
      }
    }
    endpoint=await bounded(new Promise((resolve,reject)=>{
      stop=()=>reject(Error('browser-launch-failed'));
      // Only process status crosses the adapter boundary. Paths, messages and stderr stay private.
      exit=(code,signal)=>{
        if(signal) {
          const known=['SIGABRT','SIGBUS','SIGILL','SIGINT','SIGKILL','SIGSEGV','SIGTERM','SIGTRAP'];
          reject(new BrowserLaunchProblem('signal '+(known.includes(signal)?signal:'unknown')));
        } else {
          reject(new BrowserLaunchProblem('exit '+(Number.isInteger(code) && code>=0 && code<=255?code:'unknown')));
        }
      };
      spawnError=error=>{
        const known=['EACCES','ENOENT','EPERM'];
        reject(new BrowserLaunchProblem('spawn '+(known.includes(error.code)?error.code:'unknown')));
      };
      const check=()=>{
        try {
          // Creation can be observed before Chromium has written the full port and browser UUID.
          const value=fs.readFileSync(endpointFile,'utf8');
          const match=/^([1-9]\d{0,4})\n(\/devtools\/browser\/[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$/.exec(value);
          if(match && Number(match[1])<=65535)resolve(match.slice(1));
        } catch(error) {
          if(error.code!=='ENOENT') reject(error);
        }
      };
      watcher=fs.watch(profileDir,check);
      watcher.once('error',stop);
      // Let stderr drain after the exit, but never wait on a descendant that keeps the pipe open.
      child.once('exit',(code,signal)=>{let done=false;const finish=()=>{if(!done){done=true;exit(code,signal);}};child.once('close',finish);setTimeout(finish,250);});
      child.once('error',spawnError);
      check();
    }));
  } catch(error) {
    // Report how Chromium ended, or that it never published a DevTools endpoint, with its stderr.
    if(error instanceof BrowserLaunchProblem)throw new BrowserLaunchProblem(error.launchCause,stderrTail());
    child.kill('SIGKILL');
    throw new BrowserLaunchProblem(error instanceof BrowserProblem && error.reason==='timeout'?'no DevTools endpoint before timeout':'no DevTools endpoint',stderrTail());
  } finally {
    signal?.removeEventListener('abort',cancelLaunch);
    watcher?.close();
    child.removeAllListeners('exit');
    child.off('error',spawnError);
  }
  return endpoint;
}
async function open(production = false) {
  starting=undefined;
  if(closing)await closing;
  if(liveZoom && !production)throw new BrowserProblem('zoomOrigin', true);
  if(browser && (cfg.production?.managed || damOrigin) && production !== productionContext)await close();
  if(browser)return;
  if (production && cfg.checkManagedIdentityOnOpen && !process.env.FLEET_HEAVY_CONTROL)
    throw new BrowserProblem('launch', true);
  productionContext=production;
  if(production && cfg.checkGeneration) {
    await requireGeneration();
    // Revoke an idle open context as well as one sending requests.
    generationTimer=setInterval(()=>{requireGeneration().catch(()=>{});},cfg.generationCheckMs);
  }
  primaryTarget=primarySession=undefined;
  damFrame=undefined;
  usedProduction=false;
  let endpoint;
  if(liveZoom && production) {
    // The same page, adapter guards and grant, with full Chrome in the unit's private network.
    starting='zoom unit gave no DevTools endpoint before timeout';
    endpoint=await openZoomUnit(async()=>{
      const link=await connectZoomUnit(cfg.zoomReplaySocket,operationClock.getStore()?.signal);
      try {
        if (cfg.checkGeneration) await requireGeneration();
        return link;
      } catch (error) { link.destroy(); throw error; }
    },cfg.production.origin,pageZoom,bounded,unit=>{zoomUnit=unit;})
      .catch(error=>{throw new BrowserLaunchProblem(error.message);});
  } else endpoint=await launchChromium();
  const [port,socketPath]=endpoint;
  starting='CDP connect failed';
  try {
    browser=await bounded(chromium.connectOverCDP('http://127.0.0.1:'+port,{timeout}));
  } catch(error) {
    const child=launched;
    if(!child)throw new BrowserLaunchProblem('CDP connect failed');
    const ended=(child.exitCode ?? null)!==null||(child.signalCode ?? null)!==null;
    const knownSignals=['SIGABRT','SIGBUS','SIGILL','SIGINT','SIGKILL','SIGSEGV','SIGTERM','SIGTRAP'];
    const cause=child.signalCode?'signal '+(knownSignals.includes(child.signalCode)?child.signalCode:'unknown')
      :ended?'exit '+(Number.isInteger(child.exitCode) && child.exitCode>=0 && child.exitCode<=255?child.exitCode:'unknown')
      :'CDP connect failed';
    throw new BrowserLaunchProblem(cause,stderrTail());
  }
  context=browser.contexts()[0];
  const socket=control=new WebSocket('ws://127.0.0.1:'+port+socketPath);
  const failSocket=()=>{if(control===socket)failClosed();};
  await bounded(new Promise((resolve,reject)=>{socket.addEventListener('open',resolve,{once:true});socket.addEventListener('error',()=>reject(Error('browser-protocol-failed')),{once:true});}));
  socket.addEventListener('message',event=>{
    if(control===socket)targetMessage(event).catch(error=>{if (error!==tabRetired) failSocket();});
  });
  const disconnected=()=>{if(control===socket)failClosed('disconnected');};
  socket.addEventListener('error',disconnected);
  socket.addEventListener('close',disconnected);
  const initialReady=new Promise((resolve,reject)=>{initialResolve=resolve;initialReject=reject;});
  initialReady.catch(()=>{});
  await targetSend(null,'Target.setAutoAttach',{autoAttach:true,waitForDebuggerOnStart:true,flatten:true});
  await bounded(initialReady);
  await targetSend(null,'Browser.setDownloadBehavior',{behavior:'deny'});
  await context.routeWebSocket('**/*',socket=>{try {socket.close().catch(()=>failClosed());}catch {failClosed();}});
  page=context.pages()[0] || await context.newPage();
  observePage(page);
  await applyEmulation(page);
  if (production && cfg.production?.managed && cfg.checkManagedIdentityOnOpen) {
    try {
      await bounded(checkProduction(cfg.production));
      await requireGeneration();
    } catch (error) {
      await close();
      throw error;
    }
  }
  starting=undefined;
}
function actionTool(name, description, properties, required) {
  return {
    name,
    description: description + ' Returns result, URL and title. Pass includeText: true when you need rendered body text.',
    inputSchema: {type:'object',properties:{...properties,includeText:{type:'boolean'}},required,additionalProperties:false}
  };
}
const tools = [
  actionTool('navigate', 'Open an explicitly granted project preview or production URL. Unsolicited popups, ungranted origins, downloads and WebSockets are blocked.', {url:{type:'string'}}, ['url']),
  actionTool('evaluate', 'Evaluate JavaScript in the current granted page for DOM, manifest, image dimensions, display-mode and application assertions. Network remains origin-scoped; cookies and authority values are redacted from results.', {expression:{type:'string'}}, ['expression']),
  {name:'read',description:'Read current page title, URL and rendered body text; no network inspection.',inputSchema:{type:'object',properties:{},additionalProperties:false}},
  actionTool('click', 'Click a unique Playwright locator selector on the current page.', {selector:{type:'string'}}, ['selector']),
  actionTool('fill', 'Fill a unique input locator on the current page.', {selector:{type:'string'},value:{type:'string'}}, ['selector','value']),
  actionTool('press', 'Send a trusted Playwright key or chord such as Escape, ArrowDown, Space, Enter or Shift+Tab. Optionally focus a unique locator first.', {key:{type:'string'},selector:{type:'string'}}, ['key']),
  actionTool('drag', 'Perform a trusted pointer drag from a unique source locator to a unique target locator. Optional steps interpolate pointer movement (default 10).', {source:{type:'string'},target:{type:'string'},steps:{type:'integer',minimum:1}}, ['source','target']),
  actionTool('tap', 'Tap a unique main-document CSS selector with Chromium touch input. Returns observed pointerType and isTrusted for pointer down and up.', {selector:{type:'string',minLength:1}}, ['selector']),
  {name:'open_tab',description:'Follow a unique same-origin link in a new tab. Returns the new tab URL and focus. See return_tab.',
    inputSchema:{type:'object',properties:{selector:{type:'string',minLength:1}},required:['selector'],additionalProperties:false}},
  {name:'return_tab',description:'Close the extra tab and activate the original page. Returns its URL and focus. Use evaluate to compare control focus, scroll and card state.',
    inputSchema:{type:'object',properties:{},additionalProperties:false}},
  {name:'zoom',description:'Configure native page zoom at 100% (reset), 125%, or 200% before opening a qualified browser: the granted read-only Fleet site on a host with the private browser unit. Measure after navigation; close before the next level. Other runtimes report unsupported.',
    inputSchema:{type:'object',properties:{percent:{enum:[100,125,200]}},required:['percent'],additionalProperties:false}},
  {name:'emulate',description:'Set Chromium layout and color scheme on the owned page, before or after navigating. Desktop is 1440x900, mobile is 390x844, nav-open is 1176x506, 2k is 2560x1440 CSS pixels, all at device scale 1 with reduced motion.',inputSchema:{type:'object',properties:{viewport:{enum:Object.keys(viewports)},colorScheme:{enum:['dark','light']}},required:['viewport','colorScheme'],additionalProperties:false}},
  {name:'screenshot',description:'Capture a granted loopback preview, private scene, or opted-in HTTPS site as PNG. Use {} for the current viewport or {selector} for a unique simple element. Pass full: true to capture a unique block (clear of sticky chrome), an explicit vertical scrollport (such as .work-route), or without selector the document as one PNG or a bounded overlapping sequence with complete/partial status. Use a fresh browser for previews after production. For an app page that scrolls inside one container, {singlePage: true, scrollport: ".work-route:not([inert])"} returns one native PNG of the whole window: only the window height grows for that capture, then size, scroll and focus are restored; status impossible or partial says why. Returns run-private path(s) and dimensions for artifact_save. Site screenshots may contain personal data and stay in the current project.',inputSchema:{type:'object',properties:{selector:{type:'string',minLength:1},full:{type:'boolean'},singlePage:{const:true},scrollport:{type:'string',minLength:1}},additionalProperties:false}},
  {name:'close',description:'Close the owned browser and clean its temporary profile.',inputSchema:{type:'object',properties:{},additionalProperties:false}}
];
const replayTool = {name:'zoom_replay',description:'Real page zoom 100, 125, 200 and reset for one or two built single page apps, in full Chrome inside a private network. Put each build (index.html, assets, optional replay.json {"replies":[{"path","request"?,"status"?,"contentType"?,"body"}]}) in a folder under $TMPDIR. Unanswered requests come back in misses. Returns CSS size, device pixel ratio, visual viewport scale and a PNG path per frame.',
  inputSchema:{type:'object',properties:{builds:{type:'array',items:{type:'string'},minItems:1,maxItems:2},path:{type:'string'},viewport:{enum:Object.keys(viewports)},colorScheme:{enum:['dark','light']},waitFor:{type:'string'},profile:{enum:['questions-f3-v1'],description:'Fixed non-writing Questions comparison. Supply only two builds, reference then candidate.'}},required:['builds'],additionalProperties:false}};
const damChecks = new Map([
  ['verificationMarker', [damVerificationPath]],
  ['reviewQueue', ['/review/index','/review/view']],
  ['modelsHeading', ['/model/list']],
  ['sceneDossier', ['/video/view']],
  ['missingBadge', ['/project/view']],
  ['openChecklist', ['/project/view']],
  ['missingModels', ['/project/missing']],
  ['participantPrompt', ['/video/view']],
  ['focusModels', ['/video/view']],
]);
const damTools = [
  {name:'navigate', description:'Open a granted DAM production URL. Returns only a boolean.',
    inputSchema:{type:'object',properties:{url:{type:'string'}},required:['url'],additionalProperties:false}},
  {name:'assert', description:'Run a fixed DAM verification check on the current page. Use verificationMarker on /site/verification, reviewQueue for card counts, modelsHeading or sceneDossier for panel visibility, missingBadge then openChecklist and missingModels for the producer checklist, and participantPrompt or focusModels for the producer scene.',
    inputSchema:{type:'object',properties:{check:{enum:[...damChecks.keys()]}},required:['check'],additionalProperties:false}},
  tools.find(tool=>tool.name==='close'),
];
const projectTools = !damOrigin ? [...tools] : previews.size ? [
  {...tools[0], description:tools[0].description + ' For DAM production use only url; returns a boolean.'},
  ...tools.slice(1), damTools[1]
] : damTools;
if (matrixEnabled) projectTools.push({
  name:'capture_matrix',
  description:'Fleet Lab trial. Assert and capture ordered frames on granted loopback previews. An identical candidate, fixture and recipe resume in the same execution.',
  inputSchema:{type:'object',additionalProperties:false,required:['candidateSha','dataSha256','frames'],properties:{
    candidateSha:{type:'string',pattern:'^[0-9a-f]{40}$'},
    dataSha256:{type:'string',pattern:'^[0-9a-f]{64}$'},
    frames:{type:'array',minItems:1,items:{type:'object',additionalProperties:false,
      required:['url','viewport','colorScheme','assertExpr','capture'],properties:{
        url:{type:'string'}, viewport:{enum:['desktop','mobile']}, colorScheme:{enum:['dark','light']},
        assertExpr:{type:'string',minLength:1},
        capture:{type:'object',properties:{selector:{type:'string',minLength:1}},additionalProperties:false},
      }}},
  }},
});
if (cfg.privateScenes) projectTools.push({
  name:'open_scene',description:'Open a private built scene from the current run. Build with preview:scene --build-only under FLEET_SCENE_DIR, then pass the directory name and the two recipe hashes. Use read, evaluate, emulate and screenshot on the opened document. Close before navigating to a project URL.',
  inputSchema:{type:'object',properties:{name:{type:'string'},recipeDigest:{type:'string'},htmlSha256:{type:'string'}},
    required:['name','recipeDigest','htmlSha256'],additionalProperties:false},
});
if (cfg.requestOutcomeOps && !damOrigin) projectTools.push({
  name:'request_outcomes',
  description:'Opt into sanitized Chromium request outcomes for one exact granted origin. Start with origin before opening the browser, read to drain observations, and close the browser to end capture.',
  inputSchema:{type:'object',properties:{action:{enum:['start','read']},origin:{type:'string'}},
    required:['action'],additionalProperties:false},
});
const missingLink = 'a.btn[href^="/project/missing?"]';
const participantPrompt = '#scene-participant-prompt';
async function damNavigate(current, url) {
  const response = await current.goto(url,{waitUntil:'domcontentloaded',timeout});
  if (!response?.ok() || !damPage(current.url())) throw Error('DAM navigation failed');
  return {loaded:true};
}
async function damAssert(current, args, signal) {
  const url = damPage(current.url());
  const routes = damChecks.get(args.check);
  if (Object.keys(args).length !== 1 || !routes?.includes(url?.pathname)) throw Error('DAM check denied');
  const producer = url.searchParams.has('verification_producer_id');
  switch (args.check) {
  case 'verificationMarker':
    return {verified:await verifyDAMMarker(signal)};
  case 'reviewQueue': {
    const cards = await current.locator('.review-list > a').count();
    const checkCards = await current.locator('.review-list > a .dossier-dot[title="check"]').count();
    return {cards,checkCards,matches:cards > 0 && cards === checkCards};
  }
  case 'modelsHeading':
    return {visible:await current.getByRole('heading',{name:'Models',exact:true}).isVisible()};
  case 'sceneDossier':
    if (producer) throw Error('DAM check denied');
    return {visible:await current.locator('.dossier-panel').isVisible()};
  case 'missingBadge': {
    if (!await current.locator(missingLink).isVisible()) throw Error('DAM checklist link unavailable');
    const badge = current.locator(missingLink+' .badge');
    if (!await badge.isVisible()) return {visible:false,count:0};
    const text = (await badge.innerText({timeout})).trim();
    const count = Number(text);
    if (!/^[1-9][0-9]*$/.test(text) || !Number.isSafeInteger(count)) throw Error('DAM checklist badge invalid');
    return {visible:true,count};
  }
  case 'openChecklist': {
    const link = await current.locator(missingLink).getAttribute('href',{timeout});
    const destination = damPage(damOrigin + link);
    if (destination?.pathname !== '/project/missing' ||
        ['id','verification_producer_id'].some(key=>destination.searchParams.get(key) !== url.searchParams.get(key)))
      throw Error('DAM checklist link denied');
    return damNavigate(current,destination.href);
  }
  case 'missingModels': {
    const red = await current.locator('table.table > tbody .dossier-dot.bg-danger').count();
    const yellow = await current.locator('table.table > tbody .dossier-dot.bg-warning').count();
    return {red,yellow,count:red+yellow};
  }
  case 'participantPrompt':
    if (!producer) throw Error('DAM check denied');
    return {visible:await current.locator(participantPrompt).isVisible()};
  case 'focusModels':
    if (!producer) throw Error('DAM check denied');
    await current.locator(participantPrompt+' button[aria-controls="scene-models"]').click({timeout});
    return {focused:await current.locator('.select2-search__field[aria-labelledby="scene-models-label"]:focus').isVisible()};
  }
}
function requireScopedPage(current) {
  if (crashedPages.has(current)) throw new BrowserProblem('crash');
  if (!current || current !== page || current.isClosed?.()) throw new BrowserProblem('closed');
  if (!(activeScene ? isSceneURL(current.url()) : permitted(current.url()))) throw new BrowserProblem('scope');
  if (tab && current!==tab.original && requestOrigin(current.url())!==tab.origin) throw new BrowserProblem('scope');
}
function observePage(current) {
  current.on?.('crash', () => crashedPages.add(current));
}
async function capturedDocumentRelease(current) {
  const session = tab && current !== tab.original ? tab.session : primarySession;
  const document = captureDocuments.get(session);
  if (!document?.release) return;
  const {frameTree} = await targetSend(session,'Page.getFrameTree').catch(()=>({}));
  if (frameTree?.frame?.loaderId === document.loader) return document.release;
}
async function press(current, {key, selector}) {
  if (typeof key !== 'string' || !key || (selector !== undefined && (typeof selector !== 'string' || !selector))) throw new BrowserProblem('invalid', true);
  if (selector !== undefined) await current.locator(selector).focus({timeout});
  requireScopedPage(current);
  await current.keyboard.press(key);
}
async function drag(current, {source, target, steps = 10}) {
  if (typeof source !== 'string' || !source || typeof target !== 'string' || !target || !Number.isSafeInteger(steps) || steps < 1) throw new BrowserProblem('invalid', true);
  const destination = current.locator(target);
  // Resolve a unique visible destination before pressing the mouse button.
  await destination.waitFor({state:'visible',timeout});
  requireScopedPage(current);
  await current.locator(source).dragTo(destination,{steps,timeout});
}
async function tap(current, {selector, includeText, ...extra}) {
  if (typeof selector !== 'string' || !selector || Object.keys(extra).length ||
      (includeText !== undefined && typeof includeText !== 'boolean')) throw new BrowserProblem('invalid', true);
  const locator=current.locator('css='+selector);
  const cdp=await context.newCDPSession(current);
  let executionContextId, enabled=false;
  const evaluate=async expression=>{
    const result=await cdp.send('Runtime.evaluate',{expression,contextId:executionContextId,returnByValue:true});
    if (result.exceptionDetails) throw new BrowserProblem('touch');
    return result.result.value;
  };
  try {
    await cdp.send('Emulation.setTouchEmulationEnabled',{enabled:true,maxTouchPoints:1});
    enabled=true;
    await locator.click({trial:true,timeout});
    const box=await locator.boundingBox({timeout});
    if (!box) throw new BrowserProblem('touch');
    const x=box.x+box.width/2, y=box.y+box.height/2;
    const {frameTree}=await cdp.send('Page.getFrameTree');
    ({executionContextId}=await cdp.send('Page.createIsolatedWorld',{frameId:frameTree.frame.id,worldName:'fleet-touch-evidence'}));
    const ready=await evaluate('('+((selector,x,y)=>{
      const matches=document.querySelectorAll(selector);
      const target=matches[0];
      if (matches.length!==1 || !target.contains(document.elementFromPoint(x,y))) return false;
      const events={};
      const controller=new AbortController();
      for (const type of ['pointerdown','pointerup']) {
        target.addEventListener(type,event=>{
          if (event.isTrusted) events[type]={pointerType:event.pointerType,isTrusted:event.isTrusted};
        },{capture:true,signal:controller.signal});
      }
      globalThis.finishFleetTap=()=>{
        controller.abort();
        delete globalThis.finishFleetTap;
        return events;
      };
      return true;
    }).toString()+')('+[selector,x,y].map(value=>JSON.stringify(value)).join(',')+')');
    if (!ready) throw new BrowserProblem('touch');
    requireScopedPage(current);
    await cdp.send('Input.dispatchTouchEvent',{type:'touchStart',touchPoints:[{x,y}]});
    await cdp.send('Input.dispatchTouchEvent',{type:'touchEnd',touchPoints:[]});
    const events=await evaluate('finishFleetTap()');
    if (!['pointerdown','pointerup'].every(type=>events[type]?.pointerType==='touch' && events[type]?.isTrusted))
      throw new BrowserProblem('touch');
    return events;
  } finally {
    try {
      if (executionContextId!==undefined) await evaluate('globalThis.finishFleetTap?.()');
    } finally {
      try {
        if (enabled) await cdp.send('Emulation.setTouchEmulationEnabled',{enabled:false});
      } finally {
        await cdp.detach();
      }
    }
  }
}
async function openTab(current, args) {
  if (activeScene || tab) throw new BrowserProblem('tab', true);
  const {selector}=args;
  if (typeof selector!=='string' || !selector || Object.keys(args).length!==1) throw new BrowserProblem('invalid', true);
  const source=current.url();
  const link=await current.evaluate(selector=>{
    const links=document.querySelectorAll(selector);
    const link=links[0];
    if (links.length!==1 || !(link instanceof HTMLAnchorElement) ||
        !link.hasAttribute('href') || link.hasAttribute('download')) return null;
    return link.href;
  },selector);
  if (!link || !permitted(link) || requestOrigin(link)!==requestOrigin(source))
    throw new BrowserProblem('tab', true);
  requireScopedPage(current);
  const destination=new URL(link);
  destination.hash='';
  tab={original:current,origin:requestOrigin(source),destination:destination.href};
  const ready=new Promise(resolve=>{tab.intercepted=resolve;});
  const pageEvent=context.waitForEvent('page',{timeout});
  tab.created=targetSend(null,'Target.createTarget',{url:'about:blank'});
  const [opened,{targetId}]=await Promise.all([pageEvent,tab.created,ready]);
  const cdp=await context.newCDPSession(opened);
  try {
    const {targetInfo}=await cdp.send('Target.getTargetInfo');
    if (targetInfo.targetId!==targetId) throw new BrowserProblem('tab');
  } finally {
    await cdp.detach();
  }
  observePage(opened);
  await applyEmulation(opened);
  const response=await opened.goto(link,{waitUntil:'domcontentloaded'});
  // The loaded document may already have changed its address through the History API.
  if (!response?.ok() || response.url().split('#',1)[0]!==destination.href || tab.destination ||
      requestOrigin(opened.url())!==tab.origin || current.url()!==source)
    throw new BrowserProblem('tab');
  await opened.bringToFront();
  page=opened;
}
async function returnTab(args) {
  if (Object.keys(args).length) throw new BrowserProblem('invalid', true);
  if (!tab) throw new BrowserProblem('tab', true);
  tab.retiring=true;
  for (const [id,waiter] of pending) {
    if (waiter.ownerTab!==tab) continue;
    pending.delete(id);
    waiter.reject(tabRetired);
  }
  await page.close();
  page=tab.original;
  tab=undefined;
  requireScopedPage(page);
  await page.bringToFront();
}
async function tabResult(current, production) {
  requireScopedPage(current);
  const focused=await current.evaluate(()=>document.hasFocus());
  for (const cookie of await context.cookies()) if(cookie.value) secrets.add(cookie.value);
  if(production) await requireGeneration();
  requireScopedPage(current);
  return {content:[{type:'text',text:redactedJSON({url:current.url(),focused})}]};
}
function textResult(value) {
  return {content:[{type:'text',text:JSON.stringify(value)}]};
}
async function emulate(args, persist = true) {
  if (args === null || typeof args !== 'object' || Array.isArray(args)) throw new BrowserProblem('invalid', true);
  const {viewport, colorScheme} = args;
  if (typeof viewport !== 'string' || !Object.hasOwn(viewports, viewport) ||
      (colorScheme !== 'dark' && colorScheme !== 'light') ||
      Object.keys(args).length !== 2) throw new BrowserProblem('invalid', true);
  // Keep the current page's production or preview context when changing viewport.
  await prepareBrowser(liveZoom || (productionContext && Boolean(page)));
  const current = page;
  if(current.url()!=='about:blank') requireScopedPage(current);
  const size = viewports[viewport];
  if (persist) emulation = {viewport, colorScheme};
  await current.setViewportSize(size);
  await current.emulateMedia({colorScheme,reducedMotion:'reduce'});
  if(current !== page || current.url()!=='about:blank') requireScopedPage(current);
  return textResult({...size,colorScheme,deviceScaleFactor:1});
}
function loopbackPreview(raw) {
  if (!previews.has(requestOrigin(raw))) return false;
  const origin = new URL(raw);
  return origin.protocol === 'http:' && ['localhost','127.0.0.1'].includes(origin.hostname);
}
function requirePreview(current, beforeCapture = false, allowSite = false) {
  requireScopedPage(current);
  if (activeScene) return false;
  const url = current.url();
  if (allowSite && cfg.production?.capture === true && !damOrigin &&
      (!cfg.production.fleetReadOnly || cfg.checkGeneration === true) &&
      requestOrigin(url) === cfg.production.origin) return true;
  if (usedProduction || !loopbackPreview(url)) throw new BrowserProblem('deniedCapture', beforeCapture);
  return false;
}
// PNG tEXt chunk (keyword Fleet, value Possible personal data), including length and CRC.
const personalDataChunk = Buffer.from('0000001c74455874466c65657400506f737369626c6520706572736f6e616c20646174616c8a9930','hex');
function protectedPNG(png, captureId) {
  if (!captureId) return Buffer.concat([png.subarray(0,33),personalDataChunk,png.subarray(33)]);
  const data = Buffer.from('tEXtFleetCapture\0'+captureId,'ascii');
  const chunk = Buffer.alloc(data.length+8);
  chunk.writeUInt32BE(data.length-4);
  data.copy(chunk,4);
  chunk.writeUInt32BE(crc32(data),chunk.length-4);
  return Buffer.concat([png.subarray(0,33),personalDataChunk,chunk,png.subarray(33)]);
}
function savePNGData(png, checkpoint, possiblePersonalData, observation) {
  const root = cfg.captureDir;
  if(!root || !path.isAbsolute(root) || !fs.lstatSync(root).isDirectory()) throw Error('capture directory unavailable');
  if(png.length < 33 || png.subarray(0,8).toString('hex') !== '89504e470d0a1a0a' ||
      png.toString('ascii',12,16) !== 'IHDR') throw Error('invalid screenshot PNG');
  const width = png.readUInt32BE(16);
  const height = png.readUInt32BE(20);
  if(!width || !height) throw Error('invalid screenshot dimensions');
  const dir = fs.mkdtempSync(path.join(root,'browser-capture-'));
  const file = path.join(dir,possiblePersonalData ? 'screenshot-possible-personal-data.png' : 'screenshot.png');
  try {
    if (possiblePersonalData && !observation?.id) png = protectedPNG(png);
    fs.writeFileSync(file,png,{flag:'wx',mode:0o600});
    if (checkpoint) fs.renameSync(file, checkpoint);
  } catch(error) {
    fs.rmSync(dir,{recursive:true,force:true});
    throw error;
  }
  if (checkpoint) fs.rmdirSync(dir);
  return {path:checkpoint ?? file,width,height,...(possiblePersonalData ? {possiblePersonalData:true} : {}),
    ...(observation ? {observationRecorded:observation.recorded,...(observation.receipt ? {observation:observation.receipt} : {})} : {})};
}
function validCapture(args, allowFull = true) {
  if (allowFull && args && (args.singlePage !== undefined || args.scrollport !== undefined))
    return Object.keys(args).length === 2 && args.singlePage === true &&
      typeof args.scrollport === 'string' && Boolean(args.scrollport.trim());
  return args && typeof args === 'object' && !Array.isArray(args) &&
    Object.keys(args).every(key=>key==='selector' || (allowFull && key==='full')) &&
    (args.selector === undefined || (typeof args.selector === 'string' && Boolean(args.selector.trim()))) &&
    (args.full === undefined || typeof args.full === 'boolean');
}
const fullCaptureMaxFrames = 12;
const fullCaptureMaxPageHeight = 16000;
const fullCaptureGeometryTolerance = 2;
function clipInside(rect, vw, vh) {
  const left = Math.max(0, Math.ceil(rect.left));
  const top = Math.max(0, Math.ceil(rect.top));
  const right = Math.min(vw, Math.floor(rect.right));
  const bottom = Math.min(vh, Math.floor(rect.bottom));
  const x = Math.max(0, Math.min(vw - 1, right > left ? left : Math.floor(rect.left)));
  const y = Math.max(0, Math.min(vh - 1, bottom > top ? top : Math.floor(rect.top)));
  const width = Math.max(0, Math.min(vw - x, right > left ? right - left : Math.round(rect.right - rect.left)));
  const height = Math.max(0, Math.min(vh - y, bottom > top ? bottom - top : Math.round(rect.bottom - rect.top)));
  return {x, y, width, height};
}
function overlapFor(usableHeight) {
  return usableHeight >= 60 ? Math.min(Math.round(usableHeight * 0.15), 96) : Math.floor(usableHeight * 0.25);
}
async function captureVerifiedFrame(current, takePNG, signal, checkpoint, allowSite, possiblePersonalData, isNavigated) {
  const observe = possiblePersonalData && cfg.captureObservations && cfg.checkGeneration;
  const capture = observe && typeof crc32 === 'function' ? {id:randomUUID()} : undefined;
  if (capture) {
    await recordWithOwner('browser-capture',{capture});
    signal.throwIfAborted();
    requireScopedPage(current);
    if (isNavigated()) throw Error('page navigated during capture');
  }
  let png = await takePNG();
  const capturedAt = Date.now();
  if (possiblePersonalData && cfg.production.fleetReadOnly) {
    const authorized = await checkGenericProduction(cfg.production).catch(() => false);
    if (!authorized) {
      failClosed('authority');
      throw new BrowserProblem('authority');
    }
  }
  let observation = observe ? {recorded:false} : undefined;
  if (capture && !isNavigated()) {
    const {product,userAgent} = await targetSend(null,'Browser.getVersion').catch(()=>({}));
    const chromiumPlatform = /\bAndroid\b/.test(userAgent) ? '' : /\bLinux\b/.test(userAgent) ? 'linux' :
      /\bWindows\b/.test(userAgent) ? 'win32' : /\bMacintosh\b/.test(userAgent) ? 'darwin' : '';
    const documentRelease = await capturedDocumentRelease(current);
    png = protectedPNG(png,capture.id);
    const {recorded,receipt} = await recordWithOwner('browser-capture',{capture:{...capture,capturedAt,chromium:product,chromiumPlatform,
      documentRelease,sha256:createHash('sha256').update(png).digest('hex')}});
    observation = {id:capture.id,recorded:recorded===true,receipt};
  }
  if (possiblePersonalData) await requireGeneration();
  if (requirePreview(current, false, allowSite) !== possiblePersonalData || isNavigated()) {
    throw Error('page navigated during capture');
  }
  // Publish bytes only after the final scope check. No asynchronous write can outlive a timed-out call.
  signal.throwIfAborted();
  return savePNGData(png, checkpoint, possiblePersonalData, observation);
}
async function settleFrame(current) {
  await current.evaluate(async () => {
    try { if (document.fonts?.ready) await document.fonts.ready; } catch {}
    await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
  });
}
function inspectFullTargetInPage([targetEl, portEl, mode]) {
  const doc = document.scrollingElement || document.documentElement;
  const vw = window.innerWidth, vh = window.innerHeight;
  const isDoc = !portEl || portEl === doc || portEl === document.documentElement || portEl === document.body;
  const isScrollable = el => {
    const st = getComputedStyle(el);
    return ['auto','scroll','overlay'].includes(st.overflowY) && el.scrollHeight > el.clientHeight + 1;
  };
  const intersect = (a, b) => {
    const left = Math.max(a.left, b.left), top = Math.max(a.top, b.top);
    const right = Math.min(a.right, b.right), bottom = Math.min(a.bottom, b.bottom);
    return {left, top, right, bottom, width:Math.max(0, right - left), height:Math.max(0, bottom - top)};
  };
  const clientRect = el => {
    const r = el.getBoundingClientRect();
    const left = r.left + el.clientLeft, top = r.top + el.clientTop;
    return {left, top, right:left + el.clientWidth, bottom:top + el.clientHeight, width:el.clientWidth, height:el.clientHeight};
  };
  let portRect = {left:0, top:0, right:vw, bottom:vh, width:vw, height:vh};
  if (!isDoc) {
    portRect = intersect(portRect, clientRect(portEl));
    for (let p = portEl.parentElement; p && p !== document.documentElement; p = p.parentElement) {
      const st = getComputedStyle(p);
      if (st.overflowX !== 'visible' || st.overflowY !== 'visible') portRect = intersect(portRect, clientRect(p));
    }
  }
  const targetRect = targetEl ? (() => {
    const r = targetEl.getBoundingClientRect();
    return {left:r.left, top:r.top, right:r.right, bottom:r.bottom, width:r.width, height:r.height};
  })() : {left:0, top:0, right:doc.scrollWidth, bottom:doc.scrollHeight, width:doc.scrollWidth, height:doc.scrollHeight};
  const bandLeft = targetEl ? Math.max(portRect.left, targetRect.left) : portRect.left;
  const bandRight = targetEl ? Math.min(portRect.right, targetRect.right) : portRect.right;
  let topInset = 0, bottomInset = 0;
  if (bandRight > bandLeft && portRect.height > 0) {
    for (const o of document.querySelectorAll('*')) {
      if (o === targetEl || (targetEl && o.contains(targetEl))) continue;
      if (mode === 'block' && targetEl && targetEl.contains(o)) continue;
      const st = getComputedStyle(o);
      if (st.position !== 'fixed' && st.position !== 'sticky') continue;
      if (st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0) continue;
      const r = o.getBoundingClientRect();
      if (r.width <= 0 || r.height <= 0) continue;
      if (Math.min(r.right, bandRight) - Math.max(r.left, bandLeft) <= 4) continue;
      if (r.bottom <= portRect.top || r.top >= portRect.bottom) continue;
      if (r.top <= portRect.top + 2 && r.bottom < portRect.bottom - 2) {
        topInset = Math.max(topInset, r.bottom - portRect.top);
      } else if (r.bottom >= portRect.bottom - 2 && r.top > portRect.top + 2) {
        bottomInset = Math.max(bottomInset, portRect.bottom - r.top);
      }
    }
  }
  const checkVirtual = root => {
    if (!root) return false;
    const nodes = [root, ...root.querySelectorAll('[aria-rowcount],[data-virtualized],[data-virtual]')];
    for (const el of nodes) {
      const dv = el.getAttribute('data-virtualized') ?? el.getAttribute('data-virtual');
      if (dv !== null && dv !== 'false') return true;
      const rc = el.getAttribute('aria-rowcount');
      if (rc !== null) {
        const total = Number(rc);
        if (Number.isInteger(total) && total > 0) {
          const mounted = el.querySelectorAll('[role="row"],[aria-rowindex]').length;
          if (mounted < total) return true;
        }
      }
    }
    return false;
  };
  let innerScrollport = false;
  if (mode === 'document') {
    for (const el of document.querySelectorAll('*')) {
      if (el === doc || el === document.documentElement || el === document.body) continue;
      if (el.closest('[inert]')) continue;
      const st = getComputedStyle(el);
      if (st.display === 'none' || st.visibility === 'hidden') continue;
      if (!isScrollable(el)) continue;
      const vis = intersect({left:0, top:0, right:vw, bottom:vh}, el.getBoundingClientRect());
      if (vis.width >= 100 && vis.height >= 100) { innerScrollport = true; break; }
    }
  }
  const activePort = isDoc ? doc : portEl;
  const scrollTop = isDoc ? window.scrollY : activePort.scrollTop;
  const scrollLeft = isDoc ? window.scrollX : activePort.scrollLeft;
  const scrollHeight = activePort.scrollHeight;
  const clientHeight = isDoc ? vh : activePort.clientHeight;
  const scrollWidth = activePort.scrollWidth;
  const clientWidth = isDoc ? vw : activePort.clientWidth;
  return {
    vw, vh, isDoc, portRect, targetRect,
    topInset:Math.ceil(topInset), bottomInset:Math.ceil(bottomInset),
    scrollTop, scrollLeft, scrollHeight, clientHeight, scrollWidth, clientWidth,
    maxScrollTop:Math.max(0, scrollHeight - clientHeight),
    targetScrollWidth:targetEl ? targetEl.scrollWidth : doc.scrollWidth,
    targetScrollHeight:targetEl ? targetEl.scrollHeight : doc.scrollHeight,
    virtualized:checkVirtual(targetEl || document.body || doc),
    innerScrollport,
  };
}
function checkClipOcclusionInPage([targetEl, clip, mode]) {
  if (!targetEl || clip.width < 1 || clip.height < 1) return false;
  const clipRight = clip.x + clip.width, clipBottom = clip.y + clip.height;
  // A pointer grab area is hit-tested but shows nothing (the rail's resize divider). Only an empty plain box whose own
  // style and ::before/::after style draw nothing is looked through; anything else still counts as an overlay.
  // ponytail: a closed shadow root on such a box is invisible to page script; ask CDP DOM.describeNode if one appears.
  const blankStyle = st => st.backgroundColor === 'rgba(0, 0, 0, 0)' && st.backgroundImage === 'none' &&
    [st.borderTopWidth, st.borderRightWidth, st.borderBottomWidth, st.borderLeftWidth].every(width => width === '0px') &&
    st.borderImageSource === 'none' && st.boxShadow === 'none' && st.outlineStyle === 'none' && st.filter === 'none' &&
    st.backdropFilter === 'none' && st.webkitBoxReflect === 'none' && st.appearance === 'none' && st.display !== 'list-item' &&
    [st.overflowX, st.overflowY].every(overflow => ['visible','hidden','clip'].includes(overflow)) && st.resize === 'none';
  const paintsNothing = el => el.namespaceURI === 'http://www.w3.org/1999/xhtml' && ['DIV','SPAN'].includes(el.tagName) &&
    !el.shadowRoot && [...el.childNodes].every(node => node.nodeType === Node.COMMENT_NODE) &&
    !el.matches(':popover-open, :fullscreen') && getComputedStyle(el).content === 'normal' && blankStyle(getComputedStyle(el)) &&
    ['::before','::after'].every(pseudo => {
      const st = getComputedStyle(el, pseudo);
      return ['none','normal'].includes(st.content) || (st.content === '""' && blankStyle(st));
    });
  const hitOccluded = (x, y) => {
    const top = document.elementsFromPoint(x, y).find(el => el === targetEl || targetEl.contains(el) || !paintsNothing(el));
    return Boolean(top && top !== targetEl && !targetEl.contains(top) && !top.contains(targetEl));
  };
  // Check exact overlap rectangles of any visible fixed/sticky/positioned/top-layer overlay intersecting clip.
  for (const o of document.querySelectorAll('*')) {
    if (o === targetEl || o.contains(targetEl)) continue;
    if (mode === 'block' && targetEl.contains(o)) continue;
    const st = getComputedStyle(o);
    if (st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0) continue;
    if (st.position === 'static' && st.zIndex === 'auto' && !o.matches('dialog[open],[popover]:popover-open')) continue;
    const r = o.getBoundingClientRect();
    const left = Math.max(clip.x, r.left), top = Math.max(clip.y, r.top);
    const right = Math.min(clipRight, r.right), bottom = Math.min(clipBottom, r.bottom);
    if (right - left <= 1 || bottom - top <= 1) continue;
    const cx = (left + right) / 2, cy = (top + bottom) / 2;
    if (hitOccluded(cx, cy)) return true;
  }
  const insetX = clip.width > 10 ? 4 : clip.width / 2;
  const insetY = clip.height > 10 ? 4 : clip.height / 2;
  const xs = clip.width > 10 ? [clip.x + insetX, clip.x + clip.width / 2, clipRight - insetX] : [clip.x + insetX];
  const ys = clip.height > 10 ? [clip.y + insetY, clip.y + clip.height / 2, clipBottom - insetY] : [clip.y + insetY];
  for (const x of xs) {
    for (const y of ys) {
      if (hitOccluded(x, y)) return true;
    }
  }
  return false;
}
function restoreViewInPage([portEl, prevActive, saved]) {
  if (portEl && saved.portTop !== null) {
    portEl.scrollTop = saved.portTop;
    portEl.scrollLeft = saved.portLeft;
  }
  window.scrollTo({left:saved.winX, top:saved.winY, behavior:'instant'});
  let focusOk = true;
  if (prevActive && prevActive !== document.body && prevActive !== document.documentElement) {
    if (!prevActive.isConnected) {
      focusOk = false;
    } else {
      if (document.activeElement !== prevActive && typeof prevActive.focus === 'function') {
        try { prevActive.focus({preventScroll:true}); } catch {}
      }
      focusOk = document.activeElement === prevActive;
    }
  }
  const scrollOk = Math.abs(window.scrollX - saved.winX) <= 1 && Math.abs(window.scrollY - saved.winY) <= 1 &&
    (!portEl || saved.portTop === null || (Math.abs(portEl.scrollTop - saved.portTop) <= 1 && Math.abs(portEl.scrollLeft - saved.portLeft) <= 1));
  return {scroll:scrollOk, focus:focusOk};
}
// What a taller window still leaves out: another vertical scroll area anywhere on screen, or sideways scroll in the target.
// ponytail: scroll areas inside shadow roots and frames are not looked for.
function uncoveredScrollInPage(portEl) {
  const doc = document.scrollingElement || document.documentElement;
  const scrolls = value => ['auto','scroll','overlay'].includes(value);
  if (doc.scrollHeight > window.innerHeight + 1) return 'nested-scroll';
  if (portEl.scrollWidth > portEl.clientWidth + 1 || doc.scrollWidth > window.innerWidth + 1) return 'horizontal-clip';
  let sideways = false;
  for (const el of document.querySelectorAll('*')) {
    if (el === portEl || el === doc || el === document.body || el.closest('[inert]')) continue;
    const st = getComputedStyle(el);
    if (st.display === 'none' || st.visibility === 'hidden' || el.clientWidth < 1 || el.clientHeight < 1) continue;
    if (scrolls(st.overflowY) && el.scrollHeight > el.clientHeight + 1) return 'nested-scroll';
    if (portEl.contains(el) && scrolls(st.overflowX) && el.scrollWidth > el.clientWidth + 1) sideways = true;
  }
  return sideways ? 'horizontal-clip' : null;
}
const singlePageMaxHeight = 10000;
const singlePageMaxArea = 16000000;
const singlePageBudgetMs = 8000;
const singlePageSampleMs = 250;
// One native window PNG of an app page that scrolls inside `selector`: only the window height grows, for this capture.
async function screenshotSinglePage(current, selector, signal, allowSite, possiblePersonalData, isNavigated) {
  const hint = 'Use {selector, full: true} for an ordered frame sequence, or {full: true} for an ordinary scrolling document.';
  const impossible = reason => ({mode:'single-page', status:'impossible', complete:false, reason, hint, frames:[]});
  if (pageZoom !== 100) return textResult(impossible('page-zoom'));
  const locator = current.locator(selector);
  if (await locator.count() !== 1) throw new BrowserProblem('capture', true);
  const port = await locator.elementHandle({timeout});
  if (!port) throw new BrowserProblem('capture', true);
  let active, saved, size, original, resized = false;
  let reply, restored;
  const alive = () => current === page && !current.isClosed?.();
  const attempt = async () => {
    const scrollable = await current.evaluate(el => el !== document.body && el !== document.documentElement &&
      el !== document.scrollingElement && el.getClientRects().length > 0 &&
      ['auto','scroll','overlay'].includes(getComputedStyle(el).overflowY), port);
    if (!scrollable) return impossible('not-a-scrollport');
    active = await current.evaluateHandle(() => document.activeElement);
    saved = await current.evaluate(el => ({winX:window.scrollX, winY:window.scrollY, portTop:el.scrollTop, portLeft:el.scrollLeft}), port);
    original = await current.evaluate(() => ({width:window.innerWidth, height:window.innerHeight}));
    size = current.viewportSize() ?? original;
    await current.evaluate(el => {
      el.scrollTo({top:0, left:0, behavior:'instant'});
      window.scrollTo({left:0, top:0, behavior:'instant'});
    }, port);
    const measure = async () => {
      await settleFrame(current);
      const state = await current.evaluate(inspectFullTargetInPage, [port, port, 'scrollport']);
      signal.throwIfAborted();
      if (isNavigated()) throw Error('page navigated during capture');
      return state;
    };
    const geometry = state => ({
      x:Math.round(state.targetRect.left), y:Math.round(state.targetRect.top),
      width:state.clientWidth, height:state.clientHeight,
      scrollWidth:state.scrollWidth, scrollHeight:state.scrollHeight,
    });
    const same = (a, b) => Object.keys(a).every(key => Math.abs(a[key] - b[key]) <= fullCaptureGeometryTolerance);
    let state = await measure();
    const before = geometry(state);
    let captured = {...size};
    const deadline = Date.now() + singlePageBudgetMs;
    let previous, matches = 0, grown = 0;
    while (matches < 2) {
      const need = state.scrollHeight - state.clientHeight;
      if (need > 1) {
        const height = captured.height + Math.ceil(need);
        if (height > singlePageMaxHeight || height * captured.width > singlePageMaxArea) return impossible('size-limit');
        // Content that keeps growing with the window (viewport units, endless lists) never fits.
        if (++grown > 4) return impossible('unstable-geometry');
        captured = {width:captured.width, height};
        resized = true;
        await current.setViewportSize(captured);
        previous = undefined;
        matches = 0;
      }
      if (Date.now() > deadline) return impossible('unstable-geometry');
      await new Promise(resolve => setTimeout(resolve, singlePageSampleMs));
      state = await measure();
      const next = geometry(state);
      matches = previous && same(previous, next) && next.scrollHeight - next.height <= 1 ? matches + 1 : 0;
      previous = next;
    }
    const after = previous;
    const clip = clipInside(state.portRect, state.vw, state.vh);
    let reason = state.virtualized ? 'virtualized' : await current.evaluate(uncoveredScrollInPage, port);
    if (!reason && state.portRect.height < state.clientHeight - 1) reason = 'clipped';
    if (!reason && await current.evaluate(checkClipOcclusionInPage, [port, clip, 'scrollport'])) reason = 'occluded';
    const frame = await captureVerifiedFrame(
      current, () => current.screenshot({type:'png',animations:'disabled',caret:'hide',scale:'css',timeout}),
      signal, undefined, allowSite, possiblePersonalData, isNavigated
    );
    state = await measure();
    if (!same(after, geometry(state)) || frame.width !== state.vw || frame.height !== state.vh) reason ||= 'unstable-geometry';
    return {
      mode:'single-page',
      status:reason ? 'partial' : 'complete',
      complete:!reason,
      ...(reason ? {reason, hint} : {}),
      // A tall window shows that the content fits one picture, not how the page reflows at its usual size.
      evidence:'tall-viewport',
      viewport:{original:size, captured},
      content:{before, after, widthChanged:before.width !== after.width || before.scrollWidth !== after.scrollWidth},
      frames:[{index:0, ...frame}],
    };
  };
  try {
    reply = await attempt();
  } finally {
    // The window size belongs to the session, so it goes back even after a navigation; scroll and focus belong to the page.
    if (saved && alive()) {
      let viewport = true;
      if (resized) {
        await current.setViewportSize(size).catch(() => { viewport = false; });
        await settleFrame(current).catch(() => {});
      }
      const view = isNavigated() ? {scroll:false, focus:false} :
        await current.evaluate(restoreViewInPage, [port, active, saved]).catch(() => ({scroll:false, focus:false}));
      const now = await current.evaluate(() => ({width:window.innerWidth, height:window.innerHeight})).catch(() => undefined);
      restored = {viewport:viewport && now?.width === original.width && now?.height === original.height, ...view};
    }
    await port.dispose().catch(() => {});
    if (active) await active.dispose().catch(() => {});
  }
  signal.throwIfAborted();
  if (requirePreview(current, false, allowSite) !== possiblePersonalData || isNavigated()) {
    throw Error('page navigated during capture');
  }
  return textResult({...reply, restored});
}
async function screenshotFull(current, selector, signal, allowSite, possiblePersonalData, isNavigated) {
  const options = {type:'png',animations:'disabled',caret:'hide',scale:'css',timeout};
  let targetHandle, portHandle, activeHandle;
  let initialScroll, mode;
  let restored = {scroll:true, focus:true};
  try {
    if (selector !== undefined) {
      const locator = current.locator(selector);
      if (await locator.count() !== 1) throw new BrowserProblem('capture', true);
      targetHandle = await locator.elementHandle({timeout});
      if (!targetHandle) throw new BrowserProblem('capture', true);
      const classified = await current.evaluate(el => {
        const doc = document.scrollingElement || document.documentElement;
        const isScrollable = node => {
          const st = getComputedStyle(node);
          return ['auto','scroll','overlay'].includes(st.overflowY) && node.scrollHeight > node.clientHeight + 1;
        };
        const r = el.getBoundingClientRect();
        if (r.width < 1 || r.height < 1) return {empty:true};
        if (el === doc || el === document.documentElement || el === document.body || isScrollable(el)) {
          return {mode:'scrollport', selfPort:true};
        }
        for (let p = el.parentElement; p && p !== document.documentElement; p = p.parentElement) {
          if (isScrollable(p)) return {mode:'block', selfPort:false};
        }
        return {mode:'block', selfPort:false, docPort:true};
      }, targetHandle);
      if (classified.empty) throw new BrowserProblem('capture', true);
      mode = classified.mode;
      if (classified.selfPort) {
        portHandle = targetHandle;
      } else if (!classified.docPort) {
        portHandle = await current.evaluateHandle(el => {
          for (let p = el.parentElement; p && p !== document.documentElement; p = p.parentElement) {
            const st = getComputedStyle(p);
            if (['auto','scroll','overlay'].includes(st.overflowY) && p.scrollHeight > p.clientHeight + 1) return p;
          }
          return null;
        }, targetHandle);
      }
    } else {
      mode = 'document';
    }
    activeHandle = await current.evaluateHandle(() => document.activeElement);
    initialScroll = await current.evaluate(portEl => ({
      winX:window.scrollX, winY:window.scrollY,
      portTop:portEl ? portEl.scrollTop : null, portLeft:portEl ? portEl.scrollLeft : null,
    }), portHandle ?? null);
    const setScroll = async top => {
      await current.evaluate(([portEl, y]) => {
        if (portEl && portEl !== document.scrollingElement && portEl !== document.documentElement && portEl !== document.body) {
          portEl.scrollTop = y;
        } else {
          window.scrollTo({left:window.scrollX, top:y, behavior:'instant'});
        }
      }, [portHandle ?? null, top]);
      await settleFrame(current);
    };
    const inspect = () => current.evaluate(inspectFullTargetInPage, [targetHandle ?? null, portHandle ?? null, mode]);
    await settleFrame(current);
    let state = await inspect();
    signal.throwIfAborted();
    if (isNavigated()) throw Error('page navigated during capture');
    if (mode !== 'document' && (state.portRect.width < 1 || state.portRect.height < 1)) {
      throw new BrowserProblem('capture', true);
    }

    const frames = [];
    let partialReason;
    const markPartial = reason => { if (!partialReason) partialReason = reason; };
    const rectDrifted = (a, b) =>
      Math.abs(a.left - b.left) > fullCaptureGeometryTolerance ||
      Math.abs(a.top - b.top) > fullCaptureGeometryTolerance ||
      Math.abs(a.width - b.width) > fullCaptureGeometryTolerance ||
      Math.abs(a.height - b.height) > fullCaptureGeometryTolerance;
    const takeClip = async clip => captureVerifiedFrame(
      current, () => current.screenshot({...options, clip}),
      signal, undefined, allowSite, possiblePersonalData, isNavigated
    );

    if (mode === 'document' && state.scrollHeight <= fullCaptureMaxPageHeight && state.scrollWidth <= fullCaptureMaxPageHeight) {
      if (state.innerScrollport) markPartial('inner-scrollport');
      if (state.virtualized) markPartial('virtualized');
      const saved = await captureVerifiedFrame(
        current, () => current.screenshot({...options, fullPage:true}),
        signal, undefined, allowSite, possiblePersonalData, isNavigated
      );
      const after = await inspect();
      if (Math.abs(after.scrollHeight - state.scrollHeight) > fullCaptureGeometryTolerance ||
          Math.abs(saved.height - Math.round(state.scrollHeight)) > fullCaptureGeometryTolerance ||
          Math.abs(saved.width - Math.round(state.scrollWidth)) > fullCaptureGeometryTolerance) {
        markPartial('unstable-geometry');
      }
      if (after.innerScrollport) markPartial('inner-scrollport');
      if (after.virtualized) markPartial('virtualized');
      frames.push({
        index:0, ...saved,
        clip:{x:0, y:0, width:Math.round(state.scrollWidth), height:Math.round(state.scrollHeight)},
        scrollTop:0, scrollLeft:0, contentStartY:0, contentEndY:Math.round(state.scrollHeight), overlapPx:0,
      });
    } else if (mode === 'scrollport' || mode === 'document') {
      if (state.scrollTop > 0) {
        await setScroll(0);
        state = await inspect();
      }
      const initialScrollHeight = state.scrollHeight;
      if (state.scrollWidth > state.clientWidth + 1 || (mode === 'scrollport' && state.portRect.width < state.clientWidth - 1)) {
        markPartial('horizontal-clip');
      }
      let prevScrollTop = -1, prevContentEndY = 0;
      for (let index = 0; index < fullCaptureMaxFrames; index++) {
        if (index > 0) {
          const usableHeight = Math.max(0, state.portRect.height - state.topInset - state.bottomInset);
          if (usableHeight < 16) { markPartial('occluded'); break; }
          const step = Math.max(1, usableHeight - overlapFor(usableHeight));
          const nextTop = Math.min(state.maxScrollTop, state.scrollTop + step);
          if (nextTop <= state.scrollTop + 0.5) { markPartial('scroll-stalled'); break; }
          await setScroll(nextTop);
          state = await inspect();
          signal.throwIfAborted();
          if (isNavigated()) throw Error('page navigated during capture');
          if (state.scrollTop + state.topInset > prevContentEndY - 4) {
            const adjUsable = Math.max(1, state.portRect.height - state.topInset - state.bottomInset);
            const backTop = Math.max(prevScrollTop + 1, prevContentEndY - state.topInset - Math.min(24, overlapFor(adjUsable)));
            if (backTop < state.scrollTop - 1) {
              await setScroll(backTop);
              state = await inspect();
              signal.throwIfAborted();
              if (isNavigated()) throw Error('page navigated during capture');
            }
          }
          if (state.scrollTop <= prevScrollTop + 0.5) { markPartial('scroll-stalled'); break; }
        }
        if (Math.abs(state.scrollHeight - initialScrollHeight) > fullCaptureGeometryTolerance) {
          markPartial('unstable-geometry');
        }
        if (state.virtualized) markPartial('virtualized');
        const clip = clipInside(state.portRect, state.vw, state.vh);
        if (clip.width < 1 || clip.height < 1) { markPartial('occluded'); break; }
        if (targetHandle && await current.evaluate(checkClipOcclusionInPage, [targetHandle, clip, mode])) {
          markPartial('occluded');
        }
        const atBottom = state.scrollTop >= state.maxScrollTop - 1;
        const contentStartY = index === 0 ? state.scrollTop : state.scrollTop + state.topInset;
        const contentEndY = state.scrollTop + state.portRect.height - state.bottomInset;
        if (index > 0 && contentStartY > prevContentEndY + 1) markPartial('coverage-gap');
        const overlapPx = index === 0 ? 0 : Math.max(0, Math.round(prevContentEndY - contentStartY));
        const saved = await takeClip(clip);
        const after = await inspect();
        if (rectDrifted(after.portRect, state.portRect) ||
            Math.abs(after.scrollTop - state.scrollTop) > fullCaptureGeometryTolerance ||
            Math.abs(after.scrollHeight - state.scrollHeight) > fullCaptureGeometryTolerance) {
          markPartial('unstable-geometry');
        }
        frames.push({
          index, ...saved, clip,
          scrollTop:Math.round(state.scrollTop), scrollLeft:Math.round(state.scrollLeft),
          contentStartY:Math.round(contentStartY), contentEndY:Math.round(contentEndY), overlapPx,
        });
        prevScrollTop = state.scrollTop;
        prevContentEndY = contentEndY;
        if (atBottom) {
          if (contentEndY < state.scrollHeight - 1) markPartial('occluded');
          break;
        }
        if (index === fullCaptureMaxFrames - 1) markPartial('frame-limit');
      }
      if (!frames.length) throw new BrowserProblem('capture');
    } else {
      // mode === 'block'
      const initialTargetHeight = state.targetRect.height;
      const initialScrollHeight = state.scrollHeight;
      const alignBlockTop = async currentState => {
        const desired = Math.max(0, Math.min(currentState.maxScrollTop,
          currentState.scrollTop + (currentState.targetRect.top - (currentState.portRect.top + currentState.topInset))));
        if (Math.abs(desired - currentState.scrollTop) > 0.5) {
          await setScroll(desired);
          return inspect();
        }
        return currentState;
      };
      state = await alignBlockTop(state);
      // One re-check pass for sticky headers that only stick after scrolling past them.
      if (state.targetRect.top < state.portRect.top + state.topInset - 1) {
        state = await alignBlockTop(state);
      }
      signal.throwIfAborted();
      if (isNavigated()) throw Error('page navigated during capture');
      const safeTop0 = state.portRect.top + state.topInset;
      const safeBottom0 = state.portRect.bottom - state.bottomInset;
      const fits = state.targetRect.top >= safeTop0 - 1 && state.targetRect.bottom <= safeBottom0 + 1;
      if (state.targetRect.left < state.portRect.left - 1 || state.targetRect.right > state.portRect.right + 1) {
        markPartial('horizontal-clip');
      }
      if (fits) {
        const clip = clipInside({
          left:Math.max(state.targetRect.left, state.portRect.left),
          top:Math.max(state.targetRect.top, state.portRect.top),
          right:Math.min(state.targetRect.right, state.portRect.right),
          bottom:Math.min(state.targetRect.bottom, state.portRect.bottom),
        }, state.vw, state.vh);
        if (clip.width < 1 || clip.height < 1) throw new BrowserProblem('capture');
        if (await current.evaluate(checkClipOcclusionInPage, [targetHandle, clip, mode])) markPartial('occluded');
        if (state.virtualized) markPartial('virtualized');
        if (Math.abs(state.targetRect.height - initialTargetHeight) > fullCaptureGeometryTolerance ||
            Math.abs(state.scrollHeight - initialScrollHeight) > fullCaptureGeometryTolerance) {
          markPartial('unstable-geometry');
        }
        const saved = await takeClip(clip);
        const after = await inspect();
        if (rectDrifted(after.targetRect, state.targetRect) ||
            Math.abs(after.scrollTop - state.scrollTop) > fullCaptureGeometryTolerance) {
          markPartial('unstable-geometry');
        }
        frames.push({
          index:0, ...saved, clip,
          scrollTop:Math.round(state.scrollTop), scrollLeft:Math.round(state.scrollLeft),
          contentStartY:0, contentEndY:Math.round(state.targetRect.height), overlapPx:0,
        });
      } else {
        let prevScrollTop = -1, prevContentEndY = 0;
        for (let index = 0; index < fullCaptureMaxFrames; index++) {
          const safeTop = state.portRect.top + state.topInset;
          const safeBottom = state.portRect.bottom - state.bottomInset;
          const usableHeight = Math.max(0, safeBottom - safeTop);
          if (usableHeight < 16) { markPartial('occluded'); break; }
          const sliceTop = Math.max(state.targetRect.top, safeTop);
          const sliceBottom = Math.min(state.targetRect.bottom, safeBottom);
          const sliceLeft = Math.max(state.targetRect.left, state.portRect.left);
          const sliceRight = Math.min(state.targetRect.right, state.portRect.right);
          const clip = clipInside({left:sliceLeft, top:sliceTop, right:sliceRight, bottom:sliceBottom}, state.vw, state.vh);
          if (clip.width < 1 || clip.height < 1) { markPartial('occluded'); break; }
          if (await current.evaluate(checkClipOcclusionInPage, [targetHandle, clip, mode])) markPartial('occluded');
          if (state.virtualized) markPartial('virtualized');
          if (Math.abs(state.targetRect.height - initialTargetHeight) > fullCaptureGeometryTolerance ||
              Math.abs(state.scrollHeight - initialScrollHeight) > fullCaptureGeometryTolerance) {
            markPartial('unstable-geometry');
          }
          const contentStartY = sliceTop - state.targetRect.top;
          const contentEndY = sliceBottom - state.targetRect.top;
          if (index === 0 && contentStartY > 1) markPartial('occluded');
          if (index > 0 && contentStartY > prevContentEndY + 1) markPartial('coverage-gap');
          const overlapPx = index === 0 ? 0 : Math.max(0, Math.round(prevContentEndY - contentStartY));
          const saved = await takeClip(clip);
          const after = await inspect();
          if (rectDrifted(after.targetRect, state.targetRect) ||
              Math.abs(after.scrollTop - state.scrollTop) > fullCaptureGeometryTolerance) {
            markPartial('unstable-geometry');
          }
          frames.push({
            index, ...saved, clip,
            scrollTop:Math.round(state.scrollTop), scrollLeft:Math.round(state.scrollLeft),
            contentStartY:Math.round(contentStartY), contentEndY:Math.round(contentEndY), overlapPx,
          });
          prevScrollTop = state.scrollTop;
          prevContentEndY = contentEndY;
          const remaining = state.targetRect.bottom - sliceBottom;
          if (remaining <= 1) break;
          if (index === fullCaptureMaxFrames - 1) { markPartial('frame-limit'); break; }
          const step = Math.max(1, usableHeight - overlapFor(usableHeight));
          const delta = Math.min(step, remaining);
          const nextTop = Math.min(state.maxScrollTop, state.scrollTop + delta);
          if (nextTop <= state.scrollTop + 0.5) {
            markPartial(state.bottomInset > 0 && state.scrollTop >= state.maxScrollTop - 1 ? 'occluded' : 'scroll-stalled');
            break;
          }
          await setScroll(nextTop);
          state = await inspect();
          signal.throwIfAborted();
          if (isNavigated()) throw Error('page navigated during capture');
          if (state.scrollTop <= prevScrollTop + 0.5) { markPartial('scroll-stalled'); break; }
        }
        if (!frames.length) throw new BrowserProblem('capture');
      }
    }

    // Restore initial scroll and focus before returning the result.
    if (initialScroll && !isNavigated() && current === page && !current.isClosed?.()) {
      restored = await current.evaluate(restoreViewInPage, [portHandle ?? null, activeHandle ?? null, initialScroll])
        .catch(() => ({scroll:false, focus:false}));
      initialScroll = undefined;
    }
    signal.throwIfAborted();
    if (requirePreview(current, false, allowSite) !== possiblePersonalData || isNavigated()) {
      throw Error('page navigated during capture');
    }

    const complete = !partialReason;
    return textResult({
      mode,
      status:complete ? 'complete' : 'partial',
      complete,
      ...(partialReason ? {reason:partialReason} : {}),
      target:{
        ...(selector !== undefined ? {selector} : {}),
        width:Math.round(state.targetRect.width),
        height:Math.round(state.targetRect.height),
        scrollWidth:Math.round(state.targetScrollWidth),
        scrollHeight:Math.round(state.targetScrollHeight),
      },
      scrollport:{
        isDocument:state.isDoc,
        width:Math.round(state.portRect.width),
        height:Math.round(state.portRect.height),
        scrollHeight:Math.round(state.scrollHeight),
        topInset:state.topInset,
        bottomInset:state.bottomInset,
      },
      restored,
      frames,
    });
  } finally {
    if (initialScroll && !isNavigated() && current === page && !current.isClosed?.()) {
      await current.evaluate(restoreViewInPage, [portHandle ?? null, activeHandle ?? null, initialScroll]).catch(() => {});
    }
    if (portHandle && portHandle !== targetHandle) await portHandle.dispose().catch(() => {});
    if (targetHandle) await targetHandle.dispose().catch(() => {});
    if (activeHandle) await activeHandle.dispose().catch(() => {});
  }
}
async function screenshot(current, args, signal, checkpoint, assert) {
  const allowSite = checkpoint === undefined;
  if (!validCapture(args, allowSite)) throw new BrowserProblem('invalid', true);
  const {selector, full} = args;
  const possiblePersonalData = requirePreview(current, true, allowSite);
  let navigated = false;
  const onNavigation = frame => {if(frame === current.mainFrame()) navigated = true;};
  current.on('framenavigated',onNavigation);
  try {
    if (assert) {
      const passed = await assert();
      signal.throwIfAborted();
      requirePreview(current);
      if (navigated) throw new BrowserProblem('scope');
      if (!passed) return;
    }
    if (args.singlePage === true) {
      return await screenshotSinglePage(current, args.scrollport, signal, allowSite, possiblePersonalData, () => navigated);
    }
    // Playwright clips to CSS pixels, which fails on a zoomed page; Chromium's unclipped shot is the window as shown.
    const zoomed = pageZoom !== 100;
    if (zoomed && (full === true || selector !== undefined)) return textResult({status:'impossible', reason:'page-zoom'});
    if (full === true) {
      return await screenshotFull(current, selector, signal, allowSite, possiblePersonalData, () => navigated);
    }
    // Playwright waits for fonts in the captured frame and settles CSS/Web Animations for the PNG.
    const options = {type:'png',animations:'disabled',caret:'hide',scale:'css',timeout};
    const saved = await captureVerifiedFrame(
      current,
      zoomed ? async () => Buffer.from((await (await context.newCDPSession(current)).send('Page.captureScreenshot',{format:'png'})).data,'base64')
        : () => selector === undefined ? current.screenshot(options) : current.locator(selector).screenshot(options),
      signal, checkpoint, allowSite, possiblePersonalData, () => navigated
    );
    return textResult(saved);
  } finally {
    current.off('framenavigated',onNavigation);
  }
}
async function captureMatrix(args, signal, progress) {
  try { return await captureMatrixFrames(args, signal, progress); }
  finally {
    // Frames apply their own settings to the live page; give the page back the session settings.
    if (emulation && page && !page.isClosed?.()) await applyEmulation(page).catch(()=>{});
  }
}
async function captureMatrixFrames(args, signal, progress) {
  const {candidateSha, dataSha256, frames} = args;
  if (Object.keys(args).length !== 3 ||
      typeof candidateSha !== 'string' || !/^[a-f0-9]{40}$/.test(candidateSha) ||
      typeof dataSha256 !== 'string' || !/^[a-f0-9]{64}$/.test(dataSha256) ||
      !Array.isArray(frames) || !frames.length) throw new BrowserProblem('invalid', true);
  // Normalize the frame object order, while preserving the caller's frame order.
  const recipe = frames.map(frame => {
    if (!frame || Object.keys(frame).length !== 5) throw new BrowserProblem('invalid', true);
    const {url, viewport, colorScheme, assertExpr, capture} = frame;
    if (typeof url !== 'string' || !['desktop','mobile'].includes(viewport) ||
        !['dark','light'].includes(colorScheme) || typeof assertExpr !== 'string' ||
        !assertExpr.trim() || !validCapture(capture, false)) throw new BrowserProblem('invalid', true);
    if (!loopbackPreview(url)) throw new BrowserProblem('deniedOrigin', true);
    return {url, viewport, colorScheme, assertExpr, capture};
  });
  if (activeScene || productionContext || usedProduction) throw new BrowserProblem('deniedCapture', true);

  const key = createHash('sha256').update(JSON.stringify(['capture_matrix:v1',candidateSha,dataSha256,recipe])).digest('hex');
  const directory = path.join(cfg.captureDir, 'matrix-' + key);
  fs.mkdirSync(directory,{recursive:true,mode:0o700});
  if (!fs.lstatSync(directory).isDirectory()) throw new BrowserProblem('capture', true);
  const results = recipe.map(() => ({status:'not_checked'}));
  progress.frames = results;
  let resumed = true;
  for (const [index, frame] of recipe.entries()) {
    const checkpoint = path.join(directory, index + '.png');
    const saved = resumed && fs.lstatSync(checkpoint,{throwIfNoEntry:false});
    if (saved && saved.isFile() && saved.nlink === 1) {
      results[index] = {status:'resumed',path:checkpoint};
      continue;
    }
    if (resumed) {
      // A hole invalidates later checkpoints, including across an interrupted retry.
      for (let later = index; later < recipe.length; later++) {
        fs.rmSync(path.join(directory,later + '.png'),{force:true});
      }
      resumed = false;
    }
    let operation = 'emulate';
    progress.index = index;
    try {
      signal.throwIfAborted();
      // Matrix frames never overwrite the session settings.
      await emulate({viewport:frame.viewport,colorScheme:frame.colorScheme},false);
      signal.throwIfAborted();
      const current = page;
      operation = 'navigate';
      const response = await current.goto(frame.url,{waitUntil:'domcontentloaded'});
      requirePreview(current);
      // A fragment-only navigation stays in the current document and has no response.
      if ((response && !response.ok()) || requestOrigin(current.url()) !== requestOrigin(frame.url)) {
        throw new BrowserProblem('navigation');
      }
      signal.throwIfAborted();
      operation = 'evaluate';
      const output = await screenshot(current,frame.capture,signal,checkpoint,async () => {
        const passed = await current.evaluate(frame.assertExpr);
        operation = 'screenshot';
        return passed === true;
      });
      if (!output) {
        results[index] = {status:'assertion_failed'};
        break;
      }
      results[index] = {status:'captured',path:checkpoint};
    } catch (error) {
      signal.throwIfAborted();
      const problem = describeFailure(error, operation, page);
      if (!problem.beforeAction) await close();
      results[index] = {status:problems[problem.reason][1]};
      break;
    }
  }
  return textResult(results);
}
// A build is read only from the run's own temporary folder: this adapter can see more than the run's shell.
function replayBuild(root, directory) {
  const refuse = reason => { throw Error(reason); };
  const inside = file => file.startsWith(root + path.sep);
  if (typeof directory !== 'string' || !path.isAbsolute(directory)) refuse('build-path-not-absolute');
  if (fs.lstatSync(directory).isSymbolicLink() || !inside(fs.realpathSync(directory))) refuse('build-outside-run-temp');
  const files = Object.create(null);
  let replies = [];
  const walk = (folder, prefix) => {
    for (const entry of fs.readdirSync(folder, {withFileTypes:true})) {
      const file = path.join(folder, entry.name);
      if (entry.isDirectory()) { walk(file, prefix + entry.name + '/'); continue; }
      if (!entry.isFile()) refuse('build-has-link-or-special-file');
      const handle = fs.openSync(file, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
      try {
        const info = fs.fstatSync(handle);
        // The opened file, not the name: a folder swapped for a link after the walk shows here.
        if (!info.isFile() || info.nlink !== 1 || !inside(fs.readlinkSync('/proc/self/fd/' + handle))) refuse('build-has-link-or-special-file');
        const data = fs.readFileSync(handle);
        if (!prefix && entry.name === 'replay.json') replies = JSON.parse(data).replies;
        else files[prefix + entry.name] = data.toString('base64');
      } finally { fs.closeSync(handle); }
    }
  };
  walk(fs.realpathSync(directory), '');
  if (!files['index.html'] || !Array.isArray(replies)) refuse('build-without-index-or-replies');
  return {files, replies};
}
async function replayExchange(request, signal) {
  const socket = await connectZoomUnit(replaySocket, signal, Boolean(page));
  return new Promise((resolve, reject) => {
    const chunks = [];
    socket.on('data', chunk => chunks.push(chunk));
    socket.on('error', () => reject(Error('replay-unit-unreachable')));
    socket.on('close', () => reject(Error('replay-unit-closed')));
    socket.on('end', () => {
      try { resolve(JSON.parse(Buffer.concat(chunks))); } catch { reject(Error('replay-unit-gave-no-result')); }
    });
    socket.write(JSON.stringify(request) + '\n');
  });
}
async function questionsZoomReplay(args, signal) {
  const {builds, profile, ...extra} = args;
  const refused = reason => textResult({status:'refused',reason});
  if (profile !== questionsProfile || Object.keys(extra).length || !Array.isArray(builds) || builds.length !== 2 ||
      builds[0] === builds[1]) return refused('invalid-questions-replay-input');
  if (!process.env.FLEET_HEAVY_CONTROL) return refused('questions-replay-admission-required');
  if (page) return refused('close-open-browser-before-questions-replay');
  let prepared, buildsProof;
  try {
    const root = fs.realpathSync(path.dirname(cfg.captureDir));
    if (builds.some(directory => typeof directory !== 'string' || !path.isAbsolute(directory) ||
        fs.realpathSync(directory) !== path.resolve(directory))) return refused('invalid-questions-build-path');
    prepared = builds.map(directory => replayBuild(root,directory));
    if (path.resolve(builds[0]) === path.resolve(builds[1])) return refused('same-questions-build');
    buildsProof = questionsReplayInputs(prepared).map(({provenance},index) => ({
      role:index === 0 ? 'reference' : 'candidate', ...provenance, samples:[],
    }));
  } catch { return refused('invalid-questions-replay-input'); }
  let reached = false, isolated = false, socket, input, complete = false;
  let closing = false, transportFailed = false;
  let reason = 'questions-replay-unit-ended', step = 0;
  const probe = net.createServer(peer => { reached = true; peer.destroy(); });
  try {
    await new Promise((resolve,reject) => {
      probe.once('error',reject);
      probe.listen(0,'127.0.0.1',resolve);
    });
    socket = await connectZoomUnit(replaySocket,signal,false,profile);
    // Keep the socket covered after readline detaches. While it is active,
    // let readline forward the error before closing the interface.
    socket.on('error', () => {});
    input = readline.createInterface({input:socket,crlfDelay:Infinity});
    socket.once('close', () => input.close());
    input.on('error', () => {
      if (!closing) {
        transportFailed = true;
        reason = signal.aborted ? 'questions-replay-cancelled' : 'questions-replay-transport-failed';
        input.close();
      }
    });
    socket.write(JSON.stringify({profile,questions:prepared,probePort:probe.address().port})+'\n');
    for await (const line of input) {
      const packet = JSON.parse(line);
      if (packet.error) { reason = 'questions-replay-unit-refused'; break; }
      if (!isolated) {
        if (reached || typeof packet.netns !== 'string' || packet.netns === fs.readlinkSync('/proc/self/ns/net') ||
            !Array.isArray(packet.interfaces) || packet.interfaces.some(name => name !== 'lo')) break;
        isolated = true;
        continue;
      }
      if (packet.complete === true && step === 2 * questionsLevels.length) {
        complete = true;
        break;
      }
      const index = Math.floor(step / questionsLevels.length), level = step % questionsLevels.length;
      const {sample} = packet;
      if (index > 1 || packet.index !== index || sample?.percent !== questionsLevels[level] ||
          !Array.isArray(sample.frames)) break;
      const frames = sample.frames.map(({png,sha256,...frame}) => {
        const bytes = Buffer.from(png,'base64');
        if (createHash('sha256').update(bytes).digest('hex') !== sha256 ||
            bytes.length < 33 || bytes.readUInt32BE(16) !== 1440 || bytes.readUInt32BE(20) !== 900)
          throw Error('questions-frame-proof-invalid');
        return {...frame,sha256,...savePNGData(bytes)};
      });
      buildsProof[index].samples.push({...sample,frames});
      step++;
    }
  } catch {
    transportFailed = true;
    reason = signal.aborted ? 'questions-replay-cancelled' : 'questions-replay-transport-failed';
  } finally {
    closing = true;
    input?.close();
    socket?.destroy();
    probe.close();
  }
  if (signal.aborted) reason = 'questions-replay-cancelled';
  if (!isolated || reached) return textResult({status:'failed',reason});
  for (const {samples} of buildsProof) {
    const first = samples[0], reset = samples[3];
    if (first?.frames.length === 1 && reset?.frames.length === 1) {
      reset.reset = first.frames[0].sha256 === reset.frames[0].sha256 &&
        JSON.stringify(first.geometry) === JSON.stringify(reset.geometry) &&
        first.readbackSha256 === reset.readbackSha256 ? 'verified' : 'differs';
    }
  }
  const success = complete && !transportFailed && !signal.aborted && buildsProof.every(({samples}) =>
    samples[3]?.reset === 'verified' && samples.every(s => s.interaction === 'verified' && s.transport?.status === 'clean'));
  return textResult({status:success ? 'replayed' : 'failed',profile,
    ...(!success && {reason:complete && !transportFailed && !signal.aborted ? 'questions-replay-evidence-failed' : reason}),
    isolation:{interfaces:['lo'],hostLoopback:'unreachable'}, builds:buildsProof});
}
async function zoomReplay(args, signal) {
  const {builds, path:route = '/', viewport = 'desktop', colorScheme = 'dark', waitFor, ...rest} = args;
  if (!replaySocket) return textResult({status:'unsupported', reason:'zoom-replay-unit-not-installed'});
  if (Object.hasOwn(args,'profile')) return questionsZoomReplay(args,signal);
  if (Object.keys(rest).length || !Array.isArray(builds) || builds.length < 1 || builds.length > 2 ||
      typeof route !== 'string' || !route.startsWith('/') || route.startsWith('//') || !Object.hasOwn(viewports, viewport) ||
      !['dark','light'].includes(colorScheme) || (waitFor !== undefined && typeof waitFor !== 'string'))
    throw new BrowserProblem('invalid', true);
  let prepared;
  try {
    const root = fs.realpathSync(path.dirname(cfg.captureDir));
    prepared = builds.map(directory => replayBuild(root, directory));
  } catch (error) {
    return textResult({status:'refused', reason:error.code ?? error.message});
  }
  // A listener on the host's loopback that the replay must not reach.
  let reached = 0;
  const probe = net.createServer(socket => { reached++; socket.destroy(); });
  await new Promise(resolve => probe.listen(0, '127.0.0.1', resolve));
  let reply;
  try {
    reply = await replayExchange({builds:prepared, path:route, viewport:viewports[viewport], colorScheme, waitFor,
      probePort:probe.address().port}, signal);
  } catch (error) {
    if (error instanceof BrowserProblem) throw error;
    return textResult({status:'failed', reason:error.message});
  } finally {
    probe.close();
  }
  if (reply.error) return textResult({status:'failed', reason:reply.error});
  if (reached || !reply.netns || reply.netns === fs.readlinkSync('/proc/self/ns/net'))
    return textResult({status:'failed', reason:'replay-not-isolated'});
  const measures = ({percent, png, browser, ...metrics}) => JSON.stringify(metrics);
  return textResult({status:'replayed', browser:reply.builds[0].frames[0].browser,
    isolation:{interfaces:reply.interfaces, hostLoopback:'unreachable'},
    builds:reply.builds.map(({frames, misses}, index) => ({
      build:builds[index], reset:measures(frames[0]) === measures(frames.at(-1)) ? 'verified' : 'differs', misses,
      frames:frames.map(({png, browser, ...metrics}) => ({...metrics, ...savePNGData(Buffer.from(png,'base64'))})),
    }))});
}
async function call(req, signal, progress = {}) {
  if(req.method==='initialize') return {protocolVersion:req.params.protocolVersion,capabilities:{tools:{}},serverInfo:{name:'project-browser',version:'1'},instructions:'Use these tools for browser checks. Shell Chromium is unsupported in the native sandbox. Granted origins: '+[...allowed].join(', ')};
  if(req.method==='tools/list') return {tools:replaySocket ? [...projectTools, replayTool] : projectTools};
  if(req.method!=='tools/call') throw Error('unsupported method');
  const {name,arguments:a={}}=req.params;
  if(name==='zoom_replay') return zoomReplay(a,signal);
  if(liveZoom && (name==='capture_matrix' || name==='open_scene' ||
      (name==='navigate' && requestOrigin(a.url)!==cfg.production.origin))) throw new BrowserProblem('zoomOrigin', true);
  if(name==='capture_matrix' && matrixEnabled) {
    if (tab) throw new BrowserProblem('tab', true);
    return captureMatrix(a,signal,progress);
  }
  if(name==='request_outcomes') return requestOutcomeTool(a);
  if(name==='open_scene') {
    if (requestOutcomes) throw new BrowserProblem('deniedTool', true);
    return openScene(a,signal);
  }
  if(name==='close') {
    requestOutcomes=undefined;
    emulation=undefined;
    await close();
    if (damOrigin && (productionContext || !previews.size)) return textResult({closed:true});
    return {content:[{type:'text',text:'Browser closed'}]};
  }
  if(name==='navigate' && !(activeScene ? isSceneURL(a.url) : permitted(a.url))) throw new BrowserProblem('deniedOrigin', true);
  const production = name === 'navigate' ? requestOrigin(a.url) === cfg.production?.origin : productionContext;
  if(production && productionContext && browser)await requireGeneration();
  if (damOrigin && production) {
    if (name !== 'navigate' && name !== 'assert') throw new BrowserProblem('deniedTool', true);
    if (name === 'navigate') {
      if (!damPage(a.url) || Object.keys(a).length !== 1) throw new BrowserProblem('deniedTool', true);
      await prepareBrowser(true);
    }
    if (!page) throw new BrowserProblem('noPage', true);
    const current = page;
    const url = current.url();
    const result = await (name === 'navigate' ? damNavigate(current,a.url) : damAssert(current,a,signal));
    await requireGeneration();
    if (current !== page || !damPage(current.url()) ||
        (name === 'assert' && a.check !== 'openChecklist' && current.url() !== url))
      throw Error('DAM page changed');
    if (name === 'navigate') await reportCall(current.url());
    return textResult(result);
  }
  if(!tools.some(t=>t.name===name)) throw new BrowserProblem('deniedTool', true);
  if(name==='zoom') {
    if (!a || typeof a!=='object' || Array.isArray(a) || Object.keys(a).length!==1 || ![100,125,200].includes(a.percent))
      throw new BrowserProblem('invalid', true);
    if (!qualifyPageZoom && !liveZoomQualified) return textResult({status:'unsupported',reason:'page-zoom-runtime-unqualified'});
    if (browser || launched || zoomUnit || closing) throw new BrowserProblem('zoomOpen', true);
    pageZoom = a.percent;
    liveZoom = liveZoomQualified;
    return textResult({status:'configured',percent:pageZoom,...(liveZoom?{origin:cfg.production.origin}:{})});
  }
  if(name==='navigate' && tab && requestOrigin(a.url)!==tab.origin)
    throw new BrowserProblem('tab', true);
  if(['tap','open_tab','return_tab'].includes(name) && (!a || typeof a!=='object' || Array.isArray(a)))
    throw new BrowserProblem('invalid', true);
  if(name==='return_tab') {
    await returnTab(a);
    return tabResult(page,production);
  }
  if(name==='emulate') return emulate(a);
  if(name!=='navigate' && (!page || page.url() === 'about:blank')) throw new BrowserProblem('noPage', true);
  if(name==='screenshot') return screenshot(page,a,signal);
  if(name==='navigate') await prepareBrowser(production);
  for (const cookie of await context.cookies()) if(cookie.value) secrets.add(cookie.value);
  const current = page;
  if(name!=='navigate') requireScopedPage(current);
  let evaluated, loaded;
  if(name==='navigate') {
    const response = await current.goto(a.url,{waitUntil:'domcontentloaded'});
    // Only a document the target served successfully is a verified page: not a 404 or 500, not a fragment move.
    loaded = response?.ok?.() === true;
    if (production && [401,403].includes(response?.status?.())) throw new BrowserProblem('rejected');
    if(activeScene && !response) await current.reload({waitUntil:'domcontentloaded'});
  }
  else if(name==='evaluate') evaluated=await current.evaluate(a.expression);
  else if(name==='click') await (await present(current,a.selector)).click();
  else if(name==='fill') await (await present(current,a.selector)).fill(a.value);
  else if(name==='press') await press(current,a);
  else if(name==='drag') await drag(current,a);
  else if(name==='tap') evaluated=await tap(current,a);
  else if(name==='open_tab') {
    await openTab(current,a);
    return tabResult(page,production);
  }
  requireScopedPage(current);
  const title = await current.title();
  const body = name === 'read' || a.includeText === true ? await current.locator('body').innerText() : undefined;
  if(production)await requireGeneration();
  for (const cookie of await context.cookies()) if(cookie.value) secrets.add(cookie.value);
  requireScopedPage(current);
  if(production && loaded && requestOrigin(current.url()) === cfg.production?.origin) await reportCall(current.url());
  return {content:[{type:'text',text:redactedJSON({result:name === 'read' ? undefined : evaluated ?? null,url:current.url(),title,text:body})}]};
}
// A selector that matches nothing is mostly a wrong selector: say so soon and keep the page open.
async function present(current, selector) {
  const target = current.locator(selector);
  try { await target.first().waitFor({state:'attached',timeout:5000}); }
  catch (error) { throw errors?.TimeoutError && error instanceof errors.TimeoutError ? new BrowserProblem('missing', true) : error; }
  return target;
}
function describeFailure(error, name, previousPage) {
  if (starting && error instanceof BrowserProblem && error.reason === 'timeout') return new BrowserLaunchProblem(starting, stderrTail());
  if (error instanceof BrowserLaunchProblem && (!browserFault || browserFault === 'launch')) return error;
  if (browserFault) return new BrowserProblem(browserFault === 'timeout' && name === 'navigate' ? 'navigationTimeout' : browserFault);
  if (error instanceof BrowserProblem && error.reason !== 'timeout') return error;
  const current = page ?? previousPage;
  if (crashedPages.has(current)) return new BrowserProblem('crash');
  if (current?.isClosed?.()) return new BrowserProblem('closed');
  if (error instanceof BrowserProblem || (errors?.TimeoutError && error instanceof errors.TimeoutError)) {
    return new BrowserProblem(name === 'navigate' ? 'navigationTimeout' : 'timeout');
  }
  return new BrowserProblem(operationFailures.get(name) ?? 'unknown');
}
const operationFailures = new Map([
  ['navigate','navigation'], ['open_scene','scene'], ['close','close'], ['evaluate','evaluate'],
  ['click','interact'], ['fill','interact'], ['press','interact'], ['drag','interact'], ['tap','touch'],
  ['open_tab','interact'], ['return_tab','interact'],
  ['screenshot','capture'], ['read','read'], ['assert','read'], ['emulate','emulate'],
]);
// Private, fixed-purpose requests use the grant headers without inheriting a page's CSP or cookies.
function fetchProduction(url, method, signal) {
  const headers = new Headers();
  for (const {name,value} of authority.values()) headers.set(name,value);
  const options = {method,headers,mode:'same-origin',redirect:'error',cache:'no-store',signal};
  if (method === 'POST') {
    // Node fetch does not supply the Origin that Fleet requires for its read-only identity POST.
    if (cfg.production?.fleetReadOnly && url.href === `${cfg.production.origin}/api/ops/me`) {
      headers.set('Origin', url.origin);
    }
    headers.set('Content-Type','application/json');
    options.body = '{}';
  }
  return fetch(url, options);
}
async function verifyDAMMarker(signal) {
  const url = new URL(damVerificationPath, damOrigin);
  const response = await fetchProduction(url, 'GET', signal);
  try {
    if (response.url !== url.href || response.status !== 200 || !response.body) return false;
    const type = response.headers.get('content-type') ?? '';
    const disposition = response.headers.get('content-disposition');
    if (!/^text\/plain(?:\s*;[^,]*)?$/i.test(type) ||
        (disposition !== null && (disposition.includes(',') || !inlineDisposition(disposition)))) return false;
    const marker = Buffer.from('dam-agents');
    let matched = 0;
    for await (const chunk of response.body) {
      const end = matched + chunk.length;
      // Stop reading as soon as the response differs. Stream iteration cancels on early return.
      if (end > marker.length || !marker.subarray(matched, end).equals(chunk)) return false;
      matched = end;
    }
    return matched === marker.length;
  } finally {
    if (!response.bodyUsed) await response.body?.cancel();
  }
}
async function checkGenericProduction(grant) {
  const {path,method,status,identityField,expectedIdentity} = readinessProbe;
  const url = new URL(path, grant.origin);
  if (url.protocol !== 'https:' || url.origin !== grant.origin) throw Error('browser production origin denied');
  const response = await fetchProduction(url, method, AbortSignal.timeout(timeout));
  try {
    if (identityField && (response.status === 401 || response.status === 403)) return false;
    if (requestOrigin(response.url) !== grant.origin || (status ? response.status !== status : !response.ok)) return false;
    if (!identityField) return true;
    const body = await response.json();
    return body !== null && typeof body === 'object' && !Array.isArray(body) &&
      Object.hasOwn(body,identityField) && body[identityField] === expectedIdentity;
  } finally {
    if (!response.bodyUsed) await response.body?.cancel();
  }
}
async function probeInPage({origin, readinessProbe, legacyFleet}) {
  if (location.origin !== origin) return 'probe_failed';
  const {path,method,status,identityField,expectedIdentity} = readinessProbe;
  const url = new URL(path, origin);
  if (url.origin !== origin) return 'probe_failed';
  const options = legacyFleet ? {method} : {method,mode:'same-origin',redirect:'error',cache:'no-store'};
  if (method === 'POST') {
    options.headers = {'Content-Type':'application/json'};
    options.body = '{}';
  }
  const response = await fetch(url, options);
  if (new URL(response.url).origin !== origin) return 'probe_failed';
  if (identityField && (response.status === 401 || response.status === 403)) return 'auth_rejected';
  if (status ? response.status !== status : !response.ok) return 'unexpected_status';
  if (!identityField) return 'verified';
  const body = await response.json().catch(()=>null);
  if (body === null || typeof body !== 'object' || Array.isArray(body) || !Object.hasOwn(body,identityField)) {
    return 'probe_failed';
  }
  return body[identityField] === expectedIdentity ? 'verified' : 'identity_mismatch';
}
async function checkProduction(grant) {
  if (!legacyFleet && !grant.managed) {
    if (!await checkGenericProduction(grant)) throw Error('browser production unready');
    return;
  }
  await page.goto(grant.origin,{waitUntil:'domcontentloaded'});
  if (requestOrigin(page.url()) !== grant.origin) throw Error('browser production origin denied');
  const args={origin:grant.origin,readinessProbe,legacyFleet};
  let result;
  if(grant.managed) {
    // Use the browser's fetch from a world with its own builtins. Site scripts cannot replace the
    // probe's fetch, tune credentials, or supply a fabricated identity through the page's JS state.
    const {frameTree} = await targetSend(primarySession,'Page.getFrameTree');
    const {executionContextId} = await targetSend(primarySession,'Page.createIsolatedWorld',{
      frameId:frameTree.frame.id,worldName:'fleet-site-access'
    });
    const evaluated = await targetSend(primarySession,'Runtime.evaluate',{
      expression:'('+probeInPage.toString()+')('+JSON.stringify(args)+')',
      contextId:executionContextId,awaitPromise:true,returnByValue:true
    });
    result = evaluated.exceptionDetails ? 'probe_failed' : evaluated.result?.value;
  } else {
    result = await page.evaluate(probeInPage,args);
  }
  if (result !== 'verified') {
    if (process.argv[2] !== 'check') throw new BrowserProblem('rejected', true);
    if (['auth_rejected','identity_mismatch','unexpected_status'].includes(result)) {
      process.stdout.write(result+'\n');
    }
    throw Error('browser production unready');
  }
}
(async()=>{
 if(cfg.production)readAuthority(cfg.production);
 if(process.argv[2]==='check') {try {await open(Boolean(cfg.production));await page.setContent('<title>Fleet readiness</title>');if(await page.title()!=='Fleet readiness')throw Error();
    if(cfg.production)await bounded(checkProduction(cfg.production));
  } catch(error) {
    if(error instanceof BrowserLaunchProblem)process.stdout.write('launch_failed: '+error.launchCause+'\n'+(error.stderrTail?'launch_stderr:\n'+error.stderrTail+'\n':''));
    else if((error instanceof BrowserProblem && error.reason==='timeout') || (errors?.TimeoutError && error instanceof errors.TimeoutError))process.stdout.write('probe_timeout\n');
    throw error;
  } finally{await close();}return;}
 const input=readline.createInterface({input:process.stdin});
 const pending=new Map();
 async function handle(req,abort) {
   let reply={jsonrpc:'2.0',id:req.id};
   const progress = {};
   const previousPage = page;
   try {
     abort.signal.throwIfAborted();
     // The replay unit ends itself (RuntimeMaxSec); eight browser starts outlast one page operation's bound.
     reply.result=await (req.params?.name==='zoom_replay' ? call(req,abort.signal,progress)
       : browserOperation(req,abort,progress));
   } catch (error) {
     const problem = describeFailure(error, req.params?.name, previousPage);
     if (!problem.beforeAction) try {await close();} catch {}
     const [outcome, reason, next] = problems[problem.reason];
     if (abort.signal.aborted && progress.index !== undefined) {
       progress.frames[progress.index] = {status:reason};
       reply.result = textResult(progress.frames);
     } else {
       const effect = problem.beforeAction ? 'Action refused before dispatch.'
         : problem instanceof BrowserLaunchProblem ? 'The browser did not start; no page was reached.'
         : 'Outcome unknown. No replay performed.';
       const cause = problem instanceof BrowserLaunchProblem ? ` Cause: ${problem.launchCause}.` : '';
       // Chromium stderr never reaches the MCP caller; its redacted tail goes to the adapter's private log.
       if (problem instanceof BrowserLaunchProblem && problem.stderrTail) process.stderr.write(`browser launch failed (${problem.launchCause}); Chromium stderr tail, redacted:\n${problem.stderrTail}\n`);
       reply.error={code:-32602,message:`Browser operation ${outcome} [${reason}]. ${effect} ${next}${cause}`};
     }
   } finally {
     browserFault = starting = undefined;
   }
   process.stdout.write(JSON.stringify(reply)+'\n');
 }
 try {
   let work=Promise.resolve();
   for await(const line of input) {
     let req; try { req=JSON.parse(line); } catch {continue;}
     if (!req || typeof req!=='object') continue;
     if(req.method==='notifications/cancelled' && !('id' in req)) {
       pending.get(req.params?.requestId)?.abort();
       continue;
     }
     if(!('id' in req) || pending.has(req.id))continue;
     const abort=new AbortController();
     pending.set(req.id,abort);
     work=work.then(()=>handle(req,abort)).finally(()=>pending.delete(req.id));
   }
   if (process.env.FLEET_HEAVY_CONTROL) for (const abort of pending.values()) abort.abort();
   await work;
 } finally{await close();}
})().catch(async()=>{try {await close();}catch {}process.exitCode=1;});
