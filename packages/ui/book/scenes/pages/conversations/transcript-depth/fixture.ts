import type { Thread } from "../../../../../src/index.ts";
import { NOW } from '../../../../clock.ts';

export const subject = 'Export readiness';
export const bot = 'Release bot';
export const question = 'Should the preview release include exports?';
export const now = NOW;
export const calls = {
  read: { input: 'Read release notes', output: 'Found six release notes. One item needs a decision.' },
  check: { input: 'Check sample export', output: 'Sample export timed out. The remaining output is outside this preview.' },
} as const;
export const blocks: Parameters<typeof Thread>[0]["blocks"] = [
  { kind: 'text', key: '1:0', role: 'operator', by: 'Sam', at: now - 180000, markdown: 'Review the release notes and flag anything that needs a decision.' },
  { kind: 'tool', key: '2:0', name: 'Read release notes', state: 'done', callId: 'read', target: 'Release notes', toolKind: 'files', startedAt: now - 177000, endedAt: now - 176000 },
  { kind: 'tool', key: '2:1', name: 'Check sample export', state: 'failed', callId: 'check', target: 'Sample export', toolKind: 'shell', startedAt: now - 175000, endedAt: now - 172000 },
  { kind: 'boundary', key: '3:0', executionId: 'fixture-failed', state: 'failed', startedAt: now - 177000, endedAt: now - 172000, failure: 'Sample export timed out' },
  { kind: 'text', key: '4:0', role: 'agent', by: bot, at: now - 90000, markdown: 'The notes are ready. I flagged the sample export in the checklist.' },
  { kind: 'result', key: '5:0', artifactIds: ['fixture-result'], artifacts: [{ id: 'fixture-result', name: 'Release checklist.pdf', mediaType: 'application/pdf', size: 18400 }] },
];
