import test from 'node:test';
import assert from 'node:assert/strict';
import { parityFailures, shownNumber } from './live-parity.ts';

test('equal and within 1% pass', () => {
  assert.deepEqual(parityFailures([{ label: 'runs', shown: 718, expected: 720 }, { label: 'done', shown: 74, expected: 74 }]), []);
});
test('a deliberately divergent fixture fails', () => {
  assert.equal(parityFailures([{ label: 'runs', shown: 0, expected: 718 }]).length, 1);
  assert.equal(parityFailures([{ label: 'runs', shown: 700, expected: 718 }]).length, 1);
});
test('a true zero must show zero; a reason replaces an unavailable number', () => {
  assert.deepEqual(parityFailures([{ label: 'failed', shown: 0, expected: 0 }]), []);
  assert.equal(parityFailures([{ label: 'failed', shown: 1, expected: 0 }]).length, 1);
  assert.deepEqual(parityFailures([{ label: 'spend', shown: null, reason: 'No price for 3 runs', expected: null }]), []);
  assert.equal(parityFailures([{ label: 'spend', shown: null, expected: 12 }]).length, 1);
  assert.equal(parityFailures([{ label: 'spend', shown: 0, expected: null }]).length, 1);
});
test('figure text reads as a number', () => {
  assert.equal(shownNumber('718'), 718);
  assert.equal(shownNumber('7.2k'), 7200);
  assert.equal(shownNumber('–'), null);
  assert.equal(shownNumber('1.2e-7, month $0'), 1.2e-7);
  assert.equal(shownNumber('5e-7'), 5e-7);
  assert.equal(shownNumber('-3, UTC day'), -3);
});

test('figure names read from /live are compared with the source by label', async () => {
  const { readFigures } = await import('./live-parity.ts');
  const source = { 'Agent runs today': 718, 'Spend today': null, 'Tasks done today': 74 };
  const good = ['Agent runs today: 718, UTC day', 'Spend today: unknown, No price for 3 runs', 'Tasks done today: 74, local day'];
  assert.deepEqual(parityFailures(readFigures(good, source)), []);
  const zeros = ['Agent runs today: 0, UTC day', 'Spend today: 0', 'Tasks done today: 74'];
  assert.equal(parityFailures(readFigures(zeros, source)).length, 2);
  assert.equal(parityFailures(readFigures(['Spend today: unknown'], { 'Spend today': null })).length, 1);
  assert.equal(parityFailures(readFigures([], { 'Agent runs today': 5 })).length, 1);
  assert.equal(shownNumber('100, month 1.2k, UTC day'), 100);
  assert.equal(parityFailures(readFigures(['Tokens today: 100, month 1.2k, UTC day'], { 'Tokens today': 100 })).length, 0);
});

test('a lower bound passes up to the source and a stale mark does not hide the number', async () => {
  const { readFigures } = await import('./live-parity.ts');
  assert.deepEqual(parityFailures(readFigures(['Tasks done today: at least 60, at least, newest 200 read · local day'], { 'Tasks done today': 74 })), []);
  assert.equal(parityFailures(readFigures(['Tasks done today: at least 90, local day'], { 'Tasks done today': 74 })).length, 1);
  assert.deepEqual(parityFailures(readFigures(['Agent runs today: 718, UTC day, stale'], { 'Agent runs today': 718 })), []);
  assert.equal(parityFailures(readFigures(['Agent runs today: 0, UTC day, stale'], { 'Agent runs today': 718 })).length, 1);
});

test('a lower bound far under the source, or 0 against a positive source, fails', () => {
  assert.equal(parityFailures([{ label: 'failed', shown: 0, expected: 31, atLeast: true }]).length, 1);
  assert.equal(parityFailures([{ label: 'failed', shown: 10, expected: 31, atLeast: true }]).length, 1);
  assert.deepEqual(parityFailures([{ label: 'failed', shown: 18, expected: 31, atLeast: true }]), []);
});
test('busy slots may move by the slack between the page and the source read', () => {
  assert.deepEqual(parityFailures([{ label: 'working', shown: 3, expected: 2, slack: 1 }]), []);
  assert.equal(parityFailures([{ label: 'working', shown: 4, expected: 2, slack: 1 }]).length, 1);
  assert.equal(parityFailures([{ label: 'working', shown: 1, expected: 0 }]).length, 1);
});

test('a failing psql never prints the password, the user or the URL', async () => {
  const { mkdtempSync, writeFileSync, chmodSync } = await import('node:fs');
  const { tmpdir } = await import('node:os');
  const { join } = await import('node:path');
  const { dbNumbers, pgEnv, scrubSecrets } = await import('./live-parity.ts');
  const dir = mkdtempSync(join(tmpdir(), 'parity-psql-'));
  // A stand-in psql that fails and echoes everything it was given, the way a careless tool might.
  const fake = join(dir, 'psql');
  writeFileSync(fake, '#!/bin/sh\necho "FATAL: password authentication failed for user $PGUSER password $PGPASSWORD host $PGHOST args $*" >&2\nexit 2\n');
  chmodSync(fake, 0o755);
  const url = 'postgres://reader:Sup3rS3cret%21@db.internal:5432/fleet?sslmode=require';
  assert.deepEqual(pgEnv(url), { PGHOST: 'db.internal', PGPORT: '5432', PGUSER: 'reader', PGPASSWORD: 'Sup3rS3cret!', PGDATABASE: 'fleet', PGSSLMODE: 'require' });
  let message = '';
  try { dbNumbers(url, { 'Agent runs today': 'SELECT 1' }, fake); } catch (e) { message = String((e as Error).message); }
  assert.match(message, /psql failed/);
  for (const secret of ['Sup3rS3cret', 'reader', 'postgres://']) assert.ok(!message.includes(secret), `${secret} leaked: ${message}`);
  assert.equal(scrubSecrets('Command failed: psql postgres://u:p@h/db'), 'Command failed: psql postgres://[redacted]@h/db');
});
