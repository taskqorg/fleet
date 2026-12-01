import type { Ops, Page } from '../../../../../../src/index.ts';
import { NOW } from '../../../../../clock.ts';
import { readinessAutomation, type RunFilter, type RunMode } from './paths.ts';

type Contract = Ops['bot_runs'];
export type Run = Contract['reply']['runs'][number];
export type Request = Contract['request'];
type Reply = Contract['reply'];
export type Cursor = { index: number; after: string }[];
export type RunPage = Page<Run,Cursor>;
export const botId = 'fixture-hal0';
const limit = 50;
const base: Pick<Run,'botId'|'projectId'|'botRevision'|'memoryRevision'|'sessionId'|'cause'|'state'|'observation'|'quiet'|'reason'|'sentBy'|'source'|'hostId'|'problem'|'linkedTaskIds'> = {
  botId, projectId: 'FLT', botRevision: 4, memoryRevision: 2, sessionId: null,
  cause: 'schedule', state: 'succeeded', observation: 'confirmed', quiet: false,
  reason: null, sentBy: null, source: 'schedule', hostId: null, problem: null, linkedTaskIds: [],
};
function fixture(index: number, fields: Partial<Run> = {}): Run {
  const id = 'bot-flt-run-' + (1000 + index);
  const at = new Date(NOW - index * 17 * 60_000).toISOString();
  return { ...base, id, executionId: id, createdAt: at, startedAt: at, endedAt: at, ...fields };
}
const rowCases: Partial<Run>[] = [
  { quiet: true, reason: 'The readiness check finished without a message.', sessionId: 'C-FLT-8147', linkedTaskIds: ['T-FLT-8148'],
    automation: { ...readinessAutomation, revision: 4 } },
  { state: 'skipped', reason: 'The bot was paused for this wake.', startedAt: null, endedAt: null },
  { state: 'queued', reason: 'Waiting for an eligible runner.', startedAt: null, endedAt: null },
  { state: 'failed', problem: 'The fixture runner lost contact during preparation.', sessionId: 'C-FLT-8147', linkedTaskIds: ['T-FLT-8148'] },
  { state: 'running', observation: 'unconfirmed', problem: 'The last reported state was Running. No later observation arrived.',
    endedAt: null, sessionId: 'C-FLT-8147', linkedTaskIds: ['T-FLT-8148'] },
  { state: 'waiting', cause: 'needs_you', source: 'needs_you', reason: 'A reply is needed.', endedAt: null },
  { state: 'running', endedAt: null },
  { state: 'cancelled', reason: 'The wake was stopped.' },
];
const runs = [
  ...Array.from({ length: 50 }, (_, i) => fixture(i + 1)),
  ...Array.from({ length: 50 }, (_, i) => fixture(i + 51, rowCases[i] ?? (i >= 8 && i < 15 ? { quiet: true } : {}))),
  ...Array.from({ length: 57 }, (_, i) => fixture(i + 101, { quiet: true, ...(i % 4 === 0 ? { observation: 'unconfirmed', reason: 'Completion was recorded. Later observation is unavailable.' } : {}) })),
  ...Array.from({ length: 57 }, (_, i) => fixture(i + 158, { state: 'failed', problem: 'The fixture runner did not finish preparation.',
    ...(i % 5 === 0 ? { observation: 'unconfirmed' } : {}) })),
  ...Array.from({ length: 56 }, (_, i) => fixture(i + 215, {
    state: 'succeeded', observation: 'unconfirmed', reason: 'The last recorded outcome remains unconfirmed.',
    ...(i < 3 ? { automation: { ...readinessAutomation, revision: 4 } } : {}),
  })),
];
export const runById = (id: string) => runs.find(run => run.executionId === id);
const cursor = (r: Run) => (3000 - Number(r.id.split('-').at(-1))) + ':' + r.id;
export function requestsFor(filter: RunFilter, mode: RunMode, automation: string | null = null): Request[] {
  const request = { botId, limit, ...(automation !== null ? { automationId: automation } : {}) };
  if (mode === 'window' || filter === 'all') return [request];
  if (filter === 'quiet') return [{ ...request, quiet: true }];
  if (filter === 'unconfirmed') return [{ ...request, observation: 'unconfirmed' }];
  if (filter === 'active') return (['queued','running','waiting'] as const).map(state => ({ ...request, state }));
  return [{ ...request, state: filter }];
}

export function matches(run: Run, filter: RunFilter) {
  return requestsFor(filter,'normal').some(req => matchRequest(run,req));
}
function matchRequest(run: Run, req: Request) {
  return (!req.botId || run.botId === req.botId) && (!req.state || run.state === req.state)
    && (req.automationId === undefined || run.automation?.id === req.automationId)
    && (!req.observation || run.observation === req.observation)
    && (req.quiet === undefined || run.quiet === req.quiet);
}

export function readBotRuns(req: Request, mode: RunMode): Reply {
  if (req.automationId !== undefined && req.automationId !== readinessAutomation.id) {
    throw new Error('This automation is unavailable in the selected bot.');
  }
  const after = req.after ? runs.findIndex(run => cursor(run) === req.after && matchRequest(run,req)) : -1;
  if (req.after && after < 0) throw new Error('This cursor does not belong to the selected scope.');
  const scoped = mode === 'empty' ? [] : runs.slice(after + 1).filter(run => matchRequest(run,req));
  const page = scoped.slice(0, req.limit ?? limit);
  const hasMore = scoped.length > page.length;
  return { runs: page, hasMore, ...(hasMore ? { nextAfter: cursor(page.at(-1)!) } : {}) };
}

export const causeLabel = (run: Run) => ({ manual:'Woken by hand', schedule:'Daily schedule', needs_you:'Needs you', message:'New message' })[run.cause];
export const runTitle = (run: Run) => run.automation?.name ?? causeLabel(run);
