import type { DailySummaryData } from '../../../../../src/index.ts';

export const ownerActions = [
  { text: 'Install the GitLab key gradus-gitlab on windows', href: '/questions/Q-TST-1' },
  { text: 'Finish the Claude sign-in on windows', href: '/questions/Q-TST-2' },
  { text: 'Approve the archive connection for Finance', href: '/questions/Q-TST-3' },
  { text: 'Renew the report publisher’s account', href: '/questions/Q-TST-4' },
  { text: 'Confirm the Inventory release window', href: '/questions/Q-TST-5' },
];

export const full: DailySummaryData = {
  ownerActions: ownerActions.slice(0, 3),
  moreActions: { count: 2, href: '/questions?class=only-you&sort=asked' },
  degraded: [
    { work: 'windows takes no Cyprus BZ work', since: '6 Dec' },
    { work: 'The Finance report account cannot publish reports', since: '8 Dec' },
  ],
  delivered: {
    count: 6,
    rows: [
      { title: 'Restore customer export from the archive', unproven: true },
      { title: 'Install the Inventory reconciliation service' },
      { title: 'Fix invoice totals in the monthly report' },
    ],
  },
  lostOrStopped: [
    { title: 'Rebuild the branch dashboard', reason: 'Lost' },
    { title: 'Migrate warehouse alerts', reason: 'Paused' },
    { title: 'Publish the Finance report', reason: 'Waiting for stopped Report Bot' },
  ],
  reviewReplans: ['T-TST-1 · Recovery scope · brief · Kept the primary delivery route'],
};

export const noOwnerActions: DailySummaryData = { ...full, ownerActions: [], moreActions: undefined };
export const clear: DailySummaryData = {
  ownerActions: [], degraded: [], delivered: { count: 0, rows: [] }, lostOrStopped: [],
};
