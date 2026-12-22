// Run from a checkout of the candidate head, copied to tests/ui-captures/ (any directory beside tests/): node capture.ts <out>

// Captures of the real /live route (built app, local coordinator on a private PostgreSQL) for T-FLT-1233.
// work_stalls_view and hosts_list are answered with synthetic replies through Playwright routes; every other read is the
// coordinator's own. Writes PNGs and measurements.json to the output directory given as the first argument.
import { mkdirSync, writeFileSync } from 'node:fs';
import { chromium, type Page, type Route } from 'playwright';
import { checkServer } from '../tests/ui/seed.ts';

const out = process.argv[2];
mkdirSync(out, { recursive: true });
const { origin, seed, close } = await checkServer();
const MIN = 60_000, HOUR = 60 * MIN;
const now = Date.now();
const titles = [
  'Design verifier: host renderer backend, no VM and no container',
  'Rebase recovery refuses a task\u2019s own PR when the publication record is missing',
  'Cross-project task dependencies',
  'Failed review on a draft deadlocks recovery',
  'Board: daily owner digest of decisions taken in the owner\u2019s name',
  'Answer the owner question about the Spend period',
  'Choose the default chart window',
  'Waiting for merge permission on the forge',
  'Import job left no activity',
  'Ordinary work: Live intake copy',
  'Ordinary work: host band copy',
];
const ids = titles.map(title => seed.task({ title, state: 'in_progress' }));
const codes = seed.rows(`SELECT id, code FROM task WHERE id IN (${ids.map(i => `'${i}'`).join(',')})`) as { id: string; code: string }[];
const codeOf = new Map(codes.map(r => [r.id, r.code]));
const refusal = 'No host assigned · Eligible hosts are overloaded · Host refusals: owner-mac: owner-mac is overloaded (load 13.4 on 8 cores) · windows: windows is overloaded (free disk 92.1 GB (4.6%)) · pds18-native: no claude subscription of the project\u2019s account is bound to pds18-native';
const stall = (i: number, cause: string, kind: string, reason: string, age: number) =>
  ({ taskId: ids[i], code: codeOf.get(ids[i]), title: titles[i], reason, since: now - age, kind, cause });
const allStalls = [
  stall(0, 'start_refused', 'preparing', refusal, 2 * HOUR),
  stall(1, 'start_refused', 'preparing', refusal, 72 * MIN),
  stall(2, 'start_refused', 'preparing', refusal, 66 * MIN),
  stall(3, 'start_refused', 'preparing', refusal, 61 * MIN),
  stall(4, 'start_refused', 'preparing', refusal, 40 * MIN),
  stall(5, 'question', 'question', 'Answer overdue', 3 * HOUR),
  stall(6, 'question', 'question', 'Answer overdue', 50 * MIN),
  stall(7, 'start_permission', 'preparing', 'No host assigned · Waiting for permission to start', 30 * MIN),
  stall(8, 'idle', 'idle', 'No recent activity', 5 * HOUR),
];
const host = (id: string, name: string, platform: string, running: number, slotLimit: number, problems: unknown[] = []) => ({
  id, configured: true, intake: 'in', executes: true, platform, lastSeenAt: Date.now() - 3_000, capabilities: [], problems,
  runningByHarness: { claude: running }, running, slots: null, queued: 0, stores: 'ok', version: '1.261222.1', autoUpdate: null, update: null,
  slotLimit, harnessVersions: [{ harness: 'claude', version: '2.5.0' }],
  load: { at: Date.now() - 3_000, load1: 2.2, cpus: 8, memFree: 30e9, memTotal: 64e9, diskFree: 400e9, diskTotal: 2e12 },
  name,
});
const refuses = (detail: string) => ({ kind: 'refuses_starts', route: '', status: 0, location: null, detail });

let mode: 'groups' | 'zero' | 'fail' | 'gone' = 'groups';
let ageShift = 0;
async function stalls(route: Route) {
  if (mode === 'fail') return route.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ error: 'unavailable' }) });
  const rows = mode === 'zero' ? [] : mode === 'gone' ? allStalls.filter(s => s.taskId !== ids[0]) : allStalls;
  return route.fulfill({ contentType: 'application/json', body: JSON.stringify({ stalls: rows.map(s => ({ ...s, since: s.since - ageShift })), recovery: [] }) });
}
async function hosts(route: Route) {
  const hostsNow = mode === 'zero'
    ? [host('owner-mac', 'Owner Mac', 'darwin', 2, 8), host('windows', 'Windows', 'win32', 0, 8), host('pds18-native', 'PDS-18', 'linux', 1, 6)]
    : [host('owner-mac', 'Owner Mac', 'darwin', 2, 8, [refuses('owner-mac is overloaded (load 13.4 on 8 cores)')]),
       host('windows', 'Windows', 'win32', 0, 8, [refuses('windows is overloaded (free disk 92.1 GB (4.6%))')]),
       host('pds18-native', 'PDS-18', 'linux', 1, 6)];
  return route.fulfill({ contentType: 'application/json', body: JSON.stringify({ staleAfterMs: 60_000, offlineRunAfterMs: 600_000, serverNow: Date.now(), hosts: hostsNow }) });
}

const measures: Record<string, unknown> = {};
const browser = await chromium.launch();
async function open(o: { width: number; height: number; scale?: number; dark?: boolean; route?: string }) {
  const context = await browser.newContext({ viewport: { width: o.width, height: o.height }, deviceScaleFactor: o.scale ?? 1, colorScheme: o.dark ? 'dark' : 'light' });
  const page = await context.newPage();
  await page.route('**/api/ops/work_stalls_view', stalls);
  await page.route('**/api/ops/hosts_list', hosts);
  await page.goto(origin + (o.route ?? '/live'));
  await page.getByRole('region', { name: 'In work' }).waitFor({ timeout: 20_000 }).catch(() => {});
  await page.waitForTimeout(2_500);
  return page;
}
const shot = (page: Page, name: string) => page.screenshot({ path: `${out}/${name}.png`, fullPage: true });
const chartTops = (page: Page) => page.evaluate(() => [...document.querySelectorAll('.li-card')].map(c => Math.round(c.getBoundingClientRect().top)));

try {
  for (const dark of [false, true]) {
    mode = 'groups';
    const page = await open({ width: 1440, height: 1000, dark });
    await shot(page, `live-1440-${dark ? 'dark' : 'light'}`);
    if (!dark) {
      measures.pill = await page.locator('.live-bar').innerText();
      measures.groups = await page.locator('.stall-group').evaluateAll(gs => gs.map(g => (g as HTMLElement).innerText.split('\n').slice(0, 3).join(' | ')));
      measures.intake = await page.locator('.live-machine-state').allInnerTexts();
      measures.hostBands = await page.locator('.live-hosts').innerText().then(t => t.split('\n').filter(l => /Refuses|refuses/.test(l)));
      // No movement during a live update: positions of the charts and the stall rows before and after a reread with new ages.
      const before = { charts: await chartTops(page), rows: await page.locator('.stall-group li').evaluateAll(ls => ls.map(l => Math.round(l.getBoundingClientRect().top))) };
      ageShift = 5 * MIN;
      await page.evaluate(() => window.dispatchEvent(new Event('focus')));
      await page.locator('.stall-groups').evaluate(() => {});
      await page.reload();
      await page.waitForTimeout(2_500);
      const after = { charts: await chartTops(page), rows: await page.locator('.stall-group li').evaluateAll(ls => ls.map(l => Math.round(l.getBoundingClientRect().top))) };
      measures.liveUpdate = { before, after, moved: JSON.stringify(before) !== JSON.stringify(after) };
      ageShift = 0;
      // F5: a failed stall read must not move the charts.
      const groupsTops = await chartTops(page);
      mode = 'fail';
      await page.reload();
      await page.waitForTimeout(3_000);
      const failTops = await chartTops(page);
      measures.failedReadCharts = { groups: groupsTops, failed: failTops, moved: JSON.stringify(groupsTops) !== JSON.stringify(failTops) };
      mode = 'zero';
      await page.reload();
      await page.waitForTimeout(3_000);
      const zeroTops = await chartTops(page);
      measures.zeroCharts = { zero: zeroTops, moved: JSON.stringify(groupsTops) !== JSON.stringify(zeroTops) };
    }
    await page.context().close();
  }
  mode = 'groups';
  {
    const page = await open({ width: 1176, height: 900 });
    measures.nav1176 = await page.evaluate(() => !!document.querySelector('nav') && getComputedStyle(document.querySelector('nav')!).display !== 'none');
    await shot(page, 'live-1176-nav-open');
    await page.context().close();
  }
  {
    const page = await open({ width: 390, height: 844, scale: 2 });
    await shot(page, 'live-390');
    await page.context().close();
  }
  // Browser zoom emulated: the CSS viewport shrinks by the zoom factor and device pixels grow by it (headless Chromium has no page zoom).
  for (const zoom of [1.25, 2]) {
    const page = await open({ width: Math.round(1440 / zoom), height: Math.round(900 / zoom), scale: zoom });
    await shot(page, `live-zoom-${zoom * 100}`);
    await page.context().close();
  }
  {
    const page = await open({ width: 1920, height: 1080, dark: true, route: '/live?wall' });
    await shot(page, 'live-wall');
    measures.wall = await page.locator('.stall-groups').innerText().catch(e => String(e));
    await page.context().close();
  }
  for (const m of ['zero', 'fail'] as const) {
    mode = m;
    const page = await open({ width: 1440, height: 1000 });
    await shot(page, m === 'zero' ? 'live-zero-stalls' : 'live-stall-read-failed');
    measures[m + 'Pill'] = await page.locator('.live-bar').innerText();
    await page.context().close();
  }
  // Focus and scroll return after opening a stalled task: the stalled row, then the same task once it became ordinary work.
  for (const becomes of ['stalled', 'ordinary', 'completed-read-failed'] as const) {
    mode = 'groups';
    const page = await open({ width: 1440, height: 700 });
    const row = page.locator('.stall-group li').filter({ hasText: titles[0] }).first();
    await row.scrollIntoViewIfNeeded();
    await page.mouse.wheel(0, 200);
    await page.waitForTimeout(500);
    const top = await row.evaluate(r => Math.round(r.getBoundingClientRect().top));
    measures['scrollers_' + becomes] = await page.evaluate(() => [...document.querySelectorAll<HTMLElement>('*')].filter(e => e.scrollHeight > e.clientHeight + 4 && /auto|scroll/.test(getComputedStyle(e).overflowY)).map(e => [e.tagName, e.className, e.scrollTop, e.scrollHeight - e.clientHeight]));
    measures['before_' + becomes] = await page.evaluate(() => { const sc = document.querySelector<HTMLElement>('.shell-main'); return sc ? [sc.scrollTop, Math.round(sc.getBoundingClientRect().top)] : null; });
    await row.locator('a, button').first().click();
    await page.waitForTimeout(1_500);
    if (becomes === 'ordinary') {
      // The stall clears while the task is open: a real change on the task makes Live reread its stalls.
      mode = 'gone';
      await page.evaluate(id => fetch('/api/ops/task_update', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ taskId: id, priority: 'urgent' }) }).then(r => r.status), ids[0]);
      await page.waitForTimeout(2_000);
    }
    if (becomes === 'completed-read-failed') {
      // The task completes while open and the stall read then fails: the In work link takes focus.
      mode = 'fail';
      seed.sql(`UPDATE task SET state='completed' WHERE id='${ids[0]}'`);
      await page.evaluate(id => fetch('/api/ops/task_update', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ taskId: id, priority: 'normal' }) }).then(r => r.status), ids[0]);
      await page.waitForTimeout(2_000);
    }
    await page.goBack();
    const trace: unknown[] = [];
    for (let i = 0; i < 12; i++) {
      await page.waitForTimeout(250);
      trace.push(await page.evaluate(t => { const li = [...document.querySelectorAll('li')].find(l => l.textContent?.includes(t)); const a = document.activeElement as HTMLElement | null;
        const anchors = [...document.querySelectorAll<HTMLElement>('[data-stall-return]')].filter(n => n.textContent?.includes(t)).map(n => [n.tagName, n.dataset.stallReturn, Math.round(n.getBoundingClientRect().top), n.querySelector('button') ? Math.round(n.querySelector('button')!.getBoundingClientRect().top) : null]);
        const sc = document.querySelector<HTMLElement>('.shell-main');
        return [li ? Math.round(li.getBoundingClientRect().top) : null, !!li?.closest('.stall-group'), a?.closest('li') === li, a?.tagName, Math.round(a?.getBoundingClientRect().top ?? -1), anchors, sc ? [sc.scrollTop, Math.round(sc.getBoundingClientRect().top), history.state?.stallReturn] : null]; }, titles[0]));
    }
    measures['trace_' + becomes] = trace;
    const focused = await page.evaluate(() => { const a = document.activeElement as HTMLElement | null; if (a?.closest('[aria-label="In work"] .live-h, [aria-label="In work"] h2')) return 'In work link: ' + a.innerText; return a ? (a.closest('li')?.innerText ?? a.innerText ?? a.tagName).replace(/\s+/g, ' ').slice(0, 120) : null; });
    const inGroup = await page.evaluate(() => !!document.activeElement?.closest('.stall-group'));
    const target = page.locator('li').filter({ hasText: titles[0] }).first();
    const after = await page.evaluate(() => { const a = document.activeElement as HTMLElement | null; return a ? Math.round((a.closest('li') ?? a).getBoundingClientRect().top) : null; });
    const scroll = await page.evaluate(() => { const el = [...document.querySelectorAll<HTMLElement>('*')].find(e => e.scrollHeight > e.clientHeight + 4 && /auto|scroll/.test(getComputedStyle(e).overflowY)); return el ? { top: Math.round(el.scrollTop), max: el.scrollHeight - el.clientHeight } : null; });
    measures['return_' + becomes] = { topBefore: top, topAfter: after, scroll, focused, stillStalled: inGroup, url: page.url() };
    await shot(page, `live-return-${becomes}`);
    await page.context().close();
  }
} finally {
  writeFileSync(`${out}/measurements.json`, JSON.stringify(measures, null, 2));
  await browser.close();
  await close();
}
