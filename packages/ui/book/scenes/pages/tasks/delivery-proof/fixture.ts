import type { TaskOutcomeFacts } from '../../../../../src/index.ts';

export const gap: TaskOutcomeFacts = {
  state: 'delivered', delivery: 'installed', proof: 'cannot_be_proven', proofReason: 'Production evidence has expired.',
};

export const waiting: TaskOutcomeFacts = {
  state: 'waiting', delivery: 'not_delivered',
  reason: 'No host assigned · coding tool unavailable: browser on build-1 (no browser grant for project handbook on this host; the owner adds it there) · Host refusals: build-1: coding tool unavailable: browser on build-1 (no browser grant for project handbook on this host; the owner adds it there) · build-2: build-2 is full (4 of 4)',
};

export const proven: TaskOutcomeFacts = { state: 'delivered', delivery: 'installed', proof: 'proven' };
