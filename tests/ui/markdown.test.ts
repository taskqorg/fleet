// Links in agent replies (packages/ui/src/markdown.ts): a javascript: link would run in the reader's session.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { SAFE_LINK } from '../../packages/ui/src/markdown.ts';

test('only http, https and mailto links are kept', () => {
  assert.ok(SAFE_LINK.test('https://x')); assert.ok(SAFE_LINK.test('mailto:a@b')); assert.ok(!SAFE_LINK.test('javascript:alert(1)')); assert.ok(!SAFE_LINK.test('data:text/html,x'));
});
