import { createSignal, onCleanup, Show } from 'solid-js';
import {
  CatalogueTree, DetailHead, DetailSection, KvRow, ListDetail, LiveRow,
  ReadinessFindings, sandboxWriteText,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { access, clock, findings, hostRoute, sandbox } from './fixture.ts';

export default function Scene(p: SceneProps) {
  const [destination, setDestination] = createSignal(location.hash.split('?')[1]);
  let opener: HTMLElement | undefined;
  let nodeId: string | undefined;
  let scroller: HTMLElement | undefined;
  let top = 0;
  const frame = () => location.hash.split('?')[0] || '#' + p.path;
  const restore = () => {
    setDestination(location.hash.split('?')[1]);
    if (location.hash.includes('?')) return;
    let frames = 0;
    function focusSource() {
      const target = nodeId
        ? document.querySelector<HTMLElement>('[data-node-id="' + nodeId + '"]')
        : Array.from(document.querySelectorAll<HTMLElement>('[data-ui=measured-readiness] a')).find(el =>
          el.offsetWidth && el.textContent === opener?.textContent);
      if (target?.offsetWidth) {
        target.focus({ preventScroll: true });
        const source = target.closest<HTMLElement>('.detail, .vl, .split-list');
        if (source) source.scrollTop = top;
      } else if (++frames < 30) {
        requestAnimationFrame(focusSource);
      }
    }
    requestAnimationFrame(focusSource);
  };
  addEventListener('popstate', restore);
  onCleanup(() => removeEventListener('popstate', restore));
  const open = (href: string, element: HTMLElement) => {
    opener = element;
    nodeId = element.dataset.nodeId;
    scroller = element.closest('.detail, .vl, .split-list') as HTMLElement | undefined;
    top = scroller?.scrollTop ?? 0;
    history.replaceState(null, '', frame());
    history.pushState(null, '', frame() + '?' + href);
    setDestination(href);
  };
  const close = () => history.back();
  const state = () => p.path.split('/').at(-1);
  const proof = () => sandbox[state() as keyof typeof sandbox] ?? sandbox.measuring;
  const status = () => sandboxWriteText(proof(), clock);
  const detail = () => destination() ?? (state() !== 'readiness' ? hostRoute : undefined);
  const summary = (previewCount: number) => <ReadinessFindings findings={findings} previewCount={previewCount} onOpen={open} />;
  return <ListDetail
    detailKey={detail()}
    list={<div class="stack" style={{ height: "100%", "min-height": "0" }} data-readiness-study>
      <div class="narrow-lead"><Show when={!detail()}>{summary(2)}</Show></div>
      <CatalogueTree fill label="System" nodes={[
        { id: 'problems', label: 'Problems', root: true, icon: 'triangle-alert', href: '/system/problems' },
        { id: 'access', label: 'Access', root: true, icon: 'shield', href: access },
        { id: 'hosts', label: 'Hosts', icon: "panels-top-left", children: [
          { id: 'linux', label: 'pds18-native', state: { family: 'host', state: 'online' }, disabled: true },
          { id: 'windows', label: 'windows', sub: status(), href: hostRoute, state: { family: 'host', state: 'online' } },
          { id: 'mac', label: 'owner-mac', state: { family: 'host', state: 'online' }, disabled: true },
        ] },
        { id: 'accounts', label: 'Accounts & limits', root: true, icon: 'gauge', disabled: true },
        { id: 'connections', label: 'Connections & keys', root: true, icon: 'shield', disabled: true },
        { id: 'balancing', label: 'Balancing', root: true, icon: "sliders-horizontal", disabled: true },
      ]} selectedId={detail() === hostRoute ? 'windows' : undefined} onSelect={node => {
        if (node.href && document.activeElement instanceof HTMLElement) open(node.href, document.activeElement);
      }} />
    </div>}
    idle={<article class="detail" aria-label="System" data-readiness-study>{summary(4)}</article>}
    detail={detail() ? <article class="detail" aria-label={detail() === hostRoute ? 'windows' : 'System'} tabindex={-1}
      data-ui="detail" data-readiness-study>
      <Show when={detail() === hostRoute} fallback={
        <><DetailHead title={detail() === access ? 'Access' : 'Problems'} onClose={close} />
          <Show when={detail() === access} fallback={summary(4)}>
            <DetailSection title="Subscriptions"><KvRow icon="shield" label="Claude Work" meta="windows · Sign-in expired" /></DetailSection>
            <DetailSection title="Services"><KvRow icon="shield" label="GitLab" meta="windows · Credentials missing" /></DetailSection>
          </Show></>
      }>
        <DetailHead title="windows" crumb="system · host" onClose={destination() ? close : undefined} />
        <KvRow icon="shield" label="Antigravity" value={<span role="status">{status()}</span>} />
        <Show when={proof().state !== 'passed'}>
          <DetailSection title="Diagnosis">
            <ul class="live-list">
              <LiveRow kind="event" state="queued" at={clock} text="Waits for a host"
                facts={'Skipped here · ' + (proof().state === 'not-measured' ? status() :
                  'sandbox lacks write access')} />
            </ul>
          </DetailSection>
        </Show>
      </Show>
    </article> : undefined}
  />;
}
