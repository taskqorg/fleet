// Semantic data tables (OR-25, modern-web-guidance responsive-table & sortable-table), tabs, and disclosures.
import { createEffect, createMemo, createSignal, For, onSettled, Show, untrack } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Menu, MenuContent, MenuItem, MenuTrigger, Tabs, TabsList, TabsTab } from '@ui-sdk/solid';
import { Icon } from './primitives.tsx';

/** Semantic table whose frame stacks rows at narrow widths (OR-66). Body cells supply their stacked data-label. */
export function DataTable(p: {
  label: string;
  head: JSX.Element;
  children: JSX.Element;
  cls?: string;
  /** A compact table with shared column headers at every width. */
  keepColumns?: boolean;
}) {
  return (
    <div class="table-frame" data-ui="data-table" tabindex={0} role="region" aria-label={p.label}>
      <table class={['limit-table', p.cls, { 'keep-columns': p.keepColumns }]} role="table">
        <thead role="rowgroup">{p.head}</thead>
        <tbody role="rowgroup">{p.children}</tbody>
      </table>
    </div>
  );
}

/**
 * One body row of a DataTable (controls/data-list.md#table-row): the whole row opens its item (OR-26). The name cell holds
 * the row's one focusable control, so the row is reached by Tab and opened with Enter; `selected` marks the open item.
 */
export function TableRow(p: { selected?: boolean; onOpen?: () => void; children: JSX.Element }) {
  return (
    <tr class={['t-row', { sel: !!p.selected, opens: !!p.onOpen }]} onClick={() => p.onOpen?.()}>
      {p.children}
    </tr>
  );
}

/** The name cell of a TableRow: state icon (OR-22), then the name as the row's button; it takes the free width (OR-21). */
/** `current` marks the open item for assistive technology (aria-current on the name button). */
export function TableName(p: { lead?: JSX.Element; label: string; onOpen?: () => void; current?: boolean }) {
  return (
    <th scope="row" class="t-name">
      <span class="t-name-in">
        {p.lead}
        <Show when={p.onOpen} fallback={<span class="t-label">{p.label}</span>}>
          {open => <button type="button" class="t-label" aria-current={p.current ? 'true' : undefined} onClick={e => { e.stopPropagation(); open()(); }}>{p.label}</button>}
        </Show>
      </span>
    </th>
  );
}

/** Sortable `<th scope="col">` header cell following modern-web-guidance sortable-table. */
export function SortColHead(p: {
  label: string;
  active: boolean;
  dir: 'ascending' | 'descending';
  numeric?: boolean;
  onSort: () => void;
}) {
  return (
    <th scope="col" class={p.numeric ? 'num' : undefined} aria-sort={p.active ? p.dir : undefined}>
      <button type="button" class="sort-btn" onClick={() => p.onSort()}>
        <span>{p.label}</span>
        <Show when={p.active}>
          <Icon name={p.dir === 'ascending' ? 'arrow-up-narrow-wide' : 'arrow-down-wide-narrow'} />
        </Show>
      </button>
    </th>
  );
}

/**
 * Accessible single-row tablist powered by @ui-sdk/solid Tabs (selection follows click/focus, arrow-key navigation).
 * The bar never wraps and never scrolls sideways (OR-25, tab-bar.md): tabs that do not fit fold into a last More menu,
 * and the current tab always stays in the bar.
 */
export function TabBar<T extends string>(p: {
  label: string;
  tabs: readonly { id: T; label: string; count?: number }[];
  value: T;
  onChange: (id: T) => void;
  cls?: string;
}) {
  type Tab = (typeof p.tabs)[number];
  let wrap!: HTMLDivElement;
  let sizing!: HTMLDivElement;
  const [dimensions, setDimensions] = createSignal<{
    room: number; gap: number; more: number; widths: Map<string, number>;
  }>();
  const shown = createMemo(() => {
    const tabs = p.tabs;
    const size = dimensions();
    if (!size || tabs.some(t => !size.widths.has(t.id))) return tabs.filter(t => t.id === p.value);
    const width = (tab: Tab) => size.widths.get(tab.id)!;
    const total = tabs.reduce((sum, tab) => sum + width(tab), 0) + size.gap * (tabs.length - 1);
    if (total <= size.room) return tabs;
    const current = tabs.find(t => t.id === p.value);
    const head = current ? [current] : [];
    let used = size.more + (current ? width(current) + size.gap : 0);
    for (const tab of tabs) {
      if (tab === current) continue;
      used += width(tab) + size.gap;
      if (used > size.room) break;
      head.push(tab);
    }
    return head.sort((a, b) => tabs.indexOf(a) - tabs.indexOf(b));
  });
  const rest = createMemo(() => p.tabs.filter(tab => !shown().some(visible => visible.id === tab.id)));
  const layout = () => {
    const list = sizing.firstElementChild!;
    const gap = parseFloat(getComputedStyle(list).columnGap) || 0;
    const widths = new Map([...list.querySelectorAll<HTMLElement>('[data-tab-size]')]
      .map(tab => [tab.dataset.tabSize!, tab.getBoundingClientRect().width]));
    setDimensions({ room: wrap.clientWidth, gap, more: sizing.lastElementChild!.getBoundingClientRect().width, widths });
  };
  // Measure inert copies. Updating a count never inserts overflow tabs into the interactive list.
  onSettled(() => {
    const observer = new ResizeObserver(layout);
    observer.observe(wrap);
    observer.observe(sizing);
    layout();
    return () => observer.disconnect();
  });
  createEffect(() => JSON.stringify(p.tabs.map(tab => [tab.id, tab.label, tab.count !== undefined])), () => {
    const frame = requestAnimationFrame(layout);
    return () => cancelAnimationFrame(frame);
  });
  const count = (tab: Tab) => tab.count || undefined;
  return (
    <div ref={wrap} class={['tabs-fit', p.cls]} data-ui="tab-bar">
      <div ref={sizing} inert aria-hidden="true" class="tabs-sizing">
        <div class="tabs">
          <For each={p.tabs} keyed={t => t.id}>{tab => (
            <span class="tab-measure" data-tab-size={tab().id}>
              <span>{tab().label}</span>
              <Show when={tab().count !== undefined}><span class="tab-n mono" /></Show>
            </span>
          )}</For>
        </div>
        <span class="tab-more">More<Icon name="chevron-down" /></span>
      </div>
      <Tabs
        style={{ display: 'contents' }}
        value={p.value}
        loop={true}
        onValueChange={v => {
          if (v !== null) p.onChange(v as T);
        }}
      >
        <TabsList class="tabs" data-ui="tabs" aria-label={p.label}>
          <For each={shown()} keyed={t => t.id}>
            {t => (
              <TabsTab value={t().id}>
                <span>{t().label}</span>
                <Show when={t().count !== undefined}><span class="tab-n mono" title={count(t())?.toString()}>{count(t())?.toString().padStart(5, '\u00a0')}</span></Show>
              </TabsTab>
            )}
          </For>
        </TabsList>
      </Tabs>
      <Show when={rest().length > 0}>
        <Menu container={wrap?.closest<HTMLElement>('.th-dark, .th-light') ?? undefined}>
          <MenuTrigger class="tab-more">More<Icon name="chevron-down" /></MenuTrigger>
          <MenuContent class="menu" side="bottom" align="end">
            <For each={rest()} keyed={t => t.id}>
              {t => (
                <MenuItem render={itemProps => <button {...itemProps} type="button" />} onSelect={() => p.onChange(t().id)}>
                  {t().label}<Show when={t().count}> <span class="tab-n mono">{t().count}</span></Show>
                </MenuItem>
              )}
            </For>
          </MenuContent>
        </Menu>
      </Show>
    </div>
  );
}

/** Native disclosure widget (`details`/`summary`) for secondary or advanced content. */
export function Disclosure(p: {
  summary: JSX.Element;
  summaryClass?: string;
  cls?: string;
  open?: boolean;
  onToggle?: (open: boolean) => void;
  children: JSX.Element;
}) {
  return (
    <details class={['disclosure', p.cls ?? ''].filter(Boolean)} data-ui="disclosure" open={p.open} onToggle={e => p.onToggle?.(e.currentTarget.open)}>
      <summary class={p.summaryClass}>{p.summary}</summary>
      {p.children}
    </details>
  );
}

// The address whose open row was last scrolled into view (ReflowRow).
let revealedAt = '';

/** Where a ReflowRow cell goes in a narrow frame: beside the name (state), on the second line (meta), or last on it (time). */
export type ReflowPart = 'state' | 'meta' | 'time';

/**
 * A table that never scrolls sideways (owner rule; controls/data-list.md#reflow-table): columns while its frame is wide;
 * in a narrow frame (a phone, a narrow work area) each row becomes two lines, the name with its state, then the meta
 * facts joined by `·` with the time last. `cols` is the wide grid-template-columns, one track per header
 * (modern-web-guidance responsive-table: a container query on the table's own width; the headers stay column headers).
 */
export function ReflowTable(p: { label: string; head: string[]; cols: string; children: JSX.Element }) {
  return (
    <div class="reflow-frame" data-ui="reflow-table">
      <div class="reflow" role="table" aria-label={p.label} style={{ '--reflow-cols': p.cols }}>
        <div class="reflow-head" role="row"><For each={p.head}>{h => <span role="columnheader">{h}</span>}</For></div>
        {p.children}
      </div>
    </div>
  );
}

/** One row of a ReflowTable: the whole row opens it (OR-26) and its name is the row's button; while `selected`, `detail` shows under it at full width; a row selected when it appears scrolls into view and takes the focus. */
export function ReflowRow(p: {
  name: string; subtitle?: string; lead?: JSX.Element; selected?: boolean; onOpen?: () => void;
  revealBlock?: ScrollLogicalPosition;
  cells: { part: ReflowPart; el: JSX.Element }[]; detail?: JSX.Element;
}) {
  // A row that is open when it appears (a deep link such as /system/access?server=pds9, a reload) scrolls to the top of
  // its column by default and takes focus. A caller may keep visible context above it by using the nearest position. A row opened by a click stays put.
  let row: HTMLDivElement | undefined;
  onSettled(() => {
    // Once per address: a row that remounts on the same link (a facet switch and back) does not jump again.
    const at = location.pathname + location.search;
    if (!untrack(() => p.selected) || revealedAt === at) return;
    revealedAt = at;
    const frame = requestAnimationFrame(() => {
      row?.scrollIntoView({ block: p.revealBlock ?? 'start' });
      row?.querySelector<HTMLElement>('button.t-label')?.focus({ preventScroll: true });
    });
    return () => cancelAnimationFrame(frame);
  });
  return (
    <>
      <div ref={el => { row = el; }} class={['reflow-row', { sel: !!p.selected, opens: !!p.onOpen }]} role="row" onClick={() => p.onOpen?.()}>
        <span class="reflow-name" role="rowheader">
          {p.lead}
          <Show when={p.onOpen} fallback={<span class="t-label">{p.name}</span>}>
            {open => <button type="button" class="t-label" aria-expanded={p.selected ? 'true' : 'false'} onClick={e => { e.stopPropagation(); open()(); }}>{p.name}</button>}
          </Show>
          <Show when={p.subtitle}><span class="reflow-subtitle">{p.subtitle}</span></Show>
        </span>
        <For each={p.cells}>{c => <span class={[`reflow-${c.part}`, { 'reflow-empty': c.el == null || c.el === '' }]} role="cell">{c.el}</span>}</For>
      </div>
      <Show when={p.selected}><div class="reflow-detail" role="row"><div role="cell">{p.detail}</div></div></Show>
    </>
  );
}
