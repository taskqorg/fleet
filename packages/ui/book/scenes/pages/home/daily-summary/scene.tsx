import { createSignal, For, onSettled, Show } from 'solid-js';
import { Button, Composer, DailySummary, DetailSection, PulseLine, SessionCard } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { clear, full, noOwnerActions, ownerActions } from './fixture.ts';

export default function Scene(p: SceneProps) {
  const data = () => p.path.endsWith('-clear') ? clear : p.path.endsWith('-no-owner-actions') ? noOwnerActions : full;
  const [route, setRoute] = createSignal('');
  let page!: HTMLElement;
  let openerHref: string;
  let openerScroll = 0;
  const selected = () => ownerActions.find(row => row.href === route());
  const open = (href: string, opener: HTMLAnchorElement) => {
    openerHref = opener.getAttribute('href')!;
    openerScroll = page.scrollTop;
    history.pushState({ dailySummaryPreview: href }, '', location.href);
    setRoute(href);
    requestAnimationFrame(() => {
      page.scrollTop = 0;
      page.querySelector<HTMLElement>('[data-summary-back] button')?.focus();
    });
  };
  onSettled(() => {
    const restore = () => {
      const destination = history.state?.dailySummaryPreview ?? '';
      setRoute(destination);
      if (destination) return;
      requestAnimationFrame(() => requestAnimationFrame(() => {
        page.scrollTop = openerScroll;
        const opener = Array.from(page.querySelectorAll('a')).find(link => link.getAttribute('href') === openerHref);
        opener?.focus({ preventScroll: true });
      }));
    };
    addEventListener('popstate', restore);
    return () => removeEventListener('popstate', restore);
  });
  return <article ref={el => { page = el; }} class="detail home" data-ui="home" data-summary-preview-route={route() || '/home'}>
    <Show when={!route()} fallback={<>
      <div data-summary-back><Button label="Return to Home" icon="arrow-left" iconOnly onClick={() => history.back()} /></div>
      <Show when={selected()} fallback={<DetailSection title="Only you" count={ownerActions.length}>
        <ol><For each={ownerActions}>{row => <li>{row.text}</li>}</For></ol>
      </DetailSection>}>{row => <DetailSection title={row().text}>
        <p>Fleet operations</p>
      </DetailSection>}</Show>
    </>}>
      <DailySummary data={data()} onOpen={open} />
      <div class="home-head"><h2 class="home-hello">Good morning, Sam</h2>
        <PulseLine working={2} queued={1} done={5} liveHref="#/live" countHref={() => '#/conversations'} />
      </div>
      <Composer placeholder="Talk to anyone…" onSend={() => {}} />
      <DetailSection title="Working" count={2}>
        <div class="home-cards">
          <SessionCard name="Inventory PM" avatar={{ letter: 'I' }} project="inventory" state="working" now="Reviewing the next release." />
          <SessionCard name="Finance PM" avatar={{ letter: 'F' }} project="finance" state="working" now="Checking the weekly report." />
        </div>
      </DetailSection>
      <DetailSection title="Queued" count={1}>
        <div class="home-cards">
          <SessionCard name="Warehouse PM" avatar={{ letter: 'W' }} project="warehouse" state="queued" now="Waiting for an available worker." />
        </div>
      </DetailSection>
    </Show>
  </article>;
}
