import { runProblem } from './problem-fixture.ts';
import type { EntityCardData } from '../../../../../../src/index.ts';

// Route shapes follow the System registry. All preview records and readings are invented.
export const base = '/system';
export const systemCatalogue = base + '?view=catalogue';
export const hostIndex = base + '?view=hosts';
export const host = base + '/hosts/sample-linux';
export const account = base + '/accounts/sample-account';
export const finding = base + '/agents/sample-runtime-finding';
export const problem = runProblem;
export const connection = base + '/connections/sample-service';
export const person = base + '/people/sample-operator';
export const machine = base + '/people/sample-automation';

export const cards = [
  { kind: 'host', id: 'sample-linux', code: 'sample-linux', state: null, title: 'Sample Linux host', path: host + '?tab=readiness' },
] satisfies Omit<EntityCardData, 'facts'>[];

const groups = new Set(['hosts', 'accounts', 'agents', 'problems', 'connections', 'people', 'access', 'spend', 'runners']);
export function systemRoute(path: string) {
  const [pathname, query] = path.split('?');
  if (new URLSearchParams(query).has('pilot')) return false;
  if (pathname === base) return true;
  const [empty, section, group, detail, extra] = pathname.split('/');
  return empty === '' && section === 'system' && groups.has(group ?? '') && extra === undefined && detail !== '';
}

export const systemEntries = [
  { path: systemCatalogue, label: 'System catalogue' },
  { path: base + '?view=overview', label: 'System overview' },
  { path: hostIndex, label: 'Hosts' },
  { path: base + '/hosts/new', label: 'New host · simulation' },
  { path: base + '/connections/new', label: 'New connection · simulation' },
  { path: base + '/people/new', label: 'Invite person · simulation' },
  { path: host + '?tab=readiness', label: 'Host Readiness' },
  { path: account, label: 'Account details' },
  { path: finding, label: 'Environment finding' },
  { path: base + '/problems?filter=open', label: 'Open problems' },
  { path: problem, label: 'Problem context' },
  { path: base + '/access?tab=services', label: 'Access Services' },
  { path: base + '/people?fixture=denied', label: 'Denied roster' },
  { path: person + '?tab=shares&fixture=revoked', label: 'Revoked result share' },
  { path: connection + '?fixture=unknown', label: 'Unknown connection check' },
  { path: base + '/spend?fixture=unknown', label: 'Unknown spend' },
];
