import type { ResourceCategory, SetupScope } from './project-evidence.ts';
export const projectPath = '/projects/TST';
export const setupPath = projectPath + '/setup';
export const fleetSetupPath = '/projects/FLT/setup';
export const fleetSetupFocus = 'fleet-setup-tabs';
export const projectFacets = [
  { id: 'overview', label: 'Overview', path: projectPath, gap: true },
  { id: 'tasks', label: 'Tasks', path: projectPath + '/tasks', gap: true },
  { id: 'pipelines', label: 'Pipelines', path: projectPath + '/pipelines', gap: true },
  { id: 'results', label: 'Results', path: projectPath + '/results', gap: true },
  { id: 'delivery', label: 'Delivery', path: projectPath + '/delivery', gap: false },
  { id: 'setup', label: 'Setup', path: setupPath, gap: false },
  { id: 'history', label: 'History', path: projectPath + '/history', gap: true },
] as const;
export const botPath = '/library/bots/B-TST-1';
export const botSections = [
  { id: 'activity', label: 'Overview', path: botPath, gap: true },
  { id: 'automations', label: 'Automations', path: botPath + '?tab=automations', gap: false },
  { id: 'tasks', label: 'Tasks', path: botPath + '?tab=tasks', gap: true },
  { id: 'runs', label: 'Runs', path: botPath + '?tab=runs', gap: false },
  { id: 'settings', label: 'Settings & Memory', path: botPath + '?tab=settings', gap: false },
] as const;
export const taskPath = '/projects/TST/tasks/T-TST-1';
export const resultPath = '/projects/TST/results/R-TST-1';
export const screenshotPath = '/projects/TST/results/R-TST-2';
export const swarmPath = taskPath + '?tab=swarm';
export const swarmTimeline = swarmPath + '&view=timeline';
export const harborDelivery = '/projects/TST/delivery';
export const quayDelivery = '/projects/QAY/delivery';
export const allDelivery = '/projects/delivery';
export const harborPR = harborDelivery + '/example~harbor~41';
export const quayPR = allDelivery + '/example~quay~82';
export const botSettings = botPath + '?tab=settings';
export const botAutomations = botPath + '?tab=automations';
export const runHistory = botPath + '?tab=runs&automation=fixture-daily';
export const releaseQuery = '?release=v0.0.7';

const deliveryBase = /^\/projects(?:\/(TST|QAY))?\/delivery(?:\/(example~(?:harbor~(?:1[89]|[23][0-9]|4[01])|quay~82)))?$/;
export const deliveryParts = (base: string) => deliveryBase.exec(base);
const knownModes = new Set(['edit', 'readonly', 'denied', 'empty', 'unavailable', 'conflict', 'uncertain']);
export function configureRoute(path: string) {
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  const tab = params.get('tab');
  const fleetSetup = base === fleetSetupPath;
  const requested = params.get('case') ?? (fleetSetup || base === '/projects/ARC/setup' ? 'readonly' : 'edit');
  const mode = fleetSetup && params.get('role') === 'denied' ? 'denied'
    : fleetSetup && requested !== 'denied' && requested !== 'unavailable' ? 'readonly' : requested;
  if (!knownModes.has(requested) || params.has('pilot')) return;
  if (base === setupPath || base === '/projects/ARC/setup' || base === fleetSetupPath) {
    const scope: SetupScope = base === setupPath ? 'TST' : base === fleetSetupPath ? 'FLT' : 'ARC';
    const resources = params.get('resources');
    return { body: 'setup' as const, mode, scope,
      resources: scope !== 'FLT' && (resources === 'tools' || resources === 'costs') ? resources as ResourceCategory : null,
      tool: resources === 'tools' ? params.get('tool') : null,
      readError: params.get('readiness') === 'error',
      repoChanged: params.get('provenance') === 'repository-changed',
    };
  }
  const facet = projectFacets.find(f => f.path === base && f.gap);
  if (facet) return { body: 'project-gap' as const, facet: facet.id, mode };
  if (base === botPath) {
    const section = botSections.find(t => t.id === (tab ?? 'activity'));
    if (section) return { body: section.id, mode };
  }
  if (base === taskPath && (tab === 'swarm' || !tab)) return { body: tab === 'swarm' ? 'swarm' as const : 'task' as const, mode };
  if (base === resultPath || base === screenshotPath) return { body: 'result' as const, mode, base };
  const delivery = deliveryParts(base);
  if (!delivery) return;
  const [, project, id] = delivery;
  if (id && project && (project === 'TST' ? !id.includes('harbor') : !id.includes('quay'))) return;
  if (id) return { body: 'pr' as const, mode, project, id, base };
  return { body: params.get('release') === 'v0.0.7' ? 'release' as const : 'delivery' as const, mode, project, base };
}

const editorCases = ['edit', 'readonly', 'denied', 'empty', 'unavailable', 'conflict', 'uncertain'];
const deliveryCases = ['edit', 'readonly', 'denied', 'unavailable', 'uncertain'];
const swarmCases = ['edit', 'empty', 'denied', 'unavailable'];
const labels: Record<string, string> = {
  edit: 'Editable', readonly: 'Read-only', denied: 'Denied', empty: 'Empty', unavailable: 'Unavailable',
  conflict: 'Revision conflict', uncertain: 'Uncertain readback',
};
const withCases = (path: string, cases: string[]) => cases.filter(mode => mode !== 'edit').map(mode => ({
  path: path + (path.includes('?') ? '&' : '?') + 'case=' + mode, label: labels[mode],
}));

export const configureEntries = [
  { label: 'Project Setup', path: setupPath, states: [
    ...withCases(setupPath, editorCases),
    { label: 'Readiness check error fixture', path: setupPath + '?readiness=error' },
    { label: 'Repository source changed fixture', path: setupPath + '?provenance=repository-changed' },
    { label: 'Harbor Resources · Tools', path: setupPath + '?resources=tools' },
    { label: 'Harbor Resources · Costs', path: setupPath + '?resources=costs' },
  ] },
  { label: 'Fleet Setup · intake and retention', path: fleetSetupPath, states: [
    { label: 'YouTrack intake · unknown', path: fleetSetupPath + '?journey=intake' },
    { label: 'YouTrack intake · read only', path: fleetSetupPath + '?journey=intake&setupAccess=reader' },
    { label: 'YouTrack intake · unavailable', path: fleetSetupPath + '?journey=intake&setupAccess=unavailable' },
    { label: 'YouTrack intake · eligible owner', path: fleetSetupPath + '?journey=intake&setupAccess=eligible' },
    { label: 'YouTrack intake · grant required', path: fleetSetupPath + '?journey=intake&setupAccess=missing-grant' },
    { label: 'YouTrack intake · reviewer required', path: fleetSetupPath + '?journey=intake&setupAccess=missing-reviewer' },
    { label: 'Artifact rules · projection', path: fleetSetupPath + '?journey=retention' },
    { label: 'Artifact rules · unavailable', path: fleetSetupPath + '?journey=retention&setupAccess=unavailable' },
    { label: 'Artifact rules · eligible architect', path: fleetSetupPath + '?journey=retention&setupAccess=eligible' },
    { label: 'Artifact rules · stale preview rehearsal', path: fleetSetupPath + '?journey=retention&setupAccess=stale' },
  ] },
  { label: 'ARC Setup', path: '/projects/ARC/setup', states: [
    { label: 'ARC Resources · Tools', path: '/projects/ARC/setup?resources=tools' },
    { label: 'ARC Resources · Costs', path: '/projects/ARC/setup?resources=costs' },
  ] },
  { label: 'Bot Settings and Memory', path: botSettings, states: withCases(botSettings, editorCases) },
  { label: 'Bot Automations', path: botAutomations, states: withCases(botAutomations, editorCases) },
  { label: 'Automation Run History', path: runHistory },
  { label: 'Harbor Delivery', path: harborDelivery },
  { label: 'All Delivery', path: allDelivery },
  { label: 'Quay Delivery', path: quayDelivery },
  { label: 'Harbor pull request', path: harborPR, states: withCases(harborPR, deliveryCases) },
  { label: 'Quay merge request', path: quayPR, states: withCases(quayPR, deliveryCases) },
  { label: 'Harbor release receipt', path: harborDelivery + releaseQuery },
  { label: 'Cross-project release receipt', path: allDelivery + releaseQuery },
  { label: 'Task Swarm', path: swarmPath, states: withCases(swarmPath, swarmCases) },
  { label: 'Delivery task', path: taskPath },
  { label: 'Delivery result', path: resultPath },
];
