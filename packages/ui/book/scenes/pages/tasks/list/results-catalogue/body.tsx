import { createEffect, createMemo, createSignal, For, onSettled, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  AgeChip, ArtifactView, Button, DetailSection, Empty, EntityCode, ErrorBanner, Fact, Icon,
  KvRow, ListDetail, Num, ResultViewer, Skeleton, StateBadge, Totals, WorkFacts, bytes, fileLabel,
  formatLabel, splitTerms, viewOf, useReorder, type Chip, type EntityCardSource, type EntityRef, type IconName,
} from '../../../../../../src/index.ts';
import type { ListItem, ListPage } from './panel-port.ts';
import { NOW } from '../../../../../clock.ts';
import { bookCloseContext, bookHasSearchContext, bookOpenContext, isLiveEntry, readBookPath, taskAccessDenied, taskReadContext } from '../routes.ts';
import { ListPagePanel } from './list-panel.generated.tsx';
import { readSample } from '../result-formats/fixture.ts';
import { canonical, dataImage, dataThumbnail, findResult, offeredMarkdown, offeredQuestionResult, ownerTask, resultPath, resultsAddress, resultsDenied, resultsProjects, rows, specimenOwnerPath, thumbnailBytes, type ResultRow } from './fixture.ts';

const DAY = 864e5;
const MEDIA: Record<string, string> = { image: 'image/', images: 'image/', video: 'video/', text: 'text/', json: 'application/json' };
const SINCE: Record<string, number> = { '1d': DAY, '7d': 7 * DAY, '30d': 30 * DAY };
const GROUPS = [['none', 'None'], ['project', 'Project'], ['state', 'State'], ['media', 'Type']] as const;
const SORTS = [['created', 'Created'], ['size', 'Size', ['Largest first', 'Smallest first'], 'value'], ['name', 'Name', ['Z–A', 'A–Z'], 'value']] as const;
const TITLE = (r: ResultRow) => fileLabel(r.title) || r.title;
const media = (r: ResultRow) => viewOf(r.mediaType) === 'download' ? 'Other' :
  ({ image: 'Images', video: 'Video', text: 'Text', download: 'Other' })[viewOf(r.mediaType)];
const iconFor = (r: ResultRow): IconName => ({ image: 'panels-top-left', video: 'play', text: 'file-text', download: 'archive' })[viewOf(r.mediaType)] as IconName;
const labelOf = (state: string) => new Map([['stored','Stored'],['pending','Uploading'],['failed','Failed']]).get(state) ?? state;

export type RouteSnapshot = { route: string; row?: string; scroll?: number; control?: 'owner-link' };
export type ResultsBodyProps = {
  route: string;
  launcher?: RouteSnapshot;
  restoration?: RouteSnapshot;
  go: (route: string, options?: { replace?: boolean; snapshot?: RouteSnapshot }) => void;
  back: (fallback: string) => void;
};

export function resultsRoute(route: string) {
  const address = resultsAddress(route);
  const { scope, code, query } = address;
  const offered = scope === 'FLT' && code === offeredQuestionResult.code && query.get('fixture') === 'question-offer';
  const found = offered ? offeredQuestionResult : findResult(code);
  const denied = resultsDenied(query);
  const mismatched = !!(scope && found && found.project !== scope);
  const row = denied || mismatched ? undefined : found;
  const scenario = row?.mode === 'pending' ? 'DB-RESULT-PENDING'
    : row?.mode === 'unavailable' ? 'DB-RESULT-COPY-UNAVAILABLE'
    : row?.mode === 'source' ? 'DB-RESULT-OTHER-TEXT' : undefined;
  const specimen = row?.mode === 'specimen';
  const conditions = scenario === 'DB-RESULT-PENDING' || scenario === 'DB-RESULT-COPY-UNAVAILABLE' || specimen ? query.getAll('availability') : [];
  const availability = denied ? 'denied' : specimen && conditions.includes('loading') ? 'loading'
    : specimen && conditions.includes('unavailable') ? 'unavailable' : conditions.includes('stale') ? 'stale' : undefined;
  return { ...address, offered, row, mismatched, scenario: denied ? 'DB-RESULT-ACCESS-DENIED' : scenario, availability };
}

const fleetResults = '/projects/FLT/results';
export const resultsProjectFocus = 'results-project-';
export function resultsProjectTarget(ref: EntityRef, source: ReturnType<typeof resultsRoute>) {
  if (source.path !== fleetResults || ref.kind !== 'project' || ref.code !== 'FLT' ||
      ref.id && ref.id !== 'FLT' && ref.id !== 'fleet') return;
  const query = source.query;
  const role = query.get('role');
  if (taskAccessDenied(query) || role && role !== 'reader' ||
      ['denied', 'unavailable'].includes(query.get('cardAccess') ?? '')) return;
  return '/projects/FLT' + taskReadContext(query);
}

export function resultCards(go: NonNullable<EntityCardSource['open']>, fallback?: EntityCardSource): EntityCardSource {
  return {
    open: go,
    live: fallback?.live,
    src: id => id === 'preview-for-fixture-' + canonical ? dataThumbnail : fallback?.src?.(id) ?? '',
    useCard(ref) {
      const source = resultsRoute(readBookPath());
      const row = rows.find(r => r.code === ref.code || r.id === ref.id);
      if (ref.kind === 'result' && source.owns && (source.availability === 'denied' || source.mismatched ||
        source.scope && row && row.project !== source.scope)) return { data: null, error: 'Result unavailable in this project.' };
      if (ref.kind === 'result' && row) return { error: null, data: {
        kind: 'result', id: row.id, code: row.code, title: row.title, state: row.state,
        projectId: row.project, path: '#' + resultPath(row), facts: [
          { label: 'Task', value: row.owner, type: 'code' },
          { label: 'Size', value: row.size === undefined ? 'Unknown' : bytes(row.size).text, type: 'text' },
        ], ...(row.associatedPreview ? { preview: { resultId: 'preview-for-' + row.id, view: 'image' as const } } : {}),
      } };
      if (ref.kind === 'project' && source.path === fleetResults) {
        const target = resultsProjectTarget(ref, source);
        if (!target) return { data: null, error: 'This project is unavailable in this fixture.' };
        const known = fallback?.useCard(ref);
        if (!known?.data || known.error || known.data.kind !== 'project' || known.data.code !== 'FLT')
          return { data: null, error: known?.error ?? 'This project is unavailable in this fixture.' };
        return { data: { ...known.data, path: '#' + target }, error: null };
      }
      const shared = fallback?.useCard(ref);
      if (shared && !shared.error) return shared;
      if (ref.kind === 'task' && (ref.code ?? ref.id) === 'T-FLT-8159') return { error: null, data: {
        kind: 'task', id: 'T-FLT-8159', code: 'T-FLT-8159', title: rows[0]!.ownerTitle, projectId: 'FLT', facts: [], path: '#' + ownerTask,
      } };
      if (ref.kind === 'execution' && ref.id?.startsWith('run-')) {
        const id = ref.id;
        return { error: null, data: { kind: 'execution', id, title: 'Producing run', facts: [], path: null } };
      }
      return shared ?? { data: null, error: 'Outside the fixture.' };
    },
  };
}

function Summary(p: { rows: ResultRow[] }) {
  return <div class="detail stack" tabindex={-1} data-ui="detail" aria-label="Results summary">
    <DetailSection title="Summary">
      <Totals items={[
        { label: 'Results', m: { value: p.rows.length, basis: 'measured' }, kind: 'count' },
        { label: 'Stored', m: { value: p.rows.filter(r => r.state === 'stored').length, basis: 'measured' }, kind: 'count' },
        { label: 'Size', m: { value: p.rows.reduce((sum, r) => sum + (r.size ?? 0), 0), basis: 'measured' }, kind: 'bytes' },
      ]} />
    </DetailSection>
    <Show when={p.rows.length}><DetailSection title="By type">
      <For each={[...new Set(p.rows.map(media))]}>{name =>
        <KvRow icon={name === 'Images' ? 'panels-top-left' : 'file-text'} label={name}
          value={<Num m={{ value: p.rows.filter(r => media(r) === name).length, basis: 'measured' }} kind="count" />} />}
      </For>
    </DetailSection></Show>
  </div>;
}

const copyBadge = (s: string): s is 'stored' | 'placed' | 'pending' | 'unavailable' =>
  ['stored', 'placed', 'pending', 'unavailable'].includes(s);
function StoreFacts(p: { result: ResultRow; stale?: boolean }) {
  return <div data-232-copies=""><DetailSection title={p.stale ? 'Last observed copies' : 'Copies'}>
    <For each={p.result.stores}>{s => <KvRow label={s.where} meta={s.detail}
      value={copyBadge(s.state) ? <StateBadge family="copy" state={s.state} unconfirmed={p.stale || undefined} />
        : s.state === 'missing' ? p.stale ? 'No copy at last check' : 'No copy' : 'Unknown'} />}</For>
  </DetailSection></div>;
}

function Detail(p: { view: ReturnType<typeof resultsRoute>; launcher?: RouteSnapshot;
  close: () => void; go: ResultsBodyProps['go']; filter: (field: 'task' | 'execution', value: string) => void }) {
  const [decoded, setDecoded] = createSignal<string>();
  const [tab, setTab] = createSignal('');
  const r = () => p.view.row;
  const permission = () => p.view.code === 'R-FLT-8203' || p.view.availability === 'denied';
  const stale = () => p.view.availability === 'stale';
  const production = () => p.launcher?.route;
  const goInspect = (key: string) => {
    const query = new URLSearchParams(p.view.query);
    query.set('inspect', key);
    p.go(p.view.path + '?' + query, { replace: true });
  };
  const plain = () => r()?.mode === 'image';
  const specimenBytes = () => !['loading', 'unavailable', 'stale'].includes(p.view.availability ?? '');
  const station = () => r()?.mode === 'preview' && p.view.query.get('inspect') === 'preview-link';
  const stationPath = (key: string) => {
    const query = new URLSearchParams(p.view.query);
    query.set('inspect', key);
    return p.view.path + '?' + query;
  };
  const openStation = () => bookOpenContext(stationPath('preview-link'), 'result-open-station',
    ['[data-232-detail]'], { resultsLaunch: isLiveEntry() ? history.state?.resultsLaunch : undefined });
  const closeStation = () => bookCloseContext(stationPath('link'), 'result-open-station');
  let anchorRoot: HTMLElement | undefined;
  createEffect(() => p.view.query.get('inspect'), section => {
    const selector = section === 'preview' ? '[data-232-provenance]' : section === 'placed' ? '[data-232-copies]' : undefined;
    if (!selector) return;
    requestAnimationFrame(() => {
      const panel = anchorRoot;
      const target = panel?.querySelector<HTMLElement>(selector);
      if (!panel || !target) return;
      panel.scrollTop += target.getBoundingClientRect().top - panel.getBoundingClientRect().top;
    });
  });
  const bindImage = (node: HTMLElement) => {
    anchorRoot = node;
    const check = () => {
      const image = node.querySelector<HTMLImageElement>('[data-ui=artifact-view] img');
      if (image?.naturalWidth && image.naturalHeight) setDecoded(image.naturalWidth + ' × ' + image.naturalHeight + ' decoded');
    };
    node.addEventListener('load', check, true);
    node.addEventListener('error', e => {
      if (e.target instanceof HTMLImageElement && e.target.closest('[data-ui=artifact-view]')) setDecoded('The original did not decode');
    }, true);
    requestAnimationFrame(check);
  };
  return <article class="detail stack r232-detail" data-ui="detail" data-232-detail="" data-scenario-id={p.view.scenario} data-availability={p.view.availability} tabindex={-1} aria-label="Result detail" ref={bindImage}>
    <header class="detail-h">
      <Button label={station() ? 'Close Station preview and return to preview link'
        : p.view.offered && production() ? 'Close and return to Question Q-FLT-8135' : production() || bookHasSearchContext() ? 'Close and return to launcher' : 'Close to project results'}
        icon="x" iconOnly onClick={() => station() ? closeStation() : p.close()} />
      <Show when={r()}>{row => <>
        <EntityCode code={row().project} id={row().project} kind="project" />
        <span class="grow" />
        <Show when={row().owner}>
          <EntityCode code={row().owner} id={row().owner} kind="task" />
          <Button label="Results of this task" icon="list-filter" iconOnly onClick={() => p.filter('task', row().owner)} />
        </Show>
      </>}</Show>
    </header>
    <Show when={r()} fallback={permission()
      ? <Empty text="You do not have access to this result." />
      : <ErrorBanner text={p.view.mismatched ? 'Result unavailable in this project.' : 'Unknown artifact. No result was found at this address.'} />}>{found => {
      const row = found();
      return <>
        <Show when={row.owner}><DetailSection title="Ownership">
          <KvRow label="Project" value={<EntityCode code={row.project} kind="project" />} />
          <KvRow label="Owning task" meta={<EntityCode code={row.owner} kind="task" />}
            value={row.mode === 'specimen' && row.project === 'FLT' ? <a href={'#' + specimenOwnerPath} data-book-focus="result-specimen-owner"
              onClick={e => {
                if (e.button || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
                e.preventDefault();
                bookOpenContext(specimenOwnerPath, 'result-specimen-owner', ['[data-232-detail]'], { specimenOwner: true });
              }}>{row.ownerTitle}</a> : row.owner === 'T-FLT-8159' ? <a data-232-owner-link="" href={'#' + ownerTask} onClick={e => {
              if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
              e.preventDefault();
              p.go(ownerTask, { snapshot: { route: p.view.path + p.view.search, control: 'owner-link', scroll: e.currentTarget.closest('article')?.scrollTop } });
            }}>{row.ownerTitle}</a> : row.ownerTitle} />
          <Show when={row.run}><KvRow label="Producing run" value={<EntityCode id={row.run} kind="execution" />} /></Show>
          <Show when={production()}><KvRow label="Opened from" value={p.view.offered ? 'Question Q-FLT-8135' : production()?.startsWith('/projects/results') ? 'All projects · Results' : resultsProjects[row.project] + ' · Results'} /></Show>
        </DetailSection></Show>
        <ResultViewer name={TITLE(row)} code={row.code} id={row.id} type={formatLabel(row.mediaType, row.title)} size={row.size}
          source={p.view.offered ? 'Eligible fixture · Synthetic Markdown' : row.run ? <>from <EntityCode id={row.run} kind="execution" /></> : row.mode === 'specimen' ? 'Synthetic format specimen' : row.sourceSample ? 'Synthetic source fixture' : 'Producing run unobserved'} download={row.title}
          href={plain() ? dataImage : undefined}
          downloadReason={row.mode === 'specimen' ? 'Local specimen · download unavailable' : row.sourceSample ? 'Source-only fixture' : stale() ? 'Copy status is unconfirmed' : row.mode === 'pending' ? 'Upload pending' : row.mode === 'failed' ? 'The only observed copy failed' : row.mode === 'unavailable' ? 'No readable copy is available' : 'Original bytes are unavailable in this fixture'}
          copies={stale() || row.mode === 'specimen' && !specimenBytes() ? [] : row.stores.flatMap(s => copyBadge(s.state) ? [{ where: s.where, state: s.state }] : [])}
          tabs={[]} tab={tab()} onTab={setTab}>
          <Show when={row.mode === 'image'}>
            <div class="r232-original">
              <p class="muted" role="status">{decoded() ? 'Original PNG · ' + decoded() : 'Original PNG · waiting for decode'}</p>
              <ArtifactView a={{ id: row.id, name: row.title, mediaType: row.mediaType, size: row.size ?? 0 }} src={dataImage} />
            </div>
          </Show>
          <Show when={row.mode === 'specimen' && !specimenBytes()}>
            <Show when={p.view.availability === 'loading'} fallback={<Empty text="No readable specimen is available." />}>
              <div role="status" aria-label="Loading specimen"><Skeleton rows={4} /></div>
            </Show>
          </Show>
          <Show when={row.sourceSample && (row.mode !== 'specimen' || specimenBytes()) ? row.sourceSample : undefined} keyed>{sample =>
            <ArtifactView a={{ id: row.id, name: row.title, mediaType: row.mediaType, size: sample.size }}
              src={sample.src} read={(_, init) => readSample(sample, init)}
              initialMode={row.mode === 'specimen' ? 'preview' : undefined} />
          }</Show>
          <Show when={row.mode === 'markdown'}>
            <ArtifactView a={{ id: row.id, name: row.title, mediaType: row.mediaType, size: row.size ?? 0 }}
              src={'data:text/markdown;charset=utf-8,' + encodeURIComponent(offeredMarkdown)}
              read={() => Promise.resolve(new Response(offeredMarkdown, { headers: { 'Content-Type': 'text/markdown' } }))} />
          </Show>
          <Show when={row.mode === 'size'}><Empty text="Only size and retained metadata were observed. Preview and bytes are unavailable in this fixture." /></Show>
          <Show when={row.mode === 'pending'}><Empty text={stale()
            ? 'Upload was pending at the last check. Current status is unknown.'
            : 'Upload pending. The original cannot be previewed or downloaded yet.'} /></Show>
          <Show when={row.mode === 'unavailable'}><Empty text={stale()
            ? 'Copy observations are stale. A readable copy cannot be confirmed.'
            : 'No readable original was established. See the separate copy observations.'} /></Show>
          <Show when={row.mode === 'failed'}><Empty text="This result is failed. The only observed copy on sample-store failed." /></Show>
          <Show when={row.mode === 'preview'}>
            <Show when={p.view.query.get('inspect') === 'preview-link'} fallback={<Empty text="Running preview link · simulated"
              action={<span data-book-focus="result-open-station"><Button label="Open preview" icon="external-link" onClick={openStation} /></span>} />}>
              <DetailSection title="Station preview">
                <p>Local fixture target. There was no external request.</p>
              </DetailSection>
            </Show>
          </Show>
        </ResultViewer>
        <Show when={row.mode !== 'specimen' || specimenBytes()}><StoreFacts result={row} stale={stale()} /></Show>
        <Show when={row.mode === 'image'}>
          <DetailSection title="Provenance">
            <KvRow label="Role" value="Original" />
            <KvRow label="Producing run" value={<EntityCode id={row.run} kind="execution" />} />
            <Show when={row.associatedPreview} fallback={<KvRow label="Associated preview" value="Unobserved for this original" />}>
            <KvRow label="Associated preview" value={<a href={'#' + resultPath(row) + '?inspect=preview'} onClick={e => {
              if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
              e.preventDefault();
              goInspect('preview');
            }}>Inspect generated thumbnail</a>} />
            <Show when={p.view.query.get('inspect') === 'preview'}>
              <div class="r232-preview" data-232-provenance="">
                <ArtifactView a={{ id: 'preview-for-' + row.id, name: 'questions-24-mobile-dark.png.thumbnail.jpg', mediaType: 'image/jpeg', size: thumbnailBytes }} src={dataThumbnail} />
                <div class="stack">
                  <KvRow label="Role" value="Generated thumbnail" />
                  <KvRow label="Derived from" value={<EntityCode code={row.code} id={row.id} kind="result" />} />
                  <KvRow label="Public result code" value="None" />
                  <a class="btn" data-ui="button" download="questions-24-mobile-dark.png.thumbnail.jpg" href={dataThumbnail}>Download associated preview</a>
                </div>
              </div>
            </Show>
            </Show>
          </DetailSection>
        </Show>
      </>;
    }}</Show>
  </article>;
}

/** Scopeable body. Its host supplies the router and mounts the shared entity card source. */
export function ResultsCatalogueBody(p: ResultsBodyProps) {
  const route = createMemo(() => resultsRoute(p.route));
  const [pinnedRows, pinRows] = createSignal<string[]>([]);
  const [closed, setClosed] = createSignal(new Set<string>());
  const [selected, setSelected] = createSignal<string[]>([]);
  const [selecting, setSelecting] = createSignal(false);
  const [menu, setMenu] = createSignal<{ r: ResultRow; at: { x: number; y: number } } | null>(null);
  const [savedViews, setSavedViews] = createSignal<Array<{ name: string; route: string; system?: boolean }>>([{ name: 'Last 24 h', route: '', system: true }]);
  let panelRoot: HTMLElement | undefined;
  let scopeRoot!: HTMLDivElement;
  const scoped = () => route().availability === 'denied' ? [] : rows.filter(r => (!route().scope || r.project === route().scope) &&
    (route().availability !== 'denied' || r.code !== route().code));
  const queryText = () => route().query.get('q') ?? '';
  const group = () => route().query.get('group') ?? 'none';
  const sort = () => route().query.get('sort') ?? '-created';
  const stateFilter = () => route().query.getAll('state');
  const typed = () => {
    const q = splitTerms(queryText(), ['media', 'since']);
    const m = q.terms.media?.toLowerCase();
    const s = q.terms.since;
    const text = [q.text, m && !MEDIA[m] ? 'media:' + q.terms.media : '', s && !SINCE[s] ? 'since:' + s : ''].filter(Boolean).join(' ');
    return { m: m && MEDIA[m], s: s && SINCE[s], text: text.toLowerCase() };
  };
  const inputFilters = () => ['task','execution','media','since'].flatMap(field => {
    const value = route().query.get(field);
    if (!value || field === 'media' && typed().m || field === 'since' && typed().s) return [];
    return [{ field, value }];
  });
  const filteredRows = () => {
    const t = typed(), q = route().query;
    const media = t.m || MEDIA[q.get('media') ?? ''];
    const since = t.s || SINCE[q.get('since') ?? ''];
    return scoped().filter(r => (!t.text || (r.title + ' ' + r.code).toLowerCase().includes(t.text)) &&
      (!media || r.mediaType.startsWith(media)) && (!since || r.day * DAY < since) &&
      (!q.has('task') || r.owner === q.get('task')) && (!q.has('execution') || r.run === q.get('execution')));
  };
  const groupKey = (r: ResultRow) => group() === 'project' ? r.project : group() === 'state' ? r.state : group() === 'media' ? media(r) : '';
  const matched = createMemo(() => {
    const key = sort().replace(/^-/, ''), direction = sort().startsWith('-') ? -1 : 1;
    const cmp = (a: ResultRow,b: ResultRow) => key === 'size' ? (a.size ?? 0)-(b.size ?? 0) : key === 'name' ? a.title.localeCompare(b.title) : b.day-a.day;
    return filteredRows().filter(r => !stateFilter().length || stateFilter().includes(r.state))
      .sort((a,b) => groupKey(a).localeCompare(groupKey(b)) || direction*cmp(a,b) || a.code.localeCompare(b.code));
  });
  const pins = () => route().query.get('fixture') === 'pin'
    ? [...new Set(['fixture-R-FLT-8204', ...pinnedRows()])] : pinnedRows();
  const pinned = () => pins().flatMap(id => matched().filter(r => r.id === id));
  const displayed = () => [...pinned(), ...matched().filter(r => !pins().includes(r.id))];
  const counts = () => ({ stored: filteredRows().filter(r => r.state === 'stored').length,
    pending: filteredRows().filter(r => r.state === 'pending').length, failed: filteredRows().filter(r => r.state === 'failed').length });
  const items = (): ListItem<ResultRow>[] => {
    const all: ListItem<ResultRow>[] = [];
    const locked = pinned();
    if (locked.length) {
      all.push({ kind: 'group', key: 'pinned', label: 'Pinned', count: locked.length, icon: 'pin' });
      if (!closed().has('pinned')) for (const r of locked) all.push({ kind: 'row', r, pinned: true });
    }
    let last: string | undefined;
    const remaining = matched().filter(r => !pins().includes(r.id));
    for (const r of remaining) {
      const key = groupKey(r);
      if (key && key !== last) {
        all.push({ kind: 'group', key, label: group() === 'state' ? labelOf(key) : key,
          count: remaining.filter(row => groupKey(row) === key).length });
        last = key;
      }
      if (!closed().has(key)) all.push({ kind: 'row', r });
    }
    return all;
  };
  const scroll = () => scopeRoot.querySelector<HTMLElement>('.vl')?.scrollTop ?? 0;
  const open = (r: ResultRow) => {
    const s = route().search;
    p.go(resultPath(r) + s, { snapshot: { route: p.route, row: r.id, scroll: scroll() } });
  };
  const setParam = (key: string, value?: string | string[], base = route().base) => {
    const query = new URLSearchParams(route().query);
    query.delete(key);
    for (const part of Array.isArray(value) ? value : value ? [value] : []) query.append(key, part);
    p.go(base + (query.size ? '?' + query : ''), { replace: true });
  };
  const clear = () => {
    const q = new URLSearchParams();
    for (const key of ['group','sort']) { const val = route().query.get(key); if (val) q.set(key, val); }
    p.go(route().base + (q.size ? '?' + q : ''), { replace: true });
  };
  const togglePin = (id: string) => {
    if (route().query.get('fixture') === 'pin' && id === 'fixture-R-FLT-8204') setParam('fixture');
    else pinRows(xs => xs.includes(id) ? xs.filter(x => x !== id) : [...xs, id]);
  };
  const reorder = useReorder({
    keys: () => pinned().map(r => r.id), onOrder: pinRows, root: () => panelRoot,
    label: id => rows.find(r => r.id === id)?.title ?? 'Result',
    focus: id => panelRoot?.querySelector<HTMLElement>('[data-key="' + CSS.escape(id) + '"] .row-link')?.focus({ preventScroll: true }),
  });
  const choose = (r: ResultRow) => {
    setSelecting(true);
    setSelected(s => s.includes(r.id) ? s.filter(x => x !== r.id) : [...s, r.id]);
  };
  const filtered = () => !!queryText() || !!stateFilter().length || inputFilters().length > 0;
  const apply = (patch: { focus?: string; q?: string; group?: string; sort?: string; state?: string[]; sel?: string[] }) => {
    if (patch.focus) {
      const r = rows.find(r => r.code === patch.focus);
      if (r) open(r);
    }
    if ('state' in patch) setParam('state', patch.state);
    if ('group' in patch) setParam('group', patch.group);
    if ('sort' in patch) setParam('sort', patch.sort);
    if ('sel' in patch) setSelected(patch.sel ?? []);
  };
  const page: ListPage<ResultRow> = {
    isLocal: true, entity: 'result',
    opening: (r: ResultRow) => ({ focus: r.code }),
    focusOf: (r: ResultRow) => r.code,
    href: (patch: { focus?: string }) => {
      const r = rows.find(x => x.code === patch.focus);
      return '#' + (r ? resultPath(r) : route().base) + route().search;
    },
    set: apply, get query() { return queryText(); }, setQuery: (text: string) => setParam('q', text),
    pins: { get ids() { return pins(); }, has: (id: string) => pins().includes(id), toggle: togglePin },
    setPinRoot: (node: HTMLElement) => { panelRoot = node; }, reorder,
    views: { get list() { return savedViews(); }, remove: (name: string) => setSavedViews(v => v.filter(x => x.name !== name || x.system)) },
    get activePreset() { return route().query.get('since') === '1d' ? 'Last 24 h' : null; },
    pick: (name: string) => {
      if (name === 'Last 24 h') setParam('since', route().query.get('since') === '1d' ? undefined : '1d');
      else { const saved = savedViews().find(x => x.name === name); if (saved) p.go(saved.route, { replace: true }); }
    },
    save: (name: string) => setSavedViews(v => [...v.filter(x => x.name !== name || x.system), { name, route: p.route }]),
    list: { get counts() { return counts(); }, get total() { return filteredRows().length; }, pending: false, at: NOW,
      error: null, shownKey: 'fixture', reload: () => Promise.resolve(), more: () => Promise.resolve() },
    pinnedDoc: { error: null, data: null, reload: () => Promise.resolve() }, get group() { return group(); }, get rowsGroup() { return group(); },
    get sort() { return sort(); }, get states() { return stateFilter(); }, get items() { return items(); },
    endKey: '', get displayed() { return displayed(); }, get shown() { return matched().length; },
    get closed() { return closed(); }, toggleGroup: (key: string) => setClosed(xs => {
      const next = new Set(xs); if (next.has(key)) next.delete(key); else next.add(key); return next;
    }),
    get sel() { return selected(); }, get selecting() { return selecting(); }, setSelectOn: setSelecting,
    get chosen() { return displayed().filter(r => selected().includes(r.id)); },
    leave: () => { setSelecting(false); setSelected([]); }, select: choose, setConfirm: () => {},
    pinAll: (on: boolean) => { for (const r of displayed().filter(x => selected().includes(x.id))) if (pins().includes(r.id) !== on) togglePin(r.id); },
    bulkError: null, get menu() { return menu(); }, setMenu, closeMenu: () => setMenu(null),
  };
  const filter = (key: 'task' | 'execution', value: string) => setParam(key, value);
  const projectName = () => {
    const project = route().scope;
    return project ? resultsProjects[project] : '';
  };
  const list = () => <ListPagePanel page={page} noun="Results" placeholder="Search results, media:image since:7d" family="artifact"
    groups={GROUPS} sorts={SORTS} dynamic cls="r232-panel" focused={route().row?.id ?? (p.restoration?.route === p.route ? p.restoration.row : undefined)} chips={inputFilters()}
    onRemoveChip={(chip: Chip) => setParam(chip.field)} listLabel="Results" title={TITLE} groupIcon={() => 'folder-open'}
    state={r => <StateBadge family="artifact" state={r.state} compact />}
    before={r => <Icon name={iconFor(r)} label={r.mediaType} />}
    facts={r => <WorkFacts before={!route().scope
      ? <span data-book-focus={resultsProjectFocus + r.id}><EntityCode code={r.project} kind="project" /></span> : undefined}
      time={<Fact tip="Created"><AgeChip t={NOW - r.day * DAY - 60000} /></Fact>} />}
    actions={() => []}
    menu={r => [
      { label: 'Results of this task', icon: 'list-filter', onClick: () => filter('task', r.owner) },
      { label: 'Results of this run', icon: 'play', onClick: () => filter('execution', r.run) },
    ]}
    empty={<Empty text={route().availability === 'denied' ? 'You do not have access to these results.' : filtered() ? 'No results match.' : 'No results yet.'}
      action={filtered() ? <Button label="Clear filters" onClick={clear} /> : undefined} />} />;
  const detail = () => route().code
    ? <Detail view={route()} launcher={p.launcher} close={() => {
      const search = new URLSearchParams(route().query);
      search.delete('inspect');
      search.delete('availability');
      if (route().offered) search.delete('fixture');
      p.back(route().base + (search.size ? '?' + search : ''));
    }} go={p.go} filter={filter} />
    : undefined;
  onSettled(() => {
    let frame = 0;
    let retries = 0;
    let previous: HTMLElement | undefined;
    // Dynamic rows can be replaced while the virtual list measures its restored range.
    const restore = () => {
      const saved = p.restoration;
      if (!saved || saved.route !== p.route) return;
      const container = scopeRoot.querySelector<HTMLElement>(saved.control === 'owner-link' ? '[data-232-detail]' : '.vl');
      if (container && saved.scroll !== undefined) container.scrollTop = saved.scroll;
      const target = saved.control === 'owner-link' ? scopeRoot.querySelector<HTMLElement>('[data-232-owner-link]')
        : saved.row ? scopeRoot.querySelector<HTMLElement>('[data-key="' + CSS.escape(saved.row) + '"] .row-link') : undefined;
      if (saved.row && (!target || target !== previous || saved.scroll !== undefined && container?.scrollTop !== saved.scroll) && retries++ < 16) {
        previous = target ?? undefined;
        frame = requestAnimationFrame(restore);
        return;
      }
      (target ?? (saved.row !== undefined ? scopeRoot.querySelector<HTMLElement>('input[type=search],input') : undefined))
        ?.focus({ preventScroll: true });
    };
    frame = requestAnimationFrame(restore);
    return () => cancelAnimationFrame(frame);
  });
  const layout = () => <ListDetail list={list()} detail={detail()} detailKey={route().code} idle={<Summary rows={matched()} />} />;
  return <div class="r232-body" data-232-route={p.route} ref={scopeRoot}>
    <Show when={route().scope} fallback={layout()}>
        {project => <div class="r232-scope">
          <header class="r232-scope-head">
            <span data-book-focus={resultsProjectFocus + 'scope'}><EntityCode code={project()} kind="project" /></span> <strong>{projectName()}</strong>
            <a href={'#/projects/results' + route().search} onClick={e => {
              if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
              e.preventDefault();
              p.go('/projects/results' + route().search);
            }}>All projects</a>
          </header>
          {layout()}
        </div>}
    </Show>
  </div>;
}
