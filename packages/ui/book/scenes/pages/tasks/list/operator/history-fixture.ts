import { NOW } from '../../../../../clock.ts';
import type { Ops } from '../../../../../../src/index.ts';
import { experiment, experimentId, experimentPath } from '../lab/lab-fixture.ts';
import { events, task } from './fixture.ts';

export type HistoryRequest = Ops['history_view']['request'];
type Entry = Ops['history_view']['reply']['entries'][number];
export type HistoryKind = Entry['kind'];
export type HistoryRow = Entry & { key: string; owner?: string; code?: string };

export const pageSize = 18;
export const historyKinds = [
  { id: 'all', label: 'All' }, { id: 'run', label: 'Runs' }, { id: 'task', label: 'Tasks' },
  { id: 'question', label: 'Questions' }, { id: 'lab', label: 'Lab' },
  { id: 'settings', label: 'Settings' }, { id: 'access', label: 'Access' },
] as const;
export const scopeKeys = ['section', 'taskId', 'sessionId', 'hostId', 'botId', 'experimentId'] as const;
export type ScopeKey = typeof scopeKeys[number];
export const scopes: readonly { id: string; label: string; key?: ScopeKey; value?: string }[] = [
  { id: 'all', label: 'All activity' },
  { id: 'work', label: 'Work', key: 'section', value: 'work' },
  { id: 'lab', label: 'Lab', key: 'section', value: 'lab' },
  { id: 'system', label: 'System', key: 'section', value: 'system' },
  { id: 'task', label: 'T-FLT-8137 · Navigation research', key: 'taskId', value: 'T-FLT-8137' },
  { id: 'conversation', label: 'C-FLT-8147 · Failed conversation', key: 'sessionId', value: 'C-FLT-8147' },
  { id: 'host', label: 'sample-linux', key: 'hostId', value: 'sample-linux' },
  { id: 'bot', label: 'HAL0', key: 'botId', value: 'B-FLT-8149' },
  { id: 'experiment', label: experiment.title, key: 'experimentId', value: experimentId },
];
const row = (o: Partial<HistoryRow> & Pick<HistoryRow, 'key' | 'kind' | 'verb' | 'title' | 'at'>): Omit<HistoryRow, 'seq'> => ({
  firstAt: o.at, n: 1, outcome: 'info', section: 'work', subject: o.key, actor: 'Fixture operator', projectId: 'FLT',
  taskId: null, sessionId: null, hostId: null, botId: null, experimentId: null, detail: null, ...o,
});
const questions = {
  'question-event': { code: 'Q-FLT-8135', verb: 'asked', title: 'Review the navigation research result', taskId: 'T-FLT-8137', outcome: 'failed' },
  'question-answered': { code: 'Q-FLT-8182', verb: 'answered', title: 'Confirm the fixture handoff', taskId: 'T-FLT-8137', outcome: 'ok' },
  'question-withdrawn': { code: 'Q-FLT-8183', verb: 'withdrawn', title: 'Retired fixture question', taskId: 'T-FLT-8137', outcome: 'stopped' },
  'question-older': { code: 'Q-FLT-8184', verb: 'asked', title: 'Confirm the older navigation receipt', taskId: 'T-FLT-8137', outcome: 'waiting' },
} as const;
type KnownQuestion = keyof typeof questions;
const legacy = events.map((e, index) => {
  const at = e.id.startsWith('older-') ? e.at - 86_400_000 : e.at;
  if (e.id === 'question-event') return row({ key: e.id, kind: 'question', at, ...questions[e.id] });
  if (e.task) return row({ key: e.id, kind: 'task', outcome: 'failed', verb: 'failed', at, title: 'T-FLT-8137 · Navigation research', taskId: 'T-FLT-8137', owner: task });
  return row({ key: e.id, kind: e.kind, outcome: e.failed ? 'failed' : 'ok', at,
    verb: e.kind === 'question' ? e.failed ? 'asked' : 'answered' : e.failed ? 'failed' : 'completed',
    title: e.text.replace(/^(?:Question (?:answered|delivery failed)|Task (?:finished|failed)):\s*/, ''),
    taskId: index % 3 === 0 ? 'T-FLT-8185' : 'T-FLT-8137',
    code: e.kind === 'question' ? 'Q-FLT-' + (99200 + index) : undefined,
  });
});
const extras = (['question-answered', 'question-withdrawn', 'question-older'] as const).map((key, index) =>
  row({ key, kind: 'question', at: NOW - 90_000_000 - 250_000 * index, ...questions[key] }));
const sample = [
  ...legacy, ...extras,
  row({ key: 'run-event', kind: 'run', verb: 'ended', outcome: 'failed', title: 'Navigation replay run', at: NOW - 70_000,
    taskId: 'T-FLT-8137', sessionId: 'C-FLT-8147', botId: 'B-FLT-8149', n: 3, actor: 'Fixture runner' }),
  row({ key: 'lab-event', kind: 'lab', verb: 'decided', outcome: 'ok', section: 'lab', title: experiment.title,
    projectId: 'ARC', at: NOW - 90_000, experimentId, owner: experimentPath }),
  row({ key: 'settings-event', kind: 'settings', verb: 'changed', section: 'system', title: 'Sample runtime setting', at: NOW - 120_000,
    hostId: 'sample-linux', projectId: null }),
  row({ key: 'access-event', kind: 'access', verb: 'reviewed', section: 'system', title: 'Sample access record', at: NOW - 150_000,
    projectId: null }),
].sort((a, b) => b.at - a.at).map((e, index): HistoryRow => ({ ...e, seq: 1000 - index }));

export function historyRequest(q: URLSearchParams): HistoryRequest {
  const request: HistoryRequest = { limit: pageSize };
  const kind = historyKinds.find(item => item.id === q.get('kind'))?.id;
  if (kind && kind !== 'all') request.kinds = [kind];
  if (q.get('outcome') === 'failed') request.outcome = 'failed';
  const section = q.get('section');
  if (section === 'work' || section === 'lab' || section === 'system') request.section = section;
  for (const key of scopeKeys) if (key !== 'section' && q.has(key)) request[key] = q.get(key)!;
  return request;
}
export function historyRows(request: HistoryRequest) {
  return sample.filter(e =>
    (!request.kinds || request.kinds.includes(e.kind)) &&
    (!request.outcome || request.outcome === e.outcome) &&
    scopeKeys.every(key => !request[key] || e[key] === request[key]) &&
    (request.before === undefined || e.seq < request.before));
}
export function historyPage(request: HistoryRequest, restoredSize = 0) {
  const found = historyRows(request);
  const rows = found.slice(0, restoredSize || request.limit || pageSize);
  return { rows, next: rows.length < found.length ? rows.at(-1)!.seq : null };
}

// This historical question read resolves the selected event and exact question subject. It never reads the open queue.
export function questionRecord(e: HistoryRow, role: string) {
  if (role === 'denied' || role === 'unavailable' || !e.code) return null;
  const known = questions[e.key as KnownQuestion];
  return { code: e.code, title: e.title, taskId: e.taskId, state: e.verb, actor: e.actor, at: e.at,
    answer: known?.verb === 'answered' ? 'Confirmed in the fixture' : undefined };
}
