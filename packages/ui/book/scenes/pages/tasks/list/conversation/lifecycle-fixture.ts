import { sourceCode, targetCode, sourceTitle, targetTitle } from '../steering/paths.ts';
import type { SessionOrigin, StateOf } from '../../../../../../src/index.ts';

export type SessionState = StateOf<'session'>;
export type Conversation = {
  code: string;
  title: string;
  state: SessionState;
  origin: SessionOrigin;
  project: 'fleet' | 'archive' | null;
  sharedWithFleet?: boolean;
  archived?: boolean;
  step?: boolean;
  activity: number;
  created: number;
  summary: string;
  synthetic?: boolean;
  parent?: string;
  strategy?: 'fork' | 'fresh' | 'handoff';
};

export const identity = {
  failed: 'C-FLT-8147', archived: 'C-FLT-8166', research: 'C-FLT-8161', bot: 'C-FLT-8145',
  recipient: 'C-FLT-8162', earlier: 'C-FLT-8163', missing: 'C-FLT-8167',
  denied: 'C-FLT-8168', fresh: 'C-FLT-8169', handoff: 'C-FLT-8170', fork: 'C-FLT-8171',
} as const;

export const homeEntry = '/home?conversation-entry=1';
export const scenarioPaths = {
  list: '/conversations',
  failed: '/conversations/C-FLT-8147?state=failed',
  archived: '/conversations/C-FLT-8166?archived=1',
  handoff: '/conversations/C-FLT-8147?panel=handoff',
  context: '/conversations/C-FLT-8147?panel=context',
  unavailable: '/conversations/C-FLT-8167',
  denied: '/conversations/C-FLT-8168?pilot=denied',
  home: '/home/C-FLT-8147',
} as const;

const fleet = { project: 'fleet' as const };
const person = { ...fleet, origin: 'person' as const };
const rows: Conversation[] = [
  { ...person, code: identity.failed, title: 'Check a sample publishing connection', state: 'failed', activity: 5, created: 10, summary: 'Preparation failed · sample connection unavailable' },
  { ...person, code: identity.archived, title: 'Проверка отчёта и вывод', state: 'succeeded', activity: 2, created: 2, archived: true, summary: 'Independent pricing verification' },
  { ...person, code: 'C-FLT-8172', title: 'Pricing verification follow-up', state: 'succeeded', activity: 3, created: 3, archived: true, summary: 'Companion verification · sample wording' },
  { ...person, code: identity.research, title: 'Research conversation entry points and session state', state: 'succeeded', activity: 19, created: 12, summary: 'Contextual navigation report retained' },
  { ...person, code: identity.recipient, title: 'Task reply conversation', state: 'idle', activity: 17, created: 11, summary: 'Resolved reply destination' },
  { ...person, code: identity.earlier, title: 'Earlier task reply conversation', state: 'succeeded', activity: 6, created: 7, summary: 'Previous reply destination' },
  { ...fleet, code: identity.bot, title: 'HAL0', state: 'succeeded', origin: 'bot', activity: 18, created: 4, summary: 'Direct bot conversation' },
  { ...fleet, code: 'C-FLT-8173', title: 'Review a retained Fleet result', state: 'running', origin: 'task', activity: 23, created: 15, summary: 'Evidence review · sample wording' },
  { ...fleet, code: 'C-FLT-8174', title: 'Verify a Fleet delivery', state: 'running', origin: 'task', activity: 24, created: 18, summary: 'Delivery in progress · sample wording' },
  { code: 'C-ARC-8146', title: 'ARC PM', project: 'archive', sharedWithFleet: true, state: 'succeeded', origin: 'bot', activity: 22, created: 8, summary: 'Cross-project view membership · sample wording' },
  { code: 'C-ARC-8175', title: 'ARC automation activity', project: 'archive', sharedWithFleet: true, state: 'succeeded', origin: 'trigger', activity: 21, created: 9, summary: 'Automation · sample wording' },
  { ...fleet, code: 'C-FLT-8176', title: 'Lab agent step', state: 'failed', origin: 'lab', step: true, activity: 4, created: 1, summary: 'Hidden step · sample wording' },
  { ...fleet, code: 'C-FLT-8177', title: 'Lab evidence analysis', state: 'failed', origin: 'lab', step: true, activity: 7, created: 6, summary: 'Hidden step · sample wording' },
  { ...fleet, code: 'C-FLT-8178', title: 'Collect pipeline evidence', state: 'succeeded', origin: 'pipeline', step: true, activity: 10, created: 8, summary: 'Pipeline step', synthetic: true },
];

const examples = [
  ['Review Fleet access evidence', 'waiting', 'task'],
  ['Gather deployment release notes', 'idle', 'telegram'],
  ['Summarize retained screenshots', 'succeeded', 'person'],
  ['Check result lookup from the work area', 'succeeded', 'fork'],
  ['Read back scope on the task routes', 'idle', 'person'],
  ['Record task-board progress', 'succeeded', 'trigger'],
  ['Review question and answer routes', 'preparing', 'task'],
  ['Check a filtered list after refresh', 'succeeded', 'person'],
  ['Compare two conversation entry paths', 'cancelled', 'person'],
  ['Collect the latest project summary', 'succeeded', 'bot'],
  ['Review one unstaged prototype', 'succeeded', 'person'],
  ['Inspect the local draft behavior', 'succeeded', 'person'],
] as const;

export const conversations: Conversation[] = [
  ...rows,
  ...examples.map(([title, state, origin], i): Conversation => ({
    code: 'C-FLT-' + (990020 + i), title, state, origin, project: i === 1 ? null : 'fleet',
    activity: 8 + i * 1.1, created: 5 + i, summary: '', synthetic: true,
  })),
];

export const forkChildren: Conversation[] = [
  { ...fleet, code: identity.fresh, title: 'Sample connection · fresh context', state: 'idle', origin: 'fork', activity: 26, created: 25, summary: 'Carries retained context and your next instruction', synthetic: true, parent: identity.failed, strategy: 'fresh' },
  { ...fleet, code: identity.handoff, title: 'Sample connection · handoff', state: 'idle', origin: 'fork', activity: 27, created: 26, summary: 'Context handoff to the alternate profile', synthetic: true, parent: identity.failed, strategy: 'handoff' },
  { ...fleet, code: identity.fork, title: 'Sample connection · fork', state: 'idle', origin: 'fork', activity: 28, created: 27, summary: 'Separate continuation from the source', synthetic: true, parent: identity.failed, strategy: 'fork' },
];

export const dataset: Conversation[] = [...conversations, ...forkChildren,
  { ...fleet, code: sourceCode, title: sourceTitle, state: 'running', origin: 'task',
    activity: 25, created: 24, summary: 'The source is pinned. I’ll retain the review notes and keep the draft separate.', synthetic: true },
  { ...fleet, code: targetCode, title: targetTitle, state: 'idle', origin: 'fork', activity: 26,
    created: 25, summary: 'Portable intent is available for review when a handoff was staged here.', synthetic: true, parent: sourceCode, strategy: 'handoff' },
];
export const lookupConversation = (code: string) => dataset.find(record => record.code === code);
export const projectName = (p: Conversation['project']) => p === 'fleet' ? 'Fleet' : p === 'archive' ? 'ARC' : 'No project';
export const originNames: Record<SessionOrigin, string> = {
  person: 'Person', trigger: 'Trigger', task: 'Task', telegram: 'Telegram', fork: 'Fork',
  pipeline: 'Pipeline', lab: 'Lab', bot: 'Bot',
};
export type Actor = 'operator' | 'viewer';
export type Action = 'retry' | 'handoff' | 'fresh' | 'fork' | 'unarchive';
export const actionNames: Record<Action, string> = {
  retry: 'Retry last message', handoff: 'Hand off to another agent', fresh: 'Start fresh with context', fork: 'Fork', unarchive: 'Unarchive',
};
