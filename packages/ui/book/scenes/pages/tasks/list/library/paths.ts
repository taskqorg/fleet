import { botsCatalogue } from '../bot-entry/paths.ts';

export function libraryRoute(path: string) {
  const url = new URL(path, 'https://preview.invalid');
  if (url.searchParams.has('pilot')) return false;
  if (url.pathname === botsCatalogue) return true;
  return /^\/library(?:\/(?:agents|methods|pipelines|skills)(?:\/[^/]+)?)?$/.test(url.pathname)
    || /^\/projects\/FLT\/pipelines(?:\/[^/]+)?$/.test(url.pathname) && url.searchParams.get('tab') !== 'experiments';
}

const agent = '/library/agents/antigravity-researcher';
export const libraryEntries = [
  { path: '/library', label: 'Definition catalogue' },
  ...['Configuration','Effective','Diff','Compatibility','Usage','History'].map(label => ({ path: agent + '?tab=' + label.toLowerCase(), label: 'Agent · ' + label })),
  { path: agent + '?tab=effective&case=stale', label: 'Effective · stale' },
  { path: agent + '?tab=effective&case=missing', label: 'Effective · missing' },
  { path: agent + '?role=editor', label: 'Agent draft rehearsal' },
  { path: '/library/methods/catalogue', label: 'Methods catalogue' },
  { path: '/library/skills/design-first-ui', label: 'Skill rollout' },
  { path: '/library/pipelines/coding-task', label: 'Library pipeline definition' },
  { path: '/projects/FLT/pipelines', label: 'Fleet project Pipelines' },
  { path: '/projects/FLT/pipelines/coding-task?tab=history&run=run-1042', label: 'Pipeline run 1042' },
];
