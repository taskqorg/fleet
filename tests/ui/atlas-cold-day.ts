import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import type { Browser, BrowserContext, Request } from 'playwright';
import type { AtlasReply } from '../../app/src/views/atlas/model.ts';

const count = 24_015;
const at = Date.UTC(2026, 0, 2, 12);
const latest = at - 360_000;
const widthMs = 39_000;
const deadlineMs = 60_000;

function denseDay(): AtlasReply {
  // Invented History run completions in wire order, with the burst in the trail before the paused activity fragment.
  const facts = Array.from({ length: count }, (_, i): AtlasReply['facts'][number] => {
    const time = latest - Math.round(i * widthMs / (count - 1));
    const hex = createHash('sha256').update(`invented-atlas-run-${i}`).digest('hex');
    return {
      id: `history:${count - i}`,
      source: 'history',
      at: time,
      start: time - (1 + i % 120) * 1_000,
      kind: 'run',
      verb: i % 11 === 0 ? 'failed' : 'finished',
      outcome: i % 11 === 0 ? 'error' : 'ok',
      ...(i < 24_012 ? { projectId: i < 21_611 ? 'hello-world' : 'hello-world-alt' } : {}),
      runId: `${hex.slice(0, 8)}-${hex.slice(8, 12)}-4${hex.slice(13, 16)}-8${hex.slice(17, 20)}-${hex.slice(20, 32)}`,
      runLabel: `R${count - i}`,
      actor: 'codex',
      host: 'fixture-linux',
      harness: 'codex',
      type: 'agent_run',
    };
  });
  assert.equal(new Set(facts.map(fact => fact.runId)).size, count);
  assert.equal(facts[0].at - facts.at(-1)!.at, widthMs);
  for (const [project, expected] of [['hello-world', 21_611], ['hello-world-alt', 2_401], [undefined, 3]] as const)
    assert.equal(facts.filter(fact => fact.projectId === project).length, expected);
  return { at, facts, sources: [
    { source: 'history', state: 'complete', count, latestAt: latest },
    { source: 'tools', state: 'unavailable' },
    { source: 'coordinator', state: 'unavailable' },
  ] };
}

const markerPrefix = 'atlas-cold-v2 ';
const markerNames = [
  'document', 'resource', 'json', 'post_json_task', 'projection_scan', 'projection_dom', 'projection_visible', 'frame',
  'trusted_click', 'filtered_scan', 'filtered_dom', 'filtered_visible', 'long_task',
] as const;
type Marker = typeof markerNames[number];
type Signal = { time: number; timeOrigin: number; documentId: string; request?: number; end?: number; at?: number; now?: number;
  status?: number; count?: number; circles?: number; diamonds?: number; duration?: number; visibility?: string };

export async function checkAtlasColdDay(browser: Browser, origin: string) {
  const started = performance.now();
  const ms = () => Math.round(performance.now() - started);
  const stages: Record<string, number> = {};
  const record = (stage: string, time = ms()) => {
    if (stage in stages) return;
    stages[stage] = Math.round(time);
    console.log('Atlas cold day', stage, stages[stage], 'ms');
  };
  assert.equal(new URL(origin).hostname, '127.0.0.1');
  const api = origin + '/api/ops/atlas_view';
  const viewport = { width: 1440, height: 900 };
  const signals: Partial<Record<Marker, Signal>> = {};
  const listeners = new Map<Marker, (signal: Signal) => void>();
  const waitForSignal = (name: Marker) => {
    const signal = signals[name];
    return signal ? Promise.resolve(signal) : new Promise<Signal>(resolve => listeners.set(name, resolve));
  };
  let context: BrowserContext | undefined;
  let deadline: ReturnType<typeof setTimeout> | undefined;
  let closed = false;
  let step = 'fixture';
  let observation = 'failed';
  let failure: string | undefined;
  let atlasRequests = 0;
  let routeFailure: 'unexpected-atlas-request' | 'atlas-scope-mismatch' | undefined;
  let pageErrors = 0;
  let longTasks = 0;
  let longestTaskMs = 0;
  let screenshot: { bytes: number; sha256: string; width: number; height: number } | undefined;
  let cleanup: 'not-created' | 'pending-creation' | 'confirmed' | 'failed' | 'unconfirmed' = 'not-created';
  const evidence = () => ({
    observation, step, failure, cleanup, at, count, widthMs, viewport, deadlineMs,
    pageErrors, atlasRequests, routeFailure, longTasks, longestTaskMs: Math.round(longestTaskMs), signals: { ...signals },
    stages: { ...stages }, screenshot, wallMs: ms(), checkout: process.env.GITHUB_SHA,
    run: process.env.GITHUB_RUN_ID, attempt: process.env.GITHUB_RUN_ATTEMPT,
  });

  try {
    const reply = denseDay();
    const body = JSON.stringify(reply);
    const number = (n: number) => n.toLocaleString('en-US');
    const failed = reply.facts.filter(fact => fact.outcome === 'error').length;
    record('fixture_node');
    const limit = new Promise<never>((_, reject) => {
      deadline = setTimeout(() => {
        closed = true;
        reject(Error('Atlas cold day observation deadline'));
      }, deadlineMs);
    });
    let rejectUnexpected: (error: Error) => void = () => {};
    const unexpected = new Promise<never>((_, reject) => { rejectUnexpected = reject; });
    const observe = async () => {
      step = 'context setup';
      cleanup = 'pending-creation';
      const fresh = await browser.newContext({ viewport, serviceWorkers: 'block', locale: 'en-US', reducedMotion: 'reduce' });
      if (closed) {
        // This context arrived after the timed observation. No navigation can start.
        void fresh.close().then(() => record('late_context_closed_node'), () => record('late_context_close_failed_node'));
        return;
      }
      context = fresh;
      cleanup = 'unconfirmed';
      await fresh.route(url => url.origin !== origin, route => route.abort());
      const page = await fresh.newPage();
      page.setDefaultTimeout(deadlineMs);
      const cdp = await fresh.newCDPSession(page);
      await cdp.send('Performance.enable');
      const traceComplete = new Promise<{ stream?: string }>(resolve => cdp.once('Tracing.tracingComplete', resolve));
      await cdp.send('Tracing.start', {
        categories: 'devtools.timeline,blink,disabled-by-default-blink.debug', transferMode: 'ReturnAsStream',
      });
      page.on('pageerror', () => { if (!closed) { pageErrors++; record('page_error_node'); } });
      let validatedRequest: Request | undefined;
      const requestFinished = Promise.withResolvers<void>();
      page.on('requestfinished', request => {
        if (!closed && request === validatedRequest) {
          record('request_finished_node');
          requestFinished.resolve();
        }
      });
      page.on('requestfailed', request => {
        if (!closed && request.url() === api) record('request_failed_node');
      });
      page.on('crash', () => { if (!closed) record('page_crashed_node'); });
      page.on('console', message => {
        if (closed) return;
        const text = message.text();
        if (!text.startsWith(markerPrefix) || text.length > 1_024) return;
        let packet: { name: Marker } & Signal;
        try { packet = JSON.parse(text.slice(markerPrefix.length)); } catch { return; }
        if (!packet || !markerNames.includes(packet.name) || !Number.isFinite(packet.time) || packet.time < 0 ||
            !Number.isFinite(packet.timeOrigin) || packet.timeOrigin <= 0 ||
            typeof packet.documentId !== 'string' || !packet.documentId) return;
        const { name, time, timeOrigin, documentId, request, end, at, now, status, count, circles, diamonds, visibility } = packet;
        const documentSignal = signals.document;
        if (name !== 'document' &&
            (!documentSignal || documentId !== documentSignal.documentId || timeOrigin !== documentSignal.timeOrigin)) return;
        if (packet.name === 'long_task') {
          if (typeof packet.duration === 'number' && Number.isFinite(packet.duration)) {
            longTasks++;
            longestTaskMs = Math.max(longestTaskMs, packet.duration);
          }
          record('long_task_first_browser', packet.time);
          return;
        }
        if (signals[packet.name]) return;
        const signal = { time, timeOrigin, documentId, request, end, at, now, status, count, circles, diamonds, visibility };
        signals[name] = signal;
        record(name + '_browser', time);
        record(name + '_received_node');
        if (name === 'resource' && typeof request === 'number' && typeof end === 'number' &&
            Number.isFinite(request) && Number.isFinite(end)) {
          record('request_browser', request);
          record('body_browser', end);
        }
        listeners.get(name)?.(signal);
        listeners.delete(name);
      });

      await page.clock.setFixedTime(at);
      await page.addInitScript(({ url, prefix, expected, failed }) => {
        if (window !== window.top) return;
        const documentId = crypto.randomUUID();
        const report = (name: Marker, data: Omit<Signal, 'time' | 'timeOrigin' | 'documentId'> = {}) => {
          // Playwright replays the fixed-time setup on the first now() call.
          const time = performance.now();
          console.info(prefix + JSON.stringify({ name, time, timeOrigin: performance.timeOrigin, documentId, ...data }));
        };
        report('document', { visibility: document.visibilityState });
        new PerformanceObserver(list => {
          const entry = list.getEntries().find(entry => entry.name === url) as PerformanceResourceTiming | undefined;
          if (entry && entry.responseEnd > entry.startTime) report('resource', { request: entry.startTime, end: entry.responseEnd });
        }).observe({ type: 'resource', buffered: true });
        if (PerformanceObserver.supportedEntryTypes.includes('longtask')) {
          new PerformanceObserver(list => {
            for (const entry of list.getEntries()) report('long_task', { duration: entry.duration });
          }).observe({ type: 'longtask', buffered: true });
        }
        let decodedAtlas = false;
        const json = Response.prototype.json;
        Response.prototype.json = async function () {
          const decoded = await json.call(this);
          if (this.url === url && !decodedAtlas) {
            decodedAtlas = true;
            report('json', { at: decoded?.at, count: decoded?.facts?.length, now: Date.now(), status: this.status });
            setTimeout(() => report('post_json_task'), 0);
            scheduleProjection();
          }
          return decoded;
        };

        let baseline = false;
        let baselineVisible = false;
        let trustedClick = false;
        let filtered = false;
        let framePending = false;
        let scanned: { quiet: Element; circles: number; diamonds: number } | undefined;
        document.addEventListener('click', event => {
          if (event.isTrusted && event.target instanceof Element && event.target.closest('.atlas-failure')) {
            trustedClick = true;
            report('trusted_click');
            scheduleProjection();
          }
        }, { capture: true });

        function readProjection(isFiltered: boolean, recount = false) {
          const atlas = document.querySelector('section.atlas');
          const graphic = atlas?.querySelector('.atlas-map-graphics svg');
          const quiet = graphic?.querySelector('.atlas-quiet-points');
          if (!atlas || !graphic || !quiet || !graphic.querySelector('[data-do="group:Runs"]') ||
              !atlas.querySelector('.atlas-source-warning')?.textContent?.includes('Partial source data')) return;
          const trail = atlas.querySelector('.atlas-map-counts b')?.textContent;
          const filter = atlas.querySelector('.atlas-failure');
          if (trail !== (isFiltered ? failed : expected).toLocaleString('en-US') ||
              filter?.getAttribute('aria-pressed') !== String(isFiltered)) return;
          const paths = Array.from(quiet.querySelectorAll('path[d]'));
          if (!scanned || scanned.quiet !== quiet || recount) {
            const stats = { circles: 0, diamonds: 0 };
            for (const path of paths) {
              const commands = path.getAttribute('d') ?? '';
              // One closed contour per fact: two arcs for a normal mark or a line command for a diamond.
              for (const match of commands.matchAll(/M[^MalZ]*([al])[^MZ]*Z/g)) {
                if (match[1] === 'a') stats.circles++;
                else stats.diamonds++;
              }
            }
            scanned = { quiet, ...stats };
            report(isFiltered ? 'filtered_scan' : 'projection_scan', stats);
          }
          const { circles, diamonds } = scanned;
          if (circles !== (isFiltered ? 0 : expected - failed) || diamonds !== failed) return;
          return { paths, stats: { circles, diamonds } };
        }

        function inViewport(path: Element) {
          if (!path.checkVisibility({ opacityProperty: true, visibilityProperty: true })) return false;
          const { left, top, right, bottom, width, height } = path.getBoundingClientRect();
          return width > 0 && height > 0 && left < innerWidth && top < innerHeight && right > 0 && bottom > 0;
        }
        const visible = (paths: Element[]) =>
          paths.length > 0 && paths.every(inViewport) && document.visibilityState === 'visible';

        function scheduleProjection() {
          if (!decodedAtlas || filtered || framePending || (baseline && !trustedClick)) return;
          const isFiltered = baseline && trustedClick;
          const candidate = readProjection(isFiltered);
          if (!candidate) return;
          report(isFiltered ? 'filtered_dom' : 'projection_dom', candidate.stats);
          framePending = true;
          requestAnimationFrame(() => {
            framePending = false;
            // Never carry a node from the triggering mutation into this frame.
            const projection = readProjection(isFiltered);
            if (!projection) return; // The next mutation can schedule the current geometry again.
            const { paths, stats } = projection;
            if (!visible(paths)) { scheduleProjection(); return; }
            if (isFiltered) {
              filtered = true;
              report('filtered_visible', stats);
            } else if (!baselineVisible) {
              baselineVisible = true;
              report('projection_visible', stats);
              scheduleProjection();
            } else {
              baseline = true;
              report('frame', { visibility: document.visibilityState });
            }
          });
        }
        const mutations = new MutationObserver(scheduleProjection);
        mutations.observe(document, { childList: true, subtree: true, characterData: true,
          attributes: true, attributeFilter: ['aria-pressed'] });

        Object.defineProperty(window, '__atlasColdCaptureGeometry', { value: () =>
          new Promise<{ circles: number; diamonds: number }>(resolve => {
            function readFrame() {
              const projection = readProjection(true);
              if (filtered && projection && visible(projection.paths)) {
                const confirmed = readProjection(true, true);
                if (confirmed) { resolve(confirmed.stats); return; }
              }
              requestAnimationFrame(readFrame);
            }
            requestAnimationFrame(readFrame);
          }),
        });
      }, { url: api, prefix: markerPrefix, expected: count, failed });

      const atlasPath = new URL(api).pathname;
      await page.route(url => url.origin === origin && url.pathname === atlasPath, async route => {
        if (closed) { await route.abort(); return; }
        atlasRequests++;
        const request = route.request();
        const refuse = (reason: NonNullable<typeof routeFailure>) => {
          routeFailure = reason;
          record(reason.replaceAll('-', '_') + '_node');
          rejectUnexpected(Error(reason));
          return route.abort();
        };
        if (atlasRequests !== 1) { await refuse('unexpected-atlas-request'); return; }
        record('request_node');
        try {
          assert.equal(request.url(), api);
          assert.equal(request.frame(), page.mainFrame());
          assert.equal(request.method(), 'POST');
          assert.deepEqual(request.postDataJSON(), { day: true });
        } catch {
          await refuse('atlas-scope-mismatch');
          return;
        }
        validatedRequest = request;
        record('request_validated_node');
        await route.fulfill({ status: 200, contentType: 'application/json', headers: { 'cache-control': 'no-store' }, body });
      });
      if (closed) return;
      step = 'Atlas navigation';
      record('navigation_node');
      assert.ok((await page.goto(origin + '/atlas', { waitUntil: 'domcontentloaded' }))?.ok());
      if (closed) return;

      step = 'body and JSON';
      const [resource, decoded] = await Promise.all([
        waitForSignal('resource'), waitForSignal('json'), requestFinished.promise,
      ]);
      if (closed) return;
      assert.ok(atlasRequests === 1 && !routeFailure && 'request_validated_node' in stages);
      assert.deepEqual({ at: decoded.at, count: decoded.count, now: decoded.now, status: decoded.status },
        { at, count, now: at, status: 200 });
      // Resource Timing is native. Successful parsing ties the decode to this request
      // without comparing the native timestamps with Playwright's clock.
      const { request, end } = resource;
      assert.ok(typeof request === 'number' && Number.isFinite(request) && request >= 0 &&
        typeof end === 'number' && Number.isFinite(end) && end > request);

      step = 'plotted projection';
      const geometry = await waitForSignal('projection_dom');
      const visible = await waitForSignal('projection_visible');
      if (closed) return;
      assert.ok(geometry.time >= decoded.time && visible.time >= geometry.time);
      assert.deepEqual({ circles: visible.circles, diamonds: visible.diamonds }, { circles: count - failed, diamonds: failed });
      step = 'frame scheduling';
      const frame = await waitForSignal('frame');
      if (closed) return;
      assert.ok(frame.time >= visible.time && frame.visibility === 'visible');

      step = 'trusted interaction';
      record('click_sent_node');
      await page.getByRole('button', { name: 'Failed ' + number(failed), exact: true }).click();
      record('click_returned_node');
      const [click, changed] = await Promise.all([waitForSignal('trusted_click'), waitForSignal('filtered_visible')]);
      if (closed) return;
      assert.ok(click.time >= frame.time && changed.time >= click.time);
      assert.deepEqual({ circles: changed.circles, diamonds: changed.diamonds }, { circles: 0, diamonds: failed });

      step = 'capture geometry recheck';
      const captureGeometry = await page.evaluate(() => {
        const read = (window as Window & {
          __atlasColdCaptureGeometry?: () => Promise<{ circles: number; diamonds: number }>;
        }).__atlasColdCaptureGeometry;
        if (!read) throw Error('Atlas capture geometry probe unavailable');
        return read();
      });
      if (closed) return;
      assert.deepEqual(captureGeometry, { circles: 0, diamonds: failed });
      assert.ok(atlasRequests === 1 && !routeFailure);
      record('capture_geometry_node');
      step = 'viewport capture';
      record('capture_start_node');
      const png = await page.screenshot();
      if (closed) return;
      assert.ok(png.length > 24 && png.subarray(0, 8).equals(Buffer.from([137, 80, 78, 71, 13, 10, 26, 10])));
      screenshot = { bytes: png.length, sha256: createHash('sha256').update(png).digest('hex'),
        width: png.readUInt32BE(16), height: png.readUInt32BE(20) };
      assert.deepEqual({ width: screenshot.width, height: screenshot.height }, viewport);
      record('capture_node');
      assert.equal(pageErrors, 0, 'Atlas page errors');
      assert.ok(atlasRequests === 1 && !routeFailure);
      const metrics = (await cdp.send('Performance.getMetrics')).metrics.filter(metric =>
        ['LayoutDuration', 'RecalcStyleDuration', 'ScriptDuration', 'TaskDuration'].includes(metric.name));
      await cdp.send('Tracing.end');
      const { stream } = await traceComplete;
      if (stream) {
        const chunks: Buffer[] = [];
        for (;;) {
          const { data, eof, base64Encoded } = await cdp.send('IO.read', { handle: stream, size: 1_048_576 });
          chunks.push(Buffer.from(data, base64Encoded ? 'base64' : 'utf8'));
          if (eof) break;
        }
        await cdp.send('IO.close', { handle: stream });
        const { traceEvents } = JSON.parse(Buffer.concat(chunks).toString('utf8')) as { traceEvents: Array<{
          name: string; pid: number; tid: number; ts: number; dur?: number;
          args?: { selector_stats?: { selector_timings: Array<{
            selector: string; 'elapsed (us)': number; match_attempts: number; match_count: number;
          }> } };
        }> };
        const longest = traceEvents.filter(event => event.dur).sort((a, b) => b.dur! - a.dur!).slice(0, 20);
        const styles = longest.find(event => event.name === 'UpdateLayoutTree');
        const selectorStats = traceEvents.filter(event => event.name === 'SelectorStats');
        const timings = selectorStats.filter(event => !styles || (event.pid === styles.pid && event.tid === styles.tid &&
          event.ts >= styles.ts && event.ts <= styles.ts + styles.dur!))
          .flatMap(event => event.args?.selector_stats?.selector_timings ?? [])
          .sort((a, b) => b['elapsed (us)'] - a['elapsed (us)']).slice(0, 16);
        console.log('::notice title=Atlas selector diagnostic::' + JSON.stringify({ metrics,
          events: longest.map(event => [event.name, event.dur]), selectors: timings, selectorBatches: selectorStats.length }));
      }
      observation = 'passed';
    };

    await Promise.race([limit, unexpected, observe()]);
  } catch (error) {
    failure = routeFailure ?? (error instanceof Error && error.message === 'Atlas cold day observation deadline'
      ? 'deadline' : 'observation-error');
  } finally {
    closed = true;
    clearTimeout(deadline);
    listeners.clear();
    const snapshot = JSON.stringify(evidence());
    console.log('Atlas cold day observation', snapshot);
    if (process.env.GITHUB_ACTIONS === 'true') console.log('::notice title=Atlas cold day observation::' + snapshot);
  }

  if (context) {
    const closeGraceMs = 2_000; // teardown only, outside the unchanged 60 s observation
    let closeTimer: ReturnType<typeof setTimeout> | undefined;
    try {
      const closing = context.close().then(() => 'confirmed' as const, () => 'failed' as const);
      cleanup = await Promise.race([closing, new Promise<'unconfirmed'>(resolve => {
        closeTimer = setTimeout(() => resolve('unconfirmed'), closeGraceMs);
      })]);
    } catch {
      cleanup = 'failed';
    } finally {
      clearTimeout(closeTimer);
    }
  }
  const verdict = observation === 'passed' && cleanup === 'confirmed' ? 'passed' : 'failed';
  const result = JSON.stringify({ ...evidence(), verdict });
  console.log('Atlas cold day result', result);
  if (process.env.GITHUB_ACTIONS === 'true') console.log('::notice title=Atlas cold day::' + result);
  if (verdict !== 'passed') throw Error('Atlas cold day failed at ' + step + ' (cleanup: ' + cleanup + ')');
}
