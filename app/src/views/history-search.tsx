import { createMemo, createSignal, createUniqueId, For, Show } from 'solid-js';
import { Button, ErrorBanner, SearchBox, glossary, plural } from '../../../packages/ui/src/index.ts';

export type SearchChoice = {
  key: string;
  label: string;
  detail?: string;
  count?: number;
  pressed?: boolean;
  expanded?: boolean;
  next?: boolean;
  select: () => void;
  alternate?: { include: boolean; select: () => void };
};

/** The grid keeps an input-focused cursor and also exposes its buttons to Tab and touch. */
export function HistorySearch(p: {
  label?: string;
  searchLabel?: string;
  text: string;
  onInput: (text: string) => void;
  open: boolean;
  onOpen: () => void;
  onClose: () => void;
  field?: string;
  onFields: () => void;
  reset: boolean;
  onReset: () => void;
  onBackspace: () => void;
  onEnter: () => void;
  editing?: { label: string; polarity?: () => void; remove: () => void };
  groups: readonly { heading?: string; rows: SearchChoice[] }[];
  conditions: readonly { label: string; timeRange?: boolean; edit?: () => void; remove: () => void }[];
  error: string | null;
  retry: () => void;
}) {
  const [active, setActive] = createSignal<string>();
  const rows = createMemo(() => p.groups.flatMap(g => g.rows));
  const activeIndex = () => rows().findIndex(r => r.key === active());
  const popup = () => p.open && !!(rows().length || p.editing || p.field || p.error);
  const label = () => p.label ?? 'History';
  const popupId = label().toLowerCase() + '-suggestions-' + createUniqueId();
  const rowId = (i: number) => `${popupId}-${i}`;
  let area: HTMLDivElement | undefined;
  let suppressOpen = false;
  const focusInput = () => area?.querySelector('input')?.focus({ preventScroll: true });
  const close = () => { setActive(undefined); p.onClose(); };
  const run = (action: () => void) => {
    setActive(undefined);
    // Focus before the action can remove the button that was activated.
    suppressOpen = true;
    focusInput();
    suppressOpen = false;
    action();
  };
  const onKey = (e: KeyboardEvent) => {
    const current = activeIndex();
    switch (e.key) {
      case 'ArrowUp':
      case 'ArrowDown': {
        e.preventDefault();
        p.onOpen();
        const n = rows().length;
        if (n) {
          const direction = e.key === 'ArrowDown' ? 1 : -1;
          const next = current < 0 ? direction === 1 ? 0 : n - 1 : (current + direction + n) % n;
          setActive(rows()[next].key);
          queueMicrotask(() => document.getElementById(rowId(next))?.scrollIntoView({ block: 'nearest', inline: 'nearest' }));
        }
        return true;
      }
      case 'Enter':
        e.preventDefault();
        if (p.open && current >= 0) run(rows()[current].select);
        else if (p.open && p.field && rows().length) run(rows()[0].select);
        else p.onEnter();
        return true;
      case 'Backspace':
        if (!p.text) {
          p.onBackspace();
          return true;
        }
        break;
      case 'Escape':
        e.preventDefault();
        close();
        return true;
    }
    return false;
  };
  return <div class="history-search" ref={el => { area = el; }}
    onFocusOut={e => { if (!(e.relatedTarget instanceof Node) || !e.currentTarget.contains(e.relatedTarget)) close(); }}
    onKeyDown={e => { if (!e.defaultPrevented && e.key === 'Escape' && p.open) { focusInput(); close(); } }}>
    <div class="history-search-line" role="search" aria-label={label()}>
      <Show when={p.conditions.length}>
        <div class="history-conditions" role="group" aria-label={label() + " conditions"}>
          <For each={p.conditions}>{term => <span class={['history-term', { 'history-term-time': term.timeRange }]}>
            <Show when={term.edit} fallback={<span>{term.label}</span>}>{edit =>
              <Button label={term.label} kind="quiet" onClick={() => run(edit())} />
            }</Show>
            <Button label={`Remove ${term.label}`} icon="x" iconOnly kind="quiet" onClick={() => run(term.remove)} />
          </span>}</For>
        </div>
      </Show>
      <SearchBox always label={p.searchLabel ?? `Search ${label().toLowerCase()}…`} value={p.text}
        suggestions={{ id: popupId, open: popup(), activeId: popup() && activeIndex() >= 0 ? rowId(activeIndex()) : undefined }}
        onSearchFocus={() => { if (!suppressOpen) p.onOpen(); }} onSearchKey={onKey}
        onInput={value => { setActive(undefined); p.onInput(value); }} />
      <div class={['history-reset', { 'history-reset-idle': !p.reset }]}>
        <Button label={p.label ? "Reset " + label().toLowerCase() + " filters" : glossary.resetHistory.label} icon="rotate-ccw" iconOnly kind="quiet" onClick={() => {
          suppressOpen = true;
          focusInput();
          suppressOpen = false;
          p.onReset();
        }} />
      </div>
      <Show when={popup()}>
        <div class="history-offers" id={popupId} role="grid" aria-label={label() + " suggestions"}>
          <Show when={p.editing}>{actions => <div class="history-offer-tools" role="row">
            <Show when={actions().polarity}>{action => <div role="gridcell"><Button label={actions().label} kind="quiet" onClick={() => run(action())} /></div>}</Show>
            <div role="gridcell"><Button label="Remove" kind="quiet" onClick={() => run(actions().remove)} /></div>
          </div>}</Show>
          <Show when={p.field}>{label => <div class="history-offer-tools" role="row">
            <div role="gridcell"><Button label={label()} name={`${label()} · All fields`} icon="arrow-left" kind="quiet" onClick={() => run(p.onFields)} /></div>
          </div>}</Show>
          <Show when={p.error}><div role="row"><div role="gridcell">
            <ErrorBanner text="Suggestions did not load." onRetry={p.retry} />
          </div></div></Show>
          <For each={p.groups}>{group => <div role="rowgroup" aria-label={group.heading}>
            <Show when={group.heading}><div role="row"><div role="columnheader"><h3>{group.heading}</h3></div></div></Show>
            <For each={group.rows}>{item => {
              const index = () => rows().findIndex(row => row.key === item.key);
              return <div class={['history-offer', { 'history-offer-active': item.key === active() }]} role="row">
                <div class="history-offer-main" role="gridcell" id={rowId(index())}>
                  <Button label={item.label} kind="quiet" pressed={item.pressed} expanded={item.expanded}
                    icon={item.expanded === undefined ? undefined : item.expanded ? 'chevron-down' : 'chevron-right'}
                    onClick={() => run(item.select)}>
                    <span>{item.label}<Show when={item.detail}><small>{item.detail}</small></Show></span>
                    <Show when={item.next}><span class="history-offer-next" aria-hidden="true">›</span></Show>
                  </Button>
                </div>
                <Show when={item.count !== undefined}><div class="history-offer-count" role="gridcell" aria-label={plural(item.count!, 'event')}>{item.count!.toLocaleString()}</div></Show>
                <Show when={item.alternate}>{action => <div role="gridcell">
                  <Button label={`${action().include ? 'Include' : 'Exclude'} ${item.label}`} icon={action().include ? 'plus' : 'minus'}
                    iconOnly kind="quiet" onClick={() => run(action().select)} />
                </div>}</Show>
              </div>;
            }}</For>
          </div>}</For>
        </div>
      </Show>
    </div>

  </div>;
}
