import type { QuestionCard } from '../../../../../src/index.ts';

type ProductChoiceCard = NonNullable<Parameters<typeof QuestionCard>[0]['choiceCard']>;

export const choice: ProductChoiceCard = {
  decision: 'Which project digest should Fleet send on Monday?',
  onSilence: 'The weekly digest stays paused until you choose.',
  recommendation: { option: 'compact', reason: '' },
  options: [
    { value: 'compact', label: 'Compact digest', effect: 'Send blockers and decisions. Routine updates stay in Fleet.', imageArtifactIds: ['sample'] },
    { value: 'full', label: 'Full digest', effect: 'Send every update, including routine checks and completed work.' },
  ],
};
