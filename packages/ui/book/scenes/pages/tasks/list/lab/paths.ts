import { collectionPath, experimentPath, launcherPath, personalPath, projectPath, trialKey, useCasePath } from './lab-fixture.ts';

const projectPipeline = projectPath.split('?')[0];

export function labRoute(path: string) {
  const url = new URL(path, 'https://preview.invalid');
  return !url.searchParams.has('pilot') && (
    url.pathname === '/lab' || url.pathname.startsWith('/lab/') ||
    url.pathname === projectPipeline && url.searchParams.get('tab') === 'experiments'
  );
}

const selected = experimentPath + '?tab=trials&filter=pass&trial=' + trialKey;
export const labEntries = [
  { path: '/lab', label: 'Lab catalogue' },
  { path: useCasePath, label: 'ARC Document recognition' },
  { path: collectionPath, label: 'Fleet & Projects' },
  { path: launcherPath, label: 'Run in Lab · read only' },
  { path: launcherPath + '&fixture=editor', label: 'Lab draft rehearsal' },
  { path: projectPath, label: 'ARC pipeline Experiments' },
  { path: experimentPath, label: 'Document recognition comparison' },
  { path: selected, label: 'Passed Antigravity trial' },
  { path: selected + '&pane=plan', label: 'Antigravity trial plan' },
  { path: experimentPath + '?tab=variants', label: 'Variant provenance' },
  { path: experimentPath + '?tab=decision', label: 'Decision' },
  { path: experimentPath + '?tab=assessment', label: 'Assessment' },
  { path: experimentPath + '?tab=recommendation', label: 'Recommendation' },
  { path: experimentPath + '?fixture=editor&tab=trials&filter=issues&trial=arc-docs-02-agy', label: 'Retry rehearsal' },
  { path: experimentPath + '?fixture=denied', label: 'Lab access denied' },
  { path: experimentPath + '?fixture=empty', label: 'Empty experiment' },
  { path: experimentPath + '?fixture=stale', label: 'Stale experiment' },
  { path: personalPath, label: 'Personal Lab' },
  { path: personalPath + '/new', label: 'Unavailable personal draft' },
  { path: personalPath + '/new?fixture=editor', label: 'Personal draft rehearsal' },
  { path: personalPath + '/draft-document-check', label: 'Retained personal draft' },
];
