import assert from 'node:assert/strict';
import type { Page } from 'playwright';
import type { Ops } from '../../contracts/generated/ops.ts';

const name = 'fixture-gitlab';
const checkedAt = Date.parse('2026-12-03T00:00:00Z');
const replacement = {
  id: `connection:${name}`, name, provider: 'gitlab', group: 'service', kind: 'key', keys: 1,
  state: 'failing', stateText: 'Key fixture-old disabled: provider answered HTTP 401',
  lastCheck: { at: checkedAt, ok: true, text: 'ok' },
  next: { action: 'add-key', label: 'Replace the key' },
  guide: { keyUrl: 'https://gitlab.example.invalid/-/user_settings/personal_access_tokens' },
} satisfies Ops['access_status']['reply']['items'][number];

export const accessReplacementStatus = {
  checkedAt,
  counts: { works: 12, needYou: 1, notAdded: 0 },
  items: [
    ...Array.from({ length: 12 }, (_, i) => ({
      ...replacement, id: `connection:fixture-service-${i}`, name: `fixture-service-${i}`,
      state: 'works' as const, stateText: 'Works', next: undefined,
    })),
    replacement,
  ],
} satisfies Ops['access_status']['reply'];

// Requirement: the row action takes the user to the bound password field. Risk: the offscreen picker opens
// without a GitLab option or sends the pasted key to another connection.
export async function checkAccessReplacement(page: Page, origin: string) {
  const status = '**/api/ops/access_status';
  const add = '**/api/ops/connections_key_add';
  const saves: Ops['connections_key_add']['request'][] = [];
  await page.route(status, route => route.fulfill({ json: accessReplacementStatus }));
  await page.route(add, route => {
    saves.push(route.request().postDataJSON());
    return route.fulfill({ status: 409, json: { message: 'Key already added', statusCode: 409 } });
  });
  try {
    await page.goto(origin + '/system/access');
    const button = page.getByRole('row').filter({ hasText: name }).getByRole('button', { name: 'Replace the key' });
    await button.click();
    const key = page.getByLabel('Key', { exact: true });
    await key.waitFor();
    assert.equal(await key.getAttribute('type'), 'password');
    assert.ok(await key.evaluate(el => {
      const bounds = el.getBoundingClientRect();
      return document.activeElement === el && bounds.top >= 0 && bounds.bottom <= innerHeight;
    }));
    assert.equal(new URL(page.url()).pathname, '/system/access');
    await key.fill('invented-test-key');
    await page.getByRole('button', { name: 'Add and check' }).click();
    await page.getByText('Key already added', { exact: true }).waitFor();
    assert.deepEqual(saves, [{ connection: name, value: 'invented-test-key' }]);
    assert.equal(await key.inputValue(), '');
    await page.getByRole('button', { name: 'Cancel', exact: true }).click();
    await key.waitFor({ state: 'detached' });
    assert.ok(await button.evaluate(el => document.activeElement === el));
  } finally {
    await page.unroute(add);
    await page.unroute(status);
  }
}

export function accessSubscriptionFixture(at: number, state: 'idle' | 'waiting' | 'signed-in') {
  const verified = state === 'signed-in';
  const item = {
    id: 'account:fixture-login', group: 'subscription', name: 'Fixture subscription', provider: 'claude',
    kind: 'Claude login', holder: 'owner@trial.test', state: verified ? 'works' : 'failing',
    stateText: verified ? 'Works on owner-mac, windows' : 'Needs attention on windows',
    limit: { text: 'week 42% left' }, usedBy: ['fixture-worker'],
    hosts: [
      { hostId: 'owner-mac', binding: 'mac-binding', readiness: 'ready', observedAt: at - 60_000, stateText: 'Verified' },
      { hostId: 'windows', binding: 'windows-binding', readiness: verified ? 'ready' : 'unavailable',
        observedAt: at, reason: verified ? undefined : 'auth-expired',
        stateText: verified ? 'Verified' : 'The provider’s OAuth session expired',
        login: state === 'idle' ? undefined : { state, startedAt: at + 1,
          ...(state === 'waiting' ? { url: 'https://provider.example.invalid/login', needsCode: true } : {}) },
      },
    ],
  } satisfies Ops['access_status']['reply']['items'][number];
  return {
    checkedAt: at,
    counts: { works: verified ? 1 : 0, needYou: verified ? 0 : 1, notAdded: 0 },
    items: [item],
  } satisfies Ops['access_status']['reply'];
}

// Requirement: the selected host owns the inline flow and the write-only authorization code.
// Risk: an Access refresh remounts the form, reruns login or redirects its code to another host.
export async function checkAccessSubscription(page: Page, origin: string) {
  const status = '**/api/ops/access_status';
  const onboard = '**/api/ops/access_onboard';
  const check = '**/api/ops/access_check';
  const at = Date.now();
  let state: Parameters<typeof accessSubscriptionFixture>[1] = 'idle';
  const starts: Ops['access_onboard']['request'][] = [];
  const submissions: Ops['access_onboard']['request'][] = [];
  const checks: Ops['access_check']['request'][] = [];
  await page.route(status, route => route.fulfill({ json: accessSubscriptionFixture(at, state) }));
  await page.route(onboard, route => {
    const req: Ops['access_onboard']['request'] = route.request().postDataJSON();
    if (req.start) { starts.push(req); state = 'waiting'; }
    if (req.code) { submissions.push(req); state = 'signed-in'; }
    return route.fulfill({ json: { kind: 'login', steps: [], started: !!req.start } });
  });
  await page.route(check, route => {
    checks.push(route.request().postDataJSON());
    return route.fulfill({ json: { item: accessSubscriptionFixture(at, state).items[0], queued: true } });
  });
  try {
    await page.goto(origin + '/system/access');
    const subscription = page.getByRole('row').filter({ has: page.getByRole('button', { name: 'Fixture subscription' }) });
    await subscription.getByText('Failing', { exact: true }).waitFor();
    await subscription.getByText('Needs attention on windows').waitFor();
    const windows = page.getByRole('row').filter({ has: page.getByRole('rowheader', { name: 'windows', exact: true }) });
    await windows.getByText('Expired', { exact: true }).waitFor();
    const mac = page.getByRole('row').filter({ has: page.getByRole('rowheader', { name: 'owner-mac', exact: true }) });
    await mac.getByText('Works', { exact: true }).waitFor();
    await windows.getByRole('button', { name: 'Check windows' }).click();
    assert.deepEqual(checks, [{ id: 'account:fixture-login', hostId: 'windows' }]);

    const trigger = windows.getByRole('button', { name: 'Sign in on windows', exact: true });
    await trigger.press('Enter');
    const link = page.getByRole('link', { name: 'Provider sign-in', exact: true });
    await link.waitFor();
    assert.equal(await link.evaluate(el => el.closest('tr')?.previousElementSibling?.querySelector('th')?.textContent), 'windows');
    await page.waitForFunction(() => {
      const link = document.activeElement;
      const bounds = link?.getBoundingClientRect();
      return link?.textContent === 'Provider sign-in' && bounds && bounds.top >= 0 && bounds.bottom <= innerHeight;
    });
    assert.deepEqual(starts, [{ kind: 'login', accountId: 'fixture-login', hostId: 'windows', binding: 'windows-binding', start: true }]);

    const code = page.getByLabel('Authorization code', { exact: true });
    assert.equal(await code.getAttribute('type'), 'password');
    await code.fill('invented-synthetic-code');
    await page.getByRole('button', { name: 'Submit code', exact: true }).click();
    await page.getByText('Signed in and verified.').waitFor();
    assert.deepEqual(submissions, [{ kind: 'login', accountId: 'fixture-login', hostId: 'windows',
      binding: 'windows-binding', startedAt: at + 1, code: 'invented-synthetic-code' }]);
    await page.getByRole('button', { name: 'Close', exact: true }).click();
    await link.waitFor({ state: 'detached' });
    assert.ok(await trigger.evaluate(el => document.activeElement === el));
    assert.equal(new URL(page.url()).pathname, '/system/access');
    await subscription.getByText('Works', { exact: true }).waitFor();
    assert.equal(starts.length, 1);
    assert.equal(checks.length, 1);
  } finally {
    await page.unroute(check);
    await page.unroute(onboard);
    await page.unroute(status);
  }
}
