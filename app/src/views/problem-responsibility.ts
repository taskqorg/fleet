import type { ProblemRow, ProblemWaitExit } from '../../../contracts/generated/ops.ts';
import type { Tone } from '../../../packages/ui/src/index.ts';

export type ProblemGroupKey = 'needs_you' | 'stuck' | 'open' | 'snoozed';

const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'] as const;
const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

function safeRef(ref?: string): string | undefined {
  const trimmed = ref?.trim();
  if (!trimmed || UUID_RE.test(trimmed)) return undefined;
  return trimmed;
}

export function formatUtcDeadline(iso?: string | null): string | undefined {
  if (!iso) return undefined;
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return undefined;
  const d = new Date(ms);
  const dd = String(d.getUTCDate()).padStart(2, '0');
  const mon = MONTHS[d.getUTCMonth()];
  const hh = String(d.getUTCHours()).padStart(2, '0');
  const mm = String(d.getUTCMinutes()).padStart(2, '0');
  return `${dd} ${mon}, ${hh}:${mm} UTC`;
}

export function problemGroupKey(p: ProblemRow): ProblemGroupKey {
  if (p.phase === 'snoozed') return 'snoozed';
  const needsYou = !p.ownerBotId || !!p.ownerPaused
    || (p.responsibility ? p.responsibility.next === 'owner' : p.phase === 'escalated');
  if (needsYou) return 'needs_you';
  if (p.phase === 'stuck' || p.severity === 'critical') return 'stuck';
  return 'open';
}

function questionRecipientName(exits: readonly ProblemWaitExit[]): string | undefined {
  const names = new Set<string>();
  for (const exit of exits) {
    if (exit.kind === 'question' && exit.actorName?.trim()) {
      names.add(exit.actorName.trim());
    }
  }
  return names.size === 1 ? [...names][0] : undefined;
}

export function problemResponsibilityChip(
  p: ProblemRow,
  fallback: (p: ProblemRow) => { text: string; tone: Tone },
): { text: string; tone: Tone } {
  if (p.phase === 'snoozed') return { text: 'Snoozed', tone: 'neutral' };
  const r = p.responsibility;
  if (!r) return fallback(p);
  if (!r.coordinatorHold) {
    if (r.activity === 'running') return { text: 'Running now', tone: 'running' };
    if (r.activity === 'preparing') return { text: 'Preparing run', tone: 'running' };
    if (r.activity === 'waiting') return { text: 'Waiting for artifacts', tone: 'neutral' };
  }
  switch (r.next) {
    case 'owner':
      return { text: 'Next · Owner', tone: 'attention' };
    case 'coordinator':
      return { text: 'Next · Coordinator', tone: 'neutral' };
    case 'duty':
      if (p.ownerPaused) return { text: 'Next · Owner', tone: 'attention' };
      return { text: `Next · ${p.ownerName ?? 'Assigned duty'}`, tone: 'neutral' };
    case 'question_recipient': {
      const actor = questionRecipientName(r.exits);
      return { text: `Next · ${actor ?? 'Question recipient'}`, tone: 'neutral' };
    }
    case 'observation':
      return { text: 'Next · Scheduled check', tone: 'neutral' };
    case 'dependency':
      return { text: 'Next · Dependency', tone: 'neutral' };
    case 'run':
    case 'unknown':
    default:
      return { text: 'Next step unknown', tone: 'neutral' };
  }
}

export function problemNextStepLabel(p: ProblemRow): string {
  if (p.state === 'closed') return `Closed · ${p.closeReason ?? 'cleared'}`;
  const r = p.responsibility;
  if (!r) return p.ownerName ?? 'Unknown';
  if (!r.coordinatorHold) {
    if (r.activity === 'running') return 'Running now';
    if (r.activity === 'preparing') return 'Preparing run';
    if (r.activity === 'waiting') return 'Waiting for artifacts';
  }
  switch (r.next) {
    case 'owner':
      return 'Owner';
    case 'coordinator':
      return 'Coordinator';
    case 'duty':
      return p.ownerPaused ? 'Owner (assigned duty paused)' : (p.ownerName ?? 'Assigned duty');
    case 'question_recipient':
      return questionRecipientName(r.exits) ?? 'Question recipient';
    case 'observation':
      return 'Scheduled check';
    case 'dependency':
      return 'Dependency';
    case 'run':
    case 'unknown':
    default:
      return 'Unknown';
  }
}

export function problemConfirmedActionLabel(p: ProblemRow): string {
  if (p.state === 'closed') return `Closed · ${p.closeReason ?? 'cleared'}`;
  const r = p.responsibility;
  if (!r) return p.note || 'No action confirmed';
  let base: string;
  switch (r.recordedAction) {
    case 'handed_up':
      base = `${p.held?.by || p.ownerName || 'Duty'} handed off the Problem`;
      break;
    case 'held':
      base = p.held?.by ? `Held by ${p.held.by}` : 'Coordinator hold recorded';
      break;
    case 'delivered':
      base = 'Delivered to the assigned run';
      break;
    default:
      base = 'No action confirmed';
      break;
  }
  if (!r.coordinatorHold && r.activity === 'waiting_to_start') {
    return `${base} · waiting to start`;
  }
  if (r.activity === 'unknown' && r.recordedAction === 'delivered') {
    return `${base} · observation unknown`;
  }
  return base;
}

export function problemWaitExitLabels(p: ProblemRow): string[] {
  const exits = p.responsibility?.exits;
  if (!exits || exits.length === 0) return ['No recorded condition'];
  const out: string[] = [];
  for (const exit of exits) {
    let line: string;
    switch (exit.kind) {
      case 'give_back':
        line = 'Coordinator returns the Problem';
        break;
      case 'owner_question': {
        const ref = safeRef(exit.ref);
        line = ref ? `Owner answers ${ref}` : 'Owner answers the decision';
        break;
      }
      case 'question': {
        const actor = exit.actorName?.trim() || 'Recipient';
        const ref = safeRef(exit.ref);
        line = ref ? `${actor} answers ${ref}` : `${actor} answers the question`;
        break;
      }
      case 'watch': {
        const deadline = formatUtcDeadline(exit.deadline);
        line = deadline ? `Recheck ${deadline}` : 'Scheduled watch check';
        break;
      }
      case 'snooze': {
        const deadline = formatUtcDeadline(exit.deadline);
        line = deadline ? `Snooze ends ${deadline}` : 'Snoozed until cleared';
        break;
      }
      case 'task': {
        const ref = safeRef(exit.ref);
        line = ref ? `Task ${ref} finishes` : 'Linked task finishes';
        break;
      }
      case 'run': {
        const ref = safeRef(exit.ref);
        line = ref ? `Run ${ref} finishes` : 'Assigned run finishes';
        break;
      }
      case 'unknown':
      default:
        line = 'Unconfirmed or inaccessible dependency';
        break;
    }
    if (!out.includes(line)) out.push(line);
  }
  return out.length ? out : ['No recorded condition'];
}

export function problemAssignedDutyLabel(p: ProblemRow): string {
  if (!p.ownerBotId) return 'No bot assigned';
  if (p.ownerPaused) return `${p.ownerName ?? 'Assigned bot'} (paused)`;
  return p.ownerName ?? 'Assigned bot';
}

export function problemQuestionButtonLabel(p: ProblemRow): string {
  const r = p.responsibility;
  if (r) {
    if (r.next === 'owner' || r.exits.some(e => e.kind === 'owner_question')) return 'Open decision';
    return 'Open question';
  }
  return p.phase === 'escalated' ? 'Open decision' : 'Open question';
}
