import { createMemo, Show } from 'solid-js';
import { AgeChip, DetailSection, KvRow, ProblemRow, Sparkline, bytes, duration } from '../../../packages/ui/src/index.ts';
import type { HostDiskCapacity as Reading } from '../../../contracts/generated/ops.ts';

export function HostDiskCapacity(p: { reading?: Reading; now: number; clockOffsetMs: number }) {
  const fresh = () => p.reading != null && !p.reading.stale && p.now - p.reading.at < 180_000;
  const points = createMemo(() => (p.reading?.points ?? []).map(point => point.freeBytes ?? null));
  const readings = createMemo(() => points().filter(point => point !== null));
  const burn = () => fresh() ? p.reading?.burnBytesPerHour : undefined;
  const eta = () => fresh() ? p.reading?.hoursToRefusal : undefined;

  return <DetailSection title="Disk capacity" action={<Show when={p.reading}>{r =>
    <AgeChip t={r().at} clockOffsetMs={p.clockOffsetMs} />
  }</Show>}>
    <Show when={p.reading} fallback={<span class="muted">Disk readings unavailable</span>}>{r => <>
      <Show when={fresh() && r().warning}>{severity =>
        <ProblemRow title={severity() === 'failure' ? 'Disk space critical' : 'Disk space running low'}
          facts="The Fleet data volume is low on space or is projected to reach the placement refusal floor soon." severity={severity()} actions={[]} />
      }</Show>
      <KvRow icon="save" label={fresh() ? 'Free space' : 'Last known free space'} value={bytes(r().freeBytes).text} />
      <KvRow icon="activity" label="Burn rate" value={burn() == null ? 'Unavailable'
        : burn()! > 0 ? bytes(burn()!).text + '/h' : 'Free space stable or rising'} />
      <KvRow icon="clock" label="Estimated time to placement refusal"
        value={eta() == null ? '—' : eta() === 0 ? 'Refused' : duration(eta()! * 3600).text} />
      <Show when={readings().length > 1}>
        <figure class="disk-head" style={{ margin: '0' }}>
          <Sparkline values={points()} label={`Available disk space over the last 24 hours, from ${bytes(readings()[0]!).text} to ${bytes(r().freeBytes).text}`} />
          <figcaption class="muted">Free space over the last 24 hours</figcaption>
        </figure>
      </Show>
    </>}</Show>
  </DetailSection>;
}
