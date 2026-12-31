import { createMemo, createSignal, For, Show } from 'solid-js';
import { Button, Empty, Icon, SearchBox } from './primitives.tsx';
import type { NavItem } from './navigation.tsx';
import { useReorder } from './reorder.tsx';
import { matchSearch } from '../search.ts';

export type MenuDestination = Omit<NavItem, 'href'> & {
  href: string;
  detail?: string;
  menuLabel?: string;
};

export type MenuGroup = { title: string; rows: readonly MenuDestination[] };

export function MenuEditor(p: {
  items: readonly MenuDestination[];
  groups: readonly MenuGroup[];
  custom: boolean;
  onOpen: (row: MenuDestination, opener: HTMLAnchorElement) => void;
  onToggle: (id: string) => void;
  onOrder: (ids: string[]) => void;
  onReset: () => void;
}) {
  const [query, setQuery] = createSignal('');
  const [open, setOpen] = createSignal(p.items.length > 0);
  const [confirm, setConfirm] = createSignal(false);
  const [message, announce] = createSignal('');
  let list: HTMLOListElement | undefined;
  let search: HTMLDivElement | undefined;
  const items = createMemo(() => new Map(p.items.map(row => [row.id, row])));
  const keys = createMemo(() => p.items.map(row => row.id));
  const reorder = useReorder({
    keys,
    label: key => items().get(key)?.label ?? '',
    root: () => list,
    onOrder: p.onOrder,
    focus: key => list?.querySelector<HTMLElement>(`[data-reorder-key="${CSS.escape(key)}"] a`)?.focus({ preventScroll: true }),
  });
  const results = createMemo(() => p.groups.map(group => ({
    title: group.title,
    rows: group.rows.filter(row => matchSearch(query(), [row.label, row.detail].filter(Boolean).join(' '))),
  })));
  const toggle = (row: MenuDestination) => {
    const present = items().has(row.id);
    p.onToggle(row.id);
    announce(`${row.label} ${present ? 'removed from' : 'pinned to'} your menu.`);
  };
  const openLink = (event: MouseEvent & { currentTarget: HTMLAnchorElement }, row: MenuDestination) => {
    if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    p.onOpen(row, event.currentTarget);
  };
  const reset = () => <Show when={p.custom}>
    <Show when={confirm()} fallback={<Button label="Reset menu" kind="quiet" icon="rotate-ccw" onClick={() => setConfirm(true)} />}>
      <div class="personal-reset" role="group" aria-label="Restore the standard menu">
        <span>Restore the standard menu?</span>
        <Button label="Restore" onClick={() => {
          p.onReset();
          setConfirm(false);
          announce('Standard menu restored.');
          search?.querySelector('input')?.focus();
        }} />
        <Button label="Cancel" kind="quiet" onClick={() => setConfirm(false)} />
      </div>
    </Show>
  </Show>;
  return <div class="personal-page" data-ui="personal-menu">
    <div class="sr-only" role="status">{message()}</div>
    <div class="personal-layout">
      <section class="personal-order">
        <div class="personal-order-head">
          <h2>{p.items.length || open() ? 'My menu' : 'Edit menu'}</h2>
          <Button label={open() ? 'Collapse menu order' : 'Show menu order'} cls="personal-order-toggle"
            icon="chevron-down" iconOnly kind="quiet" expanded={open()} controls="menu-order" onClick={() => setOpen(!open())} />
        </div>
        <div id="menu-order" class={{ 'personal-order-closed': !open() }}>
          <p class="personal-detail">First four appear in the phone bar.</p>
          <ol class="personal-edit-list" aria-label="Menu order" ref={el => { list = el; }}>
            <For each={reorder.order()} fallback={<li class="personal-detail">Pin an item to get started.</li>}>{(key, index) => {
              const row = () => items().get(key);
              return <li class={{ 'personal-phone-boundary': index() === 4 }} {...reorder.item(key)}>
                <Show when={row()}>{get => <>
                  <span class="personal-grip"><Icon name="grip" /></span>
                  <a href={get().href} onClick={event => openLink(event, get())} aria-description="Space to reorder">
                    <Icon name={get().icon} /><span>{get().menuLabel ?? get().label}</span>
                  </a>
                  <Button label={'Remove ' + (get().menuLabel ?? get().label)} icon="pin-off" iconOnly kind="quiet" cls="personal-pin"
                    onClick={() => {
                      const at = index();
                      toggle(get());
                      requestAnimationFrame(() => {
                        const links = list?.querySelectorAll<HTMLAnchorElement>('li a');
                        (links?.[Math.min(at, links.length - 1)] ?? search?.querySelector('input'))?.focus();
                      });
                    }} />
                </>}</Show>
              </li>;
            }}</For>
          </ol>
          {reorder.view()}
          {reset()}
        </div>
      </section>
      <div class="personal-catalogue">
        <div class="personal-toolbar">
          <div class="personal-search" ref={el => { search = el; }}>
            <SearchBox label="Find in catalogue" value={query()} onInput={setQuery} always />
          </div>
          <Show when={!open()}><div class="personal-reset-mobile">{reset()}</div></Show>
        </div>
        <div class="personal-groups">
          <For each={[0, 1]}>{column => <div class="personal-column">
            <For each={column === 0 ? results().slice(0, 1) : results().slice(1)} keyed={group => group.title}>{group =>
              <Show when={group().rows.length}><section class="personal-group">
                <h2>{group().title}</h2>
                <ul aria-label={group().title}>
                  <For each={group().rows} keyed={row => row.id}>{row => <li class="personal-row">
                    <a href={row().href} onClick={event => openLink(event, row())}>
                      <Icon name={row().icon} /><span>{row().label}</span>
                      <Show when={row().detail}><small>{row().detail}</small></Show>
                    </a>
                    <Button label={(items().has(row().id) ? 'Remove ' : 'Pin ') + (row().menuLabel ?? row().label)}
                      tip={items().has(row().id) ? 'Remove from menu' : 'Pin to menu'}
                      icon={items().has(row().id) ? 'pin' : 'pin-off'} iconOnly pressed={items().has(row().id)}
                      kind="quiet" cls="personal-pin" onClick={() => toggle(row())} />
                  </li>}</For>
                </ul>
              </section></Show>
            }</For>
          </div>}</For>
        </div>
        <Show when={query() && !results().some(group => group.rows.length)}><Empty text="No matches." /></Show>
      </div>
    </div>
  </div>;
}
