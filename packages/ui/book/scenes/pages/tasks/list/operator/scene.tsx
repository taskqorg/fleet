import { FixtureTaskListRow } from '../task-execution.tsx';
import { identity as conversationIdentity, lookupConversation, scenarioPaths as conversationPaths } from '../conversation/lifecycle-fixture.ts';
import { createMemo, createSignal, For, Show, Switch, Match } from 'solid-js';
import {
  Button, Choice, DetailSection, Disclosure, Empty, EntityCode, HostBand, HostGraphRunFacts, type HostGraphMode, type HostGraphOptions,
  Icon, LiveRow, PulseLine, StateBadge, StateDot, WorkFacts, peerFence, type EntityCardSource,
} from '../../../../../../src/index.ts';
import { cases, detail, ledger, modes, questionsPreview, quickStart, scenarioLinks, start, task, type Grant } from './fixture.ts';

import { BalancingShortcut, cardSource as balancingCards, ExpandedHost } from '../balancing/scene.tsx';
import { rehearsalPath } from '../balancing/fixture.ts';
import { bookCloseContext, bookGo, bookOpenContext, contextPath, historyChange, isLiveEntry, quickPath, readBookPath } from '../routes.ts';
import { HomeQuestions } from '../questions/scene.tsx';
import { BookOnly } from '../book-tools.tsx';
import { HomeOverview } from './home-overview.tsx';
import { operatorWall } from './paths.ts';
import { HistoryScene } from './history.tsx';
import { projectFocus, qualifyingWork, workLabel, workLife } from './in-work-fixture.ts';
import { projectPage, summarizeProject } from './projects-now-fixture.ts';
import { now as chartNow, partialCoverage, partialSamples, runs as chartRuns, samples as chartSamples } from './host-graphs-fixture.ts';

const launchId = (row: string) => 'operator-launch-' + row;
const [launches, setLaunches] = createSignal(0, { ownedWrite: true });
const readURL = (path: string) => new URL(path, 'https://preview.invalid');
const grant = (url: URL): Grant => {
  const state = url.searchParams.get('fixture') ?? 'eligible';
  return Object.hasOwn(cases, state) ? state as Grant : 'unavailable';
};
const ownerPath = (target: string) => target === start ? quickPath : contextPath(target);

function launchOwned(row: string, target: string) {
  history.replaceState({ ...history.state, operatorSelected: row, bookInstance: performance.timeOrigin }, '');
  setLaunches(value => value + 1);
  bookGo(ownerPath(target), launchId(row), { operatorLaunch: row });
}

const liveResource = (url: URL) => url.pathname === '/live' && !url.searchParams.has('wall');
const liveHost = 'sample-linux';
const liveHostRoute = '#' + rehearsalPath('/system/hosts/' + liveHost);

export const operatorCards: EntityCardSource = {
  useCard(ref) {
    const url = readURL(readBookPath());
    if (liveResource(url) && ref.kind === 'host' && (ref.id ?? ref.code) === liveHost) return balancingCards.useCard(ref);
    const mode = grant(url);
    if (ref.kind !== 'task' || (ref.code ?? ref.id) !== 'T-FLT-8137')
      return { data: null, error: 'This reference is outside the operator fixture.' };
    if (mode === 'denied' || mode === 'unavailable' || mode === 'empty')
      return { data: null, error: cases[mode].reason };
    return { data: {
      id: 'T-FLT-8137', code: 'T-FLT-8137', kind: 'task',
      title: 'Review sample navigation between related records', facts: [],
      path: mode === 'eligible' && url.searchParams.get('observation') !== 'stale' ? '#' + ownerPath(task) : null,
    }, error: null };
  },
  open(target) {
    const url = readURL(readBookPath());
    if (liveResource(url) && target === liveHostRoute) {
      balancingCards.open?.(target);
      return;
    }
    if (target !== '#' + ownerPath(task) || grant(url) !== 'eligible' || url.searchParams.get('observation') === 'stale') return;
    launchOwned(url.pathname === '/live' ? 'live-task' : 'task-event', task);
  },
};

export default function OperatorJourney(p: { path: string; viewer?: boolean; onLeaveViewer?: () => void }) {
  const [pressed, setPressed] = createSignal(false);
  const url = createMemo(() => readURL(p.path));
  const param = (key: string) => url().searchParams.get(key);
  const section = () => url().pathname.split('/')[1];
  const wall = () => operatorWall(p.path);
  const fixture = () => grant(url());
  const entitled = () => fixture() === 'eligible';
  const displayed = () => fixture() !== 'empty' && fixture() !== 'denied';
  const stale = () => param('observation') === 'stale';
  const selected = () => isLiveEntry() ? history.state?.operatorSelected ?? '' : '';
  const requestedFocus = () => p.viewer ? null : param('focus');
  const workFocus = () => projectFocus(requestedFocus());
  const unsupportedWorkScope = () => requestedFocus() !== null && !workFocus();
  const workTitle = () => workFocus() ? 'In work · ' + workFocus() : 'In work';
  const projectCoverageUnknown = () => unsupportedWorkScope() || param('observation') === 'unknown';
  const projectMode = () => displayed() && fixture() !== 'unavailable' ? param('projectCounts') : 'unavailable';
  const projectsStale = () => stale() || projectMode() === 'stale';
  const detailLinks = () => !wall() && !p.viewer;
  const projectOwnerAvailable = () => detailLinks() && !projectsStale() && !projectCoverageUnknown()
    && (entitled() || fixture() === 'readonly');
  const projectsNow = createMemo(() => {
    if (projectCoverageUnknown()) return [];
    const focus = workFocus();
    return (focus ? [focus] : ['FLT', 'NWK']).map(code => ({
      code, name: code === 'FLT' ? 'Fleet' : 'Network',
      summary: summarizeProject(projectPage(code, projectMode()), projectsStale()),
    }));
  });
  const workUnknown = () => projectCoverageUnknown() || fixture() === 'unavailable' || fixture() === 'denied';
  const work = createMemo(() => workUnknown() || fixture() === 'empty' ? [] : qualifyingWork(workFocus()));
  const workAttemptsFence = createMemo(() => peerFence(work().flatMap(row => row.executions === undefined ? [] : [row.executions])));
  const workTimeFence = createMemo(() => peerFence(work().flatMap(row => row.startedAt === undefined ? [] : [(chartNow - row.startedAt) / 1000])));
  const workRole = () => fixture() === 'readonly' ? '?role=reader' : '';
  const fullTasks = () => (workFocus() ? '/projects/' + workFocus() + '/tasks' : '/tasks') + workRole();
  const wallAddress = () => {
    const query = new URLSearchParams();
    for (const key of ['fixture', 'focus', 'observation', 'projectCounts']) {
      const value = param(key);
      if (value !== null) query.set(key, value);
    }
    return '/live?wall' + (query.size ? '&' + query : '');
  };
  const openLiveWork = (target: string, focus: string, row?: string) => {
    if (row) history.replaceState({ ...(isLiveEntry() ? history.state : {}), bookInstance: performance.timeOrigin, operatorSelected: row }, '');
    bookOpenContext(target, focus);
  };
  const graphMode = () => param('hostGraphs');
  const chartRoute = () => section() === 'live' && !wall() && (graphMode() === 'stacked' || graphMode() === 'grouped');
  const chartAllowed = () => fixture() === 'eligible' || fixture() === 'readonly';
  const chartOpen = () => chartRoute() && chartAllowed();
  const partial = () => param('coverage') === 'partial';
  const inspecting = () => chartRoute() && param('chartRun') !== null;
  const inspected = () => chartOpen() ? chartRuns.find(run => run.id === param('chartRun')) : undefined;
  const requestedRun = () => chartRuns.find(run => run.id === param('chartSelected'))?.id;
  const [mode, setMode] = createSignal<HostGraphMode>(isLiveEntry() && history.state?.hostChartMode
    ? history.state.hostChartMode : graphMode() === 'grouped' ? 'grouped' : 'stacked');
  const [chartSelection, setChartSelection] = createSignal<string | undefined>(isLiveEntry() && history.state?.hostChartSelection
    ? history.state.hostChartSelection : requestedRun() ?? inspected()?.id);
  function liveWith(edit: (params: URLSearchParams) => void) {
    const query = new URLSearchParams(url().search);
    edit(query);
    return '/live' + (query.size ? '?' + query : '');
  }
  function rememberChart(nextMode: HostGraphMode, nextSelection: string | undefined) {
    history.replaceState({ ...(isLiveEntry() ? history.state : {}), bookInstance: performance.timeOrigin,
      hostChartMode: nextMode, hostChartSelection: nextSelection }, '');
  }
  function closeChart() {
    if (inspecting()) {
      const parent = liveWith(params => {
        params.delete('chartRun');
        if (inspected()) params.set('chartSelected', inspected()!.id);
      });
      bookCloseContext(parent, inspected() ? 'host-graph-inspect' : 'live-host-graph-close');
      return;
    }
    bookCloseContext(liveWith(params => {
      for (const key of ['hostGraphs', 'coverage', 'chartSelected', 'chartRun']) params.delete(key);
    }), chartAllowed() ? 'live-host-graphs' : undefined);
  }
  const graphs: HostGraphOptions = {
    now: chartNow, runs: chartRuns,
    get samples() { return partial() ? partialSamples : chartSamples; },
    get coverage() { return partial() ? partialCoverage : undefined; },
    get mode() { return mode(); },
    get selected() { return chartSelection(); },
    onMode(value) { setMode(value); rememberChart(value, chartSelection()); },
    onSelect(id) { setChartSelection(id); rememberChart(mode(), id); },
    onInspect(id) {
      const target = liveWith(params => {
        params.set('hostGraphs', mode());
        params.delete('chartSelected');
        params.set('chartRun', id);
      });
      bookOpenContext(target, 'host-graph-inspect', ['.shell-main']);
    },
  };
  function chartEntry() {
    return <div class="operator-actions operator-host-chart-actions" aria-label="Host chart review">
      <Show when={chartRoute()} fallback={
        <Show when={chartAllowed()}><span data-book-focus="live-host-graphs">
          <Button label="Compare host charts" icon="chart-no-axes-column"
            onClick={() => bookOpenContext(liveWith(params => params.set('hostGraphs', 'stacked')), 'live-host-graphs', ['.shell-main'])} />
        </span></Show>
      }>
        <Show when={!inspecting()}>
          <span data-book-focus="live-host-graph-close">
            <Button label="Close host chart comparison" icon="x" iconOnly onClick={closeChart} />
          </span>
          <Show when={chartAllowed()} fallback={<span>Host chart comparison is unavailable in this fixture scope.</span>}>
            <span class="muted">Synthetic chart study · {partial() ? 'partial coverage' : 'complete fixture'}</span>
          </Show>
        </Show>
      </Show>
    </div>;
  }

  function chartInspector() {
    return <section class="hg hg-context" data-host-chart-inspector data-book-arrival tabindex={-1} aria-label="Run inspector">
      <DetailSection title="Run inspector" action={<Button label="Close run inspector" icon="x" iconOnly onClick={closeChart} />}>
        <Show when={inspected()} fallback={<Empty text="This run is unavailable in this fixture scope." />}>{run => <>
          <HostGraphRunFacts run={run()} now={chartNow} />
          <p class="muted">Synthetic interval · retained for visual review</p>
        </>}</Show>
      </DetailSection>
    </section>;
  }

  function filter(key: string, value?: string) {
    const query = new URLSearchParams(url().search);
    if (value) query.set(key, value);
    else query.delete(key);
    const path = url().pathname + (query.size ? '?' + query : '');
    history.replaceState({ bookInstance: performance.timeOrigin }, '', '#' + path);
    historyChange();
  }

  function route(target: string) {
    const state = param('fixture');
    return state ? target + (target.includes('?') ? '&' : '?') + 'fixture=' + state : target;
  }

  function launch(row: string, target = detail) {
    if (!entitled() || (target === task && stale())) {
      setPressed(true);
      return;
    }
    launchOwned(row, target);
  }

  function reviewLinks() {
    return (
      <BookOnly><Disclosure summary="Review links">
        <ul class="operator-links">
          <For each={scenarioLinks.filter(([, target]) => !([detail, task, start].includes(target)) || entitled())}>{([id, target]) => <li><a href={'#' + ([detail, task, start].includes(target) ? ownerPath(target) : target)}>{id}</a></li>}</For>
          <li><a href={ledger}>Coverage ledger</a></li>
          <li><a href={questionsPreview}>Questions draft · T-FLT-8159</a></li>
          <li><a href={quickStart}>Quick Start draft · T-FLT-8159</a></li>
        </ul>
      </Disclosure></BookOnly>
    );
  }

  function grantPicker() {
    return <BookOnly><div class="operator-fixture">
      <span>Fixture access · independent of the live account</span>
      <Choice label="Fixture access" options={modes} value={fixture()} onChange={value => filter('fixture', value === 'eligible' ? undefined : value)} />
      <p class="muted" role="status" data-fixture-message>{cases[fixture()].reason}</p>
    </div></BookOnly>;
  }

  function questionAction(id: string, label = 'Open Q-FLT-8135', target = detail) {
    return <span class="operator-visit" data-question-launch={id} aria-current={selected() === id ? 'true' : undefined}>
      <Show when={entitled()} fallback={
        <Button label="Check access" cls="operator-activate" onClick={() => launch(id)} />
      }>
        <a id={launchId(id)} data-book-focus={launchId(id)} class="btn primary operator-activate" href={'#' + ownerPath(target)} onClick={event => {
          if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
          event.preventDefault();
          launch(id, target);
        }}><Icon name="external-link" />{label}</a>
      </Show>
    </span>;
  }

  function taskReference(id: string) {
    return <span id={launchId(id)} data-book-focus={launchId(id)} data-task-launch={id}>
      <Show when={fixture() !== 'denied'} fallback={<Button label="Check access" onClick={() => launch(id, task)} />}>
        <EntityCode code="T-FLT-8137" kind="task" />
      </Show>
    </span>;
  }

  return (
      <div class="live operator-journey" data-operator-journey data-bal-anchor={liveResource(url()) ? 'origin-title' : undefined} data-book-arrival={inspecting() ? undefined : true} tabindex={-1} data-fixture={fixture()} data-simulated-launches={launches()} data-selected={selected()}>
        <Switch fallback={<Empty text="This workspace is outside the operator journey." action={<Button label="Home" onClick={() => bookGo('/home')} />} />}>
          <Match when={section() === 'home'}>
            <Show when={param('pilot') === 'questions'} fallback={<>

            {grantPicker()}
            <BookOnly>{questionAction('quick-start', 'Quick Start', start)}</BookOnly>
            <Show when={entitled() && !param('conversation-entry')} fallback={<>
            <PulseLine working={5} queued={24} done={83} countHref={() => '#' + route('/live')} liveHref={'#' + route('/live')} />
            <Show when={fixture() !== 'empty'} fallback={<Empty text="No questions are waiting for you." />}>
              <DetailSection title="Waiting for you" count={displayed() ? 1 : undefined}>
                <div class="operator-panel">
                  <Show when={displayed()}><strong>Review the navigation research result</strong></Show>
                  {questionAction('home-question')}
                  <Show when={pressed()}><span class="muted" role="status">Access checked. No handoff opened.</span></Show>
                </div>
              </DetailSection>
            </Show>
            <Show when={entitled() && param('conversation-entry') === '1'}>
              <DetailSection title="Needs attention">
                <div class="operator-panel">
                  <StateBadge family="session" state="failed" />
                  <strong>{lookupConversation(conversationIdentity.failed)!.title}</strong>
                  <span data-book-focus="home-conversation-1239">
                    <Button label="Open conversation from Home" icon="messages-square"
                      onClick={() => bookGo(conversationPaths.home, 'home-conversation-1239')} />
                  </span>
                </div>
              </DetailSection>
            </Show>
            </>}><HomeOverview openQuestion={() => launch('home-question')} /></Show>
            {reviewLinks()}
            </>}>
              <PulseLine working={5} queued={24} done={83} countHref={() => '#' + route('/live')} liveHref={'#' + route('/live')} />
              <HomeQuestions path={p.path} />
            </Show>
          </Match>
          <Match when={section() === 'live'}>
            <Show when={p.viewer}>
              <div class="operator-actions" data-live-viewer-grant>
                <span class="muted">Synthetic viewer · Live only</span>
                <Show when={!wall()} fallback={<span class="muted">Use Back to return to viewer Live and end the preview.</span>}>
                  <Button label="End viewer preview" kind="quiet" onClick={p.onLeaveViewer} />
                </Show>
              </div>
            </Show>
            <Show when={wall()} fallback={chartEntry()}><h1>Fleet Live</h1></Show>
            <Show when={inspecting()}>{chartInspector()}</Show>
            <div class="live-cols">
              <div class="live-hosts">
                <DetailSection title="Hosts · worker slots">
                  <Show when={!wall()} fallback={<HostBand name={liveHost} state="normal" facts="Linux · fixture" day="4 of 26 slots busy" />}>
                    <ExpandedHost plainIdentity={p.viewer} graphs={chartOpen() ? graphs : undefined} />
                  </Show>
                  <HostBand name="sample-win" state={chartRoute() && chartAllowed() ? "stale" : "normal"} facts="Windows · fixture" day={chartRoute() ? "Current activity unconfirmed" : "1 of 8 slots busy"} />
                  <Show when={chartRoute() && chartAllowed()}>
                    <p class="muted" data-chart-provenance>Windows has an older poll and a persisted running row. The row does not confirm current activity.</p>
                  </Show>
                  <HostBand name="sample-mac" state="normal" facts="macOS · fixture" day="0 of 10 slots busy" />
                </DetailSection>
              </div>
              <aside class="live-side" aria-label="Now">
                <section class="operator-project-counts" aria-label="Projects now">
                  <h2 class="live-h">
                    <Show when={projectOwnerAvailable()} fallback="Projects · now">
                      <a class="live-open" href={'#/projects' + workRole()} data-book-focus="live-projects-now"
                        onClick={event => {
                          if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
                          event.preventDefault();
                          bookOpenContext('/projects' + workRole(), 'live-projects-now');
                        }}>Projects · now <Icon name="chevron-right" /></a>
                    </Show>
                  </h2>
                  <Show when={!projectCoverageUnknown()} fallback={<Empty text={unsupportedWorkScope() ? 'Project scope unavailable.' : 'Counts unavailable.'} />}>
                    <ul class="live-list">
                      <For each={projectsNow()}>{project => {
                        const focus = 'live-project-now-' + project.code;
                        return <LiveRow kind="project" name={project.name} summary={project.summary} stale={projectsStale()}
                          focusKey={focus}
                          onOpen={projectOwnerAvailable() ? () => bookOpenContext('/projects/' + project.code + workRole(), focus) : undefined} />;
                      }}</For>
                    </ul>
                  </Show>
                </section>
                <section class="operator-live-work" aria-label="In work" data-work-scope={unsupportedWorkScope() ? 'unavailable' : workFocus() ?? 'all'}
                  data-work-count={workUnknown() ? undefined : work().length}>
                  <h2 class="live-h">
                    <Show when={detailLinks() && !workUnknown()} fallback={<>{workTitle()} <Show when={!workUnknown()}><span class="mono">{work().length}</span></Show></>}>
                      <a class="live-open" data-book-focus="live-work-list" href={'#' + fullTasks()} onClick={event => {
                        if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
                        event.preventDefault();
                        openLiveWork(fullTasks(), 'live-work-list');
                      }}>{workTitle()} <span class="mono">{work().length}</span><Icon name="chevron-right" /></a>
                    </Show>
                  </h2>
                  <Show when={stale() && work().length > 0}><p class="muted" role="status">Last confirmed work. Current activity is unknown.</p></Show>
                  <Show when={work().length} fallback={<Empty text={unsupportedWorkScope() ? 'Work for this project scope is unavailable.'
                    : workUnknown() ? 'Current work is unavailable.' : 'No work in this scope.'} />}>
                    <ul class="live-list task-row-list" aria-label="Tasks in work">
                      <For each={work().slice(0, 5)}>{row => {
                        const focus = 'live-work-' + row.code;
                        const target = '/projects/' + row.project + '/tasks/' + row.code;
                        const href = () => detailLinks() && !stale() ? target + workRole() : undefined;
                        const life = () => stale() ? 'asleep' : workLife(row);
                        return <li data-book-focus={focus}>
                          <FixtureTaskListRow staleExecution={stale()} code={row.code} title={row.title} state={row.state} reason={row.reason} staticCode
                            project={workFocus() ? undefined : { code: row.project, name: row.project }}
                            status={<span aria-hidden="true"><StateDot state={life()} bare /></span>}
                            secondary={<span>{stale() ? 'Current activity unknown' : workLabel(row)}{!stale() && row.stage ? ' · Delivery in flight' : ''}</span>}
                            workFacts={<WorkFacts attempts={row.executions} attemptsFence={workAttemptsFence()} workFence={workTimeFence()} agent={row.agent === 'codex' ? 'codex' : undefined}
                              workAt={row.startedAt} lastAt={row.lastStartedAt} state={{ label: stale() ? 'Last confirmed: ' + workLabel(row) : workLabel(row), at: row.stateAt }} />}
                            href={href() ? '#' + href() : undefined} selected={selected() === row.code}
                            onOpen={href() ? () => openLiveWork(href()!, focus, row.code) : undefined} />
                        </li>;
                      }}</For>
                    </ul>
                  </Show>
                </section>
                <Show when={!wall() && fixture() !== 'empty'}>
                  <DetailSection title="Just now">
                    <ul class="live-list" aria-label="Recent activity">
                      <LiveRow kind="event" at={1795780620000} state="working" text="Navigation research updated" facts={p.viewer ? undefined : taskReference('live-task')} />
                    </ul>
                    <Show when={pressed()}><span role="status">Access checked. No handoff opened.</span></Show>
                  </DetailSection>
                </Show>
              </aside>
            </div>
            <Show when={!wall()}>
              <div class="operator-actions">
                <Show when={detailLinks()}>
                  <span data-book-focus="live-history"><Button label="History" icon="history"
                    onClick={() => bookOpenContext(route('/history'), 'live-history', ['.shell-main'], { historyLauncher: true })} /></span>
                  <BalancingShortcut />
                </Show>
                <span data-book-focus="operator-wall"><Button label="Wall" icon="panels-top-left" onClick={() => bookGo(wallAddress(), 'operator-wall')} /></span>
              </div>
              <Show when={!p.viewer}>{reviewLinks()}</Show>
            </Show>
          </Match>
          <Match when={section() === 'history'}><HistoryScene path={p.path} review={reviewLinks} /></Match>
        </Switch>
      </div>
  );
}
