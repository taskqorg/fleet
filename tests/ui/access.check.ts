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
