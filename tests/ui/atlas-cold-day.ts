import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import type { Browser, BrowserContext } from 'playwright';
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

export async function checkAtlasColdDay(browser: Browser, origin: string) {
  const started = performance.now();
  const ms = () => Math.round(performance.now() - started);
  const stages: Record<string, number> = {};
  const record = (stage: string, time = ms()) => {
    stages[stage] = Math.round(time);
    console.log('Atlas cold day', stage, stages[stage], 'ms');
  };
  assert.equal(new URL(origin).hostname, '127.0.0.1');
  const api = origin + '/api/ops/atlas_view';
  const viewport = { width: 1440, height: 900 };
  let context: BrowserContext | undefined;
  let deadline: ReturnType<typeof setTimeout> | undefined;
  let step = 'fixture';
  let verdict = 'failed';
  let pageErrors = 0;
  try {
    const reply = denseDay();
    const body = JSON.stringify(reply);
    const number = (n: number) => n.toLocaleString('en-US');
    const failed = reply.facts.filter(fact => fact.outcome === 'error').length;
    record('fixture_node');
    const limit = new Promise<never>((_, reject) => {
      deadline = setTimeout(() => reject(Error('Atlas cold day observation deadline')), deadlineMs);
    });
    const observe = async () => {
      step = 'context setup';
      const fresh = await browser.newContext({ viewport, serviceWorkers: 'block', locale: 'en-US', reducedMotion: 'reduce' });
      context = fresh;
      // If the deadline expired during creation, the outer cleanup has already started.
      if (!deadline) { await fresh.close(); return; }
      await fresh.route(url => url.origin !== origin, route => route.abort());
      const page = await fresh.newPage();
      page.setDefaultTimeout(deadlineMs);
      page.on('pageerror', () => { pageErrors++; record('page_error_node'); });
      page.on('console', message => {
        const milestone = /^atlas-cold (request_browser|body_browser|json_browser|trusted_click_browser) (\d+(?:\.\d+)?)$/.exec(message.text());
        if (milestone && !(milestone[1] in stages)) record(milestone[1], Number(milestone[2]));
      });
      await page.clock.setFixedTime(at);
      await page.addInitScript(url => {
        const report = (stage: string, time: number) => console.info('atlas-cold ' + stage + ' ' + time);
        new PerformanceObserver(list => {
          const entry = list.getEntries().find(entry => entry.name === url) as PerformanceResourceTiming | undefined;
          if (!entry || entry.responseEnd <= entry.startTime) return;
          report('request_browser', entry.startTime);
          report('body_browser', entry.responseEnd);
        }).observe({ type: 'resource', buffered: true });
        const json = Response.prototype.json;
        Response.prototype.json = async function () {
          const decoded = await json.call(this);
          if (this.url === url && !performance.getEntriesByName('atlas-cold-json').length) {
            performance.mark('atlas-cold-json', { detail: { at: decoded?.at, count: decoded?.facts?.length, now: Date.now() } });
            report('json_browser', performance.now());
          }
          return decoded;
        };
        document.addEventListener('click', event => {
          if (event.isTrusted && event.target instanceof Element && event.target.closest('.atlas-failure')) {
            performance.mark('atlas-cold-trusted-click');
            report('trusted_click_browser', performance.now());
          }
        }, { capture: true });
      }, api);
      await page.route(api, async route => {
        const request = route.request();
        record('request_node');
        try {
          assert.equal(request.method(), 'POST');
          assert.deepEqual(request.postDataJSON(), { day: true });
        } catch {
          await route.abort();
          return;
        }
        record('request_validated_node');
        await route.fulfill({ contentType: 'application/json', headers: { 'cache-control': 'no-store' }, body });
      }, { times: 1 });
      step = 'Atlas navigation';
      record('navigation_node');
      assert.ok((await page.goto(origin + '/atlas', { waitUntil: 'domcontentloaded' }))?.ok());
      step = 'body and JSON';
      const read = await (await page.waitForFunction(url => {
        const body = performance.getEntriesByName(url, 'resource')[0] as PerformanceResourceTiming | undefined;
        const json = performance.getEntriesByName('atlas-cold-json', 'mark')[0] as PerformanceMark | undefined;
        if (!body || !json) return;
        return { request: body.startTime, end: body.responseEnd, parsed: json.startTime, decoded: json.detail };
      }, api)).jsonValue();
      assert.ok(read && 'request_validated_node' in stages);
      assert.deepEqual(read.decoded, { at, count, now: at });
      assert.ok(read.request < read.end && read.end <= read.parsed, 'Atlas request, full body and JSON decoding are ordered');
      record('request_browser', read.request);
      record('body_browser', read.end);
      record('json_browser', read.parsed);

      step = 'populated projection';
      const trail = (n: number) => page.locator('.atlas-map-counts').getByText('Trail ' + number(n), { exact: true });
      await trail(count).waitFor();
      await page.getByRole('status').filter({ hasText: 'Partial source data' }).waitFor();
      const visible = await (await page.waitForFunction(() => {
        const group = document.querySelector('.atlas-map-graphics [data-do="group:Runs"]');
        if (!group?.checkVisibility({ opacityProperty: true, visibilityProperty: true })) return;
        const { left, top, right, bottom, width, height } = group.getBoundingClientRect();
        if (width > 0 && height > 0 && right > 0 && bottom > 0 && left < innerWidth && top < innerHeight &&
            group.querySelector('path, circle') && group.getAttribute('aria-label') === 'Runs') return { at: performance.now() };
      })).jsonValue();
      assert.ok(visible && visible.at >= read.parsed);
      record('visible_dom_browser', visible.at);
      step = 'frame scheduling';
      const frame = await page.evaluate(() => new Promise<number>(resolve => {
        requestAnimationFrame(() => requestAnimationFrame(() => resolve(performance.now())));
      }));
      record('frame_callbacks_browser', frame);

      step = 'trusted interaction';
      const filter = page.getByRole('button', { name: 'Failed ' + number(failed), exact: true });
      assert.equal(await filter.getAttribute('aria-pressed'), 'false');
      await filter.click();
      await trail(failed).waitFor();
      assert.equal(await filter.getAttribute('aria-pressed'), 'true');
      const click = await page.evaluate(() => ({
        trusted: performance.getEntriesByName('atlas-cold-trusted-click')[0]?.startTime,
        effect: performance.now(),
      }));
      assert.ok(click.trusted !== undefined && click.trusted >= frame && click.effect >= click.trusted);
      record('trusted_click_browser', click.trusted);
      record('filter_effect_browser', click.effect);
      step = 'viewport capture';
      record('capture_start_node');
      const png = await page.screenshot();
      assert.ok(png.length > 0);
      record('capture_node');
      assert.equal(pageErrors, 0, 'Atlas page errors');
      verdict = 'passed';
    };
    await Promise.race([limit, observe()]);
  } catch {
    throw Error('Atlas cold day failed at ' + step);
  } finally {
    clearTimeout(deadline);
    deadline = undefined;
    try {
      await context?.close();
    } catch {
      verdict = 'failed';
      step = 'context cleanup';
      throw Error('Atlas cold day context cleanup failed');
    } finally {
      const evidence = JSON.stringify({ verdict, step, at, count, widthMs, viewport, deadlineMs, pageErrors, stages, wallMs: ms(),
        checkout: process.env.GITHUB_SHA, run: process.env.GITHUB_RUN_ID, attempt: process.env.GITHUB_RUN_ATTEMPT });
      console.log('Atlas cold day result', evidence);
      if (process.env.GITHUB_ACTIONS === 'true') console.log('::notice title=Atlas cold day::' + evidence);
    }
  }
}
