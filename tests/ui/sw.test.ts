// Verify the build embeds the shell and its hashed assets without precaching any other app route.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { existsSync, readFileSync, readdirSync } from 'node:fs';

test('service worker build inventory and cleanup switch', { skip: !existsSync('dist/app/sw.js') && 'run pnpm run build first' }, () => {
  const sw = readFileSync('dist/app/sw.js', 'utf8');
  if (process.env.FLEET_APP_SHELL_CACHE === '0') {
    assert.equal(sw, readFileSync('app/sw-disabled.js', 'utf8'));
    return;
  }
  const precache = JSON.parse(sw.match(/^const PRECACHE = (.*);$/m)?.[1] ?? 'null');
  const integrity = (path: string) => 'sha256-' + createHash('sha256').update(readFileSync('dist/app/' + path)).digest('base64');
  assert.deepEqual(precache, [
    ['/home', integrity('index.html')],
    ...readdirSync('dist/app/assets').sort().map(name => ['/assets/' + name, integrity('assets/' + name)]),
  ]);
});
