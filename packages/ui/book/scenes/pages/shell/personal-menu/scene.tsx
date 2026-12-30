import { createMemo, createSignal, Show } from 'solid-js';
import { AppShell, Icon, MenuEditor, type MenuDestination, type MenuGroup } from '../../../../../src/index.ts';
import { catalogue, groups, selectedOrder, standard } from './fixture.ts';

const rows = new Map(groups.flatMap(group => group.rows.map(row => [row.id, row] as const)));
const destination = (row: (typeof groups)[number]['rows'][number]): MenuDestination => ({
  ...row, href: '#' + row.href, detail: row.owner ?? row.detail,
  menuLabel: row.label === 'Agents' && row.owner ? row.label + ' · ' + row.owner : undefined,
});
const allSections = { ...catalogue, href: '#/all-sections' };
const navigationGroups: MenuGroup[] = groups.map(group => ({ title: group.title, rows: group.rows.map(destination) }));

export default function PersonalMenuScene(p: { path: string }) {
  const [order, setOrder] = createSignal<string[] | undefined>(p.path.endsWith('empty') ? [] : p.path.endsWith('standard') ? undefined : selectedOrder);
  const [current, setCurrent] = createSignal(catalogue.id);
  const items = createMemo(() => (order() ?? standard).flatMap(key => {
    const row = rows.get(key);
    return row ? [destination(row)] : [];
  }));
  const toggle = (key: string) => {
    const keys = order() ?? standard;
    setOrder(keys.includes(key) ? keys.filter(id => id !== key) : [...keys, key]);
  };
  return <AppShell nav={items().map(row => ({ ...row, label: row.menuLabel ?? row.label }))} current={current()}
    title={rows.get(current())?.label ?? catalogue.label} onGo={setCurrent}
    personal={{ catalogue: allSections, toggle,
      action: <a class="personal-shortcut" href={allSections.href} aria-current={current() === catalogue.id ? 'page' : undefined}
        onClick={e => { e.preventDefault(); setCurrent(catalogue.id); }}><Icon name={catalogue.icon} /><span>{catalogue.label}</span></a>,
    }} user={{ name: 'Design profile', onLogout: () => {} }}>
    <Show when={current() === catalogue.id} fallback={
      <section class="panel"><h2>{rows.get(current())?.label}</h2></section>
    }>
      <MenuEditor items={items()} groups={navigationGroups} custom={order() !== undefined}
        onOpen={row => setCurrent(row.id)} onToggle={toggle} onOrder={setOrder} onReset={() => setOrder(undefined)} />
    </Show>
  </AppShell>;
}
