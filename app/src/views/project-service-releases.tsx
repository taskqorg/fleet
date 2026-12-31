import { For, Show, createEffect, createSignal } from 'solid-js';
import { Button, ConfigurationFacts, DetailSection, Disclosure, EntityCode, ErrorBanner, MarkedStatus, stamp } from '../../../packages/ui/src/index.ts';
import type { Ops } from '../api.ts';
import { useLocation } from '../router.ts';
import { projectFacetPath } from './project-overview.tsx';
import { QuickTalk } from './quick-talk.tsx';

type Service = NonNullable<Ops['project_context']['reply']['serviceReleases']>[number];
const revision = (value?: string) => value ? <span class="mono">{value}</span> : 'Unknown';
const canRequest = (service: Service) => service.readiness === 'ready' && service.healthy === true &&
  !!service.checkedAt && !!service.installed && !!service.candidate && service.rollback === service.installed &&
  service.candidate !== service.installed && service.outcome !== 'rollback_failed' && service.outcome !== 'verifying';

export function ProjectServiceReleases(props: { project: string; current: boolean; services: Service[] }) {
  const [, go] = useLocation();
  const [request, setRequest] = createSignal<Service>();
  const [sent, setSent] = createSignal(false);
  const [expiry, expire] = createSignal(0);
  createEffect(() => [props.services, expiry()] as const, ([services]) => {
    const now = Date.now();
    let next = Infinity;
    for (const { validUntil } of services) {
      if (validUntil !== undefined && validUntil > now) next = Math.min(next, validUntil);
    }
    if (next === Infinity) return;
    const timer = setTimeout(() => expire(n => n + 1), Math.min(next - now, 2 ** 31 - 1));
    return () => clearTimeout(timer);
  });
  const observationCurrent = (service: Service) => {
    expiry();
    return props.current && service.validUntil !== undefined && Date.now() < service.validUntil;
  };
  let section: HTMLDivElement | undefined;
  let requestId: string | undefined;
  let savedScroll = 0;
  const scrollport = () => section?.closest('.work-route');
  const back = () => {
    setRequest(undefined);
    setSent(false);
    queueMicrotask(() => {
      scrollport()?.scrollTo({ top: savedScroll });
      const opener = requestId && section?.querySelector<HTMLElement>('[data-return-key="' + CSS.escape(requestId) + '"]');
      (opener || section)?.focus({ preventScroll: true });
    });
  };
  const open = (service: Service, button: HTMLElement) => {
    if (!observationCurrent(service) || !canRequest(service)) return;
    requestId = button.dataset.returnKey;
    savedScroll = scrollport()?.scrollTop ?? 0;
    setRequest(service);
  };
  const history = (task: string, opener: HTMLElement) => go(
    projectFacetPath(props.project, 'history') + '&releaseTask=' + encodeURIComponent(task), { opener, retainSource: true });
  const requestCurrent = (snapshot: Service) => props.services.some(service =>
    service.id === snapshot.id && service.unit === snapshot.unit && service.environment === snapshot.environment &&
    service.candidate === snapshot.candidate && service.rollback === snapshot.rollback && observationCurrent(service) && canRequest(service));

  return <Show when={props.services.length || request()}>
    <div ref={section} tabindex={-1} onKeyDown={event => {
      if (event.key !== 'Escape' || !request()) return;
      event.preventDefault();
      event.stopPropagation();
      back();
    }}>
      <Show when={request()} keyed fallback={<For each={props.services}>{(service, i) => {
        const fresh = () => observationCurrent(service);
        const failed = () => service.outcome === 'rollback_failed';
        return <DetailSection title={i() === 0 ? 'Service releases' : service.name}>
          <Show when={i() === 0}><h3>{service.name}</h3></Show>
          <div class="muted">{service.environment}</div>
          <Show when={props.current && service.readiness === 'endpoint_missing'} fallback={<>
            <Show when={failed()} fallback={<ConfigurationFacts rows={[
              { label: 'Release readiness', value: !fresh() ? 'Unknown' : canRequest(service) ? 'Ready'
                : service.readiness === 'awaiting_approval' ? 'Awaiting approval' : 'Unknown' },
              { label: 'Verified installed release', value: revision(fresh() ? service.installed : undefined) },
              { label: 'Health', value: !fresh() || service.healthy === undefined ? 'Unknown' : service.healthy ? 'Healthy' : 'Unhealthy' },
              { label: 'Last checked', value: fresh() && service.checkedAt ? stamp(service.checkedAt, Date.now()) : 'Verification unavailable' },
            ]} />}>
              <ErrorBanner text="Rollback failed. Fleet could not verify the previous release or its health." />
              <p>Contact the host operator and share the release history.</p>
              <ConfigurationFacts rows={[
                { label: 'Release readiness, installed revision and health', value: 'Unknown' },
                { label: 'Last checked', value: 'Verification unavailable' },
              ]} />
            </Show>
            <Show when={props.current && !fresh() && !failed()}>
              <p class="muted">{service.validUntil === undefined ? 'The release endpoint or its authorization has not been verified.' : 'Release verification expired.'}</p>
            </Show>
            <Show when={fresh() && canRequest(service)}>
              <Button returnKey={'release-request-' + service.id} label="Request release via PM" icon="messages-square"
                onClick={e => open(service, e.currentTarget as HTMLElement)} />
            </Show>
            <Show when={failed() && props.current && service.auditTask}>{task =>
              <Button label="Open release history" icon="history" kind="quiet" onClick={e => history(task(), e.currentTarget as HTMLElement)} />
            }</Show>
            <Disclosure summary="Release details">
              <ConfigurationFacts rows={[
                { label: 'System service', value: revision(service.unit) },
                { label: 'Verified candidate', value: revision(fresh() ? service.candidate : undefined) },
                { label: 'Rollback release', value: revision(fresh() ? service.rollback : undefined) },
                { label: 'Audit record', value: props.current && service.auditTask ? <EntityCode kind="task" code={service.auditTask} /> : 'Unavailable' },
              ]} />
            </Disclosure>
          </>}>
            <p><MarkedStatus icon="circle-question-mark">Endpoint missing</MarkedStatus></p>
            <p class="muted">The host operator needs to connect a verified release endpoint for this service.</p>
          </Show>
        </DetailSection>;
      }}</For>}>{service =>
        <DetailSection title={'Request release via PM · ' + service.name}
          action={<Button label="Return to Setup" icon="arrow-left" iconOnly onClick={back} />}>
          <ConfigurationFacts rows={[
            { label: 'Environment', value: service.environment },
            { label: 'Verified release', value: revision(requestCurrent(service) ? service.candidate : undefined) },
            { label: 'Rollback release', value: revision(requestCurrent(service) ? service.rollback : undefined) },
          ]} />
          <Show when={!sent() && !requestCurrent(service)}><p role="status">Release verification is unavailable or has changed.</p></Show>
          <Show when={!sent()} fallback={<p role="status">Request sent to Project PM for {service.name}.</p>}>
            <QuickTalk inlinePM={{
              project: props.project, draftId: [service.id, service.candidate, service.rollback].join(':'),
              text: `Request verified release ${service.candidate} for ${service.name} in ${service.environment}. Restore ${service.rollback} if the health check fails.`,
              label: 'Message Project PM about ' + service.name, current: () => requestCurrent(service),
            }} onStarted={() => setSent(true)} />
          </Show>
        </DetailSection>
      }</Show>
    </div>
  </Show>;
}
