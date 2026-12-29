import type { WorkStallRow } from '../../contracts/generated/ops.ts';

type Stall = Pick<WorkStallRow, 'kind' | 'reason'>;
export type StallTone = 'danger' | 'attention';
export type StallCause = { key: string; text: string; tone: StallTone };
/** `reasons`: the server's main reasons, each once (shown beside the cause); `refusals`: the per-host refusals behind them. */
export type StallGroup = { cause: StallCause; rows: WorkStallRow[]; reasons: string[]; refusals: string[] };

/** The reason a Live row gives for a stalled task. A kind it does not name keeps the server's own reason (owner, 2026-12-21). */
export function liveStallReason(stall: Stall): string {
  switch (stall.kind) {
    case 'host_offline': return stall.reason;
    case 'blocked': return 'Work blocked';
    case 'idle': return 'No recent activity';
    case 'question': return 'Answer overdue';
    default: return stall.reason || 'Stalled, cause not recorded';
  }
}

/** Where a start refusal lists its per-host reasons (go/coordinator/dispatch_home.go hostRefusalSeparator). */
export const REFUSALS = ' · Host refusals: ';

const WORDS: Record<string, string> = {
  start_refused: 'Starts refused',
  start_permission: 'Starts wait for permission',
  start_access: 'Starts wait for access',
  start_capacity: 'Starts wait for capacity',
  start_pending: 'Starts wait for a prerequisite',
  start_handout: 'Starts not taken by the host',
  host_offline: 'Host offline',
  run_waiting: 'The run waits',
  blocked: 'Work blocked',
  idle: 'No recent activity',
  question: 'Answer overdue',
  recovery_exhausted: 'Recovery lease expired without a result',
  delivery_proof: 'Waiting for change checks',
  review_replan: 'Replan awaits an owner decision, question not open',
};

/** Causes that wait on a person, a prerequisite or capacity rather than trouble: an overdue answer, a permission decision,
 * a gate, or full or busy hosts, spent quota, a pause or an update drain (a fleet working at its limit is healthy, OR-56). */
const WAITS = new Set(['question', 'start_permission', 'start_pending', 'start_capacity']);

// `cause` is missing on a row restored from a snapshot saved before the field existed.
export const isStartStall = (stall: { cause?: string }) => !!stall.cause?.startsWith('start_');

/** The first sentence of a stall's reason, without the per-host appendix: a worker's report can run to many lines, and a
 * heading says only what is wrong. The whole text stands beside it. */
export const stallHead = (reason: string) => reason.split(REFUSALS)[0].split(/\.\s+(?=\p{Lu})/u)[0].replace(/\.$/, '').trim();

/** The cause a stall is grouped under: its typed cause in words; a cause without words (`other`, handoff, silent, system) keeps the first sentence of the server's reason. */
export function liveStallCause(stall: WorkStallRow): StallCause {
  const cause = stall.cause ?? 'other';
  // Amber when the stall waits on a person or a prerequisite; red for trouble (OR-56).
  const tone = WAITS.has(cause) ? 'attention' : 'danger';
  const known = WORDS[cause];
  if (known) return { key: cause, text: known, tone };
  const reason = (stall.reason ?? '').split(REFUSALS)[0];
  return { key: cause + ':' + stall.kind + ':' + reason, text: stallHead(reason) || 'Stalled, cause not recorded', tone };
}

/** The lines behind a cause, each once: the server's main reasons (the text before the host appendix) unless the cause
 * already says them, and, for refused starts, the per-host refusals of the appendix. */
function causeLines(cause: StallCause, rows: readonly WorkStallRow[]) {
  const reasons = new Set<string>(), refusals = new Set<string>();
  for (const row of rows) {
    const [head, appendix] = (row.reason ?? '').split(REFUSALS);
    if (head && head.replace(/\.$/, '').trim() !== cause.text) reasons.add(head);
    // Only placement that reached the hosts has host refusals; a gate before placement never shows them.
    if (appendix && cause.key === 'start_refused') for (const part of appendix.split(' · ')) refusals.add(part);
  }
  return { reasons: [...reasons], refusals: [...refusals] };
}

/** One group per cause, the oldest cause first; the tasks of a group oldest first. */
export function groupStalls(stalls: readonly WorkStallRow[]): StallGroup[] {
  const by = new Map<string, { cause: StallCause; rows: WorkStallRow[] }>();
  for (const stall of stalls) {
    const cause = liveStallCause(stall), group = by.get(cause.key);
    if (group) group.rows.push(stall); else by.set(cause.key, { cause, rows: [stall] });
  }
  return [...by.values()].map(g => ({ ...g, rows: g.rows.toSorted((a, b) => a.since - b.since) }))
    .toSorted((a, b) => a.rows[0].since - b.rows[0].since)
    .map(g => ({ ...g, ...causeLines(g.cause, g.rows) }));
}
