import type { ActiveShares, Pick, Weights } from '../../../../../src/index.ts';

type CodingPreference = { model: string; changesOrder: boolean };
type Agent = {
  id: string;
  name: string;
  running: number;
  value: string;
  availability: string;
  until?: number | null;
  preference?: { value: string; source?: string | null } | null;
  codingPreferences?: Record<'prefer' | 'default' | 'avoid', CodingPreference>;
};

export const clock = Date.parse('2026-12-09T14:00:00Z');
export const hour = 3_600_000;
export const initial = {
  weights: [4, 4, 2] as Weights | null,
  picks: (['codex', 'antigravity', 'codex', 'codex', 'antigravity', 'antigravity', 'codex', 'antigravity', 'codex', 'antigravity'] as const)
    .map((kind, index): Pick => ({ kind, ...(index === 3 ? { reason: 'Drawn Claude · Mac is out · went to Codex.' } : {}) })),

  next: 'Codex and Antigravity can start now.',
  preferredBlocked: 'Claude cannot start. It is signed in only on Mac, which is paused until 18:00.',
  queued: [{ count: 2, reason: 'Waiting for a computer that can run Claude' }],
  agents: [
    { id: 'codex', name: 'Codex', running: 6, value: 'default', availability: 'Yes' },
    { id: 'claude', name: 'Claude', running: 0, value: 'prefer', availability: 'No · Mac is paused until 18:00' },
    { id: 'antigravity', name: 'Antigravity', running: 3, value: 'default', availability: 'Yes' },
  ] as Agent[],
  accounts: [
    { id: 'codex-main', name: 'Codex · Main', running: 4, value: 'in', used: 62, switchPct: 80, reset: clock + 2 * hour, ready: ['pds18', 'Mac'], unfinished: [] },
    { id: 'codex-team', name: 'Codex · Team', running: 2, value: 'in', used: 28, switchPct: 90, reset: clock + 5 * hour, ready: ['pds18', 'pds19'], unfinished: [] },
    { id: 'claude-team', name: 'Claude · Team', running: 0, value: 'in', used: 83, switchPct: 85, reset: clock + 4 * hour, ready: ['Mac'], unfinished: ['pds18'] },
    { id: 'agy-main', name: 'Antigravity · Main', running: 3, value: 'in', used: 45, switchPct: 80, reset: clock + 6 * hour, ready: ['pds18'], unfinished: [] },
  ],
  computers: [
    { id: 'pds18', name: 'pds18', running: 8, slots: 10, value: 'in', until: null },
    { id: 'pds19', name: 'pds19', running: 1, slots: 4, value: 'spare', until: null },
    { id: 'mac', name: 'Mac', running: 0, slots: 3, value: 'out', until: clock + 4 * hour },
  ],
  split: { now: [43, 0, 37, 20], '24h': [44, 12, 25, 19], '7d': [37, 18, 27, 18] },
};

export type Overview = Omit<typeof initial, 'accounts' | 'weights' | 'picks' | 'computers'> & {
  installationEditable?: boolean | null; weights?: Weights | null; picks?: Pick[] | null; sharesActive?: ActiveShares | null;
  computers: (Omit<typeof initial.computers[number], 'slots'> & { slots: number | null })[];
  accounts: (Omit<typeof initial.accounts[number], 'used' | 'reset' | 'switchPct'> & { used: number | null; reset: number | null; switchPct?: number | null; canEditQuota?: boolean })[];
};
/** The zero-share state the owner chose (T-FLT-1018): Claude only until 15:00 UTC, one start overridden. */
export const zeroShare = {
  ...initial,
  weights: [0, 0, 10] as Weights,
  sharesActive: { setBy: 'Alex Morgan', until: clock + hour, restores: [4, 4, 2] as Weights },
  picks: initial.picks.map((pick, index): Pick => index === 0
    ? { kind: 'codex', reason: '0% share overridden · Codex started because the task had no eligible Claude subscription.' }
    : { kind: pick.kind }),
};
export type Window = keyof Overview['split'];
export type RowKind = 'agents' | 'accounts' | 'computers';
export type Change = { kind: RowKind; id: string; value: string; until: number | null };
export const options = {
  agents: [{ id: 'prefer', label: 'Prefer' }, { id: 'default', label: 'Normal' }, { id: 'avoid', label: 'Avoid' }],
  accounts: [{ id: 'in', label: 'Use' }, { id: 'out', label: 'Do not use' }],
  computers: [{ id: 'in', label: 'Use' }, { id: 'spare', label: 'Use last' }, { id: 'out', label: 'Do not use' }],
};
