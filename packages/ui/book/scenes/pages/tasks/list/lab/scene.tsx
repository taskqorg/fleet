import { createEffect, createMemo, createSignal, For, Match, onSettled, Show, Switch } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  Button, CatalogueTree, Choice, DetailHead, EntityCode, DetailSection, Empty, ErrorBanner, Icon, InlineForm, KvRow, ListDetail,
  MatrixCell, Num, ProjectTile, SearchBox, Skeleton, StepList, TabBar, TextField,
  type CatalogueTreeNode, type StepItem,
} from '../../../../../../src/index.ts';
import { EvidenceFacts, analysisSelectionFocus, evidenceId, evidenceUseCase, originIsAttached, sourceFocus, sourcePath } from './work-analysis.tsx';
import { bookClose, bookCloseContext, bookHasContext, bookOpenContext, bookNavigate as navigate, isLiveEntry } from '../routes.ts';
import { outcomeFocus, trialEvidence } from './recorded-evidence.ts';
import { labRunCode, labRunFocus } from '../execution/fixture.ts';
import { runForTrial } from '../execution/scene.tsx';
import { advance, closeTo, current, focusPane, parsed, replaceKeepingArrival, restoreEntry, withQuery } from './lab-navigation.ts';
import {
  useFixture, writeFixture, collectionPath, analysisDraftId, draftId, experiment, experimentId, experimentPath, launcherPath, modeOf, personalId,
  personalPath, pipeline, project, projectPath, trialKey, useCase, useCasePath, variants,
  type Draft, type Mode, type Trial,
} from './lab-fixture.ts';

const fixtureExtra = (mode: Mode) => ({ fixture: mode });
const named = (id: string, label: string) => ({ id, label });
const sections = [
  named('trials', 'Trials'), named('variants', 'Variants'), named('decision', 'Decision'),
  named('assessment', 'Assessment'), named('recommendation', 'Recommendation'),
] as const;
const filters = [named('all', 'All trials'), named('pass', 'Passed'), named('issues', 'Needs attention')];
const atMode = (path: string, mode: Mode) => mode === 'readonly' ? path : withQuery(path, { fixture: mode });
const sample = <T,>(x: unknown) => (x as { sample?: T } | undefined)?.sample;
const shortVariant = (id: Trial['variant']) => variants.find(v => v.id === id)!.label;

function Action(props: Parameters<typeof Button>[0] & { focusKey: string }) {
  // Keep the shared button's behaviour. The wrapper names the return target.
  return <span class="lab-action" data-lab-key={props.focusKey}><Button {...props} /></span>;
}
const contentLaunchers = new Set([
  'idle-archive-case', 'collection-archive', 'case-experiment', 'case-recommendation', 'project-experiment', 'project-entry', 'personal-lab',
]);
function Link(p: { to: string; lead?: Parameters<typeof Icon>[0]['name']; focusKey: string; children: JSX.Element; line?: boolean; nextKey?: string }) {
  return <a href={'#' + p.to} data-lab-key={p.focusKey} data-book-focus={contentLaunchers.has(p.focusKey) ? p.focusKey : undefined} class={p.line ? 'pw-line' : 'row-link lab-link'}
    onClick={e => {
      if (e.button !== 0 || e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return;
      e.preventDefault();
      if (contentLaunchers.has(p.focusKey)) {
        bookOpenContext(p.to, p.focusKey, ['[data-lab-pane]', '.work-idle', '.split-list', '.lab-list .cat-tree .vl']);
        focusPane(p.to, p.nextKey ?? 'heading');
      } else advance(p.to, p.focusKey, p.nextKey ?? 'heading');
    }}>
    <Show when={p.lead}>{icon => <Icon name={icon()} />}</Show>
    {p.children}
  </a>;
}
function Heading(p: { children: JSX.Element }) { return <span data-lab-key="heading" tabindex={-1}>{p.children}</span>; }
function ReadMode(p: { mode: Mode; personal?: boolean }) {
  return <span class="lab-read"><Icon name={p.mode === 'editor' ? 'pencil' : 'shield'} />
    {p.mode === 'editor' ? 'Simulation · editor' : p.mode === 'stale' ? 'Read only · stale data' : p.personal ? 'Personal scope · read only' : 'Read only'}</span>;
}
function Pane(p: { label: string; children: JSX.Element }) {
  return <article class="detail lab-preview-pane" data-lab-pane data-ui="detail" tabindex={-1} aria-label={p.label}>{p.children}</article>;
}

export function LabPreview(props: { path: string }) {
  const address = () => props.path;
  const url = createMemo(() => parsed(address()));
  const path = () => url().pathname;
  const mode = () => modeOf(url().searchParams.get('fixture'));
  const personal = () => path() === personalPath || path().startsWith(personalPath + '/');
  const featured = () => path() === useCasePath || path().startsWith('/lab/use-case:');
  const collection = () => path() === collectionPath;
  const draft = () => path() === '/lab/new' || path() === '/lab/' + draftId || path() === '/lab/' + analysisDraftId;
  const selected = () => path() === experimentPath;
  const projectEntry = () => path() === parsed(projectPath).pathname && url().searchParams.get('tab') === 'experiments';
  const inLab = () => path() === '/lab' || path().startsWith('/lab/');
  const [searchText, setSearchText] = createSignal('');
  const narrow = matchMedia('(max-width: 600px)');
  const [phone, setPhone] = createSignal(narrow.matches);
  onSettled(() => {
    const update = () => setPhone(narrow.matches);
    narrow.addEventListener('change', update);
    return () => narrow.removeEventListener('change', update);
  });
  createEffect(address, route => restoreEntry(route));

  const lab = useFixture('lab_view', () => inLab() && !personal() && mode() !== 'denied' ? { projectIds: [project.id], ...fixtureExtra(mode()) } : null);
  const liveFixture = () => sample<{ useCase: typeof useCase; experiment: typeof experiment }>(lab.data);
  const nodes = createMemo<CatalogueTreeNode[]>(() => liveFixture() ? [
    { id: 'use-cases', label: 'Use cases', icon: 'rows-3', children: [
      { id: 'collection', label: 'Fleet & Projects', icon: 'folder-open', href: atMode(collectionPath, mode()) },
      { id: 'use-case', label: liveFixture()!.useCase.name, sub: 'ARC', icon: 'file-text', href: atMode(useCasePath, mode()) },
    ] },
    { id: 'runs', label: 'Runs', icon: 'activity', children: mode() === 'empty' ? [] : [
      { id: 'experiment', label: liveFixture()!.experiment.title, icon: 'chart-no-axes-column', href: atMode(experimentPath, mode()) },
    ] },
  ] : []);
  const selection = () => featured() ? 'use-case' : collection() ? 'collection' : selected() ? 'experiment' : undefined;
  const clearSearch = () => {
    setSearchText('');
    navigate(withQuery(current(), { q: undefined }), { replace: true });
  };
  const updateSearch = (v: string) => {
    setSearchText(v);
    navigate(withQuery(current(), { q: v || undefined }), { replace: true });
  };
  const historyLink = (key: string) => <a href="#/history?section=lab" class="btn quiet" data-book-focus={key} onClick={e => {
    if (e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    bookOpenContext('/history?section=lab', key, ['.shell-main', '[data-lab-pane]', '.work-idle', '.split-list', '.lab-list .cat-tree .vl'], { historyLauncher: true });
  }}><Icon name="history" />History</a>;
  const useCaseLink = () => <KvRow lead={<ProjectTile code="ARC" size="sm" />} label="Document recognition" value={
    <Link to={atMode(useCasePath, mode())} focusKey="idle-archive-case">Open use case</Link>} />;
  return <Switch fallback={<Empty text="This preview covers Lab and its ARC pipeline entry." />}>
    <Match when={(inLab() || projectEntry()) && mode() === 'denied'}>
      <Pane label="Lab access denied"><DetailHead title={<Heading>Lab access denied</Heading>} />
        <Empty text={personal() ? 'This fixture cannot read Personal Lab drafts.' : 'This fixture cannot read the selected project Lab scope.'}
          action={<Link to={personal() ? personalPath : '/lab'} focusKey="scope-home">Open Lab home</Link>} />
      </Pane>
    </Match>
    <Match when={projectEntry()}><ProjectEntry mode={mode()} /></Match>
    <Match when={personal()}><PersonalLab mode={mode()} id={path().slice(personalPath.length + 1)} /></Match>
    <Match when={inLab()}>
      <ListDetail
        list={<div class="lab-list">
          <header class="lab-list-head">
            <SearchBox label="Search Lab" value={url().searchParams.get('q') ?? searchText()} onInput={updateSearch} />
            <Show when={url().searchParams.get('q')}><Button label="Clear search" icon="x" iconOnly kind="quiet" onClick={clearSearch} /></Show>
            <Link to={atMode(personalPath, mode())} focusKey="personal-lab" lead="chart-no-axes-column">Personal Lab</Link>
          </header>
          <Show when={!selection() && path() === '/lab'}><div class="narrow-lead">{useCaseLink()}</div></Show>
          <Show when={lab.error}><ErrorBanner text={lab.error!} /></Show>
          <CatalogueTree fill label="Lab catalogue" rowHeight={phone() ? 46 : undefined} nodes={nodes()} selectedId={selection()}
            query={url().searchParams.get('q') ?? ''}
            onSelect={node => { if (node.href) advance(node.href, 'tree:' + node.id, 'heading'); }} />
          <div class="lab-list-footer"><Show when={path() === '/lab'}>{historyLink('lab-list-history')}</Show><Link to={atMode(projectPath, mode())} focusKey="project-entry" lead="folder-open">ARC pipeline experiments</Link></div>
        </div>}
        idle={<Pane label="Lab overview">
          <DetailHead title={<Heading>Use cases</Heading>} state={<ReadMode mode={mode()} />} actions={historyLink('lab-content-history')} />
          <DetailSection title="Project catalogue">{useCaseLink()}</DetailSection>
          <Show when={mode() === 'empty'}><Empty text="This scope has no experiment runs." /></Show>
          <Show when={mode() === 'readonly'}><div class="lab-actions"><Link to={atMode('/lab', 'editor')} focusKey="scope-editor">Open editable simulation</Link></div></Show>
        </Pane>}
        detail={path() === '/lab' ? undefined : <Switch>
          <Match when={featured() && path() === useCasePath}><UseCasePane mode={mode()} /></Match>
          <Match when={collection()}><CollectionPane mode={mode()} /></Match>
          <Match when={draft()}><DraftPane mode={mode()} existing={path() !== '/lab/new'} useCaseId={url().searchParams.get('useCase')} analysisRef={path() === '/lab/' + analysisDraftId ? evidenceId : url().searchParams.get('evidence')} /></Match>
          <Match when={selected()}><ExperimentPane mode={mode()} q={url().searchParams} /></Match>
          <Match when={true}><Pane label="Lab item unavailable"><DetailHead title={<Heading>Lab item unavailable</Heading>}
            onClose={() => closeTo(atMode('/lab', mode()), 'tree:use-case')} />
            <Empty text="This route is outside the retained Lab sample." /></Pane></Match>
        </Switch>}
      />
    </Match>
  </Switch>;
}

type Context = { mode: Mode };
function UseCasePane(p: Context) {
  const comparison = useFixture('lab_leaderboard', () => ({ useCaseId: useCase.id, ...fixtureExtra(p.mode) }));
  return <Pane label="Document recognition" >
    <DetailHead lead={<ProjectTile code="ARC" size="sm" />} title={<Heading>{useCase.name}</Heading>}
      closeLabel="Close use case and return to Lab"
      onClose={() => closeTo(atMode('/lab', p.mode), 'tree:use-case', ['tree:use-case', 'collection-archive', 'idle-archive-case'])}
      state={<ReadMode mode={p.mode} />}
      actions={<Link to={atMode(launcherPath, p.mode)} focusKey="case-run-launcher" lead="play">Run in Lab</Link>} />
    <p class="lab-description">{useCase.purpose}</p>
    <DetailSection title="Approved examples">
      <KvRow icon="file-text" label="Document checks" value={<span class="mono">{sample<{ examples: string[] }>(comparison.data)?.examples.length ?? '—'}</span>} />
      <KvRow icon="check" label="Evaluator" value="Field completeness" />
    </DetailSection>
    <DetailSection title="Experiments">
      <Show when={p.mode !== 'empty'} fallback={<Empty text="This use case has no experiment runs in the selected scope." />}>
        <div class="pw-list"><Link to={atMode(experimentPath, p.mode)} focusKey="case-experiment" lead="chart-no-axes-column" line>
          <span class="pw-line-m"><b>{experiment.title}</b><span class="pw-line-sub">ARC · {pipeline}</span></span>
          <Icon name="chevron-right" />
        </Link></div>
      </Show>
    </DetailSection>
    <Show when={p.mode !== 'empty'}><DetailSection title="Project recommendation">
      <KvRow icon="folder-open" label="ARC · Document recognition" value={
        <Link to={atMode(withQuery(experimentPath, { tab: 'recommendation' }), p.mode)} focusKey="case-recommendation">Current recommendation</Link>} />
    </DetailSection></Show>
  </Pane>;
}

function CollectionPane(p: Context) {
  return <Pane label="Fleet and Projects">
    <DetailHead title={<Heading>Fleet &amp; Projects</Heading>} closeLabel="Close collection and return to Lab" onClose={() => closeTo(atMode('/lab', p.mode), 'tree:collection')} />
    <DetailSection title="Comparison by use case">
      <div class="pw-list"><Link to={atMode(useCasePath, p.mode)} focusKey="collection-archive" lead="file-text" line>
        <span class="pw-line-m"><b>Document recognition</b><span class="pw-line-sub">ARC</span></span><Icon name="chevron-right" />
      </Link></div>
    </DetailSection>
  </Pane>;
}

function ProjectEntry(p: Context) {
  const view = useFixture('project_pipeline_view', () => ({ projectId: project.id, pipelineId: pipeline, ...fixtureExtra(p.mode) }));
  return <Pane label="ARC pipeline experiments">
    <DetailHead lead={<ProjectTile code="ARC" />} title={<Heading>Document recognition</Heading>}
      crumb="ARC · Pipelines" state={<ReadMode mode={p.mode} />}
      closeLabel="Close pipeline experiments"
      onClose={() => {
        if (bookHasContext() || isLiveEntry() && history.state?.projectDetailOrigin) bookClose('/lab');
        else closeTo(atMode('/lab', p.mode), 'project-entry');
      }}
      actions={<Link to={atMode(launcherPath, p.mode)} focusKey="project-run-launcher" lead="play">Run in Lab</Link>} />
    <TabBar label="Project pipeline" cls="detail-tabs" tabs={[named('experiments', 'Experiments')]} value="experiments" onChange={() => {}} />
    <div role="tabpanel" aria-label="Experiments">
      <Show when={view.data} fallback={<Skeleton rows={3} />}>
        <DetailSection title="Project experiments">
          <Show when={p.mode !== 'empty'} fallback={<Empty text="No experiments for this pipeline." />}>
            <div class="pw-list"><Link to={atMode(withQuery(experimentPath, { entry: 'project' }), p.mode)}
              focusKey="project-experiment" lead="chart-no-axes-column" line>
              <b>{experiment.title}</b><Icon name="chevron-right" />
            </Link></div>
          </Show>
        </DetailSection>
      </Show>
    </div>
  </Pane>;
}

type CellState = 'queued' | 'cancelled';
type ExperimentSample = { trials: Trial[]; cellStates: Record<string, CellState>;
  report: typeof import('./lab-fixture.ts').report; recommendation: typeof import('./lab-fixture.ts').recommendation };
type PlanSample = { trial: Trial; report: ExperimentSample['report'] | null };
const displayState = (trial: Trial, state?: CellState) =>
  state === 'queued' ? 'Retry queued · simulation' : state === 'cancelled' ? 'Cancelled · simulation' :
  trial.state === 'pass' ? 'Passed' : trial.state === 'fail' ? 'Failed' : trial.state === 'partial' ? 'Partial' : 'Running';
const tally = (t: Trial) => t.state === 'pass' || t.state === 'partial' ? 1 : 0;

function ExperimentPane(p: Context & { q: URLSearchParams }) {
  const view = useFixture('lab_experiment_get', () => ({ experimentId, ...fixtureExtra(p.mode) }));
  const display = () => sample<ExperimentSample>(view.data);
  const [overrides, setOverrides] = createSignal<Record<string, CellState>>({});
  const [confirmation, setConfirmation] = createSignal<{ trial: Trial; action: 'retry' | 'cancel'; key: string }>();
  const [busy, setBusy] = createSignal(false);
  const [notice, setNotice] = createSignal('');
  const data = () => display()?.trials ?? [];
  const state = (id: string) => overrides()[id] ?? display()?.cellStates[id];
  const activeTab = () => sections.find(x => x.id === p.q.get('tab'))?.id ?? 'trials';
  const filter = () => filters.find(x => x.id === p.q.get('filter'))?.id ?? 'all';
  const selected = () => data().find(t => t.id === p.q.get('trial'));
  const showPlan = () => activeTab() === 'trials' && p.q.get('pane') === 'plan' && !!selected();
  const origin = () => p.q.get('entry') === 'project' ? atMode(projectPath, p.mode) : atMode(useCasePath, p.mode);
  const originKey = () => p.q.get('entry') === 'project' ? 'project-experiment' : 'case-experiment';

  const scoped = (changes: Record<string, string | undefined>) => withQuery(current(), changes);
  const updateTab = (tab: string) => {
    if (tab === activeTab()) return;
    advance(scoped({ tab, pane: undefined }), 'tab:' + sections.find(x => x.id === activeTab())!.label);
  };
  const changeFilter = (value: string) => {
    if (value === filter()) return;
    advance(scoped({ tab: 'trials', filter: value === 'all' ? undefined : value, trial: undefined, pane: undefined }), 'filter:' + filters.find(x => x.id === value)!.label);
  };
  const pickTrial = (id: string) => advance(scoped({ tab: 'trials', trial: id, pane: undefined }), 'cell:' + id, 'trial-heading');
  const openPlan = () => advance(scoped({ pane: 'plan' }), 'view-plan', 'heading');
  const closePlan = () => closeTo(scoped({ pane: undefined }), 'view-plan', ['view-plan', 'assessment-trial']);
  const closeTrial = () => closeTo(scoped({ trial: undefined, pane: undefined }), 'cell:' + selected()?.id);
  const actionable = (t: Trial) => p.mode === 'editor' && state(t.id) !== 'cancelled' &&
    (state(t.id) === 'queued' || t.state === 'fail' || t.state === 'running');
  const propose = (trial: Trial, key: string) => {
    const action = trial.state === 'fail' && !state(trial.id) ? 'retry' : 'cancel';
    setNotice('');
    setConfirmation({ trial, action, key });
    focusPane(current(), 'confirm-cell');
  };
  const abandonAction = () => {
    const key = confirmation()?.key;
    setConfirmation(undefined);
    if (key) focusPane(current(), key);
  };
  const applyAction = async () => {
    const pending = confirmation();
    if (!pending || busy() || p.mode !== 'editor') return;
    setBusy(true);
    const address = current();
    try {
      const reply = await writeFixture<{ state: string }>('lab_cell_action', { experimentId, cell: pending.trial.id, action: pending.action });
      const status = reply.state;
      if (status !== 'queued' && status !== 'cancelled') { setNotice('Trial state unknown. Read the cell again.'); return; }
      if (address !== current()) return;
      setOverrides(s => ({ ...s, [pending.trial.id]: status }));
      setConfirmation(undefined);
      setNotice(status === 'queued' ? 'Retry queued in the simulation.' : 'Trial cancelled in the simulation.');
      focusPane(address, 'cell:' + pending.trial.id);
    } catch (e) {
      if (address === current()) setNotice((e as Error).message);
    } finally { setBusy(false); }
  };
  const visibleTrials = createMemo(() => data().filter(t => filter() === 'all' || (filter() === 'pass' ? t.state === 'pass' : t.state !== 'pass')));
  const groups = createMemo(() => [...new Set(visibleTrials().map(t => t.example))]);

  return <Show when={showPlan()} fallback={
    <Pane label="Document recognition experiment">
      <DetailHead crumb={<Link to={origin()} focusKey="experiment-location" lead="arrow-left">{p.q.get('entry') === 'project' ? 'ARC pipeline experiments' : 'Document recognition'}</Link>}
        title={<Heading>{experiment.title}</Heading>}
        closeLabel="Close experiment"
        onClose={() => closeTo(origin(), originKey(), ['tree:experiment', 'case-experiment', 'project-experiment'])}
        state={<><ProjectTile code="ARC" size="sm" /><ReadMode mode={p.mode} /></>} />
      <Show when={p.mode === 'stale'}><div class="lab-notice" role="status"><Icon name="history" />
        <div><b>Retained snapshot</b><p>Current trial states are unknown. Values are from the last successful read.</p></div></div></Show>
      <Show when={view.error}><Empty text={p.mode === 'empty' ? 'No experiment runs are available in this scope.' : view.error!} /></Show>
      <Show when={display()}>{d => <>
        <TabBar label="Experiment sections" cls="detail-tabs" tabs={sections} value={activeTab()} onChange={updateTab} />
        <div class="stack" role="tabpanel" aria-label={sections.find(x => x.id === activeTab())?.label}>
          <Switch>
            <Match when={activeTab() === 'trials'}>
              <header class="lab-matrix-context">
                <div class="lab-filter" data-lab-key="filter">
                  <Choice label="Trial results" options={filters} value={filter()} onChange={changeFilter} />
                </div>
                <span class="muted">Field completeness</span>
              </header>
              <Show when={selected()}>{trial =>
                <DetailSection title="Selected trial" action={<Action label="Close selected trial" icon="x" iconOnly focusKey="close-trial" onClick={closeTrial} />}>
                  <div class="lab-trial-head" data-lab-key="trial-heading" tabindex={-1}>
                    <div><b>{trial().example}</b><p class="muted">{shortVariant(trial().variant)} · {displayState(trial(), state(trial().id))}</p></div>
                    <Action label="View trial plan" icon="network" focusKey="view-plan" onClick={openPlan} />
                  </div>
                  <div class="lab-trial-facts">
                    <KvRow label="Score" value={trial().score === null ? 'Unknown' : <Num m={{ value: trial().score, basis: 'measured' }} kind="score" />} />
                    <KvRow label="Wall time" value={trial().seconds === null ? 'Unknown' : <Num m={{ value: trial().seconds ?? 0, basis: 'measured' }} kind="duration" />} />
                    <KvRow label="Cost" value={trial().cost === null ? 'Unpriced' : <Num m={{ value: trial().cost, basis: 'subscription', currency: 'USD' }} kind="money" />} />
                  </div>
                  <Show when={trial().reason}><p class="lab-trial-problem">{trial().reason}</p></Show>
                  <Show when={actionable(trial())}><div class="lab-actions">
                    <Action label={trial().state === 'fail' && !state(trial().id) ? 'Retry trial' : 'Cancel trial'}
                      icon={trial().state === 'fail' && !state(trial().id) ? 'rotate-ccw' : 'circle-x'}
                      focusKey="trial-action" onClick={() => propose(trial(), 'trial-action')} />
                  </div></Show>
                </DetailSection>}
              </Show>
              <Show when={p.q.has('trial') && !selected()}><Empty text="This trial is unavailable for the selected experiment." /></Show>
              <Show when={confirmation()}>{c => <div class="lab-notice" role="group" aria-label="Simulated action">
                <div><b>{c().action === 'retry' ? 'Retry this trial?' : 'Cancel this trial?'}</b>
                  <p>{c().trial.example} · {shortVariant(c().trial.variant)}. This changes the preview only.</p>
                  <div class="lab-actions">
                    <Action label={c().action === 'retry' ? 'Queue retry (simulation)' : 'Cancel run (simulation)'}
                      kind="primary" busy={busy()} focusKey="confirm-cell" onClick={() => void applyAction()} />
                    <Button label="Keep trial as is" kind="quiet" disabledReason={busy() ? 'Action pending' : undefined} onClick={abandonAction} />
                  </div>
                </div>
              </div>}</Show>
              <Show when={notice()}><p role="status" class="lab-notice">{notice()}</p></Show>
              <DetailSection title="Trial matrix">
                <Show when={groups().length} fallback={<Empty text="No trials match this filter." />}>
                  <div class="lab-matrix" role="table" aria-label="Examples by variant">
                    <div class="lab-matrix-row lab-matrix-columns" role="row">
                      <span role="columnheader">Example</span>
                      <For each={variants}>{variant => <span role="columnheader">{variant.label}</span>}</For>
                    </div>
                    <For each={groups()}>{example =>
                      <div class="lab-matrix-row" role="row">
                        <b class="lab-example" role="rowheader">{example}</b>
                        <For each={variants}>{variant => {
                          const trial = () => visibleTrials().find(t => t.example === example && t.variant === variant.id);
                          return <div role="cell" class="lab-matrix-slot">
                            <Show when={trial()} fallback={<span class="lab-excluded muted">Filtered out</span>}>{t =>
                              <div data-lab-key={'cell:' + t().id} class={['lab-matrix-cell', { 'lab-current': selected()?.id === t().id }]}>
                                <span class="lab-mobile-variant">{variant.label}</span>
                                <MatrixCell
                                  state={state(t().id) === 'queued' ? 'running' : state(t().id) === 'cancelled' ? 'excluded' : t().state}
                                  label={example + ', ' + variant.label}
                                  score={t().score ?? undefined} k={tally(t())} n={t().state === 'partial' ? 2 : 1}
                                  note={state(t().id) ? displayState(t(), state(t().id)) : t().reason}
                                  step={state(t().id) === 'queued' ? 'queued' : '2/3'}
                                  time={t().seconds === null ? undefined : { value: t().seconds ?? 0, basis: 'measured' }}
                                  onOpen={() => pickTrial(t().id)} />
                              </div>}
                            </Show>
                          </div>;
                        }}</For>
                      </div>}
                    </For>
                  </div>
                </Show>
              </DetailSection>
            </Match>
            <Match when={activeTab() === 'variants'}>
              <DetailSection title="Environment by variant">
                <For each={variants}>{v => <div class="lab-variant">
                  <h4>{v.label}</h4>
                  <KvRow label="Harness" value={v.harness} /><KvRow label="Harness version" value={v.runtime} />
                  <KvRow label="Model" value={v.model} /><KvRow label="Execution source" value={v.source} />
                </div>}</For>
                <KvRow icon="terminal" label="Host and network route" value="Unknown" />
              </DetailSection>
            </Match>
            <Match when={activeTab() === 'decision'}>
              <DetailSection title="Experiment decision">
                <KvRow icon="circle-pause" label="Awaiting a decision" meta="Simulation" />
                <p class="lab-description">The completed sample supports a narrow finding. The failed and partial samples still need review.</p>
                <KvRow icon="history" label="Decision author and time" value="Unknown" />
              </DetailSection>
            </Match>
            <Match when={activeTab() === 'assessment'}><Assessment report={d().report} mode={p.mode} /></Match>
            <Match when={activeTab() === 'recommendation'}>
              <DetailSection title="Current project recommendation">
                <KvRow lead={<ProjectTile code="ARC" size="sm" />} label={d().recommendation.scope} value={d().recommendation.current} />
                <p class="lab-description">{d().recommendation.reason}</p>
                <KvRow icon="file-text" label="Provenance" value={d().recommendation.source} />
                <div class="lab-actions"><Link to={scoped({ tab: 'assessment' })} focusKey="recommendation-assessment">Read the assessment</Link></div>
              </DetailSection>
            </Match>
          </Switch>
        </div>
      </>}</Show>
    </Pane>
  }>
    <TrialPlan mode={p.mode} trial={selected()!} onClose={closePlan} />
  </Show>;
}

function Assessment(p: Context & { report: ExperimentSample['report'] }) {
  return <DetailSection title="Project assessment">
    <KvRow icon="check" label={p.report.name} value={p.report.rubric} />
    <KvRow icon="file-text" label="Evidence sample" value={p.report.input} />
    <KvRow icon="history" label="Reviewer" value={p.report.reviewer} />
    <p class="lab-description">{p.report.conclusion}</p>
    <p class="lab-description muted">{p.report.qualifier}</p>
    <div class="lab-actions">
      <Link to={atMode(withQuery(experimentPath, { tab: 'trials', trial: p.report.trial, pane: 'plan' }), p.mode)}
        focusKey="assessment-trial">View evidence trial</Link>
    </div>
  </DetailSection>;
}

const steps = (trial: Trial): Array<Extract<StepItem, { id: string }>> => [
  { id: 'Read sample', kind: 'tool', executor: 'Fixture reader', reads: 'approved example', writes: 'document sample',
    activation: 'selected', activationReason: 'Approved example revision 1' },
  { id: 'Extract fields', kind: 'agent', executor: shortVariant(trial.variant), reads: 'document sample', writes: 'field values',
    activation: trial.state === 'fail' ? 'blocked' : 'selected', activationReason: trial.reason ?? 'Sample accepted' },
  { id: 'Score fields', kind: 'tool', executor: 'Field completeness', reads: 'labelled answer', writes: 'score evidence',
    activation: trial.state === 'fail' ? 'not_selected' : trial.state === 'running' ? 'pending' : 'selected',
    activationReason: trial.state === 'fail' ? 'Prior step failed' : 'Uses the project rubric' },
];
function TrialPlan(p: Context & { trial: Trial; onClose: () => void }) {
  const read = useFixture('pipeline_get', () => ({ runId: p.trial.id, projectId: project.id, ...fixtureExtra(p.mode) }));
  const [step, setStep] = createSignal<string>();
  const details = () => sample<PlanSample>(read.data);
  const evidence = () => trialEvidence(p.trial.id, p.mode);
  const run = () => runForTrial(p.trial.id, p.mode);
  return <Pane label="Trial plan">
    <DetailHead crumb={<span class="lab-plan-crumb">ARC · {p.trial.example}</span>} title={<Heading>Trial plan</Heading>}
      actions={<Action label="Close trial plan" icon="x" iconOnly focusKey="close-plan" onClick={p.onClose} />}
      state={<ReadMode mode={p.mode === 'editor' ? 'readonly' : p.mode} />} />
    <Show when={read.error}><Empty text={read.error!} /></Show>
    <Show when={details()} fallback={!read.error ? <Skeleton rows={3} /> : null}>{d => <>
      <DetailSection title="Run plan">
        <Show when={d().trial.reason}><p class="lab-trial-problem">{d().trial.reason}</p></Show>
        <StepList label="Trial plan steps" items={steps(d().trial)} open={step()} onOpen={id => setStep(s => s === id ? undefined : id)}>
          <Show when={step()}>{id => <p class="lab-description">{steps(d().trial).find(s => 'id' in s && s.id === id())?.activationReason ?? ''}</p>}</Show>
        </StepList>
      </DetailSection>
      <DetailSection title="Recorded evidence">
        <Show when={run()} fallback={<KvRow icon="network" label="Source run" meta={evidence().sourceRunReason} value="Unavailable" />}>
          {target => <KvRow icon="network" label="Source run" meta="Recorded pipeline run · synthetic fixture"
            value={<span data-book-focus={labRunFocus}><EntityCode kind="execution" id={target().runId} code={labRunCode} /></span>} />}
        </Show>
        <Show when={evidence().outcome} fallback={<KvRow icon="file-text" label="Result artifact" meta={evidence().outcomeReason} value="Unavailable" />}>
          {record => <KvRow icon="file-text" label="Result artifact" meta="Stored synthetic outcome · ARC Project Results"
            value={<span data-book-focus={outcomeFocus}><EntityCode kind="result" id={record().id} code={record().code} /></span>} />}
        </Show>
        <KvRow label="Evaluator source" value="Unavailable" meta="No execution reference retained for this evaluator" />
        <KvRow icon="check" label="Project assessment" value={d().report ? d().report?.rubric : 'Unavailable'} />
        <KvRow icon="clock" label="Usage basis" value={d().trial.cost === null ? 'Unknown' : 'Subscription equivalent · fixture'} />
      </DetailSection>
    </>}</Show>
  </Pane>;
}

function DraftPane(p: Context & { useCaseId: string | null; existing: boolean; analysisRef: string | null }) {
  const hasEvidence = () => p.analysisRef !== null;
  const linked = () => p.analysisRef === evidenceId && (p.existing || p.useCaseId === evidenceUseCase);
  const canEdit = () => linked() && originIsAttached() && p.mode === 'editor';
  onSettled(() => {
    if (hasEvidence() && !originIsAttached()) focusPane(current(), 'heading');
  });
  const read = useFixture('lab_experiment_get', () => p.existing ? { experimentId: linked() ? analysisDraftId : draftId, ...fixtureExtra(p.mode) } : null);
  const saved = () => (read.data as unknown as { sampleDraft?: Draft } | undefined)?.sampleDraft;
  const close = () => {
    if (hasEvidence()) return bookCloseContext(linked() ? sourcePath : '/projects/ARC/setup?resources=costs', linked() ? sourceFocus : analysisSelectionFocus);
    closeTo(atMode(useCasePath, p.mode), 'case-run-launcher', ['case-run-launcher', 'project-run-launcher', 'switch-editor']);
  };
  return <Pane label={p.existing ? 'Experiment draft' : 'New experiment'}>
    <DetailHead title={<Heading>{p.existing ? saved()?.title ?? 'Experiment draft' : 'New experiment'}</Heading>}
      onClose={close} state={<ReadMode mode={hasEvidence() && !canEdit() ? 'readonly' : p.mode} />} />
    <Show when={hasEvidence()}><div data-work-analysis-draft={linked() ? evidenceId : 'unavailable'} /></Show>
    <Show when={p.existing} fallback={
      <Show when={p.useCaseId === null || p.useCaseId === useCase.id} fallback={<Empty text="The selected use case is unavailable." />}>
        <Show when={hasEvidence()} fallback={<DraftFields mode={p.mode} personal={false} onCancel={close} />}>
          <Show when={linked()} fallback={<Empty text="This analysis context is unavailable for the selected use case." />}>
            <DraftFields mode={canEdit() ? 'editor' : 'readonly'} personal={false} onCancel={close} analysis />
          </Show>
        </Show>
      </Show>
    }>
      <Show when={saved()} fallback={<Empty text={read.error ? 'The draft is unavailable in this preview.' : 'Reading draft…'} />}>{d =>
        <DetailSection title="Draft retained in this preview">
          <KvRow label="Project" value="ARC" /><KvRow label="Use case" value={useCase.name} /><KvRow label="Goal" value={d().goal || 'Not set'} />
          <Show when={d().analysis} fallback={<p class="lab-description">Waiting for launch. Trial and provider activity are absent in this simulation.</p>}>{item => <>
            <KvRow label="Hypothesis" value={item().hypothesis} />
            <KvRow label="Save result" value="Saved in this preview only" />
            <EvidenceFacts draft />
          </>}</Show>
        </DetailSection>}
      </Show>
    </Show>
  </Pane>;
}

function DraftFields(p: Context & { personal: boolean; onCancel: () => void; existing?: Draft; analysis?: boolean }) {
  const [title, setTitle] = createSignal(p.existing?.title ?? (p.personal ? '' : p.analysis ? 'Document recognition host jobs' : 'Document recognition comparison'));
  const [goal, setGoal] = createSignal(p.existing?.goal ?? '');
  const [hypothesis, setHypothesis] = createSignal('');
  const [reviewing, setReviewing] = createSignal(false);
  const focusField = (selector: string) => {
    const route = current();
    requestAnimationFrame(() => {
      if (current() === route) document.querySelector<HTMLElement>(selector)?.focus();
    });
  };
  const focusHypothesis = () => focusField('[data-lab-key="analysis-hypothesis"] textarea');
  const review = () => {
    setTried(true);
    if (!title().trim() || !hypothesis().trim()) {
      if (!title().trim()) focusField('[data-lab-key="draft-title"] input');
      else focusHypothesis();
      return;
    }
    setReviewing(true);
    focusPane(current(), 'analysis-review');
  };
  const [failure, setFailure] = createSignal('');
  const [tried, setTried] = createSignal(false);
  const [busy, setBusy] = createSignal(false);
  const invalid = () => tried() && !title().trim();
  const field = () => p.personal ? 'Variant name' : 'Experiment title';
  const submit = async () => {
    if (busy() || p.mode !== 'editor' || p.analysis && (!originIsAttached() || !reviewing() || !hypothesis().trim())) return;
    setTried(true);
    if (!title().trim()) {
      requestAnimationFrame(() => document.querySelector<HTMLElement>('[data-lab-key="draft-title"] input')?.focus());
      return;
    }
    const route = current();
    setBusy(true); setFailure('');
    try {
      const id = p.personal
        ? (await writeFixture<{ id: string }>('lab_personal_save', { id: personalId, project: project.id, pipeline, variant: title().trim() })).id
        : (await writeFixture<{ experimentId: string }>('lab_experiment_create', {
          projectId: project.id, pipelineId: pipeline, title: title().trim(), goal: goal().trim(), kind: 'ab',
          examples: ['arc-docs-01@1', 'arc-docs-02@1'], variants: variants.map(x => x.id), evaluators: ['Field completeness'],
          ...(p.analysis ? { analysisRef: evidenceId, useCaseId: evidenceUseCase, hypothesis: hypothesis().trim() } : {}),
        })).experimentId;
      if (current() !== route) return;
      if (id !== (p.personal ? personalId : p.analysis ? analysisDraftId : draftId)) { setFailure('The draft outcome is unknown.'); return; }
      const destination = atMode(p.personal ? personalPath + '/' + id : '/lab/' + id, p.mode);
      if (destination === route) { setFailure('Private draft saved in the simulation.'); return; }
      replaceKeepingArrival(destination);
      focusPane(destination, 'heading');
    } catch (e) { if (current() === route) setFailure((e as Error).message); }
    finally { setBusy(false); }
  };
  const editorRoute = () => withQuery(current(), { fixture: 'editor' });
  return <div class="stack">
    <DetailSection title={p.personal ? 'Private scope' : 'Setup'}>
      <KvRow lead={<ProjectTile code="ARC" size="sm" />} label={p.personal ? 'Destination project' : 'Project'} value="ARC" />
      <KvRow icon="network" label="Pipeline" value={pipeline} />
      <Show when={!p.personal}><KvRow icon="file-text" label="Use case" value={useCase.name} /></Show>
    </DetailSection>
    <Show when={!p.personal}>
      <DetailSection title="Comparison">
        <KvRow label="Variants" value="Baseline and Antigravity · Gemini" />
        <KvRow label="Approved examples" value="2 synthetic samples" />
        <KvRow label="Evaluator" value="Field completeness" /><KvRow label="Budget" value="Unset" />
      </DetailSection>
    </Show>
    <Show when={p.analysis}><DetailSection title="Selected work evidence"><EvidenceFacts draft /></DetailSection></Show>
    <Show when={p.mode === 'editor'} fallback={<DetailSection title="Draft access">
      <p class="lab-description">{p.analysis ? 'Read only. Reopen the draft from the selected Resources evidence to rehearse the scoped editor.' : 'Read-only access for this fixture.'}</p>
      <div class="lab-actions"><Show when={!p.analysis}><Link to={editorRoute()} focusKey="switch-editor">Open editable simulation</Link></Show>
        <Button label="Cancel" onClick={p.onCancel} /></div>
    </DetailSection>}>
      <DetailSection title={p.personal ? 'Variant' : 'Record'}>
        <InlineForm cls="stack lab-form" onSubmit={e => { e.preventDefault(); if (p.analysis && !reviewing()) review(); else void submit(); }}>
          <Show when={!p.analysis || !reviewing()} fallback={
            <div class="stack" data-analysis-review>
              <p data-lab-key="analysis-review" tabindex={-1}><b>Review local draft</b></p>
              <KvRow label="Use case" value={useCase.name} />
              <KvRow label="Hypothesis" value={hypothesis()} />
              <div class="lab-actions">
                <Button label="Save draft (simulation)" kind="primary" icon="save" busy={busy()} onClick={() => void submit()} />
                <Button label="Edit hypothesis" onClick={() => { setReviewing(false); focusHypothesis(); }} />
                <Button label="Cancel" onClick={p.onCancel} />
              </div>
            </div>
          }>
          <div data-lab-key="draft-title"><TextField label={field()} value={title()} onChange={setTitle}
            error={invalid() ? 'Enter a title to save this draft.' : undefined} /></div>
          <Show when={!p.personal}><TextField label="Goal" value={goal()} onChange={setGoal} multiline /></Show>
          <Show when={p.analysis}><div data-lab-key="analysis-hypothesis"><TextField label="Hypothesis" value={hypothesis()} onChange={setHypothesis} multiline
            error={tried() && !hypothesis().trim() ? 'Enter a hypothesis to review this draft.' : undefined} /></div></Show>
          <div class="lab-actions">
            <Show when={p.analysis} fallback={<Button label="Save draft (simulation)" kind="primary" icon="save" busy={busy()} onClick={() => void submit()} />}>
              <Button label="Review draft" kind="primary" icon="file-text" onClick={review} />
            </Show>
            <Button label="Cancel" onClick={p.onCancel} />
          </div>
          </Show>
          <Show when={failure()}><p role="status" class="lab-notice">{failure()}</p></Show>
        </InlineForm>
      </DetailSection>
    </Show>
  </div>;
}

function PersonalLab(p: Context & { id: string }) {
  const list = useFixture('lab_personal_list', () => ({ ...fixtureExtra(p.mode), existing: p.id === personalId }));
  const entries = () => sample<Draft[]>(list.data) ?? [];
  const selected = () => entries().find(d => d.id === p.id);
  const close = () => closeTo(atMode(personalPath, p.mode), p.id === 'new' ? 'personal-new' : 'personal-draft');
  return <Pane label="Personal Lab">
    <DetailHead crumb="Personal Lab" title={<Heading>{p.id === 'new' ? 'New personal draft' : selected()?.title ?? 'Personal Lab'}</Heading>}
      onClose={() => p.id ? close() : closeTo(atMode('/lab', p.mode), 'personal-lab')}
      state={<ReadMode mode={p.mode} personal />}
      actions={!p.id && p.mode === 'editor' ? <Link to={atMode(personalPath + '/new', p.mode)} focusKey="personal-new" lead="plus">New draft</Link> : undefined} />
    <Switch>
      <Match when={p.id === 'new'}>
        <Show when={p.mode === 'editor'} fallback={<Empty text="Draft unavailable."
          action={<Link to={atMode(personalPath + '/new', 'editor')} focusKey="switch-editor">Open editable simulation</Link>} />}>
          <DraftFields mode={p.mode} personal onCancel={close} />
        </Show>
      </Match>
      <Match when={p.id}>
        <Show when={selected()} fallback={<Empty text={list.data ? 'Draft unavailable.' : 'Reading Personal Lab…'} />}>{d =>
          <Show when={p.mode === 'editor'} fallback={<DetailSection title="Private draft">
            <KvRow label="Destination project" value="ARC" /><KvRow label="Shared pipeline" value={pipeline} />
            <KvRow label="Variant" value={d().title} /><p class="lab-description">{d().goal}</p>
          </DetailSection>}>
            <DraftFields mode={p.mode} personal existing={d()} onCancel={close} />
          </Show> }
        </Show>
      </Match>
      <Match when={true}>
        <Show when={entries().length} fallback={<Empty text="No drafts or submissions available." />}>
          <DetailSection title="Your drafts">
            <div class="pw-list"><For each={entries()}>{d =>
              <Link to={atMode(personalPath + '/' + d.id, p.mode)} focusKey="personal-draft" lead="file-text" line><b>{d.title}</b></Link>}
            </For></div>
          </DetailSection>
        </Show>
        <div class="lab-actions"><Link to={atMode('/lab', p.mode)} focusKey="shared-lab">Shared Lab</Link></div>
      </Match>
    </Switch>
  </Pane>;
}
