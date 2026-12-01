import { asset } from './asset.ts';
import { resultOwner, samples, sourceSamples, type Entry } from '../result-formats/fixture.ts';

export type ResultState = 'stored' | 'pending' | 'failed';
export type CopyObservation = 'stored' | 'placed' | 'pending' | 'unavailable' | 'missing' | 'unknown';
export type ResultsProject = 'FLT' | 'ARC' | 'OPS';
export const resultsProjects: Record<ResultsProject, string> = {
  FLT: 'Fleet', ARC: 'Archive Demo', OPS: 'Operations',
};
export type ResultRow = {
  id: string;
  code: string;
  project: ResultsProject;
  title: string;
  owner: string;
  ownerTitle: string;
  run: string;
  mediaType: string;
  size?: number;
  day: number;
  state: ResultState;
  mode: 'image' | 'markdown' | 'source' | 'size' | 'pending' | 'unavailable' | 'failed' | 'preview' | 'specimen';
  stores: Array<{ where: string; state: CopyObservation; detail: string }>;
  sortKey: Array<string | number>;
  associatedPreview?: boolean;
  sourceSample?: Entry;
};
export const canonical = 'R-FLT-8160';
export const twin = 'R-FLT-8204';
export const ownerTask = '/projects/FLT/tasks/T-FLT-8159';
export const dataImage = 'data:image/png;base64,' + asset.png;
export const dataThumbnail = 'data:image/jpeg;base64,' + asset.jpeg;
export const imageBytes = atob(asset.png).length;
export const thumbnailBytes = atob(asset.jpeg).length;
const standard = [
  { where: 'Primary store', state: 'stored', detail: 'Verified against this original.' },
  { where: 'Archive store', state: 'placed', detail: 'Placement confirmed. Verification pending.' },
  { where: 'Mirror store', state: 'unknown', detail: 'No current observation. The copy may still exist.' },
] satisfies ResultRow['stores'];
const row = (
  code: string, title: string, input: Partial<Omit<ResultRow, 'id' | 'code' | 'title' | 'sortKey'>> = {},
): ResultRow => ({
  id: 'fixture-' + code, code, title, project: 'FLT', state: 'stored', owner: 'T-FLT-8159',
  ownerTitle: 'Prototype compact Questions queue and quick conversation start',
  run: 'run-questions', mediaType: 'image/png', size: imageBytes, day: 0, mode: 'image', stores: standard,
  sortKey: [0], ...input,
});
export const offeredMarkdown = `## Navigation research

This local rehearsal is the offered result for Q-FLT-8135.

- Open the exact question from the waiting list.
- Return to the same filter and launcher after reading the result.
- Keep the result owner and question context visible.

Synthetic source for review. It contains no live result bytes.
`;
export const offeredQuestionResult = row('R-FLT-8136', 'navigation-research.md', {
  owner: 'T-FLT-8137', ownerTitle: 'Review sample navigation between related records', run: '',
  mediaType: 'text/markdown', size: new TextEncoder().encode(offeredMarkdown).length, mode: 'markdown',
  stores: [{ where: 'Local fixture', state: 'stored', detail: 'Deterministic rehearsal source.' }],
});
export const offeredQuestionTaskFocus = 'task-question-offered-result';
export const offeredQuestionPath = '/projects/FLT/results/' + offeredQuestionResult.code + '?fixture=question-offer';

export function offeredQuestionReadReason(query: URLSearchParams) {
  const role = query.get('role');
  if (role === 'denied' || query.get('case') === 'denied' || query.get('cardAccess') === 'denied')
    return 'Offered result access is denied in this fixture.';
  if (query.get('offer') === 'unavailable' || role === 'unavailable' || query.get('cardAccess') === 'unavailable')
    return 'The offered result has no readable copy in this fixture.';
  if (query.get('case') === 'readonly' || role && role !== 'recipient')
    return 'Offered result access is unconfirmed for this fixture role.';
  return '';
}

const sourceRows = ([
  ['R-FLT-8205', sourceSamples.yaml],
  ['R-FLT-8206', sourceSamples.toml],
  ['R-FLT-8207', sourceSamples.xml],
  ['R-FLT-8208', sourceSamples.sql],
  ['R-FLT-8209', sourceSamples.shell],
] as const).map(([code, sample]) => row(code, sample.name, {
  mode: 'source', sourceSample: sample, mediaType: sample.mediaType, size: sample.size, day: 5,
  owner: 'T-FLT-8210', ownerTitle: 'Review synthetic source formats', run: '',
  stores: [{ where: 'Local fixture', state: 'stored', detail: 'Deterministic in-memory source.' }],
}));

export const specimenOwnerPath = '/results/formats-task';
const specimenRows = ([
  ['R-FLT-8211', samples.html],
  ['R-FLT-8212', samples.markdown],
  ['R-FLT-8213', samples.csv],
  ['R-FLT-8214', samples.jsonl],
] as const).map(([code, sample]) => row(code, sample.name, {
  mode: 'specimen', sourceSample: sample, mediaType: sample.mediaType, size: sample.size, day: 5,
  owner: resultOwner.code, ownerTitle: resultOwner.title, run: '',
  stores: [{ where: 'Local fixture', state: 'stored', detail: 'Existing synthetic specimen bytes.' }],
}));

const archiveRows = [
  'intake-register', 'collection-index', 'rights-note', 'location-caption', 'archive-card', 'contact-sheet',
  'label-review', 'document-title', 'proof-sheet', 'scanned-inventory', 'folio-caption', 'shelf-mark', 'binding-note', 'exhibit-label',
].map((name, index) => {
  const code = 'R-ARC-' + (990301 + index);
  const title = name + '-recognition.json';
  const text = JSON.stringify({ document: name, finding: 'Synthetic recognition sample', review: 'Fixture only' }, null, 2) + '\n';
  const payload = new TextEncoder().encode(text);
  return row(code, title, {
    project: 'ARC', owner: 'T-ARC-8187', ownerTitle: 'Check the sample recognition output', run: '',
    mediaType: 'application/json', day: 2, size: payload.length, mode: 'specimen',
    sourceSample: { id: code, code, name: title, label: 'JSON', mediaType: 'application/json', size: payload.length,
      src: 'data:application/json;charset=utf-8,' + encodeURIComponent(text), bytes: payload },
    stores: [{ where: 'Local fixture', state: 'stored', detail: 'Deterministic recognition specimen.' }],
  });
});

export const rows = [
  ...sourceRows,
  ...specimenRows,
  ...archiveRows,
  row(canonical, 'questions-24-mobile-dark.png', { associatedPreview: true }),
  row(twin, 'questions-24-mobile-dark.png', { day: 1, run: 'run-earlier' }),
  row('R-FLT-8215', 'settings-export.zip', { day: 1, size: 524288000, mediaType: 'application/zip', mode: 'size', owner: 'T-FLT-8216', ownerTitle: 'Retain a settings export', run: 'run-settings' }),
  row('R-FLT-8217', 'route-preview.png', { day: 2, state: 'pending', mode: 'pending', size: undefined,
    owner: 'T-FLT-8218', ownerTitle: 'Capture navigation evidence', run: 'run-capture',
    stores: [{ where: 'Primary store', state: 'pending', detail: 'Upload started.' }, { where: 'Archive store', state: 'unknown', detail: 'Store has not reported.' }] }),
  row('R-FLT-8219', 'diagnostic.png', { day: 3, mode: 'unavailable', owner: 'T-FLT-8218', ownerTitle: 'Capture navigation evidence', run: 'run-capture',
    stores: [{ where: 'Primary store', state: 'unavailable', detail: 'Verification failed.' },
      { where: 'Archive store', state: 'missing', detail: 'A completed check found no copy.' },
      { where: 'Mirror store', state: 'unknown', detail: 'Store status could not be confirmed.' }] }),
  row('R-FLT-8220', 'station-preview-link', { day: 4, size: 64, mediaType: 'application/uri-list', mode: 'preview',
    owner: 'T-FLT-8221', ownerTitle: 'Publish the station preview', run: 'run-station' }),
  row('R-OPS-990231', 'operations-report.txt', { project: 'OPS', day: 6, size: 91, mediaType: 'text/plain', mode: 'size',
    owner: 'T-OPS-990231', ownerTitle: 'Archive operations evidence', run: 'run-operations' }),
];
// Direct fixtures for the owner's failed-copy observations. Catalogue membership was not observed.
const failedOriginals = [
  row('R-FLT-8222', 'Failed Markdown original', { state: 'failed', mode: 'failed', mediaType: 'text/markdown',
    size: undefined, owner: '', ownerTitle: '', run: '',
    stores: [{ where: 'sample-store', state: 'unavailable', detail: 'The only observed copy failed.' }] }),
  row('R-FLT-8223', 'Failed JSON original', { state: 'failed', mode: 'failed', mediaType: 'application/json',
    size: undefined, owner: '', ownerTitle: '', run: '',
    stores: [{ where: 'sample-store', state: 'unavailable', detail: 'The only observed copy failed.' }] }),
];
export const findResult = (code?: string) => [...rows, ...failedOriginals].find(r => r.code === code);
export const resultPath = (r: ResultRow) => '/projects/' + r.project + '/results/' + r.code;

const cataloguePath = /^\/projects\/(?:(FLT|ARC|OPS)\/)?results(?:\/(R-[A-Z]+-\d+))?$/;
const aliasPath = /^\/results\/(R-[A-Z]+-\d+)$/;

export function resultsAddress(route: string) {
  const split = route.indexOf('?');
  const path = split === -1 ? route : route.slice(0, split);
  const search = split === -1 ? '' : route.slice(split);
  const query = new URLSearchParams(search);
  const scoped = cataloguePath.exec(path);
  const alias = aliasPath.exec(path);
  const scope = (scoped?.[1] as ResultsProject | undefined) ?? null;
  const base = scope ? '/projects/' + scope + '/results' : '/projects/results';
  return { owns: !query.has('pilot') && !!(scoped || alias), scope, base, code: scoped?.[2] ?? alias?.[1],
    alias: !!alias, query, search, path };
}

export function resultsDenied(query: URLSearchParams) {
  return query.get('role') === 'denied' || query.get('case') === 'denied' || query.getAll('availability').includes('denied');
}

export const ownsResults = (path: string) => resultsAddress(path).owns;

export function canonicalResultsPath(path: string) {
  const route = resultsAddress(path);
  if (!route.owns || route.scope || resultsDenied(route.query)) return path;
  const row = findResult(route.code);
  return row ? resultPath(row) + route.search : path;
}
export const cases: Array<{ id: string; label: string; path: string }> = [
  { id: 'DB-RESULTS-CATALOGUE', label: 'All projects', path: '/projects/results' },
  { id: 'DB-RESULT-OTHER-TEXT', label: 'Project Results · Source fixtures', path: '/projects/FLT/results?q=source-sample' },
  { id: 'DB-RESULT-ACCESS-DENIED', label: 'Source fixture · Access denied', path: '/projects/FLT/results/R-FLT-8205?q=source-sample&availability=denied' },
  { id: 'DB-RESULTS-CATALOGUE', label: 'Name search · global', path: '/projects/results?q=questions-24-mobile-dark' },
  { id: 'DB-RESULTS-CATALOGUE', label: 'Media filter', path: '/projects/results?q=media%3Aimage' },
  { id: 'DB-RESULTS-PROJECT', label: 'Fleet project', path: '/projects/FLT/results' },
  { id: 'DB-RESULTS-PROJECT', label: 'Name search · Fleet', path: '/projects/FLT/results?q=questions-24-mobile-dark' },
  { id: 'DB-RESULTS-PROJECT', label: 'Task owner filter', path: '/projects/FLT/results?task=T-FLT-8159' },
  { id: 'DB-RESULTS-PROJECT', label: 'Producing run filter', path: '/projects/FLT/results?execution=run-questions' },
  { id: 'DB-RESULTS-PROJECT', label: 'Sort by size', path: '/projects/FLT/results?sort=-size' },
  { id: 'DB-RESULTS-PROJECT', label: 'Pinned fixture', path: '/projects/FLT/results?fixture=pin' },
  { id: 'DB-RESULTS-PROJECT', label: 'No matches', path: '/projects/FLT/results?q=impossible-match-232' },
  { id: 'DB-RESULT-DETAIL-CATALOGUE', label: 'Catalogue alias', path: '/results/R-FLT-8160' },
  { id: 'DB-RESULT-OWNER-LINK', label: 'Canonical owner and original', path: '/projects/FLT/results/R-FLT-8160?inspect=owner' },
  { id: 'DB-RESULT-OWNER-LINK', label: 'Owning task reference', path: ownerTask },
  { id: 'DB-RESULT-DETAIL-CATALOGUE', label: 'Second original', path: '/projects/FLT/results/R-FLT-8204' },
  { id: 'DB-RESULT-DETAIL-CATALOGUE', label: 'Associated thumbnail provenance', path: '/projects/FLT/results/R-FLT-8160?inspect=preview' },
  { id: 'DB-RESULT-COPY-STORED', label: 'Verified copy and decoded image', path: '/projects/FLT/results/R-FLT-8160?inspect=stored' },
  { id: 'DB-RESULT-COPY-PLACED', label: 'Placed, pending verification', path: '/projects/FLT/results/R-FLT-8160?inspect=placed' },
  { id: 'DB-RESULT-COPY-STORED', label: 'Size-only evidence', path: '/projects/FLT/results/R-FLT-8215' },
  ...failedOriginals.map(record => ({ id: 'DB-RESULT-COPY-UNAVAILABLE', label: record.title, path: resultPath(record) })),
  { id: 'DB-RESULT-PENDING', label: 'Artifact pending', path: '/projects/FLT/results/R-FLT-8217' },
  { id: 'DB-RESULT-COPY-UNAVAILABLE', label: 'Unavailable, missing and unknown copy observations', path: '/projects/FLT/results/R-FLT-8219' },
  { id: 'DB-RESULT-PENDING', label: 'Pending observation is stale', path: '/projects/FLT/results/R-FLT-8217?availability=stale' },
  { id: 'DB-RESULT-COPY-UNAVAILABLE', label: 'Copy observations are stale', path: '/projects/FLT/results/R-FLT-8219?availability=stale' },
  { id: 'DB-RESULT-COPY-UNAVAILABLE', label: 'Result access denied', path: '/projects/FLT/results/R-FLT-8219?availability=denied&availability=stale' },
  { id: 'DB-RESULT-UNAVAILABLE', label: 'Missing result', path: '/projects/FLT/results/R-FLT-8224' },
  { id: 'DB-RESULT-ACCESS-DENIED', label: 'Access denied', path: '/projects/FLT/results/R-FLT-8203' },
  { id: 'DB-RESULT-PREVIEW-LINK', label: 'Running preview link · simulated', path: '/projects/FLT/results/R-FLT-8220' },
  { id: 'DB-RESULT-PREVIEW-LINK', label: 'Local preview target', path: '/projects/FLT/results/R-FLT-8220?inspect=preview-link' },
];
