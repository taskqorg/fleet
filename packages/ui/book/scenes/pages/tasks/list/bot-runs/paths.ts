export const botPath = '/library/bots/B-FLT-8149';
export const botRunsPath = botPath + '?tab=runs';
export const automationsPath = botPath + '?tab=automations';
export const readinessAutomation = { id: 'fixture-fleet-readiness', name: 'Fleet readiness check' } as const;
export const automationRunsFocus = 'hal0-readiness-history';
export const isAutomationLauncher = (path: string) =>
  url(path).pathname === botPath && url(path).searchParams.get('tab') === 'automations';
export const botTabs = [
  { id: 'activity', label: 'Overview' }, { id: 'automations', label: 'Automations' }, { id: 'tasks', label: 'Tasks' },
  { id: 'runs', label: 'Runs' }, { id: 'settings', label: 'Settings & Memory' },
] as const;

export const filters = [
  ['all', 'All'], ['active', 'Active'], ['quiet', 'Quiet'], ['skipped', 'Skipped'],
  ['queued', 'Queued'], ['failed', 'Failed'], ['unconfirmed', 'Unconfirmed'],
] as const;
export type RunFilter = typeof filters[number][0];
export const fixtureModes = ['window', 'empty', 'loading', 'first-error', 'cursor-error'] as const;
export type RunMode = 'normal' | typeof fixtureModes[number];
const url = (path: string) => new URL(path, 'https://fleet.invalid');
const execution = /^\/executions\/(bot-flt-run-\d+)$/;

export function runScope(path: string): { filter: RunFilter; mode: RunMode; automation: string | null } {
  const q = url(path).searchParams;
  const fixture = q.get('fixture');
  const filter = q.get('filter') ?? fixture;
  return {
    filter: filters.find(([id]) => id === filter)?.[0] ?? 'all',
    mode: fixtureModes.find(mode => mode === fixture) ?? 'normal',
    automation: q.get('automation'),
  };
}

const params = (filter: RunFilter, mode: RunMode, automation: string | null) => ({
  ...(automation !== null ? { automation } : {}), ...(filter !== 'all' ? { filter } : {}),
  ...(mode !== 'normal' ? { fixture: mode } : {}),
});
export const runsAddress = (filter: RunFilter, mode: RunMode, automation: string | null = null) =>
  botPath + '?' + new URLSearchParams({ tab: 'runs', ...params(filter,mode,automation) });

export const executionId = (path: string) => execution.exec(url(path).pathname)?.[1];
export const runAddress = (id: string, path: string) => {
  const { filter, mode, automation } = runScope(path);
  return '/executions/' + id + '?' + new URLSearchParams({ pilot: 'bot-runs', ...params(filter,mode,automation) });
};
export function ownsBotRuns(path: string) {
  const u = url(path), p = u.searchParams;
  return u.pathname === botPath && p.get('tab') === 'runs' && !p.has('pilot')
    || p.get('pilot') === 'bot-runs' && !!executionId(path);
}

export const conversationOwner = '/conversations/C-FLT-8147';
export const taskOwner = '/projects/FLT/tasks/T-FLT-8148';

export const botRunsEntries = [
  { path: botRunsPath, label: 'HAL0 general Runs' },
  { path: runsAddress('quiet','normal'), label: 'Quiet' },
  { path: runsAddress('failed','normal'), label: 'Failed' },
  { path: runsAddress('unconfirmed','normal'), label: 'Unconfirmed' },
  { path: runsAddress('quiet','window'), label: 'Loaded window only' },
  { path: runsAddress('quiet','empty'), label: 'Complete empty scope' },
  { path: runsAddress('failed','first-error'), label: 'First read retry' },
  { path: runsAddress('unconfirmed','cursor-error'), label: 'Older page retry' },
  { path: runsAddress('unconfirmed','empty'), label: 'Unconfirmed scope empty' },
  { path: runsAddress('unconfirmed','loading'), label: 'Unconfirmed read pending' },
  { path: runsAddress('unconfirmed','first-error'), label: 'Unconfirmed first read retry' },
  { path: runsAddress('unconfirmed','normal',readinessAutomation.id), label: 'Automation · Unconfirmed' },
] as const;
