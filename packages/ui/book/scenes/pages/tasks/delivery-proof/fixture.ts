import type { TaskOutcomeFacts } from '../../../../../src/index.ts';

export const gap: TaskOutcomeFacts = {
  state: 'delivered', delivery: 'installed', proof: 'cannot_be_proven', proofReason: 'Production evidence has expired.',
};

export const proven: TaskOutcomeFacts = { state: 'delivered', delivery: 'installed', proof: 'proven' };
