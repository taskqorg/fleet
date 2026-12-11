import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import type { RequestListener } from 'node:http';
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
    await page.goto(origin + '/home');
    await page.waitForFunction(async () => (await navigator.serviceWorker.getRegistration())?.active?.state === 'activated');
    const questions = origin + '/questions';
    const warm = await page.goto(questions);
    assert.ok(warm?.fromServiceWorker(), 'the warm Questions launch uses the shell worker');
    assert.ok(await page.evaluate(async () => {
      const entry = document.querySelector<HTMLScriptElement>('script[type=module]')?.src;
      return !!entry && (await caches.match(entry))?.ok;
    }), 'the hashed entry is cached with the shell');

    for (const query of ['_fleet_update=1', 'signin=1']) {
      const fresh = await page.goto(questions + '?probe=1&' + query + '#kept');
      assert.equal(fresh?.fromServiceWorker(), false, 'network bypass for ' + query);
      await page.waitForURL(questions + '?probe=1#kept');
    }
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
    await page.evaluate(async () => (await navigator.serviceWorker.getRegistration())?.update());
    await page.waitForFunction(async () => !(await navigator.serviceWorker.getRegistration()));
    assert.deepEqual(await page.evaluate(() => caches.keys()), ['unrelated']);
    const after = await page.goto(questions);
    assert.equal(after?.fromServiceWorker(), false, 'the cleanup stub restores network launches');
    console.log('    Shell worker: warm launch, auth and update bypass, and pre-release cleanup passed');
  } finally {
    await page.close();
  }
}
