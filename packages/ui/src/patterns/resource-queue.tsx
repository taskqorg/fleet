import { For, Show } from 'solid-js';
import { DetailSection, Icon } from '../controls/primitives.tsx';
import { EntityCode } from '../controls/overlays.tsx';
import { Disclosure } from '../controls/tables.tsx';
import { LiveChevron } from '../controls/live-chevron.tsx';
import { StatusPill } from '../controls/status-pill.tsx';
import { bytes, clock, duration } from '../format.ts';
import styles from './resource-queue-style.ts';

export type ResourceQueueModel = {
  now: number;
  host: string | null;
  mode: 'enabled' | 'disabled' | 'unknown';
  offline: boolean;
  observedAt: number | null;
  remaining: { bytes: number; freshness: 'current' | 'last-observed' } | null;
  waitingCount: number | null;
  outsideCount: number | null;
  reservations: { id: string; taskCode: string | null }[];
  outsideReservations: number | null;
  releasedAt: number | null;
  requests: {
    id: string;
    code: string | null;
    title: string;
    workType: string | null;
    requestedBytes: number | null;
    // An uncertain demand can carry a recorded upper bound.
    estimateUncertain?: boolean;
    queuedAt: number | null;
    reason: string | null;
    condition: string | null;
  }[];
};

function Time(props: { at: number | null }) {
  return <Show when={props.at !== null} fallback="Unknown">
    <time class="mono" datetime={new Date(props.at!).toISOString()}>{clock(props.at!)}</time>
  </Show>;
}

export function ResourceQueue(props: { surface: 'live' | 'hosts'; model: ResourceQueueModel | null }) {
  const mode = () => {
    const m = props.model;
    if (m?.offline) return 'Connection lost · current permit mode unknown';
    if (m?.mode === 'enabled') return 'Automatic permits on';
    if (m?.mode === 'disabled') return 'Automatic permits off';
    return 'Permit mode unknown';
  };
  const availability = () => {
    const sample = props.model?.remaining;
    if (!sample) return 'Unknown';
    const amount = bytes(sample.bytes).text;
    if (sample.freshness === 'current' && !props.model?.offline) return amount;
    return <>Unknown · Last observed {amount} at <Time at={props.model?.observedAt ?? null} /></>;
  };

  return <div class="resource-queue" data-resource-queue={props.surface}>
    <style>{styles}</style>
    <DetailSection title={props.surface === 'live' ? 'Waiting for resources' : 'Resource queue'}>
      <Show when={props.model} fallback={<StatusPill state="unknown" text="Resource queue unavailable" />}>{model => <>
        <div class="rq-summary" role="status">
          <span>{mode()}</span>
          <span>Memory sample <Time at={model().observedAt} /></span>
        </div>
        <Show when={props.surface === 'hosts'}>
          <div class="rq-capacity">
            <strong>Available memory</strong>
            <span class="mono">{availability()}</span>
            <span class="mono rq-count" data-tip="Waiting requests"><Icon name="list-ordered" /> <span class="sr-only">Waiting requests </span>{model().waitingCount ?? 'Unknown'}</span>
          </div>
        </Show>
        <For each={model().reservations} keyed={reservation => reservation.id}>{reservation =>
          <div class="rq-holder">
            <span>{model().offline ? 'Last known reservation holder' : 'Reservation holder'}{' '}
              <Show when={reservation().taskCode} fallback="Unknown">{code => <EntityCode kind="task" form="code" code={code()} />}</Show>
            </span>
            <span>Since Unknown</span>
          </div>
        }</For>
        <Show when={model().outsideReservations}>{count =>
          <p class="rq-note">{count()} {count() === 1 ? 'reservation' : 'reservations'} outside your access</p>
        }</Show>
        <Show when={model().requests.length > 0 && !model().reservations.length && !model().outsideReservations && model().releasedAt === null}>
          <p class="rq-note">Reservation holder unknown.</p>
        </Show>
        <Show when={model().releasedAt !== null}>
          <p class="rq-note">Release confirmed <Time at={model().releasedAt} /></p>
        </Show>
        <For each={model().requests} keyed={request => request.id}>{item =>
          <Disclosure cls="rq-request" summary={<>
            <LiveChevron />
            <span class="rq-request-text">
              <span>{item().title}</span>
              <span class="rq-cause">{item().reason ?? 'Wait reason unknown'}</span>
            </span>
            <Show when={item().queuedAt !== null} fallback={<span class="muted">Unknown</span>}>
              <time class="mono muted" datetime={new Date(item().queuedAt!).toISOString()} aria-label="Time waiting">
                {duration(Math.max(0, model().now - item().queuedAt!) / 1000).text}
              </time>
            </Show>
          </>}>
            <div class="rq-detail">
              <dl>
                <dt>Task</dt><dd><Show when={item().code} fallback="Unknown">{code => <EntityCode kind="task" form="code" code={code()} />}</Show></dd>
                <dt>Work type</dt><dd>{item().workType ?? 'Unknown'}</dd>
                <dt>Requested memory</dt><dd>{(() => {
                  const requested = item().requestedBytes;
                  return requested === null ? 'Unknown'
                    : (item().estimateUncertain ? 'Upper bound ' : '') + bytes(requested).text;
                })()}</dd>
                <Show when={props.surface === 'live'}>
                  <dt>Host</dt><dd>{model().host ?? 'Unknown'}</dd>
                  <dt>Available memory</dt><dd>{availability()}</dd>
                </Show>
                <dt>Waiting since</dt><dd><Time at={item().queuedAt} /></dd>
                <dt>Continues when</dt><dd>{item().condition ?? 'Unknown'}</dd>
              </dl>
              <Show when={model().offline}><p class="muted">Current state unconfirmed.</p></Show>
            </div>
          </Disclosure>
        }</For>
        <Show when={model().outsideCount}>
          <p class="rq-note">{model().outsideCount} {model().outsideCount === 1 ? 'request' : 'requests'} outside your access</p>
        </Show>
        <Show when={model().waitingCount === 0 && model().mode !== 'unknown' && !model().offline}>
          <p class="rq-note">Queue clear.</p>
        </Show>
      </>}</Show>
    </DetailSection>
  </div>;
}
