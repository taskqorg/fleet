// Projects (docs/design-system/pages/projects.md, Target): the project catalogue in the control column; the work area is
// the cross-project summary, or an opened project with its facets Overview · Tasks · Pipelines · Results · Delivery ·
// Setup · History (Overview, Pipelines, a pipeline page and History: project-overview.tsx; Setup: below, board Approved P-A3).
// Tasks, Results and Delivery are the same list views as before, laid out in one column inside the facet (routes.ts maps
// `/projects/FLT/tasks/T-FLT-42` to the Tasks view filtered to the project).
import { markContent } from '../content-timing.ts';
import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { closeWork, useLocation, useSearch, workParent } from '../router.ts';
import {
  Button, ConfigurationFacts, ConfigurationSource, DetailHead, DetailSection, DiffRow, Empty, ErrorBanner, FilterBar, InheritedRows, KvRow, Preview, ListDetail, ListFrame,
  Disclosure, PolicyObservation, ShellActions, Skeleton, StateBadge, TabBar, Totals, VirtualList,
  ROW2, matchSearch, statesOf, type IconName,
  ContextMenu, EntityCode, FactCounts, ProjectTile, ProjectRoleSummary, RowPin, railPinOrder, stamp,
} from '../../../packages/ui/src/index.ts';
import { useOp, useView } from '../store.ts';
import { formatView } from '../../../packages/view-url/view-url.ts';
import { PIN_LISTS, prefs, prefsRead, scopeIds, usePins } from '../prefs.ts';
import { projectIdOf, projectSegment, type ListFacet } from '../routes.ts';
import type { Frame } from '../list-page.tsx';
import { isCode } from '../codes.ts';
import { idOf } from './delivery-model.tsx';
import { ProjectEditor, projectChanges, str, visualAcceptance, visualAcceptanceScope, type ProjectDetailData } from './projects-editor.tsx';
import { Tasks } from './tasks.tsx';
import { Results } from './results.tsx';
import { Delivery } from './delivery.tsx';
import { ProjectGroupMembership, ProjectMyAccess } from './person-groups.tsx';
import { ProjectAccess } from './access-grants.tsx';
import { ProjectApps } from './project-apps.tsx';
import { ProjectServiceReleases } from './project-service-releases.tsx';
import { retentionRuleLabel, retentionRules } from '../project-retention.ts';
import { resourceTotals } from './resources.tsx';
import { Schedule } from './schedule.tsx';
import { AskCard, PipelinePage, ProjectHistory, ProjectOverview, ProjectPipelines, projectFacetPath, useProjectView } from './project-overview.tsx';

type Facet = 'overview' | ListFacet | 'pipelines' | 'setup' | 'my-access' | 'schedule' | 'history';
type CrossFacet = 'summary' | ListFacet;
type Screen = 'projects' | ListFacet;

const FACETS: { id: Facet; label: string }[] = [
  { id: 'overview', label: 'Overview' }, { id: 'setup', label: 'Setup' }, { id: 'my-access', label: 'My access' },
  { id: 'tasks', label: 'Tasks' }, { id: 'pipelines', label: 'Pipelines' }, { id: 'results', label: 'Results' },
  { id: 'delivery', label: 'Delivery' }, { id: 'schedule', label: 'Schedule' }, { id: 'history', label: 'History' },
];
/** Facets served by the projects view itself (`?facet=`); an earlier `?facet=sessions` opens Overview, and the earlier
 * `rules` and `access` open Setup, which replaced them. */
const OWN_FACETS: readonly Facet[] = ['pipelines', 'setup', 'my-access', 'schedule', 'history'];
const MOVED: Record<string, Facet> = { rules: 'setup', access: 'setup' };
const CROSS: { id: CrossFacet; label: string }[] = [
  { id: 'summary', label: 'Summary' }, { id: 'tasks', label: 'Tasks' }, { id: 'delivery', label: 'Delivery' }, { id: 'results', label: 'Results' },
];
const WAITING_HREF = formatView({ view: 'conversations', state: statesOf('session', ['waiting']) });

function isRec(v: unknown): v is Record<string, unknown> {
  return !!v && typeof v === 'object' && !Array.isArray(v);
}

type Setup = NonNullable<ProjectDetailData['setup']>;
type ReadinessItem = Setup['items'][number];
const PROJECT_STATE = { ready: 'Ready', not_ready: 'Not ready', not_proven: 'Not proven' };
const ITEM_STATE = { proven: 'Proven', refused: 'Refused', no_answer: 'No answer', expired: 'Expired', not_tested: 'Not tested yet' };
const itemState = (i: ReadinessItem) => (i.setUp ? ITEM_STATE[i.state] : 'Not set up');
const itemMissing = (i: ReadinessItem) => !i.setUp || i.state !== 'proven';
const itemWhere = (i: ReadinessItem) => (i.hostId ? `${i.label} on ${i.hostId}` : i.label);

/** The one line of a project that is not ready: its state and the first missing item, a known gap before an untested one. */
function readinessHeadline(state: Setup['state'] | undefined, missing: readonly ReadinessItem[]): string | undefined {
  if (!state || state === 'ready') return;
  const first = missing.find(i => !i.setUp || i.state === 'refused' || i.state === 'expired') ?? missing[0];
  return PROJECT_STATE[state] + (first ? `: ${itemWhere(first)}, ${itemState(first).toLowerCase()}` : '');
}

function ReadinessRow(p: { item: ReadinessItem }) {
  const facts = () => {
    const i = p.item;
    return [
      i.since ? `since ${stamp(i.since, Date.now())}` : '',
      i.testedAt ? `tested ${stamp(i.testedAt, Date.now())} by ${i.test}` : '',
      i.note ?? '',
      // An untested item's line is the reason it was not checked; nobody owes a step for Fleet's.
      !i.next ? '' : i.actor === 'Fleet' && i.state === 'not_tested' ? i.next : `${i.actor}: ${i.next}`,
    ].filter(Boolean).join(' · ');
  };
  return <KvRow label={p.item.label} value={itemState(p.item)} meta={facts() || undefined} />;
}

/** Project readiness as the coordinator answers it: what is missing first, the proven items folded, then the other hosts. */
function Readiness(p: { setup: Setup }) {
  const proven = () => p.setup.items.filter(i => !itemMissing(i));
  // The items of a host are all of the judged one, so it is named once.
  const facts = () => [
    p.setup.since ? `since ${stamp(p.setup.since, Date.now())}` : '',
    p.setup.hosts.filter(h => h.judged).map(h => `judged on ${h.hostId}`).join(''),
  ].filter(Boolean).join(' · ') || undefined;
  return (
    <>
      <KvRow label="Project" value={PROJECT_STATE[p.setup.state]} meta={facts()} />
      <For each={p.setup.items.filter(itemMissing)}>{i => <ReadinessRow item={i} />}</For>
      <Show when={proven().length}>
        <Disclosure summary={`Proven items (${proven().length})`} summaryClass="muted">
          <For each={proven()}>{i => <ReadinessRow item={i} />}</For>
        </Disclosure>
      </Show>
      <For each={p.setup.hosts.filter(h => !h.judged)}>
        {h => <KvRow label={`Other host ${h.hostId}`} value={PROJECT_STATE[h.state]}
          meta={h.items.filter(itemMissing).map(i => `${i.label}: ${itemState(i).toLowerCase()}`).join(' · ') || undefined} />}
      </For>
    </>
  );
}

/** The facet path of a project (the router writes the project's code in the address bar). */
const facetPath = (projectId: string, facet: Facet): string => projectFacetPath(projectId, facet);

/**
 * The Projects section. `screen` is the internal screen the router opened: `projects` (the catalogue, a project on
 * one of its own facets) or a list facet; `id` is that screen's item (a project, or a task, result or pull request).
 */
export function Projects(props: { screen: Screen; id?: string }) {
  const [, go] = useLocation();
  const search = useSearch();
  const params = createMemo(() => new URLSearchParams(search()));
  const [creating, setCreating] = createSignal(false);
  const list = useOp('project_list', {});
  const all = createMemo(() => (list.data?.projects ?? []).map(p => ({ id: str(p.id), name: str(p.name) || str(p.id), code: str(p.code), raw: p })));
  // The open project: the item of the projects screen, or the one project a list facet is filtered to.
  const project = createMemo<string | undefined>(() => {
    if (props.screen === 'projects') return props.id ? projectIdOf(props.id) : undefined;
    const ps = (params().get('project') ?? '').split(',').filter(Boolean);
    return ps.length === 1 && ps[0] !== '-' ? ps[0] : undefined;
  });
  const facet = createMemo<Facet>(() => {
    if (props.screen !== 'projects') return props.screen;
    const raw = params().get('facet') ?? '';
    const f = (MOVED[raw] ?? raw) as Facet;
    return OWN_FACETS.includes(f) ? f : 'overview';
  });
  const pipeline = createMemo(() => (facet() === 'pipelines' ? params().get('pipeline') ?? undefined : undefined));
  const item = createMemo(() => (props.screen !== 'projects' ? props.id : undefined));
  const open = createMemo(() => all().find(p => p.id === project()));
  // An opened task or result lives in its own project's facet under its code (UR-69): an earlier link by id, or one
  // outside its project, is replaced by that address once its card is read.
  const kind = createMemo(() => (props.screen === 'tasks' ? 'task' as const : props.screen === 'results' ? 'result' as const : null));
  const card = useOp('entity_card', () => { const it = item(), k = kind(); return it && k ? (isCode(it) ? { code: it } : { kind: k, id: it }) : null; });
  createEffect(() => [card.data, item(), project()] as const, ([c, it, pid]) => {
    if (!c || !it || !(c.id === it || c.uuid === it || c.code?.toUpperCase() === it.toUpperCase())) return;
    if ((c.code && c.code !== it) || (c.projectId && c.projectId !== pid)) {
      const q = new URLSearchParams(search());
      if (c.projectId) q.set('project', c.projectId);
      const state = props.screen === 'tasks' && history.state?.stallTaskOrigin === it
        ? { stallTaskOrigin: c.code ?? it }
        : undefined;
      go(`/${props.screen}/${encodeURIComponent(c.code ?? it)}${q.size ? '?' + q : ''}`, { replace: true, state });
    }
  });
  const openProject = (id: string) => { setCreating(false); go('/projects/' + encodeURIComponent(id)); };
  return (
    <ListDetail
      list={<Catalogue rows={all()} pending={!list.data && !list.error} error={list.error} reload={list.reload} selected={creating() ? undefined : project()} onOpen={openProject} onCreate={() => setCreating(true)} creating={creating()} />}
      detail={
        creating() ? (
          <ProjectEditor id={undefined} onClose={() => setCreating(false)} onSaved={p => openProject(p)} />
        ) : project() ? (
          <Show when={project()} keyed>
            {pid => <ProjectWork id={pid} p={open()} facet={facet()} item={item()} pipeline={pipeline()} tab={params().get('tab') ?? undefined} onClose={() => go('/projects')} />}
          </Show>
        ) : props.screen !== 'projects' ? (
          <CrossWork facet={props.screen} item={item()} />
        ) : undefined
      }
      idle={<CrossWork facet="summary" names={new Map(all().map(p => [p.id, p.name]))} rows={new Map(all().map(p => [p.id, p]))} />}
      detailKey={creating() ? 'create' : (project() ?? (props.screen !== 'projects' ? props.screen : undefined))}
    />
  );
}

/**
 * The Projects screen's one read (projects_view): the catalogue's facts per project and the summary over the focus. The
 * catalogue and the summary ask with the same request, so they share it.
 */
const useProjectsView = () => useView('projects_view', () => (prefsRead.value ? scopeIds() : null), { quiet: 5000 });

/** The colour a project's tile shows: its settings color, else the stored automatic one (OR-72). */
const tint = (raw?: Record<string, unknown>) => str(raw?.color) || str(raw?.autoColor);

type CatalogueEntry = { id: string; name: string; code: string; raw: Record<string, unknown> };

/** The control column: one row per project with readiness, name and code, and its live facts (OR-22, OR-29). */
function Catalogue(props: {
  rows: CatalogueEntry[]; pending: boolean; error: string | null; reload: () => void;
  selected?: string; creating: boolean; onOpen: (id: string) => void; onCreate: () => void;
}) {
  const [query, setQuery] = createSignal('');
  const [menu, setMenu] = createSignal<{ project: CatalogueEntry; at: { x: number; y: number } } | null>(null);
  const pins = usePins(PIN_LISTS.projects);
  // Ignored projects are hidden everywhere for this person (OR-34); a project the URL names still opens.
  const shown = createMemo(() => {
    const matches = new Map(props.rows.filter(p => !prefs.value.ignored.includes(p.id) && matchSearch(query(), `${p.name} ${p.id} ${p.code}`, { project: p.id })).map(p => [p.id, p]));
    return railPinOrder(pins.ids, [...matches.keys()]).map(id => matches.get(id)!);
  });
  let catalogue: HTMLElement | undefined;
  const togglePin = (id: string) => {
    catalogue?.querySelector<HTMLElement>(`[data-key="${CSS.escape(id)}"] .row-link`)?.focus({ preventScroll: true });
    pins.toggle(id);
  };
  const view = useProjectsView();
  const counts = createMemo(() => new Map((view.data?.catalogue ?? []).filter(c => c.projectId).map(c => [c.projectId!, c])));
  const working = createMemo(() => new Map([...counts()].map(([p, c]) => [p, c.working])));
  const inFlight = createMemo(() => new Map([...counts()].map(([p, c]) => [p, c.inFlight])));
  const asks = createMemo(() => new Map([...counts()].map(([p, c]) => [p, c.questions])));
  return (
    <>
      <ShellActions>
        <Button label="New project" icon="plus" iconOnly kind="primary" pressed={props.creating} onClick={props.onCreate} />
      </ShellActions>
      <Show when={props.error}>{err => <ErrorBanner text={`Projects did not load: ${err()}`} onRetry={props.reload} />}</Show>
      <section class="panel" data-ui="project-catalogue" ref={el => { catalogue = el; }}>
        <ListFrame pending={props.pending} bar={<FilterBar query={query()} onQuery={setQuery} placeholder="Find project" shown={shown().length} total={props.rows.length} />}>
          <Switch
            fallback={
              <VirtualList
                fill
                keepRowFocus
                items={shown()}
                getKey={p => p.id}
                rowHeight={ROW2}
                follow="top"
                label="Projects"
                columns="var(--size-row) minmax(0,1fr) auto"
                rowClass={p => `pcat${p.id === props.selected ? ' sel' : ''}${pins.has(p.id) ? ' pin-row' : ''}`}
                onRowMenu={(project, at) => setMenu({ project, at })}
                render={p => {
                  const answer = () => view.data?.setup?.[p.id];
                  const headline = () => readinessHeadline(answer()?.state, answer()?.missing ?? []);
                  const desc = [str(p.raw.description).trim(), str(p.raw.domain).trim()].filter(Boolean).join(' · ');
                  return (
                    <>
                      <Show when={pins.has(p.id)}><span class="lead"><RowPin label={p.name} onToggle={() => togglePin(p.id)} /></span></Show>
                      <span class="lead"><ProjectTile code={p.code} color={tint(p.raw)} pattern={str(p.raw.pattern)} label={p.code || undefined} /></span>
                      <span class="tt pcat-tt">
                        <a class="title row-link" href={'/projects/' + encodeURIComponent(projectSegment(p.id))} aria-keyshortcuts="P"
                          onClick={e => { e.preventDefault(); props.onOpen(p.id); }}
                          onKeyDown={e => { if (e.key === 'p' && !e.altKey && !e.ctrlKey && !e.metaKey) { e.preventDefault(); togglePin(p.id); } }}>{p.name}</a>
                        <Show when={desc}><span class="pcat-desc">{desc}</span></Show>
                      </span>
                      <span class="rz">
                        <FactCounts facts={{
                          setup: headline() ? true : undefined,
                          questions: asks().get(p.id),
                          working: working().get(p.id),
                          inFlight: inFlight().get(p.id),
                        }} tips={{ setup: headline() }} />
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
      <Show when={menu()} keyed>{m => <ContextMenu label={m.project.name} at={m.at} onClose={() => setMenu(null)} items={[pins.has(m.project.id)
        ? { label: 'Unpin', icon: 'pin-off', onClick: () => togglePin(m.project.id) }
        : { label: 'Pin', icon: 'pin', onClick: () => togglePin(m.project.id) }]} />}</Show>
    </>
  );
}

/** A list facet in one column: the opened item replaces the list; with nothing open the view's summary (Delivery's
 * stages and pace, the Tasks and Results totals) sits under the list. */
const column: Frame = p => <>{p.detail ?? <div class="pw-split">{p.list}<Show when={p.idle}>{idle => <div class="pw-idle">{idle()}</div>}</Show></div>}</>;

/** One list facet's view, scoped to a project or across the projects in focus. */
function ListFacetView(props: { facet: ListFacet; item?: string; project?: string }) {
  return (
    <Switch>
      <Match when={props.facet === 'tasks'}><Tasks id={props.item} project={props.project} frame={column} /></Match>
      <Match when={props.facet === 'results'}><Results id={props.item} project={props.project} frame={column} /></Match>
      <Match when={props.facet === 'delivery'}><Delivery id={props.item} project={props.project} frame={column} /></Match>
    </Switch>
  );
}

/** The work area with no project open: Summary, Tasks, Delivery and Results over every project in the focus. */
function CrossWork(props: { facet: CrossFacet; item?: string; names?: Map<string, string>; rows?: Map<string, CatalogueEntry> }) {
  const [, go] = useLocation();
  return (
    <section class="pwork" data-ui="project-work" aria-label="All projects">
      <TabBar cls="detail-tabs pw-tabs" label="Across projects" tabs={CROSS} value={props.facet} onChange={f => go(f === 'summary' ? '/projects' : '/' + f)} />
      <div class="pw-facet" role="tabpanel" aria-label={CROSS.find(c => c.id === props.facet)?.label}>
        <Show when={props.facet !== 'summary'} fallback={<Summary names={props.names ?? new Map()} rows={props.rows ?? new Map()} />}>
          <ListFacetView facet={props.facet as ListFacet} item={props.item} />
        </Show>
      </div>
    </section>
  );
}

/** The cross-project glance (UR-52): what waits for the person, then each project's work in one line, then delivery in flight. */
function Summary(props: { names: Map<string, string>; rows: Map<string, CatalogueEntry> }) {
  const [, go] = useLocation();
  const raw = (id: string) => props.rows.get(id)?.raw;
  const code = (id: string) => props.rows.get(id)?.code ?? '';
  const view = useProjectsView();
  markContent('/projects', view);
  const name = (id: string | null) => (id ? props.names.get(id) ?? id : 'No project');
  // Every project with sessions working or tasks in flight, in name order.
  const lines = createMemo(() => (view.data?.lines ?? []).filter(l => l.projectId).map(l => ({ id: l.projectId!, tasks: l.inFlight, working: l.working }))
    .sort((a, b) => name(a.id).localeCompare(name(b.id))));
  const flight = createMemo(() => view.data?.delivery ?? []);
  return (
    <article class="detail" data-ui="detail" tabindex={-1} aria-label="Projects summary">
      <DetailSection title="Waiting for you" count={view.data?.waitingTotal || undefined}
        href={WAITING_HREF} onOpen={() => go(WAITING_HREF)}>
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
                value={<Button label="Open" icon="arrow-right" iconOnly kind="quiet" onClick={() => go('/projects/' + encodeURIComponent(l.id))} />}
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

/** An opened project: its head, the facet tab bar and the facet. A tab never rebuilds the control column (OR-47). */
function ProjectWork(props: {
  id: string; p?: { name: string; code: string; raw: Record<string, unknown> }; facet: Facet; item?: string; pipeline?: string; tab?: string; onClose: () => void;
}) {
  const [, go] = useLocation();
  const search = useSearch();
  const close = () => {
    const params = new URLSearchParams(search());
    if (props.facet === 'setup' && (params.has('source') || params.has('edit'))) {
      closeWork(facetPath(props.id, 'setup'));
    } else if (props.facet === 'setup' && /^\/library\/bots\//.test(workParent(''))) {
      closeWork('/projects');
    } else {
      props.onClose();
    }
  };
  // The head's counts come from the catalogue's read; Talk to PM finds the PM conversation in the Overview's read.
  const catalogue = useProjectsView();
  const counts = createMemo(() => catalogue.data?.catalogue.find(c => c.projectId === props.id));
  const overview = useProjectView(() => props.id);
  const asks = () => counts()?.questions ?? 0;
  const working = () => counts()?.working ?? 0;
  const ready = createMemo(() => {
    const answer = catalogue.data?.setup?.[props.id];
    return readinessHeadline(answer?.state, answer?.missing ?? []);
  });
  const pmProfile = createMemo(() => {
    const settings = isRec(props.p?.raw.settings) ? props.p!.raw.settings : {};
    const roles = isRec(settings.roles) ? settings.roles : {};
    return str(roles.pm) || 'pm';
  });
  // The name as edited in Setup, before Save (the editor's draft), heads the project while the editor is open.
  const [draftName, setDraftName] = createSignal('', { ownedWrite: true });
  const title = () => (props.facet === 'setup' && draftName() ? draftName() : props.p?.name ?? props.id);
  // After the name, muted: `description · domain` (board P-A1); nothing when both are empty.
  const aside = () => [str(props.p?.raw.description).trim(), str(props.p?.raw.domain).trim()].filter(Boolean).join(' · ');
  // Talk to PM opens the project's PM conversation (OR-51); with none yet, a new conversation on the project's pm role.
  const pmSession = createMemo(() => overview.data?.pm ?? (overview.data?.conversations ?? []).find(s => s.profileId === pmProfile()));
  const talk = () => {
    const pm = pmSession();
    go(pm ? '/conversations/' + encodeURIComponent(pm.code ?? pm.id) : '/conversations/new?in=' + encodeURIComponent(props.id) + '&role=pm');
  };
  return (
    <section class="pwork" data-ui="project-work" aria-label={props.p?.name ?? props.id}>
      <DetailHead
        lead={<ProjectTile code={props.p?.code ?? ''} color={tint(props.p?.raw)} pattern={str(props.p?.raw.pattern)} size="lg" label={props.p?.code || undefined} />}
        title={title()}
        aside={aside() || undefined}
        onClose={close}
        actions={<Button label="Talk to PM" icon="messages-square" onClick={talk} />}
        state={
          <>
            <FactCounts facts={{ questions: asks(), working: working() }} />
            <Show when={ready()}>{r => <span class="t-attention" data-tip="Fix it in Setup">{r()}</span>}</Show>
          </>
        }
      />
      <TabBar cls="detail-tabs pw-tabs" label="Project facets" tabs={FACETS} value={props.facet} onChange={f => go(facetPath(props.id, f))} />
      <div class="pw-facet" role="tabpanel" aria-label={FACETS.find(f => f.id === props.facet)?.label}>
        <Switch>
          <Match when={props.facet === 'overview'}>
            <ProjectOverview projectId={props.id} />
          </Match>
          <Match when={props.facet === 'pipelines' && props.pipeline}>
            {pid => <PipelinePage projectId={props.id} projectName={props.p?.name ?? props.id} pipelineId={pid()} tab={props.tab} />}
          </Match>
          <Match when={props.facet === 'pipelines'}>
            <ProjectPipelines projectId={props.id} />
          </Match>
          <Match when={props.facet === 'schedule'}>
            {/* The facet brings its own scroller, as History does. */}
            <article class="detail" data-ui="detail" tabindex={-1} aria-label="Schedule"><Schedule project={props.id} /></article>
          </Match>
          <Match when={props.facet === 'history'}>
            <ProjectHistory projectId={props.id} />
          </Match>
          <Match when={props.facet === 'my-access'}><ProjectMyAccess projectId={props.id} /></Match>
          <Match when={props.facet === 'setup'}>
            <ProjectSetup projectId={props.id} name={props.p?.name ?? props.id} raw={props.p?.raw} onName={setDraftName} />
          </Match>
          <Match when={props.facet === 'tasks' || props.facet === 'results' || props.facet === 'delivery'}>
            <ListFacetView facet={props.facet as ListFacet} item={props.item} project={props.id} />
          </Match>
        </Switch>
      </div>
    </section>
  );
}

/* ---------- Setup (board Approved P-A3): the project's settings read as plain values; a pencil opens the editor ---------- */

const recs = (v: unknown): Record<string, unknown>[] => (Array.isArray(v) ? v.filter(isRec) : []);

/** A repository's host and `owner/repo` from its remote: `git@host:owner/repo.git`, `ssh://git@host:22/owner/repo.git` or an https URL. */
function remoteParts(remote: string): { host: string; path: string } {
  const r = remote.trim();
  const scp = /^[^@/\s]+@([^:/\s]+):(.+)$/.exec(r);
  let host = '', path = r;
  if (scp) { host = scp[1]; path = scp[2]; } else {
    try { const u = new URL(r); host = u.hostname; path = u.pathname; } catch { /* a bare path stays as it is */ }
  }
  return { host, path: path.replace(/^\/+/, '').replace(/\/+$/, '').replace(/\.git$/, '') };
}

const FORGE: Record<string, string> = { github: 'GitHub', gitlab: 'GitLab' };
/** How a change lands, in words: "merge request, squash, merged automatically", or "pushed to the default branch". */
function changesLine(integration: Record<string, unknown>, repos: Record<string, unknown>[]): string {
  const { direct, request, method, autoMerge } = projectChanges(integration, repos);
  return direct ? 'pushed to the default branch' : [request, method, autoMerge ? 'merged automatically' : 'merged by hand'].join(', ');
}

/** Settings that Setup reads as its own sections (Code, Where agents work, Who works) or that the Pipelines facet shows. */
const SHOWN = new Set(['serviceReleases', 'repos', 'environments', 'roles', 'integration.mode', 'integration.mergeMethod', 'integration.autoMerge', 'capability', 'recommendedMethod']);

/**
 * Setup: About (the context text), Code, Where agents work, Who works, Access, Apps, Open questions, then what differs from the
 * shared defaults with "Inherited defaults (N)" folded (OR-45). Each section's pencil opens the project editor in place of
 * the reading; its Save is the one write, and Close (or a verified save) returns to the reading.
 */
function ProjectSetup(props: { projectId: string; name: string; raw?: Record<string, unknown>; onName: (name: string) => void }) {
  const [, go] = useLocation();
  const search = useSearch();
  const params = createMemo(() => new URLSearchParams(search()));
  const setupPath = () => facetPath(props.projectId, 'setup');
  const sourcePath = () => setupPath() + '&source=setup';
  const editing = () => params().get('edit');
  const source = () => params().get('source') === 'setup';
  const doc = useOp('project_context', () => ({ projectId: props.projectId }));
  const view = useProjectView(() => props.projectId);
  const settings = createMemo<Record<string, unknown>>(() => (isRec(doc.data?.settings) ? doc.data.settings : {}));
  const about = createMemo(() => {
    const files = Array.isArray(doc.data?.context) ? doc.data.context : [];
    const file = files.find(f => isRec(f) && f.path === 'rules.md') ?? files[0];
    return str(isRec(file) ? file.text : '').split(/\n\s*\n/).map(p => p.trim()).filter(Boolean);
  });
  const repos = createMemo(() => recs(settings().repos));
  const envs = createMemo(() => recs(settings().environments));
  // Who works (ProjectRoleSummary): the project's own assignments, then the inherited system defaults (fleet-pm-agent.md §4a).
  const ownRoles = createMemo(() => (isRec(settings().roles)
    ? Object.fromEntries(Object.entries(settings().roles as Record<string, unknown>).map(([role, profile]) => [role, str(profile)]))
    : {}));
  const roleDefaults = () => (isRec(doc.data?.defaultRoles) ? doc.data.defaultRoles as Record<string, string> : undefined);
  const integration = createMemo(() => (isRec(settings().integration) ? settings().integration as Record<string, unknown> : {}));
  const visual = createMemo(() => visualAcceptance(settings()));
  const dataClass = () => str(settings().data) || undefined;
  const worktree = () => { const value = settings().worktree; return isRec(value) ? str(value.envMode) : ''; };
  const retention = createMemo(() => retentionRules(settings().artifact_rules));
  const usage = createMemo(() => resourceTotals(doc.data?.resources, { hideUnavailable: true }));
  const close = () => { props.onName(''); closeWork(setupPath()); };
  const edit = (section: string) => (
    <Show when={doc.data?.canEdit}>
      <Button label={'Edit ' + section} icon="pencil" iconOnly kind="quiet" disabledReason={current() ? undefined : 'Configuration observation is stale'} returnKey={'setup-edit-' + section}
        onClick={e => go(setupPath() + '&edit=' + encodeURIComponent(section), { retainSource: true, opener: e.currentTarget as HTMLElement })} />
    </Show>
  );
  const current = () => doc.state === 'current' && !doc.stale && !doc.error;
  const status = (index: number) => {
    if (!current()) return 'Observation is stale. Check policy before relying on it.';
    switch (doc.data?.retentionPolicy?.find(row => row.index === index)?.state) {
      case 'pending': return 'Saved · apply pending. The store has no confirmation for this rule.';
      case 'confirmed': return 'Confirmed store policy for this rule. Individual results are checked separately.';
      default: return 'Policy observation unavailable.';
    }
  };
  const repoLink = (r: Record<string, unknown>) => {
    const { host, path } = remoteParts(str(r.remote));
    if (!/^[\w.-]+$/.test(host) || !path) return;
    return 'https://' + host + '/' + path.split('/').map(encodeURIComponent).join('/');
  };
  const pinnedSources = createMemo(() => recs(settings().contextSources).flatMap(source => {
    const repo = repos().find(r => r.id === source.repo);
    const root = repo && repoLink(repo);
    const rev = str(source.revision);
    if (!root || !/^[a-f0-9]{40}$/i.test(rev)) return [];
    const blob = repo.forge === 'gitlab' ? '/-/blob/' : '/blob/';
    return recs(source.core).map(file => {
      const path = str(file.path);
      return { path, href: root + blob + rev + '/' + path.split('/').map(encodeURIComponent).join('/') };
    }).filter(file => file.path);
  }));
  const fleetContract = createMemo(() => {
    const repo = props.projectId === 'fleet' && repos().find(r => repoLink(r) === 'https://github.com/taskqorg/fleet');
    const branch = repo && str(repo.defaultBranch);
    return repo && branch ? repoLink(repo) + '/blob/' + encodeURIComponent(branch) + '/fleet.md' : undefined;
  });
  const fromBot = () => /^\/library\/bots\//.test(workParent(''));
  const closeSource = () => closeWork(setupPath());
  return (
    <Show when={!editing() || !doc.data?.canEdit} fallback={
      <ProjectEditor id={props.projectId} rolesOnly={editing() === 'agent roles'} retentionOnly={editing() === 'result retention'} repositoriesFirst={editing() === 'repositories'} code={str(props.raw?.code)} autoColor={str(props.raw?.autoColor)} embedded onName={props.onName} onClose={close} onSaved={() => { doc.reload(); close(); }} />
    }>
      <article class="detail configuration-pane" data-ui="project-setup" tabindex={-1} aria-label="Setup">
        <Show when={editing() && doc.data && !doc.data.canEdit}>
          <ErrorBanner text="Access denied. This project setup is read-only." />
        </Show>
        <Show when={doc.data && !doc.data.canEdit && !editing()}><p role="status" class="muted">Read-only configuration</p></Show>
        <Show when={doc.data && !current()}><p class="muted" role="status">Showing the last project settings. Current readiness and access are unknown.</p></Show>
        <Switch>
          <Match when={doc.error && !doc.data}><ErrorBanner text={`Setup did not load: ${doc.error}`} onRetry={doc.reload} /></Match>
          <Match when={!doc.data}><Skeleton rows={6} /></Match>
          <Match when={doc.data}>
            <Show when={source()} fallback={<>
              <ProjectGroupMembership projectId={props.projectId} />
              <DetailSection title="Access grants"><ProjectAccess projectId={props.projectId} data={dataClass()} /></DetailSection>
              <Show when={props.projectId} keyed>{project =>
                <ProjectServiceReleases project={project} current={current()} services={doc.data?.serviceReleases ?? []} />
              }</Show>
              <DetailSection title="Readiness" action={fromBot() ? <Button label="Return to bot" icon="arrow-left" iconOnly onClick={() => closeWork(setupPath())} /> : undefined}>
                <ConfigurationFacts rows={[
                  { label: 'Repository', value: <For each={repos()} fallback="No repository configured">{r => <div><a href={repoLink(r)}>{remoteParts(str(r.remote)).path || 'Repository'}</a></div>}</For> },
                  { label: 'Worker environment', value: envs().length ? `${envs().length} configured` : 'No environment configured' },
                  { label: 'Task intake', value: view.error || view.stale || view.state !== 'current' ? 'Observation unavailable' : !view.data ? 'Checking…' : view.data.pm?.code
                    ? <EntityCode kind="conversation" id={view.data.pm.id} code={view.data.pm.code} />
                    : 'No project PM conversation observed' },
                ]} />
                <Show when={doc.data?.setup}>{setup => <Readiness setup={setup()} />}</Show>
              </DetailSection>
              <DetailSection title="Placement">
                <Button label="Balancing" icon="sliders-horizontal" kind="quiet" returnKey="setup-balancing"
                  onClick={e => go('/balancing?project=' + encodeURIComponent(props.projectId), { retainSource: true, opener: e.currentTarget as HTMLElement })} />
              </DetailSection>
              <DetailSection title="Result retention" action={edit('result retention')}>
                <ConfigurationFacts rows={[
                  { label: current() ? 'Saved rules' : 'Last observed rules',
                    value: <For each={retention()} fallback={current() ? 'No age-based rule configured' : 'Current rules unavailable'}>{rule => <div>{retentionRuleLabel(rule)}</div>}</For> },
                  { label: 'Scope', value: props.name + ' results' },
                  { label: 'Revision', value: String(doc.data?.revision ?? 'Unknown') },
                ]} />
                <Button label="Project definition" icon="file-text" returnKey="setup-source"
                  onClick={e => go(sourcePath(), { retainSource: true, opener: e.currentTarget as HTMLElement })} />
              </DetailSection>
              <PolicyObservation onRefresh={retention().length || !current() ? doc.reload : undefined}>
                <For each={retention()} fallback={<p class="muted">{current()
                  ? 'No project age-based retention policy is configured.' : 'Current retention policy is unknown. Check policy to refresh.'}</p>}>
                  {(rule, index) => <KvRow label={retentionRuleLabel(rule)} value={status(index())} />}
                </For>
              </PolicyObservation>
              <DetailSection title="Resources">
                <ConfigurationFacts rows={[
                  { label: 'Work placement', value: worktree() || 'Shared worktree default' },
                  { label: 'Usage', value: <Show when={current() && usage().length} fallback={current() ? 'Usage observation unavailable' : 'Usage observation is stale'}>
                    <Totals items={usage()} compact />
                  </Show> },
                ]} />
              </DetailSection>
            <DetailSection title="About" action={edit('project details')}>
              <div class="pw-list">
                  <div class="pw-line"><span class="pw-k">Colour</span><span class="pw-line-m"><ProjectTile code={str(props.raw?.code)} color={str(doc.data?.color) || str(props.raw?.autoColor)} pattern={str(doc.data?.pattern)} size="sm" /> {str(doc.data?.color) || `${str(props.raw?.autoColor) || 'auto'} (auto)`}{str(doc.data?.pattern) === 'hatch' ? ' · hatched' : ''}</span></div>
                  <Show when={str(doc.data?.description).trim()}>{d => <div class="pw-line"><span class="pw-k">Description</span><span class="pw-line-m">{d()}</span></div>}</Show>
                  <Show when={str(doc.data?.domain).trim()}>{d => <div class="pw-line"><span class="pw-k">Domain</span><span class="pw-line-m">{d()}</span></div>}</Show>
              </div>
              <div class="pw-about">
                <For each={about()} fallback={<p class="muted">Nothing written about {props.name} yet.</p>}>{p => <p>{p}</p>}</For>
              </div>
            </DetailSection>
            <DetailSection title="Code" action={edit('repositories')}>
              <div class="pw-list">
                <For each={repos()} fallback={<div class="pw-line"><span class="muted">No repository.</span></div>}>
                  {r => {
                    const parts = remoteParts(str(r.remote));
                    const where = [FORGE[str(r.forge)] ?? str(r.forge), str(r.host) || parts.host].filter(Boolean).join(' · ');
                    return (
                      <div class="pw-line">
                        <span class="pw-k">Repository</span>
                        <span class="pw-line-m"><span class="mono">{parts.path || str(r.id)}</span><Show when={where}><span class="muted">{where}</span></Show></span>
                        <Show when={str(r.defaultBranch)}>{b => <span class="mono muted" data-tip="Default branch">{b()}</span>}</Show>
                      </div>
                    );
                  }}
                </For>
                <div class="pw-line">
                  <span class="pw-k">Changes</span>
                  <span class="pw-line-m">{changesLine(integration(), repos())}</span>
                </div>
              </div>
            </DetailSection>
            <DetailSection title="Visible results" action={edit('visible results')}>
              <div class="pw-list">
                <div class="pw-line"><span class="pw-k">Accepted by</span><span class="pw-line-m">{visual().person ? 'A person' : 'Another agent'}</span></div>
                <Show when={!visual().person}><div class="pw-line"><span class="pw-k">Conditions</span><span class="pw-line-m">{visual().conditions}</span></div></Show>
              </div>
              <p class="muted">{visualAcceptanceScope(visual().person)}</p>
            </DetailSection>
            <DetailSection title="Where agents work" action={edit('environments')}>
              <Show when={envs().length > 0} fallback={<p class="muted">No environment yet.</p>}>
                <div class="pw-list">
                  <For each={envs()}>
                    {e => (
                      <div class="pw-line">
                        <span class="pw-k">{str(e.hostId) || 'Any host'}</span>
                        <span class="pw-line-m"><span>Configured checkout</span><Show when={repos().length > 1 && str(e.repo)}>{r => <span class="muted">{r()}</span>}</Show></span>
                      </div>
                    )}
                  </For>
                </div>
              </Show>
            </DetailSection>
            <ProjectRoleSummary defaults={roleDefaults()} own={ownRoles()} action={edit('agent roles')} />
            <DetailSection title="Apps">
              <ProjectApps projectId={props.projectId} />
            </DetailSection>
            <Show when={(view.data?.waiting.length ?? 0) > 0}>
              <DetailSection title="Open questions">
                <For each={view.data!.waiting}>{q => <AskCard q={q} />}</For>
              </DetailSection>
            </Show>
            <ProjectSettingsDiff reply={doc.data ?? null} />
            </>}>
              <ConfigurationSource onClose={closeSource} rows={[
                { label: 'Source', value: 'Fleet project definition' },
                { label: current() ? 'Saved retention' : 'Last observed retention',
                  value: <For each={retention()} fallback={current() ? 'No age-based rule configured' : 'Current rules unavailable'}>{rule => <div>{retentionRuleLabel(rule)}</div>}</For> },
                { label: 'Scope', value: props.name + ' results' },
                { label: 'Saved revision', value: String(doc.data?.revision ?? 'Unknown') },
                { label: 'Inherited retention', value: 'No shared age-based rule' },
              ]}>
                <Show when={fleetContract()} keyed>{href => <p><a href={href}>Open fleet.md</a></p>}</Show>
                <For each={pinnedSources()}>{file => <p><a href={file.href}>{file.path}</a></p>}</For>
                <For each={repos()}>{r => <Show when={repoLink(r)} keyed>{href => <p><a href={href}>Open {remoteParts(str(r.remote)).path}</a></p>}</Show>}</For>
              </ConfigurationSource>
            </Show>
          </Match>
        </Switch>
      </article>
    </Show>
  );
}

/* ---------- Setup's last block: settings as differences from the shared defaults (OR-45) ---------- */

type DiffField = {
  key: string;
  icon: IconName;
  label: string;
  baseText: string;
  currentText: string;
  isCode?: boolean;
  diff: boolean;
};

function stableVal(v: unknown): string {
  if (v === undefined) return 'null';
  if (Array.isArray(v)) return JSON.stringify(v.map(x => (isRec(x) ? Object.fromEntries(Object.entries(x).sort(([a], [b]) => a.localeCompare(b))) : x)));
  if (isRec(v)) return JSON.stringify(Object.fromEntries(Object.entries(v).sort(([a], [b]) => a.localeCompare(b))));
  return JSON.stringify(v);
}

function fmtVal(v: unknown, emptyLabel = 'none'): string {
  if (v === null || v === undefined || v === '') return emptyLabel;
  if (typeof v === 'boolean' || typeof v === 'number') return String(v);
  if (typeof v === 'string') return v;
  if (Array.isArray(v)) {
    if (v.length === 0) return emptyLabel;
    if (v.every(x => typeof x === 'string')) return (v as string[]).join(', ');
    return `${v.length} configured`;
  }
  if (isRec(v)) {
    const entries = Object.entries(v);
    if (entries.length === 0) return emptyLabel;
    return entries.map(([k, val]) => `${k}=${typeof val === 'string' ? val : JSON.stringify(val)}`).join(', ');
  }
  return String(v);
}

/** The settings Setup does not read as a section: those that differ as diff rows, the rest folded; cost lives in System › Spend. */
function ProjectSettingsDiff(props: { reply: ProjectDetailData | null }) {
  const computed = createMemo(() => {
    const reply = props.reply;
    if (!reply) return { diffs: [] as DiffField[], inherited: [] as DiffField[], unknownKeys: [] as string[] };
    const resolved: Record<string, unknown> = isRec(reply.settings) ? reply.settings : {};
    const authored: Record<string, unknown> = isRec(reply.content?.settings) ? reply.content.settings : {};
    const get = (k: string, sub?: string): unknown => {
      const top = k in resolved ? resolved[k] : authored[k];
      if (!sub) return top;
      return isRec(top) ? top[sub] : undefined;
    };
    const rows: DiffField[] = [];
    const check = (key: string, icon: IconName, label: string, def: unknown, curRaw: unknown, opts: { empty?: string; isCode?: boolean } = {}) => {
      if (SHOWN.has(key)) return;
      const cur = curRaw === undefined ? def : curRaw;
      const isCode = opts.isCode ?? (typeof def === 'string' || typeof def === 'boolean' || typeof def === 'number');
      rows.push({
        key,
        icon,
        label,
        baseText: fmtVal(def, opts.empty ?? 'none'),
        currentText: fmtVal(cur, opts.empty ?? 'none'),
        isCode,
        diff: stableVal(cur) !== stableVal(def),
      });
    };

    // Defaults match go/coordinator/projects.go settingsDefaults.
    check('worktree.envMode', 'git-pull-request', 'Worktree mode', 'worktree', get('worktree', 'envMode'));
    check('worktree.branchPrefix', 'git-pull-request', 'Branch prefix', 'fleet', get('worktree', 'branchPrefix'));
    check('worktree.baseRef', 'git-pull-request', 'Base ref', null, get('worktree', 'baseRef'), { isCode: true });
    check('worktree.startFromOrigin', 'git-pull-request', 'Start from origin', true, get('worktree', 'startFromOrigin'));
    check('worktree.linkPaths', 'link', 'Link paths', [], get('worktree', 'linkPaths'));
    check('worktree.sharedDirectories', 'folder-open', 'Shared directories', [], get('worktree', 'sharedDirectories'));
    check('scripts.setup', 'terminal', 'Setup script', null, get('scripts', 'setup'), { isCode: true });
    check('scripts.teardown', 'terminal', 'Teardown script', null, get('scripts', 'teardown'), { isCode: true });
    check('setupStart', 'play', 'Setup start', 'wait', get('setupStart'));
    check('integration.mode', 'git-merge', 'Integration mode', 'pr', get('integration', 'mode'));
    check('integration.mergeMethod', 'git-merge', 'Merge method', 'squash', get('integration', 'mergeMethod'));
    check('integration.autoMerge', 'git-merge', 'Auto-merge', true, get('integration', 'autoMerge'));
    check('cleanup.keepWhen', 'archive', 'Keep worktree when', ['uncommitted', 'unpushed', 'teardown-failed'], get('cleanup', 'keepWhen'));
    check('identity', 'bot', 'Git identity', null, get('identity'));
    check('subscriptions', 'bell', 'Subscriptions', [], get('subscriptions'));
    check('execution.tools', 'settings', 'Execution tools', [], get('execution', 'tools'));
    check('execution.forge', 'git-pull-request', 'Execution forge', false, get('execution', 'forge'));
    check('execution.profiles', 'bot', 'Execution profiles', [], get('execution', 'profiles'));
    check('errors.bugsink', 'circle-alert', 'Bugsink projects', [], get('errors', 'bugsink'));
    check('presets', 'messages-square', 'Conversation presets', [], get('presets'), { empty: 'system defaults' });
    check('contextSources', 'file-text', 'Context sources', [], get('contextSources'));
    check('artifact_locations', 'save', 'Artifact locations', null, get('artifact_locations'));
    check('roles', 'bot', 'Agent roles', {}, get('roles'));
    check('repos', 'git-pull-request', 'Repositories', [], get('repos'));
    check('environments', 'panels-top-left', 'Environments', [], get('environments'));
    check('capability', 'rows-3', 'Capability', null, authored.capability ?? null);
    check('recommendedMethod', 'circle-check', 'Recommended method', null, authored.recommendedMethod ?? null, { empty: 'shared default' });

    return {
      diffs: rows.filter(r => r.diff),
      inherited: rows.filter(r => !r.diff),
      unknownKeys: Array.isArray(reply.unknownKeys) ? reply.unknownKeys : [],
    };
  });

  return (
    <Show when={props.reply}>
      <Show when={computed().diffs.length > 0 || computed().unknownKeys.length > 0}>
        <DetailSection title="Differs from defaults" count={computed().diffs.length || undefined}>
          <For each={computed().diffs}>{f => <DiffRow field={f.label} value={f.currentText} base={f.baseText} />}</For>
          <Show when={computed().unknownKeys.length > 0}>
            <KvRow icon="triangle-alert" label="Unknown keys" meta={computed().unknownKeys.join(', ')} />
          </Show>
        </DetailSection>
      </Show>
      <div class="pw-defaults">
        <Show when={computed().inherited.length > 0}>
          <InheritedRows count={computed().inherited.length}>
            <For each={computed().inherited}>{f => <DiffRow field={f.label} value={f.currentText} base={f.baseText} />}</For>
          </InheritedRows>
        </Show>
      </div>
    </Show>
  );
}
