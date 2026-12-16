// T-FLT-1127: every designer fixture page renders against the current app with no request the fixture does not answer.
// The designer capture (deploy/design-verifier/worker/render.mjs) blocks on an unmatched op request or an unmet required
// read, so a view that changes its requests while its fixture stays put fails only inside a Fleet design run. This check
// opens each case of scripts/app-originals-fixture.ts in every capture cell on the same synthetic site the designer
// uses, walks the same flow, waits for the landmark and a quiet network, and fails on anything the fixture missed.
// Run after `pnpm run app:bundle` (dist/app), with Playwright's Chromium installed.
import { readFileSync, readdirSync } from 'node:fs';
import { chromium } from 'playwright';
import { openSite } from '../../deploy/design-verifier/worker/site.mjs';
import { captureMatrix } from '../../packages/ui/scripts/capture-scene.mjs';
import { appOriginalsFixture, historyFixture, liveFixture, projectSetupFixture, systemAccessFixture }
  from '../../scripts/app-originals-fixture.ts';

const app = new URL('../../dist/app/', import.meta.url).pathname;
const files = {};
const record = name => { files['/' + name] = readFileSync(app + name).toString('base64'); };
record('index.html');
for (const dir of ['assets', 'manifests']) for (const name of readdirSync(app + dir)) {
  if (!name.endsWith('.map')) record(dir + '/' + name);
}

// The same steps as render.mjs for the flows the fixtures use.
async function walk(page, scenario, origin) {
  const at = route => page.waitForURL(origin + route, { waitUntil: 'domcontentloaded' });
  if (scenario.flow === 'history-filters') {
    await at(scenario.start);
    const history = page.locator('[data-ui=history]');
    const steps = [['Widen: remove Lab', '/history'],
      ['Runs', '/history?kind=run', true], ['Failed', '/history?kind=run&outcome=failed', true]];
    for (const [label, target, pressed] of steps) {
      await history.locator('[data-ui=history-list]').waitFor({ state: 'visible' });
      await history.getByRole('button', { name: label, exact: true }).click();
      await at(target);
      await history.getByRole('button', { name: label, exact: true, pressed }).waitFor({ state: pressed ? 'visible' : 'hidden' });
    }
  } else {
    await at(scenario.target);
  }
  if (scenario.flow === 'task-details') {
    await page.locator('[data-ui=detail]').getByRole('tab', { name: 'Details', exact: true }).click();
    await page.locator('[data-ui=detail]').getByRole('tabpanel', { name: 'Details', exact: true }).waitFor();
  }
  await page.locator(scenario.landmark).waitFor({ state: 'visible' });
}

const fixtures = [['app', appOriginalsFixture], ['setup', projectSetupFixture], ['live', liveFixture],
  ['access', systemAccessFixture], ['history', historyFixture]];
const failures = [];
const browser = await chromium.launch();
try {
  for (const [name, fixture] of fixtures) for (const { scopeKey, scenario } of fixture.cases) for (const cell of captureMatrix) {
    const label = `${name} ${scopeKey} ${cell.viewport} ${cell.theme}`;
    const site = await openSite(files, scenario, true);
    const context = await browser.newContext({ viewport: { width: cell.width, height: cell.height }, deviceScaleFactor: 1,
      colorScheme: cell.theme, reducedMotion: 'reduce', locale: 'en-US', timezoneId: 'UTC', serviceWorkers: 'block' });
    const errors = [];
    let last = Date.now();
    try {
      const page = await context.newPage();
      page.setDefaultTimeout(10_000);
      page.on('pageerror', error => errors.push(error.message));
      page.on('request', () => { last = Date.now(); });
      await page.clock.setFixedTime(fixture.clock);
      await page.goto(site.origin + scenario.start);
      try {
        await walk(page, scenario, site.origin);
      } catch (error) {
        errors.push('route or landmark: ' + error.message.split('\n')[0]);
      }
      // Reads that start after the landmark (lazy panels, follow-up reads) count too: wait for a quiet second.
      for (const deadline = Date.now() + 8_000; Date.now() - last < 1_000 && Date.now() < deadline;) await page.waitForTimeout(200);
    } finally {
      await context.close();
      await site.close();
    }
    const unmatched = [...site.unmatched], unmet = site.unmet(), missing = [...site.missing];
    if (unmatched.length || site.unmatchedOmitted() || unmet.length || missing.length || errors.length)
      failures.push(`${label}: ${JSON.stringify({ unmatched, unmet, missing, errors })}`);
    else console.log(`ok ${label}`);
  }
} finally {
  await browser.close();
}
if (failures.length) {
  console.error('Designer fixtures no longer answer what the views request (update scripts/app-originals-fixture.ts):\n' +
    failures.join('\n'));
  process.exit(1);
}
