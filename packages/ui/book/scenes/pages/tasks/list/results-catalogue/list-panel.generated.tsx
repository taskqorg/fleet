// Body extracted by T232 from the pinned ListPagePanel. It uses the private catalogue port.
import { Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  ListFrame, FilterBar, Presets, StateCounters, GroupHeader, GroupControl, SortControl, VirtualList,
  ContextMenu, SelectBar, SelectToggle, RowPin, RowCheck, copyText, actions, EntityCode, ErrorBanner,
  Skeleton, catalogueRow, type IconName, type Family, type StateOf, type Chip, type Tone, type SortField,
} from '../../../../../../src/index.ts';
import type { ListPage, ListRow } from './panel-port.ts';
type MenuItems = Parameters<typeof ContextMenu>[0]['items'];
type BarActions = Parameters<typeof SelectBar>[0]['actions'];
export function ListPagePanel<R extends ListRow, F extends Family, G extends string>(p: {
  page: ListPage<R>;
  /** Plural noun of the error banners: "Tasks did not load", "Pinned tasks did not load". */
  noun: string;
  placeholder: string;
  family: F;
  groups: readonly (readonly [G, string])[];
  sorts: readonly SortField[];
  /** Tools after Select, Group and Sort. */
  tools?: JSX.Element;
  /** Filters applied from outside the query (Delivery: the picked pace day), each removable. */
  chips?: Chip[]; onRemoveChip?: (c: Chip) => void;
  /** Optional tooltip / accessible description per system preset name. */
  systemTips?: Record<string, string>;
  /** The state counters' accessible name; `<noun> by state` by default. */
  countersLabel?: string;
  /** Counts per state that are unknown (`?`, never 0): some source data did not load. */
  countsUnknown?: boolean;
  /** Selection bar actions after Pin and Unpin; built only in selection mode. */
  actions: () => BarActions;
  /** Row menu items after Open, Pin, Select, Copy code and Copy link. */
  menu: (r: R) => MenuItems;
  /** Shown above the confirmation and the rows: what the page leads with on a narrow screen (Conversations: the waiting cards). */
  lead?: JSX.Element;
  /** A pending confirmation, shown above the banners. */
  confirm?: JSX.Element;
  /** The empty state when nothing loaded and nothing failed. */
  empty: JSX.Element;
  listLabel: string;
  title: (r: R) => string;
  /** A group header's icon, from the grouping and the group key. */
  groupIcon: (group: string, key: string) => IconName;
  /** A group header's tone (Delivery: the stage's); neutral by default. */
  groupTone?: (group: string, key: string) => Tone;
  /** The state icon cell. */
  state: (r: R) => JSX.Element;
  /** Content before the title link. */
  before?: (r: R) => JSX.Element;
  facts: (r: R) => JSX.Element;
  focused?: string;
  /** Rows under a row, spanning its width ; the list then measures its rows. */
  after?: (r: R) => JSX.Element;
  /** A class on the panel, for a page's own row layout (Conversations: the phone row). */
  cls?: string;
  /** Rows of their own height (two-line titles, rows under a row): measured once, cached by key. */
  dynamic?: boolean;
}) {
  const g = p.page;
  const rowMenu = (r: R): MenuItems => [
    { label: 'Open', icon: actions.open, onClick: () => g.set(g.opening(r)) },
    { label: g.pins.has(r.id) ? 'Unpin' : 'Pin', icon: g.pins.has(r.id) ? 'pin-off' : 'pin', onClick: () => g.pins.toggle(r.id) },
    { label: g.sel.includes(r.id) ? 'Deselect' : 'Select', icon: 'square', onClick: () => g.select(r) },
    { label: 'Copy code', icon: actions.copy, onClick: () => copyText(r.code ?? r.id) },
    { label: 'Copy link', icon: 'link', onClick: () => copyText(new URL(g.href(g.opening(r)), location.href).href) },
    ...p.menu(r),
  ];
  return <section class={['panel', p.cls]} ref={el => g.setPinRoot(el, p.title)}>
    <ListFrame pending={g.list.pending} bar={<FilterBar query={g.query} placeholder={p.placeholder} onQuery={g.setQuery} shown={g.shown} total={g.list.total} chips={p.chips} onRemove={p.onRemoveChip}
      extra={<Presets system={g.views.list.filter(v => v.system).map(v => v.name)} systemTips={p.systemTips} presets={g.views.list.filter(v => !v.system).map(v => v.name)} active={g.activePreset} onPick={g.pick}
        onSave={g.save} onUnpin={g.views.remove} />}
      counters={<StateCounters family={p.family} label={p.countersLabel ?? `${p.noun} by state`} pending={g.list.pending} unknown={!g.isLocal && !g.list.at} counts={(p.countsUnknown ? Object.fromEntries(Object.keys(g.list.counts).map(k => [k, null])) : g.list.counts) as Partial<Record<StateOf<F>, number | null>>} active={g.states as StateOf<F>[]} onAll={() => g.set({ state: [], preset: undefined })}
        onToggle={(x: StateOf<F>) => { const s = String(x); g.set({ state: g.states.includes(s) ? g.states.filter(y => y !== s) : [...g.states, s], preset: undefined }); }} />}
      tools={<>
        <SelectToggle on={g.selecting} onClick={() => g.selecting ? g.leave() : g.setSelectOn(true)} />
        <GroupControl value={g.group as G} options={p.groups} onChange={x => g.set({ group: x, preset: undefined })} />
        <SortControl value={g.sort} fields={p.sorts} onChange={v => g.set({ sort: v, preset: undefined })} />
        {p.tools}
      </>}
      selection={g.selecting && <SelectBar count={g.chosen.length} total={g.displayed.length} onAll={() => { g.setSelectOn(true); g.setConfirm(null); g.set({ sel: g.displayed.map(r => r.id) }); }} onNone={() => { g.setSelectOn(true); g.setConfirm(null); g.set({ sel: [] }); }} onExit={g.leave} actions={[
        { label: 'Pin', icon: 'pin', onClick: () => g.pinAll(true), disabledReason: g.chosen.length && g.chosen.every(r => g.pins.has(r.id)) ? 'All pinned' : undefined },
        { label: 'Unpin', icon: 'pin-off', onClick: () => g.pinAll(false), disabledReason: g.chosen.some(r => g.pins.has(r.id)) ? undefined : 'None pinned' },
        ...p.actions(),
      ]} />} />}>
      {p.lead}
      {p.confirm}
      {g.bulkError && <ErrorBanner text={g.bulkError} />}
      {g.list.error && <ErrorBanner text={g.list.at ? `${p.noun} may be out of date: ${g.list.error}` : `${p.noun} did not load: ${g.list.error}`} onRetry={g.list.reload} />}
      {g.pinnedDoc.error && <ErrorBanner text={`Pinned ${p.noun.toLowerCase()} did not load: ${g.pinnedDoc.error}`} onRetry={g.pinnedDoc.reload} />}
      {!g.displayed.length && (g.list.shownKey === null || g.list.pending || (!g.isLocal && g.pins.ids.length > 0 && g.pinnedDoc.data === null && !g.pinnedDoc.error)) ? <Skeleton rows={8} />
        : !g.displayed.length ? (g.list.error || g.pinnedDoc.error ? null : p.empty)
        : <VirtualList keepRowFocus items={g.items} getKey={i => i.kind === 'group' ? 'g:' + i.key : i.r.id} rowHeight={catalogueRow()} dynamic={p.dynamic} follow="top" label={p.listLabel} onEnd={g.list.more} endKey={g.endKey}
          columns={`${g.selecting ? '1.25rem ' : ''}1.25rem minmax(0,1fr) auto`} rowClass={i => i.kind === 'group' ? 'grp' : `${p.focused !== undefined && (i.r.id === p.focused || g.focusOf(i.r) === p.focused) ? 'sel' : ''}${g.sel.includes(i.r.id) ? ' checked' : ''}${i.pinned ? ' pin-row' : ''}`}
          onRowMenu={(i, at) => { if (i.kind === 'row') g.setMenu({ r: i.r, at }); }}
          rowProps={i => (i.kind === 'row' && i.pinned && !g.selecting ? g.reorder.item(i.r.id) : undefined)}
          render={i => i.kind === 'group'
            ? <GroupHeader icon={i.icon ?? p.groupIcon(g.rowsGroup, i.key)} tone={i.icon ? undefined : p.groupTone?.(g.rowsGroup, i.key)} label={i.label} count={i.count} open={!g.closed.has(i.key)} onToggle={() => g.toggleGroup(i.key)} />
            : <>
              <Show when={g.selecting}><span class="lead"><RowCheck checked={g.sel.includes(i.r.id)} label={'Select ' + p.title(i.r)} onToggle={() => g.select(i.r)} /></span></Show>
              <Show when={i.pinned}><span class="lead"><RowPin label={p.title(i.r)} onToggle={() => {
                // In selection mode the pin selects like the rest of the row; otherwise it unpins and focus follows the row to its group.
                if (g.selecting) return g.select(i.r);
                g.pins.toggle(i.r.id); requestAnimationFrame(() => document.querySelector<HTMLElement>(`.vl-row[data-key="${CSS.escape(i.r.id)}"] .row-link`)?.focus({ preventScroll: true }));
              }} /></span></Show>
              <span class="lead">{p.state(i.r)}</span>
              <span class="tt">{p.before?.(i.r)}<a class="title row-link" href={g.href(g.opening(i.r))} aria-keyshortcuts="P X"
                onClick={e => { if (e.ctrlKey || e.metaKey || e.altKey) return; e.preventDefault(); if (g.selecting || e.shiftKey) g.select(i.r); else g.set(g.opening(i.r)); }}
                onKeyDown={e => {
                  if (e.altKey || e.ctrlKey || e.metaKey) return;
                  if (e.key === 'p') { e.preventDefault(); g.pins.toggle(i.r.id); }
                  else if (e.key === 'x') { e.preventDefault(); g.select(i.r); }
                  // The Menu key and Shift+F10 fire contextmenu on the row: onRowMenu opens the menu.
                }}>{p.title(i.r)}</a><EntityCode code={i.r.code} id={i.r.id} kind={g.entity} form="code" /></span>
              <span class="rz">{p.facts(i.r)}</span>
              <Show when={p.after}>{a => a()(i.r)}</Show>
            </>} />}
      {g.reorder.view()}
    </ListFrame>
    <Show when={g.menu} keyed>{m => <ContextMenu at={m.at} label={p.title(m.r)} items={rowMenu(m.r)} onClose={g.closeMenu} />}</Show>
  </section>;
}
