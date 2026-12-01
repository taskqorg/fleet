import { For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { bytes, DetailSection, KvRow, zonedTime } from '../../../../../../src/index.ts';
import snapshot from './system-gap-evidence.json';

const clock = (time: string | null) => time ? zonedTime(Date.parse(time), 'Asia/Bangkok') : 'Unknown';
const ids = {
  store: 'DB-SYSTEM-STORE-SETTINGS',
  intake: 'DB-SYSTEM-SUBSCRIPTION-INTAKE',
  audit: 'DB-SYSTEM-AUDIT-DELIVERY',
} as const;

export function StoreEvidence() {
  return <div class="stack" data-system-gap={ids.store}>
    <DetailSection title="Fleet artifact stores · retained read">
      <KvRow label="Capacity meaning" value="Effective available bytes · capped at backing free space when both values are known" />
      <For each={snapshot.latestStores.toSorted((a, b) => Number(b.id === 'sample-store') - Number(a.id === 'sample-store'))}>
        {store => <KvRow icon="save" label={store.id === store.host_id ? store.id : store.id + ' · ' + store.host_id}
          meta={store.state === 'reachable' ? 'Reachable at readback' : 'Unreachable · stale Windows host · logon required'}
          value={store.state === 'reachable' ? bytes(store.capacity_bytes).text + ' available' : 'Current capacity unknown'} />}
      </For>
      <KvRow label="Used bytes" value="Unknown · no value reported for the sampled stores" />
      <KvRow label="Warning threshold" value="Unknown · no value reported for the sampled stores" />
      <KvRow label="Capacity and reachability read" value={clock(snapshot.readAt)} />
      <KvRow label="Current reachability" value="Unknown · only an earlier check is retained" />
    </DetailSection>
    <DetailSection title="Project placement settings">
      <For each={snapshot.placements}>{placement =>
        <KvRow icon="folder-open" label={placement.projectId === 'fleet' ? 'FLT · Fleet' : 'ARC'} value="No explicit artifact placement override" />}
      </For>
      <KvRow label="Resolver" value="Deployment default applies when there is no override" />
    </DetailSection>
    <DetailSection title="Verified copies in the packet">
      <For each={snapshot.witnesses}>{record =>
        <KvRow icon="file-text" label={record.code} value={record.copies.map(copy => copy.storeId + ' · ' + copy.state).join(', ')} />}
      </For>
      <KvRow label="Inventory packet" value={clock(snapshot.packetAt)} />
      <KvRow label="Verification time" value="Unknown · copy records omitted it" />
      <KvRow label="Scope" value="Sampled Fleet artifact copies · ARC upload paths are separate" />
    </DetailSection>
  </div>;
}

export function IntakeEvidence(p: { card: JSX.Element; policyAt: string }) {
  return <div class="stack" data-system-gap={ids.intake}>
    <DetailSection title="Subscription evidence">
      <div class="bal-resource-view"><ul class="bal-list" aria-label="Fleet primary subscription">{p.card}</ul></div>
      <KvRow label="Selected account policy read" value={clock(p.policyAt) + ' · account_list'} />
      <KvRow label="Policy reason" value="Unknown · reason absent from the sampled packet" />
      <KvRow label="Sampled accounts" value={snapshot.accounts.all + ' accepting work · ' + clock(snapshot.readAt)} />
      <KvRow label="Provider quota coverage" value={snapshot.withQuota + ' with a reading · ' + snapshot.withoutQuota + ' without a reading'} />
      <KvRow label="Quota coverage read" value={clock(p.policyAt)} />
      <KvRow label="Placement reason" value="Unknown · no scoped decision for this account" />
      <KvRow label="Authority" value="Read-only evidence · policy changes unprobed" />
    </DetailSection>
  </div>;
}

export function VersionEvidence() {
  return <div class="stack" data-system-gap={ids.audit}>
    <DetailSection title="Retained version read">
      <KvRow label="Coordinator" value={snapshot.current.coordinator.version} />
      <KvRow label="Coordinator process started" value={clock(snapshot.current.coordinator.started)} />
      <KvRow label="Bundled UI" value={snapshot.current.ui.version} />
      <KvRow label="Offered host release" value={snapshot.current.coordinator.offered ?? 'Unknown'} />
      <KvRow label="Observed at" value={clock(snapshot.readAt)} />
    </DetailSection>
    <DetailSection title="Host-reported versions">
      <For each={snapshot.current.hosts}>{host =>
        <KvRow icon="panels-top-left" label={host.id}
          meta={host.fresh ? 'Fresh contact at version read' : 'Stale contact · last report ' + clock(host.lastSeenAt)}
          value={host.version + ' reported · ' + (host.reportedTarget ?? 'unknown') + ' update target'} />}
      </For>
    </DetailSection>
    <DetailSection title="Executor process observations">
      <For each={snapshot.current.hosts}>{host => {
        const row = snapshot.processes.find(p => p.host === host.id);
        return <KvRow icon="activity" label={host.id} value={host.fresh && row
          ? 'Executor measured at ' + clock(row.at)
          : row ? 'Current process unknown · last measured ' + clock(row.at) : 'Current process unknown · telemetry unavailable'} />;
      }}</For>
      <KvRow label="Telemetry read" value={clock(snapshot.processReadAt)} />
    </DetailSection>
    <Show when={snapshot.switch}>{entry =>
      <DetailSection title="Historical switch · sample-linux">
        <KvRow label="Recorded switch" value={entry().version + ' · successful'} />
        <KvRow label="Reported time" value={clock(entry().at)} />
        <KvRow label="Known components" value={entry().known} />
        <KvRow label="Components brought" value={entry().brought} />
        <KvRow label="Delivery verification" value="Signature and current installation state unverified in this read" />
      </DetailSection>}
    </Show>
  </div>;
}
