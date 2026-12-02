import assert from 'node:assert/strict';
import type { Page } from 'playwright';
import type { LiveIndicesData } from '../../packages/ui/src/patterns/live-indices.tsx';

const minute = 60_000;
const hour = 60 * minute;
const to = Date.parse('2026-12-02T12:00:00Z');
const at = (hoursAgo: number) => new Date(to - hoursAgo * hour).toISOString();
const normal = {
  queuedMs: 5 * minute, agentMs: 20 * minute, humanMs: 10 * minute, deliveryMs: 15 * minute,
  p50Ms: 50 * minute, p90Ms: 70 * minute,
};
const outlier = {queuedMs: 43 * hour, agentMs: hour, humanMs: 0, deliveryMs: 0, p50Ms: 44 * hour, p90Ms: 44 * hour};
const spend = {deliveredUsd: 5, inProgressUsd: null, failedUsd: 0, unattributedUsd: null, incompleteRuns: 2};

// Synthetic operation replay with a short hour next to a 44h outlier and an empty hour.
export const liveIndicesReplay: LiveIndicesData = {
  from: at(168), to: at(0), flow: [], cost: [], notes: [],
  lead: [
    {from: at(2), sampleCount: 1, lead: outlier, cycle: outlier, firstPass: null},
    {from: at(1), sampleCount: 3, lead: normal, cycle: {...normal, humanMs: 0, p50Ms: 40 * minute, p90Ms: hour}, firstPass: 1},
  ],
  waste: [
    {from: at(3), ...spend, deliveredUsd: 0, releases: null, releaseCoverageReason: 'Site observation incomplete'},
    {from: at(2), ...spend, deliveredUsd: 0, failedUsd: null, releases: 0, releaseCoverageReason: ''},
    {from: at(1), ...spend, releases: null, confirmedReleases: 1, releaseCoverageReason: 'Site observation incomplete'},
  ],
};

export async function checkLiveIndices(page: Page, origin: string) {
  const path = '**/api/ops/analytics_live_indices';
  await page.route(path, route => route.fulfill({json: liveIndicesReplay}));
  try {
    await page.goto(origin + '/live');
    const chart = page.locator('[data-plot=lead]');
    const cost = page.locator('.li-card').filter({has: page.getByRole('heading', {name: 'Cost & Waste', exact: true})});
    const fact = (name: string) => cost.locator('.li-side > div').filter({has: page.getByText(name, {exact: true})}).locator('dd');
    await chart.waitFor();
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
    assert.equal(await page.locator('.li-samples').innerText(), '3 tasks');
    assert.equal(await fact('Releases on site').innerText(), '≥1');
    assert.equal(await fact('Failed / retries').innerText(), '$0.00');
    const width = (await chart.boundingBox())!.width;
    await chart.hover({position: {x: width * 22.5 / 24, y: 20}});
    assert.equal(await page.locator('.li-samples').innerText(), '1 task');
    assert.equal(await fact('Releases on site').innerText(), '0');
    assert.equal(await fact('Failed / retries').innerText(), 'Unavailable');
    await chart.hover({position: {x: width * 21.5 / 24, y: 20}});
    assert.equal(await page.locator('.li-samples').innerText(), '0 tasks');
    assert.equal(await cost.locator('.li-stat strong').innerText(), 'Unavailable');
    assert.equal(await fact('Failed / retries').innerText(), '$0.00');
    await chart.press('End');
    await page.getByRole('button', {name: 'Exclude human wait'}).click();
    assert.equal(await page.locator('.li-card').filter({has: page.getByRole('heading', {name: 'Cycle Time'})}).locator('.li-stat strong').innerText(), '40m');
    assert.match((await chart.getAttribute('aria-valuetext'))!, /Cycle Time 40m, 3 tasks/);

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
  } finally {
    await page.unroute(path);
    await page.setViewportSize({width: 1440, height: 900});
  }
}
