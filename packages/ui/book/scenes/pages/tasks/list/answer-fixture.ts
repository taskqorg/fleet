import { createSignal } from 'solid-js';
import { deliveryAuthorityChoices, useAnswer, type OpenQuestionRow, type QuestionAnswerFacts } from '../../../../../src/index.ts';
import { now, routes as r } from './context-fixture.ts';

const acceptance = {
  id: 'pilot-question', code: 'Q-FLT-8135', text: 'Accept the result of: Review sample navigation between related records',
  kind: 'acceptance', options: ['accepted', 'rejected'], artifactIds: ['R-FLT-8136'],
  acceptance: { taskCode: 'T-FLT-8137', summary: 'Offer evidence · Markdown' },
} satisfies OpenQuestionRow;
const authority = {
  id: 'fixture-authority', code: 'Q-FLT-8138', text: 'Who should review the blocked handoff?',
  kind: 'operator_decision', options: { deliveryAuthority: true, choices: ['Keep with Fleet', 'Return to reviewer'] },
} satisfies OpenQuestionRow;
const ordinary = {
  id: 'fixture-ordinary', code: 'Q-FLT-8139', text: 'What should I check before handing this back?',
  kind: 'agent_question', options: ['Check the return path', 'Check phone layout'],
} satisfies OpenQuestionRow;
const keyRequest = {
  id: 'fixture-key', code: 'Q-FLT-8140', text: 'Supply the key for the example connection.',
  kind: 'secret', options: { connection: 'example-connection-fixture' },
} satisfies OpenQuestionRow;
const current = { access: 'recipient', lifecycle: 'open' } satisfies QuestionAnswerFacts;
const offer = { ...current, offer: 'current', acceptance: { accept: 'allowed', reject: 'allowed' } } satisfies QuestionAnswerFacts;
const rejectOnly = { accept: 'unknown', reject: 'allowed' } as const;
const decisionUnknown = { accept: 'unknown', reject: 'unknown' } as const;

export type AnswerCase = { id: string; label: string; q: OpenQuestionRow; recipient: string; facts: QuestionAnswerFacts; cases: string[] };
export const answerCases: AnswerCase[] = [
  { id: 'authority', label: 'Authority decision', q: authority, recipient: 'Fleet owner', facts: current, cases: ['DB-HOME-QUESTIONS', 'DB-CONV-WAITING', 'DB-QUESTION-ELIGIBLE-OPTION'] },
  { id: 'acceptance', label: 'Current acceptance', q: acceptance, recipient: 'Fleet task approver', facts: offer, cases: ['DB-QUESTION-PRECISE-LINK', 'DB-QUESTION-ELIGIBLE-OPTION', 'DB-HOME-QUESTIONS', 'DB-CONV-WAITING'] },
  { id: 'typed', label: 'Ordinary reply', q: ordinary, recipient: 'Project operator', facts: current, cases: ['DB-HOME-QUESTIONS', 'DB-CONV-WAITING'] },
  { id: 'nonrecipient', label: 'Different recipient', q: authority, recipient: 'Fleet owner', facts: { ...current, access: 'nonrecipient' }, cases: ['DB-QUESTION-NONRECIPIENT', 'DB-HOME-QUESTIONS', 'DB-CONV-WAITING'] },
  { id: 'denied', label: 'Answer denied', q: acceptance, recipient: 'Fleet task approver', facts: { ...offer, access: 'denied' }, cases: ['DB-QUESTION-READONLY-VIEWER', 'DB-HOME-QUESTIONS', 'DB-CONV-WAITING'] },
  { id: 'withdrawn', label: 'Withdrawn question', q: acceptance, recipient: 'Fleet task approver', facts: { ...offer, lifecycle: 'withdrawn' }, cases: ['DB-QUESTION-WITHDRAWN', 'DB-QUESTION-STALE-OFFER'] },
  { id: 'superseded', label: 'Superseded offer', q: acceptance, recipient: 'Fleet task approver', facts: { ...offer, offer: 'superseded', acceptance: decisionUnknown }, cases: ['DB-QUESTION-STALE-OFFER'] },
  { id: 'stale-reject', label: 'Superseded offer · Reject authorized', q: acceptance, recipient: 'Fleet task approver',
    facts: { ...current, offer: 'superseded', acceptance: rejectOnly }, cases: ['DB-QUESTION-STALE-OFFER'] },
  { id: 'unknown-offer-reject', label: 'Offer unverified · Reject authorized', q: acceptance, recipient: 'Fleet task approver',
    facts: { ...current, offer: 'unknown', acceptance: rejectOnly }, cases: ['DB-QUESTION-STALE-OFFER'] },
  { id: 'unknown-authority', label: 'Decision authority unverified', q: acceptance, recipient: 'Fleet task approver',
    facts: { ...current, offer: 'current', acceptance: decisionUnknown }, cases: ['DB-QUESTION-STALE-OFFER', 'DB-QUESTION-READONLY-VIEWER'] },
  { id: 'key', label: 'Masked key request', q: keyRequest, recipient: 'Connection owner', facts: current, cases: ['DB-QUESTION-KEY-REQUEST'] },
  { id: 'projection-gap', label: 'Incomplete projection', q: { ...ordinary, kind: undefined }, recipient: 'Unverified', facts: { ...current, access: 'unknown' }, cases: ['DB-CONV-WAITING'] },
];

export type AnswerSurface = 'compact' | 'task' | 'transcript';
export const answerSurfaces: Array<{ id: AnswerSurface; label: string }> = [
  { id: 'compact', label: 'Compact card' },
  { id: 'task', label: 'Task decision' },
  { id: 'transcript', label: 'Conversation transcript' },
];
export const answerRoute = (surface: AnswerSurface, item: AnswerCase) => {
  const prefix = surface === 'compact' ? '/home?' : `${surface === 'task' ? r.questionTask : r.thread}?question=${item.q.code}&`;
  return prefix + 'answers=' + item.id;
};

export function answerCaseFor(path: string, surface: AnswerSurface) {
  return answerCases.find(item => path === answerRoute(surface, item));
}

/** Fixture adapters mirror the projections' field shapes. The transcript joins only an exact record. */
export function fixtureAnswerRecord(item: AnswerCase, surface: AnswerSurface): OpenQuestionRow {
  const q = item.q;
  if (surface === 'compact') {
    const labels = deliveryAuthorityChoices(q.options);
    return labels ? { ...q, options: labels, deliveryAuthority: true } : q;
  }
  if (surface === 'transcript') {
    const block = { questionId: q.id, text: q.text, options: q.options };
    const candidate = item.id === 'projection-gap' ? authority : q;
    if (candidate.id !== block.questionId) return { id: block.questionId, code: q.code, text: block.text, options: block.options };
    return { ...candidate, text: block.text, options: block.options };
  }
  return q;
}

type FixtureReply = { answer: string; answeredBy: string; recordedAt: number; delivery: 'pending' | 'delivered' };
type Flight = { unknown: () => void; reject: (error: Error) => void; settle: (reply: FixtureReply) => void; answer: string };

export function fixtureAnswers() {
  const pending = new Map<string, Flight>();
  const [delivered, setDelivered] = createSignal<Record<string, boolean>>({});
  const answers = useAnswer<FixtureReply>({
    online: () => true,
    answer: (id, answer, unknown) => new Promise((settle, reject) => pending.set(id, { answer, unknown, reject, settle })),
    addKey: async () => { throw new Error('Key submission is disabled in this fixture.'); },
  });
  const unknown = (id: string) => pending.get(id)?.unknown();
  const refuse = (id: string) => {
    pending.get(id)?.reject(new Error('The coordinator refused this simulated answer.'));
    pending.delete(id);
  };
  const record = (id: string, by: string) => {
    const flight = pending.get(id);
    if (!flight) return;
    flight.settle({ answer: flight.answer, answeredBy: by, recordedAt: now, delivery: 'pending' });
    pending.delete(id);
  };
  const deliver = (id: string) => setDelivered(current => ({ ...current, [id]: true }));
  return { answers, unknown, refuse, record, deliver, delivered: (id: string) => delivered()[id] === true };
}

export type FixtureAnswers = ReturnType<typeof fixtureAnswers>;
