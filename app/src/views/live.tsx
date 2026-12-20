// Live (docs/design-system/pages/live.md): what runs where right now, and what is broken. Status bar, six figures,
// one host band per host with its worker slots and 24-hour run strip, and the side column (projects, delivery, CI
// runners, just now). Wall mode (`/live?wall`) shows the same page with nothing to open. Reads: hosts_list (bands,
// gauges, slots in start order), executions_runners (strips, figures, slot details), executions_list (failures in
// plain words), task_page (task codes and projects, done today), delivery_status, executions_ci, project_list.
import { createEffect, createMemo, For, onCleanup, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useLocation } from '../router.ts';
import type { WorkStallRow } from '../../../contracts/generated/ops.ts';
import { RecoveryPanel, openStallRow, useRecoveryPage, useStallReturn } from '../stall-recovery.tsx';
import {
  Button, Empty, Icon, ErrorBanner, FigureTile, HostBand, LiveIndices, LiveRow, LiveStallAge, LiveStallCount, LiveStallReason, StatusPill, routeLines, WorkFacts, bytes, causeOf, clock, count, duration, lifeOf, money, states, peerFence, useTick,
  type DataTone, type Life, type GaugeProps, type HostBandProps, type Measured, type Tone, type WorkerSlotProps, type LiveIndicesSelection,
  statesOf, openStates,
  timeOf, usdOf,
} from '../../../packages/ui/src/index.ts';
import { liveStallReason } from '../live-stall.ts';
import { liveWorkStatus, runBudgetText, runWorkText } from '../task-facts.ts';
import { useOp, useView } from '../store.ts';
import { prefs, prefsRead, scopeIds, noProject } from '../prefs.ts';
import { BalanceSummary } from './balancing-summary.tsx';
import { HistoryRows } from './history.tsx';
import { useClockOffset } from './hosts.tsx';
import { firstSentence, hostRecoveredAt } from './system-idle.tsx';
import { CHIP_STAGE } from './delivery-model.tsx';
import type { CostFigure, DeliveryStage, HostRow } from '../../../contracts/generated/ops.ts';

const MIN = 60_000, HOUR = 3_600_000, DAY = 24 * HOUR;
/** Gauge thresholds in percent until hosts carry their own (host-band.md). */
const WARN = 80, CRIT = 95;
/** A failure counts on Live while it is this recent: it names what fails now, not what failed this morning. */
const RECENT = HOUR;
/** Side-column feeds show their latest N (OR-30). */
const FEED = 5;
/** Free slots drawn one tile each up to this many; more are one tile with their count. */
const IDLE_TILES = 3;
const PHASE: Record<string, string> = { preparing: 'Preparing', running: 'Running', finishing: 'Finishing' };
const TONES: DataTone[] = ['d1', 'd2', 'd3', 'd4'];
const ACTIVE = new Set<string>(statesOf('execution', ['working', 'waiting']));
const OPEN_TASK = openStates('task');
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
const isTaskActive = (t: { state: string; activeState?: string | null }) =>
  t.activeState === 'running' || t.activeState === 'preparing';
const taskWorkLife = (t: { state: string; activeState?: string | null }): Life => {
  if (isTaskActive(t)) return 'working';
  // An in_progress task between runs has no active execution on any host, so keep its dot calm instead of pulsing working.
  if (t.state === 'in_progress') return 'waiting';
  return lifeOfTask(t.state);
};
/** The server states the budget only with no active non-tool run; the row shows it on its own work-status line, so a stall reason keeps its full width. */
const budgetLabel = (t?: { runBudgetRuns?: number | null } | null) => runBudgetText(t?.runBudgetRuns);
const taskWorkLabel = (t: { state: string; activeState?: string | null; runBudgetRuns?: number | null }): string => {
  if (budgetLabel(t) && !isTaskActive(t)) return budgetLabel(t)!;
  if (t.state === 'in_progress' && !isTaskActive(t)) return 'In progress · idle';
  return states.task[t.state as keyof typeof states.task]?.label ?? t.state;
};
/** Bars of a trend: `n` buckets of `size` ms ending now, each the sum of `value` over the items whose time falls in it. */
function buckets<T>(items: readonly T[], at: (x: T) => number | null, now: number, n = 12, size = 2 * HOUR, value: (x: T) => number = () => 1): number[] {
  const out = new Array<number>(n).fill(0), from = now - n * size;
  for (const x of items) { const t = at(x); if (t == null || t < from || t > now) continue; out[Math.min(n - 1, Math.floor((t - from) / size))] += value(x); }
  return out;
}
/** Delivery stages as the shared stage chip names them (registry stages). */
const STAGE = CHIP_STAGE;
const IN_FLIGHT = new Set<DeliveryStage>(['pr_ci', 'mq_wait', 'mq_ci', 'releasing', 'installing']);

/** One problem on Live: repeats of a cause on a host collapse into one with ×N (OR-58). */
type Problem = { host: string | null; cause: string; text: string; n: number; since: number; latest: number };
type LiveReturn = LiveIndicesSelection & { scroll: number; focus?: string; rowTop?: number };
const LIVE_FOCUS = [
  '.li-plot[data-plot="flow"]', '.li-plot[data-plot="lead"]', '.li-plot[data-plot="cost"]',
  '.li-window-day', '.li-window-week', '.li-wait-toggle', '.li-release-toggle', '.li-latest', '.li h2', '.live-bar button',
];

export function Live(props: { wall: boolean }) {
  const [, go] = useLocation();
  const open = (to: string) => (props.wall ? undefined : () => go(to));
  // Liveness and slots: hosts poll without change rows, so they are re-read every 5 s (as System › Hosts does).
  const hostsOp = useOp('hosts_list', {}, { every: 5000, quiet: 5000 });
  // Runs change many times a second (gateway calls): a timer only, as Runners reads them.
  const runnersOp = useOp('executions_runners', {}, { every: 15_000, afterCurrent: true });
  const failuresOp = useOp('executions_list', { needsYou: true }, { quiet: 30_000, every: 30_000 });
  const scope = createMemo(() => {
    const { projectIds, excludeProjectIds } = scopeIds();
    return projectIds ? { projectId: projectIds.map(noProject) } : excludeProjectIds ? { excludeProjectId: excludeProjectIds.map(noProject) } : {};
  });
  const openTasks = useOp('task_page', () => ({ filter: { state: OPEN_TASK, ...scope() }, group: 'project', groupCounts: true, limit: 200 }), { quiet: 15_000 });
  const doneTasks = useOp('task_page', () => ({ filter: { state: ['completed'], ...scope() }, sort: '-changed', limit: 200 }), { quiet: 30_000 });
  const projectsOp = useOp('project_list', {});
  const deliveryOp = useOp('delivery_status', () => scopeIds(), { every: 60_000 });
  const ciOp = useOp('executions_ci', {}, { every: 60_000 });
  const stalls = useView('work_stalls_view', () => scopeIds(), { afterCurrent: true });
  const stallByTask = createMemo(() => new Map(stalls.data?.stalls.map(stall => [stall.taskId, stall])));
  const startStalls = createMemo(() => [...stallByTask().values()].filter(stall => stall.kind === 'preparing'));
  // Hourly charts over complete hours: reread on changes at most once a minute, not on every execution change (FLT-91).
  const indices = useView('analytics_live_indices', {triad: true}, { quiet: 60_000 });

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
  const recovery = useRecoveryPage(scopeIds);
  const stallReturn = useStallReturn(() => view, () => !!stalls.data && !stalls.restored && !!(hostsOp.data || hostsOp.error), () => prefsRead.value ? recovery.scope() : null);

  const nav = window.navigation;
  const entry = nav?.currentEntry;
  const returning = (entry?.getState() as { live?: LiveReturn } | undefined)?.live;
  let chartSelection: LiveIndicesSelection | undefined = returning;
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
    focusKey = LIVE_FOCUS.find(selector => target.matches(selector)) ?? target.dataset.liveReturn ?? target.closest('a[href]')?.getAttribute('href') ?? focusKey;
  };
  createEffect(() => props.wall, wall => {
    if (wall || !entry) return;
    const remember = () => {
      // A reload while the opener is still loading must retain the existing snapshot.
      if (restoring || !view.isConnected || nav.currentEntry !== entry) return;
      const scroller = view.closest('.shell-main');
      const opener = document.activeElement;
      const rowTop = scroller && opener instanceof HTMLElement && view.contains(opener) &&
        opener.dataset.liveReturn && opener.dataset.liveReturn === focusKey
        ? opener.getBoundingClientRect().top - scroller.getBoundingClientRect().top
        : undefined;
      nav.updateCurrentEntry({ state: { ...entry.getState(), live: {
        ...chartSelection, scroll: scroller?.scrollTop ?? 0, focus: focusKey, rowTop,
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
  const failures = createMemo(() => new Map((failuresOp.data?.executions ?? []).filter(e => e.failure).map(e => [e.id, e])));
  const taskById = createMemo(() => new Map([...(openTasks.data?.tasks ?? []), ...(doneTasks.data?.tasks ?? [])].map(t => [t.id, t])));
  // Peers for outliers (work-facts.md): the open tasks' attempts and times in work, so a task far past the rest stands out.
  const openList = createMemo(() => openTasks.data?.tasks ?? []);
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
      if (r.state !== 'failed' || r.kind === 'tool_run') continue;
      const at = r.endedAt ?? r.startedAt;
      if (at == null || t - at > RECENT || (r.hostId && (r.startedAt ?? at) <= (recovered.get(r.hostId) ?? 0))) continue;
      const f = causeOf(failures().get(r.id)?.failure, r.problem);
      add(r.hostId, f?.id ?? 'other', f?.text ?? 'The run failed.', at);
    }
    return [...by.values()].toSorted((a, b) => b.n - a.n || b.latest - a.latest);
  });

  const fresh = (h: HostRow) => !!h.lastSeenAt && now() - h.lastSeenAt < (hostsOp.data?.staleAfterMs ?? 60_000);
  type Band = { id: string; props: HostBandProps; busy: number; slots: number; trouble: string | null };
  const bands = createMemo<Band[]>(() => {
    const t = now(), all = runs();
    return (hostsOp.data?.hosts ?? []).filter(h => !h.removedAt).map(h => {
      const offline = !fresh(h);
      const mine = all.filter(r => r.hostId === h.id);
      const failing = problems().filter(p => p.host === h.id);
      const hostProblem = h.pollError ? `Polls failing: ${h.pollError.reason}` : h.problems[0] ? h.problems[0].detail || h.problems[0].kind : null;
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
          code: task?.code ?? r?.taskCode ?? r?.sessionCode ?? hr.taskCode ?? undefined, phase: PHASE[phase] ?? phase,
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
        cause: firstSentence(updating.detail)[0], onOpen: open(`/hosts/${encodeURIComponent(h.id)}`) });
      else if (free > IDLE_TILES) slots.push({ slot: slots.length + 1, state: 'idle', free });
      else for (let i = slots.length; i < limit; i++) slots.push({ slot: i + 1, state: 'idle' });
      const f = failing[0];
      if (f) {
        const i = slots.findIndex(s => s.state === 'idle');
        const tile: WorkerSlotProps = { slot: i < 0 ? slots.length + 1 : slots[i].slot, state: 'failing', title: firstSentence(f.text)[0], cause: firstSentence(f.text)[1] || undefined,
          work: { attempts: f.n, lastAt: f.latest - offset(), lastLabel: 'Latest failed start' },
          onOpen: open(`/hosts/${encodeURIComponent(h.id)}`) };
        if (i < 0) slots.push(tile);
        else if ((slots[i].free ?? 1) > 1) slots.splice(i, 1, tile, { ...slots[i], slot: slots[i].slot + 1, free: slots[i].free! - 1 });
        else slots[i] = tile;
      }
      const load = h.load;
      const cpu = load?.load1 != null && load.cpus ? Math.min(100, 100 * load.load1 / load.cpus) : null;
      const mem = load?.memTotal && load.memFree != null ? 100 * (1 - load.memFree / load.memTotal) : null;
      const gauges: GaugeProps[] = load ? [
        { label: 'CPU', name: 'CPU', value: cpu, warnAt: WARN, critAt: CRIT },
        { label: 'MEM', name: 'Memory', value: mem, warnAt: WARN, critAt: CRIT },
      ] : [];
      const day = mine.filter(r => (r.startedAt ?? 0) > t - DAY);
      const active = sum(day.map(r => r.wallMs ?? 0)) / 1000;
      const facts = [h.platform, load?.diskFree != null ? `${bytes(load.diskFree).text} free` : null].filter(Boolean).join(' · ');
      const trouble = offline ? `${h.id} is offline` : hostProblem ? `${h.id}: ${hostProblem}` : f ? `${h.id}: ${f.text}${f.n > 1 ? ` ×${f.n}` : ''}` : null;
      const still = busy > 0 ? `${busy} run${busy === 1 ? '' : 's'} still working.` : 'The host is online with no runs now.';
      const at = (t: number) => clock(t - offset()).slice(0, 5);
      const problemLine = hostProblem ?? (f ? `${f.n > 1 ? `${f.n} failed starts since ${at(f.since)}` : `Failed start at ${at(f.since)}`}: ${f.text.replace(/\.?$/, '.')} ${still}` : undefined);
      return {
        id: h.id, busy, slots: limit, trouble,
        props: {
          name: h.id, state: (offline ? 'offline' : trouble ? 'problem' : 'normal') as HostBandProps['state'], facts, gauges,
          day: day.length ? `${day.length} runs · ${duration(active).text}` : undefined,
          problem: problemLine, slots, seen: h.lastSeenAt ? h.lastSeenAt - offset() : undefined,
          strip: { now: t - offset(), runs: mine.filter(r => r.startedAt != null).map(r => ({ start: r.startedAt! - offset(), end: ACTIVE.has(r.state) ? null : (r.endedAt ?? r.startedAt! + (r.wallMs ?? 0)) - offset(), failed: r.state === 'failed' })) },
          // A red band leads to System, where the host's problem row names its cause and fix (J5); a healthy one opens the host.
          onOpen: open(trouble ? '/system' : `/hosts/${encodeURIComponent(h.id)}`),
        },
      };
    // Hosts with a problem first, then by busy slots (pages/live.md, Layout 3).
    }).toSorted((a, b) => Number(!!b.trouble) - Number(!!a.trouble) || b.busy - a.busy || a.id.localeCompare(b.id));
  });

  // The status pill: every host trouble and every failure off a host, first in words, the rest counted.
  const trouble = createMemo(() => [...bands().filter(b => b.trouble).map(b => ({ text: b.trouble!, host: b.id as string | null })),
    ...problems().filter(p => !p.host).map(p => ({ text: p.text + (p.n > 1 ? ` ×${p.n}` : ''), host: null }))]);
  const pill = createMemo(() => {
    if (!hostsOp.data) return { state: 'connecting' as const };
    if (stale()) return { state: 'stale' as const, at: hostsOp.data.serverNow - offset() };
    const t = trouble();
    if (t.length) return { state: 'problem' as const, text: t[0].text, more: t.length - 1, host: t[0].host };
    // Green only when the current stalls were read and none is stalled; unread or failed is never green.
    // A failed stall read, or one kept while offline, is not confirmed: amber, with the last count when there is one. (The
    // store's `stale` is set for the moment between a change touching the read and its reread; it is not used here, so the
    // pill does not blink amber on every change.)
    const n = stallByTask().size;
    if (stalls.error || (stalls.data && (stalls.state === 'offline' || stalls.state === 'signed-out'))) return { state: 'stalled' as const, text: n ? `${n} ${n === 1 ? 'task' : 'tasks'} stalled, not confirmed` : 'Stalled tasks not confirmed' };
    if (!stalls.data || stalls.restored) return { state: 'connecting' as const };
    return n ? { state: 'stalled' as const, text: `${n} ${n === 1 ? 'task' : 'tasks'} stalled` } : { state: 'working' as const };
  });
  // The stalled pill opens the list: In work leads with the stalled rows.
  const openStalls = () => {
    const inWork = view.querySelector<HTMLElement>('section[aria-label="In work"]');
    const section = inWork && work().some(row => row.stall) ? inWork : view.querySelector<HTMLElement>('section[aria-label="Start stalls"]') ?? inWork;
    section?.scrollIntoView({ block: 'start' });
    section?.querySelector<HTMLElement>('a, button')?.focus({ preventScroll: true });
  };

  // Figures (pages/live.md, Layout 2).
  const today = createMemo(() => (runnersOp.data?.spend ?? []).filter(s => s.period === 'today'));
  const month = createMemo(() => (runnersOp.data?.spend ?? []).filter(s => s.period === 'month'));
  const kindRuns = (k: string) => sum(today().filter(s => s.kind === k).map(s => s.runs));
  const tokensOf = (rows: typeof today extends () => infer R ? R : never) => rows.some(s => s.tokens != null) ? sum(rows.map(s => s.tokens ?? 0)) : null;
  const agentRuns = createMemo(() => runs().filter(r => r.kind === 'agent_run' || r.kind === 'child_agent'));
  // The page is sorted by last change: more pages exist and the last row read changed today, so a later page can still hold today's completions: the count is a lower bound.
  const doneCapped = () => { const d = doneTasks.data; return !!d && d.nextAfter != null && ms(d.tasks.at(-1)?.updatedAt) >= startOfDay(now() - offset()); };
  const done = createMemo(() => { const from = startOfDay(now() - offset()); return (doneTasks.data?.tasks ?? []).filter(x => ms(x.stateAt) >= from); });
  // Starts on hosts (agent runs and host jobs), not tool calls: a provider refusing a call is not a failed start.
  const failedStarts = createMemo(() => runs().filter(r => r.state === 'failed' && !!r.hostId && (r.startedAt ?? r.endedAt ?? 0) > now() - 6 * HOUR));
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
  const figures = createMemo(() => {
    const t = now(), b = bands();
    const busy = sum(b.map(x => x.busy)), slots = sum(b.map(x => x.slots));
    const lead = median(done().flatMap(x => { const a = timeOf(x.createdAt), b = timeOf(x.stateAt); return a != null && b != null ? [b - a] : []; }));
    const hostJobs = kindRuns('host_job'), toolCalls = kindRuns('tool_run');
    const tokToday = tokensOf(today()), tokMonth = tokensOf(month());
    const usdToday = usdOf(today().flatMap(s => s.cost)), usdMonth = usdOf(month().flatMap(s => s.cost));
    const fs = failedStarts(), cause = problems().find(p => p.host);
    // Concurrency per bucket: runs active at the bucket's end.
    const working = Array.from({ length: 12 }, (_, i) => { const at = t - (11 - i) * 2 * HOUR; return agentRuns().filter(r => r.startedAt != null && r.startedAt <= at && (ACTIVE.has(r.state) || (r.endedAt ?? 0) >= at)).length; });
    return [
      { key: 'working', stale: kept(hostsOp), label: 'Agents working', value: hostsOp.data ? m(busy) : m(null, { reason: hostsOp.error ? 'Hosts could not be read. Retrying.' : 'Loading hosts…' }), of: hostsOp.data ? slots || undefined : undefined, sub: `of ${slots} slots`, trend: working, trendLabel: 'agents working, last 24 hours' },
      { key: 'runs', stale: kept(runnersOp), label: 'Agent runs today', value: runsGone() ? m(null, { reason: runsGone() }) : m(kindRuns('agent_run') + kindRuns('child_agent')), sub: [hostJobs ? `+${hostJobs} host jobs` : '', toolCalls ? `${toolCalls} tool calls` : '', 'UTC day'].filter(Boolean).join(' · '), trend: buckets(agentRuns(), r => r.startedAt, t), trendLabel: 'agent runs started, last 24 hours' },
      { key: 'done', stale: kept(doneTasks), label: 'Tasks done today', value: doneTasks.data ? m(done().length, doneCapped() ? { partial: 'at least' } : {}) : m(null, { reason: doneTasks.error ? 'Done tasks could not be read.' : 'Loading done tasks…' }), sub: [doneCapped() ? 'at least, newest 200 read' : '', lead != null ? `lead time P50 ${duration(lead / 1000).text}` : '', 'local day'].filter(Boolean).join(' · '), trend: buckets(doneTasks.data?.tasks ?? [], x => ms(x.stateAt), t), trendLabel: 'tasks done, last 24 hours' },
      { key: 'tokens', stale: kept(runnersOp), label: 'Tokens today', value: runsGone() ? m(null, { reason: runsGone() }) : tokToday != null && !(tokToday === 0 && kindRuns('agent_run') + kindRuns('child_agent') > 0) ? m(tokToday) : m(null, { reason: 'No token counts reported yet' }), sub: [tokMonth ? `month ${count(tokMonth).text}` : '', 'UTC day'].filter(Boolean).join(' · '), trend: buckets(runs(), r => r.startedAt, t, 12, 2 * HOUR, r => r.tokens ?? 0), trendLabel: 'tokens, last 24 hours' },
      { key: 'spend', stale: kept(runnersOp), label: 'Spend today', value: runsGone() ? m(null, { reason: runsGone() }) : usdToday === 0 && unpriced() > 0 ? m(null, { reason: `No price for ${unpricedText()}` }) : m(usdToday, unpriced() > 0 ? { currency: 'USD', partial: 'at least' } : { currency: 'USD' }), kind: 'money' as const, sub: [`month ${money(usdMonth).text}`, unpriced() > 0 && usdToday > 0 ? `no price for ${unpricedText()}` : '', 'UTC day'].filter(Boolean).join(' · '), trend: buckets(runs(), r => r.startedAt, t, 12, 2 * HOUR, r => usdOf(r.cost)), trendLabel: 'spend at list price, last 24 hours' },
      { key: 'failed', stale: kept(runnersOp), label: 'Failed starts 6h', value: runsGone() ? m(null, { reason: runsGone() }) : m(fs.length, failedCapped() ? { partial: 'at least' } : {}), alert: !!cause, sub: cause?.text, trend: buckets(fs, r => r.startedAt ?? r.endedAt, t, 12, 30 * MIN), trendLabel: 'failed starts, last 6 hours' },
    ];
  });

  // Side column.
  const projectRows = createMemo(() => {
    const t = now(), d = done(), open = openList();
    const groups = openTasks.data?.groups ?? [];
    // g.counts includes terminal states (completed, cancelled); sum only OPEN_TASK states to check whether openList() is untruncated.
    const totalOpen = groups.reduce((acc, g) => acc + (g.counts?.in_progress ?? 0) + (g.counts?.waiting ?? 0) + (g.counts?.queued ?? 0) + (g.counts?.held ?? 0), 0);
    const exactActive = open.length >= totalOpen;
    const rows = groups.map(g => {
      const id = g.key === '~' ? null : g.key, c = g.counts ?? {};
      const doneHere = d.filter(x => (x.projectId ?? null) === id);
      const activeHere = exactActive ? open.filter(x => (x.projectId ?? null) === id && isTaskActive(x)).length : (c.in_progress ?? 0);
      const nonQueuedOpen = (c.in_progress ?? 0) + (c.waiting ?? 0);
      const idleOpen = Math.max(0, nonQueuedOpen - activeHere);
      return { id, name: id ? projectName().get(id) ?? g.label ?? id : 'Outside projects', running: activeHere, open: idleOpen, queued: (c.queued ?? 0) + (c.held ?? 0), done: doneHere.length,
        trend: buckets(doneHere, x => ms(x.stateAt), t) };
    });
    // Projects with only work done today have no open-task group.
    for (const id of new Set(d.map(x => x.projectId ?? null))) {
      if (rows.some(r => r.id === id)) continue;
      const doneHere = d.filter(x => (x.projectId ?? null) === id);
      rows.push({ id, name: id ? projectName().get(id) ?? id : 'Outside projects', running: 0, open: 0, queued: 0, done: doneHere.length, trend: buckets(doneHere, x => ms(x.stateAt), t) });
    }
    return rows.filter(r => r.running + r.open + r.queued + r.done > 0).toSorted((a, b) => b.running - a.running || b.open - a.open || b.queued - a.queued || a.name.localeCompare(b.name));
  });
  const delivery = createMemo(() => (deliveryOp.data?.items ?? [])
    .filter(i => IN_FLIGHT.has(i.stage) || i.stage === 'pr_failed' || i.stage === 'mq_failed')
    .toSorted((a, b) => ms(b.since) - ms(a.since)));
  const work = createMemo(() => {
    const delivering = new Set(delivery().filter(i => IN_FLIGHT.has(i.stage)).map(i => i.taskId));
    const ordinary = openList().filter(t => t.waitReason !== 'awaiting result' || isTaskActive(t)
      || delivering.has(t.id) || (t.stage && IN_FLIGHT.has(t.stage)))
      .toSorted((a, b) => Number(isTaskActive(b)) - Number(isTaskActive(a))
        || (WORK_ORDER[a.state] ?? 3) - (WORK_ORDER[b.state] ?? 3)
        || (timeAt(a.startedAt) || Infinity) - (timeAt(b.startedAt) || Infinity) || a.title.localeCompare(b.title));
    const stalled = [...stallByTask().values()].filter(stall => stall.kind !== 'preparing').map(stall => ({
      id: stall.taskId, code: stall.code, title: stall.title, task: taskById().get(stall.taskId), stall,
    }));
    return [...stalled, ...ordinary.filter(t => !stallByTask().has(t.id)).map(task => ({
      id: task.id, code: task.code, title: task.title, task, stall: undefined,
    }))];
  });
  const ci = createMemo(() => {
    const d = ciOp.data;
    if (!d) return [];
    const rows: { key: string; name: string; fact: string; trouble: boolean }[] = d.minutesToday.filter(x => x.hosted).map(x => {
      const running = d.jobs.filter(j => j.hosted && j.runner === x.runner && j.status === 'in_progress').length;
      return { key: 'h:' + x.runner, name: x.runner, fact: running ? `${running} running · ${Math.round(x.minutes)} min today` : `${x.jobs} jobs · ${Math.round(x.minutes)} min today`, trouble: false };
    });
    for (const r of d.runners ?? []) rows.push({ key: 's:' + r.name, name: `self-hosted ${r.name}`, fact: r.status === 'online' ? (r.busy ? 'online · busy' : 'online') : r.status, trouble: r.status !== 'online' });
    return rows;
  });
  // Route health (T-FLT-1029, fleet-route-health.md): one line per route that is not healthy, then the healthy count.
  const routesOp = useOp('route_health_list', {}, { every: 60_000 });
  // Account names only when a route needs its line (account_list is about 1 MB): healthy routes are one count line.
  const accountsOp = useOp('account_list', () => (routesOp.data?.routes ?? []).some(r => r.state !== 'healthy') ? {} : null, { quiet: 5 * 60_000 });
  const routes = createMemo(() => {
    const names = new Map((accountsOp.data?.accounts ?? []).map(a => [a.id, a.name]));
    return routeLines(routesOp.data?.routes ?? [], now(),
      { account: id => names.get(id) || undefined, project: id => projectName().get(id) });
  });
  const recent = useOp('history_view', () => { const { projectIds, excludeProjectIds } = scopeIds(); return { section: 'work', limit: FEED, ...(projectIds?.length ? { projectIds } : {}), ...(excludeProjectIds?.length ? { excludeProjectIds } : {}) }; });
  const events = createMemo(() => recent.data?.entries ?? []);
  // Feeds are previews of their latest FEED rows, no toggle (OR-30, OR-65): the heading opens the full list where one exists.
  const feed = <T,>(xs: readonly T[]) => xs.slice(0, FEED);
  const head = (label: string, n: number, to?: string): JSX.Element => (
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
  const returnReads = [indices, hostsOp, runnersOp, openTasks, doneTasks, projectsOp, deliveryOp, ciOp, recent, stalls];
  createEffect(() => returning && !props.wall && !stallReturn ? returnReads.flatMap(read => [read.data, read.error, read.restored]) : null, reads => {
    if (!reads || !restoring || !returning || !(hostsOp.data || hostsOp.error) || !(indices.data || indices.error)) return;
    // Late reads can add the opener or extend the scroll range after the charts render.
    const frame = requestAnimationFrame(() => {
      if (!restoring) return;
      const scroller = view.closest('.shell-main');
      const key = returning.focus;
      const opener = key ? (LIVE_FOCUS.includes(key)
        ? view.querySelector<HTMLElement>(key)
        : [...view.querySelectorAll<HTMLElement>('a[href], [data-live-return]')].find(node => (node.dataset.liveReturn ?? node.getAttribute('href')) === key))
        : null;
      let scroll = returning.scroll;
      let rowScroll: (() => number) | undefined;
      if (scroller && opener?.dataset.liveReturn) {
        const position = () => opener.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
        const rowTop = returning.rowTop ?? scroller.scrollTop + position() - returning.scroll;
        rowScroll = () => {
          const maxTop = scroller.clientHeight - opener.getBoundingClientRect().height;
          const visibleTop = Math.max(0, Math.min(rowTop, maxTop));
          return Math.max(0, scroller.scrollTop + position() - visibleTop);
        };
        scroll = rowScroll();
      }
      const canRestore = (!key || !!opener) && (!scroller || scroller.scrollHeight - scroller.clientHeight >= scroll);
      const settled = returnReads.every(read => !!(read.error || (read.data && !read.restored)));
      if (!canRestore && !settled) return;
      restoring = false;
      if (scroller) scroller.scrollTop = scroll;
      opener?.focus({ preventScroll: true });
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
  const startStallRow = (stall: () => WorkStallRow) => {
    const key = () => stall().code ?? stall().taskId;
    return <LiveRow kind="task" state="waiting" stateLabel="Start stalled" code={stall().code ?? undefined} title={stall().title}
      stale={stale()} stallReturnKey={props.wall ? undefined : 'row:' + key()}
      onOpen={props.wall ? undefined : opener => openStallRow(key(), opener, recovery.scope())}
      facts={<WorkFacts before={<LiveStallReason reason={stall().reason} tone="danger" />}
        time={<LiveStallAge since={stall().since - offset()} />} />} />;
  };

  const figuresBlock = () => (
    <section class="live-figures" aria-label="Figures">
      <For each={figures()}>{f => (
        <FigureTile label={f.label} value={f.value} kind={f.kind ?? 'count'} of={f.of} sub={f.sub} trend={f.trend} trendLabel={f.trendLabel} alert={f.alert} stale={stale() || f.stale} />
      )}</For>
    </section>
  );

  return (
    <div ref={view} class="live" data-ui="live" data-wall={props.wall ? '' : undefined} data-stale={stale() ? '' : undefined}
      onFocusIn={rememberFocus} onFocusOut={cancelRestore} onPointerDown={cancelRestore} onKeyDown={cancelRestore} onWheel={cancelRestore}>
      <header class="live-bar">
        <Show when={props.wall}><b class="brand">Fleet live</b></Show>
        <StatusPill state={pill().state} text={pill().text} more={pill().more} at={pill().at}
          onOpen={pill().state === 'stalled' ? (props.wall ? undefined : openStalls) : pill().host ? open('/system') : undefined} />
        <span class="grow" />
        <Show when={pill().state !== 'stalled' && stalls.data && !stalls.restored}><LiveStallCount count={stallByTask().size} /></Show>
        <Show when={props.wall}>
          <span class="live-focus muted">focus: {focus()}</span>
          <time class="live-clock mono">{wallClock()}</time>
        </Show>
      </header>
      <BalanceSummary passive={props.wall} />
      <Show when={hostsOp.error && !hostsOp.data}><ErrorBanner text={`Hosts did not load: ${hostsOp.error}`} onRetry={hostsOp.reload} /></Show>
      <Show when={stalls.error}><ErrorBanner text="Current task stalls could not be confirmed." onRetry={stalls.reload} /></Show>
      <Show when={startStalls().length}>
        <section class="live-start-stalls" aria-label="Start stalls">
          <h2 class="live-h">Start stalls</h2>
          <ul class="live-list">
            <For each={feed(startStalls())} keyed={stall => stall.taskId}>{startStallRow}</For>
          </ul>
        </section>
      </Show>
      <div class="live-cols">
        <div class="live-main">
          <LiveIndices data={indices.data} error={Boolean(indices.error)} stale={stale()} recentWorkExpired={recentWorkExpired()} retry={indices.reload}
            wall={props.wall} initial={chartSelection} onSelection={selection => { chartSelection = selection; }} />
          {figuresBlock()}
          <section class="live-hosts" aria-label="Hosts">
            <h2 class="live-h">Hosts · worker slots · 24h runs <span class="mono">{bands().length || ''}</span></h2>
            <Show when={hostsOp.data} fallback={<><HostBand name="Loading" state="loading" /><HostBand name="Loading" state="loading" /></>}>
              <Show when={bands().length} fallback={<Empty text="No hosts yet. Register a host to run agents on it." action={props.wall ? undefined : <Button label="System › Hosts" icon="panels-top-left" onClick={() => go('/hosts')} />} />}>
                <For each={bands()} keyed={b => b.id}>{b => <HostBand {...b().props} />}</For>
              </Show>
            </Show>
          </section>
        </div>
        <aside class="live-side" aria-label="Now">
          <Show when={projectRows().length}>
            <section aria-label="Projects now">
              {head('Projects · now', projectRows().length, '/projects')}
              <ul class="live-list">
                <For each={feed(projectRows())}>{p => <LiveRow kind="project" name={p.name} running={p.running} open={p.open} queued={p.queued} done={p.done} trend={p.trend} trendLabel="tasks done, last 24 hours" stale={stale()} onOpen={p.id ? open(`/projects/${encodeURIComponent(p.id)}`) : undefined} />}</For>
              </ul>
            </section>
          </Show>
          <Show when={work().length || (!props.wall && recovery.state().value.open)}>
            <section aria-label="In work">
              {head('In work', work().length, '/tasks')}
              <Show when={!props.wall}>
                <RecoveryPanel rows={stalls.data?.recovery ?? []}
                  ready={prefsRead.value && stalls.state === 'current' && !stalls.error && !stalls.restored} reload={stalls.reload}
                  page={recovery} />
              </Show>
              <ul class="live-list">
                <For each={feed(work())} keyed={t => t.id}>{row => {
                  const task = () => row().task;
                  const stall = () => row().stall;
                  const path = () => `/tasks/${encodeURIComponent(row().code ?? row().id)}`;
                  return <LiveRow kind="task" state={taskWorkLife(task() ?? { state: 'waiting' })} code={row().code ?? undefined}
                    title={row().title} workStatus={liveWorkStatus(task()?.runBudgetRuns, runWorkText(task()?.runWork, now()))} stale={stale()} returnKey={path()}
                    stallReturnKey={props.wall ? undefined : 'row:' + (row().code ?? row().id)}
                    onOpen={props.wall ? undefined : opener => {
                      const id = row().code ?? row().id;
                      if (stall()) openStallRow(id, opener, recovery.scope());
                      else go(path());
                    }}
                    facts={<WorkFacts attempts={task()?.executions} attemptsFence={attemptsFence()} lastAt={timeAt(task()?.lastStartedAt ?? task()?.activeStartedAt) - offset()}
                      workAt={timeAt(task()?.startedAt) - offset()} workFence={workFence()} agent={task()?.agent ?? task()?.lastAgent}
                      state={task() ? { label: taskWorkLabel(task()!), at: timeAt(task()?.stateAt) - offset() } : undefined}
                      before={<Show when={stall()} keyed>{item => <LiveStallReason reason={liveStallReason(item)} tone={item.kind === 'question' ? 'attention' : 'danger'} />}</Show>}
                      time={stall() ? <LiveStallAge since={stall()!.since - offset()} /> : undefined} />} />;
                }}</For>
              </ul>
            </section>
          </Show>
          <Show when={delivery().length}>
            <section aria-label="Delivery">
              {head('Delivery', delivery().length, '/delivery')}
              <ul class="live-list">
                <For each={feed(delivery())} keyed={d => `${d.repo}#${d.number}`}>{dd => { const d = dd(); return <LiveRow kind="delivery" tone={(states.delivery[d.stage]?.tone ?? 'neutral') as Tone} code={`#${d.number}`} title={d.title} stage={STAGE[d.stage] ?? 'pr_open'} trouble={d.stage.endsWith('failed')} stale={stale()} onOpen={open(`/delivery/${encodeURIComponent(`${d.repo.replace('/', '~')}~${d.number}`)}`)}
                  facts={<WorkFacts workAt={timeAt(d.opened) - offset()} state={{ label: states.delivery[d.stage]?.label ?? d.stage, at: timeAt(d.since) - offset() }} />} />; }}</For>
              </ul>
            </section>
          </Show>
          <Show when={routes().length || routesOp.error}>
            <section aria-label="Routes">
              <h2 class="live-h">Routes <span class="mono">{routesOp.data?.routes.length ?? ''}</span></h2>
              <Show when={!routesOp.error || routesOp.data} fallback={<ErrorBanner text="Route health could not be read." onRetry={props.wall ? undefined : () => routesOp.reload()} />}>
                <ul class="live-list">
                  <For each={routes()} keyed={r => r.key}>{rr => { const r = rr(); return <LiveRow kind="route" tone={r.tone} name={r.name} fact={r.fact} trouble={r.trouble} stale={stale() || !!routesOp.error} />; }}</For>
                </ul>
              </Show>
            </section>
          </Show>
          <Show when={ci().length}>
            <section aria-label="CI runners">
              <h2 class="live-h">CI runners <span class="mono">{ci().length}</span></h2>
              <ul class="live-list">
                <For each={ci()}>{r => <LiveRow kind="runner" name={r.name} fact={r.fact} trouble={r.trouble} stale={stale()} onOpen={open('/runners')} />}</For>
              </ul>
            </section>
          </Show>
          <Show when={events().length}>
            <section aria-label="Just now">
              {head('Just now', events().length, '/history')}
              <ul class="live-list"><HistoryRows entries={events()} still={props.wall} /></ul>
            </section>
          </Show>
        </aside>
      </div>
    </div>
  );
}

