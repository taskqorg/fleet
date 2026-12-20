import assert from 'node:assert/strict';
import type { Page } from 'playwright';
import type { Ops } from '../../contracts/generated/ops.ts';

const name = 'fixture-gitlab';
const checkedAt = Date.parse('2026-12-03T00:00:00Z');
const oauthURL = 'https://accounts.example.invalid/login?redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback';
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
  const local = '**/api/ops/local_agents';
  const refresh = '**/api/ops/local_agent_connect';
  const saves: Ops['connections_key_add']['request'][] = [];
  const refreshed: Ops['local_agent_connect']['request'][] = [];
  const drift = ['workshop', 'studio-mac'].map(machine => ({
    name: `fixture-${machine}`, machine, harness: 'codex', state: 'refresh' as const, connections: [], missing: ['fixture-service'],
  }));
  await page.route(status, route => route.fulfill({ json: accessReplacementStatus }));
  await page.route(local, route => route.fulfill({ json: { agents: drift.filter(agent => !refreshed.some(req => req.machine === agent.machine)) } }));
  await page.route(refresh, route => {
    const req: Ops['local_agent_connect']['request'] = route.request().postDataJSON();
    refreshed.push(req);
    return route.fulfill({ json: { ...req, name: `fixture-${req.machine}`, command: `fixture-refresh ${req.machine}`, connections: ['fixture-service'] } });
  });
  await page.route(add, route => {
    saves.push(route.request().postDataJSON());
    return route.fulfill({ status: 409, json: { message: 'Key already added', statusCode: 409 } });
  });
  try {
    await page.goto(origin + '/system/access');
    const needs = page.getByRole('region', { name: 'Needs you' });
    const button = needs.getByRole('button', { name: `Replace the key · ${name}` });
    await needs.getByText(replacement.stateText, { exact: true }).waitFor();
    const access = page.getByRole('article', { name: 'Access' });
    assert.ok(!(await access.innerText()).includes('0 not added'));
    const top = await access.evaluate(el => el.scrollTop);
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
    await page.waitForFunction(label => document.activeElement?.textContent === label, `Replace the key · ${name}`);
    assert.equal(await access.evaluate(el => el.scrollTop), top);

    await needs.getByText('Local agents ×2', { exact: true }).waitFor();
    assert.equal(await needs.getByRole('button', { name: 'Refresh local agents', exact: true }).count(), 1);
    await needs.getByRole('button', { name: 'Refresh local agents', exact: true }).click();
    await page.getByText('fixture-refresh workshop', { exact: true }).waitFor();
    await page.getByText('fixture-refresh studio-mac', { exact: true }).waitFor();
    assert.deepEqual(refreshed, [{ machine: 'workshop', harness: 'codex' }, { machine: 'studio-mac', harness: 'codex' }]);
    await needs.getByText('Local agents ×2', { exact: true }).waitFor({ state: 'detached' });
  } finally {
    await page.unroute(refresh);
    await page.unroute(local);
    await page.unroute(add);
    await page.unroute(status);
  }
}

export function accessSubscriptionFixture(at: number, state: 'idle' | 'waiting' | 'signed-in') {
  const verified = state === 'signed-in';
  const item = {
    id: 'account:fixture-login', group: 'subscription', name: 'Fixture subscription', provider: 'antigravity',
    kind: 'Google login', holder: 'owner@trial.test', state: verified ? 'works' : 'failing',
    stateText: verified ? 'Works on owner-mac, windows' : 'Needs attention on windows',
    limit: { text: 'week 42% left' }, usedBy: ['fixture-worker'],
    hosts: [
      { hostId: 'owner-mac', binding: 'mac-binding', readiness: 'ready', observedAt: at - 60_000, stateText: 'Verified' },
      { hostId: 'windows', binding: 'windows-binding', readiness: verified ? 'ready' : 'unavailable',
        observedAt: at, reason: verified ? undefined : 'auth-expired',
        stateText: verified ? 'Verified' : 'The provider’s OAuth session expired',
        login: state === 'idle' ? undefined : { state, startedAt: at + 1,
          ...(state === 'waiting' ? { url: oauthURL, needsCode: true } : {}) },
      },
    ],
  } satisfies Ops['access_status']['reply']['items'][number];
  return {
    checkedAt: at,
    counts: { works: verified ? 1 : 0, needYou: verified ? 0 : 1, notAdded: 0 },
    items: [item],
  } satisfies Ops['access_status']['reply'];
}

// Requirement: Antigravity sign-in opens at either trigger and sends its write-only code to the selected host.
// Risk: the strip jumps to the ledger, close loses focus, or a refresh reruns login or redirects its code.
export async function checkAccessSubscription(page: Page, origin: string) {
  const status = '**/api/ops/access_status';
  const onboard = '**/api/ops/access_onboard';
  const check = '**/api/ops/access_check';
  const at = Date.now();
  const viewport = page.viewportSize();
  const title = 'Sign in · Fixture subscription · windows';
  let state: Parameters<typeof accessSubscriptionFixture>[1] = 'idle';
  let startedAt = at;
  const starts: Ops['access_onboard']['request'][] = [];
  const submissions: Ops['access_onboard']['request'][] = [];
  const checks: Ops['access_check']['request'][] = [];
  await page.route(status, route => route.fulfill({ json: accessSubscriptionFixture(startedAt, state) }));
  await page.route(onboard, route => {
    const req: Ops['access_onboard']['request'] = route.request().postDataJSON();
    if (req.start) { starts.push(req); startedAt++; state = 'waiting'; }
    if (req.code) { submissions.push(req); state = 'signed-in'; }
    return route.fulfill({ json: { kind: 'login', steps: [], started: !!req.start } });
  });
  await page.route(check, route => {
    checks.push(route.request().postDataJSON());
    return route.fulfill({ json: { item: accessSubscriptionFixture(at, state).items[0], queued: true } });
  });
  try {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto(origin + '/system/access');
    const ledger = page.getByRole('region', { name: 'Accounts and keys' });
    const subscription = ledger.getByRole('row').filter({ has: page.getByRole('button', { name: 'Fixture subscription' }) });
    await subscription.getByText('Failing', { exact: true }).waitFor();
    assert.equal(await ledger.locator('thead th').count(), 4);
    const windows = subscription.getByRole('button', { name: 'windows · Expired · Fixture subscription', exact: true });
    const mac = subscription.getByRole('button', { name: 'owner-mac · Works · Fixture subscription', exact: true });
    assert.equal(await ledger.getByRole('rowheader').count(), 1);
    assert.ok(await windows.evaluate(el => el.getBoundingClientRect().height >= 44 && el.getBoundingClientRect().width >= 44));
    assert.ok(await mac.isVisible());
    assert.ok(await ledger.evaluate(el => el.scrollWidth <= el.clientWidth + 1));
    await windows.press('Enter');
    assert.equal(await windows.getAttribute('aria-expanded'), 'true');
    await ledger.getByRole('button', { name: 'Check windows' }).click();
    assert.deepEqual(checks, [{ id: 'account:fixture-login', hostId: 'windows' }]);
    assert.equal(starts.length, 0);

    const rowTrigger = ledger.getByRole('button', { name: 'Sign in on windows', exact: true });
    await rowTrigger.press('Enter');
    const rowLink = ledger.getByRole('link', { name: 'Provider sign-in', exact: true });
    await rowLink.waitFor();
    assert.ok(await rowLink.evaluate(el => el.closest('tr')?.previousElementSibling?.querySelector('th')?.textContent?.includes('Fixture subscription')));
    await ledger.getByRole('heading', { name: title }).waitFor();
    await ledger.getByRole('button', { name: 'Close', exact: true }).click();
    await rowLink.waitFor({ state: 'detached' });
    await page.waitForFunction(() => document.activeElement?.textContent === 'Sign in on windows');

    const needs = page.getByRole('region', { name: 'Needs you' });
    const trigger = needs.getByRole('button', { name: title, exact: true });
    await needs.getByText('The provider’s OAuth session expired', { exact: true }).waitFor();
    await trigger.press('Enter');
    const link = needs.getByRole('link', { name: 'Provider sign-in', exact: true });
    await link.waitFor();
    await needs.getByRole('heading', { name: title }).waitFor();
    assert.equal(await link.getAttribute('href'), oauthURL);
    await page.waitForFunction(() => {
      const link = document.activeElement;
      const bounds = link?.getBoundingClientRect();
      return link?.textContent === 'Provider sign-in' && bounds && bounds.top >= 0 && bounds.bottom <= innerHeight;
    });
    const start = { kind: 'login', accountId: 'fixture-login', hostId: 'windows', binding: 'windows-binding', start: true };
    assert.deepEqual(starts, [start, start]);

    await needs.getByRole('button', { name: 'Close', exact: true }).click();
    await link.waitFor({ state: 'detached' });
    await page.waitForFunction(label => document.activeElement?.textContent === label, title);
    await trigger.press('Enter');
    const code = needs.getByLabel('Authorization code', { exact: true });
    await code.waitFor();
    assert.equal(await code.getAttribute('type'), 'password');
    await code.fill('invented-synthetic-code');
    await needs.getByRole('button', { name: 'Submit code', exact: true }).click();
    await needs.getByText('Signed in and verified.').waitFor();
    assert.deepEqual(submissions, [{ kind: 'login', accountId: 'fixture-login', hostId: 'windows',
      binding: 'windows-binding', startedAt: startedAt + 1, code: 'invented-synthetic-code' }]);
    await needs.getByRole('button', { name: 'Close', exact: true }).click();
    await page.waitForFunction(() => document.activeElement?.getAttribute('aria-label') === 'windows · Works · Fixture subscription');
    await needs.waitFor({ state: 'detached' });
    assert.equal(new URL(page.url()).pathname, '/system/access');
    await subscription.getByText('Works', { exact: true }).waitFor();
    const checkButton = subscription.getByRole('button', { name: 'Check Fixture subscription', exact: true });
    assert.equal((await checkButton.textContent())?.trim(), '');
    assert.deepEqual(starts, [start, start, start]);
    assert.equal(checks.length, 1);
  } finally {
    if (viewport) await page.setViewportSize(viewport);
    await page.unroute(check);
    await page.unroute(onboard);
    await page.unroute(status);
  }
}

// Fleet selects the discovered binding for this unbound host. A missing slot on an
// executor without preparation support offers no write. Close restores the original action and scroll.
export async function checkAccountRunsOn(page: Page, origin: string) {
  const path = '/system/accounts/fixture-login';
  const hosts = '**/api/ops/account_hosts';
  const accounts = '**/api/ops/account_list';
  const status = '**/api/ops/access_status';
  const onboard = '**/api/ops/access_onboard';
  const viewport = page.viewportSize();
  const at = Date.now();
  const starts: Ops['access_onboard']['request'][] = [];
  const refreshed = Promise.withResolvers<void>();
  let checkLedger = false;
  const candidate = { inspector: null, lastSeenAt: at, platform: 'linux', connectivity: 'online',
    eligible: true, onboardingSupported: true, state: 'not-signed-in', readiness: 'unknown' } as const;
  await page.route(accounts, route => route.fulfill({ json: { catalogues: [], accounts: [{
    id: 'fixture-login', name: 'Fixture subscription', harness: 'antigravity', holder: 'owner@trial.test',
    intake: 'all', bindings: [],
  }] } }));
  await page.route(hosts, async route => {
    assert.deepEqual(route.request().postDataJSON(), { accountId: 'fixture-login' });
    const signedIn = starts.length > 0;
    if (signedIn) await refreshed.promise;
    return route.fulfill({ json: { hosts: [
      { ...candidate, id: 'windows', platform: 'win32', freeSlot: !signedIn, binding: 'windows-binding', reason: '',
        state: signedIn ? 'signed-in' : 'not-signed-in', readiness: signedIn ? 'ready' : 'unknown' },
      { ...candidate, id: 'linux-spare', freeSlot: false, reason: 'No free login slot on linux-spare yet' },
      { ...candidate, id: 'build-runner', eligible: false, state: 'excluded', freeSlot: false, reason: 'Disallowed for this account' },
    ] } });
  });
  await page.route(status, route => {
    const fixture = accessSubscriptionFixture(at, starts.length ? 'waiting' : 'idle');
    const paused = { ...fixture.items[0], id: 'account:fixture-linked', name: 'Fixture linked login',
      state: 'paused' as const, stateText: 'Paused with fixture-quota-subscription', pausedWith: 'fixture-quota-subscription' };
    const account = checkLedger ? {
      ...fixture.items[0],
      hosts: [
        { hostId: 'windows', binding: 'windows-binding', readiness: 'unknown', reason: 'auth-failed' },
        { hostId: 'linux-backup', binding: 'linux-binding', readiness: 'unavailable', reason: 'auth-failed' },
        { hostId: 'pds18-native', binding: '', readiness: 'unknown', reason: 'login-absent' },
      ],
    } : fixture.items[0];
    return route.fulfill({ json: { ...fixture, items: [account, paused] } });
  });
  await page.route(onboard, route => {
    starts.push(route.request().postDataJSON());
    return route.fulfill({ json: { kind: 'login', binding: 'windows-binding', steps: [], started: true } });
  });
  try {
    await page.setViewportSize({ width: 390, height: 844 });
    await page.goto(origin + path);
    const detail = page.getByRole('article', { name: 'Fixture subscription' });
    const open = detail.getByRole('button', { name: 'Sign in on windows', exact: true });
    const disabled = detail.getByRole('button', { name: 'Sign in on linux-spare', exact: true });
    await detail.getByText('No free login slot on linux-spare yet', { exact: true }).waitFor();
    await detail.getByText('Excluded', { exact: true }).waitFor();
    assert.ok(await disabled.isDisabled());
    await disabled.press('Enter');
    assert.equal(starts.length, 0);
    await open.scrollIntoViewIfNeeded();
    assert.ok(await open.evaluate(el => el.getBoundingClientRect().height >= 44));
    const top = await detail.evaluate(el => el.scrollTop);
    await open.press('Enter');
    const code = detail.getByLabel('Authorization code', { exact: true });
    await code.waitFor();
    const provider = detail.getByRole('link', { name: 'Provider sign-in', exact: true });
    await page.waitForFunction(() => document.activeElement?.textContent === 'Provider sign-in');
    await provider.press('Tab');
    await page.waitForFunction(() => document.activeElement?.getAttribute('name') === 'code');
    assert.equal(await code.getAttribute('type'), 'password');
    assert.ok(await code.evaluate(el => el.closest('.account-host-row')?.textContent?.includes('Sign in on windows')));
    assert.ok(await detail.evaluate(el => el.scrollWidth <= el.clientWidth + 1));
    assert.deepEqual(starts, [{ kind: 'login', accountId: 'fixture-login', hostId: 'windows', start: true }]);
    await detail.locator('.access-host-login').getByRole('button', { name: 'Close', exact: true }).click();
    await code.waitFor({ state: 'detached' });
    await page.waitForFunction(() => document.activeElement?.getAttribute('data-return-key') === 'account-sign-in:windows');
    assert.equal(await detail.evaluate(el => el.scrollTop), top);
    assert.equal(new URL(page.url()).pathname, path);

    assert.ok(await open.isDisabled(), 'Close must disable sign-in while the host refresh is pending');
    await open.press('Enter');
    assert.equal(starts.length, 1, 'a stale free slot must not restart an active login');
    refreshed.resolve();
    await detail.getByText('Signed in', { exact: true }).waitFor();
    await page.waitForFunction(() => document.activeElement?.classList.contains('account-host-row'));
    assert.equal(await detail.evaluate(el => el.scrollTop), top);

    checkLedger = true;
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto(origin + '/system/access');
    const failed = page.getByRole('button', { name: 'windows · Sign-in failed · Fixture subscription', exact: true });
    await failed.press('Enter');
    await page.getByRole('img', { name: 'Sign-in failed', exact: true }).waitFor();
    const needs = page.getByRole('region', { name: 'Needs you' });
    await needs.getByRole('button', { name: 'Sign in · Fixture subscription · linux-backup', exact: true }).waitFor();
    assert.equal(await needs.getByRole('button', { name: 'Sign in · Fixture subscription · windows', exact: true }).count(), 0);
    const unbound = page.getByRole('button', { name: 'pds18-native · Not signed in · Fixture subscription', exact: true });
    await unbound.press('Enter');
    const detailId = await unbound.getAttribute('aria-controls');
    assert.ok(detailId);
    const hostDetail = page.locator(`[id="${detailId}"]`);
    await hostDetail.getByRole('img', { name: 'Not signed in', exact: true }).waitFor();
    assert.equal(await hostDetail.getByRole('button').count(), 0, 'unbound hosts have no binding actions');
    const paused = page.getByRole('img', { name: 'Paused with fixture-quota-subscription', exact: true });
    await paused.waitFor();
    assert.ok(await paused.evaluate(el => {
      const cell = el.closest('td')!.getBoundingClientRect();
      return el.getBoundingClientRect().right <= cell.right;
    }), 'the paused badge must fit its state cell');

  } finally {
    refreshed.resolve();
    if (viewport) await page.setViewportSize(viewport);
    for (const route of [onboard, status, accounts, hosts]) await page.unroute(route);
  }
}
