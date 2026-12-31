// An opened project's Overview, Pipelines, pipeline page and History facets (docs/design-system/pages/projects.md,
// Target; board screens/projects.bl, Approved P-A1..P-A11). Overview and Pipelines share one read, project_view; a
// pipeline page reads project_pipeline_view; History is the shared HistoryFeed (history_view) scoped to the project.
import { For, Match, Show, Switch, createMemo, createSignal } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { closeWork, useLocation, useSearch } from '../router.ts';
import {
  Ago, Button, DataTable, DetailSection, EvidenceLayout, Empty, EntityCode, KvRow, ErrorBanner, Fact, FactCounts, Icon, LiveRow, OpenQuestion, PipelineOutline, RowFacts,
  Skeleton, StateBadge, TabBar, TableRow, day, duration, fileLabel, score, states, statesOf, type IconName, type StateOf, type Tone,
  spendText,
} from '../../../packages/ui/src/index.ts';
import type { Ops } from '../api.ts';
import { useAnswers } from '../answers.ts';
import { useView } from '../store.ts';
import { formatView } from '../../../packages/view-url/view-url.ts';
import { CHIP_STAGE, idOf } from './delivery-model.tsx';
import { HistoryFeed, KindChips, kindsAsked, type KindTab } from './history.tsx';
import { PipelineRun } from './pipeline-run.tsx';
import { usageLine } from '../project-apps-model.ts';

type ProjectView = Ops['project_view']['reply'];
type Group = ProjectView['pipelines'][number];
type PipeRow = Group['pipelines'][number];
type Entry = NonNullable<PipeRow['best']>;
type Question = ProjectView['waiting'][number];
type Decision = ProjectView['decisions'][number];
type Experiment = Ops['project_pipeline_view']['reply']['experiments'][number];
type Use = Ops['project_pipeline_view']['reply']['use'][number];

/** The project's one Overview read; the head (Talk to PM) and the Pipelines facet ask with the same request and share it. */
export const useProjectView = (projectId: () => string) => useView('project_view', () => ({ projectId: projectId() }), { quiet: 5000, afterCurrent: true });

const enc = encodeURIComponent;
/** A project facet's address (internal form; the router writes `/projects/<CODE>/<facet>`). */
export const projectFacetPath = (projectId: string, facet: string): string =>
  facet === 'overview' ? '/projects/' + enc(projectId)
    : facet === 'tasks' || facet === 'results' || facet === 'delivery' ? `/${facet}?project=${enc(projectId)}`
      : `/projects/${enc(projectId)}?facet=${facet}`;
/** A pipeline page of a project, on one of its tabs (Overview has no tab parameter). */
export const pipelinePath = (projectId: string, pipelineId: string, tab?: string): string =>
  `/projects/${enc(projectId)}?facet=pipelines&pipeline=${enc(pipelineId)}${tab && tab !== 'overview' ? '&tab=' + tab : ''}`;
const labNew = (useCaseId: string) => '/lab/new?useCase=' + enc(useCaseId);
const labPath = (experimentId: string) => '/lab/' + enc(experimentId);

/** A job's readable name: `document-recognition` (or a use case `dam:document-recognition`) is "Document recognition". */
export function jobName(capability: string): string {
  const s = capability.slice(capability.lastIndexOf(':') + 1).replace(/[-_]+/g, ' ').trim();
  return s ? s[0].toUpperCase() + s.slice(1) : 'Other';
}

/** Median wall time in compact form (5m, 40s), or nothing when unknown. */
const median = (ms: number | null) => (ms == null ? '' : duration(ms / 1000).text);

/** A link that opens in the app (OR-26); a modified click keeps the browser's own behaviour. */
export function Go(p: { to: string; cls?: string; children: unknown; retainSource?: boolean; label?: string }) {
  const [, go] = useLocation();
  return <a class={p.cls ?? 'row-link'} href={p.to} aria-label={p.label} data-tip={p.label} onClick={e => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    go(p.to, { retainSource: p.retainSource, opener: e.currentTarget });
  }}>{p.children as never}</a>;
}

/** An open question as a card (OR-53, OpenQuestion), under the name of the project that asks it. */
export function AskCard(props: { q: Question; label?: string }) {
  const answers = useAnswers();
  return (
    <div class="pw-ask">
      <Show when={props.label}><span class="muted type-sm">{props.label}{props.q.code ? ' · ' + props.q.code : ''}</span></Show>
      <OpenQuestion q={props.q} answers={answers} />
    </div>
  );
}

/** A Lab decision as a card: the experiment's goal, one choice per variant with its evidence; a choice opens the
 * experiment, where Lab adopts it (this page does not write). */
function DecisionCard(props: { d: Decision }) {
  return (
    <div class="qcard" data-ui="question-card" role="group" aria-label={props.d.goal}>
      <p class="qcard-q">{props.d.goal}</p>
      <div class="qcard-choices">
        <For each={props.d.choices}>{c => (
          <Go to={labPath(props.d.experimentId)} cls="pw-choice"><EntryFacts e={c} label /></Go>
        )}</For>
      </div>
    </div>
  );
}

/** A variant's cost per trial: the leaderboard sums its trials' cost. */
const perRun = (e: Entry): string | null => (!e.cost || e.trials === 0 ? null
  : spendText({ billedUsd: e.cost.billedUsd / e.trials, subscriptionUsd: e.cost.subscriptionUsd / e.trials }));

/** A variant's evidence in one line: score, succeeded of trials, median time, cost; failures in the danger tone. */
export function EntryFacts(props: { e: Entry; label?: boolean }) {
  return (
    <>
      <Show when={props.label}><span class="mono">{props.e.variantLabel}</span></Show>
      <Show when={props.e.scoreMean != null}><span class="mono" data-tip="Mean score">{score(props.e.scoreMean!).text}</span></Show>
      <span class="mono" data-tip="Succeeded of trials">{props.e.succeededTrials}/{props.e.trials}</span>
      <Show when={props.e.wallMsMedian != null}><span class="mono" data-tip="Median time">{median(props.e.wallMsMedian)}</span></Show>
      <Show when={perRun(props.e) != null}><span class="mono" data-tip="Cost per trial">{perRun(props.e)}</span></Show>
      <Show when={props.e.failedTrials > 0}><span class="t-danger pw-tone">{props.e.failedTrials} failed</span></Show>
    </>
  );
}

/** The Overview's and the Pipelines facet's read states: an error with retry, a skeleton, then the content. */
function Loaded(props: { view: ReturnType<typeof useProjectView>; children: (v: () => ProjectView) => JSX.Element }) {
  return (
    <Show when={props.view.data} fallback={
      <Show when={props.view.error} fallback={<Skeleton rows={6} />}>{err => <ErrorBanner text={`Project did not load: ${err()}`} onRetry={props.view.reload} />}</Show>
    }>{v => props.children(v)}</Show>
  );
}

/* ---------- Overview ---------- */

/** Overview: each block is the head of a facet (its title opens it, OR-30); an empty block is left out (OR-29). */
export function ProjectOverview(props: { projectId: string }) {
  const [, go] = useLocation();
  const view = useProjectView(() => props.projectId);
  const waitingHref = () => formatView({ view: 'conversations', state: statesOf('session', ['waiting']), project: [props.projectId] });
  const talkHref = () => formatView({ view: 'conversations', project: [props.projectId] });
  const facet = (f: string) => projectFacetPath(props.projectId, f);
  return (
    <article class="detail" data-ui="detail" tabindex={-1} aria-label="Overview">
      <Loaded view={view}>{v => (
        <>
          <Show when={v().waitingTotal + v().decisions.length > 0}>
            <DetailSection title="Waiting for you" count={v().waitingTotal + v().decisions.length} href={waitingHref()} onOpen={() => go(waitingHref())}>
              <div class="pw-cards">
                <For each={v().decisions}>{d => <DecisionCard d={d} />}</For>
                <For each={v().waiting}>{q => <AskCard q={q} />}</For>
              </div>
            </DetailSection>
          </Show>
          <Show when={v().inWork.length > 0}>
            <DetailSection title="In work" count={v().inWorkTotal} href={facet('tasks')} onOpen={() => go(facet('tasks'))}>
              <div class="pw-list">
                <For each={v().inWork}>{t => <TaskLine t={t} projectId={props.projectId} />}</For>
              </div>
            </DetailSection>
          </Show>
          <Show when={v().pipelines.length > 0}>
            <DetailSection title="Pipelines" count={v().pipelines.length} href={facet('pipelines')} onOpen={() => go(facet('pipelines'))}>
              <div class="pw-list">
                <For each={v().pipelines}>{g => <JobLine g={g} projectId={props.projectId} />}</For>
              </div>
            </DetailSection>
          </Show>
          <Show when={v().results.length > 0}>
            <DetailSection title="Latest results" count={v().resultsTotal} href={facet('results')} onOpen={() => go(facet('results'))}>
              <div class="pw-list">
                <For each={v().results}>{r => (
                  <Go to={`/results/${enc(r.code ?? r.id)}?project=${enc(props.projectId)}`} cls="pw-line">
                    <Icon name="file-text" />
                    <span class="pw-line-m"><span>{r.summary || fileLabel(r.name) || r.name}</span><Show when={r.code}><span class="muted mono">{r.code}</span></Show></span>
                    <RowFacts>
                      <Show when={r.variant}>{x => <Fact text={x()} tip="Lab variant that made it" />}</Show>
                      <Ago t={r.createdAt} />
                    </RowFacts>
                  </Go>
                )}</For>
              </div>
            </DetailSection>
          </Show>
          <Show when={v().conversations.length > 0}>
            <DetailSection title="Conversations" count={v().conversationsTotal} href={talkHref()} onOpen={() => go(talkHref())}>
              <div class="pw-list">
                <For each={v().conversations}>{c => <ConversationLine s={c} />}</For>
              </div>
            </DetailSection>
          </Show>
          {/* A project with nothing in flight and nothing merged has no Delivery block (OR-68). */}
          <Show when={v().delivery.length > 0 || v().merged > 0}>
          <DetailSection title="Delivery" count={v().delivery.length || undefined} href={facet('delivery')} onOpen={() => go(facet('delivery'))}>
            <Show when={v().delivery.length > 0} fallback={
              <p class="pw-muted-line pw-facts">
                <FactCounts facts={{ merged: v().merged }} tips={{ merged: `${v().merged} merged${v().lastMergedAt ? `, last on ${day(Date.parse(v().lastMergedAt!))}` : ''}` }} />
                <Show when={v().lastMergedAt}>{at => <span class="mono">{day(Date.parse(at()))}</span>}</Show>
              </p>
            }>
              <ul class="live-list">
                <For each={v().delivery}>{d => (
                  <LiveRow kind="delivery" tone={(states.delivery[d.stage]?.tone ?? 'neutral') as Tone} code={`#${d.number}`} title={d.title}
                    stage={CHIP_STAGE[d.stage]} trouble={d.stage.endsWith('failed')}
                    onOpen={() => go(`/delivery/${enc(idOf(d))}?project=${enc(props.projectId)}`)} />
                )}</For>
              </ul>
            </Show>
          </DetailSection>
          </Show>
        </>
      )}</Loaded>
    </article>
  );
}

/** A task in work (board P-A1): its state icon, title and code, then the state word with who works on it (for a held
 *  task, who held it; the agent when the holder is unknown), and the age. */
function TaskLine(props: { t: ProjectView['inWork'][number]; projectId: string }) {
  const state = (): StateOf<'task'> => (props.t.pauseReason === 'held' ? 'held' : props.t.state in states.task ? props.t.state as StateOf<'task'> : 'queued');
  const who = () => (state() === 'held' && props.t.heldByName) || props.t.agent || props.t.lastAgent;
  return (
    <Go to={`/tasks/${enc(props.t.code ?? props.t.id)}?project=${enc(props.projectId)}`} cls="pw-line">
      <StateBadge family="task" state={state()} compact />
      <span class="pw-line-m"><span>{props.t.title}</span><Show when={props.t.code}><span class="muted mono">{props.t.code}</span></Show></span>
      <RowFacts>
        <span class="muted mono">{[states.task[state()].label.toLowerCase(), who()].filter(Boolean).join(' · ')}</span>
        <Show when={props.t.stateAt ?? props.t.updatedAt}>{at => <Ago t={Date.parse(at())} />}</Show>
      </RowFacts>
    </Go>
  );
}

/** A conversation of the project (board P-A1): state icon, title, the state word and the age of its last activity. */
function ConversationLine(props: { s: ProjectView['conversations'][number] }) {
  const state = (): StateOf<'session'> => (props.s.state in states.session ? props.s.state as StateOf<'session'> : 'idle');
  const at = () => (props.s.activityAt ? Date.parse(props.s.activityAt) : props.s.createdAt ?? NaN);
  return (
    <Go to={'/conversations/' + enc(props.s.code ?? props.s.id)} cls="pw-line">
      <StateBadge family="session" state={state()} compact />
      <span class="pw-line-m"><span>{props.s.title ?? props.s.code ?? 'Untitled conversation'}</span></span>
      <RowFacts>
        <span class="muted mono">{states.session[state()].label.toLowerCase()}</span>
        <Show when={!Number.isNaN(at())}><Ago t={at()} /></Show>
      </RowFacts>
    </Go>
  );
}

/** A job on the Overview: its name, then the method in use, or "not chosen · N candidates" when Lab has candidates;
 * its experiments and the time of its last Lab run (board Approved P-A1). */
function JobLine(props: { g: Group; projectId: string }) {
  const candidates = () => props.g.pipelines.filter(p => p.best).length;
  // The job's last Lab run: the newest of its pipelines' runs on the project's sample (time is the rightmost fact).
  const lastAt = () => Math.max(0, ...props.g.pipelines.map(p => (p.lastAt ? Date.parse(p.lastAt) || 0 : 0)));
  return (
    <Go to={projectFacetPath(props.projectId, 'pipelines')} cls="pw-line">
      <Icon name={props.g.inUse ? 'circle-check' : 'circle-dashed'} />
      <span class="pw-line-m">
        <span>{jobName(props.g.capability)}</span>
        <Show when={props.g.inUse} fallback={<Show when={candidates() > 0}><span class="t-attention pw-tone">not chosen · {candidates()} {candidates() === 1 ? 'candidate' : 'candidates'}</span></Show>}>
          <span class="muted mono">{props.g.inUse}</span>
        </Show>
      </span>
      <RowFacts>
        <Show when={props.g.inUse && props.g.inUseSource === 'shared'}><span class="muted">shared default</span></Show>
        <Show when={props.g.experiments > 0}><Fact text={`${props.g.experiments} ${props.g.experiments === 1 ? 'experiment' : 'experiments'}`} tip="Lab experiments on this job" /></Show>
        <Show when={lastAt()}>{t => <Ago t={t()} />}</Show>
      </RowFacts>
    </Go>
  );
}

/* ---------- Pipelines facet ---------- */

/** Pipelines: one group per job, the method in use first, then the candidates Lab compared (board Approved P-A11). */
export function ProjectPipelines(props: { projectId: string }) {
  const view = useProjectView(() => props.projectId);
  return (
    <article class="detail" data-ui="detail" tabindex={-1} aria-label="Pipelines">
      <Loaded view={view}>{v => (
        <Show when={v().pipelines.length > 0} fallback={<Empty text="No pipelines for this project yet. A method in the catalogue or a Lab experiment adds one." />}>
          <For each={v().pipelines}>{g => <JobGroup g={g} decisions={v().decisions} projectId={props.projectId} />}</For>
        </Show>
      )}</Loaded>
    </article>
  );
}

function JobGroup(props: { g: Group; decisions: Decision[]; projectId: string }) {
  const [, go] = useLocation();
  // The decision about this job: one whose choices ran a pipeline of the group.
  const decision = createMemo(() => {
    const ids = new Set(props.g.pipelines.map(p => p.pipelineId));
    return props.decisions.find(d => d.choices.some(c => ids.has(c.pipelineId)));
  });
  const useCase = () => props.g.useCaseId;
  return (
    <section class="pw-group" aria-label={jobName(props.g.capability)}>
      <div class="pw-group-h">
        <b>{jobName(props.g.capability)}</b>
        <Show when={useCase()}>{u => <span class="muted mono">{u()}</span>}</Show>
        <span class="grow" />
        <Show when={useCase()}>{u => <>
          <Go to={'/lab/' + enc('use-case:' + u())}>Compare</Go>
          <Button label="Run in Lab" icon="play" kind="quiet" onClick={() => go(labNew(u()))} />
        </>}</Show>
      </div>
      <Show when={!props.g.inUse && decision()}>{d => (
        <p class="pw-muted-line t-attention pw-tone">Not chosen yet: {d().goal} waits for your decision</p>
      )}</Show>
      <div class="pw-list">
        <For each={props.g.pipelines}>{p => <PipelineLine p={p} inUse={!!props.g.inUse && p.methodId === props.g.inUse} projectId={props.projectId} />}</For>
      </div>
    </section>
  );
}

function PipelineLine(props: { p: PipeRow; inUse: boolean; projectId: string }) {
  const icon = (): IconName => (props.inUse ? 'circle-check' : 'circle-dashed');
  return (
    <Go to={pipelinePath(props.projectId, props.p.pipelineId)} cls="pw-line">
      <span class={props.inUse ? 't-success pw-tone' : 'muted'}><Icon name={icon()} /></span>
      <span class="pw-line-m">
        <span class="mono">{props.p.pipelineId}</span>
        <span class={['badge', props.inUse ? 't-success' : 't-neutral']}>{props.inUse ? 'in use' : props.p.status ?? (props.p.trials ? 'candidate' : 'no trials yet')}</span>
        <Show when={props.p.name ?? props.p.description}>{t => <span class="pw-line-sub">{t()}</span>}</Show>
      </span>
      <RowFacts>
        <Show when={props.p.best}>{b => <EntryFacts e={b()} />}</Show>
        <Show when={props.p.lastAt}>{at => <Ago t={Date.parse(at())} />}</Show>
      </RowFacts>
    </Go>
  );
}

/* ---------- A pipeline page ---------- */

const PIPE_TABS = [
  { id: 'overview', label: 'Overview' }, { id: 'experiments', label: 'Experiments' }, { id: 'definition', label: 'Definition' }, { id: 'history', label: 'History' },
] as const;
type PipeTab = (typeof PIPE_TABS)[number]['id'];

/** One pipeline of the project: what it does, how it works, how it ranks on the project's sample, its experiments. */
export function PipelinePage(props: { projectId: string; projectName: string; pipelineId: string; tab?: string }) {
  const [, go] = useLocation();
  const view = useView('project_pipeline_view', () => ({ projectId: props.projectId, pipelineId: props.pipelineId }), { quiet: 5000 });
  const tab = createMemo<PipeTab>(() => PIPE_TABS.find(t => t.id === props.tab)?.id ?? 'overview');
  const back = () => projectFacetPath(props.projectId, 'pipelines');
  // Run in the head brings Run on files into view; from another tab the block mounts first and its ref scrolls to it.
  let runBlock: HTMLElement | undefined, toRun = false;
  const showRun = (el: HTMLElement) => { el.scrollIntoView({ block: 'start' }); el.focus({ preventScroll: true }); };
  const run = () => { if (tab() === 'overview' && runBlock?.isConnected) showRun(runBlock); else { toRun = true; go(pipelinePath(props.projectId, props.pipelineId), { replace: true }); } };
  return (
    <article class="detail pw-pipe" data-ui="detail" tabindex={-1} aria-label={props.pipelineId}>
      <header class="pw-pipe-h">
        <Button label="Pipelines" icon="arrow-left" iconOnly kind="quiet" onClick={() => closeWork(back())} />
        <Show when={view.data?.capability}>{c => <span class="muted">Pipelines · {jobName(c())}</span>}</Show>
        <span class="grow" />
        <Show when={view.data?.useCaseId}>{u => <Button label="Run in Lab" icon="play" onClick={() => go(labNew(u()))} />}</Show>
        <Show when={view.data?.method}>
          <Button label="Run" icon="play" kind="primary" onClick={run} />
        </Show>
      </header>
      <div class="pw-pipe-h">
        <h3>{props.pipelineId}</h3>
        <Show when={view.data}>{v => <span class={['badge', v().inUse ? 't-success' : 't-neutral']}>{v().inUse ? `in use for ${props.projectName}` : 'candidate'}</span>}</Show>
      </div>
      <Show when={view.data} fallback={
        <Switch fallback={<Skeleton rows={6} />}>
          <Match when={view.status === 404}><Empty text="This pipeline is not part of the project." /></Match>
          <Match when={view.error}><ErrorBanner text={`Pipeline did not load: ${view.error}`} onRetry={view.reload} /></Match>
        </Switch>
      }>{v => (
          <>
            <Show when={v().description}><p>{v().description}</p></Show>
            <InOut input={v().reads} output={v().returns} />
            <Show when={tab() !== 'definition'}><UsedBy use={v().use} /></Show>
            <TabBar cls="detail-tabs" label="Pipeline" tabs={PIPE_TABS} value={tab()} onChange={t => go(pipelinePath(props.projectId, props.pipelineId, t), { replace: true })} />
            <div role="tabpanel" aria-label={PIPE_TABS.find(t => t.id === tab())?.label}>
              <Switch>
                <Match when={tab() === 'overview'}>
                  <Show when={v().method}>{m => <PipelineRun projectId={props.projectId} pipelineId={props.pipelineId} method={m()} ref={el => { runBlock = el; if (toRun) { toRun = false; queueMicrotask(() => showRun(el)); } }} />}</Show>
                  <Show when={v().outline.length > 0}>
                    <DetailSection title="How it works"><PipelineOutline lines={v().outline} /></DetailSection>
                  </Show>
                  <Show when={v().ranking.length > 0}>
                    <DetailSection title={`On ${props.projectName} sample`}><Ranking entries={v().ranking} pipelineId={props.pipelineId} /></DetailSection>
                  </Show>
                  <Show when={v().experiments.length > 0}>
                    <DetailSection title="Experiments" count={v().experiments.length} href={pipelinePath(props.projectId, props.pipelineId, 'experiments')}
                      onOpen={() => go(pipelinePath(props.projectId, props.pipelineId, 'experiments'), { replace: true })}>
                      <Experiments rows={v().experiments.slice(0, 3)} />
                    </DetailSection>
                  </Show>
                </Match>
                <Match when={tab() === 'experiments'}>
                  <Show when={v().experiments.length > 0} fallback={<Empty text="No experiments ran this pipeline yet." />}>
                    <Experiments rows={v().experiments} />
                  </Show>
                </Match>
                <Match when={tab() === 'definition'}>
                  <EvidenceLayout evidence={
                    <DetailSection title="Evaluation" count={v().experiments.length}
                      href={v().experiments.length ? pipelinePath(props.projectId, props.pipelineId, 'experiments') : undefined}
                      onOpen={() => go(pipelinePath(props.projectId, props.pipelineId, 'experiments'), { replace: true })}>
                      <Show when={v().experiments.length} fallback={<Empty text="No experiments ran this pipeline yet." />}>
                        <Experiments rows={v().experiments.slice(0, 3)} />
                      </Show>
                    </DetailSection>
                  }>
                    <DetailSection title="Execution scope">
                      <KvRow label="Project" value={props.projectName} />
                      <KvRow label="Saved pipeline" value={<Go retainSource to={'/library/pipelines/' + enc(props.pipelineId)}>Revision {v().revision}</Go>} />
                      <UsedBy use={v().use} />
                    </DetailSection>
                    <Show when={v().outline.length > 0} fallback={<Empty text="This pipeline has no readable steps." />}>
                      <DetailSection title="Steps">
                        <PipelineOutline lines={v().outline} label="Steps" agentLink={id => (
                          <Go retainSource label={`Open profile ${id}`} to={'/library/agents/' + enc(id) + '?project=' + enc(props.projectId)}>
                            <Icon name="external-link" />
                          </Go>
                        )} />
                      </DetailSection>
                    </Show>
                  </EvidenceLayout>
                </Match>
                <Match when={tab() === 'history'}>
                  <section class="panel"><HistoryFeed request={() => ({ projectIds: [props.projectId], kinds: ['lab'] })} label="Lab history" /></section>
                </Match>
              </Switch>
            </div>
          </>
      )}</Show>
    </article>
  );
}

/** What goes in and what comes out, in one quiet line. */
function InOut(props: { input: string | null; output: string | null }) {
  return (
    <Show when={props.input || props.output}>
      <p class="pw-muted-line">
        <Show when={props.input}><span>In </span><span class="mono">{props.input}</span></Show>
        <Show when={props.input && props.output}><span> · </span></Show>
        <Show when={props.output}><span>Out </span><span class="mono">{props.output}</span></Show>
      </p>
    </Show>
  );
}

/** Who ran the pipeline for the project over the last 30 days outside Lab (board drafts/project-apps.bl PA3, PA4): one
 * line per app, then agents and people; left out when nobody did. */
function UsedBy(props: { use: Use[] }) {
  return (
    <Show when={props.use.length > 0}>
      <div class="pw-list pw-use" role="list" aria-label="Used by, 30 days">
        <For each={props.use}>{u => (
          <div class="pw-line" role="listitem">
            <span class="pw-line-m">
              <span>{u.caller.kind === 'app' ? `Used by ${u.caller.name ?? u.caller.id}` : 'Agents and people'}</span>
              <span class="muted">{usageLine(u)}</span>
            </span>
            <span class="muted" data-tip="Over the last 30 days">30 d</span>
          </div>
        )}</For>
      </div>
    </Show>
  );
}

/** The variants ranked on the project's sample (DataTable stacks itself at narrow widths, OR-66); this pipeline's rows
 * are marked. A row opens its latest experiment. */
function Ranking(props: { entries: Entry[]; pipelineId: string }) {
  const [, go] = useLocation();
  return (
    <DataTable label="Ranking" head={<tr><th scope="col" class="num">#</th><th scope="col">Variant</th><th scope="col" class="num">Score</th><th scope="col" class="num">OK</th><th scope="col" class="num">Median</th><th scope="col" class="num">Cost</th></tr>}>
      <For each={props.entries}>{(e, i) => (
        <TableRow selected={e.pipelineId === props.pipelineId} onOpen={() => go(labPath(e.latestExperimentId), { retainSource: true })}>
          <td data-label="#" class="num mono">{i() + 1}</td>
          <th scope="row" class="t-name"><span class="mono">{e.variantLabel}</span> <span class="muted mono">· {e.pipelineId}</span></th>
          <td data-label="Score" class="num mono">{e.scoreMean == null ? '—' : score(e.scoreMean).text}</td>
          <td data-label="OK" class={['num', 'mono', { 't-danger pw-tone': e.failedTrials > 0 }]}>
            {e.succeededTrials}/{e.trials}<Show when={e.failedTrials > 0}> · {e.failedTrials} failed</Show>
          </td>
          <td data-label="Median" class="num mono">{median(e.wallMsMedian) || '—'}</td>
          <td data-label="Cost" class="num mono">{perRun(e) ?? '—'}</td>
        </TableRow>
      )}</For>
    </DataTable>
  );
}

/** Experiments as rows: state, goal, variants, age; a row opens the experiment in Lab. */
function Experiments(props: { rows: Experiment[] }) {
  return (
    <div class="pw-list">
      <For each={props.rows}>{x => (
        <Go retainSource to={labPath(x.id)} cls="pw-line">
          <Show when={x.state in states.experiment} fallback={<Icon name="circle-dashed" />}>
            <StateBadge family="experiment" state={x.state as keyof typeof states.experiment} compact />
          </Show>
          <span class="pw-line-m"><span>{x.goal || 'Untitled experiment'}</span></span>
          <RowFacts>
            <Fact text={`${x.variants.length} ${x.variants.length === 1 ? 'variant' : 'variants'}`} tip="Variants compared" />
            <Ago t={Date.parse(x.createdAt)} />
          </RowFacts>
        </Go>
      )}</For>
    </div>
  );
}

/* ---------- History facet ---------- */

/** History: what happened in the project, newest first, filtered by kind; older entries load on scroll (OR-65). */
export function ProjectHistory(props: { projectId: string }) {
  const search = useSearch();
  const releaseTask = () => new URLSearchParams(search()).get('releaseTask');
  const [kind, setKind] = createSignal<KindTab>('all');
  const [hidden, setHidden] = createSignal(false);
  return (
    <article class="detail" data-ui="detail" tabindex={-1} aria-label="History">
      <Show when={releaseTask()}>{task =>
        <DetailSection title="Release history" action={
          <Button label="Return to Setup" icon="arrow-left" iconOnly onClick={() => closeWork(projectFacetPath(props.projectId, 'setup'))} />
        }><EntityCode kind="task" code={task()} /></DetailSection>
      }</Show>
      <div class="fbar-line"><KindChips kind={kind()} onKind={k => setKind(k)} hideProblems={hidden()} onHideProblems={on => setHidden(on)} /></div>
      <section class="panel">
        <HistoryFeed request={() => ({ projectIds: [props.projectId], taskId: releaseTask() ?? undefined, limit: 60, ...kindsAsked(kind(), hidden()) })} label={releaseTask() ? 'Release history' : 'Project history'} />
      </section>
    </article>
  );
}
