import type { Life, TaskOutcomeFacts } from '../../../../../src/index.ts';

export const cards: { name: string; session: Life; outcome: TaskOutcomeFacts }[] = [
  { name: 'Approve the next release window', session: 'waiting', outcome: { state: 'waiting_for_you', delivery: 'not_delivered' } },
  { name: 'Check the sign-in page', session: 'queued', outcome: { state: 'waiting', delivery: 'not_delivered', reason: 'No host assigned · coding tool unavailable: browser on build-1 (no browser grant for project handbook on this host; the owner adds it there)' } },
  { name: 'Rebuild the release archive', session: 'failed', outcome: { state: 'lost', delivery: 'not_delivered' } },
  { name: 'Publish the signed operator handbook', session: 'working', outcome: { state: 'moving', delivery: 'merged' } },
  { name: 'Install the updated coordinator', session: 'working', outcome: { state: 'delivered', delivery: 'installed', proof: 'cannot_be_proven', proofReason: 'Production evidence has expired.' } },
];
