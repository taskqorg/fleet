import type { AutomationOverviewRow, AutomationUsage } from '../../../../../src/index.ts';

export const periods = [
  { id: '2026-12-09', label: '9 Dec' },
  { id: '2026-12-08', label: '8 Dec' },
  { id: '7d', label: 'Last 7 days' },
];

type Row = Omit<AutomationOverviewRow, 'evidence' | 'usage' | 'inFindings'> & { evidence: string; usage: (AutomationUsage | null)[] };
const usage = (runs: number, noAction: number, modelMs: number | null, subscriptionUsd: number | null, unknownVerdicts = 0) =>
  ({ runs, noAction, unknownVerdicts, modelMs, subscriptionUsd });

// Invented trigger_overview replies. Values are independent of production.
const rows: Row[] = [
  {
    key: 'fleet-focus', name: 'Focus changes', target: 'Fleet PM', state: 'runaway', cadence: 'Every 15s',
    lastFire: '31s ago', owner: 'System duty', enabled: true, setBy: 'Fleet PM', canEnable: true,
    evidence: 'The scheduler confirmed repeated automatic fires in the last ten minutes.',
    usage: [usage(128, 112, 3420000, 8.64), usage(246, 220, 7210000, 17.90), usage(1312, 1162, 35240000, 91.25)],
  },
  {
    key: 'web-focus', name: 'Focus changes', target: 'Web PM', state: 'scheduled', cadence: 'Every 15s',
    lastFire: '3m ago', enabled: true, setBy: 'Web PM', canEnable: true, evidence: 'The scheduler is observing this rule.',
    usage: [usage(74, 60, 1482000, 4.22), usage(159, 140, 3600000, 10.75), usage(820, 701, 17820000, 52.32)],
  },
  {
    key: 'docs-focus', name: 'Focus changes', target: 'Documentation PM', state: 'paused', cadence: 'Every 15s',
    lastFire: 'Yesterday', enabled: false, setBy: 'Mara', canEnable: true, evidence: 'Mara turned off this trigger.',
    usage: [usage(0, 0, 0, 0), usage(41, 38, 648000, 2.18), usage(206, 177, 4260000, 11.03)],
  },
  {
    key: 'conversation-check', name: 'Conversation check', target: 'Reconcile open delivery work across the release and infrastructure conversations',
    state: 'unknown', cadence: 'Every 5m', lastFire: 'Unknown', enabled: true, setBy: 'Unknown', canEnable: false,
    evidence: 'Some runs have no retained verdict, API duration or subscription valuation.',
    usage: [usage(8, 3, null, null, 4), null, usage(43, 20, null, null, 12)],
  },
];

export function automationFixture(period: string) {
  const index = periods.findIndex(item => item.id === period);
  return rows.map(({ usage, ...row }) => ({ ...row, inFindings: row.state === 'runaway' || row.state === 'overdue', usage: usage[index] ?? null }));
}
