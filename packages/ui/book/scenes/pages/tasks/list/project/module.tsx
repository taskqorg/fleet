import { createEffect, createMemo, createSignal, For, Match, Show, Switch } from 'solid-js';
import {
  ArtifactView, Button, DetailHead, DetailSection, Empty, ErrorBanner, FactCounts, FilterBar, KvRow, ListDetail, ListFrame,
  Preview, ProjectTile, ResultViewer, ROW2, ShellActions, Skeleton, StateBadge, TabBar, TextField, VirtualList,
  formatView, matchSearch, statesOf, type EntityCardSource,
} from '../../../../../../src/index.ts';
import { outcome, outcomeText, outcomeFocus, outcomeReturn } from '../lab/recorded-evidence.ts';
import { bookCloseContext, bookHasContextReturn, bookOpenContext, readBookPath, taskReadContext } from '../routes.ts';
import { ProjectFrame, type ProjectFacet } from '../project-frame.tsx';
import { AskCard, PipelinePage, ProjectHistory, ProjectOverview, ProjectPipelines, projectFacetPath, useProjectView } from './project-overview.tsx';
import { closePreviewDetail, openPreviewDetail, replaceProject, restorePreviewRoute, Route, useLocation, useSearch } from './navigation.ts';
import { fixtureRole, outputPath, outputCode, pipelineId, pipelinePath } from './paths.ts';
import { outputArtifact, outputText } from './data.ts';
import { idOf, op, projectSegment, toTarget, useOp, useView } from './port.ts';

export function ProjectFacetsModule(p: { path: string }) {
  return <Route value={() => p.path}><Projects /></Route>;
}

const str = (value: unknown) => typeof value === 'string' ? value : '';
const isRec = (value: unknown): value is Record<string, unknown> => !!value && typeof value === 'object' && !Array.isArray(value);
const tint = (raw?: Record<string, unknown>) => str(raw?.color) || str(raw?.autoColor);
type CatalogueEntry = { id: string; name: string; code: string; raw: Record<string, unknown> };
function readiness(p: Record<string, unknown>) {
  const settings = isRec(p.settings) ? p.settings : {};
  const envs = Array.isArray(settings.environments) ? settings.environments : [];
  return envs.length ? { state: 'ready' } : { state: 'unchecked', reason: 'No environment configured' };
}

const useProjectsView = () => useView('projects_view', {});
const WAITING_HREF = formatView({ view: 'conversations', state: statesOf('session', ['waiting']) });

function Projects() {
  const [location, go] = useLocation();
  const search = useSearch();
  const params = () => new URLSearchParams(search());
  const path = () => location().split('?')[0];
  const parts = () => path().split('/');
  const selected = () => parts()[2];
  const piped = () => parts()[3] === 'pipelines' && parts()[4] === pipelineId;
  const creating = () => params().get('new') === '1' && path() === '/projects';
  const reader = () => fixtureRole(params()) === 'reader';
  const close = () => closePreviewDetail(() => replaceProject('/projects'));
  const list = useOp('project_list', {});
  const all = createMemo(() => (list.data?.projects ?? []).map(p => ({ id: str(p.id), name: str(p.name) || str(p.id), code: str(p.code), raw: p })));
  const open = () => all().find(project => project.code === selected());
  const facet = (): ProjectFacet => (parts()[3] ?? 'overview') as ProjectFacet;
  const ready = () => !!open();

  createEffect(location, route => { if (!bookHasContextReturn()) restorePreviewRoute(route); });
  return <ListDetail
    list={<Catalogue rows={all()} pending={!list.data && !list.error} error={list.error ?? null} reload={list.reload}
      selected={creating() ? undefined : open()?.id} onOpen={id => {
        if (projectSegment(id) === 'FLT') bookOpenContext('/projects/FLT', 'project-catalogue-FLT', ['[data-ui=project-catalogue] .vl', '.split-list', '.work-idle']);
        else openPreviewDetail(go, '/projects/' + encodeURIComponent(id));
      }}
      onCreate={() => openPreviewDetail(go, '/projects?new=1')} creating={creating()} canCreate={!reader()} />}
    idle={<CrossSummary rows={all()} />}
    detail={creating() || selected() ? <Switch>
      <Match when={creating()}><ProjectEditor reader={reader()} close={close} /></Match>
      <Match when={path() === outputPath}><OutputResult /></Match>
      <Match when={path() === outcome.path}><OutputResult trial /></Match>
      <Match when={ready() && open()} keyed>{value => <Work project={value} facet={facet()} pipe={piped()}
        tab={params().get('tab') ?? undefined} onClose={close} />}</Match>
      <Match when={selected()}><article class="detail" data-ui="detail" tabindex={-1} aria-label="Project unavailable">
        <DetailHead title="Project unavailable" onClose={close} />
        <Empty text="This project was not found in the visible catalogue." />
      </article></Match>
    </Switch> : undefined}
    detailKey={creating() ? 'create' : selected()}
  />;
}

function Work(p: { project: CatalogueEntry; facet: ProjectFacet; pipe: boolean; tab?: string; onClose: () => void }) {
  const [,go] = useLocation();
  const counts = () => useCounts.data?.catalogue.find(row => row.projectId === p.project.id);
  const useCounts = useProjectsView();
  const overview = useProjectView(() => p.project.id);
  const pm = () => overview.data?.conversations[0];
  return <ProjectFrame name={p.project.name} code={p.project.code} color={tint(p.project.raw)}
    aside={str(p.project.raw.description) || undefined} facet={p.facet} contained
    onClose={p.onClose} onChange={go} path={f => {
      const target = toTarget(projectFacetPath(p.project.id, f));
      return f === 'results' ? target + taskReadContext(new URLSearchParams(readBookPath().split('?')[1])) : target;
    }}
    actions={pm() ? <Button label="Talk to PM" icon="messages-square"
      onClick={() => openPreviewDetail(go, '/conversations/' + encodeURIComponent(pm()!.code ?? pm()!.id))} /> : undefined}
    state={<FactCounts facts={{ questions: counts()?.questions, working: counts()?.working }} />}>
    <Switch>
      <Match when={p.facet === 'overview'}><ProjectOverview projectId={p.project.id} /></Match>
      <Match when={p.facet === 'pipelines' && p.pipe}>
        <PipelinePage projectId={p.project.id} projectName={p.project.name} pipelineId={pipelineId} tab={p.tab} />
      </Match>
      <Match when={p.facet === 'pipelines'}><ProjectPipelines projectId={p.project.id} /></Match>
      <Match when={p.facet === 'history'}><ProjectHistory projectId={p.project.id} /></Match>
    </Switch>
  </ProjectFrame>;
}

function CrossSummary(p: { rows: CatalogueEntry[] }) {
  const [, go] = useLocation();
  const rows = () => new Map(p.rows.map(entry => [entry.id, entry]));
  const names = () => new Map(p.rows.map(entry => [entry.id, entry.name]));
  const cross = [
    { id: 'summary', label: 'Summary' }, { id: 'tasks', label: 'Tasks' },
    { id: 'delivery', label: 'Delivery' }, { id: 'results', label: 'Results' },
  ];
  return <section class="pwork" data-ui="project-work" aria-label="All projects">
    <TabBar cls="detail-tabs pw-tabs" label="Across projects" tabs={cross} value="summary"
      onChange={facet => go(facet === 'tasks' ? '/projects/tasks' : facet === 'delivery' ? '/projects/delivery' : facet === 'results' ? '/projects/results' : '/projects')} />
    <div class="pw-facet" role="tabpanel" aria-label="Summary"><Summary names={names()} rows={rows()} /></div>
  </section>;
}

function ProjectEditor(p: { reader: boolean; close: () => void }) {
  const [id, setId] = createSignal('');
  const [name, setName] = createSignal('');
  const [description, setDescription] = createSignal('');
  const [domain, setDomain] = createSignal('');
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const save = async () => {
    if (p.reader || busy()) return;
    setBusy(true);
    setError('');
    try {
      const reply = await op('project_create', {
        id: id().trim(), requestId: 'project-facets-create-' + id().trim(), content: {
          settings: { name: name().trim(), description: description().trim(), domain: domain().trim() },
        },
      });
      if (reply.projectId) replaceProject('/projects/NEW');
    } catch (e) { setError(e instanceof Error ? e.message : String(e)); }
    finally { setBusy(false); }
  };
  return <article class="detail" data-ui="detail" data-project-scenario="DB-PROJECT-NEW" tabindex={-1} aria-label="Create project"
    ref={el => { if (!p.reader) requestAnimationFrame(() => requestAnimationFrame(() => el.isConnected && el.querySelector('input')?.focus({ preventScroll:true }))); }}>
    <DetailHead title="Create project"
      actions={<><Button label="Cancel" icon="x" iconOnly onClick={p.close} />
        <Show when={!p.reader}><Button label="Simulate create" icon="save" kind="primary" busy={busy()} onClick={() => void save()} /></Show></>} />
    <Show when={!p.reader} fallback={<Empty text="This fixture reader has no create grant." />}>
      <p class="muted">Simulation. This form creates an in-memory fixture project.</p>
      <Show when={error()}>{value => <ErrorBanner text={value()} />}</Show>
      <DetailSection title="Identity">
        <TextField label="Project ID" value={id()} onChange={setId} />
        <TextField label="Name" value={name()} onChange={setName} />
        <TextField label="Description" value={description()} onChange={setDescription} multiline />
        <TextField label="Domain" value={domain()} onChange={setDomain} />
      </DetailSection>
    </Show>
  </article>;
}

const outputBytes = new TextEncoder().encode(outputText);
const outcomeBytes = new TextEncoder().encode(outcomeText);
const outcomeArtifact = {
  ...outputArtifact, id: outcome.id, code: outcome.code, name: outcome.name,
  summary: outcome.title, size: outcomeBytes.length,
};
function OutputResult(p: { trial?: boolean }) {
  const artifact = () => p.trial ? outcomeArtifact : outputArtifact;
  const bytes = () => p.trial ? outcomeBytes : outputBytes;
  const close = () => p.trial
    ? bookCloseContext(outcomeReturn, outcomeFocus)
    : closePreviewDetail(() => replaceProject(pipelinePath));
  return <article class="detail" data-ui="detail" data-project-scenario={p.trial ? 'trial-outcome' : 'generated-output'}
    tabindex={-1} aria-label={p.trial ? 'ARC trial outcome result' : 'Generated result'}>
    <DetailHead title={p.trial
      ? <span data-book-arrival tabindex={-1}>{outcome.title}</span>
      : 'Synthetic recognition output'}
      closeLabel={p.trial ? 'Close result and return to Trial plan' : undefined} onClose={close} />
    <ResultViewer name={artifact().name} type="JSON" size={bytes().length}
      source={p.trial ? 'ARC Project Results · Recorded trial outcome fixture' : 'ARC pipeline · Synthetic result'}
      code={artifact().code} id={artifact().id} copies={[]} tabs={['Preview']} tab="Preview" onTab={() => {}}>
      <ArtifactView a={artifact()} src="" read={async () => new Response(bytes())} initialMode="preview" />
    </ResultViewer>
  </article>;
}

export const projectCards: EntityCardSource = {
  useCard(ref) {
    if (ref.kind === 'result' && (ref.code === outcome.code || ref.id === outcome.id))
      return { error: null, data: {
        id: outcome.id, kind: 'result', code: outcome.code, title: outcome.title,
        projectId: outcomeArtifact.projectId, path: null, state: 'stored', facts: [],
      } };
    const mine = ref.kind === 'result' && (ref.code === outputCode || ref.id === outputArtifact.id);
    return mine ? { data: { id: outputArtifact.id, kind: 'result', code: outputCode, title: outputArtifact.summary,
      projectId: outputArtifact.projectId, path: '#' + outputPath, state: 'stored', facts: [] }, error: null }
      : { data: null, error: 'This reference is outside the mounted Project sample.' };
  },
  open: to => { if (to === '#' + outputPath) openPreviewDetail(() => {}, outputPath); },
};

/** The control column: one row per project with readiness, name and code, and its live facts (OR-22, OR-29). */
function Catalogue(props: {
  rows: CatalogueEntry[]; pending: boolean; error: string | null; reload: () => void;
  selected?: string; creating: boolean; canCreate: boolean; onOpen: (id: string) => void; onCreate: () => void;
}) {
  const [query, setQuery] = createSignal('');
  // Ignored projects are hidden everywhere for this person (OR-34); a project the URL names still opens.
  const shown = createMemo(() => props.rows.filter(p => matchSearch(query(), `${p.name} ${p.id} ${p.code}`, { project: p.id })));
  const view = useProjectsView();
  const counts = createMemo(() => new Map((view.data?.catalogue ?? []).filter(c => c.projectId).map(c => [c.projectId!, c])));
  const working = createMemo(() => new Map([...counts()].map(([p, c]) => [p, c.working])));
  const inFlight = createMemo(() => new Map([...counts()].map(([p, c]) => [p, c.inFlight])));
  const asks = createMemo(() => new Map([...counts()].map(([p, c]) => [p, c.questions])));
  return (
    <>
      <ShellActions>
        <Button label="New project" icon="plus" iconOnly kind="primary" pressed={props.creating} disabledReason={props.canCreate ? undefined : "This fixture reader has no create grant"} onClick={props.onCreate} />
      </ShellActions>
      <Show when={props.error}>{err => <ErrorBanner text={`Projects did not load: ${err()}`} onRetry={props.reload} />}</Show>
      <section class="panel" data-ui="project-catalogue" data-project-scenario="DB-PROJECT-CATALOGUE">
        <ListFrame pending={props.pending} bar={<FilterBar query={query()} onQuery={setQuery} placeholder="Find project" shown={shown().length} total={props.rows.length} />}>
          <Switch
            fallback={
              <VirtualList
                fill
                items={shown()}
                getKey={p => p.id}
                rowHeight={ROW2}
                follow="top"
                label="Projects"
                columns="var(--size-row) minmax(0,1fr) auto"
                rowClass={p => (p.id === props.selected ? 'sel pcat' : 'pcat')}
                render={p => {
                  const r = readiness(p.raw);
                  const desc = [str(p.raw.description).trim(), str(p.raw.domain).trim()].filter(Boolean).join(' · ');
                  return (
                    <>
                      <span class="lead"><ProjectTile code={p.code} color={tint(p.raw)} pattern={str(p.raw.pattern)} label={p.code || undefined} /></span>
                      <span class="tt pcat-tt">
                        <a class="title row-link" data-book-focus={'project-catalogue-' + p.code} href={'#' + toTarget('/projects/' + encodeURIComponent(projectSegment(p.id)))} onClick={e => { if (e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return; e.preventDefault(); e.currentTarget.focus({preventScroll:true}); props.onOpen(p.id); }}>{p.name}</a>
                        <Show when={desc}><span class="pcat-desc">{desc}</span></Show>
                      </span>
                      <span class="rz">
                        <FactCounts facts={{
                          setup: r.state === 'ready' ? undefined : true,
                          questions: asks().get(p.id),
                          working: working().get(p.id),
                          inFlight: inFlight().get(p.id),
                        }} tips={{ setup: r.reason }} />
                      </span>
                    </>
                  );
                }}
              />
            }
          >
            <Match when={props.pending}><Skeleton rows={6} /></Match>
            <Match when={shown().length === 0}><Empty text={query() ? 'No projects match.' : 'No projects yet.'} /></Match>
          </Switch>
        </ListFrame>
      </section>
    </>
  );
}

/** The cross-project glance (UR-52): what waits for the person, then each project's work in one line, then delivery in flight. */
function Summary(props: { names: Map<string, string>; rows: Map<string, CatalogueEntry> }) {
  const [, go] = useLocation();
  const raw = (id: string) => props.rows.get(id)?.raw;
  const code = (id: string) => props.rows.get(id)?.code ?? '';
  const view = useProjectsView();
  const name = (id: string | null) => (id ? props.names.get(id) ?? id : 'No project');
  // Every project with sessions working or tasks in flight, in name order.
  const lines = createMemo(() => (view.data?.lines ?? []).filter(l => l.projectId).map(l => ({ id: l.projectId!, tasks: l.inFlight, working: l.working }))
    .sort((a, b) => name(a.id).localeCompare(name(b.id))));
  const flight = createMemo(() => view.data?.delivery ?? []);
  return (
    <article class="detail" data-ui="detail" tabindex={-1} aria-label="Projects summary" data-project-scenario="DB-PROJECT-CATALOGUE">
      <DetailSection title="Waiting for you" count={view.data?.waitingTotal || undefined}
        href={'#' + WAITING_HREF} onOpen={() => go(WAITING_HREF)}>
        <Switch fallback={<Preview n={3} items={(view.data?.waiting ?? []).map(q => <AskCard q={q} label={name(q.projectId)} />)} />}>
          <Match when={view.error && !view.data}><ErrorBanner text={`Projects did not load: ${view.error}`} onRetry={view.reload} /></Match>
          <Match when={!view.data}><Skeleton rows={2} /></Match>
          <Match when={view.data!.waitingTotal === 0}><p class="muted">Nothing waits for you.</p></Match>
        </Switch>
      </DetailSection>
      <DetailSection title="In flight">
        <Switch fallback={
          <For each={lines()}>
            {l => (
              <KvRow
                lead={<ProjectTile code={code(l.id)} color={tint(raw(l.id))} pattern={str(raw(l.id)?.pattern)} size="sm" />}
                label={name(l.id)}
                meta={<FactCounts facts={{ working: l.working, inFlight: l.tasks }} />}
                value={<Button label="Open" icon="arrow-right" iconOnly kind="quiet" onClick={() => openPreviewDetail(go, '/projects/' + encodeURIComponent(l.id))} />}
              />
            )}
          </For>
        }>
          <Match when={!view.data}><Skeleton rows={3} /></Match>
          <Match when={lines().length === 0}><p class="muted">No work in the focused projects.</p></Match>
        </Switch>
      </DetailSection>
      <DetailSection title={`Delivery in flight${flight().length ? ' · ' + flight().length : ''}`}>
        <Switch fallback={
          <For each={flight()}>
            {it => (
              <KvRow
                icon="git-pull-request"
                label={it.title || `#${it.number}`}
                meta={<span class="deps"><span class="mono">#{it.number}</span><span>{name(it.projectId ?? null)}</span></span>}
                value={<span class="deps"><StateBadge family="delivery" state={it.stage} compact /><Button label="Open" icon="arrow-right" iconOnly kind="quiet" onClick={() => go('/delivery/' + encodeURIComponent(idOf(it)) + (it.projectId ? '?project=' + encodeURIComponent(it.projectId) : ''))} /></span>}
              />
            )}
          </For>
        }>
          <Match when={!view.data}><Skeleton rows={2} /></Match>
          <Match when={flight().length === 0}><p class="muted">No pull requests in flight.</p></Match>
        </Switch>
      </DetailSection>
    </article>
  );
}
