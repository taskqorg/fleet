import { NOW } from '../../../../../clock.ts';
import type { Question } from '../quick-fixture.ts';
import { linkedReview } from '../long-question.ts';
import { contextPath } from '../routes.ts';

type AnswerState = 'open' | 'retry' | 'answered' | 'withdrawn';
type Case = Omit<Question, 'choices'> & {
  choices: string[];
  addressed?: string;
  recipientReview?: { botAddressed: boolean; routing: string; authority: string };
  state?: AnswerState;
  answer?: string;
  actor?: string;
  answeredAt?: number;
  contextPaths?: { label: string; path: string }[];
};

const context = (path: string, code: string) => path + '?pilot=questions&question=' + code;
export const question720 = 'Q-FLT-8191';
export const question833 = 'Q-FLT-8135';
export const questionCases: Record<string, Case> = {
  [question720]: {
    code: question720, title: 'Confirm the next review instruction', prompt: 'What should the review cover next?',
    asked: NOW - 35 * 60_000, project: 'FLT', source: 'C-FLT-8192', sourceKind: 'conversation', asker: 'Preview review bot',
    kind: 'Decision', detail: ['Rehearsal of the observed typed-answer control. The prompt and fixture recipient are invented.'],
    choices: [], addressed: 'Preview operator',
    contextPaths: [
      { label: 'Conversation C-FLT-8192 · question rehearsal', path: context('/conversations/C-FLT-8192', question720) },
      { label: 'Task T-FLT-8185 · Details rehearsal', path: context('/projects/FLT/tasks/T-FLT-8185', question720) },
    ],
  },
  [question833]: {
    code: question833, title: 'Accept the navigation research result?',
    prompt: 'Accept the result of: Review sample navigation between related records',
    asked: NOW - 20 * 60_000, project: 'FLT', source: 'T-FLT-8137', sourceKind: 'task', asker: 'Preview review bot',
    kind: 'Acceptance', detail: ['One open acceptance with two options. This fixture supplies the audience and copies the control distinction.'],
    choices: ['Accept result', 'Request rework'], addressed: 'Fleet task reviewer · fixture',
    contextPaths: [{ label: 'Task T-FLT-8137 · Details rehearsal', path: context('/projects/FLT/tasks/T-FLT-8137', question833) }],
  },
  [linkedReview.code]: {
    code: linkedReview.code, title: linkedReview.title, prompt: linkedReview.prompt,
    asked: NOW - 48 * 60_000, project: 'FLT', source: 'T-FLT-8137', sourceKind: 'task', asker: 'Fleet',
    kind: 'Decision', detail: [linkedReview.summary], choices: linkedReview.choices, addressed: linkedReview.recipient,
    contextPaths: [{ label: 'Open full question in Task Details', path: contextPath(linkedReview.path) }],
  },
  'Q-FLT-8182': {
    code: 'Q-FLT-8182', title: 'Answered question · synthetic receipt', prompt: 'Is the review ready?',
    asked: NOW - 140 * 60_000, project: 'FLT', source: 'C-FLT-8193', sourceKind: 'conversation', asker: 'Preview review bot',
    kind: 'Decision', detail: [], choices: [], state: 'answered', answer: 'Ready for review', actor: 'Preview operator', answeredAt: NOW - 50 * 60_000,
  },
  'Q-FLT-8183': {
    code: 'Q-FLT-8183', title: 'Withdrawn question · synthetic receipt', prompt: 'Should the earlier draft proceed?',
    asked: NOW - 180 * 60_000, project: 'FLT', source: 'T-FLT-8194', sourceKind: 'task', asker: 'Preview review bot',
    kind: 'Acceptance', detail: [], choices: [], state: 'withdrawn',
  },
};

// These rows rehearse queue membership and read-only context with synthetic addresses.
export const recipientCases: Case[] = [{
  code: 'Q-FLT-8195', title: 'Choose the index refresh window', prompt: 'When should the review index refresh?',
  asked: NOW - 82 * 60_000, project: 'FLT', source: 'T-FLT-8185', sourceKind: 'task', asker: 'Fleet operator · fixture',
  kind: 'Decision', addressed: 'Index review bot · fixture',
  detail: ['The next refresh waits for a decision.'], choices: ['Next run', 'This evening'],
  recipientReview: { botAddressed: true, routing: 'Task decision',
    authority: 'Read only. This fixture decision is for the addressed bot.' },
}, {
  code: 'Q-FLT-8196', title: 'Confirm the handover checklist', prompt: 'Is the project handover checklist complete?',
  asked: NOW - 44 * 60_000, project: 'FLT', source: 'T-FLT-8137', sourceKind: 'task', asker: 'Fleet operator · fixture',
  kind: 'Decision', addressed: 'Fleet project maintainer · fixture',
  detail: ['The handover waits for a maintainer to review the checklist.'], choices: ['Complete', 'Needs review'],
  recipientReview: { botAddressed: false, routing: 'Task decision · No listed conversation',
    authority: 'Read only. The fixture reader is outside the recorded audience.' },
}];

export type { Case };
