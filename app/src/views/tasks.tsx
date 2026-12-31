// Tasks list and detail (docs/design-system/pages/tasks.md). Server-ordered list with views, state counters, grouping and
// search (list-view pattern, list-page.tsx); the detail shows outcome, totals, open decisions and the execution tree.
import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { closeWork, hasWorkOrigin, useLocation, useTalkContext } from '../router.ts';
import { closeStallTask } from '../stall-recovery.tsx';
import { stallHead } from '../live-stall.ts';
import {
  Disclosure, ListDetail, LiveRow, LiveStallReason, exact, RowFacts, Fact, ProblemRow, StateBadge, HarnessMark, StageChip, AgeChip, Button, CopyButton, WorkFacts, peerFence,
  SplitButton, Icon, DetailSection, Markdown, actions, OutcomeBlock, DecisionBlock, OpenQuestion, QuestionCard, ExecTree, Empty, ErrorBanner, Skeleton, OfflineMarker, harnesses,
  OpsSummary, StatStrip, StateCounters, KvRow, TaskRepositoryFact, Num, TabBar, useTick,
  QuestionImages, ListEnd, resultImageReturnPending, taskOutcomeDisplay, TaskDeliveryFacts, PausedRunStop,
  type TreeNode, type Harness, type StateOf, type Stat, type TaskOutcomeFacts, states as states_, isFinished, openStates,
  type Tone, life, answerReceiptText, keyConnection, answerChoices, deliveryAuthorityContent, AnswerNote, EntityCode, linkCodes, fileLabel, viewOf, ShellStatus, causeOf,
} from '../../../packages/ui/src/index.ts';
import { op, online } from '../api.ts';
import { WorkReturn, workFault } from '../work-return.tsx';
import { decisionEligibility, useAnswers } from '../answers.ts';
import { useOp } from '../store.ts';
import { TaskDependencies } from './task-dependencies.tsx';
import type { TaskRow as ContractTaskRow } from '../../../contracts/generated/ops.ts';
import { ExecutionHealth } from './host-health.tsx';
import { HistoryFeed } from './history.tsx';
import { DEFAULT_TASK_SORT, DEFAULT_TASK_GROUP, toPageParams, type View } from '../../../packages/view-url/view-url.ts';
import { previousVisit } from '../dashboard-visit.ts';
import { usePins, prefs, setFocus, withFocus } from '../prefs.ts';
import { useListPage, ListPagePanel, type ListPage, type Frame } from '../list-page.tsx';
import { useItemId } from '../codes.ts';
import { useOpPages } from '../op-pages.ts';
import { SYSTEM_VIEWS } from '../system-views.ts';
import { runBudgetText, runWorkText, describeTaskFacts, isUnconfirmedActiveTask, parseMs as ms, TERMINAL_TASK_STATES as TERMINAL } from '../task-facts.ts';
import { RowSpend, useRowSpend, ScopedRollupBar, buildExecTree } from './resources.tsx';
import { SwarmPanel, hasSwarmBoard, useSwarmBoard } from './swarm-panel.tsx';
import { TaskQuestionContext, typedAnswer } from './task-question-context.tsx';
import { CHIP_STAGE, DAY } from './delivery-model.tsx';

function taskDisplayOutcome(task?: { waitReason?: string | null; outcome?: TaskOutcomeFacts } | null) {
  if (task?.waitReason === 'delivered' && task.outcome?.state !== 'delivered') {
    return { label: 'Delivered', indicator: 'done' as const };
  }
  return taskOutcomeDisplay(task?.outcome);
}

const GROUPS = [['priority', 'Priority'], ['state', 'State'], ['project', 'Project'], ['agent', 'Agent'], ['host', 'Host'], ['none', 'None']] as const;
const SORTS = [['changed', 'Changed'], ['created', 'Created']] as const;
/** The contract's task row; its state is a list state (held included). */
type TaskRow = ContractTaskRow & { state: StateOf<'task'> };
const SYSTEM_PRESET_TIPS = {
  Running: 'All unresolved tasks: queued, in progress, waiting, held, paused',
  'Needs me': 'All waiting and failed tasks',
};

// System presets (P5): system-views.ts. Running: every non-terminal state.
// Saved views from before the project default kept no group: they were grouped by priority.
const savedView = (v: View): View => (v.group ? v : { ...v, group: 'priority' });

/**
 * The task list and an opened task. `id` is the URL item, a task code (T-FLT-42) or an id. In a project's Tasks facet
 * (`project`, docs/design-system/pages/projects.md) the list stays on that project and `frame` lays it out in one column.
 */
export function Tasks(props: { id?: string; project?: string; frame?: Frame }) {
  const [, go] = useLocation();
  const taskId = useItemId(() => props.id);
  // Pinned tasks are read by id within the list's project scope: task_page joins the same pins to its rows and counts
  // (filter.pins, design-system/README.md#counts-are-views), so the Pinned group is part of the counted view.
  const page = useListPage<TaskRow>({
    view: 'tasks', entity: 'task', kind: 'tasks', defaultGroup: DEFAULT_TASK_GROUP, defaultSort: DEFAULT_TASK_SORT, system: SYSTEM_VIEWS.tasks, groupLabel,
    scope: () => props.project, focusOf: r => r.code ?? r.id,
    pinRead: v => { const f = toPageParams(withFocus(v)).filter; return { filter: { projectId: f.projectId, excludeProjectId: f.excludeProjectId, pins: true } }; },
    saveExtra: v => ({ triage: v.triage }), pickExtra: v => ({ triage: v.triage, changedSince: undefined }),
    savedView, saveGroup: DEFAULT_TASK_GROUP,
    // Completed (7) and cancelled (8) start collapsed under state grouping (the state group keys of task_page, attention
    // order). A filter to those states alone is a context of its own, where they start open.
    closedGroups: { state: ['7', '8'] }, groupsContext: v => v.state?.length && v.state.every(s => s === 'completed' || s === 'cancelled') ? 'done' : undefined,
  });
  const { set } = page;
  const me = useOp('me', {});
  const stoppedOpen = () => !!me.data?.owner && page.view.extra?.stopped === '1';
  const stopped = useOp('daily_summary_view', () => stoppedOpen() ? {} : null);
  const showStopped = (open: boolean) => set({ extra: { ...page.view.extra, stopped: open ? '1' : undefined } });
  const spend = useRowSpend('tasks', () => page.displayed);
  const canPause = (t: TaskRow) => !TERMINAL.includes(t.state as (typeof TERMINAL)[number]) && t.state !== 'paused';
  const canResume = (t: TaskRow) => t.state === 'paused';
  const bulk = (action: 'pause' | 'resume' | 'cancel', ts: TaskRow[]) => page.bulk(ts, t => op('task_update', { taskId: t.id, action }), `did not ${action}`);
  const now = useTick(30_000);
  // Peers for the work-facts outliers (OR-63): the open tasks on this page, never a fixed limit.
  const fences = createMemo(() => {
    const open = (page.rows as TaskRow[]).filter(t => !TERMINAL.includes(t.state as (typeof TERMINAL)[number]));
    return {
      attempts: peerFence(open.map(t => t.executions)),
      work: peerFence(open.map(t => (now() - (ms(t.startedAt) ?? NaN)) / 1000).filter(Number.isFinite)),
    };
  });
  // The empty text names the focus only when a focus is set: ignored projects alone are not a focus "Show all projects" could clear.
  const focused = createMemo(() => !page.view.project?.length && prefs.value.focus.length > 0);
  const listPane = (
    <>
      <Show when={page.view.triage && hasWorkOrigin() && !props.id}><WorkReturn parent="/live" close={false} /></Show>
      <ShellStatus><OfflineMarker state={page.list.state} since={page.list.at || undefined} now={now()} /></ShellStatus>
      <Show when={stoppedOpen()} fallback={<ListPagePanel
        page={page}
        noun="Tasks"
        placeholder="Search tasks, agent:claude host:mac"
        family="task"
        countsWithinView
        tools={<>
          <Show when={me.data?.owner}><Button label="Lost or stopped" kind="quiet" onClick={() => showStopped(true)} /></Show>
          <Button label="Untriaged failures" kind="quiet" pressed={!!page.view.triage}
            onClick={() => set({ state: page.view.triage ? [] : ['failed'], triage: page.view.triage ? undefined : 'unacknowledged', preset: undefined })} />
          <Show when={previousVisit.value || page.view.changedSince}>
            <Button label="Since last visit" kind="quiet" pressed={!!page.view.changedSince}
              onClick={() => set({ changedSince: page.view.changedSince ? undefined : String(previousVisit.value), preset: undefined })} />
          </Show>
        </>}
        groups={GROUPS}
        sorts={SORTS}
        focused={taskId() ?? props.id}
        systemTips={SYSTEM_PRESET_TIPS}
        actions={() => [
          { label: 'Pause', icon: 'pause', onClick: () => bulk('pause', page.chosen.filter(canPause)), disabledReason: page.off ?? (page.chosen.some(canPause) ? undefined : 'None can pause') },
          { label: 'Continue', icon: 'rotate-cw', onClick: () => bulk('resume', page.chosen.filter(canResume)), disabledReason: page.off ?? (page.chosen.some(canResume) ? undefined : 'None paused') },
          { label: 'Cancel', icon: 'circle-slash', danger: true, onClick: () => page.setConfirm(page.chosen.filter(t => !TERMINAL.includes(t.state as (typeof TERMINAL)[number]))), disabledReason: page.off ?? (page.chosen.some(t => !TERMINAL.includes(t.state as (typeof TERMINAL)[number])) ? undefined : 'None can cancel') },
        ]}
        menu={t => [
          ...(canResume(t) ? [{ label: t.pauseReason === 'held' ? 'Release' : 'Continue', icon: 'rotate-cw' as const, disabledReason: page.off, onClick: () => bulk('resume', [t]) }] : []),
          ...(canPause(t) ? [{ label: 'Pause', icon: 'pause' as const, disabledReason: page.off, onClick: () => bulk('pause', [t]) }] : []),
        ]}
        confirm={page.confirm ? (
          <ProblemRow
            severity="warning"
            title={`Cancel ${page.confirm.length} ${page.confirm.length === 1 ? 'task' : 'tasks'}?`}
            facts="Running work is asked to stop; finished external effects stay."
            actions={[
              { label: 'Yes, cancel', primary: true, onClick: () => { const ts = page.confirm!; page.setConfirm(null); bulk('cancel', ts); } },
              { label: 'Keep', onClick: () => page.setConfirm(null) },
            ]}
          />
        ) : undefined}
        empty={
          <Empty
            text={page.filtered ? 'No tasks match these filters.' : focused() ? 'No tasks in the focused projects.' : 'No tasks yet.'}
            action={page.filtered ? <Button label="Clear filters" onClick={page.clearFilters} /> : focused() ? <Button label="Show all projects" onClick={() => setFocus([])} /> : undefined}
          />
        }
        listLabel="Tasks"
        retainOnOpen
        cls="task-outcome-list"
        dynamic
        after={t => <Show when={taskDisplayOutcome(t())}>{display =>
          <span class="task-outcome-fact muted">{display().label}</span>
        }</Show>}
        title={t => t.title}
        groupIcon={g => (g === 'priority' ? 'list-ordered' : 'folder-open')}
        state={t => {
          const unconfirmed = createMemo(() => isUnconfirmedActiveTask(t()));
          return (
            <Show when={taskDisplayOutcome(t())} fallback={
              <StateBadge family="task" state={t().pauseReason === 'held' ? 'held' : t().state}
                reason={t().waitReason ?? undefined} unconfirmed={unconfirmed()}
                lastSeen={unconfirmed() ? (ms(t().activeLastSeenAt) ?? undefined) : undefined} compact />
            }>
              {display => <StateBadge family="life" state={display().indicator} label={display().label}
                reason={t().waitReason === 'delivered' && t().outcome?.state !== 'delivered' ? undefined : t().outcome?.reason} unconfirmed={unconfirmed()}
                lastSeen={unconfirmed() ? (ms(t().activeLastSeenAt) ?? undefined) : undefined} compact />}
            </Show>
          );
        }}
        before={t => (page.rowsGroup !== 'priority' ? <PriorityChip p={t().priority} /> : undefined)}
        facts={t => (
          <TaskFacts
            t={t()}
            now={now()}
            fences={fences()}
            spend={
              <RowSpend
                cost={spend.cost.get(t().id)}
                stale={!!spend.error}
                name={t().code ?? t().title}
                href={page.href({ focus: t().code ?? t().id })}
                open={(extend, opener) => page.selecting || extend ? page.select(t())
                  : go(page.href({ focus: t().code ?? t().id }), { retainSource: true, opener })}
              />
            }
          />
        )}
      />}>
        <section class="detail stack" aria-label="Lost or stopped">
          <Button label="Tasks" icon="arrow-left" kind="quiet" onClick={() => showStopped(false)} />
          <DetailSection title="Lost or stopped">
            <OfflineMarker state={stopped.state} now={now()} />
            <Show when={stopped.error}><ErrorBanner text={stopped.error!} onRetry={stopped.reload} /></Show>
            <Show when={stopped.data?.lostOrStopped} fallback={<Show when={!stopped.error}><Skeleton rows={3} /></Show>}>{rows =>
              <Show when={rows().length} fallback={<Empty text="No lost or stopped work in this summary window." />}>
                <For each={rows()}>{row => <KvRow label={row.title} meta={row.reason}
                  value={row.taskRef ? <Button label="Open task" icon="list" iconOnly tip={row.title}
                    onClick={e => go('/tasks/' + encodeURIComponent(row.taskRef!), { retainSource: true, opener: e.currentTarget instanceof HTMLElement ? e.currentTarget : undefined })} /> : undefined} />}
                </For>
              </Show>}
            </Show>
          </DetailSection>
        </section>
      </Show>
    </>
  );
  const close = () => {
    if (closeStallTask(props.id)) return;
    if (hasWorkOrigin()) closeWork('/questions');
    else set({ focus: undefined });
  };
  const Layout = props.frame ?? ListDetail;
  return (
    <Layout
      list={listPane}
      detail={props.id ? <Show when={taskId()} keyed fallback={<Skeleton rows={6} />}>{id => <TaskDetail id={id} onClose={close} />}</Show> : undefined}
      idle={<TasksSummary page={page} filtered={page.filtered} focused={focused()} />}
      detailKey={props.id}
    />
  );
}

const RUNNING = [...(SYSTEM_VIEWS.tasks.find(v => v.name === 'Running')?.view.state ?? [])].sort().join();
/** Whether the rows on screen are the Running view (the shown filter, not the chosen one, which lags while a view loads). */
const isRunning = (state?: string[]) => !!state && [...state].sort().join() === RUNNING;

function TasksSummary(props: { page: ListPage<TaskRow>; filtered: boolean; focused: boolean }) {
  const counts = () => props.page.list.counts as Partial<Record<StateOf<'task'>, number>>;
  // The strip counts the view the list shows (design-system/README.md#counts-are-views): the states of the active filter,
  // each state in it (held too), and the total is their sum, so the numbers add up to the list's rows.
  const activeStats = createMemo<Stat[]>(() => {
    if (!props.page.list.at) return [];
    const c = counts();
    // The rows on screen belong to the shown view, which lags the chosen one while a new view loads.
    const active = (props.page.list.shownView.state ?? []) as StateOf<'task'>[];
    // A pinned row of another state joins the view (OR-12) and its count: its state shows too.
    const inView = (s: StateOf<'task'>) => active.length === 0 || active.includes(s) || (c[s] ?? 0) > 0;
    const tone = { waiting: 'attention', failed: 'danger', held: 'attention' } as const;
    const stat = (s: StateOf<'task'>, label: string): Stat => ({
      label, icon: states_.task[s].icon, value: { value: c[s] ?? 0, basis: 'measured' }, tone: (c[s] ?? 0) > 0 ? tone[s as keyof typeof tone] : undefined,
    });
    const states = ([['queued', 'queued'], ['in_progress', 'in progress'], ['waiting', 'waiting'], ['held', 'held'], ['paused', 'paused'], ['failed', 'failed'], ['completed', 'completed'], ['cancelled', 'cancelled']] as const)
      .filter(([s]) => inView(s));
    const total = states.reduce((n, [s]) => n + (c[s] ?? 0), 0);
    return [{ label: 'total', icon: 'list', value: { value: total, basis: 'measured' } } satisfies Stat,
      ...states.map(([s, label]) => stat(s, label)).filter(s => (s.value.value ?? 0) > 0)];
  });
  const nonZeroGroups = createMemo(() => props.page.list.groups.filter(g => g.count > 0));
  const groupTitle = createMemo(() => GROUPS.find(g => g[0] === props.page.rowsGroup)?.[1] ?? props.page.rowsGroup);
  const hasCounts = createMemo(() => Object.values(counts()).some(n => (n ?? 0) > 0));

  return (
    <article class="detail" aria-label="Tasks summary">
      <OpsSummary>
        <Show when={isRunning(props.page.list.shownView.state)}>
          <p class="muted">Unresolved tasks: queued, in progress, waiting, held, and paused.</p>
        </Show>
        <Show when={!(props.page.list.pending && !props.page.list.total)} fallback={<Skeleton rows={3} />}>
          <Show when={activeStats().length > 0}>
            <StatStrip label="Tasks" stats={activeStats()} />
          </Show>
          <Switch fallback={<Empty text={props.filtered ? 'No tasks match these filters.' : props.focused ? 'No tasks in the focused projects.' : 'No tasks yet.'} />}>
            <Match when={nonZeroGroups().length > 0 && props.page.rowsGroup !== 'none'}>
              <DetailSection title={`By ${groupTitle().toLowerCase()}`}>
                <For each={nonZeroGroups()}>
                  {g => (
                    <KvRow
                      icon={props.page.rowsGroup === 'priority' ? 'list-ordered' : props.page.rowsGroup === 'agent' ? 'bot' : props.page.rowsGroup === 'host' ? 'panels-top-left' : 'folder-open'}
                      label={groupLabel(props.page.rowsGroup, g.label) || g.key}
                      value={<Num m={{ value: g.count, basis: 'measured' }} kind="count" />}
                    />
                  )}
                </For>
              </DetailSection>
            </Match>
            <Match when={hasCounts()}>
              <DetailSection title="By state">
                <StateCounters
                  family="task"
                  label="Tasks by state"
                  counts={counts()}
                  active={(props.page.view.state ?? []) as StateOf<'task'>[]}
                  within={(props.page.list.shownView.state ?? []) as StateOf<'task'>[]}
                  pending={props.page.list.pending}
                  hideZero
                  onAll={() => props.page.set({ state: [] })}
                  onToggle={s => props.page.set({ state: [s] })}
                />
              </DetailSection>
            </Match>
          </Switch>
        </Show>
      </OpsSummary>
    </article>
  );
}

/**
 * Row facts of a task (OR-37, OR-63): open questions, delivery stage, run evidence that needs a look (stale, stalled,
 * unconfirmed), cumulative spend, then the shared work facts last (controls/work-facts.md: attempts, agent, time in work, the
 * time always the rightmost fact; the latest attempt and the time in state in its tooltip). A finished task shows how long ago it reached its state instead
 * of a time in work. Outliers stand out against the page's open tasks (peerFence), never against a fixed limit.
 */
function TaskFacts(props: { t: TaskRow; now: number; spend: JSX.Element; fences: { attempts?: number; work?: number } }) {
  const f = createMemo(() => describeTaskFacts(props.t, props.now));
  const label = createMemo(() => states_.task[props.t.pauseReason === 'held' ? 'held' : props.t.state].label);
  return (
    <RowFacts>
      <Show when={f().openQuestions > 0}>
        <span
          class="chip-age t-attention alert"
          data-tip={f().openQuestions === 1 ? '1 open question' : `${f().openQuestions} open questions`}
          aria-label={f().openQuestions === 1 ? '1 open question' : `${f().openQuestions} open questions`}
        >
          {f().openQuestions}
        </span>
      </Show>
      <Show when={props.t.stage}>{s => <StageChip stage={CHIP_STAGE[s()]} />}</Show>
      <Switch>
        <Match when={f().active.kind === 'stale'}>
          <Fact icon="history" tip="Run evidence stale">
            <AgeChip
              t={(f().active as { kind: 'stale'; lastSeenAt: number }).lastSeenAt}
              alertAfter={0}
              tone="attention"
              alertLabel="run evidence stale"
            />
          </Fact>
        </Match>
        <Match when={f().active.kind === 'stalled'}>
          {() => {
            const st = f().active as { kind: 'stalled'; lastSeenAt: number | null };
            return (
              <Show
                when={st.lastSeenAt !== null}
                fallback={<span class="chip-age t-attention alert" data-tip="Run stalled" aria-label="Run stalled"><Icon name="triangle-alert" />stalled</span>}
              >
                <Fact icon="circle-pause" tip="Run stalled"><AgeChip t={st.lastSeenAt!} alertAfter={0} tone="attention" alertLabel="run stalled" /></Fact>
              </Show>
            );
          }}
        </Match>
        <Match when={f().active.kind === 'unconfirmed'}>
          {() => {
            const un = f().active as { kind: 'unconfirmed'; lastSeenAt: number | null };
            return (
              <Show
                when={un.lastSeenAt !== null}
                fallback={<span class="chip-age t-attention alert" data-tip="Run unconfirmed" aria-label="Run unconfirmed"><Icon name="circle-question-mark" />unconfirmed</span>}
              >
                <Fact icon="circle-question-mark" tip="Run unconfirmed"><AgeChip t={un.lastSeenAt!} alertAfter={0} tone="attention" alertLabel="run unconfirmed" /></Fact>
              </Show>
            );
          }}
        </Match>
      </Switch>
      {props.spend}
      <WorkFacts
        attempts={f().executions}
        attemptsFence={f().terminal ? undefined : props.fences.attempts}
        workAt={f().terminal ? undefined : f().taskAgeAt ?? undefined}
        workFence={props.fences.work}
        lastAt={f().terminal ? undefined : ms(props.t.lastStartedAt ?? props.t.activeStartedAt) ?? undefined}
        state={f().stateAgeAt !== null ? { label: label(), at: f().stateAgeAt! } : undefined}
        agent={props.t.agent ?? props.t.lastAgent}
      />
    </RowFacts>
  );
}

/** Priority class chip (owner decision): urgent red, background grey, normal none (OR-17). */
function PriorityChip(props: { p: TaskRow['priority'] }) {
  return (
    <Show when={props.p !== 'normal'}>
      <span class={`chip-age${props.p === 'urgent' ? ' t-danger alert' : ''}`} aria-label={props.p === 'urgent' ? 'urgent priority' : 'background priority'}>
        {props.p === 'urgent' ? 'urgent' : 'background'}
      </span>
    </Show>
  );
}

function groupLabel(group: string, label: string | null) {
  if (group === 'priority') return label === 'urgent' ? 'Urgent' : label === 'background' ? 'Background' : 'Normal';
  if (group === 'agent') return label && label in harnesses ? harnesses[label as Harness].label : 'No agent';
  if (group === 'state') return label ?? '';
  return label ?? 'None';
}

/** task_get latestResult: an artifact record (open in the contract); its id, name, path and media type. */
function latestResult(v: unknown): { id: string; artifactId?: string; name?: string; path?: string; mediaType?: string } | null {
  if (!v || typeof v !== 'object') return null;
  const r = v as Record<string, unknown>, s = (k: string) => (typeof r[k] === 'string' ? (r[k] as string) : undefined);
  const id = s('id'); return id ? { id, artifactId: s('artifactId'), name: s('name'), path: s('path'), mediaType: s('mediaType') } : null;
}
function TaskDetail(props: { id: string; onClose: () => void }) {
  const [, go] = useLocation();
  const tDoc = useOp('task_get', () => ({ taskId: props.id }));
  const board = useSwarmBoard('task', () => props.id);
  const hasSwarm = createMemo(() => hasSwarmBoard(board.data));
  const [tab, setTab] = createSignal<'history' | 'details' | 'executions' | 'results' | 'swarm'>(resultImageReturnPending() ? 'results' : 'details', { ownedWrite: true });
  const [busy, setBusy] = createSignal<string | null>(null, { ownedWrite: true });
  const [failure, setFailure] = createSignal<string | null>(null, { ownedWrite: true });
  const answers = useAnswers(tDoc.reload);
  let detail: HTMLElement | undefined;
  const [confirming, setConfirming] = createSignal(false, { ownedWrite: true });
  const pins = usePins('tasks');
  createEffect(
    () => props.id,
    () => {
      setTab(resultImageReturnPending() ? 'results' : 'details');
      setBusy(null);
      setFailure(null);
      setConfirming(false);
    },
    { defer: true },
  );
  const now = () => Date.now();
  const off = () => !online.value;
  const act = async (action: string, expectedPausedRuns?: number) => {
    if (busy() || off()) return;
    setBusy(expectedPausedRuns === undefined ? action : 'paused-stop');
    setFailure(null);
    try { await op('task_update', { taskId: props.id, action, expectedPausedRuns }); }
    catch (e) { setFailure(e instanceof Error ? e.message : String(e)); }
    finally {
      if (expectedPausedRuns !== undefined) {
        try { await tDoc.refresh(); }
        catch { /* The detail read exposes its own error. */ }
      }
      setBusy(null);
      setConfirming(false);
    }
  };

  const settleResult = async (action: 'task_accept' | 'task_reopen', resultId: string) => {
    setBusy(action);
    setFailure(null);
    try {
      await op(action, { taskId: props.id, resultId });
      tDoc.reload();
    } catch (e) {
      setFailure(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };

  const t = createMemo(() => tDoc.status === 403 || tDoc.status === 404 ? undefined : tDoc.data);
  const display = () => taskDisplayOutcome(t());
  const lifecycle = () => t()!.pauseReason === 'held' ? 'held' : t()!.state;
  const fault = () => workFault('Task', tDoc.status);
  const pausedWork = () => t()?.state === 'paused' ? t()?.pausedActiveRuns : undefined;
  const stopSupported = () => t()?.canControl === true && !!pausedWork() && !tDoc.restored && !tDoc.error;
  const showPausedWork = () => !!pausedWork() || !!t()?.pausedRunStop;
  const outcomeReason = () => {
    const task = t()!;
    if (task.deliveredResult && task.outcome?.state !== 'delivered') return;
    return task.outcome?.reason ?? undefined;
  };
  useTalkContext(() => t() ? { project: t()?.projectId } : undefined);
  const activeTab = () => (tab() === 'swarm' && !hasSwarm() ? 'details' : tab());
  const swarmCount = createMemo(() => board.data ? board.data.summary.messagesTotal || board.data.roster.length : 0);
  const result = createMemo(() => latestResult(t()?.latestResult));
  const req = createMemo(() => {
    const cr = t()?.completionRequirements;
    return cr && typeof cr === 'object'
      ? Object.entries(cr).map(([key, value]) => ({
          text: `${key}: ${typeof value === 'string' ? value : JSON.stringify(value)}`,
        }))
      : [];
  });
  const openQs = createMemo(() => (t()?.questions ?? []).filter(q => q.state === 'open' && q.class !== 'information'));
  const information = createMemo(() => (t()?.questions ?? []).filter(q => q.class === 'information' && q.kind !== 'acceptance'));
  const nodes = createMemo<TreeNode[]>(() => buildExecTree(t()?.executions ?? []));
  const openableRuns = createMemo(() => new Map(t()?.executions
    .filter(e => e.kind === 'agent_run' || e.kind === 'host_job').map(e => [e.id, e])));
  const disabled = () => (off() ? 'offline' : undefined);
  const latestExecution = createMemo(() => t()?.executions.findLast(e => e.kind !== 'child_agent')); // task_get preserves execution sequence.
  const unconfirmed = createMemo(() => {
    const task = t(), le = latestExecution();
    return !!task && !!le && le.observation === 'unconfirmed'
      && (openStates('execution') as string[]).includes(le.state)
      && !(TERMINAL as readonly string[]).includes(task.state) && task.state !== 'paused';
  });
  const conversation = () => latestExecution()?.sessionId;
  // The task scope also restores managed receipts when the coordinator's cache is cold.
  const delivery = useOp('publishing_status', () => {
    const task = t();
    return task?.projectId ? { projectId: task.projectId, taskId: task.id } : null;
  }, { every: 300_000 });
  const deliveryUnknown = () => delivery.state !== 'current' || !!delivery.error || !!delivery.data?.error || !delivery.data?.refreshedAt || delivery.data.source === 'none';
  const deliveryFact = () => deliveryUnknown() ? 'Unknown' : prs().length ? undefined : 'No recent delivery reported';
  const prs = createMemo(() => {
    const taskId = t()?.id;
    const cutoff = now() - DAY;
    return (delivery.data?.items ?? []).filter(it => {
      // A retained receipt can recover a merge outside the Task Detail delivery window.
      const mergedAt = ms(it.merged);
      return it.taskId === taskId && (mergedAt === null || mergedAt >= cutoff);
    }).sort((a, b) => a.number - b.number || a.repo.localeCompare(b.repo));
  });
  const reported = createMemo(() =>
    (t()?.executions ?? []).flatMap(e => (e.report ? [e.report] : [])).sort((a, b) => b.at - a.at)[0],
  );
  const decided = createMemo(() =>
    (t()?.questions ?? []).filter(q => q.state === 'answered').sort((a, b) => (ms(b.answeredAt) ?? 0) - (ms(a.answeredAt) ?? 0)).slice(0, 3),
  );

  const renderDetailsBody = () => {
    const task = () => t()!;
    return (
      <>
        <Show when={task().outcome && task().outcome!.delivery !== 'not_delivered' ? task().outcome : undefined}>{outcome =>
          <TaskDeliveryFacts outcome={outcome()} />
        }</Show>
        <Show when={runWorkText(task().runWork, now())}>{line => <p class="muted">{line()}</p>}</Show>
        <Show when={unconfirmed()}>
          <ProblemRow
            severity="warning"
            title="Execution status is unconfirmed"
            facts="Wait for the host to confirm the outcome. Review the conversation before starting new work."
            actions={conversation() ? [{ label: 'Open conversation', onClick: () => go(`/conversations/${encodeURIComponent(conversation()!)}`) }] : []}
          />
        </Show>
        <For each={openQs()} keyed={q => q.id}>
          {q => {
            const authority = () => deliveryAuthorityContent(q());
            const answer = () => answers.answered(q().id);
            const eligibility = () => decisionEligibility(tDoc, q().answerEligibility);
            return (
              <Show when={q().choiceCard || q().blockedAnswers?.length || (q().answerEligibility && q().answerEligibility !== 'eligible')} fallback={<>
                <DecisionBlock
                  question={authority()?.title ?? q().text}
                  questionId={q().id}
                  draftKey={'question:' + q().id}
                  artifactIds={q().artifactIds}
                  askedBy={q().askedBy || q().kind}
                  addressedTo="you"
                  since={ms(q().askedAt) ?? now()}
                  now={now()}
                  context={authority()
                    ? <Markdown text={authority()!.evidence} />
                    : <TaskQuestionContext question={q()} />}
                  typed={typedAnswer(q())}
                  options={answerChoices(q()).map((c, i) => ({ ...c, kbd: String(i + 1) }))}
                  answered={answer() ? { by: answer()!.by || (answer()!.answerReceipt ? '' : 'you'), answer: answer()!.answer, at: answer()!.at, delivered: true, reworkNote: answer()!.reworkNote, answerDelivery: answer()!.answerDelivery, answerReceipt: answer()!.answerReceipt } : undefined}
                  receiptTimeZone={prefs.value.timezone}
                  answering={answers.answering(q().id)}
                  readOnly={eligibility() !== 'eligible'}
                  feedback={<AnswerNote answers={answers} id={q().id} readOnly={eligibility() !== 'eligible'} />}
                  onAnswer={a => answers.send(q(), a)}
                  onSecret={keyConnection(q().options) ? v => answers.addKey(q(), v) : undefined}
                />
                <Show when={eligibility() === 'unknown' && !answer()}><p class="muted">Answer eligibility is unavailable.</p></Show>
              </>}>
                <OpenQuestion q={{ ...q(), answerEligibility: eligibility() }} answers={answers} showImages receiptTimeZone={prefs.value.timezone} />
              </Show>
            );
          }}
        </For>
        <Show when={information().length}>
          <DetailSection title="Task updates">
            <ul><For each={information()} keyed={q => q.id}>{q => <li><Markdown text={q().text} /></li>}</For></ul>
          </DetailSection>
        </Show>
        <Show when={task().deliveredResult}>{offer =>
          <DetailSection title="Delivered result">
            <Markdown text={offer().summary} />
            <For each={offer().artifactIds}>{id => <EntityCode id={id} kind="result" form="full" />}</For>
            <Show when={offer().canSettle}>
              <div class="row">
                <Button label="Accept" busy={busy() === 'task_accept'} disabledReason={busy() || off() ? 'Action unavailable' : undefined} onClick={() => settleResult('task_accept', offer().resultId)} />
                <Button label="Reopen" busy={busy() === 'task_reopen'} disabledReason={busy() || off() ? 'Action unavailable' : undefined} onClick={() => settleResult('task_reopen', offer().resultId)} />
              </div>
            </Show>
          </DetailSection>
        }</Show>
        <Show when={task().liveCheckAttestations?.length}>
          <DetailSection title="Live checks made outside Fleet">
            <For each={task().liveCheckAttestations}>{a =>
              <p><CopyButton label={`Copy record id: ${a.id}`} value={a.id} iconOnly /> {`${a.recordedBy}: ${a.outcome}${a.complete ? '' : ' (incomplete)'}, ${a.counted ? 'counted as proof' : 'not counted'}. Checked ${a.checkedAt ?? 'at an unknown time'} on ${a.installedVersion}: ${a.observed}`}</p>
            }</For>
          </DetailSection>
        </Show>
        <Show when={task().acceptanceEvidence}>{record =>
          <DetailSection title="Acceptance">
            <p>{linkCodes(`${record().automaticBy ? `accepted automatically by ${record().automaticBy}` : `Accepted by ${record().actor}`}: checked ${record().checked.join(', ')}`, 0)}</p>
          </DetailSection>
        }</Show>
        <Show when={result()}>{linked =>
          <DetailSection title="Linked deliverable">
            <EntityCode id={linked().artifactId ?? linked().id} kind="result" form="full"
              title={fileLabel(linked().path ?? linked().name ?? '') || 'Result'} />
          </DetailSection>
        }</Show>
        <TaskDependencies task={task()} />
        <Show when={task().expectedOutcome || req().length > 0}>
          <OutcomeBlock outcome={task().expectedOutcome ?? ''} requirements={req()} inputs={[]} />
        </Show>
        <Show when={causeOf(latestExecution()?.failure, latestExecution()?.problem)} keyed>
          {c => (
            <DetailSection title="Latest execution problem">
              <ProblemRow title={c.text} code={c.long} severity="failure" facts="" actions={[]} />
            </DetailSection>
          )}
        </Show>
        <Show when={task().completionReportMissing}>
          <p class="muted">The latest run finished successfully. No completion report is available for that run.</p>
        </Show>
        <Show when={reported()} keyed>
          {rep => (
            <DetailSection title="Latest available worker report">
              <AgeChip t={rep.at} />
              <StateBadge family="execution" state={rep.outcome === 'succeeded' ? 'succeeded' : 'failed'} />
              <Show when={rep.summary}><Markdown text={rep.summary!} /></Show>
            </DetailSection>
          )}
        </Show>
        <Show when={decided().length > 0}>
          <DetailSection title="Previous answers">
            <For each={decided()}>
              {q => (
                <Show when={q.answerReceipt} fallback={
                  <p class="state-line">
                    <Icon name={q.answer === 'accepted' ? 'circle-check' : q.answer === 'rejected' ? 'circle-x' : 'message-circle-question'} />
                    <span>{q.kind === 'acceptance' ? '' : q.text + ': '}<span class="decision-answer-text">{q.answer}</span>{answerReceiptText(q)}</span>
                    <Show when={q.answeredBy}><span class="muted">by {q.answeredBy}</span></Show>
                    <Show when={ms(q.answeredAt)}>{at => <AgeChip t={at()} />}</Show>
                  </p>
                }>
                  <QuestionCard code={q.code} questionId={q.id} question={q.text} choices={answerChoices(q)}
                    choiceCard={q.choiceCard} evidenceAfterAnswer={q.kind !== 'acceptance'} receiptTimeZone={prefs.value.timezone}
                    answered={{ answer: q.answer ?? '', at: ms(q.answeredAt) ?? NaN, by: q.answeredBy ?? undefined,
                      answerReceipt: q.answerReceipt, reworkNote: q.reworkNote }} />
                </Show>
              )}
            </For>
          </DetailSection>
        </Show>
        <DetailSection title="Task facts">
          <Show when={display() && !task().deliveredResult}>
            <KvRow label="Lifecycle" value={<StateBadge family="task" state={lifecycle()} />} />
          </Show>
          <Show when={(!task().outcome || task().outcome!.delivery === 'not_delivered') && deliveryFact()}>{fact =>
            <KvRow label="Delivery" value={fact()} />
          }</Show>
          <Show when={task().siteTargetId}>{target => <KvRow label="Site target" value={target()} />}</Show>
          <KvRow label="Executions" value={task().executions.length} />
          <KvRow label="Task controls" value={task().canControl === true ? 'Available to you' : task().canControl === false ? 'Read-only' : 'Unknown'} />
        </DetailSection>
        <ScopedRollupBar rollup={task().resources} cost={task().cost} />
      </>
    );
  };

  return (
    <Switch
      fallback={
        <article ref={detail} class="detail" data-ui="detail" tabindex={-1} aria-label={t()!.title}>
          <header class="detail-h">
            <Button label="Close" icon="x" iconOnly onClick={props.onClose} />
            <Show when={t()!.projectId} fallback={<span class="muted">No project</span>}>
              {pid => <EntityCode code={pid()} id={pid()} kind="project" />}
            </Show>
            <span class="grow" />
            <Show when={conversation()}>{sid => <Button label="Open session" icon="messages-square" iconOnly={matchMedia('(max-width: 600px)').matches} onClick={() => go(`/conversations/${encodeURIComponent(sid())}`)} />}</Show>
            <Button label={pins.has(props.id) ? 'Unpin' : 'Pin'} icon={pins.has(props.id) ? 'pin-off' : 'pin'} iconOnly pressed={pins.has(props.id)} onClick={() => pins.toggle(props.id)} />
            <Show when={t()!.canControl === true && !tDoc.restored && !tDoc.error}><Show
              when={t()!.state === 'paused'}
              fallback={
                <Show when={!isFinished('task', t()!.state)}>
                  <SplitButton
                    main={{ label: 'Pause', icon: 'pause', onClick: () => !off() && act('pause') }}
                    alternatives={[{ label: 'Cancel task', icon: 'circle-slash', onClick: () => setConfirming(true) }]}
                  />
                </Show>
              }
            >
              <SplitButton
                main={{ label: t()!.pauseReason === 'held' ? 'Release' : 'Continue', icon: 'rotate-cw', onClick: () => !busy() && !off() && act('resume') }}
                alternatives={[{ label: 'Cancel task', icon: 'circle-slash', onClick: () => setConfirming(true) }]}
                disabledReason={busy() ? 'Task action in progress' : disabled()}
              />
            </Show></Show>
          </header>
          <Show when={confirming()}>
            <ProblemRow
              severity="warning"
              title="Cancel this task?"
              facts="Running work is asked to stop; finished external effects stay."
              actions={[
                { label: 'Yes, cancel', primary: true, onClick: () => { if (!off() && !busy()) void act('cancel'); } },
                { label: 'Keep', onClick: () => setConfirming(false) },
              ]}
            />
          </Show>
          <Show when={failure()}>{f => <ErrorBanner text={f()} />}</Show>
          <h2 class="detail-title">{t()!.title}<EntityCode code={t()!.code} id={t()!.id} kind="task" form="code" /></h2>
          <div class="state-line">
            <Show when={showPausedWork() && display()}>
              <StateBadge family="task" state={lifecycle()} />
            </Show>
            <Show when={display()} fallback={<StateBadge family="task" state={lifecycle()} unconfirmed={unconfirmed()} reason={t()!.waitReason ?? undefined}
              label={runBudgetText(t()!.runBudgetRuns)} />}>
              {state => <StateBadge family="life" state={state().indicator} label={runBudgetText(t()!.runBudgetRuns) ?? state().label} unconfirmed={unconfirmed()} reason={outcomeReason()} />}
            </Show>
            <Show when={t()!.pauseReason === 'held' && t()!.heldByName}>{who => <span class="muted">by {who()}</span>}</Show>
            <Show when={t()!.createdBy && !(t()!.pauseReason === 'held' && t()!.heldByName && t()!.heldByName === t()!.createdBy)}>
              <span class="muted">{t()!.pauseReason === 'held' ? 'created by' : 'by'} {t()!.createdBy}</span>
            </Show>
            <Show when={ms(t()!.createdAt)}>{at => <AgeChip t={at()} />}</Show>
            <Show when={(!t()!.outcome || t()!.outcome!.delivery === 'not_delivered') && !deliveryUnknown() && prs()[0]}>{pr => <StageChip stage={CHIP_STAGE[pr().stage]} />}</Show>
          </div>
          <PausedRunStop taskName={t()!.code ?? t()!.title} activeRuns={pausedWork()} result={t()!.pausedRunStop}
            disabledReason={busy() && busy() !== 'paused-stop' ? 'Task action in progress' : disabled()}
            onStop={stopSupported() ? count => act('cancel', count) : undefined}
            onReturnFocus={() => detail?.focus({ preventScroll: true })} />
          <Show when={t()?.stall} keyed>{stall => <>
            <p class="state-line">
              <LiveStallReason reason={stallHead(stall.reason)} tone={stall.kind === 'question' ? 'attention' : 'danger'} />
              <span>Stalled since <time datetime={new Date(stall.since).toISOString()}>{exact(stall.since)}</time></span>
            </p>
            <Show when={stall.reason.length > stallHead(stall.reason).length + 1}>
              <Disclosure summary="Full reason"><p class="stall-reasons">{stall.reason}</p></Disclosure>
            </Show>
          </>}</Show>
          <Show when={prs().length > 0}>
            <Show when={deliveryUnknown()}><p class="muted">Last observed pull requests. Current delivery is unknown.</p></Show>
            <ul class="live-list" aria-label="Pull requests">
              <For each={prs()}>{pr => (
                <LiveRow kind="delivery" tone={(states_.delivery[pr.stage]?.tone ?? 'neutral') as Tone} code={`#${pr.number}`} title={pr.title}
                  stage={CHIP_STAGE[pr.stage]} trouble={pr.stage.endsWith('failed')}
                  onOpen={() => go(`/delivery/${encodeURIComponent(`${pr.repo.replace('/', '~')}~${pr.number}`)}`)} />
              )}</For>
            </ul>
          </Show>
          <Show when={t()?.repository}>{repository =>
            <TaskRepositoryFact repository={repository()} />
          }</Show>
          <TabBar
            cls="detail-tabs"
            label="Task views"
            tabs={[
              { id: 'details', label: 'Details' },
              { id: 'executions', label: 'Executions' },
              { id: 'results', label: 'Results' },
              { id: 'history', label: 'History' },
              ...(hasSwarm() ? [{ id: 'swarm' as const, label: 'Swarm', count: swarmCount() }] : []),
            ]}
            value={activeTab()}
            onChange={setTab}
          />
          <div role="tabpanel" aria-label={activeTab()[0].toUpperCase() + activeTab().slice(1)} class="stack">
            <Switch fallback={renderDetailsBody()}>
              <Match when={activeTab() === 'executions'}>
                <Show when={nodes().length} fallback={<Empty text="No executions recorded." />}>
                  <ExecTree nodes={nodes()} now={now()} label="Executions" canOpen={id => openableRuns().has(id)} renderDetail={id => {
                    const execution = () => openableRuns().get(id);
                    return <Show when={execution()}>
                      <ExecutionHealth id={id} reason={execution()?.failure?.text} problem={execution()?.problem}
                        started={ms(execution()?.startedAt)} ended={ms(execution()?.endedAt)} />
                    </Show>;
                  }} />
                </Show>
              </Match>
              <Match when={activeTab() === 'results'}>
                <TaskResults id={props.id} preferred={result()} />
              </Match>
              <Match when={activeTab() === 'swarm'}><SwarmPanel scopeKind="task" scopeId={props.id} board={board} /></Match>
              {/* History (docs/designs/fleet-history.md): the task's activity, its conversations' runs, questions and state moves
                  interleaved; a row opens its conversation. */}
              <Match when={activeTab() === 'history' && t()}>{task => <HistoryFeed request={() => ({ taskId: task().id })} label="Task history" inside="task" />}</Match>
            </Switch>
          </div>
        </article>
      }
    >
      <Match when={tDoc.error && !t()}>
        <article class="detail" data-ui="detail" tabindex={-1}><Button label="Close" icon="x" iconOnly onClick={props.onClose} /><ErrorBanner text={fault().text} onRetry={fault().retry ? tDoc.reload : undefined} /></article>
      </Match>
      <Match when={!t()}>
        <article class="detail" data-ui="detail" tabindex={-1}><Skeleton rows={6} /></article>
      </Match>
    </Switch>
  );
}


/** The task owns membership. The shared result controls own the bytes and the full viewer. */
function TaskResults(props: { id: string; preferred: ReturnType<typeof latestResult> }) {
  const { pages, first } = useOpPages('artifact_list', () => ({ taskId: props.id, limit: 50 }), {
    page: reply => ({ rows: reply.artifacts, next: reply.nextBefore ?? null }),
    after: before => ({ before }),
    key: row => row.id,
  });
  const preferredId = () => props.preferred?.artifactId ?? props.preferred?.id;
  const artifacts = createMemo(() => pages.rows.filter(row => row.role === 'original'));
  const loading = () => !first.data && !first.error;
  return <>
    <Show when={first.error}><ErrorBanner text={workFault('Task results', first.status).text}
      onRetry={workFault('Task results', first.status).retry ? first.reload : undefined} /></Show>
    <Show when={loading()}><Skeleton rows={4} /></Show>
    <Show when={first.data && !first.error}>
      <Show when={!artifacts().some(row => row.id === preferredId()) && preferredId()}>{id =>
        <DetailSection title="Latest result">
          <EntityCode id={id()} kind="result" form="full" title={fileLabel(props.preferred?.path ?? props.preferred?.name ?? '') || 'Result'} />
          <QuestionImages text="" artifactIds={[id()]} />
        </DetailSection>
      }</Show>
      <Show when={artifacts().length} fallback={!preferredId() && pages.done ? <Empty text="No results recorded." /> : undefined}>
        <DetailSection title="Results">
          <For each={artifacts()} keyed={row => row.id}>{row =>
            <div class="stack">
              <EntityCode id={row().id} code={row().code} kind="result" form="full" title={row().summary || fileLabel(row().name) || 'Result'} />
              <Show when={row().state === 'stored' && viewOf(row().mediaType) === 'image'}>
                <QuestionImages text="" artifactIds={[row().id]} />
              </Show>
            </div>
          }</For>
        </DetailSection>
      </Show>
      <ListEnd pages={pages} what="Older results" />
    </Show>
  </>;
}
