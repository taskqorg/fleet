import type { RecoveryItem, RecoveryResult } from '../../../../../src/index.ts';

export const items: RecoveryItem[] = [
  { decisionId: 'decision-1', taskCode: 'T-TST-1', title: 'Resume the import worker', actions: ['retry', 'diagnose', 'cancel'] },
  { decisionId: 'decision-2', taskCode: 'T-TST-2', title: 'Refresh the project index', actions: ['retry', 'diagnose', 'cancel'] },
  { decisionId: 'decision-3', taskCode: 'T-TST-3', title: 'Check the reporting handoff', actions: ['diagnose', 'cancel'] },
  { decisionId: 'decision-5', taskCode: 'T-TST-5', title: 'Rebuild the search index', actions: ['retry', 'master', 'cancel'] },
];
export const passive = { taskCode: 'T-TST-4', title: 'Recover the archive job' };
export const mixed: RecoveryResult[] = [
  { decisionId: 'decision-1', status: 'applied' },
  { decisionId: 'decision-2', status: 'refused', detail: 'This stall changed during the request.' },
];
