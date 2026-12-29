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
  const filter = (f: Filter) => {
    const action = () => `${f.selected ? 'Remove' : 'Add'} filter · ${f.field} · ${f.label}`;
    return <Button cls="history-event-filter" icon={f.selected ? 'check' : 'plus'} kind="quiet"
      label={f.label} name={action()} tip={action()} pressed={f.selected} onClick={f.toggle} />;
  };
  const metadata = () => [p.connection, p.status && `HTTP ${p.status}`, p.ms == null ? undefined : `${p.ms} ms`].filter(Boolean).join(' · ');
  return <article class="history-event-card" id={p.id} aria-label="Event details">
    <div class="history-event-bar">
      <time class="mono" datetime={new Date(p.at).toISOString()}>{exact(p.at, true)}</time>
      <Show when={metadata()}><span class="history-event-meta mono">{metadata()}</span></Show>
      <Button kind="quiet" label="±5m" icon="clock" name="Five minutes before and after this event" onClick={p.around} />
      <Button kind="quiet" label="Close event details" icon="x" iconOnly onClick={p.close} />
    </div>
    <Show when={p.failure}><div class="history-event-failure">{p.failure}</div></Show>
    <div class="history-event-filters">
      <span class="history-event-label"><Icon name="list-filter" />Add filter</span>
      <div class="history-event-groups">
        <For each={p.filters}>{(group, index) => <div class="history-event-actions">
          <For each={group}>{filter}</For>
          <Show when={index() === 1 && p.more.length}>
            <Button kind="quiet" icon={more() ? undefined : 'chevron-down'} label={more() ? 'Less' : 'More'}
              expanded={more()} controls={moreId} onClick={() => setMore(!more())} />
          </Show>
        </div>}</For>
        <div id={moreId} class="history-event-actions" hidden={!more()}><For each={p.more}>{filter}</For></div>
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
