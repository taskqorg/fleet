import { createEffect, createMemo, createSignal, For, Match, onSettled, Show, Switch } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  Avatar, Button, CatalogueTree, Choice, CodeEditor, DetailHead, DetailSection, DiffRow, DiffText, DraftBar, Empty, EntityCode, ErrorBanner, Icon,
  InheritedRows, KvRow, ListDetail, PipelineOutline, ProjectTile, SearchBox, Skeleton, StateBadge, TabBar, type CatalogueTreeNode,
} from '../../../../../../src/index.ts';
import { bookClose, bookCloseContext, bookGo, bookHasContext, bookHasContextReturn, bookOpenContext, bookNavigate as navigate, historyChange, isLiveEntry, readBookPath } from '../routes.ts';
import { ChangesLink } from '../library-changes/scene.tsx';
import { ownsChanges } from '../library-changes/paths.ts';
import { pipelineId as archivePipeline } from '../project/paths.ts';
import { botsCatalogue, archiveBotPath, libraryBotsArrival } from '../bot-entry/paths.ts';
import { NewBotLauncher } from '../bot-entry/launch.tsx';
import { botIdentity } from '../configure/bot.tsx';
import { savedBotAvatar } from '../configure/bot-appearance.tsx';
import { coverage, coverageAt, coverageOpener, CoverageDetail, CoverageEntry, type CoverageKind } from './coverage.tsx';
import {
  codingTaskExecutor, codingWorkerPath, codingWorkerReadError, useFixture, writeFixture, definitions, effectiveCases, groups, kindByGroup, libraryPath, pipelinePath, project, runs, revisionValue,
  type CatalogueBot, type Group, type Kind, type Run,
} from './fixture.ts';

type Definition = typeof definitions[number];
type EditableKind = Kind;
type Revision = { revision: number; message: string; actor: string; at: string };
type History = { revisions: Revision[] };
type Effective = { layers: { name: string; source: string; revision: string; fields: string[] }[];
  result: { harness: string; model: string; effort: string; scope: string } };
type Compatibility = { rows: { harness: string; version: string; state: string; note: string }[] };
type Usage = { sample: { label: string; detail: string }[] };
type ProjectRead = { revision: number; sample: Definition; sampleRuns: Run[] };
const normalPath = readBookPath;
const fromPipelineStep = () => bookHasContext() && history.state.agentDefinitionFromStep === true;
const changeDefinitionRoute = (path: string) => {
  history.replaceState(history.state, '', '#' + path);
  historyChange();
};
const projectFocus = (q: URLSearchParams) => q.has('run') ? 'run-revision' : q.get('tab') === 'definition' ? 'project-revision' : 'surface-title';
const fields = (path: string, values: Record<string, string | number | undefined>) => {
  const url = new URL(path, 'https://preview.invalid');
  for (const [key, value] of Object.entries(values)) {
    if (value === undefined || value === '') url.searchParams.delete(key);
    else url.searchParams.set(key, String(value));
  }
  return url.pathname + url.search;
};
const get = <T,>(value: unknown) => value as T | undefined;
const idFor = (group: Group, id?: string) => group + (id ? '/' + id : '');
const restores = new Map<string, Restoration>();
const libraryReturnRegions = ['.work-idle', '.split-list', '.cat-tree .vl', '.library-narrow-content'];
const coverageReturnRegions = ['[data-library-scroll]', ...libraryReturnRegions];
type Restoration = { focus: string; scroll: number; catalogue?: number; search?: string; shell?: number };
const catalogueArea = () => document.querySelector<HTMLElement>('.cat-tree .vl');
const scrollArea = () => document.querySelector<HTMLElement>('[data-library-scroll], .work-idle') ??
  document.querySelector<HTMLElement>('main');
function remember(focus: string, search?: string) {
  const value: Restoration = { focus, search, scroll: scrollArea()?.scrollTop ?? 0, catalogue: catalogueArea()?.scrollTop,
    shell: search === undefined ? undefined : document.querySelector<HTMLElement>('.shell-main')?.scrollTop };
  const path = normalPath();
  restores.set(path, value);
  history.replaceState({ ...history.state, bookInstance: performance.timeOrigin, libraryRestore: { path, ...value } }, '');
}
function savedFor(path: string): Restoration | null {
  const entry = history.state?.libraryRestore;
  if (entry?.path === path) return entry;
  return restores.get(path) ?? null;
}
function restore(path: string, fallback: string, offset?: number, override?: Restoration) {
  const saved = override ?? (offset === undefined ? savedFor(path) : { focus: fallback, scroll: offset });
  let attempts = 0;
  const complete = () => {
    if (normalPath() !== path) return;
    const scroll = scrollArea();
    if (saved?.shell !== undefined) {
      const shell = document.querySelector<HTMLElement>('.shell-main');
      const tree = catalogueArea();
      if (shell) shell.scrollTop = saved.shell;
      if (tree && saved.catalogue !== undefined && tree.scrollTop !== saved.catalogue) tree.scrollTop = saved.catalogue;
    }
    const key = saved?.focus ?? fallback;
    const target = key.startsWith('tree:') ? document.querySelector<HTMLElement>('[data-node-id="' + CSS.escape(key.slice(5)) + '"]')
      : document.getElementById(key);
    if ((!scroll || !target) && attempts++ < 30) { requestAnimationFrame(complete); return; }
    (target ?? scroll)?.focus({ preventScroll: true });
    if (saved?.catalogue !== undefined && catalogueArea()) catalogueArea()!.scrollTop = saved.catalogue;
    if (saved && scroll) scroll.scrollTop = saved.scroll;
    else target?.scrollIntoView({ block: 'nearest' });
  };
  requestAnimationFrame(complete);
}
const move = (path: string, focus: string) => {
  remember(focus);
  const offset = scrollArea()?.scrollTop;
  const destination = new URL(path, 'https://preview.invalid');
  if (destination.searchParams.has('from')) {
    const next = fields(path, { backY: Math.round(offset ?? 0) });
    navigate(next);
    restore(next, 'surface-title', 0);
  } else navigate(path);
};
function Link(props: { id?: string; to: string; children: JSX.Element; cls?: string; contextual?: boolean; compact?: boolean; regions?: string[] }) {
  const href = () => '#' + props.to;
  return <a id={props.compact ? props.id + '-narrow' : props.id} data-book-focus={props.contextual ? props.id : undefined} class={props.cls ?? 'row-link'} href={href()} onClick={e => {
    if (e.button !== 0 || e.metaKey || e.ctrlKey || e.altKey || e.shiftKey) return;
    e.preventDefault();
    if (props.contextual && props.id) bookOpenContext(props.to, props.id, props.regions ?? libraryReturnRegions);
    else if (fromPipelineStep() && props.to.split('?')[0] === codingWorkerPath) changeDefinitionRoute(props.to);
    else move(props.to, props.id ?? 'surface-title');
  }}>{props.children}</a>;
}

export function LibraryPreview(props: { path: string }) {
  const path = () => props.path;
  const q = createMemo(() => new URL(path(), 'https://preview.invalid').searchParams);
  const segments = createMemo(() => path().split('?')[0].split('/'));
  const isProject = () => /^\/projects\/FLT\/pipelines(?:\/[^/?]+)?(?:\?|$)/.test(path());
  const isLibrary = () => segments()[1] === 'library';
  const bots = () => segments().join('/') === botsCatalogue;
  const botsCase = () => {
    const state = q().get('fixture');
    return state === 'loading' || state === 'empty' || state === 'error' ? state : 'ready';
  };
  const landing = () => segments().join('/') === '/library';
  const [filter, setFilter] = createSignal('');
  const search = () => bots() ? q().get('q') ?? '' : filter();
  const updateSearch = (value: string) => {
    if (bots()) navigate(fields(path(), { q: value }), { replace: true });
    else setFilter(value);
  };
  const phone = matchMedia('(max-width: 540px)');
  const [narrow, setNarrow] = createSignal(phone.matches);
  onSettled(() => { const update = () => setNarrow(phone.matches); phone.addEventListener('change', update); return () => phone.removeEventListener('change', update); });
  const library = useFixture<{ sample: Definition[]; bots?: readonly CatalogueBot[] }>('library_view',
    () => isLibrary() ? bots() ? { bots: botsCase() } : {} : null);
  const sample = () => library.data?.sample ?? [];
  const group = createMemo(() => groups.find(g => g.key === segments()[2])?.key);
  const inspection = createMemo(() => coverageAt(segments().join('/'), q()));
  const accessError = () => segments().join('/') === codingWorkerPath ? codingWorkerReadError(q()) : undefined;
  const selection = createMemo(() => {
    if (accessError()) return;
    const kind = inspection();
    const id = kind ? coverage[kind].owner.split('/').at(-1) : segments()[3];
    return sample().find(d => d.group === group() && d.id === id);
  });
  const role = () => q().get('role') === 'editor' ? 'editor' : 'reader';
  const closeCoverage = (kind: CoverageKind) => {
    const fallback = fields(coverage[kind].owner, { tab: coverage[kind].tab, role: role() === 'editor' ? 'editor' : undefined });
    bookCloseContext(fallback, coverageOpener(kind));
  };
  const selectionHref = (g: Group, id?: string) => fields(libraryPath(g, id), { role: role() === 'editor' ? 'editor' : undefined });
  const definitionNodes = createMemo(() => groups.map(g => ({
    id: g.key, label: g.label, icon: g.icon, href: selectionHref(g.key),
    children: sample().filter(d => d.group === g.key).map(d => ({ id: idFor(d.group, d.id), label: d.name, icon: g.icon, href: selectionHref(g.key, d.id), searchText: d.detail })),
  })));
  const nodes = createMemo<CatalogueTreeNode[]>(() => {
    const botGroup: CatalogueTreeNode = {
      id: 'bots', label: 'Bots', icon: 'bot', href: bots() ? undefined : botsCatalogue,
      children: (library.data?.bots ?? []).map(bot => {
        const identity = botIdentity[bot.scope];
        const code = bot.path.split('/').at(-1)!;
        return {
          id: code, label: identity.name, sub: code,
          href: bot.path === archiveBotPath ? bot.path + '?tab=settings' : bot.path,
          lead: <Avatar letter={identity.name} tone="neutral" size="sm" {...savedBotAvatar(code)} />,
          searchText: identity.project,
        };
      }),
    };
    return bots() ? [botGroup] : landing() ? [...definitionNodes(), botGroup] : definitionNodes();
  });
  // Project return travels in the address. History/pane geometry stays local to this tab and survives a refresh.
  createEffect(path, route => {
    const url = new URL(route, 'https://preview.invalid');
    if (bots() && history.state?.libraryRestore?.path !== route) return;
    const entry = history.state?.libraryRestore;
    if (landing() && isLiveEntry() && entry?.path === route && entry.search !== undefined) {
      setFilter(entry.search);
      if (!bookHasContextReturn()) restore(route, 'library-project-pipelines', undefined, entry);
      return;
    }
    if (!bookHasContextReturn() && !(isLiveEntry() && history.state?.bookReturn?.focus?.startsWith('library-coverage-')) && savedFor(route) && (url.pathname.startsWith(pipelinePath) || url.pathname === '/library' || url.pathname.startsWith('/library/'))) {
      restore(route, url.pathname.startsWith(pipelinePath) ? projectFocus(url.searchParams) : 'library-project-pipelines');
    }
  });
  const content = (compact = false) => <For each={group() ? definitionNodes().find(g => g.id === group())?.children : definitionNodes()}>{n =>
    <KvRow icon={n.icon} label={n.label} value={<Link id={'library-content-' + n.id} to={n.href} contextual compact={compact}>Open</Link>} />}
  </For>;
  return <Switch fallback={<Empty text="This preview covers Library and Fleet project pipelines." />}>
    <Match when={isLibrary()}>
      <ListDetail list={<>
        <header class="library-list-head" data-bot-catalogue={bots() ? true : undefined}
          data-book-focus={bots() ? libraryBotsArrival : undefined} tabindex={bots() ? -1 : undefined}>
          <h2>{bots() ? 'Bots' : 'Definitions'}</h2>
          <Show when={bots()}><span class="muted">Scoped fixture</span></Show>
          <SearchBox label={bots() ? 'Find a bot' : landing() ? 'Find in library' : 'Find a definition'} value={search()} onInput={updateSearch} />
        </header>
        <Show when={group()}>
          <div class="narrow-lead library-narrow-content" aria-label="Definitions in selected folder">{content(true)}</div>
        </Show>
        <Show when={!bots() || library.data?.bots?.length} fallback={
          <Switch fallback={<Empty text="No bots in this fixture." />}>
            <Match when={library.error}>{error => <ErrorBanner text={error()} onRetry={() => navigate(fields(path(), { fixture: undefined }), { replace: true })} />}</Match>
            <Match when={!library.data}><section aria-label="Loading bots" aria-busy="true"><Skeleton rows={2} /></section></Match>
          </Switch>
        }>
          <CatalogueTree fill rowHeight={narrow() ? 45 : undefined} label={bots() ? 'Library bots' : 'Library definitions'}
            emptyText={bots() ? 'No matching bots.' : undefined} nodes={nodes()} query={search()}
            selectedId={selection() ? idFor(selection()!.group, selection()!.id) : group()}
            onSelect={n => {
              if (!n.href) return;
              const botEntry = n.href.startsWith(botsCatalogue + '/');
              remember('tree:' + n.id, botEntry ? search() : undefined);
              // The Library snapshot restores the roving treeitem and its scroller.
              bookGo(n.href, undefined, { libraryTreeOrigin: normalPath(), ...(botEntry ? { bookContext: true } : {}) });
            }} />
        </Show>
        <div class="library-list-foot">
          <Show when={bots()} fallback={<><ChangesLink /><Link id="library-project-pipelines" to={pipelinePath}>Fleet project pipelines</Link></>}>
            <NewBotLauncher />
          </Show>
        </div>
      </>}
        idle={<div class="library-idle stack">
          <Show when={!bots()} fallback={<DetailHead title="Bot catalogue" />}>
            <DetailHead title={groups.find(g => g.key === group())?.label ?? 'Library'} />
            <DetailSection title={group() ? 'Definitions in this sample' : 'Definition catalogue'}>
              {content()}
            </DetailSection>
            <ChangesLink focus="library-changes-content" />
            <Link id="library-idle-project-pipelines" to={pipelinePath}>Fleet project pipelines</Link>
          </Show>
        </div>}
        detail={accessError() ? <article class="detail" data-ui="detail">
          <DetailHead title="Definition unavailable" onClose={() => bookCloseContext(libraryPath('agents'))} />
          <Empty text={accessError()!} />
        </article> : inspection() ? <Show when={inspection()} keyed>{kind =>
          <CoverageDetail kind={kind} role={role()} onClose={() => closeCoverage(kind)} />}
        </Show> : selection() ? <Show when={selection()} keyed>{definition =>
          <DefinitionPane definition={definition} q={q()} role={role()} />}</Show>
          : segments()[3] && library.data ? <article class="detail" data-ui="detail"><DetailHead title="Definition unavailable" onClose={() => navigate('/library')} />
            <Empty text="This definition is outside the retained Library sample." /></article> : undefined} />
    </Match>
    <Match when={isProject()}><ProjectPane id={segments()[4]} q={q()} /></Match>
  </Switch>;
}

const labeled = (ids: string[]) => ids.map(id => ({ id, label: id[0].toUpperCase() + id.slice(1) }));
const agentTabs = labeled(['configuration', 'effective', 'diff', 'compatibility', 'usage', 'history']);
const methodTabs = labeled(['configuration', 'diff', 'history']);
const skillTabs = labeled(['rollout', 'instructions']);
const pipelineTabs = labeled(['configuration', 'diff', 'usage', 'history']);
const tabSet = { agents: agentTabs, methods: methodTabs, skills: skillTabs, pipelines: pipelineTabs };

function DefinitionPane(props: { definition: Definition; q: URLSearchParams; role: 'reader' | 'editor' }) {
  const d = () => props.definition;
  const kind = () => kindByGroup[d().group] as EditableKind;
  const path = () => libraryPath(d().group, d().id);
  const tabs = () => tabSet[d().group];
  const tab = () => tabs().find(t => t.id === props.q.get('tab'))?.id ?? tabs()[0].id;
  const fromChanges = () => bookHasContext() && ownsChanges(history.state.bookFrom);
  const selectTab = (next: string) => {
    if (next === tab()) return;
    const destination = opts({ tab: next });
    if (fromChanges() || fromPipelineStep()) changeDefinitionRoute(destination);
    else navigate(destination);
  };
  const rev = () => /^\d+$/.test(props.q.get('rev') ?? '') ? Number(props.q.get('rev')) : undefined;
  const coverageEntry = () => <CoverageEntry owner={path()} tab={tab()} link={(to, id, label) =>
    <Link id={id} to={fields(to, { role: props.role === 'editor' ? 'editor' : undefined })} contextual regions={coverageReturnRegions}>{label}</Link>
  } />;
  const opts = (values: Record<string, string | number | undefined> = {}) => fields(normalPath(), values);
  const response = useFixture<{ revision: number; head: number; text: string; outline?: Definition['outline'] }>('definition_get', () => d().group === 'skills' ? null : ({ kind: kind(), id: d().id, ...(rev() !== undefined ? { revision: rev() } : {}) }));
  const selected = () => d().group === 'skills' ? { revision: d().head, head: d().head, text: d().field.value, outline: undefined }
    : response.data;
  const effectiveCase = () => effectiveCases.find(x => x === props.q.get('case')) ?? 'current';
  const editable = () => props.role === 'editor' && d().id !== archivePipeline && d().group !== 'skills' && rev() === undefined && !props.q.has('from');
  const [draft, setDraft] = createSignal<{ key: string; base: number; content: string } | null>(null);
  const [conflict, setConflict] = createSignal(false), [notice, setNotice] = createSignal('');
  const [previewed, setPreviewed] = createSignal(false), [pending, setPending] = createSignal(false);
  const activeDraft = () => editable() && draft()?.key === path() ? draft() : null;
  const changed = () => activeDraft()?.content.trim() !== selected()?.text.trim();
  const begin = () => {
    if (!selected() || !editable()) return;
    if (tab() !== 'configuration') navigate(opts({ tab: 'configuration' }));
    setDraft({ key: path(), base: selected()!.revision, content: selected()!.text });
    setConflict(false); setNotice(''); setPreviewed(false);
    requestAnimationFrame(() => document.querySelector<HTMLElement>('[data-ui=code-editor] textarea')?.focus());
  };
  const cancel = async () => {
    if (!activeDraft() || pending()) return;
    await writeFixture('definition_draft_discard', { kind: kind(), id: d().id });
    setDraft(null); setConflict(false); setNotice('Draft discarded in this preview.');
    navigate(opts({ tab: 'configuration' }), { replace: true });
    requestAnimationFrame(() => document.querySelector<HTMLElement>('[aria-label="Edit draft"]')?.focus());
  };
  const review = async () => {
    const value = activeDraft();
    if (!value || !value.content.trim() || !changed()) return;
    await writeFixture('definition_draft_put', { kind: kind(), id: d().id, baseRevision: value.base, content: JSON.parse(JSON.stringify({ [kind()]: { simulatedFieldValue: value.content } })) });
    setPreviewed(true);
    navigate(opts({ tab: 'diff' }));
  };
  const save = async () => {
    const value = activeDraft();
    if (!value || !previewed() || pending() || !changed()) return;
    setPending(true);
    try {
      await writeFixture('definition_save', { kind: kind(), id: d().id, baseRevision: value.base,
        content: JSON.parse(JSON.stringify({ [kind()]: { simulatedFieldValue: value.content } })), message: 'Library preview' });
    } catch (e) {
      setConflict((e as { status?: number }).status === 409);
      setNotice('Simulated save was blocked. Your draft is still available.');
    } finally { setPending(false); }
  };
  let heading: HTMLSpanElement | undefined;
  onSettled(() => {
    if (fromPipelineStep()) heading?.focus({ preventScroll: true });
  });
  const hasExecutorStep = () => d().id === codingTaskExecutor.pipeline
    && selected()?.outline?.some(step => step.step === codingTaskExecutor.step);
  const hasOrigin = () => d().group === 'pipelines' && !!returnPath(d().id, props.q);
  const close = () => {
    const projectReturn = returnPath(d().id, props.q);
    if (hasOrigin() && projectReturn) {
      const raw = props.q.get('backY');
      const offset = raw !== null && /^\d+$/.test(raw) ? Number(raw) : undefined;
      navigate(projectReturn, { replace: true });
      restore(projectReturn, projectFocus(new URL(projectReturn, 'https://preview.invalid').searchParams), offset);
      return;
    }
    if (bookHasContext()) return bookCloseContext(libraryPath(d().group));
    if (d().id === archivePipeline && isLiveEntry() && history.state?.projectDetailOrigin) return bookClose('/library/pipelines');
    const next = fields(libraryPath(d().group), { role: props.role === 'editor' ? 'editor' : undefined });
    const opener = 'tree:' + idFor(d().group, d().id);
    if (isLiveEntry() && history.state?.libraryTreeOrigin === next) return bookClose(next);
    navigate(next, { replace: true });
    restore(next, opener, 0);
  };
  return <article class="detail library-pane" data-ui="detail" data-library-scroll tabindex={-1} aria-label={d().name}>
    <DetailHead
      crumb={hasOrigin() ? (props.q.get('from') === 'run' ? 'Fleet · Project run' : 'Fleet · Project definition') : undefined}
      title={<span id="surface-title" tabindex={-1} ref={heading}>{d().name}</span>}
      state={<><span class="library-access"><Icon name={editable() ? 'pencil' : 'shield'} /> {editable() ? 'Draft editing · simulation' : 'Read only'}</span>
        <span>{rev() !== undefined ? 'Requested R' + rev() + ' · Active R' + d().head : 'Active R' + d().head}</span></>}
      onClose={close}
      closeLabel={'Close definition and return to ' + (hasOrigin() ? (props.q.get('from') === 'run' ? 'project run' : 'project definition') : fromChanges() ? 'Library Changes' : fromPipelineStep() ? 'pipeline step' : 'Library')}
      actions={editable() && !activeDraft() ? <Button label="Edit draft" icon="pencil" iconOnly kind="quiet" onClick={begin} /> : undefined} />
    <TabBar label={d().name + ' sections'} cls="detail-tabs" tabs={tabs()} value={tab()} onChange={selectTab} />
    <Show when={activeDraft()} keyed>{value => <DraftBar changes={changed() ? 1 : 0} base={'R' + value.base}
      note={conflict() ? 'The saved head advanced to R' + (value.base + 1) + ' in this simulation.' : 'Executions use the saved revision.'}
      actions={[{ label: 'Cancel', onClick: () => void cancel() },
        ...(changed() && value.content.trim() ? [{ label: 'Review diff', onClick: () => void review() }] : [])]} />}</Show>
    <Show when={notice()}><p class="library-note" role="status">{notice()}</p></Show>
    <div class="stack" role="tabpanel" aria-label={tabs().find(x => x.id === tab())?.label}>
      <Switch>
        <Match when={response.error}><Empty text={'Revision R' + rev() + ' is unavailable. The active revision is R' + d().head + '.'}
          action={<Link to={opts({ rev: undefined })}>Open active revision</Link>} /></Match>
        <Match when={!selected()}><Skeleton rows={4} /></Match>
        <Match when={tab() === 'effective'}><EffectivePane id={d().id} state={effectiveCase()} currentRevision={d().head}
          onCase={state => {
            const destination = opts({ case: state === 'current' ? undefined : state });
            if (fromPipelineStep()) changeDefinitionRoute(destination);
            else navigate(destination);
          }} /></Match>
        <Match when={tab() === 'compatibility'}><CompatibilityPane id={d().id} /></Match>
        <Match when={tab() === 'usage'}><UsagePane definition={d()} /></Match>
        <Match when={tab() === 'history'}><HistoryPane definition={d()} q={props.q} /></Match>
        <Match when={tab() === 'diff'}>
          <DiffPane definition={d()} from={props.q.get('base')} selected={selected()!.revision} draft={activeDraft()?.content}
            conflict={conflict()} />
          <Show when={editable() && activeDraft() && previewed() && !conflict()}>
            <div class="library-actions"><Button label="Simulate save" icon="check" kind="primary" busy={pending()} onClick={() => void save()} /></div>
          </Show>
        </Match>
        <Match when={tab() === 'rollout'}>
          <DetailSection title="Rollout"><KvRow icon="git-merge" label="Repository" value={<span class="mono">R{d().head}</span>} />
            <KvRow icon="bot" label="Active agent revisions" meta="Unknown · rollout facts unavailable" />
            <KvRow icon="file-text" label="Files" meta="SKILL.md" /></DetailSection>
          {coverageEntry()}
        </Match>
        <Match when={tab() === 'instructions'}><DetailSection title="Instructions"><p class="library-note">{d().field.value}</p></DetailSection></Match>
        <Match when={tab() === 'configuration'}>
          <p class="library-description">{d().detail}</p>
          <Show when={activeDraft()} fallback={<Show when={path() !== coverage.recommendation.owner || rev() !== undefined}>
            <DetailSection title={d().group === 'methods' ? 'Recommendation' : 'Configuration values'}>
            <DiffRow field={d().field.label} value={selected()!.text} base={d().field.base ?? d().field.value} />
            <InheritedRows count={d().inherited.length}><For each={d().inherited}>{f =>
              <DiffRow field={f.label} value={f.value} base={f.value} />}</For></InheritedRows>
          </DetailSection></Show>}>
            <DetailSection title={d().field.label}>
              <CodeEditor label={'Draft ' + d().field.label} value={activeDraft()!.content}
                onChange={content => { const value = activeDraft(); if (value) { setDraft({ ...value, content }); setPreviewed(false); } }}
                problems={activeDraft()!.content.trim() ? [] : [{ path: d().field.label, message: 'Enter a value before reviewing.' }]} />
            </DetailSection>
          </Show>
          <Show when={selected()?.outline}><DetailSection title="Steps"><PipelineOutline lines={selected()!.outline!} />
            <KvRow icon="bot" label="Executor" value={hasExecutorStep()
              ? <EntityCode kind="agent" id={codingTaskExecutor.agent} code={codingTaskExecutor.agent} form="chip" />
              : <Link to={codingWorkerPath}>{codingTaskExecutor.agent}</Link>} />
          </DetailSection></Show>
          <DetailSection title="Source"><KvRow icon="git-merge" label={d().source} value={<span class="mono">R{selected()!.revision}</span>} /></DetailSection>
          <Show when={rev() === undefined && !activeDraft()}>{coverageEntry()}</Show>
        </Match>
      </Switch>
    </div>
  </article>;
}

function EffectivePane(props: { id: string; state: typeof effectiveCases[number]; currentRevision: number; onCase: (state: string) => void }) {
  const response = useFixture('agent_effective', () => ({ id: props.id, projectId: project.id, draft: false }));
  const effective = () => get<Effective>(response.data);
  const stale = () => props.state === 'stale', missing = () => props.state === 'missing';
  return <>
    <div class="library-effective-context">
      <div class="library-scope"><ProjectTile code="FLT" size="sm" /> <span>Fleet</span> <Link id="effective-project-pipelines" to={pipelinePath}>Fleet project pipelines</Link></div>
      <Choice label="Preview data" options={[{ id: 'current', label: 'Current' }, { id: 'stale', label: 'Stale' }, { id: 'missing', label: 'Missing' }]}
        value={props.state} onChange={props.onCase} />
    </div>
    <Show when={effective()} fallback={<Skeleton rows={4} />}>{e => <>
      <Show when={stale() || missing()}><div class="library-revision-note" role="status">
        <Icon name={stale() ? 'history' : 'circle-alert'} />
        <div><b>{stale() ? 'Stale effective revision' : 'Effective revision unavailable'}</b>
          <p>{stale() ? 'Fleet last resolved R' + (props.currentRevision - 1) + '. The active definition is R' + props.currentRevision + '.'
            : 'Fleet did not report a project-layer revision. Effective values are unknown.'}</p></div>
      </div></Show>
      <DetailSection title="Layers in application order">
        <ol class="library-layers">
          <For each={e().layers}>{(layer, i) =>
            <li><span class="library-layer-number mono">{i() + 1}</span>
              <div class="library-layer-main"><b>{layer.name}</b><div class="muted">{layer.source}</div></div>
              <div class="library-layer-fact"><span class="mono">{i() === 2 && stale() ? 'R' + (props.currentRevision - 1) : i() === 3 && missing() ? 'Unknown' : layer.revision}</span>
                <span class="muted">{layer.fields.join(', ')}</span></div></li>}
          </For>
        </ol>
      </DetailSection>
      <Show when={!missing()}><DetailSection title={stale() ? 'Last observed values' : 'Effective values'}>
        <KvRow icon="settings" label="Harness" value={e().result.harness} />
        <KvRow icon="bot" label="Model" value={e().result.model} />
        <KvRow icon="sliders-horizontal" label="Reasoning effort" meta="Agent definition" value={stale() ? 'Default' : e().result.effort} />
        <KvRow icon="folder-open" label="Source scope" meta="Project override" value={e().result.scope} />
      </DetailSection></Show>
    </>}</Show>
  </>;
}

function CompatibilityPane(props: { id: string }) {
  const response = useFixture('agent_compatibility', () => ({ id: props.id }));
  return <DetailSection title="Combinations seen in 30 days">
    <For each={get<Compatibility>(response.data)?.rows}>{r =>
      <div class="library-stacked"><KvRow icon="terminal" label={r.harness + ' · ' + r.version} value={<span class="badge t-neutral">{r.state}</span>} />
        <p class="muted">{r.note}</p></div>}
    </For>
  </DetailSection>;
}

function UsagePane(props: { definition: Definition }) {
  const response = useFixture('definition_usage', () => ({ id: props.definition.id, kind: kindByGroup[props.definition.group] as EditableKind, days: 30 }));
  return <DetailSection title="Used by · 30 days">
    <For each={get<Usage>(response.data)?.sample}>{x => <KvRow icon="network" label={x.label} meta={x.detail} value={
      <Link to={x.label === 'coding-task' ? libraryPath('pipelines', x.label) : pipelinePath}>Open</Link>} />}</For>
    <KvRow icon="clock" label="Total cost" meta="Unknown · no complete usage record" />
  </DetailSection>;
}

function DiffPane(props: { definition: Definition; from: string | null; selected: number; draft?: string; conflict: boolean }) {
  const base = () => props.from && /^\d+$/.test(props.from) ? Number(props.from) : undefined;
  const valid = () => base() === undefined || base() === props.definition.head || base() === props.definition.head - 1;
  const response = useFixture<{ unified: string }>('definition_diff', () => valid() && props.draft === undefined ? ({
    id: props.definition.id, kind: kindByGroup[props.definition.group] as EditableKind,
    from: base() === undefined ? { repository: true } : { revision: base() },
    to: { revision: props.selected },
  }) : null);
  return <DetailSection title="Compare revisions">
    <Show when={valid()} fallback={<Empty text={'Baseline R' + base() + ' is unavailable.'} />}>
      <KvRow icon="git-merge" label={props.draft !== undefined ? 'Active R' + props.selected : base() ? 'R' + base() : 'Repository seed'}
        meta="Baseline" value={<span class="mono">{props.draft !== undefined ? 'Draft' : 'R' + props.selected}</span>} />
      <Show when={props.draft !== undefined || response.data} fallback={<Skeleton rows={2} />}>
        <DiffText label="Revision differences" text={props.draft !== undefined
          ? props.draft === revisionValue(props.definition, props.selected) ? '' : '- ' + revisionValue(props.definition, props.selected) + '\n+ ' + props.draft
          : response.data?.unified ?? ''} />
      </Show>
    </Show>
    <Show when={props.conflict}><div class="library-revision-note" role="alert"><Icon name="circle-alert" />
      <div><b>Revision conflict</b><p>Review the newer revision before preparing another draft. The original edit is still shown.</p></div>
    </div></Show>
  </DetailSection>;
}

function HistoryPane(props: { definition: Definition; q: URLSearchParams }) {
  const response = useFixture('definition_history', () => ({ id: props.definition.id, kind: kindByGroup[props.definition.group] as EditableKind }));
  return <DetailSection title="Saved revisions">
    <For each={get<History>(response.data)?.revisions}>{r =>
      <div class="library-stacked">
        <KvRow icon="history" label={'R' + r.revision + ' · ' + r.message} meta={r.actor} value={<span class="muted">{r.at}</span>} />
        <div class="library-actions">
          <Link to={fields(normalPath(), { tab: 'configuration', rev: r.revision })}>Open R{r.revision}</Link>
          <Link to={fields(normalPath(), { tab: 'diff', rev: props.q.get('rev') ?? props.definition.head, base: r.revision })}>Compare from R{r.revision}</Link>
        </div>
      </div>}
    </For>
  </DetailSection>;
}

const projectTabs = labeled(['overview', 'definition', 'history']);
const projectSelection = (id: string, tab?: string, run?: string) => fields(pipelinePath + '/' + id, { tab, run });
const crossLink = (id: string, rev: number, from: 'definition' | 'run', run?: string) =>
  fields(libraryPath('pipelines', id), { rev, from, run });
function returnPath(id: string, query: URLSearchParams) {
  if (query.get('from') === 'definition') return projectSelection(id, 'definition');
  if (query.get('from') === 'run' && runs.some(r => r.id === query.get('run') && r.pipelineId === id)) {
    return projectSelection(id, 'history', query.get('run')!);
  }
  return null;
}

function ProjectPane(props: { id?: string; q: URLSearchParams }) {
  const projectRead = useFixture('project_view', () => ({ projectId: project.id }));
  const pipeline = useFixture('project_pipeline_view', () => props.id ? { projectId: project.id, pipelineId: props.id } : null);
  const data = () => get<ProjectRead>(pipeline.data);
  const tab = () => projectTabs.find(t => t.id === props.q.get('tab'))?.id ?? 'overview';
  const runRead = useFixture('pipeline_get', () => {
    const runId = props.q.get('run');
    return runId && tab() === 'history' && data()?.sampleRuns.some(r => r.id === runId)
      ? { projectId: project.id, runId } : null;
  });
  const run = () => get<{ sample: Run }>(runRead.data)?.sample;
  const runInPipeline = () => data()?.sampleRuns.some(r => r.id === props.q.get('run'));
  return <article class="detail library-pane project-pipelines-preview" data-ui="detail" data-library-scroll tabindex={-1} aria-label="Fleet project pipelines">
    <DetailHead lead={<ProjectTile code="FLT" />} title={<span id="surface-title" tabindex={-1}>{props.id ?? 'Fleet'}</span>}
      crumb={props.id ? <Link to={pipelinePath}><Icon name="arrow-left" /> Pipelines</Link> : undefined}
      state={props.id ? <span>Fleet project pipeline · sample runs</span> : <span>Project Pipelines</span>} />
    <Switch>
      <Match when={!props.id}>
        <DetailSection title="Pipelines">
          <div class="pw-list">
            <For each={get<{ sample: Definition[] }>(projectRead.data)?.sample}>{d =>
              <Link cls="pw-line" id={'project-' + d.id} to={projectSelection(d.id)}>
                <Icon name="network" /><span class="pw-line-m"><b>{d.name}</b><span class="pw-line-sub">{d.detail}</span></span>
                <span class="mono">R{d.head}</span>
              </Link>}
            </For>
          </div>
        </DetailSection>
      </Match>
      <Match when={pipeline.error}><Empty text="This pipeline is unavailable in the retained project sample." /></Match>
      <Match when={data()}>{v => <>
        <TabBar label="Project pipeline" tabs={projectTabs} value={tab()} cls="detail-tabs" onChange={t => navigate(projectSelection(v().sample.id, t))} />
        <div role="tabpanel" aria-label={projectTabs.find(t => t.id === tab())?.label} class="stack">
          <Switch>
            <Match when={tab() === 'overview'}>
              <p class="library-description">{v().sample.detail}</p>
              <DetailSection title="How it works"><PipelineOutline lines={v().sample.outline ?? []} /></DetailSection>
              <DetailSection title="Recent runs"><RunRows entries={v().sampleRuns} /></DetailSection>
            </Match>
            <Match when={tab() === 'definition'}>
              <DetailSection title="Steps"><PipelineOutline lines={v().sample.outline ?? []} /></DetailSection>
              <DetailSection title="Definition revision"><KvRow icon="git-merge" label={'R' + v().revision}
                value={<Link id="project-revision" to={crossLink(v().sample.id, v().revision, 'definition')}>Open R{v().revision} in Library</Link>} /></DetailSection>
            </Match>
            <Match when={tab() === 'history'}>
              <Show when={runInPipeline() && !run() && !runRead.error}><Skeleton rows={3} /></Show>
              <Show when={run()}>{r => <DetailSection title={r().label}>
                <KvRow label="Outcome" value={<StateBadge family="execution" state={r().state} />} />
                <KvRow icon="clock" label="Recorded" value={<span>{r().at}</span>} />
                <KvRow label="Cost" value={<span>{r().cost ?? 'Unknown'}</span>} />
                <KvRow icon="git-merge" label="Definition used" value={r().revision === null ? <span>Unknown · revision missing</span>
                  : <Link id="run-revision" to={crossLink(r().pipelineId, r().revision!, 'run', r().id)}>Open R{r().revision} in Library</Link>} />
              </DetailSection>}</Show>
              <Show when={props.q.has('run') && (!runInPipeline() || runRead.error)}><Empty text="This run is unavailable for this pipeline." /></Show>
              <DetailSection title="Run history"><RunRows entries={v().sampleRuns} selected={run()?.id} /></DetailSection>
            </Match>
          </Switch>
        </div>
      </>}</Match>
      <Match when={!pipeline.error}><Skeleton rows={4} /></Match>
    </Switch>
  </article>;
}

function RunRows(props: { entries: Run[]; selected?: string }) {
  return <div class="pw-list">
    <For each={props.entries}>{run => <Link id={'project-' + run.id} cls={'pw-line library-run-row' + (props.selected === run.id ? ' library-selected' : '')}
      to={projectSelection(run.pipelineId, 'history', run.id)}>
      <StateBadge family="execution" state={run.state} compact />
      <span class="pw-line-m"><b>{run.label}</b><span class="muted">{run.revision === null ? 'Revision unknown' : 'R' + run.revision}</span></span>
      <time>{run.at}</time>
    </Link>}</For>
  </div>;
}
