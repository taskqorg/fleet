import assert from 'node:assert/strict';
import type { Page } from 'playwright';
import { lit } from '../harness.ts';
import type { seeder } from './seed.ts';
import type { LiveIndicesData } from '../../packages/ui/src/patterns/live-indices.tsx';

const minute = 60_000;
const hour = 60 * minute;
const to = Date.parse('2026-12-02T12:00:00Z');
const at = (hoursAgo: number) => new Date(to - hoursAgo * hour).toISOString();
const normal = {
  queuedMs: 5 * minute, agentMs: 20 * minute, humanMs: 10 * minute, deliveryMs: 15 * minute,
  p50Ms: 50 * minute, p90Ms: 70 * minute,
};
const outlier = {queuedMs: 43 * hour, agentMs: hour, humanMs: 0, deliveryMs: null, p50Ms: 44 * hour, p90Ms: 44 * hour};
const release = {...normal, deliveryMs: 25 * minute, p50Ms: hour, p90Ms: hour};
const releaseOnly = {sampleCount: 1, lead: release, cycle: {...release, humanMs: 0, p50Ms: 50 * minute, p90Ms: 50 * minute}, firstPass: 1};
const spend = {deliveredUsd: 5, inProgressUsd: null, failedUsd: 0, unattributedUsd: null, incompleteRuns: 2};

// Synthetic operation replay with a short hour next to a 44h outlier and an empty hour.
export const liveIndicesReplay: LiveIndicesData = {
  from: at(168), to: at(0), flow: [], cost: [], notes: [],
  lead: [
    {from: at(5), sampleCount: 0, firstPass: null, milestones: {onSite: 0, merged: 2, done: 0}},
    {from: at(4), sampleCount: 1,
      lead: {...normal, queuedMs: 20 * minute, deliveryMs: null, milestone: 'merged'},
      cycle: {...normal, queuedMs: 20 * minute, humanMs: 0, deliveryMs: null, milestone: 'merged', p50Ms: 40 * minute},
      firstPass: 1, milestones: {onSite: 0, merged: 1, done: 0}},
    {from: at(2), sampleCount: 1, lead: outlier, cycle: outlier, firstPass: null,
      milestones: {onSite: 0, merged: 0, done: 1}},
    {from: at(1), sampleCount: 3, lead: normal, cycle: {...normal, humanMs: 0, p50Ms: 40 * minute, p90Ms: hour}, firstPass: .5,
      milestones: {onSite: 1, merged: 1, done: 1}, releasesOnly: releaseOnly},
  ],
  waste: [
    {from: at(3), ...spend, deliveredUsd: 0, releases: null, releaseCoverageReason: 'Site observation incomplete'},
    {from: at(2), ...spend, deliveredUsd: 0, failedUsd: null, releases: 0, releaseCoverageReason: ''},
    {from: at(1), ...spend, releases: null, confirmedReleases: 1, releaseCoverageReason: 'Site observation incomplete'},
  ],
};

const withoutReleases = liveIndicesReplay.lead!.map(({releasesOnly, ...point}) => ({
  ...point, milestones: {onSite: 0, merged: point.milestones!.merged + point.milestones!.onSite, done: point.milestones!.done},
}));
export const liveIndicesWithoutRecentReleases: LiveIndicesData = {
  ...liveIndicesReplay,
  lead: [{from: at(32), ...releaseOnly, milestones: {onSite: 1, merged: 0, done: 0}, releasesOnly: releaseOnly}, ...withoutReleases],
};

export async function checkLiveIndices(page: Page, origin: string) {
  const path = '**/api/ops/analytics_live_indices';
  let replay = liveIndicesReplay;
  await page.route(path, route => route.fulfill({json: replay}));
  try {
    await page.goto(origin + '/live');
    const chart = page.locator('[data-plot=lead]');
    const lead = page.locator('.li-card').filter({has: chart});
    const toggle = page.getByRole('button', {name: 'Releases only', exact: true});
    const delivery = lead.locator('[data-reason=deliveryMs] dd');
    const firstPass = lead.getByText('First-pass rate', {exact: true}).locator('..').locator('dd');
    const cost = page.locator('.li-card').filter({has: page.getByRole('heading', {name: 'Cost & Waste', exact: true})});
    const fact = (name: string) => cost.locator('.li-side > div').filter({has: page.getByText(name, {exact: true})}).locator('dd');
    await chart.waitFor();
    // The compact composition keeps histories at narrow widths and reuses one aligned project heading.
    for (const [width, height] of [[1440, 900], [390, 844]]) {
      await page.setViewportSize({width, height});
      assert.equal(await page.locator('.live-figures .spark:visible').count(), 6);
      assert.equal(await page.locator('.live-machine').count(), 3);
      assert.equal(await page.locator('.live-machine-state').evaluateAll(states => states.every(el => el.scrollWidth <= el.clientWidth)), true);
    }
    await page.setViewportSize({width: 1440, height: 900});
    assert.equal(await page.locator('.live-project-head span').first().evaluate(el => {
      const label = document.createRange();
      label.selectNodeContents(el);
      return label.getClientRects().length;
    }), 1, 'Running stays on one line in the project heading');
    const columns = await page.locator('.live-projects').evaluate(projects => {
      const head = [...projects.querySelectorAll('.live-project-head span')];
      const rows = [...projects.querySelectorAll('.live-project-row')].map(row => [...row.querySelectorAll('.live-project-value')]);
      const center = (e: Element) => {
        const {left, width} = e.getBoundingClientRect();
        return left + width / 2;
      };
      return rows.length > 0 && rows.every(row => head.every((label, i) => !!row[i] && Math.abs(center(label) - center(row[i])) < 1));
    });
    assert.ok(columns, 'shared project captions align with their values in every project row');
    // Beside open navigation (1176 CSS px) the side column keeps its minimum, so Projects keeps the shared header.
    await page.setViewportSize({width: 1176, height: 506});
    assert.ok(await page.locator('.live-project-head').isVisible(), 'shared project header stays at 1176 px with navigation');
    await page.setViewportSize({width: 1440, height: 900});
    await page.getByRole('button', {name: '7 d', exact: true}).click();
    const expectedEnd = await page.evaluate(end => new Intl.DateTimeFormat('en', {month: 'short', day: 'numeric'}).format(new Date(end)), liveIndicesReplay.to);
    assert.deepEqual(await page.locator('.li-cards .li-dates span:last-child').allTextContents(), [expectedEnd, expectedEnd, expectedEnd]);
    await page.getByRole('button', {name: '24 h', exact: true}).click();
    await page.getByRole('button', {name: 'Details', exact: true}).click();
    assert.deepEqual(await chart.locator('.li-y-axis span').allTextContents(), ['15m', '1h', '4h', '1d']);
    // Compare a short bar with an empty hour so the shared horizontal grid lines cancel out.
    const barHeight = await chart.locator('canvas').evaluate((canvas: HTMLCanvasElement) => {
      const ctx = canvas.getContext('2d')!;
      const pixels = (bucket: number) => ctx.getImageData(Math.floor(canvas.width * bucket / 24), 0, 1, canvas.height).data;
      const normal = pixels(23.5), empty = pixels(21.5);
      let painted = 0;
      for (let i = 0; i < normal.length; i += 4) {
        if (normal.subarray(i, i + 4).some((value, channel) => value !== empty[i + channel])) painted++;
      }
      return painted / devicePixelRatio;
    });
    assert.ok(barHeight > 10, '50m bar stays readable next to a 44h outlier');
    assert.equal(await page.locator('.li-samples').innerText(), '3 milestones · 1 on site, 1 merged, 1 done');
    assert.equal(await fact('Releases on site').innerText(), '≥1');
    assert.equal(await fact('Failed / retries').innerText(), '$0.00');
    const width = (await chart.boundingBox())!.width;
    await chart.hover({position: {x: width * 22.5 / 24, y: 20}});
    assert.equal(await page.locator('.li-samples').innerText(), '1 milestone · 1 done');
    assert.equal(await delivery.innerText(), '–');
    assert.equal(await fact('Releases on site').innerText(), '0');
    assert.equal(await fact('Failed / retries').innerText(), 'Unavailable');
    await chart.hover({position: {x: width * 21.5 / 24, y: 20}});
    assert.equal(await page.locator('.li-samples').innerText(), '0 milestones');
    assert.equal(await cost.locator('.li-stat strong').innerText(), 'Unavailable');
    assert.equal(await fact('Failed / retries').innerText(), '$0.00');
    await chart.press('End');
    await page.getByRole('button', {name: 'Exclude human wait'}).click();
    assert.equal(await page.locator('.li-card').filter({has: page.getByRole('heading', {name: 'Cycle Time'})}).locator('.li-stat strong').innerText(), '40m');
    assert.match((await chart.getAttribute('aria-valuetext'))!, /Cycle Time 40m, 3 milestones · 1 on site, 1 merged, 1 done/);
    assert.equal(await firstPass.innerText(), '50%');
    await toggle.press('Space');
    assert.equal(await toggle.getAttribute('aria-pressed'), 'true');
    assert.equal(await lead.locator('.li-stat strong').innerText(), '50m');
    assert.equal(await lead.locator('.li-samples').innerText(), '1 milestone · 1 on site');
    assert.equal(await firstPass.innerText(), '100%');
    await chart.press('ArrowLeft');
    assert.equal(await lead.locator('.li-samples').innerText(), '0 milestones');
    assert.equal(await delivery.innerText(), '–');
    await toggle.press('Space');
    assert.equal(await lead.locator('.li-samples').innerText(), '1 milestone · 1 done');
    await chart.press('ArrowLeft');
    await chart.press('ArrowLeft');
    assert.equal(await lead.locator('.li-samples').innerText(), '1 milestone · 1 merged');
    assert.equal(await delivery.innerText(), '–');
    assert.equal(await lead.locator('[data-reason=queuedMs] dt').innerText(), 'Queued / unallocated');
    await chart.press('ArrowLeft');
    assert.equal(await lead.locator('.li-samples').innerText(), '2 milestones · 2 merged · 0 timed');

    await page.getByRole('button', {name: '7 d', exact: true}).click();
    for (const width of [1440, 390]) {
      await page.setViewportSize({width, height: 900});
      await page.locator('.li-axis').scrollIntoViewIfNeeded();
      const fits = await page.locator('.li-dates').evaluate(axis => {
        const box = axis.getBoundingClientRect();
        const labels = [...axis.querySelectorAll('span')].map(el => el.getBoundingClientRect()).filter(rect => rect.height > 0);
        return labels.length > 1 && labels.every((rect, i) => rect.top >= box.top && rect.bottom <= box.bottom + 1 &&
          rect.left >= box.left - 1 && rect.right <= box.right + 1 && (!i || rect.left >= labels[i - 1].right));
      });
      assert.ok(fits, `7d date labels fit at ${width}px`);
    }
    await page.goto(origin + '/live?wall');
    await chart.waitFor();
    assert.equal(await lead.locator('.li-samples').innerText(), '3 milestones · 1 on site, 1 merged, 1 done');
    assert.equal(await toggle.count(), 0);

    replay = liveIndicesWithoutRecentReleases;
    await page.goto(origin + '/live');
    await chart.waitFor();
    await page.getByRole('button', {name: 'Details', exact: true}).click();
    assert.equal(await lead.locator('.li-samples').innerText(), '3 milestones · 2 merged, 1 done');
    assert.equal(await toggle.count(), 0);
    await page.getByRole('button', {name: '7 d', exact: true}).click();
    await toggle.waitFor();
  } finally {
    await page.unroute(path);
    await page.setViewportSize({width: 1440, height: 900});
  }
}


export async function checkLiveWorkReturn(page: Page, origin: string, seed: ReturnType<typeof seeder>) {
  for (const terminal of ['completed', 'cancelled']) {
    const title = `Exercise Live return after ${terminal}`;
    const task = seed.task({title, projectId: 'fleet', state: 'queued'});
    await page.goto(origin + '/live');
    const row = page.locator('.live-main .lr-in').filter({hasText: title});
    await row.press('Enter');
    await page.waitForURL(url => url.pathname.startsWith('/projects/tasks/'));
    seed.sql(`UPDATE task SET state=${lit(terminal)}, state_at=now() WHERE id=${lit(task)}`);
    await page.goBack();
    await row.waitFor({state: 'hidden'});
    await page.locator('.live-main .live-open:focus').waitFor();
  }
}
