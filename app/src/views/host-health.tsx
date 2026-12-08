import { createMemo, createSignal, For, Show } from 'solid-js';
import {
  DetailSection, HostHealthReadings, HostPressureDisclosure, HostPressureReadings,
  KvRow, cause, healthRange,
} from '../../../packages/ui/src/index.ts';
import type { ExecutionHostPressureReply, HostPressureWindow } from '../../../contracts/generated/ops.ts';
import { useOp } from '../store.ts';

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
  const [open, setOpen] = createSignal(false);
  return <HostPressureDisclosure host={props.host} window={props.window} onToggle={setOpen}>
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
  const windows = createMemo(() => props.pressure?.pressure ?? [], {
    equals: (a, b) => a.length === b.length && a.every((window, index) =>
      window.signal === b[index].signal && window.fromMs === b[index].fromMs && window.toMs === b[index].toMs),
  });
  return <>
    <Show when={props.reason || windows().length}>
      <DetailSection title={props.ci ? 'Failure' : 'Failure classification'}>
        <Show when={props.reason}><KvRow label="Reason" value={props.reason} /></Show>
        <For each={windows()}>{window =>
          <PressureWindow host={props.pressure?.hostId} window={window} systemRead={systemRead()} />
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
  const overlap = useOp('execution_host_pressure', () => props.started != null ? { executionId: props.id } : null, { every: 60_000 });
  return <WorkHealth pressure={overlap.error ? null : overlap.data}
    reason={props.reason || (props.problem ? cause(props.problem).text : undefined)} started={props.started} ended={props.ended} />;
}
