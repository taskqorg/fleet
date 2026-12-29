// Browser smoke of the built app (pnpm run app:bundle first) on the real coordinator (tests/harness.ts): it opens, keeps
// typed text and focus through a live update, starts from the shell worker and takes a new release from the network.
// Live's failed figure counts a failed agent run and not a readiness check that reported a gap, and only a task with an
// open question that waits for a person says "Waiting for you", also without an addressee or after its delivery.
// Just now names a failed call's or run's stored reason in words.
// CI runs it on every change. Run: node tests/ui/app.check.ts
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import { lit } from '../harness.ts';
import { checkServer, OWNER } from './seed.ts';

process.on('SIGTERM', () => process.exit(143)); // run the fixture's exit handlers on the CI deadline
const { origin, seed, close } = await checkServer();
try {
  const session = 'fixture-smoke-session';
  seed.put('session', { id: session, projectId: 'fleet', actor: OWNER, title: 'Fixture before', createdAt: Date.now() });
  // Both runs as production stores them: the readiness host job has no session and no start, only its end and cause.
  seed.execution({ id: 'fixture-failed-run', kind: 'agent_run', state: 'failed', hostId: 'pds18', startedAt: Date.now(), finishedAt: Date.now() });
  seed.execution({ id: 'fixture-readiness-gap', kind: 'host_job', state: 'failed', hostId: 'windows', finishedAt: Date.now() });
  seed.sql(`UPDATE execution SET problem='preparation failed: readiness-check-failed: forge-merge unknown: rule unknown' WHERE id='fixture-readiness-gap'`);
  // Failed calls and runs as Live's Just now words them: the stored code in plain words, an unknown code only "Failed".
  const failures = [
    ['tool_run', 'fixture_column', { errorCode: 'query-refused', sqlState: '42703' }, null, 'Failed · query refused: unknown column'],
    ['tool_run', 'fixture_function', { errorCode: 'query-refused', sqlState: '42883' }, null, 'Failed · query refused: unknown function'],
    ['tool_run', 'fixture_other_state', { errorCode: 'query-refused', sqlState: '42846' }, null, 'Failed · query refused'],
    ['tool_run', 'fixture_unknown', { errorCode: 'tool-error' }, null, 'Failed'],
    ['agent_run', 'fixture-nothing run', {}, 'nothing_delivered', 'Failed · nothing delivered'],
  ] as const;
  for (const [kind, name, data, problem] of failures)
    seed.sql(`INSERT INTO execution(id,kind,state,project_id,harness,problem,started_at,ended_at,data) VALUES(${lit('id-' + name)},${lit(kind)},'failed','fleet',
      ${kind === 'agent_run' ? "'fixture-nothing'" : 'NULL'},${lit(problem)},now()-interval '8 hours',now()-interval '8 hours',${lit(kind === 'agent_run' ? data : { ...data, tool: name, agentConnectionId: 'fixture-agent' })}::jsonb)`);
  for (const [id, reason] of [['fixture-asks', 'question'], ['fixture-installed', 'delivered'], ['fixture-coordinator', 'question'], ['fixture-event', 'awaiting recovery']])
    seed.sql(`INSERT INTO task(id,project_id,title,state,wait_reason) VALUES(${lit(id)},'fleet',${lit(id)},'waiting',${lit(reason)})`);
  seed.sql(`INSERT INTO question(id,kind,project_id,task_id,text,addressed_to,state,data) VALUES('fixture-question','operator_decision','fleet','fixture-asks','Which one?',${lit(OWNER)},'open','{"need":"lost_result"}'),
    ('fixture-installed-question','operator_decision','fleet','fixture-installed','Which one?',NULL,'open','{"need":"lost_result"}'),
    ('fixture-coordinator-question','operator_decision','fleet','fixture-coordinator','Which one?',NULL,'open','{}')`);
  // Match problem_escalate: QuestionSetCause writes the column and ProblemUpdate links the open decision.
  seed.sql(`INSERT INTO question(id,kind,project_id,text,state,addressed_to,cause,data)
    VALUES('fixture-standalone','operator_decision','fleet','Standalone approval','open',${lit(OWNER)},'fixture:escalated','{"need":"lost_result"}');
    INSERT INTO problem(id,cause,project_id,text,phase,question_id)
    VALUES('fixture-problem','fixture:escalated','fleet','Escalated fixture','escalated','fixture-standalone')`);
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    page.setDefaultTimeout(15_000);
    const url = `${origin}/conversations/${session}`;
    await page.goto(url);
    const field = page.locator('main textarea, [data-ui=composer] textarea').first();
    await field.fill('Typed before the update');
    const node = await field.elementHandle();
    seed.sql(`UPDATE session SET title='Fixture after' WHERE id=${lit(session)}`);
    // The conversation's own heading, not its row in the list: the view that holds the field has then reread.
    await page.locator('.session-view .sv-name').filter({ hasText: 'Fixture after' }).waitFor();
    assert.ok(await node!.evaluate(n => n.isConnected && document.activeElement === n), 'a live update keeps the field and its focus');
    assert.equal(await field.inputValue(), 'Typed before the update');

    await page.evaluate(() => navigator.serviceWorker.ready.then(() => undefined));
    assert.ok((await page.goto(url))?.fromServiceWorker(), 'the next start uses the shell worker');
    await page.waitForFunction(() => [...document.querySelectorAll('textarea')].some(t => t.value === 'Typed before the update'));
    assert.equal((await page.goto(url + '?_fleet_update=1'))?.fromServiceWorker(), false, 'an update reload takes the new release from the network');
    await field.waitFor();
    // An installed delivery needs a merged pull request on record; its outcome is set here, its questions are the server's.
    await page.route('**/api/ops/live_tasks', async route => {
      const response = await route.fetch(), json = await response.json();
      for (const t of json.open) if (t.id === 'fixture-installed') t.outcome = { state: 'delivered', delivery: 'installed', proof: 'cannot_be_proven' };
      await route.fulfill({ response, json });
    });
    await page.goto(`${origin}/?source=default#entry`);
    await page.waitForURL(`${origin}/live?source=default#entry`);
    assert.equal(await page.getByRole('navigation').getByText('Home', { exact: true }).count(), 0);
    await page.getByRole('button', { name: 'Open problem awaiting a decision' }).click();
    await page.waitForURL(/\/system\/problems\/P-\d+$/);
    await page.getByRole('button', { name: 'Open decision' }).click();
    await page.waitForURL(`${origin}/questions/fixture-standalone`);
    await page.getByRole('article', { name: 'Question' }).getByText('Standalone approval', { exact: true }).first().waitFor();
    await page.goto(`${origin}/live?source=default#entry`);
    await page.goto(`${origin}/overview/${session}?message=4#entry`);
    await page.waitForURL(`${origin}/conversations/${session}?message=4#entry`);
    await page.goBack();
    await page.waitForURL(`${origin}/live?source=default#entry`);
    await page.goto(`${origin}/home?question=fixture-question&source=telegram`);
    await page.waitForURL(`${origin}/questions/fixture-question?source=telegram`);
    await page.getByRole('article', { name: 'Question' }).getByText('Which one?', { exact: true }).first().waitFor();
    const standalonePath = await page.evaluate(async () => {
      const response = await fetch('/api/ops/entity_card', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ kind: 'question', id: 'fixture-standalone' }),
      });
      if (!response.ok) throw Error(`Standalone question card: ${response.status}`);
      return (await response.json()).path as string;
    });
    assert.match(standalonePath, /^\/questions\/[^/]+$/);
    await page.goto(origin + standalonePath);
    await page.getByRole('article', { name: 'Question' }).getByText('Standalone approval', { exact: true }).first().waitFor();
    await page.goto(`${origin}/index?wall`);
    await page.waitForURL(`${origin}/live?wall`);
    await page.locator('[data-ui=live][data-wall]').waitFor();
    assert.equal(await page.getByRole('button', { name: 'Talk / New' }).count(), 0);
    await page.goto(`${origin}/live`);
    await page.getByRole('group', { name: /^Failed starts 6h: 1(,|$)/ }).waitFor();
    for (const [, name, , , words] of failures)
      assert.equal(await page.locator('.feedgd .lrow', { hasText: name }).locator('.lr-work-status').innerText(), words);
    const dot = (task: string) => page.locator('.live-main .lrow', { hasText: task }).locator('[data-ui=state-dot]').innerText();
    assert.equal(await dot('fixture-asks'), 'Waiting for you');
    assert.equal(await dot('fixture-installed'), 'Waiting for you');
    assert.equal(await dot('fixture-coordinator'), 'Waiting for an answer');
    assert.equal(await dot('fixture-event'), 'Waiting for recovery');
    console.log('app smoke: opened, live update, shell worker, update reload, failed figure and waiting tasks passed');
  } finally {
    await browser.close();
  }
} finally {
  await close();
}
process.exit(0);
