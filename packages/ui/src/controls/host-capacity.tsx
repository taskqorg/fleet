import { For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { HostRow, LiveHostHistoryReply, LiveHostInterval, RunnerRun } from '../../../../contracts/generated/ops.ts';
import { LiveChevron } from './live-chevron.tsx';
import { HostTimeline } from './host-timeline.tsx';
import { DataTable } from './tables.tsx';
import { Button, HarnessMark } from './primitives.tsx';
import { LiveHistoryPlot } from './figure-tile.tsx';
import type { HostBandProps } from './host-band.tsx';

const noHistory = Array<null>(12).fill(null);
const harnessColumns = ['codex', 'claude', 'antigravity'] as const;

export function HostCapacity(p: {
  heading?: JSX.Element;
  cursor: { selected: () => number | undefined; preview: (i?: number) => void; keep: (i?: number) => void };
  resources: (host: () => HostRow, info: boolean) => JSX.Element;
  band: (id: string) => HostBandProps | undefined;
  names: ReadonlyMap<string, string>;
  stateFor: (host: HostRow, online: boolean, now: number) => { text: string; tone: string };
  interval: (history: LiveHostHistoryReply | null, index?: number) => string;
  runs: readonly RunnerRun[];
  partial: boolean;
  hosts: readonly HostRow[];
  history: LiveHostHistoryReply | null;
  recent?: LiveHostInterval;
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
  const startsCeiling = () => Math.max(1, ...p.history?.hosts.flatMap(item => item.buckets.map(bucket => bucket.starts)) ?? []);
  const launches = (id: string) => p.history?.hosts.find(item => item.hostId === id)?.buckets;
  const starts = (id: string, index = p.cursor.selected()) => {
    const buckets = launches(id);
    return index == null ? buckets?.reduce((count, bucket) => count + bucket.starts, 0) : buckets?.[index]?.starts;
  };
  const value = (n?: number | null) => <span class="mono" data-zero={n === 0 ? '' : undefined}>{n ?? '–'}</span>;
  const slots = (used?: number, limit?: number | null) => <>{value(used)}<span class="slot-divider">/</span>{value(limit)}</>;
  return <DataTable label="Host capacity" cls="host-capacity" keepColumns head={<tr>
    <th scope="col">{p.heading ?? 'Host'}</th><th scope="col">Slots</th>
    <For each={harnessColumns}>{harness => <th scope="col"><HarnessMark h={harness} /></th>}</For>
    <th scope="col">Starts</th><th scope="col" class="metrics-head"><span>CPU</span><span>RAM</span><span>Disk free</span></th>
  </tr>}>
    <tr class="capacity-total">
      <th scope="row" aria-label="Total"><span aria-hidden="true">∑</span></th>
      <td>{slots(sum(host => online(host) ? host.running : undefined), sum(host => online(host) ? host.slotLimit : undefined))}</td>
      <For each={harnessColumns}>{harness => <td>{value(sum(host => online(host) ? host.runningByHarness[harness] ?? 0 : undefined))}</td>}</For>
      <td>{value(sum(host => starts(host.id)))}</td><td />
    </tr>
    <For each={hosts()} keyed={host => host.id}>{host => {
      const id = host().id;
      const name = () => p.names.get(id) ?? host().id;
      const state = () => p.stale ? { text: 'Status unconfirmed', tone: 'neutral' } : p.stateFor(host(), online(host()), p.now);
      const band = () => p.band(id);
      const expanded = () => !p.passive && p.opened === id;
      const describe = (index?: number) => {
        const n = starts(id, index);
        return `${index == null ? 'Last hour' : p.interval(p.history, index)} · ${n == null ? 'Launches unavailable' : n + ' launches'}${p.historyStale ? ' · stale' : ''}`;
      };
      const toggle = () => p.onOpened(expanded() ? undefined : id);
      const heading = () => <><LiveChevron /><span class="host-dot" aria-hidden="true" /><span class="host-label">{name()}</span></>;
      return <>
        <tr class="host-line" data-tone={band()?.problem && state().tone !== 'danger' ? 'attention' : state().tone}>
          <th scope="row"><Show when={!p.passive} fallback={<span class="host-static" aria-label={name() + ' · ' + state().text}>{heading()}</span>}>
            <button type="button" aria-expanded={expanded() ? "true" : "false"} data-live-return={`host:${id}`}
              aria-label={name() + ' · ' + state().text} data-tip={name() + ' · ' + state().text} onClick={toggle}>{heading()}</button>
          </Show></th>
          <td>{slots(online(host()) ? host().running : undefined, online(host()) ? host().slotLimit : undefined)}</td>
          <For each={harnessColumns}>{harness => <td>{value(online(host()) ? host().runningByHarness[harness] ?? 0 : undefined)}</td>}</For>
          <td><span class="starts"><b data-tip={describe(p.cursor.selected())}>{value(starts(id))}</b>
            <LiveHistoryPlot label={name() + ' launches'} ceiling={startsCeiling()} values={launches(id)?.map(bucket => bucket.starts) ?? noHistory}
              describe={describe} selected={p.cursor.selected()} onPreview={p.passive ? undefined : p.cursor.preview}
              onSelect={p.passive || !launches(id) ? undefined : p.cursor.keep} />
          </span></td>
          <td class="metrics">{p.resources(host, false)}</td>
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
              <Show when={expanded() && p.recent} keyed>{recent =>
                <span><b class="mono">{recent.starts}</b> starts · 15 min
                  <Show when={recent.outsideStarts}><span class="muted"> · {recent.outsideStarts} outside</span></Show>
                </span>
              }</Show>
              {p.resources(host, true)}
              <Show when={!p.passive && band()?.onOpen}>{open => <Button cls="slot-system" kind="quiet" label="System" returnKey={`host-system:${id}`} onClick={open()} />}</Show>
            </div>
            <Show when={!p.passive}>
              <HostTimeline host={online(host()) ? host() : undefined}
                slots={band()?.slots?.filter(slot => slot.state !== 'idle') ?? []}
                runs={p.runs.filter(run => run.hostId === id && run.kind !== 'tool_run')} partial={p.partial} now={p.now} />
            </Show>
          </div>
        </td></tr></Show>
      </>;
    }}</For>
  </DataTable>;
}
