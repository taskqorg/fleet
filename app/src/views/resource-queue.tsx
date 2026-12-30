import { For, Show, createMemo, type Accessor } from 'solid-js';
import { ResourceQueue, type ResourceQueueModel } from '../../../packages/ui/src/index.ts';
import type { HostResourceQueue, HostsResourceQueueRequest } from '../../../contracts/generated/ops.ts';
import { readAccessLost } from '../api.ts';
import { useOp } from '../store.ts';

export function ResourceQueues(props: {
  surface: 'live' | 'hosts';
  request: Accessor<HostsResourceQueueRequest | null>;
  now: number;
}) {
  // A host can accept a journal report without moving a task or execution row.
  // Use the same refresh cadence as Live's host readings.
  const read = useOp('hosts_resource_queue', props.request, { every: 5000, revalidate: true });
  const unavailable = () => readAccessLost(read.status) || read.state === 'signed-out';
  const historical = () => read.state !== 'current' || read.awaitingReply || read.stale || !!read.error;
  const hosts = createMemo(() => unavailable() ? [] : read.data?.hosts ?? []);
  const unconfigured = (): ResourceQueueModel | null => (
    !unavailable() && read.data?.unconfigured === true
      ? {
          host: null, now: props.now, mode: 'disabled', offline: historical(),
          observedAt: null, remaining: null, waitingCount: null, outsideCount: null,
          reservations: [], outsideReservations: null, releasedAt: null, requests: [],
        }
      : null
  );

  return <Show when={props.request() !== null}>
    <Show when={hosts().length > 0} fallback={<Show when={unconfigured() || props.surface === 'hosts' || read.error}>
      <ResourceQueue surface={props.surface} model={unconfigured()} />
    </Show>}>
      <For each={hosts()} keyed={host => host.hostId}>{host =>
        <ResourceQueue surface={props.surface} model={queueModel(host(), props.now, historical())} />
      }</For>
    </Show>
  </Show>;
}

function queueModel(host: HostResourceQueue, now: number, historical: boolean): ResourceQueueModel {
  const offline = historical || host.offline;
  const sample = host.sample;
  const current = !offline && sample?.freshUntil != null && sample.observedAt <= now && now < sample.freshUntil;
  return {
    host: host.host, now, mode: host.mode, offline,
    observedAt: sample?.observedAt ?? null,
    remaining: sample ? { bytes: sample.remainingBytes, freshness: current ? 'current' : 'last-observed' } : null,
    waitingCount: offline ? null : host.waitingCount ?? null,
    outsideCount: offline ? null : host.outsideCount ?? null,
    reservations: host.reservations.map(reservation => ({ id: reservation.id, taskCode: reservation.taskCode ?? null })),
    outsideReservations: offline ? null : host.outsideReservations ?? null,
    releasedAt: offline ? null : host.releasedAt ?? null,
    requests: host.requests.map(request => ({
      id: request.id, code: request.taskCode ?? null, title: request.title, workType: request.workType ?? null,
      requestedBytes: request.requestedBytes ?? null, estimateUncertain: request.estimateUncertain,
      queuedAt: request.queuedAt, reason: request.reason ?? null, condition: request.condition ?? null,
    })),
  };
}
