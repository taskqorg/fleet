// Live (docs/design-system/pages/live.md): what runs where right now, and what is broken. Status bar, six figures,
// one capacity grid with worker slots and the A2 timeline, and the side column (projects, delivery, CI
// runners, just now). Wall mode (`/live?wall`) shows the same page with nothing to open. Reads: hosts_list (bands,
// gauges, slots in start order), executions_runners (figures, slot details), executions_list (failures in
// plain words), live_tasks (task codes and projects, done today), live_host_history (intake starts, activity and host
// resource history), delivery_status, executions_ci, project_list.
import { createEffect, createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useLocation } from '../router.ts';
import type { AnalyticsSeriesExpandRequest, AnalyticsSeriesMetric, AnalyticsSeriesObservation, AnalyticsSeriesReply, DeliveryItem, LiveDeliveryHistoryReply, LiveHostHourly, LiveHostActivityRow, WorkStallRow } from '../../../contracts/generated/ops.ts';
import { RecoveryPanel, openStallRow, useRecoveryPage, useStallReturn } from '../stall-recovery.tsx';
import {
  AgeChip, Button, Disclosure, Empty, Icon, ErrorBanner, FigureTile, InfiniteList, HostBand, HostCapacity, DeliveryPace, LiveChevron, LiveHourlyBars, liveBarScales, type LiveHourCursor, ProjectTile, LiveIndices, LiveProjectHeader, LiveProjectRow, LiveRow, LiveStallAge, LiveStallCount, LiveStallReason, StatusPill, routeLines, routeTrouble, WorkFacts, causeOf, clock, count, duration, hostLabel, lifeOf, states, peerFence, useTick,
  type DataTone, type Life, type HostBandProps, type Measured, type Tone, type WorkerSlotProps, type LiveIndicesSelection,
  zone, liveChartLabels,
  timeOf, money, spendOf, bytes, utcClock, utcDayLabel, type SpendPair,
} from '../../../packages/ui/src/index.ts';
import { groupStalls, isStartStall, type StallGroup } from '../live-stall.ts';
import { capabilityWaitReason, liveWorkStatus, runBudgetText, runWorkText, taskWait } from '../task-facts.ts';
import { useOpPages } from '../op-pages.ts';
import { useOp, useView } from '../store.ts';
import { prefs, prefsRead, savePrefs, scopeIds, setPanel, outsideFocus } from '../prefs.ts';
import { inboxRequest } from '../nav-counts.ts';
import { ShellStatus } from '../../../packages/ui/src/patterns.tsx';
import { op, readAccessLost } from '../api.ts';
import { access } from '../access.ts';
import { previousVisit } from '../dashboard-visit.ts';
import { problemPath } from './problem-signals.ts';
import { Signals } from './signals.tsx';
import { LiveWorkSection } from './live-work.tsx';
import { LiveFeedSection } from './live-feed.tsx';
import { ResourceQueues } from './resource-queue.tsx';
import { BalanceSummary } from './balancing-summary.tsx';
import { ChartDetails } from '../../../packages/ui/src/controls/chart-details.tsx';
import { LiveDeliveryDetails } from './live-delivery-details.tsx';
import { LiveDeliveryTests } from './live-delivery-tests.tsx';
import { HistoryRows } from './history.tsx';
import { useClockOffset } from './hosts.tsx';
import { firstSentence, hostRecoveredAt } from './system-idle.tsx';
import { CHIP_STAGE } from './delivery-model.tsx';
import { LiveHostResources, percent, diskUsedPercent, liveDiskPercent, liveLevel, selectedValue, type Resource } from './live-observations.tsx';
import { failedWork, liveIntake } from '../live-history.ts';
import { useHostName } from '../host-names.ts';
import { countLiveProjectTasks, isLiveTaskActive } from '../live-project-counts.ts';
import type { CostFigure, DeliveryStage, HostRow, HostRun, TaskRow } from '../../../contracts/generated/ops.ts';

const activityClock = liveChartLabels('UTC');
const activityTiming = (row: LiveHostActivityRow) => {
  const {startedAt, endedAt} = row;
  if (!row.timed || startedAt == null) {
    return utcClock(endedAt ?? startedAt!) + ' · Duration unavailable';
  }
  const start = activityClock.day(startedAt) + ' · ' + utcClock(startedAt);
  if (endedAt == null) return start + '–now';
  const endDay = activityClock.day(endedAt);
  const end = (endDay === activityClock.day(startedAt) ? '' : endDay + ' ') + activityClock.hour(endedAt);
  return start + '–' + end + ' · ' + duration((endedAt - startedAt) / 1000).text;
};
const MIN = 60_000, HOUR = 3_600_000, DAY = 24 * HOUR;
/** A failure counts on Live while it is this recent: it names what fails now, not what failed this morning. */
const RECENT = HOUR;
/** Side-column feeds show their latest N (OR-30). */
const FEED = 5;
/** Free slots drawn one tile each up to this many; more are one tile with their count. */
const IDLE_TILES = 3;
const PHASE: Record<string, string> = { preparing: 'Preparing', running: 'Running', finishing: 'Finishing' };
const TONES: DataTone[] = ['d1', 'd2', 'd3', 'd4'];
/** In work: working first, then waiting, then queued (attention order of the one vocabulary). */
const WORK_ORDER: Record<string, number> = { in_progress: 0, waiting: 1, held: 1, queued: 2 };
/** Two starts closer than this are one moment (WorkFacts shows such a fact once). */
const SAME_MOMENT = MIN;

const m = (value: number | null | undefined, extra: Partial<Measured> = {}): Measured => ({ value: value ?? null, basis: value == null ? 'unavailable' : 'measured', ...extra });
const sum = (xs: readonly number[]) => xs.reduce((a, b) => a + b, 0);
const median = (xs: number[]) => { if (!xs.length) return null; const s = xs.toSorted((a, b) => a - b), i = s.length >> 1; return s.length % 2 ? s[i] : (s[i - 1] + s[i]) / 2; };
const startOfDay = (t: number) => { const d = new Date(t); d.setHours(0, 0, 0, 0); return d.getTime(); };
/** Times for sorting and comparing: a missing time is the oldest. */
const ms = (s: string | null | undefined) => timeOf(s, 0);
/** Times for work facts: a missing time is unknown (NaN), never the oldest. */
const timeAt = (s: string | null | undefined) => timeOf(s, NaN);
const fin = (t: number | undefined | null): t is number => t != null && Number.isFinite(t);
const lifeOfTask = (state: string): Life => (lifeOf.task as Record<string, Life>)[state] ?? 'queued';
type WorkTask = Pick<TaskRow, 'state'> & Partial<TaskRow>;
/** A task row's dot and its words. A task between runs keeps a calm dot instead of pulsing working. */
const taskDot = (t: WorkTask | undefined): { state: Life; stateLabel?: string } => {
  if (!t) return { state: 'queued', stateLabel: states.task.waiting.label };
  if (isLiveTaskActive(t) && !t.asksYou) return { state: 'working' };
  const wait = taskWait(t);
  return wait ? { state: wait.life, stateLabel: wait.label } : { state: lifeOfTask(t.state) };
};
/** The server states the budget only with no active non-tool run; the row shows it on its own work-status line, so a stall reason keeps its full width. */
const budgetLabel = (t?: { runBudgetRuns?: number | null } | null) => runBudgetText(t?.runBudgetRuns);
const taskWorkLabel = (t: WorkTask): string => {
  if (budgetLabel(t) && !isLiveTaskActive(t)) return budgetLabel(t)!;
  const wait = isLiveTaskActive(t) && !t.asksYou ? undefined : taskWait(t);
  return wait?.label ?? states.task[t.state as keyof typeof states.task]?.label ?? t.state;
};
/** Delivery stages as the shared stage chip names them (registry stages). */
const STAGE = CHIP_STAGE;
const IN_FLIGHT = new Set<DeliveryStage>(['pr_ci', 'mq_wait', 'mq_ci', 'releasing', 'installing']);

/** One problem on Live: repeats of a cause on a host collapse into one with ×N (OR-58). */
type Problem = { host: string | null; cause: string; text: string; n: number; since: number; latest: number };
type LiveReturn = LiveIndicesSelection & { scroll: number; focus?: string; rowTop?: number; expanded?: string[] };
const LIVE_FOCUS = [
  '.li-plot[data-plot="flow"]', '.li-plot[data-plot="lead"]', '.li-plot[data-plot="cost"]',
  '.li-window-day', '.li-window-week', '.li-details', '.li-wait-toggle', '.li-release-toggle', '.li-latest', '.li h2', '.live-bar button',
];

export function Live(props: { wall: boolean }) {
  const [, go] = useLocation();
  const hasFocus = () => Boolean(scopeIds().projectIds?.length);
  const restricted = () => hasFocus() || prefs.value.ignored.length > 0;

  const open = (to: string) => (props.wall ? undefined : (opener?: HTMLButtonElement) => go(to, { retainSource: true, opener }));
  // Liveness and slots: hosts poll without change rows, so they are re-read every 5 s (as System › Hosts does).
  const hostsOp = useOp('hosts_list', {}, { every: 5000, quiet: 5000 });
  const hostName = useHostName();
  const hostHistory = useOp('live_host_history', () => prefsRead.value ? scopeIds() : null, { every: 60_000, revalidate: true });
  // Runs change many times a second (gateway calls): a timer only, as Runners reads them.
  const runnersOp = useOp('executions_runners', {}, { every: 15_000, afterCurrent: true, revalidate: true });
  const failuresOp = useOp('executions_list', { needsYou: true }, { quiet: 30_000, every: 30_000 });
  const liveTasks = useView('live_tasks', () => prefsRead.value ? {...scopeIds(), timezone: zone()} : null, {quiet: 15_000, revalidate: true});
  const projectsOp = useOp('project_list', {});
  const deliveryOp = useOp('delivery_status', () => prefsRead.value ? scopeIds() : null, { every: 60_000, revalidate: true });
  const ciOp = useOp('executions_ci', {}, { every: 60_000 });
  const stalls = useView('work_stalls_view', () => prefsRead.value ? scopeIds() : null, { afterCurrent: true });
  // Keep completed tasks and capability waits out of the stall list and its status control.
  const stallByTask = createMemo(() => {
    const completed = liveTasks.data?.completed ?? [];
    const capabilityWaits = (liveTasks.data?.open ?? []).filter(capabilityWaitReason);
    const excluded = new Set([...completed, ...capabilityWaits].map(task => task.id));
    return new Map((stalls.data?.stalls ?? []).filter(stall => !excluded.has(stall.taskId)).map(stall => [stall.taskId, stall]));
  });
  // Stalls grouped by their typed cause, the oldest cause first (pages/live.md, Task and host diagnostics): starts that
  // wait for a host lead In work, the other causes follow. A completed task is never in the read.
  const stallGroups = createMemo(() => groupStalls([...stallByTask().values()]));
  const startGroups = createMemo(() => stallGroups().filter(g => g.rows.every(isStartStall)));
  const otherGroups = createMemo(() => stallGroups().filter(g => !g.rows.every(isStartStall)));
  const stalledCount = createMemo(() => stallByTask().size);
  // The chip is red while any stall is trouble, amber when every stall waits on a person or a prerequisite.
  const dangerCount = createMemo(() => stallGroups().filter(g => g.cause.tone === 'danger').reduce((n, g) => n + g.rows.length, 0));
  const stallsConfirmed = () => !!stalls.data && !stalls.restored && !stalls.error && stalls.state !== 'offline' && stalls.state !== 'signed-out';
  // Hourly charts over complete hours: reread on changes at most every five minutes, not on every execution change
  // (FLT-91). A new hour is read at once (refreshIndices).
  const indices = useView('analytics_live_indices', () => access.value.state === 'open' && prefsRead.value
    ? {triad: true, ...scopeIds(), ...scopeIds(false)} : null,
  { quiet: 5 * MIN, revalidate: true });

  const me = useOp('me', {});
  const canShowChecks = () => !props.wall && me.data?.roles?.some(role => role !== 'viewer');
  const checks = useOp('problems_list', () => canShowChecks() && prefsRead.value
    ? { state: 'open', includeSnoozed: true, includeImpact: true, ...scopeIds() } : null, { revalidate: true });
  const outsideChecks = useOp('problems_list', () => canShowChecks() && prefsRead.value && hasFocus()
    ? { state: 'open', includeSnoozed: true, includeImpact: true, ...scopeIds(false) } : null, { revalidate: true });
  const decisions = useOp('questions_list', () => canShowChecks() && prefsRead.value
    ? { ...inboxRequest(), includeFailureTriage: false, includeEligibility: true } : null, { revalidate: true });
  const eligibleDecisions = createMemo(() => {
    if (decisions.state !== 'current' || decisions.awaitingReply || decisions.error || decisions.stale) return undefined;
    return decisions.data && new Map(decisions.data.questions.filter(question => question.state === 'open' && question.answerEligibility)
      .map(question => [question.id, { eligibility: question.answerEligibility!, code: question.code ?? undefined }] as const));
  });
  const decisionsByCode = createMemo(() => {
    if (decisions.state !== 'current' || decisions.awaitingReply || decisions.error || decisions.stale) return undefined;
    return decisions.data && new Map(decisions.data.questions
      .filter(question => question.state === 'open' && question.code)
      .map(question => [question.code!, { eligibility: question.answerEligibility, code: question.code ?? undefined, taskId: question.taskId ?? undefined }] as const));
  });
  const signalMedia = matchMedia('(max-width: 1000px)');
  const [compactSignals, setCompactSignals] = createSignal(signalMedia.matches);
  const updateSignalPlacement = () => setCompactSignals(signalMedia.matches);
  signalMedia.addEventListener('change', updateSignalPlacement);
  onCleanup(() => signalMedia.removeEventListener('change', updateSignalPlacement));
  const inbox = useOp('questions_list', () => canShowChecks() && prefsRead.value ? inboxRequest() : null);
  const escalation = createMemo(() => inbox.state === 'current' && !inbox.error && !inbox.stale
    ? inbox.data?.questions.find(q => q.cause && !prefs.value.ignored.includes(q.projectId ?? '-')) : undefined);
  const pausedCheck = createMemo(() => {
    if (checks.error || checks.stale) return;
    return checks.data?.problems.find(p => {
      const taskId = (p.data as { taskId?: unknown } | null)?.taskId;
      return p.phase !== 'snoozed' && p.ownerPaused && p.severity === 'critical' && !p.questionId
        && !p.source.startsWith('host-') && !stalls.data?.stalls.some(stall => stall.taskId === taskId);
    });
  });
  const liveCheck = createMemo(() => {
    const critical = pausedCheck();
    if (critical) return {
      path: problemPath(critical.code),
      label: 'Open critical problem with paused owner',
      kind: 'danger' as const,
    };
    const question = escalation();
    if (!question) return;
    const problem = !checks.error && !checks.stale && checks.data?.problems.find(p => p.phase !== 'snoozed' && p.severity !== 'info' && p.questionId === question.id);
    return {
      path: problem ? problemPath(problem.code) : '/questions/' + encodeURIComponent(question.code ?? question.id),
      label: 'Open problem awaiting a decision',
      kind: 'attention' as const,
    };
  });
  let visitRecorded = false;
  createEffect(() => !props.wall && !!me.data?.roles?.some(role => role !== 'viewer') && !me.error &&
    !!liveTasks.data && liveTasks.state === 'current' && !liveTasks.stale && !liveTasks.error, ready => {
    if (!ready || visitRecorded) return;
    visitRecorded = true;
    // The legacy cursor already represents the Fleet entry screen for existing clients.
    void op('person_visit', { page: 'home' }).then(r => { previousVisit.value = r.previousAt ?? undefined; }).catch(() => {});
  });

  const offset = useClockOffset(hostsOp);
  const tick = useTick(1000);
  const now = createMemo(() => tick() + offset());
  const stale = createMemo(() => hostsOp.state === 'offline' || hostsOp.state === 'signed-out');

  const boundary = (time: number, size: number) => Math.floor(time / size) * size;
  const quarterHour = 15 * MIN;
  const recentWorkExpired = createMemo(() => {
    const observed = indices.data?.recentAgentWorkAt;
    return observed != null && observed < boundary(now(), quarterHour);
  });
  const clockQuarter = createMemo(() => boundary(now(), quarterHour));
  let refreshedQuarter: number | undefined;
  const refreshIndices = () => {
    const at = Date.now() + offset(), quarter = boundary(at, quarterHour), end = indices.data?.to;
    if (document.hidden || refreshedQuarter === quarter || !end) return;
    if (Date.parse(end) >= boundary(at, HOUR) && !recentWorkExpired()) return;
    refreshedQuarter = quarter;
    indices.reload();
  };
  createEffect(() => [clockQuarter(), indices.data?.to, recentWorkExpired()] as const, refreshIndices);
  document.addEventListener('visibilitychange', refreshIndices);
  onCleanup(() => document.removeEventListener('visibilitychange', refreshIndices));

  let refreshedPreparation: number | undefined;
  createEffect(() => [now(), stalls.data?.nextPreparingAt] as const, ([at, deadline]) => {
    if (document.hidden || deadline == null || deadline > at || refreshedPreparation === deadline) return;
    refreshedPreparation = deadline;
    stalls.reload();
  });

  // A host crossing the offline limit changes no row: re-read the stalls once when a host's last-seen time reaches it.
  const refreshedOffline = new Set<string>();
  createEffect(() => [now(), hostsOp.data] as const, ([at, hosts]) => {
    // The limit is the coordinator's own (FLEET_HOST_OFFLINE_RUN_MS); an older coordinator does not send it.
    const limit = hosts?.offlineRunAfterMs;
    if (document.hidden || !hosts || limit == null) return;
    for (const h of hosts.hosts ?? []) {
      const key = `${h.id}@${h.lastSeenAt}`;
      if (!h.lastSeenAt || at - h.lastSeenAt < limit || refreshedOffline.has(key)) continue;
      refreshedOffline.add(key);
      stalls.reload();
    }
  });

  let view!: HTMLDivElement;
  let deliverySelectionMount!: HTMLDivElement;
  const recovery = useRecoveryPage(scopeIds);
  const fromStalledRow = (window.history.state?.stallReturn?.key as string | undefined)?.startsWith('row:');
  const stallReturn = useStallReturn(() => view, () => (!!stalls.data && !stalls.restored || !!stalls.error) && !!(hostsOp.data || hostsOp.error), () => prefsRead.value ? recovery.scope() : null);

  const nav = window.navigation;
  const entry = nav?.currentEntry;
  const returning = (entry?.getState() as { live?: LiveReturn } | undefined)?.live;
  const expanded = new Set(returning?.expanded);
  if (stallReturn && fromStalledRow) expanded.add('stalled-tasks');
  const [checksToggled, setChecksToggled] = createSignal<boolean | undefined>(expanded.has('checks') ? true : undefined);
  const checksOpen = () => checksToggled() ?? panelOpen('live-delivery-checks', failedCI() > 0);
  const selectedHost = () => props.wall || !prefsRead.value ? undefined
    : hostsOp.data?.hosts.find(host => host.id === prefs.value.liveHost)?.id;
  const selectHost = (id: string | undefined) => {
    if (props.wall || !prefsRead.value || access.value.state !== 'open') return;
    const liveHost = id ?? '';
    savePrefs(() => ({ liveHost }), { liveHost }, true);
  };
  const panelOpen = (key: string, initial = false) => prefsRead.value ? prefs.value.panels[key] ?? initial : initial;
  // Native details emits toggle on programmatic changes too, including the boot read.
  const savePanel = (key: string, open: boolean, initial = false) => {
    if (prefsRead.value && access.value.state === 'open' && panelOpen(key, initial) !== open) setPanel(key, open);
  };
  const rememberExpanded = (key: string, open: boolean) => {
    if (open) expanded.add(key);
    else expanded.delete(key);
  };
  const returnKeyOf = (node: HTMLElement) => node.dataset.liveReturn ?? node.dataset.returnKey ?? node.getAttribute('href');
  const [chartSelection, setChartSelection] = createSignal<LiveIndicesSelection>(returning ?? {});
  const [chartPreview, setChartPreview] = createSignal<number>();
  type HostInspection = {
    hostId: string;
    metric: Resource | 'Starts';
    hourly: () => LiveHostHourly | undefined;
    scope: string;
    hour: number;
  };
  const [previewInspection, setPreviewInspection] = createSignal<HostInspection>();
  const [keptInspection, setKeptInspection] = createSignal<HostInspection>();
  const previewChartHour = (hour?: number) => {
    setPreviewInspection(undefined);
    setChartPreview(hour);
  };
  const [deliveryTask, setDeliveryTask] = createSignal<string>();
  const [activityTask, setActivityTask] = createSignal<string>();
  const relatedTask = () => activityTask() ?? deliveryTask();
  const chartHours = () => props.wall ? 24 : chartSelection().window ?? 24;
  const chartEnd = () => Date.parse(indices.data?.to ?? '');
  const [hourReadout, setHourReadout] = createSignal<{ label: string; text: string }>();
  const [seriesPin, setSeriesPin] = createSignal<{ request: AnalyticsSeriesExpandRequest; label: string; anchor: HTMLElement; scope: string }>();
  const scopesKey = () => JSON.stringify([access.value.generation, scopeIds(), scopeIds(false)]);
  const currentSeriesPin = () => {
    const pin = seriesPin();
    return pin && access.value.state === 'open' && pin.scope === scopesKey() ? pin : undefined;
  };
  const pinSeries = (reply: AnalyticsSeriesReply | null, label: string, hour: number, anchor: HTMLElement) => {
    if (!reply || props.wall || access.value.state !== 'open') return;
    const point = reply.points.find(item => item.observation.fromMs === hour);
    if (!point || point.observation.coverage === 'missing') return;
    const { projectIds, excludeProjectIds } = reply.scope;
    setSeriesPin({ request: { metric: reply.metric, fromMs: hour, revision: point.revision, projectIds, excludeProjectIds },
      label, anchor, scope: scopesKey() });
  };
  const seriesEvidence = useOpPages('analytics_series_expand', () => currentSeriesPin()?.request ?? null, {
    page: data => ({
      rows: [...data.tasks.map(task => ({ kind: 'task', id: task.taskId } as const)),
        ...(data.executions ?? []).map(run => ({ kind: 'run', id: run.executionId } as const))],
      next: data.nextAfterTaskId ? { afterTaskId: data.nextAfterTaskId }
        : data.nextAfterExecutionId ? { afterExecutionId: data.nextAfterExecutionId } : null,
    }),
    after: cursor => cursor,
    key: row => row.kind + ':' + row.id,
    opts: { revalidate: true },
  });
  const selectCharts = (selection: LiveIndicesSelection) => {
    if (selection.hour !== chartSelection().hour) setKeptInspection(undefined);
    setChartSelection(selection);
  };
  const replaceChartHour = (hour?: number) => {
    setKeptInspection(undefined);
    setChartSelection({ ...chartSelection(), hour });
  };
  const hourCursor: LiveHourCursor = {
    get hours() { return chartHours(); },
    get toMs() { return chartEnd(); },
    get selected() { return chartPreview() ?? chartSelection().hour; },
    get preview() { return props.wall ? undefined : previewChartHour; },
    get keep() { return props.wall ? undefined : replaceChartHour; },
    get readout() { return props.wall ? undefined : setHourReadout; },
  };
  const activityRequest = (hostId: string, hours: 24 | 168, toMs: number) =>
    ({ hostId, hours, toMs, ...scopeIds(), activityVersion: 1 });
  const activityRead = useOp('live_host_history', () => {
    const host = selectedHost();
    return host && access.value.state === 'open' && hostsOp.data?.hosts.some(row => row.id === host) && Number.isFinite(chartEnd())
      ? activityRequest(host, chartHours(), chartEnd()) : null;
  }, { every: 15_000, revalidate: true });
  const hostActivity = () => {
    const result = activityRead.data?.activity;
    if (!result || activityRead.restored || activityRead.stale || activityRead.error || activityRead.awaitingReply) return;
    if (result.hostId === selectedHost() && result.toMs === chartEnd() &&
        result.toMs - result.fromMs === chartHours() * HOUR) return result;
  };
  const ActivityDetails = (detail: { hostId: string; hour?: number; hours: 24 | 168; end: number }) => {
    const details = useOpPages('live_host_history', () => access.value.state === 'open' &&
      detail.hostId === selectedHost() ? {
        ...activityRequest(detail.hostId, detail.hours, detail.end), activityHourMs: detail.hour, activityFailures: detail.hour == null ? true : undefined,
      } : null, {
      page: reply => ({ rows: reply.activity?.rows ?? [], next: reply.activity?.next ?? null }),
      after: (activityAfter: string) => ({ activityAfter }),
      key: (row: LiveHostActivityRow) => row.id,
      opts: { every: 15_000, revalidate: true },
    });
    return <Show when={!details.first.error} fallback={<p>Activity details unavailable.</p>}>
      <Show when={details.first.data && !details.first.restored && !details.first.awaitingReply && !details.first.stale}
        fallback={<p role="status">Loading activity…</p>}>
        <Show when={details.pages.rows.length}>
          <InfiniteList pages={details.pages} label={detail.hour == null ? "Failed runs" : "Activity in this hour"}>
            <ul class="ht-run-links"><For each={details.pages.rows} keyed={row => row.id}>{row =>
              <li><a href={`/executions/${encodeURIComponent(row().id)}`} target="_blank" rel="noopener noreferrer">
                {row().taskCode || row().sessionCode} {row().taskTitle || row().sessionTitle || row().kind.replaceAll('_', ' ')}
                {' · '}{row().state}{' · '}{activityTiming(row())}
              </a></li>
            }</For></ul>
          </InfiniteList>
        </Show>
      </Show>
    </Show>;
  };
  const hostHourly = (hostId: string) => {
    const read = useOp('live_host_history', () => prefsRead.value && Number.isFinite(chartEnd())
      ? { hostId, ...scopeIds(), hours: chartHours(), toMs: chartEnd() } : null,
    { every: 60_000, revalidate: true });
    return () => {
      const reply = read.data, hourly = reply?.hourly;
      if (hourly?.hostId !== hostId || hourly.points.length !== chartHours() ||
          hourly.points.at(-1)?.toMs !== chartEnd() || read.error || read.stale || read.restored) return;
      return hourly;
    };
  };
  const inspectHost = (hostId: string, hourly: HostInspection['hourly'], metric: HostInspection['metric'], hour: number, preview: boolean) => {
    if (access.value.state !== 'open') return;
    const inspection = { hostId, hourly, metric, hour, scope: scopesKey() };
    if (preview) setPreviewInspection(inspection);
    else setKeptInspection(inspection);
  };
  const inspectedHostReading = createMemo(() => {
    const preview = chartPreview();
    const inspection = preview == null ? keptInspection() : previewInspection();
    if (props.wall || !inspection || access.value.state !== 'open' || inspection.scope !== scopesKey() ||
        !hostsOp.data?.hosts.some(host => host.id === inspection.hostId)) return;
    const { hostId, hourly, metric, hour } = inspection;
    const end = chartEnd();
    if (hour !== hourCursor.selected || !(hour >= end - chartHours() * 3_600_000 && hour < end)) return;
    const point = stale() ? undefined : hourly()?.points.find(entry => entry.fromMs === hour);
    const observed = point && metric !== 'Starts' ? selectedValue(metric, point) : undefined;
    const label = metric === 'Starts' ? metric : metric === 'Disk' ? 'Disk used' : metric + ' peak';
    const diskShare = metric === 'Disk' && point ? liveDiskPercent(point) : undefined;
    const value = metric === 'Starts' ? point?.starts : observed &&
      (metric === 'Disk' ? [diskShare == null ? 'unavailable' : diskUsedPercent(diskShare), bytes(observed.value).text + ' free'].join(' · ')
        : percent(observed.value));
    const coverage = metric === 'Starts'
      ? point?.outsideStarts ? ` · ${point.outsideStarts} outside Focus` : ''
      : observed && point && observed.observedMinutes < point.expectedMinutes
        ? ` · ${observed.observedMinutes}/${point.expectedMinutes} min` : '';
    const level = point && observed && metric !== 'Starts' ? liveLevel(metric, point) : undefined;
    const warned = level ? level === 'danger' ? ' · Critical' : ' · Warning' : '';
    return {
      title: `${hostName(hostId)} · ${utcDayLabel(new Date(hour))} ${utcClock(hour)}`,
      text: `${label} ${value ?? 'unavailable'}${warned}${coverage}`,
    };
  });
  const deliveryHistory = useOp('live_delivery_history', () => Number.isFinite(chartEnd())
    ? {...scopeIds(), seriesVersion: 1, hours: chartHours(), toMs: chartEnd()} : null, { revalidate: true });
  // Under Focus or Ignore the figures also show the open hour, so they keep a minute.
  const series = (metric: AnalyticsSeriesMetric, project?: string) => useOp('analytics_series', () => Number.isFinite(chartEnd())
    ? { ...scopeIds(), ...(project !== undefined ? { projectIds: [project] } : {}), metric, hours: chartHours(), toMs: chartEnd() } : null,
    { quiet: () => restricted() ? MIN : 5 * MIN, revalidate: true });
  const figureSeries = {
    working: series('executions_working'),
    runs: series('executions_started'),
    done: series('tasks_completed'),
    tokens: series('tokens_started'),
    spend: series('spend_started'),
    failed: series('executions_failed'),
  };
  const billedValue = (point: AnalyticsSeriesObservation) => {
    const billed = point.money;
    if (!billed || point.coverage === 'missing' || billed.measuredProviderUsd == null && billed.estimatedProviderUsd == null) return null;
    return (billed.measuredProviderUsd ?? 0) + (billed.estimatedProviderUsd ?? 0);
  };
  const pointValue = (key: keyof typeof figureSeries, point: AnalyticsSeriesObservation) =>
    key === 'spend' ? billedValue(point) : point.value;
  const scopedFigure = (key: keyof typeof figureSeries): Measured => {
    const result = figureSeries[key].data;
    const unavailable = (reason: string) => m(null, { reason });
    if (!result || result.toMs !== chartEnd()) return unavailable('Scoped figures are unavailable.');
    if (key === 'working') {
      return m(result.current.value, { reason: 'Distinct scoped runs that worked in the current UTC hour.' });
    }
    const day = new Date(result.asOfMs);
    day.setUTCHours(0, 0, 0, 0);
    const since = key === 'failed' ? result.toMs - 6 * HOUR : day.getTime();
    const hours = result.points.map(point => point.observation).filter(point => point.fromMs >= since);
    if (hours.length !== (result.toMs - since) / HOUR || result.current.fromMs !== result.toMs)
      return unavailable('The recorded hours do not cover this summary.');
    const points = key === 'failed' ? hours : [...hours, result.current];
    const amounts = points.map(point => pointValue(key, point));
    if (!amounts.some(value => value != null)) return unavailable('No scoped measurements are available.');
    const partial = points.some((point, i) => amounts[i] == null ||
      point.coverage !== 'complete' && point.reason !== 'open_hour');
    return m(sum(amounts.map(value => value ?? 0)), {
      ...(key === 'spend' ? { currency: 'USD' } : {}),
      ...(partial ? { partial: 'at least', reason: 'Some recorded hours are incomplete.' } : {}),
    });
  };
  const history = () => {
    const data = deliveryHistory.data;
    return data?.buckets === chartHours() && data.bucketMs === HOUR &&
      data.fromMs + data.buckets * data.bucketMs === chartEnd() ? data : undefined;
  };
  const historyLoading = () => Number.isFinite(chartEnd()) && !deliveryHistory.data && !deliveryHistory.error && !stale();
  // Hold the previous chart through an hour rollover or period change so its pin can follow the same object.
  const displayedHistory = createMemo((previous?: { data: LiveDeliveryHistoryReply; scope: string; identity: typeof access.value }) => {
    const scope = JSON.stringify(scopeIds()), identity = access.value;
    const data = history();
    if (data) return { data, scope, identity };
    if (historyLoading() && previous?.scope === scope && previous.identity === identity) return previous;
  });
  let focusKey = returning?.focus;
  let restoring = !!returning;
  let releaseRow: (() => void) | undefined;
  const cancelRestore = () => {
    restoring = false;
    releaseRow?.();
    releaseRow = undefined;
  };
  onCleanup(cancelRestore);
  const rememberFocus = (event: FocusEvent) => {
    const target = event.target;
    if (!(target instanceof HTMLElement)) return;
    cancelRestore();
    focusKey = LIVE_FOCUS.find(selector => target.matches(selector)) ?? returnKeyOf(target) ?? target.closest('a[href]')?.getAttribute('href') ?? focusKey;
  };
  createEffect(() => props.wall, wall => {
    if (wall || !entry) return;
    const remember = () => {
      // A reload while the opener is still loading must retain the existing snapshot.
      if (restoring || !view.isConnected || nav.currentEntry !== entry) return;
      const scroller = view.closest('.shell-main');
      const opener = document.activeElement;
      const rowTop = scroller && opener instanceof HTMLElement && view.contains(opener) &&
        returnKeyOf(opener) === focusKey
        ? opener.getBoundingClientRect().top - scroller.getBoundingClientRect().top
        : undefined;
      nav.updateCurrentEntry({ state: { ...entry.getState(), live: {
        ...chartSelection(), scroll: scroller?.scrollTop ?? 0, focus: focusKey, rowTop, expanded: [...expanded],
      } satisfies LiveReturn } });
    };
    nav.addEventListener('navigate', remember);
    window.addEventListener('pagehide', remember);
    return () => {
      nav.removeEventListener('navigate', remember);
      window.removeEventListener('pagehide', remember);
    };
  });
  const runs = createMemo(() => runnersOp.data?.runs ?? []);
  const runById = createMemo(() => new Map(runs().map(r => [r.id, r])));
  const activeHostRunInScope = (run: HostRun) => {
    if (!prefsRead.value) return false;
    if (!restricted()) return true;
    if (run.projectId === undefined) return false;
    const { projectIds, excludeProjectIds } = scopeIds();
    const project = run.projectId ?? '-';
    return (!projectIds || projectIds.includes(project)) && !excludeProjectIds?.includes(project);
  };
  const hostScopePartial = () => restricted() && (!prefsRead.value ||
    hostsOp.data?.hosts.find(host => host.id === selectedHost())?.runs?.some(run => run.projectId === undefined));
  const failures = createMemo(() => new Map((failuresOp.data?.executions ?? []).filter(e => e.failure).map(e => [e.id, e])));
  const taskById = createMemo(() => new Map([...(liveTasks.data?.open ?? []), ...(liveTasks.data?.completed ?? [])].map(t => [t.id, t])));
  // Peers for outliers (work-facts.md): the open tasks' attempts and times in work, so a task far past the rest stands out.
  const openList = createMemo(() => liveTasks.data?.open ?? []);
  const attemptsFence = createMemo(() => peerFence(openList().map(x => x.executions)));
  const workFence = createMemo(() => peerFence(openList().map(x => (now() - timeAt(x.startedAt)) / 1000).filter(Number.isFinite)));
  const projectName = createMemo(() => new Map((projectsOp.data?.projects ?? []).map(p => [String(p.id), String(p.name ?? p.id)])));
  const projectTone = (id: string | null | undefined): DataTone | undefined => {
    if (!id) return undefined;
    const i = (projectsOp.data?.projects ?? []).findIndex(p => String(p.id) === id);
    return i < 0 ? undefined : TONES[i % TONES.length];
  };

  // Failures in the last hour by host and cause (OR-58): from the runs, with the cause in plain words where the
  // execution row carries it. A host failure counts only after the host's latest good start: once the host has started
  // work again it is history, not a current problem.
  const problems = createMemo<Problem[]>(() => {
    const t = now(), by = new Map<string, Problem>(), recovered = hostRecoveredAt(runs());
    const add = (host: string | null, cause: string, text: string, at: number) => {
      const k = `${host}\0${cause}`, p = by.get(k);
      if (p) { p.n++; p.since = Math.min(p.since, at); p.latest = Math.max(p.latest, at); }
      else by.set(k, { host, cause, text, n: 1, since: at, latest: at });
    };
    for (const r of runs()) {
      // A tool call row sums a connection's calls: a refused key shows on System as the connection's problem, and an
      // agent's bad call (unknown tool, invalid request) is its own turn's business, not Live's.
      if (!failedWork(r) || r.kind === 'tool_run') continue;
      const at = r.endedAt ?? r.startedAt;
      if (at == null || t - at > RECENT || (r.hostId && (r.startedAt ?? at) <= (recovered.get(r.hostId) ?? 0))) continue;
      const f = causeOf(failures().get(r.id)?.failure, r.problem);
      add(r.hostId, f?.id ?? 'other', f?.text ?? 'The run failed.', at);
    }
    return [...by.values()].toSorted((a, b) => b.n - a.n || b.latest - a.latest);
  });

  // Route health (fleet-route-health.md): the lines of "Where agents can work"; a host with a route that is not healthy is not shown as good.
  const routesOp = useOp('route_health_list', {}, { every: 60_000 });
  // Account names only when a route needs its own line (account_list is about 1 MB): routes a run proved are one count line.
  const accountsOp = useOp('account_list', () => (routesOp.data?.routes ?? []).some(r => r.state !== 'healthy' || r.provenBy === 'test') ? {} : null, { quiet: 5 * 60_000 });
  const routeNames = createMemo(() => {
    const names = new Map((accountsOp.data?.accounts ?? []).map(a => [a.id, a.name]));
    return { host: hostName, account: (id: string) => names.get(id) || undefined, project: (id: string) => projectName().get(id) };
  });
  const routes = createMemo(() => routeLines(routesOp.data?.routes ?? [], now(), offset(), routeNames()));
  const fresh = (h: HostRow) => !!h.lastSeenAt && now() - h.lastSeenAt < (hostsOp.data?.staleAfterMs ?? 60_000);
  type Band = { id: string; host: HostRow; props: HostBandProps; busy: number; slots: number; trouble: string | null; refusesOnly: boolean };
  const bands = createMemo<Band[]>(() => {
    const t = now(), all = runs();
    return (hostsOp.data?.hosts ?? []).filter(h => !h.removedAt).map(h => {
      const offline = h.lastSeenAt != null && !fresh(h);
      const mine = all.filter(r => r.hostId === h.id);
      const failing = problems().filter(p => p.host === h.id);
      // A host that refuses every start (hosts_list problem `refuses_starts`) is trouble of its own: red, with what fails and what works.
      const refusal = h.problems.find(p => p.kind === 'refuses_starts'), other = h.problems.find(p => p.kind !== 'refuses_starts');
      const hostProblem = h.pollError ? `Polls failing: ${h.pollError.reason}` : other ? other.detail || other.kind : null;
      const busy = h.running, limit = Math.max(h.slotLimit ?? 0, busy, (h.runs ?? []).length);
      // A host updating takes no new start (fleet-self-update.md, Executor drain): its free slots are not idle, and a
      // start handed to it before the drain began waits for the update.
      const updating = h.problems.find(p => p.kind === 'updating');
      // Slot tile i shows runs[i] (start order); a failure takes the first free tile, outlined (worker-slot.md).
      const slots: WorkerSlotProps[] = (h.runs ?? []).map((hr, i): WorkerSlotProps => {
        const r = runById().get(hr.id), task = r?.taskId ? taskById().get(r.taskId) : undefined;
        // The real phase and the time in it (hosts_list phase, phaseAt): preparing since the handoff to the host, running since
        // the start, finishing since the agent's process closed. A phase without a recorded time shows no time, never a guess.
        const phase = hr.phase ?? hr.state, preparing = phase === 'preparing';
        const runStarted = r?.startedAt ?? (hr.startedAt ? ms(hr.startedAt) : undefined);
        const started = hr.phaseAt ? ms(hr.phaseAt) : preparing ? undefined : runStarted;
        const taskId = r?.taskId ?? hr.taskId, sessionId = r?.sessionId ?? hr.sessionId;
        const target = taskId ? `/tasks/${taskId}` : sessionId ? `/conversations/${sessionId}` : null;
        // The tile's own time is this attempt; the facts add the attempts and the time in work since the first one.
        const work = task ? timeAt(task.startedAt) - offset() : NaN, runStart = runStarted != null ? runStarted - offset() : NaN;
        return {
          slot: i + 1, state: 'busy', title: task?.title ?? r?.taskTitle ?? r?.sessionTitle ?? hr.title ?? (updating && preparing ? 'Waits for the update' : PHASE[phase] ?? phase),
          code: task?.code ?? r?.taskCode ?? r?.sessionCode ?? hr.taskCode ?? undefined, phase: PHASE[phase] ?? phase, quietPhase: phase === 'running', returnKey: `slot:${h.id}:${hr.id}`,
          project: task?.projectId ? projectName().get(task.projectId) ?? task.projectId : undefined,
          color: projectTone(task?.projectId), tokens: r?.tokens != null ? m(r.tokens) : undefined,
          work: { attempts: task?.executions, attemptsFence: attemptsFence(), agent: r?.harness ?? task?.agent,
            workAt: fin(work) && !(fin(runStart) && Math.abs(work - runStart) < SAME_MOMENT) ? work : undefined, workFence: workFence() },
          started: started != null && Number.isFinite(started) ? started - offset() : undefined, now: stale() ? t - offset() : undefined,
          onOpen: target ? open(target) : undefined,
        };
      });
      // Free slots: one tile each up to IDLE_TILES, else one tile that counts them, so a 24-slot host stays one glance.
      const free = limit - slots.length;
      if (updating && free > 0) slots.push({ slot: slots.length + 1, state: 'failing', title: `${free} slot${free === 1 ? '' : 's'} take no new start`,
        cause: firstSentence(updating.detail)[0], returnKey: `slot:${h.id}:update`, onOpen: open(`/hosts/${encodeURIComponent(h.id)}`) });
      else if (free > IDLE_TILES) slots.push({ slot: slots.length + 1, state: 'idle', free });
      else for (let i = slots.length; i < limit; i++) slots.push({ slot: i + 1, state: 'idle' });
      const f = failing[0];
      if (f) {
        const i = slots.findIndex(s => s.state === 'idle');
        const tile: WorkerSlotProps = { slot: i < 0 ? slots.length + 1 : slots[i].slot, state: 'failing', title: firstSentence(f.text)[0], cause: firstSentence(f.text)[1] || undefined,
          work: { attempts: f.n, lastAt: f.latest - offset(), lastLabel: 'Latest failed start' }, returnKey: `slot:${h.id}:failure:${f.cause}`,
          onOpen: open(`/hosts/${encodeURIComponent(h.id)}`) };
        if (i < 0) slots.push(tile);
        else if ((slots[i].free ?? 1) > 1) slots.splice(i, 1, tile, { ...slots[i], slot: slots[i].slot + 1, free: slots[i].free! - 1 });
        else slots[i] = tile;
      }
      const facts = h.platform ?? undefined;
      // A route a run or a test has not proven again keeps the tile from reading as good, also after its failures age out.
      const badRoutes = (routesOp.data?.routes ?? []).filter(r => r.host === h.id && r.state !== 'healthy').toSorted((a, b) => Number(b.state === 'down') - Number(a.state === 'down'));
      const routeLine = badRoutes.length ? `${routeTrouble(badRoutes[0], routeNames())}${badRoutes.length > 1 ? ` (+${badRoutes.length - 1} more)` : ''}` : null;
      const label = hostLabel(h);
      const trouble = offline ? `${label} is offline` : hostProblem ? `${label}: ${hostProblem}` : f ? `${label}: ${f.text}${f.n > 1 ? ` ×${f.n}` : ''}` : routeLine ? `${label}: ${routeLine}` : refusal ? `${label} refuses starts` : null;
      const still = busy > 0 ? `${busy} run${busy === 1 ? '' : 's'} still working.` : 'The host is online with no runs now.';
      const at = (t: number) => clock(t - offset()).slice(0, 5);
      const problemLine = hostProblem ?? (f ? `${f.n > 1 ? `${f.n} failed starts since ${at(f.since)}` : `Failed start at ${at(f.since)}`}: ${f.text.replace(/\.?$/, '.')} ${still}`
        : routeLine ?? undefined);
      // What fails (the refusal) and what still works (runs on the host, else its polls): shown with any other problem of the host.
      const refusalLine = refusal ? `Refuses starts${refusal.detail ? ` · ${refusal.detail}` : ''} · ${busy > 0 ? `${busy} run${busy === 1 ? '' : 's'} continue` : h.pollError ? 'no run on it' : 'host still polls'}` : undefined;
      return {
        id: h.id, host: h, busy, slots: limit, trouble, refusesOnly: !offline && !hostProblem && !f && !routeLine && !!refusal,
        props: {
          name: label, // Unreadable route health proves nothing: such a host is not shown as good.
          state: (h.lastSeenAt == null ? 'unknown' : offline ? 'offline' : trouble ? 'problem' : routesOp.error ? 'unknown' : 'normal') as HostBandProps['state'], facts,
          problem: [problemLine, refusalLine].filter(Boolean).join(' · ') || undefined, slots, seen: h.lastSeenAt ? h.lastSeenAt - offset() : undefined,
          // A red band leads to System, where the host's problem row names its cause and fix (J5); a healthy one opens the host.
          onOpen: props.wall ? undefined : (event: MouseEvent) => go(trouble ? '/system' : `/hosts/${encodeURIComponent(h.id)}`, {
            retainSource: true, opener: event.currentTarget instanceof HTMLElement ? event.currentTarget : undefined,
          }),
        },
      };
    // Hosts with a problem first, then by busy slots (pages/live.md, Layout 3).
    }).toSorted((a, b) => Number(!!b.trouble) - Number(!!a.trouble) || b.busy - a.busy || hostLabel(a.host).localeCompare(hostLabel(b.host)) || a.id.localeCompare(b.id));
  });

  // The status pill: every host trouble and every failure off a host; the red pill names the first in words.
  const trouble = createMemo(() => [...bands().filter(b => b.trouble && !b.refusesOnly).map(b => ({ text: b.trouble!, host: b.id as string | null })),
    ...problems().filter(p => !p.host).map(p => ({ text: p.text + (p.n > 1 ? ` ×${p.n}` : ''), host: null }))]);
  const pill = createMemo(() => {
    if (!hostsOp.data) return { state: 'connecting' as const };
    if (stale() || hostsOp.error || hostsOp.restored) return { state: 'stale' as const, at: hostsOp.data.serverNow - offset() };
    // Red only for trouble (OR-56): refused starts and host trouble. The red pill names the first cause without a count;
    // the line under it counts stalled tasks and hosts with trouble (pages/live.md).
    // Trouble groups (danger tone, start causes first) make the pill red; work waiting on a person or a prerequisite stays amber.
    const item = (g: StallGroup) => ({ text: g.cause.text, host: null as string | null, tasks: g.rows.length });
    const start = stallsConfirmed() ? [...startGroups().filter(g => g.cause.tone === 'danger'), ...otherGroups().filter(g => g.cause.tone === 'danger')].map(item) : [];
    const other = stallsConfirmed() ? [...startGroups().filter(g => g.cause.tone !== 'danger'), ...otherGroups().filter(g => g.cause.tone !== 'danger')].map(item) : [];
    // A host that refuses starts is its own item until a confirmed start stall names the same cause.
    const refusing = stallsConfirmed() && startGroups().some(g => g.cause.key === 'start_refused') ? [] : bands().filter(b => b.refusesOnly).map(b => ({ text: b.trouble!, host: b.id as string | null }));
    const t = [...start, ...trouble(), ...refusing];
    const hosts = bands().filter(b => b.trouble && !b.refusesOnly).length + refusing.length;
    if (t.length) return { state: 'problem' as const, text: t[0].text, hosts, host: t[0].host, stalls: start.length > 0 };
    // Green only when the current stalls were read and none is stalled; unread or failed is never green.
    // A failed stall read, or one kept while offline, is not confirmed: amber, with the last count when there is one. (The
    // store's `stale` is set for the moment between a change touching the read and its reread; it is not used here, so the
    // pill does not blink amber on every change.)
    const n = stallByTask().size;
    if (stalls.error || (stalls.data && (stalls.state === 'offline' || stalls.state === 'signed-out'))) return { state: 'stalled' as const, text: n ? `${n} ${n === 1 ? 'task' : 'tasks'} stalled, not confirmed` : 'Stalled tasks not confirmed' };
    if (!stalls.data || stalls.restored) return { state: 'connecting' as const };
    if (bands().some(b => b.host.lastSeenAt == null)) return { state: 'unknown' as const, text: 'Host status unconfirmed' };
    return other.length ? { state: 'stalled' as const, text: `${other[0].text} ×${other[0].tasks}` + (other.length > 1 ? ` · ${other.length - 1} more` : '') } : { state: 'working' as const, text: props.wall ? undefined : 'Operational' };
  });
  // The line under the red pill: each confirmed stalled task and each host with trouble counted once. A failed stall read is
  // named, never hidden behind a host problem.
  const stallText = () => stallsConfirmed() ? stalledCount()
    ? `${stalledCount()} stalled ${stalledCount() === 1 ? 'task' : 'tasks'}` : ''
    : stalls.error || stalls.data ? 'Stalled tasks not confirmed' : '';
  const hostTroubleText = () => {
    const n = pill().hosts ?? 0;
    return n ? `${n} ${n === 1 ? 'host' : 'hosts'} with trouble` : '';
  };
  const openStalls = () => {
    const target = view.querySelector<HTMLElement>('.iwnew .causeband button')
      ?? view.querySelector<HTMLElement>('section[aria-label="In work"] .live-stall-error button')
      ?? view.querySelector<HTMLElement>('section[aria-label="In work"] .live-open');
    const section = view.querySelector<HTMLElement>('section[aria-label="In work"]');
    section?.scrollIntoView({ block: 'start' });
    target?.focus({ preventScroll: true });
  };

  // Figures (pages/live.md, Layout 2).
  const today = createMemo(() => (runnersOp.data?.spend ?? []).filter(s => s.period === 'today'));
  const month = createMemo(() => (runnersOp.data?.spend ?? []).filter(s => s.period === 'month'));
  const kindRuns = (k: string) => sum(today().filter(s => s.kind === k).map(s => s.runs));
  const tokensOf = (rows: typeof today extends () => infer R ? R : never) => rows.some(s => s.tokens != null) ? sum(rows.map(s => s.tokens ?? 0)) : null;
  const done = createMemo(() => {
    const from = startOfDay(now() - offset());
    return (liveTasks.data?.completed ?? []).filter(x => ms(x.stateAt) >= from);
  });
  // Starts on hosts (agent runs and host jobs), not tool calls: a provider refusing a call is not a failed start, and
  // neither is a readiness check that reported a gap.
  const failedStarts = createMemo(() => runs().filter(r => failedWork(r) && !!r.hostId && (r.startedAt ?? r.endedAt ?? 0) > now() - 6 * HOUR));
  // A figure that cannot be known says why, never 0 or "?": the run read failed or is loading, or a price is missing.
  const runsGone = () => runnersOp.data ? undefined : runnersOp.error ? 'Run data could not be read. Retrying.' : 'Loading run data…';
  // executions_runners sends the newest 500 runs (tool calls apart): the 6 h count is whole only when they reach back past 6 h.
  const failedCapped = createMemo(() => {
    const own = runs().filter(r => r.kind !== 'tool_run');
    return own.length >= 500 && !own.some(r => (r.startedAt ?? r.endedAt ?? Infinity) <= now() - 6 * HOUR);
  });
  const unpriced = createMemo(() => sum(today().flatMap(s => (s.cost ?? []).filter(c => c.basis === 'unavailable').map(c => c.usages ?? 0))));
  // A value kept after a failed refresh, or restored from the stored copy before the first fresh read, is shown stale.
  const kept = (r: { data: unknown; error: string | null; restored: boolean }) => !!r.data && (!!r.error || r.restored);
  // A cost figure's `usages` counts priced uses (a run's model usage, a tool call), not runs.
  const unpricedText = () => `${unpriced()} ${unpriced() === 1 ? 'use' : 'uses'}`;
  const figures = createMemo<Array<{
    key: keyof typeof figureSeries; label: string; value: Measured; stale: boolean;
    of?: number; description?: string; sub?: string; alert?: boolean; kind?: 'money';
  }>>(() => {
    const b = bands();
    const busy = sum(b.map(x => x.busy)), slots = sum(b.map(x => x.slots));
    const lead = median(done().flatMap(x => { const a = timeOf(x.createdAt), b = timeOf(x.stateAt); return a != null && b != null ? [b - a] : []; }));
    const hostJobs = kindRuns('host_job'), toolCalls = kindRuns('tool_run');
    const tokToday = tokensOf(today()), tokMonth = tokensOf(month());
    const none: SpendPair = { billedUsd: 0, subscriptionUsd: 0 };
    const spentToday = spendOf(today().flatMap(s => s.cost)) ?? none, spentMonth = spendOf(month().flatMap(s => s.cost)) ?? none;
    const nothingPriced = spentToday.billedUsd === 0 && spentToday.subscriptionUsd === 0 && unpriced() > 0;
    const billed = (pair: SpendPair, partial: boolean) =>
      `Billed ${partial ? '≥' : ''}${money(pair.billedUsd).text} · Subscription ${partial ? '≥' : '≈'}${money(pair.subscriptionUsd).text}`;
    const coverage = unpriced() > 0 ? `No price for ${unpricedText()}` : undefined;
    const billedUnavailable = runsGone() ?? (nothingPriced ? coverage : undefined);
    const billedDescription = billedUnavailable
      ? `Billed unavailable · ${billedUnavailable} · UTC`
      : [billed(spentToday, unpriced() > 0), 'UTC', coverage, `Month: ${billed(spentMonth, !!spentMonth.partial)}`].filter(Boolean).join(' · ');
    const fs = failedStarts(), cause = problems().find(p => p.host);
    return [
      { key: 'working', stale: kept(hostsOp), label: 'Agents working', value: hostsOp.data ? m(busy) : m(null, { reason: hostsOp.error ? 'Hosts could not be read. Retrying.' : 'Loading hosts…' }), of: hostsOp.data ? slots || undefined : undefined, sub: `of ${slots} slots` },
      { key: 'runs', stale: kept(runnersOp), label: 'Agent runs today', value: runsGone() ? m(null, { reason: runsGone() }) : m(kindRuns('agent_run') + kindRuns('child_agent')), sub: [hostJobs ? `+${hostJobs} host jobs` : '', toolCalls ? `${toolCalls} tool calls` : '', 'UTC day'].filter(Boolean).join(' · ') },
      { key: 'done', stale: kept(liveTasks), label: 'Tasks done today', value: liveTasks.data ? m(done().length) : m(null, { reason: liveTasks.error ? 'Done tasks could not be read.' : 'Loading done tasks…' }), sub: [lead != null ? `lead time P50 ${duration(lead / 1000).text}` : '', 'local day'].filter(Boolean).join(' · ') },
      { key: 'tokens', stale: kept(runnersOp), label: 'Tokens today', value: runsGone() ? m(null, { reason: runsGone() }) : tokToday != null && !(tokToday === 0 && kindRuns('agent_run') + kindRuns('child_agent') > 0) ? m(tokToday) : m(null, { reason: 'No token counts reported yet' }), sub: [tokMonth ? `month ${count(tokMonth).text}` : '', 'UTC day'].filter(Boolean).join(' · ') },
      { key: 'spend', stale: kept(runnersOp), label: 'Billed today', description: billedDescription,
        value: billedUnavailable ? m(null, { reason: billedUnavailable }) : m(spentToday.billedUsd, unpriced() > 0 ? { currency: 'USD', partial: 'at least' } : { currency: 'USD' }),
        kind: 'money' as const },
      { key: 'failed', stale: kept(runnersOp), label: 'Failed starts 6h', value: runsGone() ? m(null, { reason: runsGone() }) : m(fs.length, failedCapped() ? { partial: 'at least' } : {}), alert: !!cause, sub: cause?.text },
    ];
  });

  // Side column.
  const relatedCurrentTask = () => relatedTask() ? [...taskById().values()].find(item => item.code === relatedTask()) : undefined;
  const openCountsByProject = createMemo(() => countLiveProjectTasks(openList()));
  const projectRows = createMemo(() => {
    const d = done(), counts = openCountsByProject();
    const groups = liveTasks.data?.groups ?? [];
    const rows = groups.map(g => {
      const id = g.key === '~' ? null : g.key;
      const doneHere = d.filter(x => (x.projectId ?? null) === id);
      const openCounts = counts.get(id) ?? { running: 0, open: 0, queued: 0, held: 0 };
      return { id, name: id ? projectName().get(id) ?? g.label ?? id : 'Outside projects', ...openCounts, done: doneHere.length, doneHere };
    });
    // Projects with only work done today have no open-task group.
    for (const id of new Set(d.map(x => x.projectId ?? null))) {
      if (rows.some(r => r.id === id)) continue;
      const doneHere = d.filter(x => (x.projectId ?? null) === id);
      rows.push({ id, name: id ? projectName().get(id) ?? id : 'Outside projects', running: 0, open: 0, queued: 0, held: 0, done: doneHere.length, doneHere });
    }
    return rows.filter(r => r.running + r.open + r.queued + r.done > 0).toSorted((a, b) => b.running - a.running || b.open - a.open || b.queued - a.queued || a.name.localeCompare(b.name));
  });
  const [deliveryOpen, setDeliveryOpen] = createSignal([...expanded].find(key => key.startsWith('delivery:')));
  const delivery = createMemo(() => (deliveryOp.data?.items ?? [])
    .filter(i => IN_FLIGHT.has(i.stage) || i.stage === 'pr_open' || i.stage === 'pr_failed' || i.stage === 'mq_failed')
    .toSorted((a, b) => Number(b.stage.endsWith('failed')) - Number(a.stage.endsWith('failed')) || ms(a.since) - ms(b.since)));
  const outsideDelivery = useOp('delivery_status', () => !props.wall && prefsRead.value && hasFocus()
    ? scopeIds(false) : null, { every: 60_000, revalidate: true });
  const scopedChanges = () => new Set((deliveryOp.data?.items ?? []).map(item => `${item.repo}#${item.number}`));
  const outsideChanges = () => outsideDelivery.state === 'current' && !outsideDelivery.awaitingReply &&
    !outsideDelivery.error && !outsideDelivery.stale && !outsideDelivery.data?.error && hasFocus()
    ? outsideDelivery.data?.items.filter(item => outsideFocus(item.projectId) &&
      !scopedChanges().has(`${item.repo}#${item.number}`)) : undefined;
  const deliveryKnown = () => !!deliveryOp.data && deliveryOp.data.source !== 'none' && !deliveryOp.data.error && !deliveryOp.error && !kept(deliveryOp) && !deliveryOp.stale;
  const staleDeliveryReason = (item: DeliveryItem) => {
    if (item.parkedTaskState === 'failed') return 'Task failed';
    if (item.parkedTaskState === 'cancelled') return 'Task cancelled';
    if (item.stage !== 'pr_failed' && item.stage !== 'mq_failed') return;
    const since = timeOf(item.stoppedCiSince ?? item.since);
    if (since != null && now() - since > 7 * DAY) {
      return item.stoppedCiSince ? 'CI stopped · >7d' : 'Failed · >7d';
    }
  };
  const deliveryGroups = (items: readonly DeliveryItem[]) => {
    const groups = { active: [] as DeliveryItem[], open: [] as DeliveryItem[], stale: [] as DeliveryItem[] };
    for (const item of items) {
      groups[staleDeliveryReason(item) ? 'stale' : item.stage === 'pr_open' ? 'open' : 'active'].push(item);
    }
    return groups;
  };
  const deliveryInScope = createMemo(() => deliveryGroups(delivery()));
  const deliveryOutside = createMemo(() => {
    const items = outsideChanges();
    return items && deliveryGroups(items);
  });
  const activeDelivery = () => deliveryInScope().active;
  const openDelivery = () => deliveryInScope().open;
  const staleDelivery = () => deliveryInScope().stale;
  const outsideOpen = () => deliveryOutside()?.open.length;
  const outsideStale = () => deliveryOutside()?.stale.length;
  const deliveryRows = (rows: () => readonly DeliveryItem[], quiet = false) => (
    <ul class="live-list">
    <For each={rows()} keyed={d => `${d.repo}#${d.number}`}>{d => {
      const key = () => `delivery:${d().repo}#${d().number}`;
      const opened = () => !props.wall && deliveryOpen() === key();
      const path = () => `/delivery/${encodeURIComponent(`${d().repo.replace('/', '~')}~${d().number}`)}`;
      const stopped = () => d().stage === 'pr_failed' && d().provider === 'gitlab';
      const since = () => quiet && staleDeliveryReason(d()) === 'CI stopped · >7d' ? d().stoppedCiSince : d().since;
      const started = () => timeOf(since());
      const age = () => started() === null ? '–' : duration(Math.max(0, now() - started()!) / 1000).text;
      return <LiveRow kind="delivery" expanded={props.wall ? undefined : opened()} stageInFacts
        returnKey={key()} tone={quiet ? 'neutral' : (states.delivery[d().stage]?.tone ?? 'neutral') as Tone}
        code={`${d().repo.split('/').at(-1)} ${d().provider === 'gitlab' ? '!' : '#'}${d().number}`}
        title={d().title} stage={STAGE[d().stage] ?? 'pr_open'} trouble={!quiet && d().stage.endsWith('failed')}
        stale={stale() || kept(deliveryOp)}
        onOpen={props.wall ? undefined : () => {
          const previous = deliveryOpen();
          if (previous) rememberExpanded(previous, false);
          const next = previous === key() ? undefined : key();
          if (next) rememberExpanded(next, true);
          setDeliveryOpen(next);
        }}
        facts={<span class="dp-stage">
          <span>{quiet ? staleDeliveryReason(d()) : stopped() ? 'CI stopped' : states.delivery[d().stage]?.label ?? d().stage}</span>
          <b class="mono">{age()}</b>
        </span>}
        details={<Show when={opened() && !stale() && !kept(deliveryOp)}>
          <div class="dp-details">
            <Show when={stopped()}><span>Pipeline failed or was canceled</span></Show>
            <Show when={d().branch || d().baseBranch}>
              <span class="mono">{d().branch && d().baseBranch ? `${d().branch} → ${d().baseBranch}`
                : d().branch ? `From ${d().branch}` : `To ${d().baseBranch}`}</span>
            </Show>
            <Show when={started() !== null}>
              <time datetime={since()}>{new Date(started()!).toISOString().slice(0, 16).replace('T', ' ')} UTC</time>
            </Show>
            <div class="dp-links">
              <Button kind="quiet" label="Open delivery" returnKey={`${key()}:open`} onClick={event =>
                go(path(), { retainSource: true, opener: event.currentTarget instanceof HTMLElement ? event.currentTarget : undefined })} />
              <Show when={/^https:\/\//.test(d().url)}>
                <a href={d().url} target="_blank" rel="noopener noreferrer">Open {d().provider === 'gitlab' ? 'GitLab' : 'GitHub'}</a>
              </Show>
            </div>
          </div>
        </Show>} />;
    }}</For>
  </ul>
  );
  const work = createMemo(() => {
    const delivering = new Set(delivery().filter(i => IN_FLIGHT.has(i.stage)).map(i => i.taskId));
    const ordinary = openList().filter(t => t.waitReason !== 'awaiting result' || isLiveTaskActive(t)
      || delivering.has(t.id) || (t.stage && IN_FLIGHT.has(t.stage)))
      .toSorted((a, b) => Number(isLiveTaskActive(b)) - Number(isLiveTaskActive(a))
        || (WORK_ORDER[a.state] ?? 3) - (WORK_ORDER[b.state] ?? 3)
        || (timeAt(a.startedAt) || Infinity) - (timeAt(b.startedAt) || Infinity) || a.title.localeCompare(b.title));
    return ordinary.filter(t => !stallByTask().has(t.id)).map(task => ({ id: task.id, code: task.code, title: task.title, task }));
  });
  const ci = createMemo(() => {
    const d = ciOp.data;
    if (!d) return [];
    const rows: { key: string; name: string; fact: string; trouble: boolean; kind: 'Hosted' | 'Self-hosted'; activity?: 'Busy' | 'Idle' }[] = d.minutesToday.filter(x => x.hosted).map(x => {
      const running = d.jobs.filter(j => j.hosted && j.runner === x.runner && j.status === 'in_progress').length;
      return { key: 'h:' + x.runner, kind: 'Hosted', name: x.runner, fact: running ? `${running} running · ${Math.round(x.minutes)} min today` : `${x.jobs} jobs · ${Math.round(x.minutes)} min today`, trouble: false };
    });
    for (const r of d.runners ?? []) rows.push({key: 's:' + r.name, kind: 'Self-hosted', name: r.name, fact: r.status, activity: r.status === 'online' ? (r.busy ? 'Busy' : 'Idle') : undefined, trouble: r.status !== 'online'});
    return rows;
  });
  const routeUnknown = () => stale() || !!routesOp.error || kept(routesOp) || !routesOp.data?.routes.length;
  const routeFailures = () => routesOp.data?.routes.filter(r => r.state !== 'healthy').length ?? 0;
  const routeIssues = () => routeUnknown() || routeFailures() > 0;
  const routeSummary = () => {
    const rows = routesOp.data?.routes;
    if (routeUnknown() || !rows) return 'Unconfirmed';
    if (routeFailures()) return `${routeFailures()} need attention`;
    return `${rows.filter(r => r.provenBy === 'run').length} / ${rows.length} confirmed by run`;
  };
  const ciUnconfirmed = () => stale() || !!ciOp.error || kept(ciOp) || !ciOp.data;
  const ciUnknown = () => ciUnconfirmed() || !ciOp.data?.runners;
  const offlineCI = () => ci().filter(r => r.trouble).length;
  const waitingCI = () => ciOp.data?.jobs.filter(j => j.status === 'queued').length ?? 0;
  const failedCI = () => ciOp.data?.failedJobs?.length ?? 0;
  const ciIssues = () => ciUnknown() || !!offlineCI() || !!waitingCI() ||
    !!ciOp.data?.problems.length || !!failedCI() || !!ciOp.data?.runsUncounted;
  const checksLabel = () => {
    if (checksOpen()) return 'CI & where agents can work';
    const problems = ciOp.data?.problems.length ?? 0;
    const ci = ciUnconfirmed() ? 'CI unconfirmed' : [
      failedCI() ? `${failedCI()} failed` : '',
      waitingCI() ? `${waitingCI()} queued` : '',
      offlineCI() ? `${offlineCI()} offline` : '',
      problems ? `${problems} ${problems === 1 ? 'problem' : 'problems'}` : '',
      ciOp.data?.runsUncounted ? `${ciOp.data.runsUncounted} uncounted` : '',
      ciUnknown() ? 'runners unconfirmed' : '',
    ].filter(Boolean).join(' · ');
    const routes = routeUnknown() ? 'Routes unconfirmed' : routeFailures() ? `${routeFailures()} routes need attention` : '';
    return [ci && (ciUnconfirmed() ? ci : `CI · ${ci}`), routes].filter(Boolean).join(' · ') || 'CI & where agents can work';
  };
  const [testReportJob, setTestReportJob] = createSignal<number>();
  const failedCiMatrix = createMemo(() => {
    const jobs = ciOp.data?.failedJobs ?? [];
    const cols = [...new Set(jobs.map(j => j.name))].sort();
    const byRun = new Map<number, { runId: number; at: number; jobs: Set<string>; items: typeof jobs }>();
    for (const j of jobs) {
      const at = j.endedAt ?? j.startedAt ?? j.createdAt ?? 0;
      const entry = byRun.get(j.runId) ?? { runId: j.runId, at, jobs: new Set<string>(), items: [] };
      entry.at = Math.max(entry.at, at);
      entry.jobs.add(j.name);
      entry.items.push(j);
      byRun.set(j.runId, entry);
    }
    const rows = [...byRun.values()].toSorted((a, b) => b.at - a.at);
    return { cols, rows, total: jobs.length };
  });
  const deliveryStarts = createMemo(() => {
    const chart = figureSeries.runs.data;
    if (!chart || chart.toMs !== chartEnd() || chart.points.length !== chartHours()) return undefined;
    return chart.points.map(pt => pt.observation.value ?? null);
  });
  const openPrFlows = createMemo(() => {
    const repo = displayedHistory()?.data.repo;
    if (!repo) return [];
    return delivery().filter(item => item.repo === repo).flatMap(item => {
      const openedMs = timeOf(item.opened ?? item.since);
      if (openedMs == null) return [];
      const task = item.taskId ? taskById().get(item.taskId) : undefined;
      return [{
        number: item.number,
        openedMs,
        taskCode: task?.code ?? undefined,
        stage: item.stage,
        sinceMs: timeOf(item.since) ?? undefined,
      }];
    });
  });
  const ciSummary = () => {
    const data = ciOp.data;
    if (ciUnknown() || !data?.runners) return 'Unconfirmed';
    const online = data.runners.filter(r => r.status === 'online');
    return [
      offlineCI() ? `${offlineCI()} offline` : '',
      waitingCI() ? `${waitingCI()} queued` : '',
      data.problems.length ? `${data.problems.length} problems` : '',
      `Self-hosted ${online.filter(r => r.busy).length} / ${online.length} busy`,
      `Hosted ${data.jobs.filter(j => j.hosted && j.status === 'in_progress').length} active`,
    ].filter(Boolean).join(' · ');
  };
  const routeSummaryShort = () => {
    const rows = routesOp.data?.routes;
    if (routeUnknown() || !rows) return 'Unconfirmed';
    if (routeFailures()) return `${routeFailures()} need attention`;
    return `${rows.filter(r => r.provenBy === 'run').length} / ${rows.length} confirmed`;
  };
  const projectTile = (id: string | null) => {
    const project = projectsOp.data?.projects.find(item => item.id === id);
    return typeof project?.code === 'string' ? <ProjectTile code={project.code}
      color={typeof project.color === 'string' ? project.color : typeof project.autoColor === 'string' ? project.autoColor : undefined}
      pattern={typeof project.pattern === 'string' ? project.pattern : undefined} /> : undefined;
  };
  const recent = useOp('history_view', () => {
    if (!prefsRead.value) return null;
    const { projectIds, excludeProjectIds } = scopeIds();
    return {
      section: 'work',
      ...(props.wall ? { fold: true, excludeVerbs: ['started', 'wrote', 'placed'], limit: FEED }
        : { eventTime: true, inspect: true, limit: 20 }),
      ...(projectIds?.length ? { projectIds } : {}),
      ...(excludeProjectIds?.length ? { excludeProjectIds } : {}),
    };
  }, { revalidate: true });
  const feedScope = () => access.value.state === 'open' && !readAccessLost(recent.status)
    ? JSON.stringify([access.value.generation, scopeIds()]) : undefined;
  const events = () => feedScope() ? recent.data?.entries ?? [] : [];
  // Feeds are previews of their latest FEED rows, no toggle (OR-30, OR-65): the heading opens the full list where one exists.
  const feed = <T,>(xs: readonly T[]) => xs.slice(0, FEED);
  const head = (label: string, n: number | undefined, to?: string): JSX.Element => (
    <h2 class="live-h">
      <Show when={to && !props.wall} fallback={<>{label} <span class="mono">{n}</span></>}>
        <a class="live-open" href={to} onClick={e => { if (!e.metaKey && !e.ctrlKey) { e.preventDefault(); go(to!); } }}>{label} <span class="mono">{n}</span><Icon name="chevron-right" /></a>
      </Show>
    </h2>
  );

  const focus = createMemo(() => {
    const f = prefs.value.focus.filter(p => !prefs.value.ignored.includes(p));
    return f.length ? f.slice(0, 2).map(p => projectName().get(p) ?? p).join(', ') + (f.length > 2 ? ` +${f.length - 2}` : '') : 'all projects';
  });
  const wallClock = createMemo(() => clock(now() - offset()).slice(0, 5));
  const returnMarkHost = returning?.focus?.startsWith('host-mark:')
    ? decodeURIComponent(returning.focus.split(':')[1]) : undefined;
  const returnReads = [indices, hostsOp, runnersOp, liveTasks, projectsOp, deliveryOp, ciOp, recent, stalls, checks];
  createEffect(() => returning && !props.wall && !stallReturn ?
    [liveTasks.state, returnMarkHost && [prefsRead.value, selectedHost(), hostActivity(), activityRead.error], ...returnReads.flatMap(read => [read.data, read.error, read.restored])] : null, reads => {
    if (!reads || liveTasks.state === 'updating' && !liveTasks.error || !restoring || !returning || !(hostsOp.data || hostsOp.error) || !(indices.data || indices.error)) return;
    // Late reads can add the opener or extend the scroll range after the charts render.
    const frame = requestAnimationFrame(() => {
      if (!restoring) return;
      const scroller = view.closest('.shell-main');
      const key = returning.focus;
      if (returnMarkHost && (!prefsRead.value || selectedHost() === returnMarkHost &&
        hostsOp.data?.hosts.some(host => host.id === returnMarkHost) && !hostActivity() && !activityRead.error)) return;
      const opener = key ? (LIVE_FOCUS.includes(key)
        ? view.querySelector<HTMLElement>(key)
        : [...view.querySelectorAll<HTMLElement>('a[href], [data-live-return], [data-return-key]')].find(node => returnKeyOf(node) === key))
        : null;
      let scroll = returning.scroll;
      let rowScroll: (() => number) | undefined;
      // Restore the saved scroll independently of focus on a Run history mark.
      if (!returnMarkHost && scroller && opener && returnKeyOf(opener)) {
        const position = () => opener.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
        const rowTop = returning.rowTop ?? scroller.scrollTop + position() - returning.scroll;
        rowScroll = () => {
          const maxTop = scroller.clientHeight - opener.getBoundingClientRect().height;
          const visibleTop = Math.max(0, Math.min(rowTop, maxTop));
          return Math.max(0, scroller.scrollTop + position() - visibleTop);
        };
        scroll = rowScroll();
      }
      const fallback = !opener && returnMarkHost && hostActivity()
        ? view.querySelector<HTMLElement>(`[data-live-return="${CSS.escape(`host:${returnMarkHost}`)}"]`) : null;
      const canRestore = (!key || !!opener || !!fallback) && (!scroller || scroller.scrollHeight - scroller.clientHeight >= scroll);
      const settled = returnReads.every(read => read === checks && !canShowChecks() || !!(read.error || (read.data && !read.restored)));
      if (!canRestore && !settled) return;
      restoring = false;
      if (scroller) scroller.scrollTop = scroll;
      if (opener || fallback) (opener ?? fallback)?.focus({preventScroll: true});
      else if (key?.startsWith('/tasks/')) {
        const inWork = view.querySelector<HTMLElement>('.live-main .live-open');
        inWork?.scrollIntoView({block: 'nearest'});
        inWork?.focus({preventScroll: true});
      }
      if (rowScroll && scroller && opener && document.activeElement === opener) {
        // On mobile, the main column can grow above In work after the row receives focus.
        const restoreRowScroll = rowScroll;
        const layout = new ResizeObserver(() => {
          if (document.activeElement === opener) scroller.scrollTop = restoreRowScroll();
          else cancelRestore();
        });
        layout.observe(view);
        layout.observe(scroller);
        layout.observe(opener);
        const main = view.querySelector('.live-main');
        if (main) layout.observe(main);
        const input = new AbortController();
        scroller.addEventListener('pointerdown', cancelRestore, { signal: input.signal, capture: true });
        scroller.addEventListener('wheel', cancelRestore, { signal: input.signal, capture: true, passive: true });
        releaseRow = () => { layout.disconnect(); input.abort(); };
      }
    });
    return () => cancelAnimationFrame(frame);
  });
  // A stalled task: a short row with its attempts and age; its cause is the heading above it (pages/live.md).
  const stallRow = (stall: () => WorkStallRow) => {
    const key = () => stall().code ?? stall().taskId;
    const task = () => taskById().get(stall().taskId);
    // Read per row and reactively: the row's own typed cause says whether its start stalled.
    const start = () => isStartStall(stall());
    return <LiveRow kind="task" related={!!relatedTask() && stall().code === relatedTask()} state={start() ? 'waiting' : taskDot(task()).state} stateLabel={start() ? 'Start stalled' : taskDot(task()).stateLabel}
      code={stall().code ?? undefined} title={stall().title}
      workStatus={liveWorkStatus(task()?.runBudgetRuns, runWorkText(task()?.runWork, now()))}
      stale={stale() || kept(liveTasks)} returnKey={!stall().code ? undefined : `/tasks/${encodeURIComponent(stall().code!)}`}
      stallReturnKey={props.wall ? undefined : 'row:' + key()}
      onOpen={props.wall ? undefined : opener => openStallRow(key(), opener, recovery.scope())}
      facts={<WorkFacts attempts={task()?.executions} attemptsFence={attemptsFence()}
        time={<LiveStallAge compact since={stall().since - offset()} />} />} />;
  };
  /** One heading per cause: the existing list subheading in the cause's tone, the cause once with ×N (OR-58), its newest age,
   * the server's main reasons beside it, the per-host refusals in a disclosure, then one short row per task. */
  const stallGroup = (group: () => StallGroup) => {
    const id = () => 'stall:' + group().cause.key;
    return <div class="stall-group" data-tone={group().cause.tone}>
      <h3 class="live-h stall-cause">
        <LiveStallReason reason={group().cause.text} tone={group().cause.tone} />
        <span class="mono stall-n" aria-label={`${group().rows.length} ${group().rows.length === 1 ? 'task' : 'tasks'}`}>×{group().rows.length}</span>
        <span class="stall-newest"><span class="sr-only">Newest </span><AgeChip t={Math.max(...group().rows.map(r => r.since)) - offset()} /></span>
      </h3>
      {/* The server's main reason stays beside the cause (quota reset time, a gate), passive text in every mode. */}
      <Show when={group().reasons.length}><p class="stall-reasons">{group().reasons.join(' · ')}</p></Show>
      <Show when={group().refusals.length && props.wall}>
        <p class="stall-details-sum">Host refusals: {group().refusals.join(' · ')}</p>
      </Show>
      <Show when={group().refusals.length && !props.wall}>
        <Disclosure summary={<span class="stall-details-sum">Host refusals · {group().refusals.length}</span>}
          open={expanded.has(id())} onToggle={next => rememberExpanded(id(), next)}>
          <ul class="stall-refusals"><For each={group().refusals}>{line => <li>{line}</li>}</For></ul>
        </Disclosure>
      </Show>
      <ul class="live-list"><For each={group().rows} keyed={r => r.taskId}>{row => stallRow(row)}</For></ul>
    </div>;
  };

  const figureNames: Record<keyof typeof figureSeries, string> = {working: 'Agents', runs: 'Runs', done: 'Done · local', tokens: 'Tokens', spend: 'Billed', failed: 'Failed · 6h'};
  const figuresBlock = () => (
    <section class="live-figures" aria-label="Figures">
      <div class="live-figure-readout" data-active={hourReadout() ? '' : undefined}>
        <Show when={hourReadout()} keyed>{reading => <><strong>{reading.label}</strong><span>{reading.text}</span></>}</Show>
      </div>
      <For each={figures()} keyed={f => f.key}>{f => {
        const key = () => f().key;
        const read = () => figureSeries[key()];
        const chart = () => read().data;
        const samples = createMemo(() => chart()?.toMs === chartEnd() && chart()?.points.length === chartHours()
          ? chart()!.points.map(({ observation }) => ({
              value: pointValue(key(), observation), partial: observation.coverage === 'partial',
              reason: [observation.reason, observation.outside ? `${observation.outside} outside Focus` : undefined].filter(Boolean).join(' · '),
            }))
          : undefined);
        const working = () => key() === 'working';
        const historyName = () => working() ? 'Distinct runs working per hour' : f().label;
        const label = () => `${historyName()}, ${chartHours() === 24 ? '24 hours' : '7 days'} UTC`;
        const scale = createMemo(() => {
          const metric = key();
          if (metric === 'tokens' || metric === 'spend') return undefined;
          if (metric !== 'working') return liveBarScales[metric];
          const positive = (samples() ?? []).map(sample => sample.value ?? 0).filter(value => value > 0).sort((a, b) => a - b);
          const peak = positive.at(-1) ?? 1;
          // Keep the ordinary hours readable while fitting the busiest hour in the same plot.
          return [positive[Math.floor(positive.length / 2)] ?? peak, peak] as const;
        });
        const scoped = () => restricted() && key() !== 'done';
        const figure = () => scoped() ? scopedFigure(key()) : f().value;
        const name = () => scoped() && key() === 'working' ? 'Runs working this hour'
          : scoped() && key() === 'failed' ? 'Agent failures in the last six complete hours' : f().label;
        const description = () => !scoped() ? f().description : key() === 'spend'
          ? figure().value == null ? figure().reason : `Billed ${money(figure().value!).text} · UTC`
          : undefined;
        return <FigureTile label={name()} shortLabel={figureNames[key()]} value={figure()} kind={f().kind ?? 'count'}
          of={scoped() ? undefined : f().of} focusValue={!props.wall && key() === 'spend'} valueDescription={description()}
          sub={scoped() ? undefined : f().sub} trend={[]} trendLabel={label()}
          history={<LiveHourlyBars label={label()} cursor={hourCursor} samples={samples()}
            scale={scale()} describeScale={working()}
            format={value => key() === 'spend' ? money(value).text : working() ? `${value} distinct runs` : count(value).text}
            onPin={(hour, anchor) => pinSeries(chart(), working() ? historyName() : name(), hour, anchor)} />}
          alert={!scoped() && f().alert} stale={stale() || (!scoped() && f().stale) || kept(read())} />;
      }}</For>
    </section>
  );

  const signalTasks = createMemo(() => {
    const result = new Map<string, { code: string; title: string }>();
    for (const task of [...openList(), ...(liveTasks.data?.completed ?? [])]) {
      if (task.code) result.set(task.id, { code: task.code, title: task.title });
    }
    for (const task of stallByTask().values()) {
      if (task.code) result.set(task.taskId, { code: task.code, title: task.title });
    }
    return result;
  });
  const signals = () => <Signals rows={checks.data?.problems ?? []} tasks={signalTasks()} offset={offset()}
    decisions={eligibleDecisions() ?? undefined}
    decisionsByCode={decisionsByCode() ?? undefined}
    outsideRows={outsideChecks.state === 'current' && !outsideChecks.awaitingReply && !outsideChecks.stale &&
      !outsideChecks.error && !outsideChecks.data?.hasMore && hasFocus()
      ? outsideChecks.data?.problems.filter(row => outsideFocus(row.projectId)) : undefined}
    loaded={!!checks.data} failed={!!checks.error || checks.state === 'offline' || checks.state === 'signed-out'}
    kept={!!checks.data && (kept(checks) || checks.stale || checks.state === 'offline' || checks.state === 'signed-out')}
    partial={!!checks.data?.hasMore}
    expanded={expanded} onToggle={rememberExpanded} groupOpen={panelOpen} onGroupToggle={savePanel} />;
  const stallRows = () => <div class="stall-groups" aria-label="Stalled">
    <For each={stallGroups()} keyed={g => g.cause.key}>{group => stallGroup(group)}</For>
  </div>;

  return (
    <div ref={view} class="live" tabindex={-1} data-charts="B" data-density="1" data-ui="live" data-wall={props.wall ? '' : undefined} data-stale={stale() ? '' : undefined}
      onFocusIn={rememberFocus} onFocusOut={cancelRestore} onPointerDown={cancelRestore} onKeyDown={cancelRestore} onWheel={cancelRestore}>
      <div ref={deliverySelectionMount} class="live-selection-slot" />
      <Show when={canShowChecks() || inspectedHostReading()}>
        <ShellStatus>
          <Show when={inspectedHostReading()}>{reading => <span class="live-figure-readout live-host-inspection" data-active="">
            <strong>{reading().title}</strong><span>{reading().text}</span>
          </span>}</Show>
          <Show when={canShowChecks()}><span class={liveCheck() ? undefined : 'live-quiet-check'}>
            <Button label={liveCheck()?.label ?? "Open critical problem with paused owner"}
              icon="triangle-alert" iconOnly kind={liveCheck()?.kind ?? "danger"}
              onClick={e => {
                const path = liveCheck()?.path;
                if (path) go(path, { retainSource: true, opener: e.currentTarget instanceof HTMLElement ? e.currentTarget : undefined });
              }} />
          </span></Show>
        </ShellStatus>
      </Show>
      <Show when={canShowChecks() && prefsRead.value && compactSignals()}>{signals()}</Show>
      <LiveIndices timezone="UTC" data={indices.data} error={Boolean(indices.error)} stale={stale()} recentWorkExpired={recentWorkExpired()} retry={indices.reload}
        wall={props.wall} selection={chartSelection()} onSelection={selectCharts}
        cursor={{hour: chartPreview(), preview: previewChartHour}}
        composition={{
          intake: <>
            <header class="live-bar">
              <Show when={props.wall}><b class="brand">Fleet live</b></Show>
              <StatusPill state={pill().state} text={pill().text} at={pill().at}
                onOpen={pill().state === 'stalled' || pill().stalls ? (props.wall ? undefined : openStalls) : pill().state === 'unknown' ? open('/hosts') : pill().host ? open('/system') : undefined} />
              <Show when={pill().state === 'problem' || !props.wall && stalledCount()}
                fallback={<Show when={props.wall && stallsConfirmed()}><LiveStallCount count={stalledCount()} tone={dangerCount() ? 'danger' : 'attention'} /></Show>}>
                <Show when={stallText() || hostTroubleText()}>
                  <span class="live-trouble muted">
                    <Show when={!props.wall && (stalledCount() || stalls.error)} fallback={stallText()}>
                      <Button cls="live-stall-open" kind="quiet" label={stallText()} onClick={openStalls} />
                    </Show>
                    <Show when={stallText() && hostTroubleText()}> · </Show>{hostTroubleText()}
                  </span>
                </Show>
              </Show>
              <Show when={props.wall}>
                <span class="live-focus muted">focus: {focus()}</span>
                <time class="live-clock mono">{wallClock()}</time>
              </Show>
              <Show when={!props.wall}><Disclosure summary="Balancing" open={expanded.has('balance')} onToggle={next => rememberExpanded('balance', next)}><BalanceSummary /></Disclosure></Show>
            </header>
          </>,
          figures: figuresBlock(),
          diagnostics: <>
            <Show when={props.wall}><BalanceSummary passive /></Show>
            <Show when={hostsOp.error && !hostsOp.data}><ErrorBanner text={`Hosts did not load: ${hostsOp.error}`} onRetry={hostsOp.reload} /></Show>
          </>,
        }} />
      <div class="live-cols">
        <div class="live-main">
          <Show when={canShowChecks() && prefsRead.value && !compactSignals()}>{signals()}</Show>
          {/* A return from a task keeps the section, so the In work link exists when the opened row is gone. */}
          <Show when={work().length || stalledCount() || stalls.error || liveTasks.error || (!props.wall && (recovery.state().value.open || returning?.focus?.startsWith('/tasks/') || returning?.focus?.startsWith('row:')))}>
            <LiveWorkSection
              heading={head('In work', liveTasks.data ? work().length + stalledCount() : undefined, '/tasks')}
              wall={props.wall}
              now={now()}
              offset={offset()}
              stale={stale() || kept(liveTasks)}
              tasks={work().map(w => w.task)}
              taskById={taskById()}
              stalls={[...stallByTask().values()]}
              stallsError={stalls.error}
              liveTasksError={liveTasks.error}
              onRetryStalls={stalls.reload}
              onRetryTasks={liveTasks.reload}
              attemptsFence={attemptsFence()}
              workFence={workFence()}
              relatedTask={relatedTask()}
              questions={decisions.state === 'current' && !decisions.error && !decisions.stale ? decisions.data?.questions : undefined}
              viewer={me.data?.email ?? undefined}
              onOpenTask={(path, opener) => go(path, { retainSource: true, opener: opener as HTMLButtonElement })}
              onOpenStall={(key, opener) => openStallRow(key, opener, recovery.scope())}
              recoveryPanel={<Show when={!props.wall}>
                <RecoveryPanel rows={stalls.data?.recovery ?? []}
                  ready={prefsRead.value && stalls.state === 'current' && !stalls.error && !stalls.restored} reload={stalls.reload}
                  page={recovery} />
              </Show>}
            />
          </Show>
          <Show when={!props.wall}>
            <ResourceQueues surface="live" request={() => prefsRead.value ? scopeIds() : null} now={now()} />
          </Show>
        </div>
        <aside class="live-side" aria-label="Now">
          <section class="live-hosts" aria-label="Hosts">
            <Show when={stale() || kept(hostHistory)}><p class="muted">Host history is stale</p></Show>
            <Show when={hostHistory.error || hostHistory.data?.resourceError}>
              <ErrorBanner text={hostHistory.data?.resourceError ?? 'Host history unavailable.'} onRetry={props.wall ? undefined : hostHistory.reload} />
            </Show>
            <Show when={hostsOp.data} fallback={<HostBand name="Loading" state="loading" />}>
              <Show when={bands().length} fallback={<Empty text="No hosts yet. Register a host to run agents on it." action={props.wall ? undefined : <Button label="System › Hosts" icon="panels-top-left" onClick={() => go('/hosts')} />} />}>
                <HostCapacity heading={head('Hosts', bands().length)} hosts={bands().map(b => b.host)} band={id => bands().find(b => b.id === id)?.props}
                  history={hostHistory.data} onInspectStarts={(id, hourly, hour, preview) => inspectHost(id, hourly, 'Starts', hour, preview)}
                  hourly={hostHourly} fresh={fresh} now={now()} cursor={hourCursor}
                  stale={stale() || kept(hostsOp)} historyStale={stale() || kept(hostHistory) || hostHistory.stale} passive={props.wall}
                  opened={selectedHost()} onOpened={selectHost}
                  inScope={activeHostRunInScope} partial={!!hostScopePartial()} activity={hostActivity()}
                  activityDetails={(hostId, hour, hours, end) => <ActivityDetails hostId={hostId} hour={hour} hours={hours} end={end} />}
                  stateFor={liveIntake} relatedTask={relatedTask()} onRelatedTask={setActivityTask} focused={restricted()}
                  resources={(host, hourly, info) => <LiveHostResources host={host()} now={now()} hourly={hourly()}
                    legacy={hostHistory.data?.hosts.find(point => point.hostId === host().id)?.buckets.at(-1)}
                    info={info} cursor={hourCursor} onInspect={(metric, hour, preview) => inspectHost(host().id, hourly, metric, hour, preview)}
                    online={fresh(host()) && !stale() && !kept(hostsOp)} />} />
              </Show>
            </Show>
          </section>
          <Show when={projectRows().length || liveTasks.error}>
            <section class="live-projects" data-icons="yes" aria-label="Projects">
              <Show when={liveTasks.error}>
                <ErrorBanner text="Completed tasks could not be read completely." onRetry={props.wall ? undefined : liveTasks.reload} />
              </Show>
              <LiveProjectHeader icons hours={chartHours()} heading={head('Projects', projectRows().length, '/projects')} />
              <ul class="live-list">
                <For each={projectRows()} keyed={p => p.id ?? ''}>{project => {
                  const history = series('tasks_completed', project().id ?? '-');
                  const points = () => history.data?.toMs === chartEnd() && history.data?.points.length === chartHours()
                    ? history.data.points.map(({ observation }) => ({ value: observation.value, reason: observation.reason }))
                    : undefined;
                  return <LiveProjectRow icons tile={projectTile(project().id)} queueTip={`${project().queued - project().held} queued · ${project().held} held`} name={project().name} running={project().running}
                    open={project().open} queued={project().queued}
                    done={project().done}
                    history={[]} hours={chartHours()} related={!!relatedCurrentTask() && relatedCurrentTask()?.projectId === project().id}
                    plot={<LiveHourlyBars label={`${project().name} completed tasks`} cursor={hourCursor}
                      samples={points()} scale={liveBarScales.done} format={value => count(value).text}
                      onPin={(hour, anchor) => pinSeries(history.data, project().name + ' completed tasks', hour, anchor)} />}
                    stale={stale() || kept(liveTasks)} passive={props.wall}
                    returnKey={`project:${project().id ?? ''}`} expanded={expanded.has(`project:${project().id ?? ''}`)}
                    onExpanded={next => rememberExpanded(`project:${project().id ?? ''}`, next)}
                    onOpen={project().id ? open(`/projects/${encodeURIComponent(project().id!)}`) : undefined}
                    completed={<Show when={project().doneHere.length} fallback={<p class="live-completed-empty">{liveTasks.error ? 'Completed tasks unconfirmed' : 'No tasks completed today'}</p>}>
                      <ul class="live-list">
                        <For each={project().doneHere} keyed={t => t.id}>{task => <LiveRow kind="task" state="done"
                          code={task().code ?? undefined} title={task().title} returnKey={`completed:${task().id}`} onOpen={open(`/tasks/${encodeURIComponent(task().code ?? task().id)}`)} />}</For>
                      </ul>
                    </Show>} />;
                }}</For>
              </ul>
            </section>
          </Show>
          <Show when={!props.wall && (deliveryOp.data || deliveryOp.error) || delivery().length || ciOp.data || ciOp.error || routesOp.data || routesOp.error || history() || deliveryHistory.error}>
            <section aria-label="Delivery" class="live-delivery">
              <div class="live-delivery-head">
                {head('Delivery', deliveryKnown() ? activeDelivery().length || undefined : undefined, '/delivery')}
                <Show when={!props.wall}>
                  <Button cls={routeIssues() || ciIssues() ? 'live-delivery-checks alerted' : 'live-delivery-checks'} kind="quiet"
                    label={checksLabel()} expanded={checksOpen()}
                    controls={checksOpen() ? 'live-delivery-checks' : undefined} returnKey="checks"
                    onClick={() => { const next = !checksOpen(); setChecksToggled(next); savePanel('live-delivery-checks', next, failedCI() > 0); rememberExpanded('checks', next); }} />
                </Show>
              </div>
              <Show when={props.wall || checksOpen()}>
                <div id="live-delivery-checks" class="av-list list">
                  <Show when={failedCiMatrix().total > 0}>
                    <Disclosure cls="unit" open
                      summary={<><LiveChevron /><span>Recent failed jobs <span class="mono hot">{failedCiMatrix().total}</span></span>
                        <span class="end">{failedCiMatrix().rows.length} {failedCiMatrix().rows.length === 1 ? 'run' : 'runs'}</span></>}>
                      <div class="matrix" role="table" aria-label="Failed jobs by run">
                        <div class="matrixrow muted" role="row" style={{ 'grid-template-columns': `1.1fr repeat(${failedCiMatrix().cols.length}, minmax(0, 1fr))` }}>
                          <span role="columnheader">Last failure</span>
                          <For each={failedCiMatrix().cols}>{col => <span role="columnheader">{col}</span>}</For>
                        </div>
                        <For each={failedCiMatrix().rows} keyed={r => r.runId}>{run =>
                          <div class="matrixrow" role="row" style={{ 'grid-template-columns': `1.1fr repeat(${failedCiMatrix().cols.length}, minmax(0, 1fr))` }}>
                            <span class="mono" role="cell">{run().at ? duration(Math.max(0, now() - run().at) / 1000).text : '–'}</span>
                            <For each={failedCiMatrix().cols}>{col =>
                              <span role="cell"><Show when={run().jobs.has(col)}><b class="hot" aria-label="Failed">×</b></Show></span>
                            }</For>
                          </div>
                        }</For>
                      </div>
                      <Disclosure cls="unit" summary={<><LiveChevron /><span>Job details</span><span class="end" /></>}>
                        <div class="av-detail">
                          <For each={ciOp.data?.failedJobs ?? []} keyed={j => j.id}>{job => <>
                            <div class="av-line">
                              <span>{job().workflow} · {job().name} ({job().runner}){job().source ? ' · ' + job().source : ''}</span>
                              <span class="mono">
                                {job().conclusion ?? 'failed'}
                                <Show when={job().url}>
                                  {' · '}
                                  <a href={job().url} target="_blank" rel="noopener noreferrer">Open job</a>
                                </Show>
                                <Show when={!props.wall && job().name === 'go-test' && job().runAttempt}>
                                  {' '}
                                  <Button kind="quiet" label="Test report" name={`Test report, run ${job().runId}, attempt ${job().runAttempt}`} expanded={testReportJob() === job().id}
                                    onClick={() => setTestReportJob(open => open === job().id ? undefined : job().id)} />
                                </Show>
                              </span>
                            </div>
                            <Show when={testReportJob() === job().id && job().runAttempt}>{attempt =>
                              <LiveDeliveryTests run={job().runId} attempt={attempt()} existingJobUrl={job().url} haveActions={false} opened />
                            }</Show>
                          </>}</For>
                        </div>
                      </Disclosure>
                    </Disclosure>
                  </Show>
                  <Show when={ciOp.data?.runsUncounted}>
                    <div class="av-line info coverage"><span>Runs outside totals</span><span class="mono">{ciOp.data?.runsUncounted}</span></div>
                  </Show>
                  <Disclosure cls="unit" summary={<><LiveChevron /><span>CI runners</span><span class="end">{ciSummary()}</span></>}>
                    <div class="av-detail">
                      <Show when={ciOp.error}><ErrorBanner text="CI runner status could not be read." onRetry={props.wall ? undefined : ciOp.reload} /></Show>
                      <For each={['Self-hosted', 'Hosted'] as const}>{kind => {
                        const rows = () => ci().filter(row => row.kind === kind);
                        return <Show when={rows().length}>
                          <h3 class="live-h">{kind}</h3>
                          <ul class="live-list"><For each={rows()} keyed={r => r.key}>{r => <LiveRow kind="runner" returnKey={`ci:${r().key}`}
                            name={r().name} fact={r().fact} activity={r().activity} trouble={r().trouble} stale={ciUnknown()} onOpen={open('/runners')} />}</For></ul>
                        </Show>;
                      }}</For>
                      <For each={ciOp.data?.problems ?? []}>{issue => <p>{issue}</p>}</For>
                    </div>
                  </Disclosure>
                  <Disclosure cls="unit" summary={<><LiveChevron /><span>Where agents can work</span><span class="end">{routeSummaryShort()}</span></>}>
                    <div class="av-detail">
                      <Show when={routesOp.error}><ErrorBanner text="Route health could not be confirmed." onRetry={props.wall ? undefined : routesOp.reload} /></Show>
                      <Show when={routes().length}>
                        <ul class="live-list">
                          <For each={routes()} keyed={r => r.key}>{r => <LiveRow kind="route" tone={r().tone}
                            name={r().name} fact={r().fact} trouble={r().trouble} stale={routeUnknown()} />}</For>
                        </ul>
                      </Show>
                    </div>
                  </Disclosure>
                </div>
              </Show>
              <Show when={props.wall} fallback={<>
                {deliveryRows(activeDelivery)}
                <div class="live-delivery-group">
                  <Disclosure open={panelOpen('live-delivery-open', true)} onToggle={open => savePanel('live-delivery-open', open, true)}
                    summary={<><LiveChevron /> Open PRs <span class="mono">{deliveryKnown() ? openDelivery().length : '–'}</span>
                      <Show when={deliveryKnown() && outsideOpen()}><span class="muted">{outsideOpen()} outside</span></Show></>}>
                    {deliveryRows(openDelivery)}
                  </Disclosure>
                </div>
                <div class="live-delivery-group">
                  <Disclosure open={panelOpen('live-delivery-stale', true)} onToggle={open => savePanel('live-delivery-stale', open, true)}
                    summary={<><LiveChevron /> Stale / Parked <span class="mono">{deliveryKnown() ? staleDelivery().length : '–'}</span>
                      <Show when={deliveryKnown() && outsideStale()}><span class="muted">{outsideStale()} outside</span></Show></>}>
                    {deliveryRows(staleDelivery, true)}
                  </Disclosure>
                </div>
              </>}>
                {deliveryRows(() => feed([...activeDelivery(), ...openDelivery()]))}
              </Show>
              <Show when={(deliveryHistory.error && deliveryHistory.status !== 404) || history()?.problem || (deliveryHistory.data && !history())}>
                <ErrorBanner text="Delivery history could not be confirmed." onRetry={props.wall ? undefined : deliveryHistory.reload} />
              </Show>
              <Show when={displayedHistory()?.data.coverage?.projectIds.length ? displayedHistory()?.data : undefined} fallback={<Show when={historyLoading()}>
                <p class="dv-loading muted" role="status">Loading Delivery history…</p>
              </Show>}>{history => <>
                <Show when={kept(deliveryHistory) || stale()}><p class="muted">Delivery history is stale</p></Show>
                <DeliveryPace data={history()} passive={props.wall} updating={historyLoading()} onRelatedTask={setDeliveryTask} relatedTask={activityTask()}
                  selectionMount={deliverySelectionMount}
                  starts={deliveryStarts()} openPrs={openPrFlows()}
                  cursor={{previewHour: chartPreview(), keptHour: chartSelection().hour, preview: previewChartHour,
                    keep: replaceChartHour}}
                  details={(repo, cell) => <LiveDeliveryDetails sample={cell} repo={repo}
                    subject={cell.pr == null ? undefined : history().subjects[String(cell.pr)]} />} />
              </>}</Show>
            </section>
          </Show>
          <Show when={feedScope()} keyed>
            <Show when={events().length > 0}>
              <LiveFeedSection
                heading={head('Just now', events().length, '/history')}
                entries={events()}
                wall={props.wall}
                relatedTaskId={relatedCurrentTask()?.id}
              />
            </Show>
          </Show>
        </aside>
      </div>
      <Show when={currentSeriesPin()} keyed>{pin =>
        <ChartDetails anchor={pin.anchor} label={pin.label + ' · ' + utcClock(pin.request.fromMs)}
          close={() => setSeriesPin(undefined)}>
          <Show when={!seriesEvidence.first.error} fallback={<p>{seriesEvidence.first.status === 409 ? 'The hour changed. Reopen it for current evidence.' : 'Evidence unavailable.'}</p>}>
            <Show when={seriesEvidence.first.data} fallback={<p role="status">Loading evidence…</p>}>
              <Show when={seriesEvidence.pages.rows.length} fallback={<p>No related records in this hour.</p>}>
                <InfiniteList pages={seriesEvidence.pages} label="Hour evidence">
                  <ul class="ht-run-links">
                    <For each={seriesEvidence.pages.rows} keyed={row => row.kind + ':' + row.id}>{row => {
                      const label = () => row().kind === 'task' ? taskById().get(row().id)?.title ?? 'Task'
                        : runById().get(row().id)?.taskTitle ?? runById().get(row().id)?.sessionTitle ?? 'Run';
                      return <li><a href={`/${row().kind === 'task' ? 'tasks' : 'executions'}/${encodeURIComponent(row().id)}`}
                        target="_blank" rel="noopener noreferrer">{label()}</a></li>;
                    }}</For>
                  </ul>
                </InfiniteList>
              </Show>
            </Show>
          </Show>
        </ChartDetails>}
      </Show>
    </div>
  );
}

