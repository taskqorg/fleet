import { resultsDenied } from '../results-catalogue/fixture.ts';
import { outcome } from '../lab/recorded-evidence.ts';

export const pipelineId = 'sample-doc-classifier';
export const fixtureMethod = 'fixture-document-recognition';
export const archiveId = 'archive-fixture';
export const fleetId = 'fleet-history-fixture';
export const pipelinePath = '/projects/ARC/pipelines/' + pipelineId;
export const outputId = '00000000-0000-4000-8000-000000000216';
export const outputCode = 'R-ARC-8190';
export const outputPath = '/projects/ARC/results/' + outputCode;
export const simulatedFile = { name: 'sample-record.txt', content: 'Synthetic asset label: Harbor north gate.\n', id: '00000000-0000-4000-8000-000000000217' };
export const labOwner = 'https://fleet.example.invalid/api/results/00000000-0000-4000-8000-000000000218/preview#' + pipelinePath + '?tab=experiments';

export const fixtureRole = (query: URLSearchParams): 'reader' | 'holder' => query.get('role') === 'reader' ? 'reader' : 'holder';

export const projectEntries = [
  { path: '/projects', label: 'Project catalogue' },
  { path: '/projects?new=1', label: 'New project' },
  { path: '/projects?new=1&role=reader', label: 'New project · reader' },
  { path: '/projects/TST', label: 'Harbor Overview' },
  { path: '/projects/ARC', label: 'ARC Overview' },
  { path: '/projects/ARC/history', label: 'ARC History' },
  { path: '/projects/TST/history', label: 'Harbor History' },
  { path: '/projects/FLT/history', label: 'Fleet History' },
  { path: '/projects/TST/pipelines', label: 'Harbor Pipelines' },
  { path: '/projects/ARC/pipelines', label: 'ARC Pipelines' },
  { path: pipelinePath, label: 'ARC pipeline · Overview' },
  { path: pipelinePath + '?tab=definition', label: 'ARC pipeline · Definition' },
  { path: pipelinePath + '?tab=history', label: 'ARC pipeline · History' },
  { path: pipelinePath + '?tab=experiments', label: 'ARC pipeline · Experiments in Lab' },
  { path: outputPath, label: 'Generated output fixture' },
];
const projectPaths = new Set(projectEntries.map(entry => entry.path.split('?')[0]).concat('/projects/MISSING', '/projects/NEW', outcome.path));

export function projectRoute(path: string) {
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  if (!projectPaths.has(base) || params.has('pilot') || params.has('case')) return false;
  if ((base === outputPath || base === outcome.path) && resultsDenied(params)) return false;
  return base !== pipelinePath || params.get('tab') !== 'experiments';
}
