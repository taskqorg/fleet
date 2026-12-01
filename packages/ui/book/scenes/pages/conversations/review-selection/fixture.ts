import type { PresetOption } from '../../../../../src/index.ts';

export const review: PresetOption = {
  id: 'review', name: 'Review', icon: 'check-check',
  description: 'Review code or a change and report the findings. The code does not change.',
  facts: [],
};

export { reviewerOptions as reviewers } from '../../../../../src/index.ts';

export const scenarios = [
  { id: '/conversations/new', label: 'Before Send' },
  { id: '/conversations/auto-finds-codex', label: 'Auto finds Codex' },
  { id: '/conversations/claude-waits', label: 'Claude waits for reset' },
  { id: '/conversations/no-reviewer-free', label: 'No reviewer free' },
];

export const reset = 'Weekly quota reached (100%). Next reset 30 Nov at 12:00.';
