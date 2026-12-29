import type { ProblemRow, ProblemUpdateRequest } from '../../../contracts/generated/ops.ts';

export const problemPath = (code: string) => `/system/problems/${encodeURIComponent(code)}`;

/** A problem's title: its first sentence without a generic lead ("Agents lack something: "), a link or the counts that
 * follow, at most 90 characters, cut between words. */
export function problemTitle(text: string): string {
  const body = text.replace(/^Agents lack something:\s*/, '');
  const s = (/^.*?(?<!\be\.g|\bi\.e)\.(\s|$)/.exec(body)?.[0] ?? body).replace(/\.\s*$/, '').trim() || body;
  const short = s.replace(/,\s*\d[\d,]* failures? in .*$/, '').replace(/:?\s*https?:\/\/.*$/, '') || s;
  return short.length > 90 ? `${short.slice(0, 87).replace(/\s+\S*$/, '')}…` : short;
}

export function problemDestination(p: Pick<ProblemRow, 'code' | 'data'>) {
  const data = p.data as { connection?: unknown; hostId?: unknown } | null | undefined;
  if (typeof data?.connection === 'string' && data.connection) {
    return { label: 'Open connection', href: `/system/connections/${encodeURIComponent(data.connection)}` };
  }
  if (typeof data?.hostId === 'string' && data.hostId) {
    return { label: 'Open host', href: `/system/hosts/${encodeURIComponent(data.hostId)}` };
  }
  return { label: 'Open problem', href: problemPath(p.code) };
}

export function problemWaitingOnYou(p: Pick<ProblemRow, 'state' | 'ownerBotId' | 'ownerPaused' | 'phase'>): boolean {
  return p.state === 'open' && (!p.ownerBotId || p.phase === 'escalated' || !!p.ownerPaused);
}

export function problemPausedOwnerLabel(p: Pick<ProblemRow, 'ownerPaused' | 'ownerName' | 'ownerBotId'>): string | undefined {
  if (!p.ownerPaused) return undefined;
  return `waiting on you: owner ${p.ownerName ?? p.ownerBotId ?? 'bot'} is paused`;
}

export function needsAttention(rows: readonly ProblemRow[]): ProblemRow[] {
  const urgent = (p: ProblemRow) => p.phase === 'stuck' || !p.ownerBotId || !!p.ownerPaused;
  return rows.filter(p => p.state === 'open' && p.phase !== 'snoozed' && p.severity !== 'info')
    .sort((a, b) => Number(b.severity === 'critical') - Number(a.severity === 'critical')
      || Number(urgent(b)) - Number(urgent(a)));
}

export function snoozeRequest(id: string, now: number, days?: 1 | 7): ProblemUpdateRequest {
  return days === undefined
    ? { id, phase: 'snoozed' }
    : { id, phase: 'snoozed', snoozedUntil: new Date(now + days * 86_400_000).toISOString() };
}
