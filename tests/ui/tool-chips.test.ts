import { test } from 'node:test';
import assert from 'node:assert/strict';
import { displayToolText, foldBlocks, toolChips, toolKind, callTarget } from '../../packages/ui/src/controls/tool-fold.ts';

// Conversations v2 (owner pick c2): a step's calls show as chips per kind; HAL0's turns mixed shell, Fleet and artifact calls.
test('tool kinds', () => {
  const kinds = Object.fromEntries(['commandExecution', 'Bash', 'Read', 'apply_patch', 'Grep', 'webSearch', 'web_search', 'artifact_save',
    'contextCompaction', 'questions_list', 'mcp__fleet__task_get', 'mcp__brilliant__edit', 'TodoWrite'].map(n => [n, toolKind(n)]));
  assert.deepEqual(kinds, {
    commandExecution: 'shell', Bash: 'shell', Read: 'files', apply_patch: 'edits', Grep: 'search', webSearch: 'web', web_search: 'web',
    artifact_save: 'results', contextCompaction: 'context', questions_list: 'fleet', mcp__fleet__task_get: 'fleet', mcp__brilliant__edit: 'edits', TodoWrite: 'other',
  });
});

test('a target names a code, never a bare UUID', () => {
  assert.equal(callTarget({ taskId: '398183a2-0923-40b6-ad4f-7a8a544a79ba', code: 'T-FLT-64' }), 'T-FLT-64');
  assert.equal(callTarget({ sessionId: '1e289036-e602-41b7-a0c4-70eb9412bb3a' }), '');
});

test('chips count calls and failures; a recovered failure leaves the line quiet', () => {
  const tool = (key: string, name: string, state: string, input: unknown = {}) => ({ kind: 'tool' as const, key, name, state, input, output: state === 'failed' ? { error: 'path must be inside' } : null, startedAt: 0, endedAt: 1000, executionId: 'e' });
  const rows = foldBlocks([
    { ...tool('1:0', 'artifact_save', 'failed', { path: '/tmp/a.png' }), gapClass: 'sandbox-write' },
    tool('1:1', 'artifact_save', 'completed', { path: 'a.png' }),
    tool('1:2', 'commandExecution', 'completed', { command: 'ls' }),
    tool('1:3', 'artifact_save', 'completed', { path: 'b.md' }),
  ] as never);
  const line = rows[0] as Extract<(typeof rows)[number], { kind: 'tools' }>;
  assert.equal(line.state, 'done');
  assert.deepEqual(toolChips(line.calls).map(c => [c.label, c.n, c.failed]), [['Results', 3, 1], ['Shell', 1, 0]]);
  const normalExit = { ...tool('2:0', 'commandExecution', 'failed', { command: 'rg pattern' }), exitCode: 1 };
  const failedLine = foldBlocks([normalExit] as never)[0] as typeof line;
  assert.equal(failedLine.state, 'done');
  assert.deepEqual(toolChips(failedLine.calls).map(c => [c.failed, c.nonZero]), [[0, 1]]);
  const gapLine = foldBlocks([{ ...normalExit, gapClass: 'missing-command:rg', exitCode: 127 }] as never)[0] as typeof line;
  assert.equal(gapLine.state, 'failed');
  assert.deepEqual(toolChips(gapLine.calls).map(c => [c.failed, c.nonZero]), [[1, 0]]);
});


test('quiet conversations keep ordinary and Fleet Review placement waits visible', () => {
  const b = { kind: 'boundary', key: '1:0', executionId: 'e', state: 'preparing' } as const;
  const capacity = { ...b, waitDetail: 'The fixture host is at concurrency limit (6/6 active)' };
  const wait = { ...b, reviewPending: true, waitDetail: 'Waiting for a reviewer. Eligible hosts are busy.' };
  const chosen = { ...b, state: 'running' as const, reviewNote: 'Auto chose Codex GPT-6.2 Sol.' };
  assert.deepEqual(foldBlocks([capacity, wait, chosen]), [capacity, wait, chosen]);
});

test('expanded tool text hides UUIDs embedded in JSON, errors and paths', () => {
  const uuid = '12345678-1111-4111-8111-A00000000001';
  assert.equal(displayToolText(JSON.stringify({ sessionId: uuid, related: [uuid, 'T-FLT-64'] })),
    '{"sessionId":"identifier hidden","related":["identifier hidden","T-FLT-64"]}');
  assert.equal(displayToolText(`Could not read result_${uuid}.json`), 'Could not read result_identifier hidden.json');
});
