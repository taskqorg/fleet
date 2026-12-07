// OR-6 and OR-23: live reads and age ticks must retain the visible controls and their positions.
import assert from 'node:assert/strict';
import type { Page } from 'playwright';
import type { Change, Ops } from '../../contracts/generated/ops.ts';
import { lit } from '../harness.ts';
import { OWNER, type seeder } from './seed.ts';
import { accessReplacementStatus, accessSubscriptionFixture } from './access.check.ts';

type Shift = PerformanceEntry & { value: number; hadRecentInput: boolean };
type ProbeResult = { cls: number; count: number; frames: number; drift: number; failures: string[] };
type ProbeWindow = Window & { fleetStability?: () => ProbeResult; fleetChanges?: Change[] };

/** Run in the page. Keep the actual nodes and sample frames to catch even a one-frame unfold. */
export function observeControlStability() {
  const positions = () => {
    const result = new Map<Element, DOMRect>();
    for (const element of document.querySelectorAll('button, a, input, [role=tab]')) {
      if (!element.checkVisibility({ visibilityProperty: true, opacityProperty: true })) continue;
      const rect = element.getBoundingClientRect();
      let top = Math.max(rect.top, 0), left = Math.max(rect.left, 0);
      let bottom = Math.min(rect.bottom, innerHeight), right = Math.min(rect.right, innerWidth);
      for (let parent = element.parentElement; parent && top < bottom && left < right; parent = parent.parentElement) {
        const css = getComputedStyle(parent);
        if (css.overflowX === 'visible' && css.overflowY === 'visible') continue;
        const clip = parent.getBoundingClientRect();
        if (css.overflowX !== 'visible') { left = Math.max(left, clip.left); right = Math.min(right, clip.right); }
        if (css.overflowY !== 'visible') { top = Math.max(top, clip.top); bottom = Math.min(bottom, clip.bottom); }
      }
      if (top < bottom && left < right) result.set(element, rect);
    }
    return result;
  };
  const baseline = positions();
  const failures = new Set<string>();
  const describe = (element: Element) => element.getAttribute('aria-label') || element.textContent?.trim().slice(0, 80) || element.tagName;
  let cls = 0, frames = 0, drift = 0, frame = 0;
  const readShifts = (entries: PerformanceEntry[]) => {
    for (const entry of entries as Shift[]) if (!entry.hadRecentInput) cls += entry.value;
  };
  const observer = new PerformanceObserver(list => readShifts(list.getEntries()));
  observer.observe({ type: 'layout-shift' });
  const sample = () => {
    frames++;
    const current = positions();
    for (const [element, first] of baseline) {
      const rect = current.get(element);
      if (!rect) {
        failures.add(`Lost control: ${describe(element)}`);
        continue;
      }
      const delta = Math.max(...(['x', 'y', 'width', 'height'] as const).map(key => Math.abs(first[key] - rect[key])));
      drift = Math.max(drift, delta);
      if (delta > 1) failures.add(`Moved control: ${describe(element)}`);
    }
    for (const element of current.keys()) if (!baseline.has(element)) failures.add(`New control: ${describe(element)}`);
    frame = requestAnimationFrame(sample);
  };
  frame = requestAnimationFrame(sample);
  (window as ProbeWindow).fleetStability = () => {
    cancelAnimationFrame(frame);
    readShifts(observer.takeRecords());
    observer.disconnect();
    return { cls, count: baseline.size, frames, drift, failures: [...failures] };
  };
}

export async function startStabilityProbe(page: Page) {
  await page.evaluate(async () => {
    await document.fonts.ready;
    await new Promise<void>(done => requestAnimationFrame(() => requestAnimationFrame(() => done())));
  });
  await page.evaluate(observeControlStability);
}

export async function assertStabilityProbe(page: Page, route: string) {
  const result = await page.evaluate(async () => {
    await new Promise<void>(done => requestAnimationFrame(() => requestAnimationFrame(() => done())));
    return (window as ProbeWindow).fleetStability!();
  });
  assert.ok(result.count && result.frames, `${route} collected no control frames`);
  assert.equal(result.cls, 0, `${route} layout shifts: ${JSON.stringify(result)}`);
  assert.deepEqual(result.failures, [], `${route} rect or identity changed: ${JSON.stringify(result)}`);
  console.log(`    ${route}: ${result.count} controls, ${result.frames} frames, CLS 0, max drift ${result.drift}px`);
}

export function seedStability(seed: ReturnType<typeof seeder>, at: number) {
  seed.put('session', { id: 'fixture-stability-session', projectId: 'fleet', actor: OWNER, title: 'Fixture stability session', createdAt: at });
  seed.execution({ id: 'fixture-stability-run', sessionId: 'fixture-stability-session', projectId: 'fleet', kind: 'agent_run', state: 'running', startedAt: at });
  const id = seed.task({ projectId: 'fleet', title: 'Fixture stability task' });
  seed.sql(`UPDATE task SET created_at=to_timestamp(${at / 1000}), state_at=to_timestamp(${at / 1000}) WHERE id=${lit(id)}`);
  seed.sql(`INSERT INTO board_message(id, project_id, scope_kind, scope_id, seq, author_member, kind, text)
    SELECT 'stability-board-' || n, 'fleet', 'task', ${lit(id)}, n, 'fixture', 'message', 'Fixture update'
    FROM generate_series(1, 9) n`);
  return id;
}

export function stabilityAccess(at: number, active: boolean, polls: number) {
  const status: Ops['access_status']['reply'] = accessSubscriptionFixture(at, active ? 'waiting' : 'idle');
  const checked = { ...accessReplacementStatus.items[0], lastCheck: { at, ok: true, text: 'ok' } };
  // A fresh status object with changed host evidence forces the live keyed item and host paths.
  status.items[0].hosts![1].observedAt = at - polls;
  status.items.push(checked);
  status.counts.works += 1;
  return status;
}

export async function checkAppStability(page: Page, origin: string, seed: ReturnType<typeof seeder>, taskId: string, at: number) {
  const opURL = (op: string) => `**/api/ops/${op}`;
  const nextRead = (op: string) => page.waitForResponse(response => response.url().endsWith(`/api/ops/${op}`) && response.ok());
  const age = (value: string) => page.locator(`time.chip-age[datetime="${new Date(at).toISOString()}"]`).filter({ hasText: new RegExp(`^${value}$`) }).first();
  const setAge = async (seconds: number, label: string) => {
    await page.clock.setFixedTime(at + seconds * 1000);
    await age(label).waitFor();
  };
  await page.addInitScript(() => {
    (window as ProbeWindow).fleetChanges = [];
    const OpenEventSource = window.EventSource;
    window.EventSource = class extends OpenEventSource {
      constructor(url: string | URL, options?: EventSourceInit) {
        super(url, options);
        this.addEventListener('message', event => (window as ProbeWindow).fleetChanges!.push(JSON.parse(event.data)));
      }
    };
  });
  const open = async (path: string) => {
    await page.clock.setFixedTime(at + 4000);
    await Promise.all([
      page.waitForResponse(response => new URL(response.url()).pathname === '/api/stream' && response.ok()),
      page.goto(origin + path),
    ]);
  };

  await open('/');
  await page.locator('[data-ui=home] [data-ui=session-card]').first().waitFor();
  await age('now').waitFor();
  await startStabilityProbe(page);
  const homeRead = nextRead('home_view');
  seed.sql(`UPDATE task SET priority='urgent' WHERE id=${lit(taskId)}`);
  await setAge(10, '10s');
  await (await homeRead).finished();
  await setAge(60, '1m');
  await assertStabilityProbe(page, '/');

  await open('/tasks?group=none');
  const row = page.locator('.row-link').filter({ hasText: 'Fixture stability task' }).first();
  await row.waitFor();
  await age('now').waitFor();
  await startStabilityProbe(page);
  const membership = nextRead('list_membership');
  seed.sql(`UPDATE task SET expected_outcome='The same list row with revised task details' WHERE id=${lit(taskId)}`);
  await setAge(10, '10s');
  await (await membership).finished();
  await setAge(60, '1m');
  await assertStabilityProbe(page, '/tasks age ticks and live read');

  await row.hover();
  await page.mouse.down();
  const added = 'Fixture live insertion';
  try {
    await startStabilityProbe(page);
    seed.put('session', { id: 'fixture-stability-session', projectId: 'fleet', actor: OWNER, title: 'Fixture stability session', createdAt: at });
  seed.execution({ id: 'fixture-stability-run', sessionId: 'fixture-stability-session', projectId: 'fleet', kind: 'agent_run', state: 'running', startedAt: at });
  const id = seed.task({ projectId: 'fleet', title: added });
    await page.waitForFunction(id => (window as ProbeWindow).fleetChanges!.some(change => change.id === id), id);
    await assertStabilityProbe(page, '/tasks pointer held across insertion');
    assert.equal(await page.getByText(added, { exact: true }).count(), 0);
  } finally {
    await page.mouse.move(0, 0);
    await page.mouse.up();
  }
  await page.getByText(added, { exact: true }).waitFor();

  // A count on an overflowed tab must never unfold it into the bar, even for one frame.
  await row.click();
  await page.setViewportSize({ width: 320, height: 844 });
  const tabs = page.getByRole('tablist', { name: 'Task views' });
  await tabs.waitFor();
  const more = page.locator('[data-ui=tab-bar] .tab-more').filter({ hasText: 'More' });
  await more.waitFor();
  await page.mouse.move(0, 0);
  await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
  await startStabilityProbe(page);
  const board = nextRead('work_board_get');
  const post = await fetch(origin + '/api/ops/board_post', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ projectId: 'fleet', scopeKind: 'task', scopeId: taskId, authorMember: 'fixture', text: 'Tenth update', wake: false }),
  });
  assert.ok(post.ok, `Board fixture update failed with HTTP ${post.status}`);
  await (await board).finished();
  await assertStabilityProbe(page, '/tasks overflowed tab count');
  await more.click();
  await page.getByRole('menuitem', { name: /Swarm\s*10/ }).waitFor();
  await page.setViewportSize({ width: 1440, height: 900 });

  let active = false, polls = 0;
  await page.route(opURL('access_status'), route => route.fulfill({ json: stabilityAccess(at, active, polls++) }));
  await page.route(opURL('access_onboard'), route => {
    active = true;
    return route.fulfill({ json: { kind: 'login', steps: [], started: true } });
  });
  try {
    await open('/system/access');
    await age('now').waitFor();
    await page.getByRole('button', { name: 'Sign in · Fixture subscription · windows', exact: true }).click();
    await page.getByRole('link', { name: 'Provider sign-in', exact: true }).waitFor();
    await page.getByLabel('Authorization code', { exact: true }).waitFor();
    await page.mouse.move(0, 0);
    await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
    await startStabilityProbe(page);
    for (const [seconds, label] of [[10, '10s'], [60, '1m']] as const) {
      const poll = nextRead('access_status');
      await setAge(seconds, label);
      await (await poll).finished();
    }
    // One more 3-second poll catches repeat reads after both age changes.
    await (await nextRead('access_status')).finished();
    await assertStabilityProbe(page, '/system/access active LoginFlow');
  } finally {
    await page.unroute(opURL('access_onboard'));
    await page.unroute(opURL('access_status'));
  }
}
