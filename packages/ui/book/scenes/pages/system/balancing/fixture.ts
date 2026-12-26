import type { RoleActivity } from './who-works.tsx';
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
    ? { kind: 'codex', reason: '0% share overridden · Codex started because Claude could not start the task.' }
    : { kind: pick.kind }),
};
export type RowKind = 'agents' | 'accounts' | 'computers';
export type Change = { kind: RowKind; id: string; value: string; until: number | null };
export const options = {
  agents: [{ id: 'prefer', label: 'Prefer' }, { id: 'default', label: 'Normal' }, { id: 'avoid', label: 'Avoid' }],
  accounts: [{ id: 'in', label: 'Use' }, { id: 'out', label: 'Do not use' }],
  computers: [{ id: 'in', label: 'Use' }, { id: 'spare', label: 'Use last' }, { id: 'out', label: 'Do not use' }],
};

// Sample role activity for the book. The application reads these figures from analytics.
const worker = (harness: string, model: string, usualMinutes: number, days: number[], effort?: string) => ({
  harness, model, effort, days, usualMs: usualMinutes ? usualMinutes * 60_000 : null, runs: days.reduce((sum, n) => sum + n, 0),
});
export const initialRoles: RoleActivity = {
  revisions: { coding: { head: 1, message: '', synced: true }, strong: { head: 1, message: '', synced: true } },
  dates: Array.from({ length: 14 }, (_, i) => `2026-12-${i + 13}`),
  workers: {
    coding: [
      worker('codex', 'gpt-6.2-sol', 2, [33, 41, 50, 49, 47, 49, 50, 56, 53, 61, 52, 66, 72, 31]),
      worker('antigravity', 'gemini-4-neon-medium', 5, [0, 15, 5, 20, 0, 15, 24, 9, 0, 17, 19, 6, 16, 5]),
      worker('claude', 'sonnet', 3, [171, 148, 166, 179, 192, 194, 159, 120, 154, 173, 180, 183, 204, 102]),
    ],
    'coding-recovery': [
      worker('codex', 'gpt-6.2-sol', 6, [1, 2, 0, 2, 2, 2, 3, 1, 3, 2, 4, 5, 6, 2], 'high'),
      worker('claude', 'opus', 8, [0, 10, 2, 16, 0, 3, 13, 9, 0, 11, 15, 3, 8, 5]),
    ],
    reviewer: [
      worker('codex', 'gpt-6.2-sol', 2, [105, 84, 97, 122, 121, 130, 105, 80, 91, 112, 119, 126, 138, 66]),
      worker('claude', 'sonnet', 1, [0, 12, 5, 19, 0, 10, 13, 5, 0, 12, 23, 5, 13, 9]),
    ],
    designer: [worker('codex', 'gpt-6.2-sol', 11, [0, 3, 0, 4, 0, 1, 3, 2, 0, 2, 4, 0, 2, 2])],
    strong: [
      worker('codex', 'gpt-6.2-sol', 3, [2, 3, 3, 4, 4, 3, 5, 4, 6, 5, 7, 7, 7, 4]),
      worker('claude', 'sonnet', 0, Array(14).fill(0)),
    ],
  },
};
