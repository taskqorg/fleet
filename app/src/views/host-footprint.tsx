import { createMemo, createSignal, createUniqueId, For, Show } from 'solid-js';
import { AgeChip, Button, DataTable, DetailSection, Disclosure, EntityCode, Icon, KvRow, TableName, bytes } from '../../../packages/ui/src/index.ts';
import type { DiskFootprintBytes, HostDiskCoverageReason, HostRow } from '../../../contracts/generated/ops.ts';
import { useOp } from '../store.ts';

const coverageReasons: Record<HostDiskCoverageReason, string> = {
  incomplete_census: 'Partial inventory',
  incomplete_attribution: 'Partial attribution',
  no_observation: 'Inventory has not been observed',
  not_reported: 'Inventory has not reported footprint',
  offline: 'Host offline',
  stale: 'Inventory is stale',
  removed: 'Host removed',
  invalid_observation: 'Inventory could not be read',
};
const amount = (value: number) => bytes(value).text;
const measured = (value: number | null | undefined): value is number =>
  value != null && Number.isSafeInteger(value) && value >= 0;
const measuredAmount = (value: number | undefined, fallback = 'Unavailable') => measured(value) ? amount(value) : fallback;
const other = (reading: DiskFootprintBytes) =>
  measured(reading.retainedBytes) && measured(reading.unclassifiedBytes)
    ? reading.retainedBytes + reading.unclassifiedBytes : undefined;

function FootprintRow(p: { label: string; reading: DiskFootprintBytes; projectId?: string; aggregate?: boolean }) {
  const cells = () => [p.reading.baselineBytes, p.reading.activeBytes, p.reading.idleBytes, other(p.reading)];
  return <tr class={p.aggregate ? 'footprint-aggregate' : undefined}>
    <Show when={p.projectId} fallback={<TableName label={p.label} />}>{id =>
      <th scope="row" class="t-name">
        <EntityCode kind="project" id={id()} code={p.label} form="code" />
      </th>
    }</Show>
    <For each={cells()}>{value =>
      <td class="num" data-zero={value === 0 ? '' : undefined} data-unavailable={measured(value) ? undefined : ''}>
        {measured(value) ? amount(value) : <><span aria-hidden="true">—</span><span class="sr-only">Unavailable</span></>}
      </td>
    }</For>
  </tr>;
}

export function HostStorage(p: { host: HostRow; online: boolean; clockOffsetMs: number }) {
  const op = useOp('hosts_disk', () => ({ hostId: p.host.id }), { revalidate: true, afterCurrent: true });
  const projects = useOp('project_list', {});
  const [showOther, setShowOther] = createSignal(false);
  const otherId = createUniqueId();
  const snapshot = () => op.error || op.stale || op.awaitingReply ? null : op.data;
  const inventory = () => p.online && snapshot()?.coverage !== 'unknown' ? snapshot() : null;
  const total = () => inventory()?.coverage === 'complete' ? inventory()?.allocatedBytes : undefined;
  const coverageText = () => {
    const reason = snapshot()?.coverageReason;
    if (!p.online) return 'Host observation stale';
    if (reason) return coverageReasons[reason] ?? 'Coverage unavailable';
    return snapshot()?.host == null ? 'Host-wide usage unavailable in this view' : undefined;
  };
  const rows = createMemo<{ label: string; reading: DiskFootprintBytes; projectId?: string }[]>(() => {
    const data = inventory();
    if (!data) return [];
    const names = new Map<string, string>();
    for (const project of projects.data?.projects ?? []) {
      const label = typeof project.code === 'string' && project.code ? project.code : project.name;
      if (typeof project.id === 'string' && typeof label === 'string') names.set(project.id, label);
    }
    const attributed = Object.entries(data.projects).map(([id, reading]) =>
      ({ label: names.get(id) || 'Project', reading, projectId: id }));
    return [
      ...(data.shared ? [{ label: 'Host shared', reading: data.shared }] : []),
      ...attributed.sort((a, b) => a.label.localeCompare(b.label)),
      ...(data.unassigned ? [{ label: 'Unassigned', reading: data.unassigned }] : []),
    ];
  });

  const storeReason = () => p.online ? p.host.storesReason : 'Host observation stale';

  return <div class="host-storage" data-host-footprint>
    <DetailSection title="Fleet footprint" action={<Show when={inventory()?.at}>{at =>
      <AgeChip t={at()} clockOffsetMs={p.clockOffsetMs} />
    }</Show>}>
      <Show when={snapshot()} fallback={<p class="muted">{op.error || op.stale ? 'Footprint unavailable' : 'Loading footprint…'}</p>}>{data =>
        <>
          <KvRow label="Local usage" value={measuredAmount(total(), 'Total unavailable')} meta={coverageText()} />
          <KvRow label="Fleet disk budget" value={measuredAmount(data().budgetBytes, 'Not set')} />
          <Show when={inventory()?.host}>{host =>
            <>
              <dl class="footprint-metrics" aria-label={data().coverage === 'partial' ? 'Measured in this partial inventory' : 'Fleet footprint by category'}>
                <div><dt>Clean baseline</dt><dd>{measuredAmount(host().baselineBytes)}</dd></div>
                <div><dt>Active leased</dt><dd>{measuredAmount(host().activeBytes)}</dd></div>
                <div><dt>Idle / reclaimable</dt><dd>{measuredAmount(host().idleBytes)}</dd></div>
              </dl>
              <p class="footprint-extra muted">Retained {measuredAmount(host().retainedBytes)} · Unclassified {measuredAmount(host().unclassifiedBytes)}</p>
            </>
          }</Show>
          <Show when={rows().length}>
            <Disclosure summaryClass="footprint-summary" onToggle={open => { if (!open) setShowOther(false); }} summary={<>
              <Icon name="chevron-right" /> Project and shared breakdown
            </>}>
              <DataTable keepColumns cls="footprint-table" label="Measured Fleet footprint by project and shared scope" head={
                <>
                  <tr><th scope="col">Scope</th><th scope="col">Baseline</th><th scope="col">Active</th><th scope="col">Idle</th><th scope="col">
                    <Button type="button" kind="quiet" cls="footprint-other" label="Other" name="Explain Other" expanded={showOther()}
                      controls={otherId} onClick={() => setShowOther(value => !value)} />
                  </th></tr>
                  <tr hidden={!showOther()}><td colspan="5" id={otherId} class="footprint-other-explanation">Retained and unclassified bytes.</td></tr>
                </>
              }>
                <Show when={inventory()?.host}>{host =>
                  <FootprintRow label="Σ measured" reading={host()} aggregate />
                }</Show>
                <For each={rows()}>{row => <FootprintRow label={row.label} reading={row.reading} projectId={row.projectId} />}</For>
              </DataTable>
            </Disclosure>
          </Show>
          <Show when={inventory() && !inventory()?.host && !rows().length}>
            <p class="muted">No measured project footprint is available in this view.</p>
          </Show>
        </>
      }</Show>
    </DetailSection>
    <DetailSection title="Object storage">
      <KvRow icon="save" label="Garage / S3" value={p.online && p.host.stores !== 'unknown' ? p.host.stores : '—'}
        meta={storeReason()} />
    </DetailSection>
  </div>;
}
