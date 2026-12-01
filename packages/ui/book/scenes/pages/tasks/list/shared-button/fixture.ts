import type { IconName } from '../../../../../../src/index.ts';

export const variants = [
  { kind: 'primary', name: 'Primary', label: 'Continue', icon: 'check' },
  { kind: 'default', name: 'Normal', label: 'Retry', icon: 'rotate-ccw' },
  { kind: 'attention', name: 'Attention', label: 'Review', icon: 'bell' },
  { kind: 'quiet', name: 'Quiet', label: 'Open', icon: 'external-link' },
  { kind: 'danger', name: 'Danger', label: 'Cancel task', icon: 'circle-x' },
] as const satisfies readonly { kind: string; name: string; label: string; icon: IconName }[];

export const question = 'Should an interrupted preview reopen on its last usable frame?';
export const choices = [
  { label: 'Resume the frame', primary: true },
  { label: 'Restart from beginning' },
];
export const draft = 'Please check that retry keeps the reading position on a phone.';
