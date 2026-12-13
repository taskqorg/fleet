// Requirement: fleet-error-tracking.md, Browser tunnel: a request the browser cancels with its document (a transport
// failure or an interrupted 2xx body after pagehide or within LEAVING_MS of beforeunload) is not reported; the same
// failure while the document stays is. Risk: every page load an agent's browser abandons files Bugsink errors
// (FLEET-WEB-12 bot_list, 508 events by 2026-12-13, P-925).
import { test } from 'node:test';
import assert from 'node:assert/strict';

const sent: string[] = [];
let appFetch: (url: string, init?: RequestInit) => Promise<unknown> = async () => { throw new TypeError('Failed to fetch'); };
const events = new EventTarget();
Object.assign(globalThis, {
  window: globalThis, addEventListener: events.addEventListener.bind(events), removeEventListener: events.removeEventListener.bind(events),
  dispatchEvent: events.dispatchEvent.bind(events),
  fetch: async (url: unknown, init?: RequestInit) => {
    if (String(url).includes('/api/errors')) { sent.push(String(init?.body)); return new Response('{}', { status: 200 }); }
    return appFetch(String(url), init);
  },
});
for (const [name, value] of Object.entries({
  document: { baseURI: 'https://fleet.test/', addEventListener() {}, removeEventListener() {}, visibilityState: 'visible' },
  location: { origin: 'https://fleet.test', href: 'https://fleet.test/', pathname: '/' },
})) Object.defineProperty(globalThis, name, { configurable: true, value });

const { fleetFetch, reportFleetReply } = await import('../../app/src/errors.ts');
const { flush } = await import('@sentry/browser');
const reported = async () => { await flush(2000); return sent.splice(0).filter(body => body.includes('"request-edge"')).length; };
const read = { redirect: 'manual' } as const;

test('a transport failure while the document stays is reported; one while it leaves is not', async () => {
  await assert.rejects(fleetFetch('bot_list', '/api/ops/bot_list', { ...read }), TypeError);
  assert.equal(await reported(), 1, 'the document stays');

  // A 2xx body that fails to read while the document stays is reported too.
  const response = { status: 200, ok: true, type: 'basic', redirected: false, headers: new Headers() } as const;
  reportFleetReply('bot_list', response, undefined, undefined, { error: new TypeError('network error') });
  assert.equal(await reported(), 1, 'body read while the document stays');

  // A navigation asks to unload the document: the browser cancels its requests.
  events.dispatchEvent(new Event('beforeunload'));
  await assert.rejects(fleetFetch('bot_list', '/api/ops/bot_list', { ...read }), TypeError);
  reportFleetReply('bot_list', response, undefined, undefined, { error: new TypeError('network error') });
  assert.equal(await reported(), 0, 'after beforeunload');
  // A reply the caller cannot use is still a failure of the reply, leaving or not.
  reportFleetReply('bot_list', response, undefined, undefined, { error: new SyntaxError('not JSON') });
  assert.equal(await reported(), 1, 'json_parse while leaving');

  // The document is hidden for good.
  events.dispatchEvent(Object.assign(new Event('pagehide'), { persisted: false }));
  await assert.rejects(fleetFetch('bot_list', '/api/ops/bot_list', { ...read }), TypeError);
  assert.equal(await reported(), 0, 'after pagehide');
});
