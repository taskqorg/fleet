// T-FLT-1233 (pages/live.md, Task and host diagnostics): normal Live restores focus and scroll after a stalled task opens,
// also when the task left its stall group for ordinary work meanwhile (the page keeps its height, the row moves), and
// focuses the In work link when the task completed and the stall read then fails with no stall data kept.
// Run against the built app and coordinator, like live-host-offline.check.ts. work_stalls_view is answered through a
// route so the stall can clear while the task is open; every other read is the coordinator's own.
import assert from 'node:assert/strict';
import { chromium, type Page } from 'playwright';
import { lit } from '../harness.ts';
import { checkServer } from './seed.ts';

const { origin, seed, close } = await checkServer();
const HOUR = 3_600_000;
// Five refused starts, two overdue answers, a permission gate and an idle task lead In work; two ordinary tasks follow.
// Opening the first refused start queues it: once its stall clears it sorts after the ordinary tasks in progress, and
// the late task reread moves its row without changing the page's height.
const titles = ['Return start one', 'Return start two', 'Return start three', 'Return start four', 'Return start five',
  'Return answer one', 'Return answer two', 'Return permission', 'Return idle', 'Ordinary work one', 'Ordinary work two'];
const ids = titles.map(title => seed.task({ title, state: 'in_progress' }));
const codes = new Map((seed.rows(`SELECT id, code FROM task WHERE id IN (${ids.map(lit).join(',')})`) as { id: string; code: string }[]).map(r => [r.id, r.code]));
const refusal = 'No host assigned · Eligible hosts are overloaded · Host refusals: mac: overloaded · windows: low disk';
const MIN = HOUR / 60;
const stall = (i: number, cause: string, kind: string, reason: string, age: number) =>
  ({ taskId: ids[i], code: codes.get(ids[i]), title: titles[i], reason, since: Date.now() - age, kind, cause });
const stalls = [
  stall(0, 'start_refused', 'preparing', refusal, 2 * HOUR), stall(1, 'start_refused', 'preparing', refusal, 72 * MIN),
  stall(2, 'start_refused', 'preparing', refusal, 66 * MIN), stall(3, 'start_refused', 'preparing', refusal, 61 * MIN),
  stall(4, 'start_refused', 'preparing', refusal, 40 * MIN), stall(5, 'question', 'question', 'Answer overdue', 3 * HOUR),
  stall(6, 'question', 'question', 'Answer overdue', 50 * MIN),
  stall(7, 'start_permission', 'preparing', 'No host assigned · Waiting for permission to start', 30 * MIN),
  stall(8, 'idle', 'idle', 'No recent activity', 5 * HOUR),
];
let read: 'all' | 'cleared' | 'failed' = 'all';

const browser = await chromium.launch();
async function openAndReturn(change: (page: Page) => Promise<void>) {
  read = 'all';
  const page = await browser.newPage({ viewport: { width: 1440, height: 700 } });
  await page.route('**/api/ops/work_stalls_view', route => read === 'failed'
    ? route.fulfill({ status: 503, contentType: 'application/json', body: '{"error":"unavailable"}' })
    : route.fulfill({ contentType: 'application/json', body: JSON.stringify({ stalls: stalls.filter(row => read === 'all' || row.taskId !== ids[0]), recovery: [] }) }));
  // Three hosts, two of them refusing starts, give the right column its usual height.
  const host = (id: string, running: number, refuses: string | null) => ({ id, configured: true, intake: 'in', executes: true, platform: 'linux',
    lastSeenAt: Date.now() - 3_000, capabilities: [], problems: refuses ? [{ kind: 'refuses_starts', route: '', status: 0, location: null, detail: refuses }] : [],
    runningByHarness: { claude: running }, running, slots: null, queued: 0, stores: 'ok', version: '1', autoUpdate: null, update: null, slotLimit: 8 });
  await page.route('**/api/ops/hosts_list', route => route.fulfill({ contentType: 'application/json', body: JSON.stringify({ staleAfterMs: 60_000, serverNow: Date.now(),
    hosts: [host('owner-mac', 2, 'overloaded'), host('windows', 0, 'low disk'), host('pds18-native', 1, null)] }) }));
  await page.goto(origin + '/live');
  const row = page.locator('.stall-group li').filter({ hasText: titles[0] });
  await row.waitFor({ timeout: 20_000 });
  // The charts and figures settle before the row is opened: its position holds for a second.
  for (let last = NaN, held = 0; held < 4;) {
    await page.waitForTimeout(250);
    const top = await row.evaluate(r => r.getBoundingClientRect().top);
    held = top === last ? held + 1 : 0;
    last = top;
  }
  const before = await row.evaluate(r => r.getBoundingClientRect().top);
  await row.getByRole('button').first().click();
  await page.waitForURL(/\/tasks\//);
  await change(page);
  await page.goBack();
  await page.waitForTimeout(3_000);
  const after = await page.evaluate(t => {
    const focused = document.activeElement as HTMLElement | null;
    const li = focused?.closest('li');
    const pane = document.activeElement?.closest<HTMLElement>('.shell-main');
    return { scroll: pane ? [pane.scrollTop, pane.scrollHeight - pane.clientHeight] : null, top: li?.getBoundingClientRect().top ?? null, text: li?.textContent ?? focused?.textContent ?? '', stalled: !!focused?.closest('.stall-group'),
      inWorkLink: !!focused?.closest('[aria-label="In work"]') && !li, mine: !!li?.textContent?.includes(t) };
  }, titles[0]);
  await page.close();
  return { before, after };
}
// A real change on the task (a raised priority requeues it) makes Live reread its stalls and tasks while it is open.
const touch = (page: Page, priority: string) => page.evaluate(([id, p]) =>
  fetch('/api/ops/task_update', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ taskId: id, priority: p }) }).then(r => r.status), [ids[0], priority]);

try {
  const same = await openAndReturn(async () => {});
  assert.ok(same.after.mine && same.after.stalled, `the stalled row takes focus again: ${JSON.stringify(same.after)}`);
  assert.ok(Math.abs(same.after.top! - same.before) <= 1, `the stalled row keeps its position: ${same.before} -> ${same.after.top}`);
  console.log('ok stalled row: focus and position return');

  const ordinary = await openAndReturn(async page => { read = 'cleared'; await touch(page, 'urgent'); await page.waitForTimeout(2_000); });
  assert.ok(ordinary.after.mine && !ordinary.after.stalled, `the task, now ordinary work, takes focus: ${JSON.stringify(ordinary.after)}`);
  assert.ok(Math.abs(ordinary.after.top! - ordinary.before) <= 1, `the row that became ordinary work keeps its position: ${ordinary.before} -> ${JSON.stringify(ordinary.after)}`);
  console.log('ok stall cleared meanwhile: the ordinary row takes focus at the same position');

  const failed = await openAndReturn(async page => {
    read = 'failed';
    seed.sql(`UPDATE task SET state='completed' WHERE id=${lit(ids[0])}`);
    await touch(page, 'normal');
    // A reload of the task page drops Live's kept reads: Live comes back with no stall data, only the failed read.
    await page.reload();
    await page.waitForTimeout(1_000);
  });
  assert.ok(failed.after.inWorkLink, `a completed task with a failed stall read returns focus to the In work link: ${JSON.stringify(failed.after)}`);
  console.log('ok completed meanwhile, stall read failed: the In work link takes focus');
} finally {
  await browser.close();
  await close();
}
