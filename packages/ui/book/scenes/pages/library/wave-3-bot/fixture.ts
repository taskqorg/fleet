import type { StateOf } from '../../../../../src/index.ts';

// Invented values from the selected Wave 3 draft.
export const botScope = 'HAL0 within Fleet';
export const memory = 'Check the installed release before calling a delivery complete.';
export const runs: { state: StateOf<'botRun'>; summary: string; scheduled?: boolean; unknown?: boolean }[] = [
  { state: 'running', summary: 'Daily schedule · Checking host observations', scheduled: true },
  { state: 'queued', summary: 'Manual wake · Waiting for a worker' },
  { state: 'succeeded', summary: 'Daily schedule · No change reported', scheduled: true },
  { state: 'failed', summary: 'Daily schedule · Wake receipt missing', scheduled: true, unknown: true },
  { state: 'failed', summary: 'Daily schedule · Host check failed', scheduled: true },
  { state: 'skipped', summary: 'Daily schedule · Previous wake still active', scheduled: true },
];
