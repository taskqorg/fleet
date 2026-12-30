import type { ProblemRow, ProblemUpdateRequest } from '../../../contracts/generated/ops.ts';
import { plural } from '../../../packages/ui/src/format.ts';
import { harnesses } from '../../../packages/ui/src/registry.ts';

export const problemPath = (code: string) => `/system/problems/${encodeURIComponent(code)}`;

/** A problem's title: its first sentence without a generic lead ("Agents lack something: "), a link or the counts that
 * follow, at most 90 characters, cut between words. */
export function problemTitle(text: string): string {
  const body = text.replace(/^Agents lack something:\s*/, '');
  const s = (/^.*?(?<!\be\.g|\bi\.e)\.(\s|$)/.exec(body)?.[0] ?? body).replace(/\.\s*$/, '').trim() || body;
  const short = s.replace(/,\s*\d[\d,]* failures? in .*$/, '').replace(/:?\s*https?:\/\/.*$/, '') || s;
  return short.length > 90 ? `${short.slice(0, 87).replace(/\s+\S*$/, '')}…` : short;
}

/** Schedule titles lead with the facts in Fleet's visible Problem messages, including older stored messages. */
export function returningProblemTitle(text: string): string {
  if (/^Reopened: this error issue was closed here as /.test(text)) return 'Bugsink · reopened';
  const issue = /^(?:A new error issue|A resolved error issue came back|A muted error issue passed its mute condition)(?: in Bugsink project [\w.-]+)? \(issue ([a-f0-9]{8})\)\./.exec(text);
  if (issue) return `Bugsink · ${issue[1]}`;

  const cleanup = /^(\d+) worktree teardowns on ([\w.-]+) reported a cleanup or recovery gap in the last day\./.exec(text);
  if (cleanup) return `${cleanup[2].replace(/-native$/, '').toUpperCase()} · ${plural(Number(cleanup[1]), 'cleanup gap')}`;

  const paid = /^The cost of \d+ paid uses of ([\w-]+) in the last \d+ days is incomplete\./.exec(text);
  const unpriced = paid && /\. No price, (\d+) times:/.exec(text);
  if (paid && unpriced) {
    const service = paid[1];
    const label = harnesses[service]?.label ?? service.split('-').map(word => word === 'ai' ? 'AI' : word.charAt(0).toUpperCase() + word.slice(1)).join(' ');
    return `${label} · ${plural(Number(unpriced[1]), 'use')} unpriced`;
  }

  const delivery = /^Delivery got slower: ([a-z]+) (P\d+) is (\d+(?:\.\d+)?)([smh]) over the last 24 h, baseline (\d+(?:\.\d+)?)([smh]) \(/.exec(text);
  if (delivery) {
    const [, key, metric, current, currentUnit, baseline, baselineUnit] = delivery;
    const units = { s: 's', m: 'min', h: 'h' } as const;
    const unit = (value: string) => units[value as keyof typeof units];
    const first = Number(current) + (currentUnit === baselineUnit ? '' : ` ${unit(currentUnit)}`);
    return `${key[0].toUpperCase()}${key.slice(1)} ${metric.toLowerCase()} · ${first} vs ${Number(baseline)} ${unit(baselineUnit)}`;
  }

  if (/^Design capture is pinned to Fleet [\d.]+, which records no capture parts\./.test(text)) return 'Design capture missing';
  return problemTitle(text);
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
