import { createEffect, createUniqueId, For, Show } from 'solid-js';
import { DetailSection, Icon } from './primitives.tsx';

type OwnerAction = { text: string; href: string };
export type DailySummaryData = {
  ownerActions: OwnerAction[];
  moreActions?: { count: number; href: string };
  degraded: { work: string; since: string }[];
  delivered: { count: number; rows: { title: string; unproven?: boolean }[] };
  lostOrStopped: { title: string; reason: string }[];
};

export function DailySummary(p: {
  data: DailySummaryData;
  onOpen?: (href: string, opener: HTMLAnchorElement) => void;
}) {
  const heading = createUniqueId();
  let section: HTMLElement | undefined;
  let lastFocused: HTMLElement | undefined;
  const follow = (event: MouseEvent & { currentTarget: HTMLAnchorElement }) => {
    if (!p.onOpen || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    p.onOpen(event.currentTarget.getAttribute('href')!, event.currentTarget);
  };
  // If a delayed refresh removes the currently focused action link after return, move focus to the next action or heading.
  createEffect(() => [p.data.ownerActions, p.data.moreActions] as const, () => {
    const prev = lastFocused;
    if (!prev || prev.isConnected || !section) return;
    const active = document.activeElement;
    if (active && active !== document.body && active !== prev) return;
    const next = section.querySelector<HTMLElement>('.daily-summary-actions a')
      ?? section.querySelector<HTMLElement>('.daily-summary-more')
      ?? section.querySelector<HTMLElement>('h2');
    if (next) {
      next.focus({ preventScroll: true });
      lastFocused = next;
    }
  });
  const hasDetails = () => p.data.ownerActions.length || p.data.degraded.length || p.data.delivered.count || p.data.lostOrStopped.length;
  return <section ref={el => { section = el; }} class="daily-summary" aria-labelledby={heading} data-daily-summary
    onFocusIn={e => { if (e.target instanceof HTMLElement) lastFocused = e.target; }}>
    <h2 id={heading} tabindex={-1}>Daily summary</h2>
    <Show when={!p.data.ownerActions.length}><p>Nothing needs you.</p></Show>
    <Show when={hasDetails()}>
      <div class="daily-summary-sections">
        <Show when={p.data.ownerActions.length}>
          <DetailSection title="Only you">
            <ol class="daily-summary-actions">
              <For each={p.data.ownerActions}>{row => <li><a href={row.href} onClick={follow}>{row.text}</a></li>}</For>
            </ol>
            <Show when={p.data.moreActions}>{more => <a class="daily-summary-more" href={more().href} onClick={follow}>
              {more().count} more owner {more().count === 1 ? 'action' : 'actions'} <Icon name="chevron-right" />
            </a>}</Show>
          </DetailSection>
        </Show>
        <Show when={p.data.degraded.length}>
          <DetailSection title="Degraded">
            <ul><For each={p.data.degraded}>{row => <li>{row.work} <span class="daily-summary-note">{row.since === 'Start time unknown' ? `· ${row.since}` : `since ${row.since}`}</span></li>}</For></ul>
          </DetailSection>
        </Show>
        <Show when={p.data.delivered.count}>
          <DetailSection title="Delivered since the last summary" count={p.data.delivered.count}>
            <ul><For each={p.data.delivered.rows}>{row => <li>{row.title}
              <Show when={row.unproven}><span class="daily-summary-unproven"><Icon name="circle-alert" /> Live check unproven</span></Show>
            </li>}</For></ul>
          </DetailSection>
        </Show>
        <Show when={p.data.lostOrStopped.length}>
          <DetailSection title="Lost or stopped">
            <ul><For each={p.data.lostOrStopped}>{row => <li>{row.title} <span class="daily-summary-note">· {row.reason}</span></li>}</For></ul>
          </DetailSection>
        </Show>
      </div>
    </Show>
  </section>;
}
