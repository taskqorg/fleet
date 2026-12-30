// In-memory HTTP for the normal release bundle inside the browser network namespace.
// Only the operator's synthetic answers are served. There is no upstream.
import { createServer } from 'node:http';
import { randomBytes } from 'node:crypto';
import { imageBytes, isImageFlow } from './image-journey.mjs';

const mime = new Map([
  ['html', 'text/html; charset=utf-8'], ['js', 'text/javascript; charset=utf-8'], ['css', 'text/css; charset=utf-8'],
  ['png', 'image/png'], ['svg', 'image/svg+xml'], ['webmanifest', 'application/manifest+json'],
]);

const canonical = value => Array.isArray(value) ? value.map(canonical) : value && typeof value === 'object' ?
  Object.fromEntries(Object.keys(value).sort().map(key => [key, canonical(value[key])])) : value;
const key = (op, value) => op + ':' + JSON.stringify(canonical(value));

async function requestText(request) {
  const chunks = [];
  let size = 0;
  for await (const chunk of request) {
    size += chunk.length;
    if (size > 64 * 1024) return;
    chunks.push(chunk);
  }
  return Buffer.concat(chunks).toString('utf8');
}

// The real app reports successful page-load timing to its Sentry tunnel.
// Discard that one event locally. Error reports still fail the capture.
async function pageWait(request) {
  try {
    const lines = (await requestText(request))?.split('\n');
    if (lines?.length !== 3 || JSON.parse(lines[1])?.type !== 'event') return false;
    const event = JSON.parse(lines[2]);
    return event?.level === 'info' && event.message === 'Fleet wait' &&
      event.tags?.source === 'wait' && event.tags.wait_kind === 'page';
  } catch {
    return false;
  }
}

// The requested emulation is evidence only if the page has not overridden it.
export function visualReady(visual, theme) {
  return visual.imagesReady && visual.fontsReady && visual.scheme === theme && visual.routeScheme === theme;
}

export async function openSite(files, scenario, designer = false) {
  const allowed = new Set([scenario.start, scenario.target]);
  const fixtures = new Map(scenario.responses.map(f => [key(f.op, f.request), f.reply]));
  if (fixtures.size !== scenario.responses.length) throw new Error('duplicate fixture request');
  const imageFlow = isImageFlow(scenario.flow);
  const history = scenario.target === '/history' || scenario.flow === 'history-filters';
  const openSignal = imageFlow && scenario.thumbnail ? '/_fleet_image_open/' + randomBytes(16).toString('hex') : null;
  const media = new Map();
  if (imageFlow) for (const item of [scenario.image, ...(scenario.thumbnail ? [scenario.thumbnail] : [])]) {
    const bytes = imageBytes(item);
    if (media.has(item.path)) throw new Error('duplicate image fixture path');
    media.set(item.path, bytes);
  }
  const used = new Set(), missing = new Set(), unmatched = new Set();
  const recordMissing = value => { if (!designer || missing.size < 48) missing.add(value); };
  let origin, imageOpen = false, unmatchedOmitted = 0;
  const server = createServer(async (request, response) => {
    const reply = (code, type, body) => {
      response.writeHead(code, { 'Content-Type': type, 'Cache-Control': 'no-store', 'X-Content-Type-Options': 'nosniff' });
      response.end(body);
    };
    try {
      const url = new URL(request.url, origin);
      if (url.origin !== origin) return reply(404, 'text/plain', '');
      if (openSignal && !imageOpen && request.method === 'POST' && request.url === openSignal) {
        if (!used.has(scenario.thumbnail.path)) missing.add('image thumbnail missing before opening');
        imageOpen = true;
        return reply(204, 'text/plain', '');
      }
      if (imageFlow && url.pathname.startsWith('/api/results/')) {
        const bytes = request.method === 'GET' && media.get(request.url);
        if (!bytes) {
          missing.add('image fixture');
          return reply(404, 'text/plain', '');
        }
        if (scenario.thumbnail && !imageOpen && request.url === scenario.image.path) {
          missing.add('image original requested before opening');
          return reply(404, 'text/plain', '');
        }
        if (scenario.thumbnail && imageOpen && request.url === scenario.thumbnail.path && !used.has(request.url))
          return reply(404, 'text/plain', '');
        used.add(request.url);
        return reply(200, 'image/png', bytes);
      }
      if (request.method === 'POST' && /^\/api\/ops\/[a-z_]+$/.test(url.pathname) && !url.search) {
        const op = url.pathname.slice('/api/ops/'.length);
        let k;
        try { k = key(op, JSON.parse(await requestText(request))); } catch { /* malformed input cannot match */ }
        if (!fixtures.has(k)) {
          recordMissing(op);
          if (designer) {
            if (k && k.length <= 1024 && (unmatched.has(k) || unmatched.size < 12)) unmatched.add(k);
            else unmatchedOmitted++;
          }
          return reply(404, 'application/json', '{"error":"No protected fixture for request"}');
        }
        used.add(k);
        return reply(200, 'application/json', JSON.stringify(fixtures.get(k)));
      }
      if (designer && url.pathname.startsWith('/api/ops/')) {
        recordMissing('request:' + request.method + ' ' + (url.pathname + url.search).slice(0, 200));
        return reply(405, 'text/plain', '');
      }
      if (designer && request.method === 'POST' && request.url === '/api/errors' && await pageWait(request))
        return reply(204, 'text/plain', '');
      if (request.method !== 'GET') {
        if (designer) recordMissing('request:' + request.method + ' ' + (url.pathname + url.search).slice(0, 200));
        return reply(405, 'text/plain', '');
      }
      if (url.pathname === '/api/stream' && (!url.search || url.search === '?cursor=0')) {
        response.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-store' });
        response.write('event: ready\ndata: {"cursor":0}\n\n');
        return;
      }
      // The app checks its served release assets with GET /live (GET /home in older sources).
      // Keep this fixed bootstrap fetch distinct from the scenario's final route.
      const releaseProbe = !url.search && (
        ((designer || imageFlow || history) && url.pathname === '/home') ||
        (designer && url.pathname === '/live'));
      const name = allowed.has(url.pathname + url.search) || releaseProbe ? '/index.html' : url.pathname;
      const type = mime.get(name.split('.').at(-1));
      if (!type || !Object.hasOwn(files, name)) {
        if (designer) recordMissing('asset:' + name.slice(0, 240));
        return reply(404, 'text/plain', '');
      }
      used.add(name);
      reply(200, type, Buffer.from(files[name], 'base64'));
    } catch {
      if (!response.headersSent) reply(400, 'text/plain', '');
      else response.destroy();
    }
  });
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolve);
  });
  origin = 'http://127.0.0.1:' + server.address().port;
  return {
    origin,
    used,
    missing,
    openSignal,
    unmatched,
    unmatchedOmitted: () => unmatchedOmitted,
    unmet: () => [...scenario.responses.filter(f => f.required && !used.has(key(f.op, f.request))).map(f => f.op),
      ...[...media.keys()].filter(path => !used.has(path))],
    forbidden: () => scenario.forbiddenOps?.filter(op => [...used].some(k => k.startsWith(op + ':'))) ?? [],
    close() {
      return new Promise(resolve => {
        server.close(resolve);
        server.closeAllConnections();
      });
    },
  };
}
