import { createEffect, createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import {
  Button, DetailHead, DetailSection, Disclosure, ErrorBanner, HostHealthReadings, InfiniteList, HostPressureDisclosure, HostPressureReadings,
  KvRow, Skeleton, StateBadge, cause, healthRange, type StateOf,
} from '../../../packages/ui/src/index.ts';
import type { DeliveryItem, ExecutionHostPressureReply, GitlabCiJob, HostPressureWindow } from '../../../contracts/generated/ops.ts';
import { readAccessLost } from '../api.ts';
import { denyGitlabJobList, useOp } from '../store.ts';
import { useHostName } from '../host-names.ts';
import { useOpPages } from '../op-pages.ts';

export function HostHealth(props: { host: string; now: number }) {
  const end = createMemo(() => Math.floor(props.now / 30_000) * 30_000);
  const read = useOp('host_health', () => ({ hostId: props.host, fromMs: end() - 600_000, toMs: end() }));
  const latest = createMemo<{ host: string; health: typeof read.data }>(previous => {
    if (read.error) return { host: props.host, health: null };
    if (read.data || previous?.host !== props.host) return { host: props.host, health: read.data };
    return previous;
  });
  return <HostHealthReadings health={latest().health} now={props.now} />;
}

function PressureMeasurements(props: { host: string; window: HostPressureWindow }) {
  const read = useOp('host_health', () => ({
    hostId: props.host, fromMs: props.window.fromMs, toMs: props.window.toMs,
  }));
  return <Show when={read.error || read.data && !read.data.points.length} fallback={
    <Show when={read.data} fallback={<p class="muted">Loading readings…</p>}>
      <HostPressureReadings points={read.data!.points} signal={props.window.signal} />
    </Show>
  }>
    <p class="muted">Host readings unavailable.</p>
  </Show>;
}

function PressureWindow(props: { host?: string; window: HostPressureWindow; systemRead: boolean }) {
  const hostName = useHostName();
  const [open, setOpen] = createSignal(false);
  return <HostPressureDisclosure host={props.host && hostName(props.host)} window={props.window} onToggle={setOpen}>
    <Show when={open() && props.systemRead && props.host} keyed>
      {host => <PressureMeasurements host={host} window={props.window} />}
    </Show>
  </HostPressureDisclosure>;
}

export function WorkHealth(props: {
  pressure?: ExecutionHostPressureReply | null;
  reason?: string | null;
  started?: number | null;
  ended?: number | null;
  ci?: boolean;
}) {
  const me = useOp('me', {});
  const systemRead = () => !!(me.data?.owner || me.data?.managesPeople);
  const windows = createMemo(() => {
    const occurrences = new Map<string, number>();
    const byKey = new Map<string, HostPressureWindow>();
    for (const window of props.pressure?.pressure ?? []) {
      const start = `${window.signal}:${window.fromMs}`;
      const n = (occurrences.get(start) ?? 0) + 1;
      occurrences.set(start, n);
      byKey.set(`${start}:${n}`, window);
    }
    return byKey;
  });
  return <>
    <Show when={props.reason || windows().size}>
      <DetailSection title={props.ci ? 'Failure' : 'Failure classification'}>
        <Show when={props.reason}><KvRow label="Reason" value={props.reason} /></Show>
        <For each={[...windows().keys()]}>{id =>
          <PressureWindow host={props.pressure?.hostId} window={windows().get(id)!} systemRead={systemRead()} />
        }</For>
      </DetailSection>
    </Show>
    <Show when={props.started != null && props.ended != null && props.ended >= props.started}>
      <DetailSection title="Timing">
        <KvRow label={props.ci ? 'Job time' : 'Run time'} value={<span class="num">{healthRange(props.started!, props.ended!)}</span>} />
      </DetailSection>
    </Show>
  </>;
}

export function ExecutionHealth(props: { id: string; reason?: string | null; problem?: string | null; started?: number | null; ended?: number | null }) {
  const overlap = useOp('execution_host_pressure', () => ({ executionId: props.id }), { every: 60_000 });
  return <WorkHealth pressure={overlap.error ? null : overlap.data}
    reason={props.reason || (props.problem ? cause(props.problem).text : overlap.data?.failureReason)}
    started={props.started ?? overlap.data?.startedAt} ended={props.ended ?? overlap.data?.endedAt} />;
}


function CiJobState(props: { state: StateOf<'execution'> | 'skipped'; unconfirmed?: boolean; compact?: boolean }) {
  return <>{props.state === 'skipped'
    ? <StateBadge family="botRun" state="skipped" compact={props.compact} />
    : <StateBadge family="execution" state={props.state} compact={props.compact} unconfirmed={props.unconfirmed}
      reason={props.unconfirmed ? 'Current job status unavailable' : undefined} />}</>;
}

export function CiJobHealth(props: {
  title: string;
  workflow?: string;
  state: StateOf<'execution'> | 'skipped';
  unconfirmed?: boolean;
  reason?: string;
  started?: number | null;
  ended?: number | null;
  pressure?: ExecutionHostPressureReply | null;
  source?: { url: string; label: string };
}) {
  let detail: HTMLElement | undefined;
  let fallback: HTMLElement | null;
  onCleanup(() => {
    if (!detail?.contains(document.activeElement)) return;
    queueMicrotask(() => {
      if (fallback?.isConnected && document.activeElement === document.body) fallback.focus({ preventScroll: true });
    });
  });
  return <article ref={el => {
    detail = el;
    queueMicrotask(() => { fallback = el.closest('[data-ci-jobs]'); });
  }} class="detail" aria-label="CI job detail">
    <DetailHead title={props.title} aside={props.workflow}
      state={<CiJobState state={props.state} unconfirmed={props.unconfirmed} />} />
    <WorkHealth ci pressure={props.pressure} reason={props.reason} started={props.started} ended={props.ended} />
    <Show when={props.source}><a class="row-link" href={props.source!.url} target="_blank" rel="noopener">{props.source!.label}</a></Show>
  </article>;
}

const gitlabStates: Record<string, StateOf<'execution'> | 'skipped'> = {
  canceled: 'cancelled', failed: 'failed', running: 'running', success: 'succeeded', skipped: 'skipped',
};
const gitlabFailureReasons: Record<string, string> = {
  job_execution_timeout: 'Timed out',
  server_timeout_running: 'Timed out',
  stuck_or_timeout_failure: 'Stuck or timed out',
  runner_system_failure: 'Runner failed',
  script_failure: 'Script failed',
};

export function GitlabCIJobs(props: { item: DeliveryItem }) {
  const [open, setOpen] = createSignal(false);
  const pipeline = useOp('gitlab_ci_pipeline', () => open() ? {
    projectId: props.item.projectId, repo: props.item.repo, host: props.item.host!,
    number: props.item.number, headSha: props.item.headSha!,
  } : null, { every: 60_000 });
  const visible = () => readAccessLost(pipeline.status) || pipeline.status === 409 ? null : pipeline.data;
  return <section data-ci-jobs tabindex={-1}><Disclosure summary="CI jobs" onToggle={setOpen}>
    <Show when={open()}>
      <Show when={visible()?.pipelineId} keyed fallback={<Show when={!pipeline.error}>
        <Show when={visible()} fallback={<Skeleton rows={2} />}>
          <p class="muted">No head pipeline observed for this merge request.</p>
        </Show>
      </Show>}>
        {id => <GitlabPipelineJobs item={props.item} pipelineId={id} />}
      </Show>
      <Show when={pipeline.error}><ErrorBanner text="CI pipeline unavailable." onRetry={pipeline.reload} /></Show>
    </Show>
  </Disclosure></section>;
}

function GitlabPipelineJobs(props: { item: DeliveryItem; pipelineId: number }) {
  const [selected, setSelected] = createSignal<number>();
  const scope = () => ({
    projectId: props.item.projectId, repo: props.item.repo, host: props.item.host!,
    pipelineId: props.pipelineId, headSha: props.item.headSha!,
  });
  const jobPage = useOpPages('gitlab_ci_jobs', scope, {
    page: reply => ({ rows: reply.jobs, next: reply.nextPage ?? null }),
    after: page => ({ page }),
    key: job => String(job.id),
    opts: { every: 60_000 },
  });
  const jobs = jobPage.first;
  createEffect(() => readAccessLost(jobs.status), denied => {
    if (denied) setSelected(undefined);
  });
  const firstIds = createMemo(() => new Set(jobs.data?.jobs.map(job => job.id)));
  const byId = createMemo(() => new Map(jobPage.pages.rows.map(job => [job.id, job])));
  return <>
    <Show when={!readAccessLost(jobs.status) && jobs.data} fallback={<Show when={!jobs.error}><Skeleton rows={2} /></Show>}>
      <InfiniteList pages={jobPage.pages} label="CI jobs" endLabel="Older jobs">
        <Show when={byId().size} fallback={<p class="muted">No jobs observed for this pipeline.</p>}>
          <For each={[...byId().keys()]}>{id =>
            <GitlabJobRow item={props.item} job={byId().get(id)!} older={!firstIds().has(id)} pageStale={jobs.stale || !!jobs.error}
              selected={selected() === id} onSelect={() => setSelected(selected() === id ? undefined : id)}
              onDenied={status => denyGitlabJobList(scope(), status)} />
          }</For>
        </Show>
      </InfiniteList>
    </Show>
    <Show when={jobs.error}><ErrorBanner text="CI jobs unavailable." onRetry={jobs.reload} /></Show>
  </>;
}

function GitlabJobRow(props: {
  item: DeliveryItem; job: GitlabCiJob; older: boolean; pageStale: boolean; selected: boolean; onSelect: () => void;
  onDenied: (status: number) => void;
}) {
  const terminal = (job: GitlabCiJob) => ['success', 'failed', 'canceled', 'skipped'].includes(job.status);
  const mutable = () => props.older && !terminal(props.job);
  // OR-65 keeps older pages as snapshots. Read mutable jobs by ID so refreshes preserve the list position.
  const live = useOp('ci_job_host_pressure', () => props.selected || mutable() ? {
    projectId: props.item.projectId, repo: props.item.repo, host: props.item.host!, jobId: props.job.id,
  } : null, { every: 60_000 });
  createEffect(() => live.status, status => {
    if (status != null && readAccessLost(status)) props.onDenied(status);
  });
  const exact = createMemo(() => {
    const job = live.data?.gitlabJob;
    if (!job || readAccessLost(live.status)) return undefined;
    if (terminal(job) !== terminal(props.job)) return terminal(job) ? job : undefined;
    if (!props.older && (live.error || live.stale)) return undefined;
    return (job.observedAt ?? 0) >= (props.job.observedAt ?? 0) ? job : undefined;
  });
  const job = () => exact() ?? props.job;
  const state = () => gitlabStates[job().status] ?? 'waiting';
  const unconfirmed = () => !terminal(job()) && (exact() ? !!live.error || live.stale : props.older || props.pageStale);
  const pressure = createMemo(() => {
    const evidence = live.data;
    const current = job();
    const start = current.startedAt, end = current.endedAt;
    if (!evidence || live.error || live.stale || start == null || (terminal(current) && end == null)) return null;
    const windows = evidence.pressure.map(window => ({
      ...window, fromMs: Math.max(window.fromMs, start), toMs: Math.min(window.toMs, end ?? Infinity),
    })).filter(window => window.toMs >= window.fromMs);
    return { ...evidence, pressure: windows };
  });
  const reason = () => {
    const recorded = job().failureReason;
    return state() === 'failed' ? (recorded ? gitlabFailureReasons[recorded] ?? recorded : 'Failed') : undefined;
  };
  return <>
    <KvRow label={job().name} value={<>
      <CiJobState state={state()} compact unconfirmed={unconfirmed()} />
      <Button label={`Job details for ${job().name}`} icon="chevron-right" iconOnly kind="quiet"
        expanded={props.selected} onClick={props.onSelect} />
    </>} />
    <Show when={props.selected && !readAccessLost(live.status)}>
      <CiJobHealth title={job().name} state={state()} unconfirmed={unconfirmed()} started={job().startedAt} ended={job().endedAt}
        reason={reason()} pressure={pressure()}
        source={{ url: `https://${props.item.host}/${props.item.repo}/-/jobs/${job().id}`, label: 'Open on GitLab' }} />
    </Show>
  </>;
}
