// Requirement: a pasted key reaches the connection store only. Risk: it is written into the answer, which agents read.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { useAnswer } from '../../packages/ui/src/answer.ts';

test('useAnswer: a key goes to addKey only, never to the answer write', async () => {
  const sent: string[] = [];
  const a = useAnswer({ online: () => true, answer: async (_id, x) => { sent.push('answer:' + x); return x; }, addKey: async (_id, c, v) => { sent.push(`key:${c}:${v}`); } });
  await a.addKey({ id: 'k', options: { connection: 'openai' } }, 'sk-test');
  assert.deepEqual(sent, ['key:openai:sk-test']);
  assert.equal(a.answered('k')?.answer, 'key added');
});
