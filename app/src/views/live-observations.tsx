import { For, Show } from 'solid-js';
import { currentLiveDisk } from '../live-history.ts';
import type { HostRow, LiveHostBucket, LiveHostHourly, LiveHostInterval } from '../../../contracts/generated/ops.ts';
import { Button, LiveHourlyBars, bytes, liveBarScales, utcClock, type LiveHourCursor } from '../../../packages/ui/src/index.ts';
import { currentDiskCapacity } from './host-disk-capacity.tsx';
import { HostStorage } from './host-footprint.tsx';

const resources = ['CPU', 'RAM', 'Disk'] as const;
export type Resource = typeof resources[number];

export const hostNames = new Map([
  ['owner-mac', 'Mac'],
  ['windows', 'Windows'],
  ['pds18-native', 'PDS-18'],
]);

const finite = (value: number | undefined | null): value is number => value != null && Number.isFinite(value);
function utilization(free: number | undefined | null, total: number | undefined | null) {
  return finite(free) && finite(total) && total > 0 && free >= 0 && free <= total ? 100 * (1 - free / total) : undefined;
}
export const percent = (value?: number) => value == null ? '–' : `${Math.round(value)}%`;
export const selectedValue = (column: Resource, point: LiveHostInterval) => column === 'CPU' ? point.cpuLoadPct : column === 'RAM' ? point.ramUsedPct : point.diskFreeBytes;
const diskUsed = (point: LiveHostInterval) => utilization(point.diskFreeBytes?.value, point.diskTotalBytes);

export function LiveHostResources(p: {
  info: boolean;
  onInspect?: (metric: Resource, hour: number, preview: boolean) => void;
  host: HostRow;
  hourly?: LiveHostHourly;
  legacy?: LiveHostBucket;
  cursor: LiveHourCursor;
  now: number;
  online: boolean;
  passive: boolean;
  clockOffsetMs: number;
}) {
  const currentDisk = () => {
    if (!p.online) return {};
    const load = p.host.load, inventory = p.host.disk;
    return currentLiveDisk(p.now,
      load && {at: load.diskSampleAt ?? load.at, free: load.diskFree, total: load.diskTotal},
      inventory && {at: inventory.at, free: inventory.disk.free, total: inventory.disk.total});
  };
  const currentValue = (name: Resource) => {
    if (!p.online) return undefined;
    const load = p.host.load;
    if (name === 'CPU') return finite(load?.load1) && load?.cpus ? 100 * load.load1 / load.cpus : undefined;
    if (name === 'RAM') return utilization(load?.memFree, load?.memTotal);
    return currentDisk().free;
  };
  const diskText = () => {
    const { free, total } = currentDisk();
    return !finite(free) ? 'Disk space unavailable' :
      `${bytes(free).text} free${finite(total) ? ` / ${bytes(total).text}` : ''}`;
  };
  const capacity = () => currentDiskCapacity(p.host.diskCapacity, p.now, p.online);
  const diskTrend = () => capacity()?.burnBytesPerHour;
  const diskWarning = () => capacity()?.warning;
  const diskSeverity = () => diskWarning() === 'failure' ? 'Critical' : diskWarning() === 'warning' ? 'Running low' : undefined;
  const diskTone = () => diskWarning() === 'failure' ? 'danger' : diskWarning() === 'warning' ? 'attention' : undefined;
  const recentText = () => {
    const point = p.hourly?.recent15m;
    if (!point) return 'Recent host measurements unavailable';
    return [`15 min to ${utcClock(point.toMs)}`, `${point.starts} starts`,
      point.outsideStarts ? `${point.outsideStarts} outside Focus` : '',
      point.cpuLoadPct ? `CPU ${percent(point.cpuLoadPct.value)}` : '',
      point.ramUsedPct ? `RAM ${percent(point.ramUsedPct.value)}` : '',
      point.diskFreeBytes ? `${bytes(point.diskFreeBytes.value).text} free` : '',
    ].filter(Boolean).join(' · ');
  };
  const trendText = () => {
    const burn = diskTrend();
    return burn == null ? 'Unavailable' : burn > 0 ? bytes(burn).text + '/h' : 'Stable or rising';
  };
  if (p.info) return <>
    <span class="live-disk-free">
      <Show when={p.online && p.legacy?.swapPressure && finite(p.legacy.swapUsedBytes) && finite(p.legacy.swapTotalBytes)}>
        <span class="t-attention">Swap {bytes(p.legacy!.swapUsedBytes!).text} / {bytes(p.legacy!.swapTotalBytes!).text}
          {p.legacy?.swapPressure === 'growing' ? ', growing' : ''} · </span>
      </Show>{diskText()}
    </span>
    <div class="live-disk-trend">
      <strong>Physical disk burn rate <Show when={diskSeverity()}>{s =>
        <span class={`t-${diskTone()}`}> · {s()}</span>
      }</Show></strong>
      <Show when={!p.passive} fallback={<span class="mono">{trendText()}</span>}>
        <Button type="button" kind="quiet" cls="live-disk-recent mono" label={trendText()} tip={recentText()} activateTip
          name={`Physical disk burn rate: ${trendText()}. ${recentText()}`} />
      </Show>
    </div>
    <Show when={!p.passive}>
      <HostStorage host={p.host} online={p.online} clockOffsetMs={p.clockOffsetMs} />
    </Show>
  </>;
  return <div class="live-resources">
    <For each={resources}>{name => {
      const shown = () => currentValue(name);
      const formatted = () => name === 'Disk' && shown() != null ? bytes(shown()!).text : percent(shown());
      const samples = () => p.hourly?.points.map(point => {
        const sample = selectedValue(name, point);
        const reading = name === 'Disk' ? diskUsed(point) : sample?.value;
        return {
          value: reading ?? null,
          unplotted: name === 'Disk' && reading == null && sample ? bytes(sample.value).text + ' free · disk use unavailable' : undefined,
          reason: sample ? `${sample.observedMinutes} of ${point.expectedMinutes} observed minutes` : undefined,
        };
      });
      const warning = () => name === 'Disk' ? diskTone()
        : (shown() ?? 0) >= 95 ? 'danger' : (shown() ?? 0) >= 80 ? 'attention' : undefined;
      return <div class="live-resource" data-tone={warning()}>
        <span class="live-resource-label">{name === 'Disk' ? 'Disk free' : name}</span>
        <LiveHourlyBars label={`${p.host.id} ${name === 'Disk' ? 'disk use' : name}`} cursor={p.cursor}
          samples={samples()} onInspect={p.onInspect && ((hour, preview) => p.onInspect?.(name, hour, preview))}
          scale={liveBarScales[name]} markResourcePeaks format={value => percent(value)} />
        <strong class="mono" aria-label={name === 'Disk' && diskSeverity() ? `${diskText()} · ${diskSeverity()}` : undefined}
          data-tip={name === 'Disk' ? [diskText(), diskSeverity()].filter(Boolean).join(' · ') : undefined}>{formatted()}</strong>
      </div>;
    }}</For>
  </div>;
}
