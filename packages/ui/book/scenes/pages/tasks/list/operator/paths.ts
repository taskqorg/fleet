export const operatorEntries = [
  { label: 'Home', path: '/home', ids: ['DB-HOME-OVERVIEW', 'DB-HOME-QUESTIONS', 'DB-HOME-COMPOSER'] },
  { label: 'Home · empty', path: '/home?fixture=empty', ids: ['DB-HOME-EMPTY-GROUPS'] },
  { label: 'Live', path: '/live', ids: ['DB-LIVE-OVERVIEW'] },
  { label: 'Live Wall', path: '/live?wall', ids: ['DB-LIVE-WALL'] },
  { label: 'History', path: '/history', ids: ['DB-HISTORY-ALL'] },
  { label: 'History · Failed', path: '/history?outcome=failed', ids: ['DB-HISTORY-FAILED'] },
  { label: 'History · Tasks', path: '/history?kind=task', ids: ['DB-HISTORY-TASKS'] },
  { label: 'History · Tasks and Failed', path: '/history?kind=task&outcome=failed', ids: ['DB-HISTORY-TASKS', 'DB-HISTORY-FAILED'] },
  { label: 'History · Questions', path: '/history?kind=question', ids: ['DB-HISTORY-QUESTION'] },
  { label: 'History · Lab scope', path: '/history?section=lab', ids: ['DB-HISTORY-ALL', 'DB-SHELL-DEEP-LINK-RETURN'] },
  { label: 'History · owning Task scope', path: '/history?taskId=T-FLT-8137', ids: ['DB-HISTORY-TASKS', 'DB-SHELL-DEEP-LINK-RETURN'] },
  { label: 'History · precise historical Q-FLT-8135', path: '/history?kind=question&outcome=failed&event=question-event&question=Q-FLT-8135', ids: ['DB-HISTORY-QUESTION', 'DB-QUESTION-PRECISE-LINK'] },
  { label: 'History · answered record', path: '/history?kind=question&event=question-answered&question=Q-FLT-8182', ids: ['DB-HISTORY-QUESTION'] },
  { label: 'History · withdrawn record', path: '/history?kind=question&event=question-withdrawn&question=Q-FLT-8183', ids: ['DB-HISTORY-QUESTION'] },
  { label: 'History · loading', path: '/history?fixture=loading', ids: ['DB-HISTORY-ALL'] },
  { label: 'History · read error', path: '/history?fixture=error', ids: ['DB-HISTORY-ALL'] },
  { label: 'History · empty', path: '/history?fixture=empty', ids: ['DB-HISTORY-ALL'] },
  { label: 'History · Questions and Failed', path: '/history?kind=question&outcome=failed', ids: ['DB-SHELL-DEEP-LINK-RETURN'] },
  { label: 'History · stale Tasks', path: '/history?kind=task&observation=stale', ids: ['DB-SHELL-LIVE-OBSERVATION'] },
  { label: 'History · Questions denied', path: '/history?kind=question&fixture=denied', ids: ['DB-QUESTION-NONRECIPIENT'] },
  { label: 'History · Questions read only', path: '/history?kind=question&fixture=readonly', ids: ['DB-QUESTION-READONLY-VIEWER'] },
  { label: 'History · Questions unavailable', path: '/history?kind=question&fixture=unavailable', ids: ['DB-QUESTION-UNAVAILABLE'] },
];

export function operatorRoute(path: string) {
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  if (base === '/home') return !params.has('pilot') || params.get('pilot') === 'questions';
  if (base === '/home/operator-journey' || base === '/history') return !params.has('pilot');
  return operatorRouteIsLive(path);
}

export function operatorRouteIsLive(path: string) {
  const [base, query] = path.split('?');
  return base === '/live' && !new URLSearchParams(query).has('pilot');
}

export function operatorWall(path: string) {
  const [base, query] = path.split('?');
  return base === '/live' && new URLSearchParams(query).has('wall');
}

// These opt-in observations belong to the canonical Live owner.
export const hostGraphEntries = [
  { label: 'Live host charts · stacked endings', path: '/live?hostGraphs=stacked' },
  { label: 'Live host charts · side-by-side endings', path: '/live?hostGraphs=grouped' },
  { label: 'Live host charts · partial coverage', path: '/live?hostGraphs=grouped&coverage=partial' },
] as const;
