import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { TaskRow, WorkStallRow } from '../../../contracts/generated/ops.ts';
import {
  AgeChip, Button, Disclosure, ErrorBanner, Icon, LiveChevron, LiveRow, WorkFacts, duration, lifeOf, states, timeOf,
  type IconName, type Life,
} from '../../../packages/ui/src/index.ts';
import { isStartStall, liveStallCause } from '../live-stall.ts';
import { isLiveTaskActive } from '../live-project-counts.ts';
import { liveWorkStatus, runWorkText, taskWait } from '../task-facts.ts';

type WorkTask = Pick<TaskRow, 'state'> & Partial<TaskRow>;
type StallBucket = { key: string; label: string; icon: IconName; order: number };

const lifeOfTask = (state: string): Life => (lifeOf.task as Record<string, Life>)[state] ?? 'queued';
const timeAt = (s: string | null | undefined) => timeOf(s, NaN);

function taskDot(t: WorkTask | undefined): { state: Life; stateLabel?: string } {
  if (!t) return { state: 'queued', stateLabel: states.task.waiting.label };
  if (isLiveTaskActive(t) && !t.asksYou) return { state: 'working' };
  const wait = taskWait(t);
  return wait ? { state: wait.life, stateLabel: wait.label } : { state: lifeOfTask(t.state) };
}

function summarizeStallReason(cause: string, raw: string, fallback: string): string {
  const lower = raw.toLowerCase();
  if (cause === 'recovery_exhausted') {
    const mins = raw.match(/(\d+)-minute recovery lease expired/i);
    return mins ? `Recovery expired · ${mins[1]}m` : 'Recovery expired';
  }
  if (lower.includes('browser zoom') && lower.includes('unavailable')) return 'Browser zoom unavailable';
  if (lower.includes('swap') && (lower.includes('unavailable') || lower.includes('disposable-executor-replay-with-swap'))) return 'Swap test unavailable';
  if (lower.includes('telemetry_query') || (lower.includes('telemetry') && lower.includes('unavailable'))) return 'Telemetry unavailable';
  if (lower.includes('external-check-capture-readback') || (lower.includes('external') && lower.includes('reader'))) return 'External proof missing';
  if (lower.includes('legend') && (lower.includes('390') || lower.includes('mobile'))) return 'Mobile legend mismatch';
  if (lower.includes('without an affirmative live check')) return 'No passing live check';
  const missingCap = raw.match(/Missing capability:\s*([^\s.]+)/i);
  if (missingCap) return `Missing ${missingCap[1]}`;
  const first = raw.split(/\.\s+/)[0]?.replace(/\.$/, '').trim();
  return first || fallback;
}

function classifyStall(stall: WorkStallRow): { bucket: StallBucket; shortReason: string; refusals: string[] } {
  const cause = stall.cause ?? 'other';
  const [mainPart, refusalPart] = (stall.reason ?? '').split(' · Host refusals: ');
  const refusals = refusalPart
    ? refusalPart.split(' · ').map(s => s.trim()).filter(Boolean)
    : [];
  const raw = (mainPart ?? '')
    .replace(/^(?:The delivered task cannot be closed|Waiting for a passing live check) since .*?UTC:\s*/i, '')
    .trim();
  const lower = (cause + ' ' + raw).toLowerCase();
  const shortReason = summarizeStallReason(cause, raw, liveStallCause(stall).text);
  if (cause === 'recovery_exhausted') {
    return { bucket: { key: 'recovery', label: 'Recovery', icon: 'rotate-ccw', order: 3 }, shortReason, refusals };
  }
  if (lower.includes('layout') || lower.includes('legend') || lower.includes('390 px') || lower.includes('mobile')) {
    return { bucket: { key: 'layout', label: 'Layout', icon: 'panel-left-open', order: 2 }, shortReason, refusals };
  }
  if (cause === 'start_permission' || cause === 'start_access' || cause === 'start_refused' ||
      lower.includes('missing capability') || lower.includes('no access or no tool') ||
      lower.includes('unavailable') || lower.includes('telemetry_query') || lower.includes('zoom') || lower.includes('swap')) {
    return { bucket: { key: 'tools', label: 'Tools / access', icon: 'shield', order: 0 }, shortReason, refusals };
  }
  if (cause === 'delivery_proof' || lower.includes('live check') || lower.includes('proof') || lower.includes('no passing') || lower.includes('result')) {
    return { bucket: { key: 'result', label: 'No result', icon: 'hourglass', order: 1 }, shortReason, refusals };
  }
  const c = liveStallCause(stall);
  return { bucket: { key: c.key, label: c.text, icon: 'triangle-alert', order: 4 }, shortReason, refusals };
}

function waitingKind(task: WorkTask): { kind: 'ask' | 'accept' | 'verify'; order: number; label: string } {
  if (task.asksYou || task.openQuestions || task.waitReason === 'question') {
    return { kind: 'ask', order: 0, label: 'Answer' };
  }
  if (task.outcome?.state === 'delivered' && task.outcome.proof === 'cannot_be_proven') {
    return { kind: 'verify', order: 2, label: 'Test evidence incomplete' };
  }
  if (task.waitReason === 'delivered') {
    return { kind: 'accept', order: 1, label: 'Acceptance' };
  }
  const wait = taskWait(task);
  if (task.outcome?.state === 'delivered' && task.outcome.proof !== 'proven') {
    return { kind: 'verify', order: 2, label: 'Awaiting delivery proof' };
  }
  return { kind: 'verify', order: 2, label: wait?.label ?? 'Waiting' };
}

function formatStallAge(ms: number) {
  const secs = Math.max(0, Math.floor(ms / 1000));
  if (secs >= 3600) {
    const h = Math.floor(secs / 3600);
    const m = Math.floor((secs % 3600) / 60);
    return `${h}h ${String(m).padStart(2, '0')}m`;
  }
  return duration(secs).text;
}

export function LiveWorkSection(p: {
  heading: JSX.Element;
  wall: boolean;
  now: number;
  offset: number;
  stale: boolean;
  tasks: readonly TaskRow[];
  taskById: ReadonlyMap<string, TaskRow>;
  stalls: readonly WorkStallRow[];
  stallsError: string | null;
  liveTasksError: string | null;
  onRetryStalls: () => void;
  onRetryTasks: () => void;
  attemptsFence?: number;
  workFence?: number;
  relatedTask?: string;
  onOpenTask: (path: string, opener?: HTMLButtonElement) => void;
  onOpenStall: (key: string, opener: HTMLButtonElement) => void;
  recoveryPanel?: JSX.Element;
}) {
  const [selectedCause, setSelectedCause] = createSignal<string | null>(null);
  const [pickedTaskId, setPickedTaskId] = createSignal<string | null>(null);

  const running = createMemo(() => p.tasks.filter(t => isLiveTaskActive(t)));
  const runningIds = createMemo(() => new Set(running().map(t => t.id)));

  const stalledItems = createMemo(() => {
    const list = p.stalls.map(stall => {
      const { bucket, shortReason, refusals } = classifyStall(stall);
      const ageMs = Math.max(0, p.now - stall.since);
      return { stall, task: p.taskById.get(stall.taskId), bucket, shortReason, refusals, ageMs };
    });
    return list.toSorted((a, b) => a.bucket.order - b.bucket.order || b.ageMs - a.ageMs);
  });
  const stalledIds = createMemo(() => new Set(stalledItems().map(item => item.stall.taskId)));
  const maxStallMs = createMemo(() => Math.max(1, ...stalledItems().map(item => item.ageMs)));

  const causeBuckets = createMemo(() => {
    const map = new Map<string, { bucket: StallBucket; items: ReturnType<typeof stalledItems> }>();
    for (const item of stalledItems()) {
      const existing = map.get(item.bucket.key);
      if (existing) existing.items.push(item);
      else map.set(item.bucket.key, { bucket: item.bucket, items: [item] });
    }
    return [...map.values()].toSorted((a, b) => a.bucket.order - b.bucket.order || b.items.length - a.items.length);
  });

  const nonRunningNonStalled = createMemo(() => p.tasks.filter(t => !runningIds().has(t.id) && !stalledIds().has(t.id)));
  const notStarted = createMemo(() => nonRunningNonStalled().filter(t =>
    (t.state === 'queued' || t.state === 'paused' || t.state === 'held') && !(t.executions > 0) && !t.openQuestions));
  const notStartedIds = createMemo(() => new Set(notStarted().map(t => t.id)));
  const waiting = createMemo(() => nonRunningNonStalled()
    .filter(t => !notStartedIds().has(t.id))
    .toSorted((a, b) => waitingKind(a).order - waitingKind(b).order));

  const queuedCount = createMemo(() => notStarted().filter(t => t.state === 'queued').length);
  const pausedCount = createMemo(() => notStarted().length - queuedCount());

  const visibleStalled = createMemo(() => {
    const cause = selectedCause();
    return cause ? stalledItems().filter(item => item.bucket.key === cause) : stalledItems();
  });
  const workDiagnostics = createMemo(() => {
    const rows: { code: string; text: string }[] = [];
    const seen = new Set<string>();
    for (const task of [...running(), ...visibleStalled().map(i => i.task).filter((t): t is TaskRow => !!t), ...waiting()]) {
      if (seen.has(task.id)) continue;
      seen.add(task.id);
      const text = liveWorkStatus(task.runBudgetRuns, runWorkText(task.runWork, p.now));
      if (text) rows.push({ code: task.code ?? task.id, text });
    }
    return rows;
  });

  const visibleRefusals = createMemo(() => {
    const seen = new Set<string>();
    const list: string[] = [];
    for (const item of visibleStalled()) {
      for (const r of item.refusals) {
        if (!seen.has(r)) {
          seen.add(r);
          list.push(r);
        }
      }
    }
    return list;
  });

  const openTaskRow = (task: TaskRow) => {
    const path = `/tasks/${encodeURIComponent(task.code ?? task.id)}`;
    return p.wall ? undefined : (opener: HTMLButtonElement) => p.onOpenTask(path, opener);
  };

  return <section aria-label="In work" class="iwnew">
    {p.heading}
    {p.recoveryPanel}
    <Show when={p.stallsError}>
      <div class="live-stall-error"><ErrorBanner text="Current task stalls could not be confirmed." onRetry={p.wall ? undefined : p.onRetryStalls} /></div>
    </Show>
    <Show when={p.liveTasksError}>
      <ErrorBanner text="In work could not be read completely." onRetry={p.wall ? undefined : p.onRetryTasks} />
    </Show>

    <Show when={running().length > 0}>
      <div class="iwhead"><strong>Running</strong> <span class="mono">{running().length}</span></div>
      <ul class="live-list">
        <For each={running()} keyed={t => t.id}>{task => {
          const path = () => `/tasks/${encodeURIComponent(task().code ?? task().id)}`;
          return <LiveRow kind="task" group="run" related={!!p.relatedTask && task().code === p.relatedTask}
            state={taskDot(task()).state} stateLabel={taskDot(task()).stateLabel}
            code={task().code ?? undefined} title={task().title} stale={p.stale}
            returnKey={path()} stallReturnKey={p.wall ? undefined : 'row:' + (task().code ?? task().id)}
            onOpen={openTaskRow(task())}
            facts={<WorkFacts attempts={task().executions} attemptsFence={p.attemptsFence}
              lastAt={timeAt(task().lastStartedAt ?? task().activeStartedAt) - p.offset}
              workAt={timeAt(task().startedAt) - p.offset} workFence={p.workFence}
              agent={task().agent ?? task().lastAgent} />} />;
        }}</For>
      </ul>
    </Show>

    <Show when={stalledItems().length > 0 || waiting().length > 0}>
      <div class="iwhead">
        <strong>Stalled &amp; waiting</strong> <span class="mono">{stalledItems().length + waiting().length}</span>
        <Show when={stalledItems().length > 0}>
          <span class="iwcounts"><span class="hot">{stalledItems().length} stalled</span></span>
        </Show>
      </div>

      <Show when={causeBuckets().length > 0}>
        <div class="causeband">
          <For each={causeBuckets()} keyed={c => c.bucket.key}>{group => {
            const active = () => selectedCause() === group().bucket.key;
            return <Button kind="quiet" cls="causeunit" pressed={active()}
              label={`${group().items.length} ${group().bucket.label}`}
              onClick={() => { setPickedTaskId(null); setSelectedCause(active() ? null : group().bucket.key); }}>
              <span class="mini" aria-hidden="true">
                <For each={group().items} keyed={i => i.stall.taskId}>{item => {
                  const pct = () => Math.max(12, Math.round((item().ageMs / maxStallMs()) * 100));
                  return <span title={`${item().stall.code ?? ''} · ${item().shortReason}`}
                    onPointerEnter={() => setPickedTaskId(item().stall.taskId)}
                    onPointerLeave={() => setPickedTaskId(null)}>
                    <i style={{ height: pct() + '%' }} />
                  </span>;
                }}</For>
              </span>
              <span class="mono">{group().items.length}</span>
              <span>{group().bucket.label}</span>
            </Button>;
          }}</For>
        </div>
      </Show>

      <Show when={visibleStalled().length > 0}>
        <ul class="live-list">
          <For each={visibleStalled()} keyed={item => item.stall.taskId}>{(item, idx) => {
            const stall = () => item().stall;
            const task = () => item().task;
            const key = () => stall().code ?? stall().taskId;
            const start = () => isStartStall(stall());
            const pct = () => Math.max(6, Math.round((item().ageMs / maxStallMs()) * 100));
            const sep = () => idx() > 0 && visibleStalled()[idx() - 1].bucket.key !== item().bucket.key;
            const workDiag = () => liveWorkStatus(task()?.runBudgetRuns, runWorkText(task()?.runWork, p.now));
            return <LiveRow kind="task" group="check" causeSep={sep()}
              cls={pickedTaskId() === stall().taskId ? 'highlight' : undefined}
              related={!!p.relatedTask && stall().code === p.relatedTask}
              state={start() ? 'waiting' : taskDot(task()).state}
              stateLabel={start() ? 'Start stalled' : taskDot(task()).stateLabel}
              code={stall().code ?? undefined} title={stall().title} stale={p.stale}
              returnKey={!stall().code ? undefined : `/tasks/${encodeURIComponent(stall().code!)}`}
              stallReturnKey={p.wall ? undefined : 'row:' + key()}
              onOpen={p.wall ? undefined : opener => p.onOpenStall(key(), opener)}
              workStatus={<span class="iwstate" title={[stall().reason, workDiag()].filter(Boolean).join(' · ') || undefined}><span class="reason">
                <span class="ii" aria-hidden="true"><Icon name={item().bucket.icon} /></span>
                <span>{item().shortReason}</span>
              </span></span>}
              facts={<WorkFacts attempts={task()?.executions} attemptsFence={p.attemptsFence}
                time={<span class="stall-since">
                  <span class="duration" aria-hidden="true"><i style={{ width: pct() + '%' }} /></span>
                  <span class="sr-only">Stalled for </span>
                  <time class="chip-age" datetime={new Date(stall().since - p.offset).toISOString()}>{formatStallAge(item().ageMs)}</time>
                </span>} />} />;
          }}</For>
        </ul>
        <Show when={visibleRefusals().length > 0 && p.wall}>
          <p class="stall-details-sum">Host refusals: {visibleRefusals().join(' · ')}</p>
        </Show>
        <Show when={visibleRefusals().length > 0 && !p.wall}>
          <Disclosure cls="unit" summary={<><LiveChevron /><span class="stall-details-sum">Host refusals · {visibleRefusals().length}</span><span class="end" /></>}>
            <ul class="stall-refusals"><For each={visibleRefusals()}>{line => <li>{line}</li>}</For></ul>
          </Disclosure>
        </Show>
      </Show>

      <Show when={waiting().length > 0}>
        <div class="waitnote">Waiting <span class="mono">{waiting().length}</span></div>
        <ul class="live-list">
          <For each={waiting()} keyed={t => t.id}>{task => {
            const wk = () => waitingKind(task());
            const path = () => `/tasks/${encodeURIComponent(task().code ?? task().id)}`;
            return <LiveRow kind="task" group={wk().kind} related={!!p.relatedTask && task().code === p.relatedTask}
              state={taskDot(task()).state} stateLabel={taskDot(task()).stateLabel}
              code={task().code ?? undefined} title={task().title} stale={p.stale}
              returnKey={path()} stallReturnKey={p.wall ? undefined : 'row:' + (task().code ?? task().id)}
              onOpen={openTaskRow(task())}
              workStatus={wk().kind === 'verify' ? <span class="iwstate"><span class="iwchip verify">
                <span class="ii" aria-hidden="true"><Icon name="hourglass" /></span>
                <span>{wk().label}</span>
              </span></span> : undefined}
              facts={<span class="row-facts" data-ui="row-facts">
                <Show when={wk().kind === 'ask'}>
                  <span class="iwchip ask"><span class="ii" aria-hidden="true"><Icon name="message-circle-question" /></span>Answer</span>
                </Show>
                <Show when={wk().kind === 'accept'}>
                  <span class="iwchip accept"><span class="ii" aria-hidden="true"><Icon name="circle-check" /></span>Acceptance</span>
                </Show>
                <WorkFacts attempts={task().executions} attemptsFence={p.attemptsFence}
                  lastAt={timeAt(task().lastStartedAt ?? task().activeStartedAt) - p.offset}
                  workAt={timeAt(task().startedAt) - p.offset} workFence={p.workFence}
                  agent={task().agent ?? task().lastAgent} />
              </span>} />;
          }}</For>
        </ul>
      </Show>
    </Show>

    <Show when={notStarted().length > 0}>
      <div class="iwhead">
        <strong>Not started</strong> <span class="mono">{notStarted().length}</span>
        <span class="iwcounts">{[queuedCount() ? `${queuedCount()} queued` : '', pausedCount() ? `${pausedCount()} paused` : ''].filter(Boolean).join(' · ')}</span>
      </div>
      <ul class="live-list">
        <For each={notStarted()} keyed={t => t.id}>{task => {
          const paused = () => task().state !== 'queued';
          const path = () => `/tasks/${encodeURIComponent(task().code ?? task().id)}`;
          return <LiveRow kind="task" group={paused() ? 'hold' : 'queue'} related={!!p.relatedTask && task().code === p.relatedTask}
            state={paused() ? 'stopped' : 'queued'} stateLabel={paused() ? 'Paused' : 'Queued'}
            code={task().code ?? undefined} title={task().title} stale={p.stale}
            returnKey={path()} stallReturnKey={p.wall ? undefined : 'row:' + (task().code ?? task().id)}
            onOpen={openTaskRow(task())}
            facts={<span class="row-facts" data-ui="row-facts">
              <span class={['iwchip', paused() ? 'hold' : 'queue']}>
                <span class="ii" aria-hidden="true"><Icon name={paused() ? 'circle-pause' : 'list'} /></span>
                <span>{paused() ? 'Paused' : 'Queued'}</span>
              </span>
              <span class="fact" data-tip={paused() ? 'Paused for' : 'Queued for'}>
                <AgeChip t={timeAt(task().stateAt ?? task().createdAt) - p.offset} />
              </span>
            </span>} />;
        }}</For>
      </ul>
    </Show>

    <Show when={workDiagnostics().length > 0 && !p.wall}>
      <Disclosure cls="unit" summary={<><LiveChevron /><span class="stall-details-sum">Run diagnostics</span><span class="end mono">{workDiagnostics().length}</span></>}>
        <ul class="stall-refusals">
          <For each={workDiagnostics()}>{row => <li>{row.code} · {row.text}</li>}</For>
        </ul>
      </Disclosure>
    </Show>
  </section>;
}
