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
