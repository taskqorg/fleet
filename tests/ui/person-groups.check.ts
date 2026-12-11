import assert from 'node:assert/strict';
import type { Page } from 'playwright';

// Requirement: the People workspace manages a group through its whole lifecycle.
// Risk: the actions address a different group or person, or leave stale access in the page.
export async function checkPersonGroups(page: Page, origin: string) {
  await page.goto(origin + '/system/people');
  await page.getByRole('tab', { name: 'Groups', exact: true }).click();
  const groups = page.locator('[data-ui=person-groups]');
  const newGroup = groups.getByRole('button', { name: 'New group', exact: true });
  await newGroup.click();
  await groups.getByLabel('Group name').fill('Fixture group');
  await groups.getByRole('button', { name: 'Create group', exact: true }).click();
  await groups.getByRole('heading', { name: 'Fixture group', exact: true }).waitFor();

  const rename = groups.getByRole('button', { name: 'Rename group', exact: true });
  const scroll = await groups.evaluate(el => el.closest('.detail')?.scrollTop ?? 0);
  await rename.click();
  assert.ok(await groups.getByLabel('Group name').evaluate(el => el === document.activeElement));
  await groups.getByRole('button', { name: 'Cancel', exact: true }).click();
  await page.waitForFunction(() => document.activeElement?.getAttribute('aria-label') === 'Rename group');
  assert.equal(await groups.evaluate(el => el.closest('.detail')?.scrollTop ?? 0), scroll);
  await rename.click();
  await groups.getByLabel('Group name').fill('Renamed fixture group');
  await groups.getByRole('button', { name: 'Save name', exact: true }).click();
  await groups.getByRole('heading', { name: 'Renamed fixture group', exact: true }).waitFor();

  await groups.getByRole('button', { name: 'Add member', exact: true }).click();
  await groups.getByRole('button', { name: /^Choose a person:/ }).click();
  await page.getByRole('menuitemradio', { name: /Outsider · outsider@trial.test/ }).click();
  await groups.getByRole('button', { name: 'Add to group', exact: true }).click();
  await groups.getByText('outsider@trial.test', { exact: true }).waitFor();
  await groups.getByRole('button', { name: 'Remove Outsider', exact: true }).click();
  await groups.getByRole('button', { name: 'Remove member', exact: true }).click();
  await groups.getByText('outsider@trial.test', { exact: true }).waitFor({ state: 'detached' });
  await groups.getByRole('button', { name: 'Group history', exact: true }).click();
  await groups.getByText('Removed outsider@trial.test', { exact: true }).waitFor();

  await groups.getByRole('button', { name: 'Delete group', exact: true }).click();
  await groups.getByRole('button', { name: 'Delete group', exact: true }).click();
  await groups.getByRole('heading', { name: 'Renamed fixture group', exact: true }).waitFor({ state: 'detached' });

  // A live refresh during editing must not turn another owner's addition into a removal.
  const request = async (name: string, data: object) => {
    const reply = await page.request.post(origin + '/api/ops/' + name, { data });
    assert.equal(reply.status(), 200, name);
    return reply.json();
  };
  const concurrent = await request('person_group_change', { action: 'create', name: 'Concurrent fixture group' });
  const projectId = 'hello-world';
  try {
    await page.goto(origin + '/projects/hello-world/setup');
    await page.getByRole('button', { name: 'Edit project membership', exact: true }).click();
    await request('project_person_groups_change', { projectId, add: [concurrent.id] });
    const membership = page.locator('[data-ui=detail-section]').filter({ hasText: 'Project membership' });
    await membership.locator('.kv-row').getByText('Concurrent fixture group', { exact: true }).waitFor();
    await page.getByRole('button', { name: 'Save membership', exact: true }).click();
    await page.getByRole('button', { name: 'Save membership', exact: true }).waitFor({ state: 'detached' });
    const current = await request('project_person_groups', { projectId });
    assert.ok(current.groups.some((group: { id: string }) => group.id === concurrent.id));
  } finally {
    await request('project_person_groups_change', { projectId, remove: [concurrent.id] });
    await request('person_group_change', { action: 'delete', group: concurrent.id });
  }

}
