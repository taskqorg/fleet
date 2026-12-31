// One-off Atlas F4 witness for the Linux managed-browser workflow. No production data or captured fixtures.
import assert from 'node:assert/strict';
import { existsSync, mkdirSync, writeFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { isAbsolute, join } from 'node:path';
import type { Browser, Page, Response } from 'playwright';
import type { Ops } from '../../contracts/generated/ops.ts';

const candidate = process.env.FLEET_F4_CANDIDATE_SHA ?? '';
const evidence = process.env.FLEET_F4_EVIDENCE_DIR ?? '';
const chrome = process.env.FLEET_BROWSER_SMOKE_EXECUTABLE ?? '';
const playwright = process.env.FLEET_BROWSER_SMOKE_PLAYWRIGHT ?? '';
const pgSocket = process.env.PGHOST ?? '';
const pgPort = process.env.PGPORT ?? '';
assert.equal(process.platform, 'linux', 'Atlas F4 requires the isolated Linux runner');
assert.match(candidate, /^[0-9a-f]{40}$/, 'The workflow must pin the candidate checkout');
assert.ok(isAbsolute(evidence), 'The workflow must supply an absolute evidence directory');
assert.ok(isAbsolute(chrome) && existsSync(chrome) && isAbsolute(playwright) && existsSync(playwright),
  'Use the workflow-pinned full Chrome and Playwright');
assert.ok(process.env.FLEET_CHECK_SCRATCH === '1' && isAbsolute(pgSocket) &&
  process.env.FLEET_TRIAL_PGDATA === pgSocket && process.env.FLEET_TRIAL_PGPORT === pgPort &&
  /^\d+$/.test(pgPort) && existsSync(join(pgSocket, '.s.PGSQL.' + pgPort)),
  'Use the socket of the PostgreSQL server owned by the scratch runner');

const { checkServer, OWNER } = await import('./seed.ts');
const { chromium } = createRequire(import.meta.url)(playwright) as typeof import('playwright');
const person = { A: 'atlas-a@trial.test', B: 'atlas-b@trial.test', V: 'atlas-viewer@trial.test' } as const;
const project = { P: 'hello-world', Q: 'hello-world-alt' } as const;
const privateView = 'F4 fixture private view';
const maxWait = 25_000;
const scope = (id: string) => JSON.stringify([[id], []]);
const opPath = (name: string) => '/api/ops/' + name;
const projectionFacts = (reply: Projection) => reply.facts.map(({ id, projectId, taskId }) => ({ id, projectId, taskId }));

type Projection = Ops['atlas_view']['reply'];
type Settings = { focus: string[]; atlasResume?: Record<string, string>; views: { list: string; name: string }[] };
type Resume = {
  offset: number;
  direction: number;
  view: { historyEnd?: number; fixedStart?: number; historyStart?: number; span: number; playing: boolean; speed: number };
};
type ProjectionRequest = { projectIds?: string[]; day?: boolean; until?: number };
const hasView = (settings: Settings) => settings.views.some(v => v.list === 'atlas' && v.name === privateView);
const saved = (settings: Settings, id: string): Resume | undefined => {
  const state = settings.atlasResume?.[scope(id)];
  return state ? JSON.parse(state) as Resume : undefined;
};
const belongsTo = (reply: Projection, id: string) => reply.facts.every(f => f.projectId === id);
const hasTask = (reply: Projection, id: string) => reply.facts.some(f => f.taskId === id);

mkdirSync(evidence, { recursive: true });
const report: {
  candidate: string; chromeVersion?: string; status: 'failed' | 'passed'; stage: string;
  observations: Record<string, unknown>[]; cleanup: Record<string, boolean>;
} = { candidate, status: 'failed', stage: 'start fixture', observations: [], cleanup: {} };
const writeEvidence = () => writeFileSync(join(evidence, 'atlas-f4.json'), JSON.stringify(report, null, 2) + '\n');
let server: Awaited<ReturnType<typeof checkServer>> | undefined;
let browser: Browser | undefined;

async function op<T>(actor: string, name: string, body: object = {}) {
  assert.ok(server);
  const response = await fetch(server.origin + opPath(name), {
    method: 'POST',
    headers: { 'content-type': 'application/json', 'x-fleet-person': actor },
    body: JSON.stringify(body),
    signal: AbortSignal.timeout(10_000),
  });
  return { status: response.status, body: await response.json() as T };
}

async function setup<T>(actor: string, name: string, body: object = {}) {
  const result = await op<T>(actor, name, body);
  assert.equal(result.status, 200, name);
  return result.body;
}

function matchesOp(response: Response, name: string) {
  return new URL(response.url()).pathname === opPath(name) && response.request().method() === 'POST';
}

async function projection(page: Page, id: string, matches: (request: ProjectionRequest, reply: Projection, startedAt: number) => boolean) {
  const response = await page.waitForResponse(async response => {
    if (!matchesOp(response, 'atlas_view') || !response.ok()) return false;
    const browserRequest = response.request();
    const request = browserRequest.postDataJSON() as ProjectionRequest;
    if (!request.day || request.projectIds?.length !== 1 || request.projectIds[0] !== id) return false;
    const reply = await response.json() as Projection;
    return matches(request, reply, browserRequest.timing().startTime);
  }, { timeout: maxWait });
  const observation = {
    request: response.request().postDataJSON() as ProjectionRequest,
    startedAt: response.request().timing().startTime,
    reply: await response.json() as Projection,
  };
  assert.ok(belongsTo(observation.reply, id), 'The Atlas projection must stay within the selected project');
  assert.ok(Array.isArray(observation.reply.sources), 'The Atlas projection must report its source states');
  return observation;
}

async function saveAction(page: Page, matches: (body: { focus?: string[]; viewPut?: { name: string }; atlasResume?: Record<string, string> }) => boolean, action: () => Promise<unknown>) {
  const [reply] = await Promise.all([
    page.waitForResponse(r => matchesOp(r, 'person_settings_set') && matches(r.request().postDataJSON()), { timeout: maxWait }),
    action(),
  ]);
  assert.equal(reply.status(), 200, 'Browser preference save');
  return await reply.json() as Settings;
}

const cursor = (page: Page) => page.getByRole('slider', { name: 'Playback cursor UTC' });
const atEnd = (page: Page, at: number) => page.waitForFunction(end => {
  const handle = document.querySelector('[aria-label="History overview UTC"] [data-handle="end"]');
  return handle !== null && Number(handle.getAttribute('aria-valuenow')) >= end;
}, at, { timeout: maxWait });
const shape = (r: Awaited<ReturnType<typeof projection>>) => ({
  request: r.request, startedAt: r.startedAt, at: r.reply.at, facts: projectionFacts(r.reply), sources: r.reply.sources,
});

async function timeline(page: Page) {
  const upper = page.locator('.atlas-activity-track');
  const lower = page.getByLabel('History overview UTC');
  await upper.waitFor({ state: 'visible' });
  await lower.waitFor({ state: 'visible' });
  return {
    upperStart: await page.getByLabel('Activity start UTC').textContent(),
    upperEnd: await page.getByLabel('Activity end UTC').textContent(),
    cursor: Number(await cursor(page).inputValue()),
    lower: await lower.getByRole('slider').evaluateAll(sliders => sliders.map(s => [s.getAttribute('aria-label'), Number(s.getAttribute('aria-valuenow'))])),
    paused: await page.getByRole('button', { name: 'Play', exact: true }).isVisible(),
    reverse: await page.getByRole('button', { name: 'Play forward', exact: true }).isVisible(),
  };
}

async function screenshot(page: Page, label: string) {
  await page.getByLabel('Atlas timeline').scrollIntoViewIfNeeded();
  await page.screenshot({ path: join(evidence, label + '.png') });
}

async function open(actor: string, id: string) {
  assert.ok(browser && server);
  const context = await browser.newContext({ serviceWorkers: 'block', timezoneId: 'UTC', colorScheme: 'dark',
    reducedMotion: 'reduce', viewport: { width: 1440, height: 900 }, extraHTTPHeaders: { 'x-fleet-person': actor } });
  const page = await context.newPage();
  page.setDefaultTimeout(maxWait);
  const [first] = await Promise.all([projection(page, id, () => true), page.goto(server.origin + '/atlas')]);
  await cursor(page).waitFor({ state: 'visible' });
  return { page, first };
}

async function focus(page: Page, id: string, name: string) {
  await page.getByRole('button', { name: /^Focus: / }).click();
  const [read, prefs] = await Promise.all([
    projection(page, id, () => true),
    saveAction(page, body => body.focus?.[0] === id, () => page.getByRole('button', { name, exact: true }).click()),
  ]);
  assert.deepEqual(prefs.focus, [id]);
  await page.keyboard.press('Escape');
  return read;
}

async function setCursor(page: Page, projectId: string, seconds: number) {
  const readback = await saveAction(page, body => {
    const resume = saved({ focus: [], views: [], atlasResume: body.atlasResume }, projectId);
    return resume?.offset === seconds * 1000;
  }, async () => {
    await cursor(page).press('Home');
    for (let i = 0; i < seconds; i++) await cursor(page).press('ArrowRight');
  });
  const resume = saved(readback, projectId);
  assert.equal(resume?.offset, seconds * 1000);
  return resume!;
}

try {
  server = await checkServer({ env: { FLEET_BUGSINK_DSN: '' } });
  const seed = server.seed;
  const addSuccessor = (label: string) => {
    let p = '', q = '';
    seed.bulk(() => {
      p = seed.task({ title: 'Atlas F4 fixture P ' + label, projectId: project.P });
      q = seed.task({ title: 'Atlas F4 fixture Q ' + label, projectId: project.Q });
    });
    return { p, q };
  };
  await setup(OWNER, 'people_set', { people: [
    { email: OWNER, name: 'Fixture Owner', roles: ['operator', 'architect'], owner: true },
    { email: person.A, name: 'Fixture A', roles: ['operator'], grants: Object.values(project).map(id => ({ kind: 'project', id })) },
    { email: person.B, name: 'Fixture B', roles: ['operator'], grants: [{ kind: 'project', id: project.P }] },
    { email: person.V, name: 'Fixture Viewer', roles: ['viewer'], grants: [{ kind: 'project', id: project.P }] },
  ] });
  await setup(person.A, 'person_settings_set', { focus: [project.P],
    focusPresets: [{ name: 'Scope P', projects: [project.P] }, { name: 'Scope Q', projects: [project.Q] }] });
  await setup(person.B, 'person_settings_set', { focus: [project.P] });
  const initial = addSuccessor('initial');
  browser = await chromium.launch({ executablePath: chrome, chromiumSandbox: true });
  report.chromeVersion = browser.version();
  report.stage = 'A/P fixed update';
  const { page: a, first } = await open(person.A, project.P);
  assert.ok(hasTask(first.reply, initial.p) && !hasTask(first.reply, initial.q));
  await atEnd(a, first.reply.at);

  const [fixed] = await Promise.all([
    projection(a, project.P, request => typeof request.until === 'number'),
    a.getByRole('slider', { name: 'Move activity', exact: true }).press('Shift+ArrowLeft'),
  ]);
  await a.getByRole('button', { name: 'Reverse playback', exact: true }).click();
  const fixedResume = await setCursor(a, project.P, 3);
  assert.equal(fixedResume.view.historyEnd, fixed.request.until);
  assert.equal(fixedResume.direction, -1);
  assert.equal(fixedResume.view.playing, false);
  const speedTrigger = a.getByRole('button', { name: /Playback speed/ });
  await speedTrigger.click();
  const speedOption = a.getByRole('menuitemradio', { name: '120×', exact: true });
  const tuned = await saveAction(a, body => saved({ focus: [], views: [], atlasResume: body.atlasResume }, project.P)?.view.speed === 120,
    () => speedOption.click());
  const tunedResume = saved(tuned, project.P);
  assert.equal(tunedResume?.view.speed, 120);
  const fixedBefore = await timeline(a);
  await screenshot(a, '01-fixed-before');
  const firstSuccessor = addSuccessor('fixed successor');
  // The seed returns after COMMIT. A response can arrive after that for a request started before it.
  const successorCommittedAt = Date.now();
  const fixedAfter = await projection(a, project.P, (request, _, startedAt) =>
    request.until === fixed.request.until && startedAt > successorCommittedAt);
  assert.deepEqual(projectionFacts(fixedAfter.reply), projectionFacts(fixed.reply));
  assert.ok(!hasTask(fixedAfter.reply, firstSuccessor.p));
  assert.deepEqual(await timeline(a), fixedBefore);
  await screenshot(a, '02-fixed-after');
  const [fixedReload] = await Promise.all([
    projection(a, project.P, request => request.until === fixed.request.until),
    a.reload(),
  ]);
  assert.deepEqual(projectionFacts(fixedReload.reply), projectionFacts(fixed.reply));
  assert.deepEqual(await timeline(a), fixedBefore);
  assert.equal(saved(await setup<Settings>(person.A, 'person_settings_get'), project.P)?.view.speed, 120);
  report.observations.push({ stage: report.stage, successorCommittedAt, before: shape(fixed), after: shape(fixedAfter),
    reload: shape(fixedReload), timeline: fixedBefore, stored: tunedResume });

  report.stage = 'A/P Latest update and reload';
  const [latest, latestSaved] = await Promise.all([
    projection(a, project.P, (request, reply) => request.until === undefined && hasTask(reply, firstSuccessor.p)),
    saveAction(a, body => {
      const state = saved({ focus: [], views: [], atlasResume: body.atlasResume }, project.P);
      return state !== undefined && state.view.historyEnd === undefined && state.view.fixedStart === undefined;
    }, () => a.getByRole('button', { name: 'Latest', exact: true }).click()),
  ]);
  assert.ok(!hasTask(latest.reply, firstSuccessor.q));
  await atEnd(a, latest.reply.at);
  const latestBefore = await timeline(a);
  await screenshot(a, '03-latest-before');
  let next = { p: '', q: '' };
  const [latestAfter] = await Promise.all([
    projection(a, project.P, (request, reply) => request.until === undefined && next.p !== '' && hasTask(reply, next.p)),
    Promise.resolve().then(() => { next = addSuccessor('latest successor'); }),
  ]);
  assert.ok(latestAfter.reply.at > latest.reply.at && !hasTask(latestAfter.reply, next.q));
  await atEnd(a, latestAfter.reply.at);
  const latestAfterTimeline = await timeline(a);
  await screenshot(a, '04-latest-after');
  const latestPreferences = await setup<Settings>(person.A, 'person_settings_get');
  const latestResume = saved(latestPreferences, project.P);
  assert.ok(latestResume && latestResume.view.historyEnd === undefined && latestResume.view.fixedStart === undefined);
  assert.equal(latestResume.offset, saved(latestSaved, project.P)?.offset);
  const [latestReload] = await Promise.all([
    projection(a, project.P, (request, reply) => request.until === undefined && hasTask(reply, next.p)),
    a.reload(),
  ]);
  await atEnd(a, latestReload.reply.at);
  report.observations.push({ stage: report.stage, before: shape(latest), after: shape(latestAfter), reload: shape(latestReload),
    latestBefore, latestAfter: latestAfterTimeline, latestReload: await timeline(a), stored: latestResume });

  report.stage = 'A/P → A/Q';
  const p = await setCursor(a, project.P, 5);
  await a.locator('.atlas-views-trigger').click();
  await a.getByRole('button', { name: 'Save current view' }).click();
  const viewName = a.getByRole('textbox', { name: 'View name' });
  await viewName.fill(privateView);
  assert.ok(hasView(await saveAction(a, body => body.viewPut?.name === privateView, () => viewName.press('Enter'))));
  const aq = await focus(a, project.Q, 'Scope Q');
  assert.ok(hasTask(aq.reply, next.q) && !hasTask(aq.reply, next.p));
  const q = await setCursor(a, project.Q, 7);
  const aqPrefs = await setup<Settings>(person.A, 'person_settings_get');
  assert.equal(saved(aqPrefs, project.P)?.offset, p.offset);
  assert.equal(saved(aqPrefs, project.Q)?.offset, q.offset);
  assert.ok(hasView(aqPrefs));
  await screenshot(a, '05-A-Q');
  await a.context().close();
  report.observations.push({ stage: report.stage, projection: shape(aq), P: p.offset, Q: q.offset, namedView: true });

  report.stage = 'B/P and denied operations';
  const b = await open(person.B, project.P);
  assert.ok(hasTask(b.first.reply, next.p) && !hasTask(b.first.reply, next.q));
  const bBefore = await setup<Settings>(person.B, 'person_settings_get');
  assert.ok(!hasView(bBefore) && saved(bBefore, project.P) === undefined);
  await b.page.locator('.atlas-views-trigger').click();
  assert.equal(await b.page.getByRole('button', { name: /^F4 fixture private view/ }).count(), 0);
  await b.page.locator('.atlas-views-trigger').click();
  const bp = await setCursor(b.page, project.P, 9);
  const [bReload] = await Promise.all([projection(b.page, project.P, () => true), b.page.reload()]);
  assert.equal((await timeline(b.page)).cursor, bp.offset);
  const crossRead = await op(person.B, 'person_settings_get', { email: person.A });
  const crossWrite = await op(person.B, 'person_settings_set', { email: person.A, viewDelete: { list: 'atlas', name: privateView } });
  const deniedFocus = await op(person.B, 'person_settings_set', { focus: [project.Q] });
  const deniedProjection = await op<Projection>(person.B, 'atlas_view', { day: true, projectIds: [project.Q] });
  const viewer = await op(person.V, 'atlas_view', { day: true, projectIds: [project.P] });
  assert.equal(crossRead.status, 403);
  assert.equal(crossWrite.status, 403);
  assert.equal(deniedFocus.status, 400);
  assert.equal(deniedProjection.status, 200);
  assert.deepEqual(deniedProjection.body.facts, []);
  assert.equal(viewer.status, 403);
  await screenshot(b.page, '06-B-P');
  await b.page.context().close();
  report.observations.push({ stage: report.stage, projection: shape(bReload), B: bp.offset, seesAView: false,
    denied: { crossRead: crossRead.status, crossWrite: crossWrite.status, focus: deniedFocus.status, projectionCount: 0, viewer: viewer.status } });

  report.stage = 'A/P return in a fresh browser context';
  const aReturn = await open(person.A, project.Q);
  assert.equal((await timeline(aReturn.page)).cursor, q.offset);
  const finalP = await focus(aReturn.page, project.P, 'Scope P');
  assert.ok(hasTask(finalP.reply, next.p) && !hasTask(finalP.reply, next.q));
  const finalTimeline = await timeline(aReturn.page);
  assert.equal(finalTimeline.cursor, p.offset);
  const finalA = await setup<Settings>(person.A, 'person_settings_get');
  assert.equal(saved(finalA, project.P)?.offset, p.offset);
  assert.equal(saved(finalA, project.Q)?.offset, q.offset);
  assert.ok(hasView(finalA));
  assert.equal(saved(await setup<Settings>(person.B, 'person_settings_get'), project.P)?.offset, bp.offset);
  await aReturn.page.locator('.atlas-views-trigger').click();
  // The trigger can have the same prefix as the saved-view button.
  const viewsMenu = aReturn.page.getByRole('group', { name: 'Atlas views', exact: true });
  await viewsMenu.getByRole('button', { name: /^F4 fixture private view(?:\s|$)/ }).click();
  await viewsMenu.waitFor({ state: 'hidden' });
  assert.equal((await timeline(aReturn.page)).cursor, p.offset);
  assert.ok(await aReturn.page.locator('.atlas-views-trigger').evaluate(el => document.activeElement === el));
  await screenshot(aReturn.page, '07-A-P-return');
  report.observations.push({ stage: report.stage, projection: shape(finalP), timeline: finalTimeline,
    P: p.offset, Q: q.offset, B: bp.offset, namedView: true });
  report.status = 'passed';
} finally {
  try {
    if (browser) {
      await browser.close();
      report.cleanup.chromeDisconnected = !browser.isConnected();
    }
  } finally {
    try {
      if (server) {
        await server.close();
        report.cleanup.coordinatorExited = server.c.exited();
      }
    } finally {
      if (!report.cleanup.chromeDisconnected || !report.cleanup.coordinatorExited) report.status = 'failed';
      writeEvidence();
    }
  }
}
assert.equal(report.status, 'passed', 'Both fixture resources must close');
