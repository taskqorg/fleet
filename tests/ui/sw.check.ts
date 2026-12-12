import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import type { RequestListener } from 'node:http';
import { setTimeout as delay } from 'node:timers/promises';
import type { Browser } from 'playwright';

export function shellWorkerFixture() {
  let cleanup = false;
  let signedOut = false;
  const stub = readFileSync('app/sw-disabled.js');
  const intercept: RequestListener = (request, response) => {
    if (request.url === '/sw.js' && cleanup) {
      response.writeHead(200, { 'content-type': 'text/javascript', 'cache-control': 'no-store' }).end(stub);
    } else if (request.url === '/cdn-cgi/access/logout') {
      signedOut = true;
      response.writeHead(302, { location: '/questions' }).end();
    } else if (request.url?.startsWith('/api/') && signedOut) {
      response.writeHead(401, { 'content-type': 'application/json' }).end('{}');
    }
  };
  return { intercept, shipCleanup: () => { cleanup = true; } };
}

export async function checkShellWorker(browser: Browser, origin: string, fixture: ReturnType<typeof shellWorkerFixture>) {
  const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
  page.setDefaultTimeout(15_000);
  try {
    const questions = origin + '/questions';
    const route = questions + '??signin=keep&probe=a%20b~#kept';
    await page.goto(route);
    await page.waitForFunction(() => navigator.serviceWorker.ready);
    await page.evaluate(url => history.replaceState({ probe: 'kept' }, '', url), route.replace('#', '&_fleet_update=1#'));
    assert.equal((await page.reload())?.fromServiceWorker(), false, 'network bypass on the first tab update reload');
    await page.waitForURL(route);
    assert.equal(await page.evaluate(() => history.state?.probe), 'kept');

    const warm = await page.goto(questions);
    assert.ok(warm?.fromServiceWorker(), 'the warm Questions launch uses the shell worker');
    assert.ok(await page.evaluate(async () => {
      const entry = document.querySelector<HTMLScriptElement>('script[type=module]')?.src;
      return !!entry && (await caches.match(entry))?.ok;
    }), 'the hashed entry is cached with the shell');

    const signin = await page.goto(route.replace('#', '&signin=1#'));
    assert.equal(signin?.fromServiceWorker(), false, 'network bypass for sign-in');
    await page.waitForURL(route);
    await page.locator('.rail .rail-user-b').click();
    const logout = page.waitForResponse(origin + '/cdn-cgi/access/logout');
    await page.getByRole('menuitem', { name: 'Logout', exact: true }).click();
    const access = await logout;
    assert.equal(access.status(), 302);
    assert.equal(access.fromServiceWorker(), false, 'the Access logout redirect comes from the network');
    await page.getByText('Session expired', { exact: true }).waitFor();
    assert.equal(await page.evaluate(async () => {
      const entries = await Promise.all((await caches.keys()).map(async key => (await caches.open(key)).keys()));
      return entries.flat().some(request => new URL(request.url).pathname.startsWith('/api'));
    }), false, 'API responses never enter Cache Storage');

    await page.evaluate(() => caches.open('unrelated'));
    fixture.shipCleanup();
    await page.evaluate(async () => {
      const registration = await navigator.serviceWorker.getRegistration();
      if (!registration) throw new Error('Expected an active shell worker before shipping the cleanup stub');
      await registration.update();
    });
    const cleanupDeadline = Date.now() + 15_000;
    // Playwright waitForFunction stops on a truthy Promise even if the Promise resolves to false.
    while (await page.evaluate(async () => !!(await navigator.serviceWorker.getRegistration()))) {
      assert.ok(Date.now() < cleanupDeadline, 'the cleanup stub unregisters the worker');
      await delay(50);
    }
    assert.deepEqual(await page.evaluate(() => caches.keys()), ['unrelated']);
    const after = await page.goto(questions);
    assert.equal(after?.fromServiceWorker(), false, 'the cleanup stub restores network launches');
    console.log('    Shell worker: warm launch, auth and update bypass, and pre-release cleanup passed');
  } finally {
    await page.close();
  }
}
