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
});
