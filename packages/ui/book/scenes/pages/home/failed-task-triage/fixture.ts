import { NOW } from '../../../../clock.ts';

export const failedTasks = [
  { code: 'T-DEMO-42', title: 'Publish the November activity report', reason: 'Report upload was refused.', failedAt: NOW - 12 * 60_000 },
  { code: 'T-DEMO-39', title: 'Verify the new customer import against the sample records', reason: 'The import check timed out.', failedAt: NOW - 31 * 60_000 },
  { code: 'T-DEMO-21', title: 'Refresh the warehouse inventory', reason: 'Failure reason unavailable.', failedAt: NOW - 56 * 60_000 },
  { code: 'T-DEMO-17', title: 'Send the weekly summary to the project team', reason: 'The sender connection was unavailable.', failedAt: NOW - 85 * 60_000 },
];
