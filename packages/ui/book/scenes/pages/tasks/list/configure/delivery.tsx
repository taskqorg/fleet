import { ConfigureLink } from './links.tsx';
import { Show } from 'solid-js';
import { Button, DetailHead, DetailSection, ErrorBanner, KvRow, StateBadge } from '../../../../../../src/index.ts';
import { gitlabPrId, gitlabPrTitle, prTitle, release, resultCode, taskCode } from './model.ts';
import type { DeliveryItem } from './data.ts';

export function DeliveryScene(p: { item?: DeliveryItem; id?: string; publicationSupported?: boolean; release?: string; mode: string; project?: string; onClose: () => void }) {
  const mode = () => p.mode;
  const projectScoped = () => Boolean(p.project);
  const delivery = () => p.project ? '/projects/' + p.project + '/delivery' : '/projects/delivery';
  const quay = () => p.id === gitlabPrId || p.project === 'QAY';
  const provider = () => quay() ? 'GitLab' : 'GitHub';
  const draft = () => p.item?.isDraft === true;
  const installedPr = () => p.item?.number === 40;
  const allowed = () => mode() === 'edit' && p.publicationSupported;
  const observed = () => mode() !== 'unavailable';
  const uncertain = () => mode() === 'uncertain';
  const Link = (q: { href: string; label: string }) => <ConfigureLink to={q.href} label={q.label} />;
  return <article class="detail fixture-scene" data-scene="DB-DELIVERY-PERMISSIONS" aria-label={p.release ? 'Release evidence' : 'Pull request evidence'} tabindex={-1}>
    <DetailHead title={p.release ? quay() ? 'Quay release evidence' : 'Release 0.0.7' : p.item?.title ?? (p.id === gitlabPrId ? gitlabPrTitle : prTitle)} onClose={p.onClose}
      state={<Show when={!p.release && p.item && observed()}><StateBadge family="delivery" state={p.item!.stage} unconfirmed={uncertain()} /></Show>} />
    <Show when={!observed() || uncertain()}>
      <ErrorBanner text={mode() === 'uncertain' ? 'The provider outcome is unconfirmed. These are the last confirmed facts.' : 'Provider is unavailable. Current build, queue and release status are unknown.'} />
    </Show>
    <Show when={draft() && observed()}>
      <DetailSection title="Publishing">
        <KvRow label="Draft" value={p.item?.autoMergeEnabled ? 'Auto-merge active' : 'Auto-merge inactive'} />
      </DetailSection>
    </Show>
    <DetailSection title={p.release ? 'Release observations' : 'Build and queue'}>
      <KvRow label="Build" value={!observed() || (p.release && quay()) || draft() ? 'Unknown' : 'PR checks passed'} meta={uncertain() ? 'Last observed' : provider() + ' checks'} />
      <KvRow label="Merge queue" value={!observed() || (p.release && quay()) ? 'Unknown' : draft() ? 'Not queued' : p.release || installedPr() ? 'Queue checks passed' : 'Waiting for queue checks'} meta={uncertain() ? 'Last observed' : 'Queue observation'} />
      <KvRow label="Release" value={!observed() ? 'Unknown' : quay() ? 'No Quay release evidence retained' :
        draft() ? 'No delivered receipt' : p.release ? 'Published in fixture' :
        <Link href={delivery() + '?release=' + release} label={installedPr() ? 'Release 0.0.7' : 'Inspect release evidence'} />} meta="Release record" />
      <Show when={quay()}><Button label="Open release evidence" disabledReason="Quay release evidence is unavailable" /></Show>
      <Show when={p.release && !quay()}><KvRow label="Installed" value={observed() ? 'UI observed · coordinator installation unknown' : 'Unknown'} /></Show>
      <Show when={!p.release && !installedPr() && !quay() && !draft()} fallback={<Show when={p.release && !quay()}>
        <KvRow label="Included pull request" value={<Link href={delivery() + '/example~harbor~40'} label="Retain release checks" />} />
      </Show>}>
      <KvRow label="Task" value={<Link href={'/projects/TST/tasks/' + taskCode} label="Verify harbor delivery receipts" />} />
      <KvRow label="Result" value={<Link href={'/projects/TST/results/' + resultCode} label="Delivery receipt result" />} />
      </Show>
    </DetailSection>
    <DetailSection title="Provider permissions">
      <KvRow label="Provider source" value={provider()} />
      <KvRow label="Ordinary Git" value="Separate checkout capability" />
      <KvRow label="Read provider facts" value={observed() ? 'Visible in fixture' : 'Observation unavailable'} />
      <KvRow label="Publication" value={p.release ? 'Release observations only' : mode() === 'denied' ? 'Denied by the project grant fixture' : !observed() || uncertain() ? 'Unknown' : allowed() ? draft() ? 'Mark ready supported in fixture' : 'Request merge supported in fixture' : 'Read-only provider fixture'} />
      <Show when={!p.release}><Button label={draft() ? 'Mark ready' : 'Request merge'} icon="git-merge" disabledReason={allowed() ? 'Action excluded from this preview' : 'Publication authority unavailable'} /></Show>
    </DetailSection>
    <DetailSection title="Owner">
      <KvRow label="Project" value={quay()
        ? <Link href="/projects/QAY/delivery" label="Quay Delivery" />
        : <Link href="/projects/TST/delivery" label="Harbor Delivery" />} />
      <Show when={projectScoped()}><KvRow label="Cross-project" value={<Link href="/projects/delivery" label="All Delivery" />} /></Show>
    </DetailSection>
  </article>;
}
