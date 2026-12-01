import type { EntityCardData } from '../../../../../src/index.ts';

export const fleet = 'https://fleet.example.invalid';
export const routes = {
  start: '/projects/contextual-pilot',
  projects: '/projects',
  project: '/projects/FLT',
  tasks: '/projects/FLT/tasks',
  task: '/projects/FLT/tasks/T-FLT-8159',
  questionTask: '/projects/FLT/tasks/T-FLT-8137',
  question: '/projects/FLT/tasks/T-FLT-8137?question=Q-FLT-8135',
  setup: '/projects/FLT/setup',
  results: '/projects/FLT/results',
  result: '/projects/FLT/results/R-FLT-8160',
  resultAlias: '/results/R-FLT-8160',
  conversations: '/conversations',
  thread: '/conversations/C-FLT-8161',
  message: '/conversations/C-FLT-8161?message=901230001%3A0',
  recipient: '/conversations/C-FLT-8162',
  earlierRecipient: '/conversations/C-FLT-8163',
  library: '/library',
  bot: '/library/bots/B-FLT-8149',
  botSettings: '/library/bots/B-FLT-8149?tab=settings',
  botConversation: '/conversations/C-FLT-8145',
} as const;

export const task = { code: 'T-FLT-8159', title: 'Prototype compact Questions queue and quick conversation start' };
export const question = { code: 'Q-FLT-8135', title: 'Accept the result of: Review sample navigation between related records' };
export const result = {
  id: 'pilot-image', kind: 'result', code: 'R-FLT-8160', title: 'questions-24-mobile-dark.png',
  state: 'stored', projectId: 'fleet', path: routes.result, mediaType: 'image/png',
  facts: [
    { label: 'Task', type: 'code', value: task.code },
    { label: 'Type', type: 'code', value: 'image/png' },
    { label: 'Size', type: 'bytes', value: '64200' },
  ],
} as EntityCardData;

export const now = Date.parse('2026-12-06T12:28:00Z');
export const openedAt = Date.parse('2026-12-06T11:41:30Z');
export const reportedAnswerTime = '18:52';

export type Grant = 'eligible' | 'agent' | 'noGrant' | 'answered' | 'withdrawn';
export const grants: Array<{ id: Grant; label: string; reason: string }> = [
  { id: 'eligible', label: 'Eligible person', reason: 'A person with the Fleet task action grant can answer while the offered result remains eligible.' },
  { id: 'agent', label: 'Agent', reason: 'Read only in this run. The answer tool is unavailable and accepting this result requires a person.' },
  { id: 'noGrant', label: 'Viewer', reason: 'Read only. Your current access can read this question. Answering requires the Fleet task action grant.' },
  { id: 'answered', label: 'Answered', reason: 'Read only. The answer is recorded with its author and time.' },
  { id: 'withdrawn', label: 'Withdrawn', reason: 'Read only. Fleet withdrew the offer.' },
];

export const priorMessages = [
  { who: 'operator', text: 'Check the entry points and report where the task loses its place.' },
  { who: 'agent', text: 'Project Overview and Conversations can open the same task transcript.' },
  { who: 'operator', text: 'Check which conversation receives a reply.' },
  { who: 'agent', text: 'The task composer resolves the current session separately from the conversation shown in the header.' },
  { who: 'agent', text: 'I checked the project, task and conversation links with the same access.' },
] as const;
