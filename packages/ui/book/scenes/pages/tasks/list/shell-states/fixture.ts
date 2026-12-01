export const parent = '/projects/FLT/tasks?fixture=shell-states';
export const task = '/projects/FLT/tasks/T-FLT-8227?fixture=shell-states';
export const unknownRoute = '/design-book-coverage-unknown-route';
export const fixturePaths = {
  ready: task,
  loading: task + '&read=loading',
  unavailable: task + '&read=unavailable',
  stale: task + '&read=stale',
  revoked: task + '&read=revoked',
} as const;
export type ReadState = keyof typeof fixturePaths;

export function fixtureRead(path: string): ReadState {
  for (const state of Object.keys(fixturePaths) as ReadState[]) {
    if (path === fixturePaths[state]) return state;
  }
  return 'ready';
}

export function ownsShellState(path: string) {
  return path === parent || path === unknownRoute || Object.values(fixturePaths).some(route => path === route);
}

export const confirmed = {
  title: 'Sample protected task',
  outcome: 'Review the synthetic workspace summary.',
  ageMs: 300_000,
};
