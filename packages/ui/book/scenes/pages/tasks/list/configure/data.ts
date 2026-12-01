import { gitlabPrTitle, now, prTitle, projectId, taskId } from './model.ts';
import type { WorkBoardGetReply } from './swarm-contract.ts';
import { samples } from '../result-formats/fixture.ts';
import { resultPath, screenshotPath } from './paths.ts';
import type { FixtureBoard } from './swarm-panel.tsx';

export type DeliveryItem = {
  number: number; title: string; stage: 'installed' | 'mq_wait' | 'pr_open';
  project: 'TST' | 'QAY'; id: string; isDraft?: boolean; autoMergeEnabled?: boolean;
};

const receiptBytes = new TextEncoder().encode('Synthetic delivery receipt.\n');
export const receipt = {
  id: '00000000-0000-4000-8000-000000000202', code: 'R-TST-1', path: resultPath,
  name: 'Delivery receipt result', mediaType: 'text/plain', label: 'Plain text',
  size: receiptBytes.length, bytes: receiptBytes, src: '',
};
export const screenshot = {
  ...samples.png,
  id: '00000000-0000-4000-8000-000000000203', code: 'R-TST-2', path: screenshotPath,
  name: 'Harbor waterline screenshot',
};
export const swarmArtifacts = [receipt, screenshot];
export const deliveryItems: DeliveryItem[] = [
  ...Array.from({ length: 24 }, (_, i) => {
    const number = 41 - i;
    return {
      number, title: number === 40 ? 'Retain release checks' : number === 41 ? prTitle : number === 39 ? 'Draft Harbor receipt' : 'Fixture receipt check ' + number,
      stage: number === 40 ? 'installed' as const : number === 39 ? 'pr_open' as const : 'mq_wait' as const,
      ...(number === 39 ? { isDraft: true, autoMergeEnabled: false } : {}), project: 'TST' as const, id: 'example~harbor~' + number,
    };
  }),
  { number: 82, title: gitlabPrTitle, stage: 'mq_wait', project: 'QAY', id: 'example~quay~82' },
];

const board: WorkBoardGetReply = {
  scopeKind: 'task', scopeId: taskId, projectId, headSeq: 4,
  roster: [{
    memberName: 'Receipt worker', role: 'worker', threadId: '', sessionId: null, executionId: null,
    state: 'running', harness: 'codex', model: null, hostId: null, startedAt: +now, endedAt: null,
    durationMs: null, tokensInput: null, tokensOutput: null, cost: [], lastPostSeq: 4,
  }],
  messages: ([
    ['brief', 'Check the build and queue independently.'],
    ['blocker', 'Coordinator installation has no receipt.'],
    ['done', 'The synthetic queue receipt was retained.'],
    ['screenshot', 'Synthetic waterline screenshot attached to the receipt check.'],
  ] as const).map(([kind, text], index) => ({
    id: 'configure-board-' + (index + 1), projectId, scopeKind: 'task', scopeId: taskId,
    seq: index + 1, threadId: '', authorMember: 'Receipt worker', authorRole: 'worker',
    authorSessionId: null, authorExecutionId: null, kind, mentions: [], text, artifactId: kind === 'done' ? receipt.id : kind === 'screenshot' ? screenshot.id : null, payload: {}, createdAt: +now,
  })),
  summary: { threadsTotal: 0, threadsByStatus: {}, tasksTotal: 0, tasksByStatus: {}, membersTotal: 1,
    membersByState: { running: 1 }, messagesTotal: 4, blockersCount: 1, screenshotsCount: 1, harnessCounts: { codex: 1 } },
};
const empty: WorkBoardGetReply = { ...board, roster: [], messages: [], headSeq: 0,
  summary: { ...board.summary, membersTotal: 0, membersByState: {}, messagesTotal: 0, blockersCount: 0, screenshotsCount: 0, harnessCounts: {} } };

export function taskBoard(mode: string): FixtureBoard {
  if (mode === 'unavailable') return { error: 'Fixture board source is unavailable', reload: () => {} };
  return { data: mode === 'empty' ? empty : board };
}
