import { createEffect, createUniqueId, For, Show } from 'solid-js';
import { DetailSection, Icon } from './primitives.tsx';
import { MarkedStatus } from './status-line.tsx';
import { Disclosure } from './tables.tsx';

type OwnerAction = { text: string; href: string };
export type DailySummaryData = {
  ownerActions: OwnerAction[];
  moreActions?: { count: number; href: string };
  degraded: { work: string; since: string }[];
  delivered: { count: number; rows: { title: string; unproven?: boolean; notChecked?: boolean }[] };
  informationCount?: number;
  lostOrStopped: { title: string; reason: string }[];
};

export function DailySummary(p: {
  data: DailySummaryData;
  compactDetails?: boolean;
  onOpen?: (href: string, opener: HTMLAnchorElement) => void;
}) {
  const heading = createUniqueId();
  let section: HTMLElement | undefined;
  let lastFocused: HTMLElement | undefined;
  let lastFocusedHref: string | null = null;
  const follow = (event: MouseEvent & { currentTarget: HTMLAnchorElement }) => {
    if (!p.onOpen || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    p.onOpen(event.currentTarget.getAttribute('href')!, event.currentTarget);
  };
  // If a delayed refresh removes or reconciles the focused action link after return, restore the exact same href
  // first when still present, else move focus to the next action link, overflow link, or heading.
  createEffect(() => [p.data.ownerActions, p.data.moreActions] as const, () => {
    const prev = lastFocused;
    if (!section || !prev) return;
    const sameHref = lastFocusedHref
      ? section.querySelector<HTMLElement>(`a[href="${CSS.escape(lastFocusedHref)}"]`)
      : null;
    const active = document.activeElement;
    const stillFocused = prev.isConnected && active === prev && (!lastFocusedHref || prev.getAttribute('href') === lastFocusedHref);
    if (stillFocused) return;
    if (active && active !== document.body && active !== prev && !section.contains(active)) return;
    const next = sameHref
      ?? section.querySelector<HTMLElement>('.daily-summary-actions a')
      ?? section.querySelector<HTMLElement>('.daily-summary-more')
      ?? section.querySelector<HTMLElement>('h2');
    if (next && next !== active) {
      next.focus({ preventScroll: true });
      lastFocused = next;
      lastFocusedHref = next instanceof HTMLAnchorElement ? next.getAttribute('href') : null;
    }
  });
  const hasDetails = () => p.data.degraded.length || p.data.delivered.count || p.data.lostOrStopped.length || p.data.informationCount;
  const details = () => (
    <>
      <Show when={p.data.degraded.length}>
        <DetailSection title="Degraded">
          <ul><For each={p.data.degraded}>{row => <li>{row.work} <span class="daily-summary-note">{row.since === 'Start time unknown' ? `· ${row.since}` : `since ${row.since}`}</span></li>}</For></ul>
        </DetailSection>
      </Show>
      <Show when={p.data.delivered.count}>
        <DetailSection title="Delivered since the last summary" count={p.data.delivered.count}>
          <ul><For each={p.data.delivered.rows}>{row => <li>{row.title}
            <Show when={row.unproven}><MarkedStatus icon="circle-alert" cls="daily-summary-unproven">Live check unproven</MarkedStatus></Show>
            <Show when={row.notChecked}><span class="daily-summary-note"> · No live check configured</span></Show>
          </li>}</For></ul>
        </DetailSection>
      </Show>
      <Show when={p.data.lostOrStopped.length}>
        <DetailSection title="Lost or stopped">
          <ul><For each={p.data.lostOrStopped}>{row => <li>{row.title} <span class="daily-summary-note">· {row.reason}</span></li>}</For></ul>
        </DetailSection>
      </Show>
      <Show when={p.data.informationCount}>
        <p>Task updates · {p.data.informationCount}</p>
      </Show>
    </>
  );
  return <section ref={el => { section = el; }} class="daily-summary" aria-labelledby={heading} data-daily-summary
    onFocusIn={e => {
      if (e.target instanceof HTMLElement) {
        lastFocused = e.target;
        lastFocusedHref = e.target instanceof HTMLAnchorElement ? e.target.getAttribute('href') : null;
      }
    }}>
    <h2 id={heading} tabindex={-1}>Daily summary</h2>
    <Show when={!p.data.ownerActions.length}><p>Nothing needs you.</p></Show>
    <Show when={p.data.ownerActions.length || hasDetails()}>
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
        <Show when={hasDetails()}>
          <Show when={p.compactDetails} fallback={details()}>
            <Disclosure summary="Summary details"><div class="daily-summary-secondary">{details()}</div></Disclosure>
          </Show>
        </Show>
      </div>
    </Show>
  </section>;
}
