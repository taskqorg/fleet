export const ledger = 'https://fleet.example.invalid/results/00000000-0000-4000-8000-000000000208';
export const task = '/projects/FLT/tasks/T-FLT-8137';
export const taskPreview = 'https://fleet.example.invalid/api/results/00000000-0000-4000-8000-000000000211/preview#' + task;
export const start = '/conversations/new';
export const detail = '/projects/FLT/tasks/T-FLT-8137?question=Q-FLT-8135';
export const exactPreview = 'https://fleet.example.invalid/api/results/00000000-0000-4000-8000-000000000211/preview#' + detail;
export const questionsPreview = 'https://fleet.example.invalid/api/results/00000000-0000-4000-8000-000000000212/preview#/questions?case=24';
export const quickStart = 'https://fleet.example.invalid/api/results/00000000-0000-4000-8000-000000000212/preview#/conversations/new?case=4&picker=open';

export const cases = {
  eligible: { label: 'Eligible', id: 'DB-QUESTION-ELIGIBLE-OPTION', reason: 'This fixture can open the precise question. No answer is collected here.' },
  denied: { label: 'Denied', id: 'DB-QUESTION-NONRECIPIENT', reason: 'This fixture cannot read or open the question.' },
  readonly: { label: 'Read only', id: 'DB-QUESTION-READONLY-VIEWER', reason: 'This fixture can read the event summary. It cannot open the eligible handoff or answer.' },
  unavailable: { label: 'Unavailable', id: 'DB-QUESTION-UNAVAILABLE', reason: 'The fixture could not resolve the question. The history event is still readable.' },
  empty: { label: 'Empty', id: 'DB-HOME-EMPTY-GROUPS', reason: 'There are no matching questions in this fixture.' },
} as const;
export type Grant = keyof typeof cases;
export const modes = Object.entries(cases).map(([id, item]) => ({ id, label: item.label }));

export type Event = { id: string; kind: 'question' | 'task'; failed: boolean; text: string; at: number; open?: true; task?: true };
const time = 1795780800000;
const jobs = ['delivery evidence', 'handoff notes', 'project setup', 'task result'];
const before: Event[] = Array.from({ length: 32 }, (_, i) => ({
  id: 'earlier-' + i,
  kind: i % 2 === 0 ? 'question' : 'task',
  failed: i % 3 !== 2,
  text: i % 2 === 0
    ? (i % 3 === 2 ? 'Question answered: ' : 'Question delivery failed: ') + jobs[i % jobs.length]
    : (i % 3 === 2 ? 'Task finished: ' : 'Task failed: ') + jobs[i % jobs.length],
  at: time - (i + 1) * 180_000,
}));
const question: Event = { id: 'question-event', kind: 'question', failed: true, text: 'Question delivery needs review', at: time - 33 * 180_000, open: true };
const after = before.map((event, i): Event => ({ ...event, id: 'older-' + i, at: event.at - 34 * 180_000 }));
const taskEvent: Event = { id: 'task-event', kind: 'task', failed: true, text: 'Task history · navigation research', at: time - 33 * 180_000, task: true };
export const events = [...before, question, taskEvent, ...after];
export const scenarioLinks = [
  ['DB-HOME-OVERVIEW', '/home'],
  ['DB-HOME-QUESTIONS', '/home?fixture=eligible'],
  ['DB-HOME-COMPOSER', start],
  ['DB-LIVE-OVERVIEW', '/live'],
  ['DB-LIVE-WALL', '/live?wall'],
  ['DB-HISTORY-ALL', '/history'],
  ['DB-HISTORY-FAILED', '/history?outcome=failed'],
  ['DB-HISTORY-QUESTION', '/history?kind=question'],
  ['DB-HISTORY-TASKS', '/history?kind=task'],
  ['DB-SHELL-LIVE-OBSERVATION', '/history?kind=task&observation=stale'],
  ['DB-TASK-DETAIL-DETAILS', task],
  ['DB-QUESTION-ELIGIBLE-OPTION', '/history?kind=question&fixture=eligible'],
  ['DB-QUESTION-STANDALONE', '/home?fixture=eligible'],
  ['DB-SHELL-DEEP-LINK-RETURN', '/history?kind=question&outcome=failed'],
  ['DB-QUESTION-PRECISE-LINK', detail],
  ['DB-QUESTION-NONRECIPIENT', '/history?kind=question&fixture=denied'],
  ['DB-QUESTION-READONLY-VIEWER', '/history?kind=question&fixture=readonly'],
  ['DB-QUESTION-UNAVAILABLE', '/history?kind=question&fixture=unavailable'],
  ['DB-HOME-EMPTY-GROUPS', '/home?fixture=empty'],
] as const;
