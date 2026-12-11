export const taskCases = [
  ['paused', 'Refresh the release verification dashboard', 'moving', 'not_delivered', 'not_yet_proven', '', 2],
  ['in_progress', 'Reconcile queued publication receipts', 'moving', 'not_delivered', 'not_yet_proven', '', 1],
  ['waiting', 'Approve the next release window', 'waiting_for_you', 'not_delivered', 'not_yet_proven', '', 0],
  ['completed', 'Publish the signed operator handbook', 'delivered', 'installed', 'proven', '', 0],
  ['in_progress', 'Install the updated coordinator', 'delivered', 'merged', 'not_yet_proven', 'Waiting for the production live check', 1],
  ['completed', 'Restore the release audit trail', 'delivered', 'installed', 'cannot_be_proven', 'Production evidence has expired', 0],
  ['failed', 'Rebuild the release archive', 'lost', 'not_delivered', 'cannot_be_proven', 'The worker ended before publishing', 0],
  ['paused', 'Review the deferred deployment checklist', 'waiting_for_you', 'not_delivered', 'not_yet_proven', '', 0],
] as const;
