import { test } from 'node:test';
import assert from 'node:assert/strict';
import { routeLines, type RouteRow } from '../../packages/ui/src/patterns/route-lines.ts';

const now = Date.parse('2026-12-14T19:00:00Z');
const row = (o: Partial<RouteRow>): RouteRow => ({ host: 'windows', agentKind: 'claude', account: 'a1', project: 'fleet', state: 'healthy', share: 100, lastCause: '', ...o });

test('one line per route that is not healthy, worst first, then the healthy count', () => {
  const lines = routeLines([
    row({ host: 'pds18-native', state: 'suspect', share: 50, lastCause: 'host-checkout' }),
    row({}), row({ project: 'cs' }),
    row({ state: 'down', share: 0, lastCause: 'host-remote', nextCheckAt: '2026-12-14T19:04:00Z' }),
  ], now, { account: id => id === 'a1' ? 'Claude Max' : undefined });
  assert.deepEqual(lines.map(l => [l.name, l.fact, l.tone, l.trouble]), [
    ['windows · claude · Claude Max · fleet', 'down · host-remote · next check 4m', 'danger', true],
    ['pds18-native · claude · Claude Max · fleet', 'suspect · host-checkout', 'attention', false],
    ['2 routes healthy', 'all work', 'success', false],
  ]);
});
test('recovering shows its share; a due or missing check says so; no route observed is no line', () => {
  assert.equal(routeLines([row({ state: 'recovering', share: 25, lastCause: 'run-lost' })], now)[0].fact, 'recovering 25% · run-lost');
  assert.equal(routeLines([row({ state: 'down', lastCause: 'host-remote', nextCheckAt: '2026-12-14T18:59:00Z' })], now)[0].fact, 'down · host-remote · check due');
  assert.equal(routeLines([row({ state: 'down', lastCause: '' })], now)[0].fact, 'down · cause unknown · no check scheduled');
  assert.equal(routeLines([row({ account: 'c9349999-x' })], now).length, 1);
  assert.deepEqual(routeLines([], now), []);
});
