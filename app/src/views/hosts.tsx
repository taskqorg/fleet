// System (docs/design-system/pages/system.md, canvas board/screens/system.bl): one CatalogueTree with the roots Hosts,
// Accounts & limits, Connections & keys, Runners, Spend and People (owner only) in the control column; the work area
// shows the readiness and spend summary when idle, or the opened host, account, connection, person, Runners or Spend.
// The screens keep their earlier internal paths (/hosts, /hosts/limits, /keys, /runners, /spend, /humans); the address
// bar shows /system/... (app/src/routes.ts). Staleness is decided on the client from lastSeenAt (no write happens when a
// host stops polling), re-evaluated every 5 s.
import { HostHealth } from './host-health.tsx';
import { createEffect, createMemo, createSignal, For, Match, onCleanup, Show, Switch, type Accessor } from 'solid-js';
import { useLocation } from '../router.ts';
import {
  AgeChip, Button, CatalogueTree, Choice, ContextMenu, DetailHead, DetailSection, Empty, EntityCode, ErrorBanner, Fact, FactCount, HostBand,
  KvRow, ListDetail, Num, OfflineMarker, ProblemRow, QuestionCard, RowFacts, SearchField, ShellActions, ShellStatus, Skeleton, StateBadge,
  actions, billedText, copyText, duration, glossary, harnesses, hostLabel, matchSearch, money, sandboxWriteText, spendOf, spendText,
  type CatalogueTreeNode, type GaugeProps, type SandboxProof, type WorkerSlotProps, type VirtualListHandle,
  timeOf,
  useTick,
} from '../../../packages/ui/src/index.ts';
import { op, type Ops } from '../api.ts';
import { closedGroups, flipGroup } from '../lists.ts';
import { listGroups, setListGroups, usePins, prefsRead } from '../prefs.ts';
import { useOp } from '../store.ts';
import type { HostAvailability, HostRow, HostReading, ProblemRow as ProblemRecord, ProcessReading, RunnerRun } from '../../../contracts/generated/ops.ts';
import { problemPausedOwnerLabel, problemWaitingOnYou } from './problem-signals.ts';
import { Limits } from './limits.tsx';
import { AccountDetail, accountHarness, accountName, nearLimit, tightest, useAccountLimits } from './accounts.tsx';
import { KeyDetail, KeysIdle, connectionScope, normalizeConnections, person } from './keys.tsx';
import { Runners } from './runners.tsx';
import { spendRequest } from './spend.tsx';
import { Humans } from './humans.tsx';
import { Access } from './access.tsx';
import { AgentGaps } from './agent-gaps.tsx';
import { Problems } from './problems.tsx';
import { Triggers } from './triggers.tsx';
import { restorePane } from '../route-return.ts';
import { FINDING, SystemIdle, SystemReadiness, expectedHostOffline, hostFailures, hostProblemFacts, hostProblemTitle } from './system-idle.tsx';
import { modelsText, useCompatProfiles } from './accounts.tsx';
import { ConnectionAdd, HostAdd, hostAvailabilityOptions } from './system-add.tsx';
import { HostUpdates } from './host-updates.tsx';
import { HostDiagnosis } from './host-diagnosis.tsx';
import { HostDiagnostics } from './host-diagnostics.tsx';
import { HostDisk } from './host-disk.tsx';
import { HostDiskCapacity } from './host-disk-capacity.tsx';
import { HostStorage } from './host-footprint.tsx';
import { profileGaps, type CompatAccount } from '../compat.ts';

export type InfraSection = 'hosts' | 'limits' | 'keys' | 'runners' | 'people' | 'access' | 'agents' | 'problems' | 'triggers';

const INFRA_PINS = 'infrastructure';
const INFRA_TREE_GROUPS = 'infrastructure:tree';
const ROOT_HOSTS_ID = 'root:hosts';
const ROOT_ACCOUNTS_ID = 'root:accounts';
const ROOT_KEYS_ID = 'root:keys';
const ROOT_PEOPLE_ID = 'root:people';
const NAV_RUNNERS_ID = 'nav:runners';
const NAV_ACCESS_ID = 'nav:access';
const NAV_SPEND_ID = 'nav:spend';
const NAV_AGENTS_ID = 'nav:agents';
const NAV_PROBLEMS_ID = 'nav:problems';
const NAV_TRIGGERS_ID = 'nav:triggers';
const DAY = 864e5;

const ms = (s: string) => timeOf(s, 0);
/**
 * The server's clock minus this browser's, from serverNow of the reply and the moment it arrived (judge ages on the server's
 * clock). A copy restored from the browser's store arrived at an unknown time: no offset, so its hosts age from then.
 */
export function useClockOffset(read: { data: { serverNow: number } | null; restored: boolean }): Accessor<number> {
  let arrivedData: unknown = null;
  let arrivedAt = 0;
  return createMemo(() => {
    const data = read.restored ? null : read.data;
    if (data && arrivedData !== data) {
      arrivedData = data;
      arrivedAt = Date.now();
    }
    return data ? data.serverNow - arrivedAt : 0;
  });
}
const m = (value: number | null | undefined) => ({ value: value ?? null, basis: value == null ? 'unavailable' : 'measured' } as const);

const rawNodeId = (nodeId: string): string => {
  const idx = nodeId.indexOf(':');
  return idx >= 0 ? nodeId.slice(idx + 1) : nodeId;
};

type ReadinessProbe = NonNullable<HostRow['readiness']>[number];

function readinessCheckLabel(entry: ReadinessProbe): string {
  const base = entry.check === 'claude-login' ? 'harness sign-in' : entry.check;
  const scope = [entry.project, entry.harness, entry.account].filter(Boolean).join(' · ');
  return scope ? `${base} (${scope})` : base;
}

function readinessWaitingLabel(hostId: string, entry: ReadinessProbe, problems: readonly ProblemRecord[]): string | undefined {
  if (entry.state !== 'failed') return undefined;
  const match = problems.find(p => {
    if (!problemWaitingOnYou(p) || !p.ownerPaused) return false;
    const data = p.data as { hostId?: unknown; check?: unknown; projectId?: unknown; harness?: unknown; accountId?: unknown; target?: unknown } | null | undefined;
    if (data?.hostId !== hostId || data?.check !== entry.check) return false;
    if ((entry.project ?? '') !== (typeof data.projectId === 'string' ? data.projectId : '')) return false;
    if ((entry.harness ?? '') !== (typeof data.harness === 'string' ? data.harness : '')) return false;
    if ((entry.account ?? '') !== (typeof data.accountId === 'string' ? data.accountId : '')) return false;
    const entryTarget = entry.target ?? '';
    const dataTarget = typeof data.target === 'string' ? data.target : '';
    if (entry.check === 'forge-login') {
      if (entryTarget.toLowerCase() !== dataTarget.toLowerCase()) return false;
    } else if (entryTarget !== dataTarget) {
      return false;
    }
    return true;
  });
  return match ? problemPausedOwnerLabel(match) : undefined;
}

function hostReadinessSub(h: HostRow, problems: readonly ProblemRecord[]): string | undefined {
  const entries = h.readiness ?? [];
  if (!entries.length) return undefined;
  const parts = entries.slice(0, 3).map(e => {
    const waiting = readinessWaitingLabel(h.id, e, problems);
    const label = e.check === 'browser-grant' ? readinessCheckLabel(e) : e.check === 'claude-login' ? 'harness sign-in' : e.check;
    return waiting ? `${label}: ${e.state} (${waiting})` : `${label}: ${e.state}`;
  });
  return entries.length > 3 ? `${parts.join(' · ')} +${entries.length - 3}` : parts.join(' · ');
}

/** Percent of cores busy and of memory used, from the host's latest load reading. */
const cpuPct = (l: HostRow['load']) => l?.load1 != null && l.cpus ? Math.min(100, 100 * l.load1 / l.cpus) : null;
const memPct = (l: HostRow['load']) => l?.memFree != null && l.memTotal ? 100 * (1 - l.memFree / l.memTotal) : null;

export function Hosts(props: { section?: InfraSection; id?: string }) {
  const section = () => props.section ?? 'hosts';
  const [, go] = useLocation();
  const [q, setQ] = createSignal('');
  const [menu, setMenu] = createSignal<{ node: CatalogueTreeNode; at: { x: number; y: number } } | null>(null);
  const tick = useTick(5000);

  const treeHandle: { current: VirtualListHandle | null } = { current: null };
  let treePanel: HTMLElement | undefined;
  let stopRestore: (() => void) | undefined;
  let focusFrame = 0;
  onCleanup(() => { cancelAnimationFrame(focusFrame); stopRestore?.(); });

  function closeTriggers() {
    setQ('');
    go('/system');
    stopRestore?.();
    cancelAnimationFrame(focusFrame);
    focusFrame = requestAnimationFrame(() => {
      if (!treePanel || section() !== 'hosts' || props.id) return;
      treeHandle.current?.scrollToKey(NAV_TRIGGERS_ID, 'center');
      stopRestore = restorePane(treePanel, { panes: [], focus: `[data-node-id="${NAV_TRIGGERS_ID}"]` });
    });
  }

  let hostReturn: { focus: string; top: number } | undefined;
  createEffect(() => [section(), props.id] as const, ([sec, id]) => {
    if (sec !== 'hosts') {
      hostReturn = undefined;
      return;
    }
    if (id || !hostReturn) return;
    const returning = hostReturn;
    hostReturn = undefined;
    stopRestore?.();
    cancelAnimationFrame(focusFrame);
    focusFrame = requestAnimationFrame(() => {
      if (!treePanel || section() !== 'hosts' || props.id) return;
      const scroller = treePanel.querySelector<HTMLElement>('.vl');
      const panes = scroller ? [{ index: 1, top: returning.top, kind: scroller.className }] : [];
      stopRestore = restorePane(treePanel, { panes, focus: returning.focus });
    });
  });

  function openLeaf(node: CatalogueTreeNode) {
    if (!node.href) return;
    const selector = `[data-node-id="${CSS.escape(node.id)}"]`;
    if (node.id === 'nav:balancing' || node.id === NAV_SPEND_ID) {
      const opener = treePanel?.querySelector<HTMLElement>(selector) ?? undefined;
      go(node.href, { retainSource: true, opener });
      return;
    }
    if (node.id.startsWith('host:')) {
      const key = document.activeElement?.closest<HTMLElement>(selector)?.dataset.treeKey;
      hostReturn = {
        focus: key ? `[data-tree-key="${CSS.escape(key)}"]` : selector,
        top: treePanel?.querySelector('.vl')?.scrollTop ?? 0,
      };
    }
    go(node.href);
  }

  const pins = usePins(INFRA_PINS);
  const treeFlipped = createMemo(() => listGroups(INFRA_TREE_GROUPS));

  // Liveness comes from lastSeenAt, which polls move without a change row; re-read every 5 s (D11 CUJ 5) and judge age on the
  // server's clock (serverNow) so a skewed browser clock does not mark hosts offline.
  const me = useOp('me', {});
  const fullAccess = () => !!(me.data?.owner || me.data?.managesPeople);
  const hostsOp = useOp('hosts_list', {}, { every: 5000, quiet: 5000 });
  const problemsOp = useOp('problems_list', { state: 'open', includeSnoozed: false, minSeverity: 'normal', limit: 200 });
  const connsOp = useOp('connections_list', {});
  const limits = useAccountLimits();
  const people = useOp('people_list', () => (me.data?.owner || me.data?.managesPeople ? { manage: true } : null));
  const today = useOp('spend_summary', () => (prefsRead.value ? spendRequest(1) : null), { quiet: 30_000 });

  const clockOffsetMs = useClockOffset(hostsOp);
  const now = createMemo(() => tick() + clockOffsetMs());
  const hostRows = createMemo(() => hostsOp.data?.hosts ?? []);
  const staleAfterMs = createMemo(() => hostsOp.data?.staleAfterMs ?? 60_000);
  const fresh = (h: HostRow) => !!h.lastSeenAt && now() - h.lastSeenAt < staleAfterMs();
  const conns = createMemo(() => (connsOp.data ? normalizeConnections(connsOp.data.connections) : []));

  const holders = createMemo(() => {
    const map = new Map<string, number>();
    for (const c of conns()) map.set(c.holder, (map.get(c.holder) ?? 0) + 1);
    return map;
  });
  const mainHolder = createMemo(() => [...holders()].toSorted((a, b) => b[1] - a[1])[0]?.[0]);

  const infraNodes = createMemo<CatalogueTreeNode[]>(() => {
    const curOffset = clockOffsetMs();
    const holder = mainHolder();
    // A host leaf (system.md): state icon, name, and on the right running of slots and last seen; a failing host names
    // its failure instead of its slots.
    const openProblems = problemsOp.data?.problems ?? [];
    const hostLeaves: CatalogueTreeNode[] = hostRows().map(h => {
      const isFresh = fresh(h);
      const expectedOffline = expectedHostOffline(h, isFresh);
      const limit = h.slotLimit ?? (typeof h.slots === 'number' ? h.slots : null);
      const nodeId = `host:${h.id}`;
      const subParts = isFresh ? [
        h.sandboxWriteProof ? sandboxWriteText(h.sandboxWriteProof as SandboxProof, now()) : undefined,
        hostReadinessSub(h, openProblems),
      ].filter((x): x is string => !!x) : [];
      const hasReadinessFailure = isFresh && (h.readiness ?? []).some(e => e.state === 'failed' && e.check !== 'browser-grant'); // a project's setup, not the host's
      return {
        id: nodeId,
        label: hostLabel(h),
        sub: expectedOffline ? 'Offline · expected' : subParts.length ? subParts.join(' · ') : undefined,
        state: {
          family: 'host',
          state: expectedOffline ? 'offline-expected' : !isFresh ? 'offline' : h.pollError ? 'failing' : 'online',
          reason: h.pollError?.reason,
        },
        right: (
          <RowFacts>
            {isFresh && h.pollError ? <FactCount kind="failed" tip={`Polls failing: ${h.pollError.message}`} />
              : <FactCount kind="working" n={h.running} tip={limit != null ? `${h.running} of ${limit} slots busy` : `${h.running} busy`} />}
            <Fact tip="Last seen">
              {h.lastSeenAt
                ? <AgeChip t={h.lastSeenAt} alertAfter={expectedOffline ? undefined : 15 * 60} tone="attention" alertLabel="not seen for a while" clockOffsetMs={curOffset} />
                : <span class="muted">—</span>}
            </Fact>
          </RowFacts>
        ),
        pinned: pins.has(nodeId),
        href: `/hosts/${encodeURIComponent(h.id)}`,
        problem: (!isFresh && !expectedOffline) || (isFresh && (!!h.pollError || h.problems.length > 0 || hasReadinessFailure)),
        searchText: [h.id, h.name, h.platform, h.version, ...h.capabilities].filter(Boolean).join(' '),
      };
    });

    // An account leaf: state icon, harness mark, name, and left of capacity with the reset on the right.
    const accountLeaves: CatalogueTreeNode[] = (limits.data?.subscriptions ?? []).map(s => {
      const nodeId = `account:${s.id}`;
      const p = tightest(s);
      const h = accountHarness(s.harness);
      const serverNow = limits.data?.serverNow ?? Date.now();
      return {
        id: nodeId,
        label: accountName(s),
        icon: h ? harnesses[h].icon : undefined,
        state: { family: 'subscription', state: s.intake === 'paused' ? 'paused' : 'all' },
        right: (
          <RowFacts>
            {p && p.left !== null && <Fact tip={`${p.period}: ${p.left}% left`}><span class={nearLimit(p) ? 't-attention' : ''}>{p.left}% left</span></Fact>}
            {p?.resetsAt && <Fact tip="Resets in"><span class="muted">{duration(Math.max(0, (p.resetsAt - serverNow) / 1000)).text}</span></Fact>}
          </RowFacts>
        ),
        pinned: pins.has(nodeId),
        href: `/hosts/limits/${encodeURIComponent(s.id)}`,
        problem: nearLimit(p),
        searchText: [accountName(s), s.harness, String(s.holder ?? '')].join(' '),
      };
    });

    const keyLeaves: CatalogueTreeNode[] = conns().map(c => {
      const nodeId = `key:${c.name}`;
      const activeKeys = c.keys.filter(k => k.state === 'active').length;
      const liveKeys = c.keys.filter(k => k.state !== 'retired').length;
      const hasProblem = c.keys.some(k => k.state === 'disabled' || !!k.problem || (k.reconcile && !k.reconcile.unknown && (k.reconcile.difference ?? 0) > 0));
      return {
        id: nodeId,
        label: c.name,
        sub: [c.provider !== c.name ? c.provider : '', c.holder !== holder ? person(c.holder) : ''].filter(Boolean).join(' · ') || undefined,
        state: { family: 'intake', state: c.intake as never },
        right: (
          <RowFacts>
            <Fact tip="Projects this connection serves"><span class="muted">{connectionScope(c)}</span></Fact>
            <Fact icon="shield" tip="Active keys of all keys in use"><span>{activeKeys}/{liveKeys}</span></Fact>
          </RowFacts>
        ),
        pinned: pins.has(nodeId),
        href: `/keys/${encodeURIComponent(c.name)}`,
        problem: hasProblem,
        searchText: [c.name, c.provider, c.holder, ...c.tools, ...c.access.projects].filter(Boolean).join(' '),
      };
    });

    const personLeaves: CatalogueTreeNode[] = [
      ...(people.data?.roster ?? []).map(p => ({
        id: `person:${p.email}`, label: p.name, icon: p.machine ? 'bot' as const : undefined,
        sub: p.owner ? 'owner' : p.machine ? undefined : p.roles.join(', '),
        href: `/humans/${encodeURIComponent(p.email)}`, searchText: [p.name, p.email, ...p.roles].join(' '),
      })),
      ...(people.data?.cloudflareRemovals ?? []).map(p => ({
        id: `person:${p.email}`, label: p.email, sub: 'revoked', problem: true,
        href: `/humans/${encodeURIComponent(p.email)}`, searchText: p.email,
      })),
    ];
    const spendToday = spendOf(today.data?.totals.cost);

    return [
      // Problems (board drafts/anomaly-routing): every open problem with its owner bot; a root without children.
      { id: NAV_PROBLEMS_ID, label: 'Problems', icon: 'circle-alert', root: true, href: '/problems', searchText: 'problems anomalies errors owner bot hal' },
      // Access (approved 2026-11-25): every subscription and key with its state and next step; a root without children.
      { id: NAV_ACCESS_ID, label: 'Access', icon: 'shield', root: true, href: '/access', searchText: [
        'access keys subscriptions onboarding login', glossary.account.plural,
        glossary.externalAgent.label, glossary.externalAgent.plural, ...glossary.externalAgent.aliases,
        glossary.localAgent.label, glossary.localAgent.plural, ...glossary.localAgent.aliases,
      ].join(' ') },
      { id: ROOT_HOSTS_ID, label: 'Hosts', icon: 'panels-top-left', defaultCollapsed: false, href: '/hosts', children: hostLeaves },
      { id: ROOT_ACCOUNTS_ID, label: 'Accounts & limits', icon: 'gauge', defaultCollapsed: false, href: '/hosts/limits', children: accountLeaves },
      { id: ROOT_KEYS_ID, label: 'Connections & keys', icon: 'shield', sub: holder ? `held by ${person(holder)}` : undefined, defaultCollapsed: true, href: '/keys', children: keyLeaves },
      // Runners and Spend are roots without children: a click opens their page; no state slot (open item of PR 844).
      // Agents (board drafts/agent-garden): what agents could not do and what fixes it; a root without children.
      { id: NAV_AGENTS_ID, label: 'Agents', icon: 'bot', root: true, href: '/agent-gaps', searchText: 'agents gaps failures findings tools sandbox' },
      { id: NAV_TRIGGERS_ID, label: 'Triggers', icon: 'repeat', root: true, href: '/system/triggers', searchText: 'triggers schedules automation timer' },
      { id: NAV_RUNNERS_ID, label: 'Runners', icon: 'play', root: true, href: '/runners', searchText: 'runners executions ci' },
      { id: 'nav:balancing', label: 'Balancing', icon: 'sliders-horizontal', root: true, href: '/system/balancing' },
      { id: NAV_SPEND_ID, label: 'Spend', icon: 'chart-no-axes-column', root: true, href: '/spend', searchText: 'spend cost money',
        right: spendToday ? <Fact tip={`Spend today (UTC) · ${spendText(spendToday)}`}><span class="muted">{billedText(spendToday.billedUsd, spendToday.partial)}</span></Fact> : undefined },
      ...(me.data?.owner || me.data?.managesPeople || me.data?.readsGroups ? [{ id: ROOT_PEOPLE_ID, label: 'People', icon: 'shield' as const, defaultCollapsed: true, href: '/humans', children: personLeaves }] : []),
    ];
  });

  const selectedTreeId = createMemo(() => {
    const sec = section();
    if (sec === 'runners') return NAV_RUNNERS_ID;
    if (sec === 'agents') return NAV_AGENTS_ID;
    if (sec === 'problems') return NAV_PROBLEMS_ID;
    if (sec === 'triggers') return NAV_TRIGGERS_ID;
    if (sec === 'access') return NAV_ACCESS_ID;
    if (sec === 'keys') return props.id ? `key:${props.id}` : ROOT_KEYS_ID;
    if (sec === 'limits') return props.id ? `account:${props.id}` : ROOT_ACCOUNTS_ID;
    if (sec === 'people') return props.id ? `person:${props.id}` : ROOT_PEOPLE_ID;
    return props.id ? `host:${props.id}` : ROOT_HOSTS_ID;
  });

  const treeClosed = createMemo(() => closedGroups([ROOT_KEYS_ID, ROOT_PEOPLE_ID], treeFlipped()));
  const collapsedMap = createMemo<Record<string, boolean>>(() => ({
    __pinned__: treeClosed().has('__pinned__'),
    [ROOT_HOSTS_ID]: treeClosed().has(ROOT_HOSTS_ID),
    [ROOT_ACCOUNTS_ID]: treeClosed().has(ROOT_ACCOUNTS_ID),
    [ROOT_KEYS_ID]: treeClosed().has(ROOT_KEYS_ID),
    [ROOT_PEOPLE_ID]: treeClosed().has(ROOT_PEOPLE_ID),
  }));

  const toggleTreeFolder = (folderId: string) => {
    setListGroups(INFRA_TREE_GROUPS, flipGroup(treeFlipped(), folderId));
  };

  const treeQuery = createMemo(() => q().replace(/\b(?:host|agent|project):(\S+)/gi, '$1'));
  const countLeaves = (nodes: readonly CatalogueTreeNode[], tq: string): number => {
    let total = 0;
    for (const n of nodes) {
      if (Array.isArray(n.children)) total += countLeaves(n.children, tq);
      else if (!tq.trim() || matchSearch(tq, [n.label, n.id, n.sub, n.searchText].filter(Boolean).join(' '), n.state ? { state: n.state.state } : {})) total++;
    }
    return total;
  };
  const totalCount = createMemo(() => countLeaves(infraNodes(), ''));
  const shownCount = createMemo(() => treeQuery().trim() ? countLeaves(infraNodes(), treeQuery()) : totalCount());

  const initialLoading = createMemo(() => !hostsOp.data && !connsOp.data && !hostsOp.error && !connsOp.error);
  const loadError = createMemo(() =>
    // Access handles host read failures with its own Retry for both reads.
    (section() !== 'access' && hostsOp.error && !hostsOp.data ? hostsOp.error : null)
    ?? (connsOp.error && !connsOp.data ? connsOp.error : null),
  );

  const listPane = (
    <>
      <ShellStatus><OfflineMarker state={hostsOp.state} now={now()} /></ShellStatus>
      {/* The open root's action (system.md, shell header): Add host on Hosts (hosts_register: the owner or a full-access
          person, which me does not tell apart from an architect; a refusal shows on the form), Add connection on
          Connections & keys. */}
      <Show when={section() === 'hosts' && (me.data?.owner || me.data?.roles.includes('architect'))}>
        <ShellActions><Button label="Add host" icon="plus" iconOnly pressed={props.id === 'new'} onClick={() => go('/hosts/new')} /></ShellActions>
      </Show>
      <Show when={section() === 'keys'}>
        <ShellActions><Button label="Add connection" icon="plus" iconOnly pressed={props.id === 'new'} onClick={() => go('/keys/new')} /></ShellActions>
      </Show>
      <header class="page-h">
        <SearchField label="Find in System" value={q()} onInput={setQ} onSearch={() => {}} />
        <span class="grow" />
        <span class="muted mono" aria-label={`${shownCount()} of ${totalCount()} items`}>
          {shownCount() < totalCount() ? `${shownCount()} of ${totalCount()}` : totalCount()}
        </span>
      </header>
      <Show when={loadError()}>{err => <ErrorBanner text={err()} onRetry={() => {
        if (section() !== 'access') void hostsOp.reload();
        void connsOp.reload();
      }} />}</Show>
      <Show when={section() === 'hosts' && !props.id}>
        <div class="narrow-lead"><SystemReadiness previewCount={2} onOpen={go} /></div>
      </Show>
      <section class="panel" ref={el => { treePanel = el; }}>
        <Show when={!initialLoading()} fallback={<Skeleton rows={8} />}>
          <CatalogueTree
            fill
            handle={treeHandle}
            nodes={infraNodes()}
            label="System"
            selectedId={selectedTreeId()}
            query={treeQuery()}
            collapsed={collapsedMap()}
            emptyText="No matching items."
            onToggle={toggleTreeFolder}
            onSelect={node => {
              if (Array.isArray(node.children)) {
                if (selectedTreeId() === node.id) {
                  toggleTreeFolder(node.id);
                } else {
                  if (collapsedMap()[node.id]) toggleTreeFolder(node.id);
                  if (node.href) go(node.href);
                }
              } else openLeaf(node);
            }}
            onPin={node => pins.toggle(node.id)}
            onRowMenu={(node, at) => {
              if (!Array.isArray(node.children) && !node.root) setMenu({ node, at });
            }}
          />
        </Show>
        <Show when={menu()}>{mn => (
          <ContextMenu
            at={mn().at}
            label={mn().node.label}
            onClose={() => setMenu(null)}
            items={[
              { label: 'Open', icon: actions.open, onClick: () => openLeaf(mn().node) },
              { label: pins.has(mn().node.id) ? 'Unpin' : 'Pin', icon: pins.has(mn().node.id) ? actions.unpin : actions.pin, onClick: () => pins.toggle(mn().node.id) },
              { label: 'Copy id', icon: actions.copy, onClick: () => copyText(rawNodeId(mn().node.id)) },
            ]}
          />
        )}</Show>
      </section>
    </>
  );

  const selHost = createMemo(() => (section() === 'hosts' && props.id ? hostRows().find(h => h.id === props.id) : undefined));
  const selConn = createMemo(() => (section() === 'keys' && props.id ? conns().find(c => c.name === props.id) : undefined));

  // The work area: Runners, Limits and People are pages of their own; a host, account or connection is an item.
  const detailKey = createMemo(() => {
    const sec = section();
    if (sec === 'runners' || sec === 'access' || sec === 'triggers') return sec;
    if (sec === 'people') return `people:${props.id ?? ''}`;
    if (sec === 'limits') return props.id ? `account:${props.id}` : 'limits';
    if (sec === 'keys') return props.id ? `key:${props.id}` : undefined;
    return props.id ? `host:${props.id}` : undefined;
  });

  // Agents is a list and detail of its own (frames 1 and 2): its classes take the list column.
  return (
    <Show when={section() !== 'problems'} fallback={<Problems id={props.id} canSnooze={fullAccess()} onOpen={go} />}>
    <Show when={section() !== 'agents'} fallback={<AgentGaps id={props.id} onOpen={go} />}>
    <ListDetail
      list={listPane}
      detailKey={detailKey()}
      detail={
        detailKey() !== undefined ? (
          <Switch>
            <Match when={section() === 'triggers'}><Triggers onClose={closeTriggers} /></Match>
            <Match when={section() === 'runners'}><Runners onClose={() => go('/hosts')} /></Match>
            <Match when={section() === 'access'}><Access onOpen={(path, opener) => go(path, { retainSource: true, opener })} /></Match>
            <Match when={section() === 'people'}><Humans id={props.id} /></Match>
            <Match when={section() === 'limits' && !props.id}><Limits onClose={() => go('/hosts')} /></Match>
            <Match when={section() === 'limits' && props.id}>
              <Show when={props.id} keyed>{id => <AccountDetail id={id} onClose={() => go('/hosts/limits')} onOpen={go} />}</Show>
            </Match>
            <Match when={section() === 'hosts' && props.id === 'new'}><HostAdd onClose={() => go('/hosts')} onOpen={go} /></Match>
            <Match when={section() === 'keys' && props.id === 'new'}><ConnectionAdd onClose={() => go('/keys')} onOpen={go} /></Match>
            <Match when={section() === 'keys' && props.id}>
              <Show when={props.id} keyed>{keyId => (
                <KeyDetail id={keyId} conn={selConn()} loading={!connsOp.data && !connsOp.error} error={connsOp.error} onRetry={connsOp.reload} onClose={() => go('/keys')} />
              )}</Show>
            </Match>
            <Match when={section() === 'hosts' && props.id}>
              <Show when={selHost()?.id} keyed fallback={
                <article class="detail stack" data-ui="detail" tabindex={-1} aria-label={props.id}>
                  <DetailHead crumb="system · host" title={props.id} onClose={() => go('/hosts')} />
                  <Show when={hostsOp.error}>{err => <ErrorBanner text={`Hosts did not load: ${err()}`} onRetry={hostsOp.reload} />}</Show>
                  <Show when={!hostsOp.data && !hostsOp.error} fallback={!hostsOp.error ? <Empty text={`Host "${props.id}" not found.`} /> : undefined}>
                    <Skeleton rows={6} />
                  </Show>
                </article>
              }>{_hostId => (
                <HostDetail host={selHost()!} live={fresh(selHost()!)} now={now()} clockOffsetMs={clockOffsetMs()} fullAccess={fullAccess()} onPolicySaved={hostsOp.refresh} onGone={() => go('/hosts')} onOpen={go} />
              )}</Show>
            </Match>
          </Switch>
        ) : undefined
      }
      idle={
        section() === 'keys' ? (
          <KeysIdle conns={conns()} loading={!connsOp.data && !connsOp.error} error={connsOp.error} onRetry={connsOp.reload} onOpen={go} />
        ) : (
          <SystemIdle hosts={hostRows()} fresh={fresh} clockOffsetMs={clockOffsetMs()} canSnooze={fullAccess()}
            loading={!hostsOp.data && !hostsOp.error} error={hostsOp.error} onRetry={hostsOp.reload} onOpen={go} />
        )
      }
    />
    </Show>
    </Show>
  );
}

/** A host's slots in fill order (hosts_list runs), titled from the day's runs; free slots up to its limit. */
function hostSlots(h: HostRow, runs: readonly RunnerRun[], onOpen: (path: string) => void): WorkerSlotProps[] {
  const byId = new Map(runs.map(r => [r.id, r]));
  const busy = (h.runs ?? []).map((r, i): WorkerSlotProps => {
    const row = byId.get(r.id);
    const hn = row?.harness && row.harness in harnesses ? harnesses[row.harness as keyof typeof harnesses].label : row?.harness ?? undefined;
    return {
      slot: i + 1, state: 'busy', title: row?.taskTitle ?? (r.state === 'preparing' ? 'Preparing' : row?.sessionId ? 'Conversation' : 'Run'),
      harness: hn, started: r.startedAt ? ms(r.startedAt) : undefined,
      tokens: row?.tokens != null ? { value: row.tokens, basis: 'measured' } : undefined,
      onOpen: row?.taskId ? () => onOpen(`/tasks/${encodeURIComponent(row.taskId!)}`) : row?.sessionId ? () => onOpen(`/conversations/${encodeURIComponent(row.sessionId!)}`) : undefined,
    };
  });
  // Free capacity shows as one idle tile: the head already says how many of the slots are busy, and a 24-slot host would
  // otherwise fill the work area with empty tiles.
  const free = Math.max(0, (h.slotLimit ?? 0) - busy.length);
  return free > 0 ? [...busy, { slot: busy.length + 1, state: 'idle' }] : busy;
}

function HostPolicy(props: { host: HostRow; canEdit: boolean; onSaved: () => void }) {
  const [draft, setDraft] = createSignal<HostAvailability>();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const availability = () => props.host.availability ?? 'always_on';
  let editButton: HTMLElement | undefined;
  const cancel = () => { setError(''); setDraft(undefined); editButton?.focus(); };
  const save = () => {
    const value = draft();
    if (!value || busy()) return;
    setBusy(true); setError('');
    void op('hosts_update', { id: props.host.id, availability: value }).then(() => {
      cancel();
      props.onSaved();
    }, e => setError(String(e.message ?? e))).finally(() => setBusy(false));
  };
  const intake = () => props.host.intake === 'out' ? 'Paused' : props.host.intake === 'spare' ? 'Reserve' :
    props.host.intake === 'in' ? 'Accepting work' : 'Unavailable';
  const autoUpdate = () => {
    const setting = props.host.autoUpdate;
    if (setting === 'on') return 'On';
    if (setting === 'off') return 'Off';
    return typeof setting === 'string' ? `Held until ${setting}` : 'Unavailable';
  };
  return <DetailSection title="Host policy" action={props.canEdit
    ? <Button kind="quiet" label="Edit availability" expanded={!!draft()} controls="host-availability-editor"
      disabledReason={busy() ? 'Saving' : undefined} onClick={e => {
        if (e.currentTarget instanceof HTMLElement) editButton = e.currentTarget;
        if (draft()) cancel();
        else setDraft(availability());
      }} /> : undefined}>
    <KvRow label="Intake" value={intake()} />
    <KvRow label="Auto-update" value={autoUpdate()} />
    <KvRow label="Availability" value={hostAvailabilityOptions.find(o => o.id === availability())?.label} />
    <div id="host-availability-editor"><Show when={props.canEdit && draft()}>
      <Choice label="Availability" options={hostAvailabilityOptions} value={draft()!}
        onChange={id => { if (!busy()) setDraft(id as HostAvailability); }} />
      <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
      <div class="res-bar">
        <Button kind="primary" label="Save" onClick={save} disabledReason={busy() ? 'Saving' : undefined} />
        <Button kind="quiet" label="Cancel" onClick={cancel} disabledReason={busy() ? 'Saving' : undefined} />
      </div>
    </Show></div>
  </DetailSection>;
}

function HostDetail(props: { host: HostRow; live: boolean; now: number; clockOffsetMs: number; fullAccess: boolean; onPolicySaved: () => void; onGone: () => void; onOpen: (path: string) => void }) {
  // Spans change without change rows: readings and processes are re-read every 30 s; the day's runs on a timer, like Runners.
  const tele = useOp('telemetry_summary', { window: '1h' }, { every: 30000 });
  const found = useOp('telemetry_findings', {}, { every: 30000 });
  const runners = useOp('executions_runners', {}, { every: 15000, afterCurrent: true });
  const hostProblems = useOp('problems_list', { state: 'open', includeSnoozed: false, minSeverity: 'normal', limit: 200 });
  const [confirm, setConfirm] = createSignal<Ops['hosts_remove']['reply'] | null>(null);
  const [removing, setRemoving] = createSignal<string | undefined>();
  const [err, setErr] = createSignal('');
  const h = () => props.host;
  const expectedOffline = () => expectedHostOffline(h(), props.live);
  const reading = createMemo<HostReading | undefined>(() => (tele.data?.hosts ?? []).find(r => r.hostId === h().id));
  const processes = createMemo<ProcessReading[]>(() => (tele.data?.processes ?? []).filter(p => p.hostId === h().id));
  // Tool-call rows (one per caller) are not runs of this host's slots.
  const dayRuns = createMemo(() => (runners.data?.runs ?? []).filter(r => r.hostId === h().id && r.calls == null));
  const failures = createMemo(() => hostFailures(dayRuns(), props.now).get(h().id) ?? []);
  const findings = createMemo(() => (found.data?.findings ?? []).filter(f => f.hostId === h().id && f.rule !== 'disk-capacity' && !(expectedOffline() && f.rule === 'absence-host')));
  const RECENT = 10;
  const recentRuns = createMemo(() => (tele.data?.runs ?? []).filter(r => r.hostId === h().id).slice(0, RECENT));
  // J5: the accounts bound on this host with the models its probe found, and the profiles no account here can serve.
  const accountsOp = useOp('account_list', {});
  const profiles = useCompatProfiles();
  const accounts = createMemo(() => (accountsOp.data?.accounts ?? []) as CompatAccount[]);
  const hostAccounts = createMemo(() => accounts().flatMap(a => (a.bindings ?? []).filter(b => b.hostId === h().id).map(b => ({ account: a, binding: b }))));
  const gaps = createMemo(() => profileGaps(profiles(), accounts(), h().id));
  const preview = () => {
    setErr('');
    void op('hosts_remove', { id: h().id, preview: true }).then(setConfirm, e => setErr(String(e.message ?? e)));
  };
  const answer = (a: string) => {
    if (a !== 'Remove') { setConfirm(null); return; }
    setRemoving(a);
    void op('hosts_remove', { id: h().id, preview: false }).then(() => props.onGone(), e => { setErr(String(e.message ?? e)); setRemoving(undefined); });
  };
  const load = () => h().load;
  const currentLoad = () => {
    const sample = load();
    return props.live && sample && props.now - sample.at < 120_000 ? sample : undefined;
  };
  const gauges = createMemo<GaugeProps[]>(() => props.live ? [
    // Host settings have no resource thresholds yet: the Hosts spec's 80 and 95 percent stand in.
    { label: 'CPU', name: 'CPU load', value: cpuPct(load()), warnAt: 80, critAt: 95 },
    { label: 'MEM', name: 'Memory', value: memPct(load()), warnAt: 80, critAt: 95 },
  ] : []);
  const active = createMemo(() => dayRuns().reduce((s, r) => s + (r.wallMs ?? ((r.endedAt ?? props.now) - (r.startedAt ?? props.now))), 0));
  const problemLine = createMemo(() => {
    if (!props.live) return undefined;
    if (h().pollError) return `Polls failing: coordinator answers ${h().pollError!.status} (${h().pollError!.reason}).`;
    const f = failures()[0];
    return f ? `${f.text.split('. ')[0]}${f.n > 1 ? ` ×${f.n}` : ''} in the last hour.` : undefined;
  });
  const stateLine = () => !props.live
    ? <><StateBadge family="host" state={expectedOffline() ? "offline-expected" : "offline"} compact lastSeen={h().lastSeenAt ?? undefined} /> <span class="muted">{expectedOffline() ? (h().lastSeenAt ? 'Offline as expected · last seen' : 'Offline as expected') : h().running > 0 ? 'running · unconfirmed, last seen' : h().lastSeenAt ? 'last seen' : 'never polled'}</span> {h().lastSeenAt && <AgeChip t={h().lastSeenAt!} clockOffsetMs={props.clockOffsetMs} />}</>
    : h().pollError
      ? <><StateBadge family="host" state="failing" compact reason={h().pollError!.reason} /> <span class="muted">polls failing since</span> <AgeChip t={h().pollError!.since} clockOffsetMs={props.clockOffsetMs} /></>
      : <><StateBadge family="host" state="online" compact /> <span class="muted">{h().running} of {h().slotLimit ?? '?'} slots busy{h().queued > 0 ? ` · ${h().queued} queued` : ''}</span></>;

  return <article class="detail" data-ui="detail" tabindex={-1} aria-label={hostLabel(h())}>
    <DetailHead crumb={hostLabel(h()) === h().id ? 'system · host' : `system · host · ${h().id}`} title={hostLabel(h())} state={stateLine()} onClose={props.onGone}
      actions={<Button label="Show on Live" kind="quiet" onClick={() => props.onOpen('/live')} />} />
    <Show when={props.live && h().pollError}>{pe => (
      <ProblemRow title="Polls failing" severity="failure" actions={[{ label: 'Remove host', onClick: preview }]}
        facts={<><span>{pe().message || `coordinator answers ${pe().status}`}</span> <span class="muted mono">{pe().reason}</span> <span class="muted">since</span> <AgeChip t={pe().since} clockOffsetMs={props.clockOffsetMs} /></>} />
    )}</Show>
    <For each={props.live ? failures() : []}>{f => (
      <ProblemRow title={f.text.split('. ')[0]} count={f.n} severity="failure" actions={[{ label: 'Open Runners', onClick: () => props.onOpen('/runners') }]}
        facts={<>{f.text.split('. ').slice(1).join('. ')} <AgeChip t={f.at} clockOffsetMs={props.clockOffsetMs} /></>} />
    )}</For>
    <For each={props.live ? h().problems : []}>{p => (
      <ProblemRow title={hostProblemTitle(p)} severity="failure" actions={[]} facts={hostProblemFacts(p)} />
    )}</For>
    <For each={findings()}>{f => <ProblemRow title={f.text ?? FINDING} code={f.cause} severity="warning" actions={[]} facts={<AgeChip t={ms(f.since)} clockOffsetMs={props.clockOffsetMs} />} />}</For>
    <For each={gaps()}>{g => (
      <ProblemRow title={`Profile ${g.profile.id} cannot run on ${hostLabel(h())}`} severity="warning"
        facts={<>{g.model}: no account bound here offers it{g.probedAt ? <> (probed <AgeChip t={g.probedAt} clockOffsetMs={props.clockOffsetMs} />)</> : ''} · the router skips this host for it</>}
        actions={[{ label: 'Open profile', primary: true, onClick: () => props.onOpen(`/library/agents/${encodeURIComponent(g.profile.id)}`) }]} />
    )}</For>
    <Show when={h().id} keyed>{id =>
      <HostPolicy host={h()} canEdit={h().id === id && h().configured && props.fullAccess} onSaved={props.onPolicySaved} />
    }</Show>
    <HostDiagnostics hostId={h().id} load={currentLoad()}
      fullAccess={props.fullAccess} clockOffsetMs={props.clockOffsetMs} />
    <HostBand name={hostLabel(h())}
      state={expectedOffline() ? 'offline-expected' : !props.live ? 'offline' : problemLine() ? 'problem' : 'normal'}
      facts={h().platform ?? undefined}
      gauges={gauges()} problem={problemLine()} seen={h().lastSeenAt ?? undefined}
      day={runners.data ? `${dayRuns().length} runs · ${duration(active() / 1000).text}` : undefined}
      slots={hostSlots(h(), dayRuns(), props.onOpen)}
      strip={runners.data ? { now: props.now, runs: dayRuns().filter(r => r.startedAt != null && props.now - r.startedAt < DAY).map(r => ({ start: r.startedAt!, end: r.endedAt, failed: r.state === 'failed' })) } : undefined} />
    <Show when={props.fullAccess}><HostHealth host={h().id} now={props.now} /></Show>
    <HostDiskCapacity reading={h().diskCapacity} now={props.now} clockOffsetMs={props.clockOffsetMs} />
    <Show when={h().id} keyed>{_id => <HostStorage host={h()} online={props.live} clockOffsetMs={props.clockOffsetMs} />}</Show>
    {/* Frame 2A: one line per kind, name and version; a version off its pin in attention with the pin beside it. */}
    <Show when={h().harnessVersions?.length}>
      <DetailSection title="Agent CLIs" count={h().harnessVersions!.length}>
        <p class="host-versions">
          <For each={h().harnessVersions}>{cli => <ComponentVersion name={cli.harness} observed={props.live ? cli.observed : null} expected={cli.expected} />}</For>
        </p>
      </DetailSection>
    </Show>
    <Show when={h().toolVersions?.length}>
      <DetailSection title="Host tools" count={h().toolVersions!.length}>
        <p class="host-versions">
          <For each={h().toolVersions}>{t => <ComponentVersion name={t.tool} observed={props.live ? t.observed : null} expected={t.expected} />}</For>
        </p>
      </DetailSection>
    </Show>
    <Show when={props.live && h().sandboxWriteProof} keyed>{proof => (
      <KvRow icon="shield" label="Antigravity"
        meta={proof.state === 'failed' ? proof.detail : undefined}
        value={<span role="status">{sandboxWriteText(proof as SandboxProof, props.now)}</span>} />
    )}</Show>
    <Show when={props.live && (h().readiness?.length ?? 0) > 0}>
      <For each={h().readiness ?? []}>{entry => {
        const waiting = () => readinessWaitingLabel(h().id, entry, hostProblems.data?.problems ?? []);
        const metaText = () => [entry.state === 'failed' ? entry.detail : undefined, waiting()].filter(Boolean).join(' · ') || undefined;
        return (
          <KvRow icon="shield" label={readinessCheckLabel(entry)}
            meta={metaText()}
            value={<span role="status">{entry.state}</span>} />
        );
      }}</For>
    </Show>
    <HostDiagnosis hostId={h().id} clockOffsetMs={props.clockOffsetMs} />
    <HostUpdates hostId={h().id} />
    <Show when={hostAccounts().length}>
      <DetailSection title={`Accounts and models ${hostAccounts().length}`}>
        <For each={hostAccounts()}>{x => (
          <KvRow icon="gauge" label={x.account.name ?? x.account.id} meta={modelsText(x.binding)}
            value={x.binding.modelsObservedAt ? <AgeChip t={x.binding.modelsObservedAt} clockOffsetMs={props.clockOffsetMs} /> : <span class="muted">—</span>}
          />
        )}</For>
      </DetailSection>
    </Show>
    <DetailSection title="Readings">
      <Show when={reading()} fallback={<span class="muted">No heartbeat recorded</span>}>{r => <>
        <KvRow icon="clock" label="Heartbeat" value={<AgeChip t={ms(r().at)} alertAfter={3 * 60} tone="danger" alertLabel="no heartbeat" clockOffsetMs={props.clockOffsetMs} />} />
        <KvRow icon="activity" label="Load (1 min)" value={<><Num m={m(r().load1)} kind="score" />{r().cpus != null && <span class="muted"> of {r().cpus} cores</span>}</>} />
        <KvRow icon="activity" label="Memory available" value={<><Num m={m(r().memFree)} kind="bytes" />{r().memTotal != null && <span class="muted"> of <Num m={m(r().memTotal)} kind="bytes" /></span>}</>} />
      </>}</Show>
      <For each={processes()}>{p => (
        <KvRow icon="activity" label={p.process}
          value={<RowFacts><Fact icon="gauge" tip="CPU per beat"><Num m={m(p.cpuSeconds)} kind="duration" /></Fact><Fact icon="save" tip="Resident memory"><Num m={m(p.rssBytes)} kind="bytes" /></Fact></RowFacts>} />
      )}</For>
      <Show when={h().version}>{v => <KvRow icon="info" label="Daemon version" meta={<span class="mono">{v()}</span>} />}</Show>
    </DetailSection>
    <HostDisk host={h()} clockOffsetMs={props.clockOffsetMs} />
    {/* Run resources stay apart from the daemon's readings (hosts.md, Active Executions): the last hour's runs here. */}
    <Show when={recentRuns().length > 0}>
      <DetailSection title="Recent runs, last hour">
        <For each={recentRuns()}>{run => (
          <div class="kv-row">
            <EntityCode id={run.executionId} kind="execution" />
            {run.projectId && <EntityCode id={run.projectId} code={run.projectId} kind="project" cls="inline" />}
            <span class="grow" />
            <RowFacts>
              {run.durationMs != null && <Fact icon="clock" tip="Duration"><Num m={m(run.durationMs / 1000)} kind="duration" /></Fact>}
              <Fact icon="gauge" tip="CPU"><Num m={m(run.cpuSeconds)} kind="duration" /></Fact>
              <Fact icon="save" tip="Peak memory"><Num m={m(run.peakRssBytes)} kind="bytes" /></Fact>
              {(run.orphans ?? 0) > 0 && <span class="chip t-danger">{run.orphans} orphan</span>}
              <Fact tip="Finished"><AgeChip t={ms(run.at)} clockOffsetMs={props.clockOffsetMs} /></Fact>
            </RowFacts>
          </div>
        )}</For>
      </DetailSection>
    </Show>
    <DetailSection title="Capabilities">
      <Show when={h().capabilities.length} fallback={<span class="muted">none reported</span>}>
        <p class="sys-caps">{[...new Set(h().capabilities)].join(' · ')}</p>
      </Show>
    </DetailSection>
    <Show when={err()}>{e => <ProblemRow title="Not removed" facts={e()} severity="failure" actions={[]} />}</Show>
    {/* Risky action (OR-61): the confirmation card names the scope and the way back. */}
    <Show when={confirm()} fallback={<div class="res-bar"><Button label="Remove host" icon="trash-2" kind="quiet" onClick={preview} /></div>}>{c => (
      <QuestionCard tone="danger" answering={removing()}
        question={`Remove ${hostLabel(h())}${hostLabel(h()) === h().id ? '' : ` (${h().id})`}? ${c().runningExecutions} running ${c().runningExecutions === 1 ? 'run is' : 'runs are'} cancelled, ${c().openSessions} open ${c().openSessions === 1 ? 'session is' : 'sessions are'} marked, ${c().unreplicatedArtifacts} ${c().unreplicatedArtifacts === 1 ? 'result has' : 'results have'} no other copy. Way back: register the host again.`}
        choices={[{ label: 'Remove', primary: true }, { label: 'Keep' }]} onAnswer={answer} />
    )}</Show>
  </article>;
}

/** One component of a host's compact version line: "claude 2.1.322 pinned 2.1.326" when it is off its pin, "—" unseen. */
function ComponentVersion(p: { name: string; observed?: string | null; expected?: string }) {
  const off = () => !!p.expected && !!p.observed && p.observed !== p.expected;
  return <span class="hv" data-tip={p.observed ? undefined : 'Observation unavailable or stale'}>
    {p.name} <span class={['mono', 'pins-tone', { 't-attention': off() }]}>{p.observed ?? '—'}</span>
    <Show when={off()}> <span class="pins-tone t-attention">pinned {p.expected}</span></Show>
  </span>;
}
