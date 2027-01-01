// Pure task row activity and duration-evidence derivation for Tasks (T-FLT-33).
// Separates task age (first execution start) from current active execution evidence. A long run is judged against the
// list's peers (work facts, peerFence), never against a fixed duration.
import { age, duration } from '../../packages/ui/src/format.ts';
import type { RunWork } from '../../contracts/generated/ops.ts';
import type { TaskRow as ContractTaskRow } from '../../contracts/generated/ops.ts';
import vocabulary from '../../contracts/vocabulary.json' with { type: 'json' };
import type { Harness } from '../../packages/ui/src/registry.ts';
import { finishedStates, type Life } from '../../packages/ui/src/states.ts';

export const TERMINAL_TASK_STATES = finishedStates.task;
/** Matches coordinator ruleStuck (30m) for judging whether active execution contact is stale. */
export const ACTIVE_EXECUTION_STALE_MS = 30 * 60 * 1000;

export type TaskFactsInput = Pick<
  ContractTaskRow,
  | 'state'
  | 'startedAt'
  | 'stateAt'
  | 'agent'
  | 'lastAgent'
  | 'executions'
  | 'openQuestions'
  | 'activeState'
  | 'activeStartedAt'
  | 'activeObservation'
  | 'activeLastSeenAt'
  | 'activeStalled'
>;

export type ActiveRunStatus =
  | { kind: 'none' }
  | { kind: 'preparing'; startedAt: number | null }
  | { kind: 'active'; startedAt: number }
  | { kind: 'stale'; startedAt: number | null; lastSeenAt: number }
  | { kind: 'stalled'; startedAt: number | null; lastSeenAt: number | null }
  | { kind: 'unconfirmed'; startedAt: number | null; lastSeenAt: number | null };

export type TaskFactsSummary = {
  terminal: boolean;
  openQuestions: number;
  executions: number;
  taskAgeAt: number | null;
  stateAgeAt: number | null;
  showTaskAge: boolean;
  active: ActiveRunStatus;
  runningHarness: Harness | null;
};

export function parseMs(v: string | number | null | undefined): number | null {
  if (v === null || v === undefined) return null;
  const n = typeof v === 'number' ? v : Date.parse(v);
  return Number.isFinite(n) ? n : null;
}

const HARNESS_IDS = new Set<string>(vocabulary.harnesses.map(h => h.id));
const isHarness = (h: string | null | undefined): h is Harness => !!h && HARNESS_IDS.has(h);

export function isUnconfirmedActiveTask(t: Pick<TaskFactsInput, 'state' | 'activeState' | 'activeObservation'>): boolean {
  if (TERMINAL_TASK_STATES.includes(t.state as (typeof TERMINAL_TASK_STATES)[number])) return false;
  return (t.activeState === 'preparing' || t.activeState === 'running') && t.activeObservation === 'unconfirmed';
}

export function describeTaskFacts(t: TaskFactsInput, now: number): TaskFactsSummary {
  const terminal = TERMINAL_TASK_STATES.includes(t.state as (typeof TERMINAL_TASK_STATES)[number]);
  const taskAgeAt = parseMs(t.startedAt);
  const stateAgeAt = parseMs(t.stateAt);
  const hasActive = !terminal && (t.activeState === 'preparing' || t.activeState === 'running');

  let active: ActiveRunStatus = { kind: 'none' };
  if (hasActive) {
    const startedAt = parseMs(t.activeStartedAt);
    const lastSeenAt = parseMs(t.activeLastSeenAt);
    if (t.activeObservation === 'unconfirmed') {
      active = { kind: 'unconfirmed', startedAt, lastSeenAt };
    } else if (t.activeStalled) {
      active = { kind: 'stalled', startedAt, lastSeenAt };
    } else if (t.activeState === 'preparing') {
      active = { kind: 'preparing', startedAt };
    } else if (lastSeenAt !== null && now - lastSeenAt >= ACTIVE_EXECUTION_STALE_MS) {
      active = { kind: 'stale', startedAt, lastSeenAt };
    } else if (lastSeenAt === null && startedAt !== null && now - startedAt >= ACTIVE_EXECUTION_STALE_MS) {
      active = { kind: 'stale', startedAt, lastSeenAt: startedAt };
    } else if (startedAt !== null && lastSeenAt !== null) {
      active = { kind: 'active', startedAt };
    } else {
      active = { kind: 'preparing', startedAt };
    }
  }

  // Show task age on non-terminal tasks unless a single active run shares the exact same start time.
  const sameAsSingleActiveRun =
    active.kind === 'active' && taskAgeAt !== null && Math.abs(active.startedAt - taskAgeAt) < 60_000;
  const showTaskAge = taskAgeAt !== null && !terminal && !sameAsSingleActiveRun;

  return {
    terminal,
    openQuestions: t.openQuestions ?? 0,
    executions: t.executions ?? 0,
    taskAgeAt,
    stateAgeAt,
    showTaskAge,
    active,
    runningHarness: hasActive && isHarness(t.agent) ? t.agent : null,
  };
}

export function runWorkText(work: RunWork | null | undefined, now: number): string | undefined {
  if (!work) return undefined;
  if (work.state === 'unknown') return 'Worktree observation unavailable';
  if (work.lastChange && work.lastChangeAt != null) {
    return `Last landed change: ${work.lastChange}, ${age(work.lastChangeAt, now).long}`;
  }
  const until = work.ended ? work.checkedAt : now;
  const elapsed = duration(Math.max(0, until - work.since) / 1000).long;
  return work.nothingDelivered ? `Nothing delivered after ${elapsed}` : `Nothing landed since start, ${elapsed}`;
}

/** The task's own capability refusal can be shown verbatim to the project reader. */
export const capabilityWaitReason = (task?: { outcome?: ContractTaskRow['outcome'] }) =>
  task?.outcome?.waitKind === 'placement_task_capability' ? task.outcome.reason ?? undefined : undefined;

/** The recorded kinds of a start's wait (preparingStallReason) that a host cannot end. */
const START_WAITS: Record<string, string> = { placement_task_capability: 'Waiting', permission: 'Waiting for permission', auth: 'Waiting for an eligible login' };
/** What a task without an active run waits for, and its dot (pages/live.md, In work). Only a question that Home
 *  counts as this person's (asksYou) reads "Waiting for you"; any other wait has the neutral dot, except a start that no host takes. Undefined: it does not wait, its state says enough. */
export function taskWait(t: Pick<ContractTaskRow, 'state'> & Partial<Pick<ContractTaskRow, 'waitReason' | 'openQuestions' | 'asksYou' | 'outcome'>>): { life: Life; label: string } | undefined {
  if (t.asksYou) return { life: 'waiting', label: 'Waiting for you' };
  if (t.outcome?.state === 'waiting') return { life: 'waiting', label: START_WAITS[t.outcome.waitKind ?? ''] ?? 'Waiting for a host' };
  const neutral = (label: string) => ({ life: 'queued' as const, label });
  if (t.state === 'held') return neutral('Held'); // its life is waiting too, and nobody has to act
  if (t.state !== 'waiting' && t.state !== 'in_progress') return undefined;
  if (t.openQuestions || t.waitReason === 'question') return neutral('Waiting for an answer'); // of a bot, the coordinator or another person
  // The coordinator's own reasons read "awaiting <what> (<who>)"; any other text stands as it is.
  const reason = (t.waitReason ?? '').replace(/ \(.*\)$/, ''), waitsFor = reason.startsWith('awaiting ') ? reason.slice(9) : '';
  if (t.outcome?.state === 'delivered' && t.outcome.proof === 'cannot_be_proven') return neutral('Delivered · cannot be proven' + (waitsFor && `, waiting for ${waitsFor}`));
  if (t.outcome?.state === 'delivered' && t.outcome.proof !== 'proven' && t.outcome.proof !== 'not_checked') return neutral('Delivered · unproven, waiting for live proof');
  if (t.state === 'in_progress') return neutral('In progress · idle');
  if (t.waitReason === 'dependency') return neutral('Waiting for another task');
  if (t.waitReason === 'delivered') return neutral('Delivered, waiting for acceptance');
  return neutral(!reason ? 'Waiting' : waitsFor ? `Waiting for ${waitsFor}` : `Waiting: ${reason}`);
}

/** An open task past its run mark with no active run (task_get, task_page runBudgetRuns). */
export function runBudgetText(runs: number | null | undefined): string | undefined {
  return runs != null ? `needs a look (${runs} runs so far)` : undefined;
}

/** A Live task row's work-status line: the look it needs first, then the latest run's work; none when both are absent. */
export function liveWorkStatus(runs: number | null | undefined, work: string | undefined): string | undefined {
  return [runBudgetText(runs), work].filter(Boolean).join(' · ') || undefined;
}
