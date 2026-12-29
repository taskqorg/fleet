import { createSignal, createUniqueId, For, Show } from 'solid-js';
import { exact } from '../format.ts';
import { Button, Icon } from './primitives.tsx';

type Filter = {
  label: string;
  field: string;
  selected: boolean;
  toggle: () => void;
};

export function HistoryEventCard(p: {
  id?: string;
  live?: boolean;
  at: number;
  connection?: string;
  status?: string;
  ms?: number;
  failure?: string;
  filters: readonly (readonly Filter[])[];
  more: readonly Filter[];
  related?: { href: string; label: string; open: () => void };
  around: () => void;
  close: () => void;
}) {
  const [more, setMore] = createSignal(false);
  const moreId = createUniqueId();
  let moreButton: HTMLSpanElement | undefined;
  let lessButton: HTMLSpanElement | undefined;
  const toggleMore = (expanded: boolean) => {
    setMore(expanded);
    requestAnimationFrame(() => (expanded ? lessButton : moreButton)?.querySelector('button')?.focus({ preventScroll: true }));
  };
  const filters = (group: () => readonly Filter[]) => <For each={group().map(f => f.field)}>{field => {
    const f = () => group().find(filter => filter.field === field);
    const action = () => p.live ? `Filter in History · ${field} · ${f()?.label}`
      : `${f()?.selected ? 'Remove' : 'Add'} filter · ${field} · ${f()?.label}`;
    return <Button cls="history-event-filter" icon={f()?.selected ? 'check' : 'plus'} kind="quiet"
      label={f()?.label ?? ''} name={action()} tip={action()} pressed={p.live ? undefined : f()?.selected} onClick={() => f()?.toggle()} />;
  }}</For>;
  const metadata = () => [p.connection, p.status && `HTTP ${p.status}`, p.ms == null ? undefined : `${p.ms} ms`].filter(Boolean).join(' · ');
  return <article class="history-event-card" id={p.id} aria-label="Event details">
    <div class="history-event-bar">
      <time class="mono" datetime={new Date(p.at).toISOString()}>{exact(p.at, true)}</time>
      <Show when={metadata()}><span class="history-event-meta mono">{metadata()}</span></Show>
      <Button cls="history-event-secondary" kind="quiet" label={p.live ? "History ±5m" : "±5m"} icon="clock"
        name={p.live ? "Open History five minutes before and after this event" : "Five minutes before and after this event"} onClick={p.around} />
      <Button kind="quiet" label="Close event details" icon="x" iconOnly onClick={p.close} />
    </div>
    <Show when={p.failure}><div class="history-event-failure">{p.failure}</div></Show>
    <div class="history-event-filters">
      <span class="history-event-label"><Icon name="list-filter" />{p.live ? "Filter in History" : "Add filter"}</span>
      <div class="history-event-groups">
        <div class="history-event-actions">{filters(() => p.filters[0])}</div>
        <div class="history-event-actions">
          {filters(() => p.filters[1])}
          <Show when={p.more.length && !more()}>
            <span ref={moreButton}><Button cls="history-event-secondary" kind="quiet" icon="chevron-down" label="More"
              expanded={false} controls={moreId} onClick={() => toggleMore(true)} /></span>
          </Show>
        </div>
        <div id={moreId} class="history-event-actions" hidden={!more()}>
          {filters(() => p.more)}
          <Show when={more()}>
            <span ref={lessButton}><Button cls="history-event-secondary history-event-less" kind="quiet" icon="chevron-down" label="Less"
              expanded={true} controls={moreId} onClick={() => toggleMore(false)} /></span>
          </Show>
        </div>
      </div>
    </div>
    <Show when={p.related}>{link => <a class="btn quiet history-event-link" href={link().href}
      onClick={e => {
        if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
        e.preventDefault();
        link().open();
      }}>{link().label}<Icon name="external-link" /></a>}</Show>
  </article>;
}
