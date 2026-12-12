// T-FLT-860: one summary per selection, with previous figures and breakdown
// still mounted until the requested result arrives. Comparison is a separate read.
import assert from 'node:assert/strict';
import type { Page, Request, Route } from 'playwright';
import type { seeder } from './seed.ts';
import type { Change, Ops } from '../../contracts/generated/ops.ts';

export async function checkSpend(page: Page, origin: string, seed: ReturnType<typeof seeder>) {
  type ProbeWindow = Window & { spendChanges?: Change[] };
  await page.clock.install();
  await page.addInitScript(() => {
    (window as ProbeWindow).spendChanges = [];
    const OpenEventSource = window.EventSource;
    window.EventSource = class extends OpenEventSource {
      constructor(url: string | URL, options?: EventSourceInit) {
        super(url, options);
        this.addEventListener('message', event => (window as ProbeWindow).spendChanges?.push(JSON.parse(event.data)));
      }
    };
  });
  const summaries: Ops['spend_summary']['request'][] = [];
  const comparisons: Ops['spend_configurations']['request'][] = [];
  let blocked: Route | undefined;
  let hold = false;
  let failNext = false;
  let dailyReads = 0;
  const requests = (name: string) => (request: Request) => request.url().endsWith('/api/ops/' + name);
  await page.route('**/api/ops/spend_summary', async route => {
    const body = route.request().postDataJSON() as Ops['spend_summary']['request'];
    if (body.by === 'day') dailyReads++;
    if (body.includeDaily) {
      summaries.push(body);
      if (failNext) {
        failNext = false;
        await route.fulfill({ status: 500, json: { message: 'Fixture Spend refresh failed' } });
        return;
      }
      if (hold) {
        assert.equal(blocked, undefined, 'duplicate summary while the selection is pending');
        blocked = route;
        return;
      }
    }
    await route.continue();
  });
  await page.route('**/api/ops/spend_configurations', async route => {
    comparisons.push(route.request().postDataJSON());
    await route.continue();
  });

  await page.goto(origin + '/system/spend');
  const pageRoot = page.getByRole('article', { name: 'Spend' });
  const figures = pageRoot.getByRole('region', { name: 'Spend headline' });
  await figures.waitFor();
  await figures.getByRole('heading', { name: 'Subscription quota used' }).waitFor();
  await figures.getByText(/at list price/).waitFor();
  assert.equal(summaries.length, 1);
  assert.equal(summaries[0].configuration, undefined);
  assert.equal(comparisons.length, 0);

  async function rejectRefresh() {
    failNext = true;
    const rejected = page.waitForResponse(response => requests('spend_summary')(response.request()) && response.status() === 500);
    await pageRoot.getByRole('button', { name: 'Refresh', exact: true }).click();
    await rejected;
    await pageRoot.getByText('Fixture Spend refresh failed', { exact: true }).waitFor();
  }

  async function change(select: () => Promise<void>, liveTouch = false) {
    const initial = await figures.elementHandle();
    const before = summaries.length;
    hold = true;
    const requested = page.waitForRequest(requests('spend_summary'));
    await select();
    await requested;
    await pageRoot.getByText('Updating spend…', { exact: true }).waitFor();
    assert.ok(await figures.evaluate((node, previous) => node === previous, initial));
    if (liveTouch) {
      for (const state of ['offline', 'online']) {
        await page.evaluate(async state => {
          window.dispatchEvent(new Event(state));
          await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        }, state);
        assert.ok(await figures.evaluate((node, previous) => node === previous, initial), state);
      }
      await rejectRefresh();
      await page.mouse.move(5, 5);
      await pageRoot.evaluate(root => (root.ownerDocument.activeElement as HTMLElement | null)?.blur());
      const id = seed.task({ projectId: 'fleet', title: 'Fixture Spend live touch' });
      await page.waitForFunction(id => (window as ProbeWindow).spendChanges
        ?.some(change => change.id === id && change.touches?.includes('spend_summary')), id);
      await page.clock.fastForward(31_000);
      assert.equal(summaries.length, before + 2, 'a live touch overlapped the held selection after Refresh failed');
    }
    const route = blocked;
    assert.ok(route, 'new summary is held at the operation boundary');
    hold = false;
    blocked = undefined;
    await route.continue();
    await pageRoot.getByText('Updating spend…').waitFor({ state: 'hidden' });
  }

  await change(() => pageRoot.getByRole('button', { name: '90d', exact: true }).click());
  assert.equal(Date.parse(String(summaries[1].window.to)) - Date.parse(String(summaries[1].window.from)), 90 * 86_400_000);
  assert.equal(summaries.length, 2);
  await pageRoot.getByRole('button', { name: 'Group by Purpose' }).click();
  await change(() => page.getByRole('menuitemradio', { name: 'Model' }).click());
  assert.equal(summaries.length, 3);
  await pageRoot.getByRole('button', { name: 'Group by Model' }).click();
  await change(() => page.getByRole('menuitemradio', { name: 'Purpose' }).click(), true);
  assert.equal(summaries.length, 5);
  assert.deepEqual(summaries.map(request => request.by), ['purpose', 'purpose', 'model', 'purpose', 'purpose']);
  assert.equal(comparisons.length, 0);

  await pageRoot.getByText('Agent configurations', { exact: true }).click();
  const opened = page.waitForResponse(response => requests('spend_configurations')(response.request()));
  await pageRoot.getByRole('button', { name: 'Hello World', exact: true }).click();
  assert.ok((await opened).ok());
  const rejected = page.waitForResponse(response => requests('spend_configurations')(response.request()));
  await pageRoot.getByRole('button', { name: 'No project', exact: true }).click();
  assert.equal((await rejected).status(), 400);
  await pageRoot.getByText('Configuration comparison requires a projectId', { exact: true }).waitFor();
  assert.deepEqual(comparisons.map(request => request.projectId), ['hello-world', '-']);
  assert.equal(summaries.length, 5);
  assert.equal(dailyReads, 0);

  // The first mount may display the saved 30d reply while its request is held.
  await page.waitForFunction(from => new Promise<boolean>(resolve => {
    const open = indexedDB.open('fleet-data');
    open.onsuccess = () => {
      const db = open.result;
      const keys = db.transaction('reads').objectStore('reads').getAllKeys();
      keys.onsuccess = () => {
        db.close();
        resolve(keys.result.some(key => String(key).includes('spend_summary:')
          && String(key).includes('"includeDaily":true') && String(key).includes(`"from":"${from}"`)));
      };
      keys.onerror = () => { db.close(); resolve(false); };
    };
    open.onerror = () => resolve(false);
  }), summaries[0].window.from);
  const updating = page.locator('[data-ui="offline-marker"][aria-label="updating"]').first();
  async function reopen(open: () => Promise<unknown>) {
    const before = summaries.length;
    hold = true;
    const freshRequest = page.waitForRequest(request => requests('spend_summary')(request) && !!request.postDataJSON().includeDaily);
    await open();
    await freshRequest;
    await figures.getByRole('heading', { name: 'Subscription quota used' }).waitFor();
    await figures.getByText(/at list price/).waitFor();
    await updating.waitFor();
    assert.equal(summaries.length, before + 1);
    const route = blocked;
    assert.ok(route, 'the saved result is visible before the fresh summary returns');
    hold = false;
    blocked = undefined;
    await route.continue();
    await updating.waitFor({ state: 'hidden' });
  }
  await reopen(() => page.reload());
  await rejectRefresh();
  await page.getByRole('button', { name: 'Search', exact: true }).click();
  const search = page.getByRole('dialog', { name: 'Search' });
  await search.getByRole('combobox', { name: 'Search' }).fill('Runners');
  await search.getByRole('option', { name: 'Runners', exact: true }).click();
  await page.waitForURL('**/system/runners');
  await reopen(() => page.locator('[data-node-id="nav:spend"]').click());
  console.log('    /system/spend: one summary on entry, period and grouping; retained figures, saved reload and lazy configurations');
}
