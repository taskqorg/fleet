import { createMemo, createSignal, onCleanup } from 'solid-js';
import { CatalogueTree, DetailHead, Empty, ListDetail, AutomationOverviewContent } from '../../../../../src/index.ts';
import { automationFixture, periods } from './fixture.ts';

const roots = [
  { id: 'problems', label: 'Problems', icon: 'circle-alert' },
  { id: 'access', label: 'Access', icon: 'shield' },
  { id: 'hosts', label: 'Hosts', icon: 'panels-top-left' },
  { id: 'accounts', label: 'Accounts & limits', icon: 'gauge' },
  { id: 'connections', label: 'Connections & keys', icon: 'shield' },
  { id: 'agents', label: 'Agents', icon: 'bot' },
  { id: 'triggers', label: 'Triggers', icon: 'repeat' },
  { id: 'runners', label: 'Runners', icon: 'play' },
  { id: 'spend', label: 'Spend', icon: 'chart-no-axes-column' },
] as const;

export default function Scene() {
  const [open, setOpen] = createSignal(true);

  const [period, setPeriod] = createSignal('2026-12-09');
  const [settings, setSettings] = createSignal<Record<string, boolean>>({});
  const rows = createMemo(() => automationFixture(period()).map(row => {
    const enabled = settings()[row.key];
    return { ...row, evidence: <p>{row.evidence}</p>,
      ...(enabled === undefined ? {} : { enabled, setBy: 'You', state: enabled ? row.state : 'paused' as const }) };
  }));

  let returnFocus: MutationObserver | undefined;
  onCleanup(() => returnFocus?.disconnect());

  function close() {
    const tree = document.querySelector('.trigger-preview-tree');
    if (tree) {
      function restore() {
        const row = tree?.querySelector<HTMLElement>('[data-node-id=triggers]');
        if (!row) return;
        row.focus();
        if (document.activeElement === row) returnFocus?.disconnect();
      }

      // At phone width the virtual tree mounts its rows after the list becomes visible.
      returnFocus = new MutationObserver(restore);
      returnFocus.observe(tree, { childList: true, subtree: true });
      requestAnimationFrame(restore);
    }
    setOpen(false);
  }

  return (
    <ListDetail
      list={<CatalogueTree fill class="trigger-preview-tree" label="System" nodes={roots.map(root => ({ ...root, root: true }))}
        selectedId={open() ? 'triggers' : undefined} onSelect={node => { if (node.id === 'triggers') setOpen(true); }} />}
      detailKey={open() ? 'triggers' : undefined}
      detail={open() ? (
        <article class="detail" data-ui="detail" aria-label="Triggers" tabindex={-1}>
          <DetailHead title="Triggers" onClose={close} />
          <AutomationOverviewContent rows={rows()} periods={periods} period={period()} onPeriod={setPeriod}
            onEnable={(key, enabled) => setSettings(current => ({ ...current, [key]: enabled }))} />
        </article>
      ) : undefined}
      idle={<Empty text="Two trigger findings are open." />}
    />
  );
}
