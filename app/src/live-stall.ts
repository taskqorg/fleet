import type { WorkStallRow } from '../../contracts/generated/ops.ts';

type Stall = Pick<WorkStallRow, 'kind' | 'reason'>;
export type StallTone = 'danger' | 'attention';
export type StallCause = { key: string; text: string; tone: StallTone };
export type StallGroup = { cause: StallCause; rows: WorkStallRow[]; details: string[] };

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
const REFUSALS = ' · Host refusals: ';

const WORDS: Record<string, string> = {
  start_refused: 'Starts refused',
  start_pending: 'Starts waiting for a prerequisite',
  start_handout: 'Starts not taken by the host',
  host_offline: 'Host offline',
  run_waiting: 'The run waits',
  blocked: 'Work blocked',
  idle: 'No recent activity',
  question: 'Answer overdue',
  recovery_exhausted: 'Recovery lease expired without a result',
  delivery_proof: 'Waiting for delivery proof',
  review_replan: 'Replan awaits an owner decision, question not open',
};

// `cause` is missing on a row restored from a snapshot saved before the field existed.
export const isStartStall = (stall: { cause?: string }) => !!stall.cause?.startsWith('start_');

/** The cause a stall is grouped under: its typed cause in words; a cause without words (`other`, handoff, silent, system) keeps the server's reason. */
export function liveStallCause(stall: WorkStallRow): StallCause {
  const cause = stall.cause ?? 'other';
  const tone = cause === 'question' || cause === 'start_pending' ? 'attention' : 'danger';
  const known = WORDS[cause];
  if (known) return { key: cause, text: known, tone };
  const reason = stall.reason.split(REFUSALS)[0];
  return { key: cause + ':' + stall.kind + ':' + reason, text: reason || 'Stalled, cause not recorded', tone };
}

/** The lines behind a cause, each once: a start refusal's per-host reasons, else the distinct server reasons. */
function causeDetails(cause: StallCause, rows: readonly WorkStallRow[]): string[] {
  const lines = new Set<string>();
  for (const row of rows) {
    const [head, refusals] = row.reason.split(REFUSALS);
    if (head && head !== cause.text) lines.add(head);
    if (refusals) for (const part of refusals.split(' · ')) lines.add(part);
  }
  return [...lines];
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
    .map(g => ({ ...g, details: causeDetails(g.cause, g.rows) }));
}
