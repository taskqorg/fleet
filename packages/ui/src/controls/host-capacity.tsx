import { createMemo, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { HostRow, LiveHostHistoryReply, LiveHostHourly, RunnerRun } from '../../../../contracts/generated/ops.ts';
import { LiveChevron } from './live-chevron.tsx';
import { hostActivityBucket } from './host-activity.ts';
import { HostTimeline } from './host-timeline.tsx';
import { DataTable } from './tables.tsx';
import { Button, HarnessMark } from './primitives.tsx';
import { LiveHourlyBars, liveBarScales, type LiveHourCursor } from './live-hourly-bars.tsx';
import type { HostBandProps } from './host-band.tsx';

const harnessColumns = ['codex', 'claude', 'antigravity'] as const;

export function HostCapacity(p: {
  heading?: JSX.Element;
  cursor: LiveHourCursor;
  onInspectStarts?: (hostId: string, hourly: () => LiveHostHourly | undefined, hour: number, preview: boolean) => void;
  hourly: (hostId: string) => () => LiveHostHourly | undefined;
  resources: (host: () => HostRow, hourly: () => LiveHostHourly | undefined, info: boolean) => JSX.Element;
  band: (id: string) => HostBandProps | undefined;
  names: ReadonlyMap<string, string>;
  stateFor: (host: HostRow, online: boolean, now: number) => { text: string; tone: string };
  runs: readonly RunnerRun[];
  partial: boolean;
  hosts: readonly HostRow[];
  history: LiveHostHistoryReply | null;
  recordedFrom: number;
  relatedTask?: string;
  onRelatedTask?: (code?: string) => void;
  focused?: boolean;
  fresh: (host: HostRow) => boolean;
  now: number;
  stale: boolean;
  historyStale: boolean;
  passive: boolean;
  opened?: string;
  onOpened: (id?: string) => void;
}) {
  const namedOrder = [...p.names.keys()];
  const order = (id: string) => namedOrder.includes(id) ? namedOrder.indexOf(id) : namedOrder.length;
  const hosts = () => p.hosts.toSorted((a, b) => order(a.id) - order(b.id) || a.id.localeCompare(b.id));
  const online = (host: HostRow) => !p.stale && p.fresh(host);
  const sum = (value: (host: HostRow) => number | null | undefined) => {
    const values = p.hosts.map(value);
    return values.every(x => x != null) ? values.reduce<number>((n, x) => n + x!, 0) : undefined;
  };
  const jobsCeiling = () => {
    const byHour = Map.groupBy(p.runs.filter(run => run.kind === 'host_job' && run.startedAt != null),
      run => JSON.stringify([run.hostId, Math.floor(run.startedAt! / hostActivityBucket)]));
    return 10 * Math.ceil(Math.max(1, ...Array.from(byHour.values(), entries => entries.length)) / 10);
  };
  const startsLastHour = (id: string) => {
    if (p.historyStale || p.history?.bucketMs !== 300_000) return undefined;
    const buckets = p.history.hosts.find(item => item.hostId === id)?.buckets;
    if (buckets?.length !== 12 || !Array.from(buckets).every(bucket =>
      Number.isSafeInteger(bucket?.starts) && bucket.starts >= 0)) return undefined;
    return buckets.reduce((count, bucket) => count + bucket.starts, 0);
  };
  const value = (n?: number | null) => <span class="mono" data-zero={n === 0 ? '' : undefined}>{n ?? '–'}</span>;
  const slots = (used?: number, limit?: number | null) => <>{value(used)}<span class="slot-divider">/</span>{value(limit)}</>;
  return <DataTable label="Host capacity" cls="host-capacity" keepColumns head={<tr>
    <th scope="col">{p.heading ?? 'Host'}</th><th scope="col">Slots</th>
    <For each={harnessColumns}>{harness => <th scope="col"><HarnessMark h={harness} /></th>}</For>
    <th scope="col" aria-label="Starts in the last 60 minutes">Starts</th><th scope="col" class="metrics-head"><span>CPU</span><span>RAM</span><span>Disk free</span></th>
  </tr>}>
    <tr class="capacity-total">
      <th scope="row" aria-label="Total"><span aria-hidden="true">∑</span></th>
      <td>{slots(sum(host => online(host) ? host.running : undefined), sum(host => online(host) ? host.slotLimit : undefined))}</td>
      <For each={harnessColumns}>{harness => <td>{value(sum(host => online(host) ? host.runningByHarness[harness] ?? 0 : undefined))}</td>}</For>
      <td>{value(sum(host => startsLastHour(host.id)))}</td><td />
    </tr>
    <For each={hosts()} keyed={host => host.id}>{host => {
      const id = host().id;
      const name = () => p.names.get(id) ?? host().id;
      const state = () => p.stale ? { text: 'Status unconfirmed', tone: 'neutral' } : p.stateFor(host(), online(host()), p.now);
      const band = () => p.band(id);
      const expanded = () => !p.passive && p.opened === id;
      const hourly = p.hourly(id);
      const ownRuns = () => p.runs.filter(run => run.hostId === id && run.kind !== 'tool_run');
      const allowedRuns = createMemo(() => new Set(ownRuns().map(run => run.id)));
      const currentRuns = () => host().runs?.filter(run => !p.focused || allowedRuns().has(run.id));
      const related = () => p.relatedTask && ownRuns().some(run => run.taskCode === p.relatedTask);
      const samples = () => hourly()?.points.map(point => ({
        value: point.starts,
        related: !!p.relatedTask && ownRuns().some(run => run.taskCode === p.relatedTask && run.startedAt != null &&
          run.startedAt >= point.fromMs && run.startedAt < point.toMs),
        reason: point.outsideStarts ? point.outsideStarts + ' outside Focus' : undefined,
      }));
      const toggle = () => p.onOpened(expanded() ? undefined : id);
      const heading = () => <><LiveChevron /><span class="host-dot" aria-hidden="true" /><span class="host-label">{name()}</span></>;
      return <>
        <tr class="host-line" data-related={related() ? '' : undefined} data-tone={band()?.problem && state().tone !== 'danger' ? 'attention' : state().tone}>
          <th scope="row"><Show when={!p.passive} fallback={<span class="host-static" aria-label={name() + ' · ' + state().text}>{heading()}</span>}>
            <button type="button" aria-expanded={expanded() ? "true" : "false"} data-live-return={`host:${id}`}
              aria-label={name() + ' · ' + state().text} data-tip={name() + ' · ' + state().text} onClick={toggle}>{heading()}</button>
          </Show></th>
          <td>{slots(online(host()) ? host().running : undefined, online(host()) ? host().slotLimit : undefined)}</td>
          <For each={harnessColumns}>{harness => <td>{value(online(host()) ? host().runningByHarness[harness] ?? 0 : undefined)}</td>}</For>
          <td><span class="starts"><b data-tip="Starts in the last 60 minutes">{value(startsLastHour(id))}</b>
            <LiveHourlyBars label={name() + ' starts'} samples={samples()} scale={liveBarScales.Starts}
              cursor={p.cursor} format={String}
              onInspect={p.onInspectStarts && ((hour, preview) => p.onInspectStarts?.(id, hourly, hour, preview))} />
          </span></td>
          <td class="metrics">{p.resources(host, hourly, false)}</td>
        </tr>
        <Show when={expanded() || p.passive && band()?.problem}><tr><td class="runlist" colspan={7}>
          <div class="slot-panel">
            <div class="slot-summary">
              <div><strong>{state().text}</strong>
                <Show when={online(host()) && host().queued}><span>{host().queued} commands queued</span></Show>
              </div>
              <span>{band()?.facts}</span>
            </div>
            <Show when={band()?.problem}>{problem => <p class="t-attention">{problem()}</p>}</Show>
            <div class="slot-resources">
              <Show when={!p.passive && band()?.onOpen}>{open => <Button cls="slot-system" kind="quiet" label="System" returnKey={`host-system:${id}`} onClick={open()} />}</Show>
              {p.resources(host, hourly, true)}
            </div>
            <Show when={!p.passive}>
              <HostTimeline host={online(host()) ? host() : undefined} currentRuns={currentRuns()} scoped={p.focused}
                slots={band()?.slots?.filter(slot => slot.state !== 'idle' &&
                  (!p.focused || slot.state !== 'busy' || !!slot.returnKey && allowedRuns().has(slot.returnKey.slice(`slot:${id}:`.length)))) ?? []}
                runs={ownRuns()} jobsCeiling={jobsCeiling()} partial={p.partial} recordedFrom={p.recordedFrom} now={p.now}
                cursor={p.cursor} relatedTask={p.relatedTask} onRelatedTask={p.onRelatedTask} />
            </Show>
          </div>
        </td></tr></Show>
      </>;
    }}</For>
  </DataTable>;
}
