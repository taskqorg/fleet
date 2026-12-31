// Browser smoke of the built app (pnpm run app:bundle first) on the real coordinator (tests/harness.ts): it opens, keeps
// typed text and focus through a live update, starts from the shell worker and takes a new release from the network.
// Live's failed figure counts a failed agent run and not a readiness check that reported a gap, and only a task with an
// open question that waits for a person says "Waiting for you", also without an addressee or after its delivery.
// A bot's failed run shows on its page however old it is.
// A stuck Problem that the coordinator holds says on Live when the hold ends, and its open card follows the change.
// Just now names a failed call's or run's stored reason in words. In work stays readable with text at 200 %. A saved Live
// choice survives a reload, and other people see neither it nor another project's work.
// CI runs it on every change. Run: node tests/ui/app.check.ts
import assert from 'node:assert/strict';
import { chromium, type Page } from 'playwright';
import { lit } from '../harness.ts';
import people from '../trial/people.json' with { type: 'json' };
import { checkAtlasColdDay } from './atlas-cold-day.ts';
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
  for (const [id, reason] of [['fixture-asks', 'question'], ['fixture-installed', 'delivered'], ['fixture-coordinator', 'question'], ['fixture-event', 'awaiting recovery'], ['fixture-running', 'awaiting recovery']])
    seed.sql(`INSERT INTO task(id,project_id,title,state,wait_reason) VALUES(${lit(id)},'fleet',${lit(id)},'waiting',${lit(reason)})`);
  seed.sql(`INSERT INTO task(id,project_id,title,state,wait_reason) VALUES('granted-task','desiign','granted-task','waiting','awaiting recovery')`);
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
      for (const t of json.open) {
        if (t.id === 'fixture-installed') t.outcome = { state: 'delivered', delivery: 'installed', proof: 'cannot_be_proven' };
        if (t.id === 'fixture-running') Object.assign(t, { activeState: 'running', outcome: undefined, executions: 15, agent: 'claude', startedAt: new Date(Date.now() - 30_600_000).toISOString() });
      }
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
    // A recorded SQL failure opens the shared card first. Its condition uses the
    // stored SQLSTATE, and Back restores the selected row and its focus.
    const failedRow = page.locator('.feedgd .lrow', { hasText: 'fixture_column' }).locator('button.lr-in');
    const eventKey = await failedRow.getAttribute('data-live-return');
    await failedRow.press('Enter');
    assert.equal(new URL(page.url()).pathname, '/live');
    const card = page.getByRole('article', { name: 'Event details' });
    await card.getByText('Filter in History', { exact: true }).waitFor();
    const at = Date.parse((await card.locator('time').getAttribute('datetime'))!);
    const sqlCondition = card.getByRole('button', { name: 'Filter in History · SQL state · SQLSTATE 42703' });
    await sqlCondition.scrollIntoViewIfNeeded();
    const listScroll = await failedRow.evaluate(row => row.closest('.work-route')!.scrollTop);
    await sqlCondition.click();
    await page.waitForURL(url => url.pathname === '/history');
    const params = new URL(page.url()).searchParams;
    assert.equal(Number(params.get('since')), at - 300_000);
    assert.equal(Number(params.get('until')), at + 300_000);
    assert.deepEqual(JSON.parse(params.get('condition')!).slice(0, 2), ['sqlState', '42703']);
    await page.waitForFunction(key => document.activeElement?.closest('[data-ui=history-list]') &&
      document.activeElement.getAttribute('data-live-return') === key, eventKey);
    await page.goBack();
    await card.waitFor();
    await page.waitForFunction(() => document.activeElement?.matches('.feedgd button[aria-expanded=true]'));
    assert.equal(await failedRow.evaluate(row => row.closest('.work-route')!.scrollTop), listScroll);
    await failedRow.press('Escape');
    await card.waitFor({ state: 'hidden' });
    const dot = (task: string) => page.locator('.live-main .lrow', { hasText: task }).locator('[data-ui=state-dot]').innerText();
    assert.equal(await dot('fixture-asks'), 'Waiting for you');
    assert.equal(await dot('fixture-installed'), 'Waiting for you');
    assert.equal(await dot('fixture-coordinator'), 'Waiting for an answer');
    assert.equal(await dot('fixture-event'), 'Waiting for recovery');

    await page.addStyleTag({ content: 'html { font-size: 200% !important; }' });
    for (const width of [1440, 390]) {
      await page.setViewportSize({ width, height: 900 });
      const row = await page.locator('.iwnew .lrow', { hasText: 'fixture-running' }).evaluate(row => {
        const main = row.querySelector('.lr-main')!, facts = [...row.querySelectorAll('.row-facts > *')].map(e => e.getBoundingClientRect());
        const text = [...main.querySelectorAll('.lr-code, .lr-text')].flatMap(e => [...e.getClientRects()]);
        return { em: main.getBoundingClientRect().width / parseFloat(getComputedStyle(main).fontSize), facts: facts.length,
          covered: facts.some(a => text.some(b => a.left < b.right - 1 && b.left < a.right - 1 && a.top < b.bottom - 1 && b.top < a.bottom - 1)) };
      });
      assert.ok(row.facts >= 2 && row.em >= 8 && !row.covered, `In work at ${width} px with 200 % text: ${JSON.stringify(row)}`);
    }

    // Runners: with every fact and a caller the title and both codes stay readable, the facts beside the strip. A run with few
    // facts has its strip at the same place. A readiness check that reported a gap, stored as failed, shows no red mark.
    const ran = { id: 'fixture-full-run', kind: 'agent_run', state: 'succeeded', hostId: 'pds18', harness: 'claude', model: 'fixture', projectId: 'fleet', taskId: null, taskTitle: null, sessionId: null,
      problem: null, startedAt: Date.now() - 7_200_000, endedAt: Date.now() - 3_600_000, lastSeenAt: null, wallMs: 3_600_000, cpuMs: 1_830_000, peakMemoryBytes: 1_288_490_188, tokens: 24_600_000, calls: 214, failedCalls: 12,
      parentExecutionId: 'fixture-caller', attempt: 12, cost: [{ value: 12.34, currency: 'USD', basis: 'estimated' }, { value: 3.21, currency: 'EUR', basis: 'estimated' }] };
    const gap = { ...ran, id: 'fixture-gap', kind: 'host_job', state: 'failed', problem: 'preparation failed: readiness-check-failed: podman podman-missing', harness: null, model: null,
      cpuMs: null, peakMemoryBytes: null, tokens: null, calls: null, failedCalls: null, parentExecutionId: null, attempt: null, cost: [] };
    // Grouped calls are not runs: a caller's row shows the caller's mark alone, a connection's row none. A stopped call leaves its chip neutral.
    const calls = { ...gap, id: 'calls:pds18/fixture-caller', kind: 'tool_run', state: 'succeeded', problem: null, calls: 3, failedCalls: 0, parentExecutionId: 'fixture-caller' };
    const conn = { ...calls, id: 'calls:/conn:telegram', state: 'running', endedAt: null, problem: 'unknown:caller-cancelled' };
    await page.route('**/api/ops/executions_runners', async route => {
      const response = await route.fetch(), json = await response.json();
      await route.fulfill({ response, json: { ...json, runs: [ran, gap, calls, conn] } });
    });
    await page.route('**/api/ops/entity_refs', async route => {
      const response = await route.fetch(), json = await response.json(), refs: { id?: string }[] = route.request().postDataJSON().refs;
      const items = refs.flatMap(({ id }, ref) => id === gap.id ? [{ ref, kind: 'execution', id, code: null, state: gap.state, title: 'Run' }] : []);
      await route.fulfill({ response, json: { ...json, items: [...json.items, ...items] } });
    });
    for (const width of [1728, 1440, 390]) {
      await page.setViewportSize({ width, height: 900 });
      await page.goto(`${origin}/system/runners`);
      const row = page.locator('.runner-rows > .vl-row').first();
      await row.waitFor();
      const seen = await row.evaluate(row => {
        const box = (e: Element) => e.getBoundingClientRect(), title = row.querySelector('.title')!, tt = box(row.querySelector('.tt')!), strip = box(row.querySelector('.tstrip')!);
        return { pane: box(row).width, em: box(title).width / parseFloat(getComputedStyle(title).fontSize), cut: title.scrollWidth > title.clientWidth + 1,
          codes: [...row.querySelectorAll('.tt > :not(.title)')].filter(e => box(e).right > tt.right + 1).length,
          covered: [...row.querySelectorAll('.row-facts > *')].map(box).filter(a => a.left < box(row).left || a.right > box(row).right || a.left < strip.right - 1 && strip.left < a.right - 1 && a.top < strip.bottom - 1 && strip.top < a.bottom - 1).length };
      });
      assert.ok(!seen.cut && !seen.codes && !seen.covered, `Runners at ${width} px: ${JSON.stringify(seen)}`);
      const mark = page.locator('.runner-rows > .vl-row').nth(1).locator('[data-ui=entity-code][data-state]');
      await mark.waitFor();
      const places = await page.locator('.runner-rows .tstrip').evaluateAll(all => all.map(e => e.getBoundingClientRect()).map(b => `${Math.round(b.left)}-${Math.round(b.right)}`));
      const grouped = await page.locator('.runner-rows > .vl-row').evaluateAll(all => all.slice(2).map(e => [e.querySelectorAll('.tt [data-ui=entity-code]').length, e.querySelectorAll('.tt .chip.t-danger').length]));
      assert.deepEqual({ places, grouped, gap: await mark.getAttribute('data-state') }, { places: places.map(() => places[0]), grouped: [[1, 0], [0, 0]], gap: 'succeeded' }, `Runners at ${width} px`);
    }
    await page.setViewportSize({ width: 1440, height: 900 });

    // The check server passes the person of a request on; without a service worker every request carries the header.
    const liveOf = async (person: string) => {
      const context = await browser.newContext({ serviceWorkers: 'block', extraHTTPHeaders: { 'x-fleet-person': person } });
      const own = await context.newPage();
      own.setDefaultTimeout(15_000);
      await own.goto(`${origin}/live`);
      await own.locator('.iwnew .lrow', { hasText: 'granted-task' }).waitFor();
      return own;
    };
    const checks = (own: Page, open: boolean) => own.locator(`button.live-delivery-checks[aria-expanded=${open}]`);
    const mine = await liveOf(OWNER);
    const saved = mine.waitForResponse(r => r.url().endsWith('/person_settings_set') && r.ok());
    await checks(mine, false).click();
    await saved;
    await mine.reload();
    await checks(mine, true).waitFor();
    await checks(await liveOf(OWNER), true).waitFor();
    // Pin a catalogue-only screen. The shortcut persists and its keyboard menu works on a collapsed rail.
    const menu = mine.getByRole('navigation', { name: 'Personal menu', exact: true });
    const deliveryLink = menu.locator('[data-id="screen:delivery"] a');
    const deliveryMenu = mine.getByRole('menu', { name: 'Delivery', exact: true });
    const menuSaved = (pinned: boolean) => mine.waitForResponse(r =>
      r.url().endsWith('/person_settings_set') && r.ok() &&
      r.request().postDataJSON()?.menu?.items?.includes('screen:delivery') === pinned);
    await menu.getByRole('link', { name: 'All sections', exact: true }).press('Enter');
    const sections = mine.getByRole('list', { name: 'Sections', exact: true });
    const pinDelivery = sections.getByRole('button', { name: 'Pin Delivery', exact: true });
    await pinDelivery.waitFor();
    assert.equal(await deliveryLink.count(), 0);
    const pinSaved = menuSaved(true);
    await pinDelivery.press('Enter');
    assert.ok((await (await pinSaved).json()).menu.items.includes('screen:delivery'));
    await sections.getByRole('button', { name: 'Remove Delivery', exact: true }).and(mine.locator(':focus')).waitFor();

    await mine.reload();
    await deliveryLink.waitFor();
    await mine.getByRole('button', { name: 'Collapse navigation', exact: true }).press('Enter');
    await menu.and(mine.locator('nav.rail.mini')).waitFor();
    await deliveryLink.press('Shift+F10');
    await deliveryMenu.waitFor();
    await mine.keyboard.press('Escape');
    await deliveryMenu.waitFor({ state: 'hidden' });
    await deliveryLink.and(mine.locator(':focus')).waitFor();

    await deliveryLink.press('Shift+F10');
    const unpinSaved = menuSaved(false);
    await deliveryMenu.getByRole('menuitem', { name: 'Unpin', exact: true }).press('Enter');
    assert.ok(!(await (await unpinSaved).json()).menu.items.includes('screen:delivery'));
    await deliveryLink.waitFor({ state: 'detached' });
    await menu.locator('.personal-links a:focus').waitFor();
    await menu.getByRole('link', { name: 'Fleet Live', exact: true }).press('Enter');
    await mine.waitForURL(`${origin}/live`);
    const viewer = { email: 'viewer@trial.test', name: 'Viewer', roles: ['viewer'], grants: [{ kind: 'project', id: 'desiign' }] };
    const added = await mine.evaluate(async list => (await fetch('/api/ops/people_set', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ people: list }),
    })).status, [...people, viewer, { ...viewer, email: 'reader@trial.test', roles: ['operator'], grants: [{ kind: 'project', id: 'fleet' }] }]);
    assert.equal(added, 200, 'the owner adds a viewer');
    for (const person of ['member@trial.test', 'viewer@trial.test']) {
      const other = await liveOf(person);
      await checks(other, false).waitFor();
      assert.equal(await other.getByText('fixture-').count(), 0, `${person} sees no work of a project without a grant`);
    }
    // A run that dispatch moved to another host says so on its own line, at the default transcript depth.
    seed.sql(`INSERT INTO execution(id,kind,state,project_id,session_id,host_id,harness,started_at,ended_at,data) VALUES('fixture-moved-run','agent_run','succeeded','fleet',${lit(session)},'pds18','claude',now(),now(),'{}');
      INSERT INTO route_decision(execution_id,project_id,candidates,winner) VALUES('fixture-moved-run','fleet','[]',
        '{"host":"pds18","move":{"fromHost":"windows","cause":"host:windows:offline","reason":"windows is offline\\nsecond line"}}')`);
    await page.goto(url);
    await page.getByText('Moved from windows to pds18: windows is offline', { exact: true }).waitFor();
    // A reader with a project scope gets the move without its reason.
    const reader = await (await browser.newContext({ serviceWorkers: 'block', extraHTTPHeaders: { 'x-fleet-person': 'reader@trial.test' } })).newPage();
    await reader.goto(url);
    await reader.getByText('Moved from windows to pds18', { exact: true }).waitFor();
    // Every live check made outside Fleet offers the record id that the acceptance record names, each its own.
    seed.sql(`INSERT INTO task_live_check_attestation(id,task_id,project_id,outcome,complete,observed,installed_version,checked_at,recorded_by)
      SELECT 'fixture-record-'||n,'fixture-installed','fleet','affirmative',true,'Seen.','v1.2.3',now(),${lit(OWNER)} FROM generate_series(1,2) n;
      UPDATE task SET acceptance_evidence='{"actor":"A person","checked":["live check: passed, attached by A person (record 0f9d1c52-6f0e-4b7a-9d0e-5f1a2b3c4d5e)"]}' WHERE id='fixture-installed'`);
    await page.context().grantPermissions(['clipboard-read', 'clipboard-write']);
    await page.goto(`${origin}/tasks/fixture-installed`);
    for (const id of ['fixture-record-1', 'fixture-record-2']) {
      await page.getByRole('button', { name: `Copy record id: ${id}`, exact: true }).click();
      await page.getByRole('status').filter({ hasText: `record id: ${id} copied` }).waitFor({ state: 'attached' });
      assert.equal(await page.evaluate(() => navigator.clipboard.readText()), id, 'a live check copies its own record id');
    }
    const acceptance = page.locator('[data-ui=detail-section]').filter({ has: page.getByRole('heading', { name: 'Acceptance', exact: true }) });
    const copyRecord = acceptance.getByRole('button', { name: 'Copy id', exact: true });
    await copyRecord.waitFor();
    assert.match(await acceptance.innerText(), /attached by A person \(record\s*\)/, 'the acceptance record shows no id as text');
    await copyRecord.click();
    await page.waitForFunction(async () => await navigator.clipboard.readText() === '0f9d1c52-6f0e-4b7a-9d0e-5f1a2b3c4d5e');
    // A bot whose one failed run is older than the 50 runs its page loads first, with newer shadow wakes, which are no problem.
    seed.sql(`INSERT INTO bot(id,project_id,director,revision) VALUES('fixture-bot','fleet',${lit(OWNER)},1);
      INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul) VALUES('fixture-bot',1,'Fixture bot','Watch the fixture','coding-worker','','');
      INSERT INTO session(id,project_id,actor,title,bot_id) VALUES('fixture-bot-session','fleet',${lit(OWNER)},'Bot conversation','fixture-bot');
      INSERT INTO execution(id,kind,state,project_id,session_id,bot_id,host_id,harness,problem,started_at,ended_at,data)
        SELECT 'fixture-bot-run-'||n,'agent_run',CASE n WHEN 60 THEN 'failed' ELSE 'succeeded' END::execution_state,'fleet','fixture-bot-session','fixture-bot','pds18','codex',
          CASE n WHEN 60 THEN 'preparation failed: fixture' END,now()-n*interval '1 hour',now()-n*interval '1 hour','{}'::jsonb FROM generate_series(1,60) n;
      INSERT INTO trigger_log(trigger_id,request_id,project_id,reason,cause,bot_id) SELECT 'fixture-trigger','shadow-'||n,'fleet','shadow','trigger','fixture-bot' FROM generate_series(1,4) n`);
    await page.goto(`${origin}/library/bots/fixture-bot`);
    const runProblems = page.locator('[data-ui=detail-section]').filter({ has: page.getByRole('heading', { name: /^Run problems/ }) });
    await runProblems.waitFor();
    assert.equal(await runProblems.locator('[data-ui=problem-row]').count(), 1, 'run problems show the old failure and no shadow wake');
    const botRuns = await page.evaluate(async () => (await fetch('/api/ops/bot_runs', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ botId: 'fixture-bot', limit: 5 }),
    })).json());
    assert.deepEqual(botRuns.runs.map((r: { id: string }) => r.id), [1, 2, 3, 4, 5].map(n => `fixture-bot-run-${n}`), 'the run list holds no shadow wake');
    await page.goto(`${origin}/library/bots/fixture-bot?tab=runs&runQuery=state:failed`);
    const failedRuns = page.getByRole('list', { name: 'Bot runs' }).getByRole('listitem');
    await failedRuns.first().waitFor();
    assert.equal(await failedRuns.count(), 1, 'a failed run older than the first page is found');
    // A stuck Problem that the coordinator holds says on Live when the hold ends, as every other Problem card does.
    seed.sql(`INSERT INTO problem(id,cause,project_id,text,phase,owner_bot_id,held_by,held_at)
      VALUES('fixture-stuck','fixture:stuck','fleet','Stuck fixture','stuck','fixture-bot','bot:fixture-bot',now())`);
    await page.goto(`${origin}/live`);
    const stuck = page.locator('.live-signals .incident', { hasText: 'Stuck fixture' });
    await stuck.locator('summary').first().click();
    await stuck.getByText('Ends on return to Fixture bot', { exact: true }).waitFor();
    // The same open card follows its Problem: the hold ends, and the card says so without a reload.
    seed.sql(`UPDATE problem SET held_by=NULL,held_at=NULL WHERE id='fixture-stuck'`);
    await stuck.getByText('No action confirmed', { exact: true }).waitFor();
    assert.equal(await stuck.getByText('Ends on return to').count(), 0, 'an ended hold leaves the open stuck card');
    console.log('app smoke: opened, live update, shell worker, update reload, failed figure, waiting tasks, enlarged text, saved choices and the Delivery pin passed');
    await checkAtlasColdDay(browser, origin);
  } finally {
    await browser.close();
  }
} finally {
  await close();
}
process.exit(0);
