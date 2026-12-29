import { glossary } from '../registry.ts';
import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { Ops } from '../../../../contracts/generated/ops.ts';
import { AgeChip, Button, DetailSection, Empty, ErrorBanner, Icon, StateBadge } from '../controls/primitives.tsx';
import { DataTable, TableRow } from '../controls/tables.tsx';
import { states } from '../registry.ts';
import { hostLabel } from '../format.ts';

export type AccessStatus = Ops['access_status']['reply'];
export type AccessItem = AccessStatus['items'][number];
export type AccessHost = NonNullable<AccessItem['hosts']>[number];
export type AccessSelection = { id: string; hostId?: string };
export type AccessHostRuntime = {
  id: string;
  name?: string | null;
  online: boolean;
  executes?: boolean;
  sandboxWrite?: 'passed' | 'failed' | 'not-measured' | 'unknown';
  /** Why the last attempt of the write probe gave no proof. */
  sandboxReason?: string;
  hasSandboxWriteCapability?: boolean;
  browserAvailable?: boolean;
  browserUnready?: boolean;
  browserNote?: string;
};
type Item = AccessItem;
type Group = Item['group'];

const GROUPS: { id: Group; label: string }[] = [
  { id: 'subscription', label: 'Subscriptions' },
  { id: 'model-key', label: 'Model API keys' },
  { id: 'service', label: 'Services' },
];
function hostState(host: AccessHost): keyof typeof states.accessHost {
  if (host.reason === 'auth-expired') return 'expired';
  if (host.readiness === 'ready') return 'works';
  if (host.reason === 'auth-failed') return 'failed';
  if (!host.binding && host.reason === 'login-absent') return 'not-signed-in';
  return host.readiness === 'unavailable' ? 'needs-login' : 'unverified';
}

type SignInDecision = { action: string | null; text: string; tone: '' | 't-attention' | 't-danger' };

/** Single UI decision for whether a bound host row offers a sign-in button or a plain-text reason. */
export function accessHostSignInDecision(
  item: Item,
  host: AccessHost,
  allowed: boolean,
  runtime?: AccessHostRuntime,
): SignInDecision {
  if (!allowed) return { action: null, text: 'Owner or holder can sign in', tone: '' };
  if (host.connectivity === 'offline' || runtime?.online === false) return { action: null, text: 'Wait for host', tone: '' };
  if (host.eligible === false) return { action: null, text: host.signInReason || 'Host excluded', tone: '' };
  if (host.signInAvailable === false) {
    const reason = host.signInReason || 'Protected slot busy';
    return { action: null, text: reason, tone: /busy|waiting/i.test(reason) ? 't-attention' : '' };
  }
  if (host.login?.state === 'waiting') return { action: 'Continue sign-in', text: 'Continue sign-in', tone: '' };
  if (host.login?.state === 'failed' || host.reason === 'auth-failed' || host.reason === 'auth-expired') {
    return { action: 'Retry sign-in', text: 'Retry sign-in', tone: '' };
  }
  if (host.readiness !== 'ready') return { action: 'Sign in', text: 'Sign in', tone: '' };
  if (item.state === 'paused' || item.pausedWith) return { action: null, text: '—', tone: '' };
  return { action: 'Sign in again', text: 'Sign in again', tone: '' };
}

function signInStateCell(host: AccessHost): { text: string; tone: '' | 't-attention' | 't-danger' } {
  if (host.login?.state === 'waiting') return { text: 'Waiting for code', tone: 't-attention' };
  if (host.login?.state === 'failed' || host.reason === 'auth-failed' || host.reason === 'auth-expired') {
    return { text: 'Sign-in failed', tone: 't-danger' };
  }
  if (host.readiness === 'ready') return { text: 'Signed in', tone: '' };
  if (host.reason === 'login-absent' || host.readiness === 'unavailable') return { text: 'Not signed in', tone: '' };
  return { text: 'Unverified', tone: '' };
}

function runAvailabilityCell(
  item: Item,
  host: AccessHost,
  runtime?: AccessHostRuntime,
): { text: string; tone: '' | 't-attention' | 't-danger' } {
  if (host.connectivity === 'offline' || runtime?.online === false) return { text: 'Host offline', tone: 't-danger' };
  if (host.eligible === false) return { text: 'Excluded', tone: 't-danger' };
  if (item.state === 'paused' || item.pausedWith) return { text: 'Paused', tone: '' };
  if (item.provider === 'antigravity') {
    if (!runtime) return { text: 'Unverified', tone: '' };
    if (runtime.sandboxWrite === 'failed' || runtime.sandboxReason) return { text: 'Blocked · sandbox write', tone: 't-danger' };
    if (runtime.sandboxWrite === 'not-measured') return { text: 'Sandbox write measuring', tone: 't-attention' };
    if (runtime.sandboxWrite === 'unknown') return { text: 'Unverified', tone: '' };
    if (!runtime.hasSandboxWriteCapability) return { text: 'Blocked · sandbox write', tone: 't-danger' };
  }
  if (host.readiness === 'ready') return { text: 'Available', tone: '' };
  return { text: 'Unverified', tone: '' };
}

/**
 * Host-grouped subscription access table (owner selection Q-FLT-2420): aligns every subscription under each host so
 * operators can compare bindings, sign-in state, permission, run availability and sign-in actions without warnings.
 */
export function AccessSubscriptionsByHost(props: {
  items: Item[];
  hosts?: readonly AccessHostRuntime[];
  selection?: AccessSelection;
  setSelection: (value?: AccessSelection) => void;
  canSignIn: (item: Item) => boolean;
  checking?: string | null;
  activeLogin?: AccessSelection & { source?: 'needs' | 'row' };
  hostError?: { key: string; text: string };
  check: (item: Item, host?: AccessHost) => void;
  signIn: (item: Item, host: AccessHost, event: MouseEvent, source: 'needs' | 'row') => void;
  openSettings: (item: Item, event: MouseEvent) => void;
  loginPanel?: (itemId: string, hostId: string) => JSX.Element;
}) {
  const subscriptions = createMemo(() => props.items.filter(item => item.group === 'subscription'));
  const runtimeById = createMemo(() => new Map((props.hosts ?? []).map(h => [h.id, h])));
  const hostIds = createMemo(() => {
    const ordered: string[] = [];
    const seen = new Set<string>();
    const add = (id: string) => { if (id && !seen.has(id)) { seen.add(id); ordered.push(id); } };
    for (const h of props.hosts ?? []) add(h.id);
    for (const item of subscriptions()) for (const h of item.hosts ?? []) add(h.hostId);
    return ordered;
  });
  const toggleRow = (item: Item, hostId: string) => {
    const current = props.selection;
    props.setSelection(current?.id === item.id && current.hostId === hostId ? undefined : { id: item.id, hostId });
  };
  return <Show when={subscriptions().length}>
    <DetailSection title="Subscriptions by host">
      <DataTable label="Subscriptions by host" cls="access-host-table" head={<tr>
        <th scope="col">Subscription</th>
        <th scope="col">Binding</th>
        <th scope="col">Sign-in state</th>
        <th scope="col">Permission</th>
        <th scope="col">Run availability</th>
        <th scope="col">Sign-in action</th>
      </tr>}>
        <For each={hostIds()}>{hostId => {
          const runtime = () => runtimeById().get(hostId);
          const hostName = () => hostLabel(runtime() ?? { id: hostId });
          return <>
            <TableRow><th scope="rowgroup" class="access-group" colspan={6}>{hostName()}</th></TableRow>
            <For each={subscriptions()} keyed={item => item.id}>{item => {
              const id = item().id;
              const host = () => item().hosts?.find(h => h.hostId === hostId);
              const binding = () => host()?.binding || '';
              const allowed = () => props.canSignIn(item());
              const loginState = () => host() && binding() ? signInStateCell(host()!) : undefined;
              const runState = () => host() && binding() ? runAvailabilityCell(item(), host()!, runtime()) : undefined;
              const decision = () => host() && binding() ? accessHostSignInDecision(item(), host()!, allowed(), runtime()) : undefined;
              const isSelected = () => props.selection?.id === id && props.selection?.hostId === hostId;
              const loginOpen = () => props.activeLogin?.source === 'row' && props.activeLogin.id === id && props.activeLogin.hostId === hostId;
              const expanded = () => isSelected() || loginOpen();
              const panelId = `access-host-detail-${encodeURIComponent(id)}-${encodeURIComponent(hostId)}`;
              const subtitle = () => [
                item().kind,
                item().state === 'paused' || item().pausedWith ? (item().pausedWith ? `Paused with ${item().pausedWith}` : 'Paused') : item().limit?.text,
              ].filter(Boolean).join(' · ');
              return <>
                <TableRow selected={expanded()} onOpen={() => toggleRow(item(), hostId)}>
                  <th scope="row" class="access-identity">
                    <Button label={item().name} kind="quiet" cls="access-name" expanded={expanded()}
                      controls={expanded() ? panelId : undefined}
                      returnKey={`host:${id}:${hostId}`}
                      onClick={event => { event.stopPropagation(); toggleRow(item(), hostId); }} />
                    <small class="muted access-host-subtitle">{subtitle()}</small>
                  </th>
                  <td data-label="Binding">{binding() || 'No binding'}</td>
                  <td data-label="Sign-in state" class={loginState()?.tone || (!binding() ? 'muted' : undefined)}>{loginState()?.text ?? '—'}</td>
                  <td data-label="Permission" class={!binding() ? 'muted' : undefined}>{binding() ? (allowed() ? 'Allowed' : 'Owner or holder') : '—'}</td>
                  <td data-label="Run availability" class={runState()?.tone || (!binding() ? 'muted' : undefined)}>{runState()?.text ?? '—'}</td>
                  <td data-label="Sign-in action" class={decision()?.tone || (!binding() ? 'muted' : undefined)}>
                    <Show when={decision()?.action && host()} fallback={decision()?.text ?? '—'}>
                      <Button label={decision()!.action!} name={`${decision()!.action!} · ${item().name} · ${hostName()}`}
                        kind="quiet" returnKey={`sign-in:${id}:host:${hostId}`}
                        disabledReason={loginOpen() ? 'Sign-in is open' : undefined}
                        onClick={event => { event.stopPropagation(); props.signIn(item(), host()!, event, 'row'); }} />
                    </Show>
                  </td>
                </TableRow>
                <Show when={expanded()}>
                  <TableRow><td id={panelId} colspan={6} class="access-open">
                    <div class="access-facts">
                      <Show when={binding()} fallback={<span class="muted">No binding on {hostName()}.</span>}>
                        <span>Binding · {binding()}</span>
                        <Show when={host()?.stateText}><span class="muted">{host()!.stateText}</span></Show>
                        <Show when={item().provider === 'antigravity' && runtime()?.online ? runtime()?.sandboxReason : undefined}>{reason => <span class="muted">Writing runs do not start here · {reason()}</span>}</Show>
                        <Show when={host()?.observedAt}>{at => <span class="muted">Last check · <AgeChip t={at()} /></span>}</Show>
                      </Show>
                      <Show when={item().note}><span class="muted">{item().note}</span></Show>
                      <Show when={item().usedBy?.length}><span class="muted">Profiles · {item().usedBy!.join(', ')}</span></Show>
                    </div>
                    <div class="access-actions">
                      <Show when={binding() && host()}>
                        <Button label={`Check ${hostName()}`} icon="rotate-cw" kind="quiet"
                          disabledReason={props.checking ? 'Checking' : undefined}
                          onClick={() => props.check(item(), host()!)} />
                      </Show>
                      <Button label="Account settings" kind="quiet" returnKey={`settings:${id}:${hostId}`}
                        onClick={event => props.openSettings(item(), event)} />
                    </div>
                    {props.loginPanel?.(id, hostId)}
                    <Show when={props.hostError?.key === `${id}:host:${hostId}`}><ErrorBanner text={props.hostError!.text} /></Show>
                  </td></TableRow>
                </Show>
              </>;
            }}</For>
          </>;
        }}</For>
      </DataTable>
    </DetailSection>
  </Show>;
}

/** Run capabilities section (owner selection Q-FLT-2420): Project Browser grant and per-host launch evidence. */
export function AccessRunCapabilities(props: {
  hosts?: readonly AccessHostRuntime[];
  grantText?: string;
  hostError?: string;
  detailText?: string;
}) {
  const [open, setOpen] = createSignal(false);
  const available = createMemo(() => (props.hosts ?? []).filter(h => h.online && h.browserAvailable && !h.browserUnready));
  const other = createMemo(() => (props.hosts ?? []).filter(h => !(h.online && h.browserAvailable && !h.browserUnready) && (h.executes !== false || h.browserUnready) || h.browserNote));
  const primaryLine = () => {
    if (props.hostError) return 'Host status unavailable';
    const ready = available();
    if (ready.length) return `Available on ${ready.map(hostLabel).join(', ')}`;
    return (props.hosts ?? []).length ? 'Unavailable on current hosts' : 'Runtime unverified';
  };
  const secondaryLines = createMemo(() => other().map(h => {
    if (h.browserNote) return `${hostLabel(h)} · ${h.browserNote}`;
    if (!h.online) return `${hostLabel(h)} · host offline`;
    if (h.browserUnready) return `${hostLabel(h)} · browser unready`;
    return `${hostLabel(h)} · runtime unverified`;
  }));
  const detail = () => props.detailText || 'Managed Linux Chromium · Fleet site grant resolved automatically.';
  return <DetailSection title="Run capabilities">
    <div class="stack">
      <DataTable label="Run capabilities" cls="access-host-table" head={<tr>
        <th scope="col">Capability</th>
        <th scope="col">Grant</th>
        <th scope="col">Launch evidence</th>
      </tr>}>
        <TableRow>
          <th scope="row">Project Browser</th>
          <td data-label="Grant">{props.grantText || 'Fleet · built-in grant'}</td>
          <td data-label="Launch evidence" class={props.hostError ? 't-danger' : undefined}>
            <span>{primaryLine()}</span>
            <For each={secondaryLines()}>{line => <><br /><span class="muted">{line}</span></>}</For>
          </td>
        </TableRow>
      </DataTable>
      <div class="access-actions">
        <Button label="Launch details" kind="quiet" returnKey="access-browser-details"
          expanded={open()} controls={open() ? 'access-browser-details-panel' : undefined}
          onClick={() => setOpen(v => !v)} />
      </div>
      <Show when={open()}>
        <p id="access-browser-details-panel" class="muted" role="status">{detail()}</p>
      </Show>
    </div>
  </DetailSection>;
}

export function AccessLedger(props: {
  items: Item[];
  hosts?: readonly AccessHostRuntime[];
  excludeSubscriptions?: boolean;
  selection?: AccessSelection;
  setSelection: (value?: AccessSelection) => void;
  canSignIn: (item: Item) => boolean;
  checking?: string | null;
  activeLogin?: AccessSelection & { source?: 'needs' | 'row' };
  hostError?: { key: string; text: string };
  check: (item: Item, host?: AccessHost) => void;
  signIn: (item: Item, host: AccessHost, event: MouseEvent, source: 'needs' | 'row') => void;
  action: (item: Item, action: 'next' | 'open' | 'limit', event: MouseEvent) => void;
  intervene: (item: Item, event: MouseEvent) => void;
  refresh?: { count: number; newest?: number; busy: boolean; run: (event: MouseEvent) => void };
  refreshPanel?: JSX.Element;
  needsLoginPanel?: JSX.Element;
  beforeLedger?: JSX.Element;
  loginPanel?: (itemId: string, hostId: string) => JSX.Element;
  inlinePanel?: (itemId: string) => JSX.Element;
}) {
  const items = () => props.items;
  const runtimeById = createMemo(() => new Map((props.hosts ?? []).map(h => [h.id, h])));
  const label = (id: string) => hostLabel(runtimeById().get(id) ?? { id });
  const groups = createMemo(() => props.excludeSubscriptions ? GROUPS.filter(g => g.id !== 'subscription') : GROUPS);
  const ledgerItems = createMemo(() => props.excludeSubscriptions ? items().filter(i => i.group !== 'subscription') : items());
  const selected = () => props.selection;
  const canSignIn = (item: Item) => props.canSignIn(item);
  const select = (item: Item, host?: AccessHost) => {
    const current = selected();
    props.setSelection(current?.id === item.id && current.hostId === host?.hostId ? undefined : { id: item.id, hostId: host?.hostId });
  };
  const interventions = createMemo(() => items().flatMap<{ item: Item; host?: AccessHost; label: string; reason: string }>(item => {
    if (item.group === 'subscription') {
      if (!canSignIn(item) || item.state === 'paused') return [];
      return (item.hosts ?? []).filter(host => {
        if (!host.binding) return false;
        const decision = accessHostSignInDecision(item, host, true, runtimeById().get(host.hostId));
        if (!decision.action || decision.action === 'Sign in again') return false;
        const state = hostState(host);
        return host.login?.state === 'waiting' || host.login?.state === 'failed' ||
          state === 'expired' || state === 'needs-login' || (state === 'failed' && host.readiness === 'unavailable');
      })
        .map(host => ({
          item, host, label: `Sign in · ${item.name} · ${label(host.hostId)}`,
          reason: host.stateText || states.accessHost[hostState(host)].label,
        }));
    }
    if (item.next?.action === 'add-key') return [{ item, label: `${item.next.label} · ${item.name}`, reason: item.stateText }];
    if (item.next?.action === 'billing' && item.next.label === 'Top up or upgrade the plan')
      return [{ item, label: `Top up · ${item.name}`, reason: item.stateText }];
    if (item.state === 'failing') return [{ item, label: item.name, reason: item.stateText }];
    return [];
  }));
  const jobs = createMemo(() => interventions().map(job => `${job.item.id}:${job.host?.hostId ?? ''}`));
  return <>
    <Show when={jobs().length || props.refresh?.count || props.activeLogin?.source === 'needs'}>
      <section class="access-needs" aria-label="Needs you">
        <h3><Icon name="circle-alert" />Needs you</h3>
        <div class="access-actions">
          <For each={jobs()}>{key => {
            const job = () => interventions().find(j => `${j.item.id}:${j.host?.hostId ?? ''}` === key)!;
            return <div class="access-need">
              <Button label={job().label} kind="attention" returnKey={`needs:${key}`}
                disabledReason={props.activeLogin?.id === job().item.id && props.activeLogin?.hostId === job().host?.hostId ? 'Sign-in is open' : undefined}
                onClick={event => {
                  const { item, host } = job();
                  if (host) props.signIn(item, host, event, 'needs');
                  else props.intervene(item, event);
                }} />
              <span class="access-need-reason muted" data-tip={job().reason}>{job().reason}</span>
            </div>;
          }}</For>
          <Show when={props.refresh?.count}>
            <div class="access-need">
              <div class="access-actions">
                <span>{glossary.localAgent.plural} ×{props.refresh!.count}</span>
                <Button label="Refresh" name={`Refresh ${glossary.localAgent.plural.toLowerCase()}`} icon="rotate-cw" kind="attention" returnKey="access-refresh"
                  disabledReason={props.refresh!.busy ? 'Refreshing' : undefined} onClick={event => props.refresh!.run(event)} />
                <Show when={props.refresh!.newest}>{at => <AgeChip t={at()} note="Most recent agent contact or enrollment" />}</Show>
              </div>
              <span class="access-need-reason muted">Connection permissions changed</span>
            </div>
          </Show>
        </div>
        {props.needsLoginPanel}
      </section>
    </Show>
    {props.refreshPanel}
    {props.beforeLedger}
    <Show when={ledgerItems().length} fallback={<Show when={!props.excludeSubscriptions || !items().length}><Empty text="Fleet has no accounts or keys yet." /></Show>}>
      <div class="access-ledger-frame">
        <DataTable label={`${glossary.account.plural} and keys`} cls="access-ledger" head={<tr>
          <th scope="col">Account or service</th><th scope="col">State</th>
          <th scope="col">Hosts · limits · use</th><th scope="col">Last check</th>
        </tr>}>
          <For each={groups()}>{group => {
            const rows = createMemo(() => items().filter(item => item.group === group.id)
              .sort((a, b) => Number(a.state === 'not-added') - Number(b.state === 'not-added')));
            return <Show when={rows().length}>
              <TableRow><td class="access-group" colspan={4}>{group.label}</td></TableRow>
              <For each={rows()} keyed={row => row.id}>{item => {
                const id = item().id;
                const isSelected = () => selected()?.id === id;
                const selectedHostId = () => selected()?.hostId;
                const host = () => item().hosts?.find(h => h.hostId === selectedHostId());
                const usage = () => [item().limit?.text, !item().hosts?.length && item().where,
                  item().usedBy?.length ? `${item().usedBy!.length} ${item().usedBy!.length === 1 ? 'profile' : 'profiles'}` : ''].filter(Boolean).join(' · ');
                const panelId = `access-details-${encodeURIComponent(id)}`;
                const login = () => {
                  return props.activeLogin?.id === id && props.activeLogin?.hostId === host()?.hostId;
                };
                return <>
                  <TableRow selected={isSelected()} onOpen={() => select(item())}>
                    <th scope="row" class="access-identity">
                      <Button label={item().name} kind="quiet" cls="access-name" expanded={isSelected() && !host()}
                        controls={isSelected() && !host() ? panelId : undefined}
                        returnKey={`access:${id}`} onClick={event => { event.stopPropagation(); select(item()); }} />
                      <span class="muted">{item().kind}</span>
                    </th>
                    <td class="access-state"><StateBadge family="access" state={item().state} label={item().pausedWith ? item().stateText : undefined} /></td>
                    <td class="access-use"><div class="access-uses">
                      <Show when={item().hosts?.length}>
                        <div class="access-hosts" role="group" aria-label={`${item().name} hosts`}>
                          <For each={item().hosts} keyed={h => h.hostId}>{binding => {
                            const hostId = binding().hostId;
                            const state = () => hostState(binding());
                            return <Button label={label(hostId)} cls={`access-host ${item().pausedWith && state() === 'works' ? 'paused' : state()}`} kind="quiet"
                              icon={states.accessHost[state()].icon}
                              name={`${label(hostId)} · ${states.accessHost[state()].label} · ${item().name}`}
                              tip={states.accessHost[state()].label}
                              expanded={isSelected() && host()?.hostId === hostId}
                              controls={isSelected() && host()?.hostId === hostId ? panelId : undefined}
                              returnKey={`host:${id}:${hostId}`}
                              onClick={event => { event.stopPropagation(); select(item(), binding()); }} />;
                          }}</For>
                        </div>
                      </Show>
                      <Show when={usage()}><span class="access-usage muted">{usage()}</span></Show>
                    </div></td>
                    <td class="access-verified muted"><div class="access-check-age">
                      <Show when={item().state === 'works' && !item().guide?.checkUnavailable}>
                        <Button label={`Check ${item().name}`} icon="rotate-cw" iconOnly kind="quiet"
                          disabledReason={props.checking ? 'Checking' : undefined}
                          onClick={event => { event.stopPropagation(); props.check(item()); }} />
                      </Show>
                      <Show when={item().lastCheck}>{c => <AgeChip t={c().at} />}</Show>
                    </div></td>
                  </TableRow>
                  <Show when={isSelected()}>
                    <TableRow><td id={panelId} colspan={4} class="access-open">
                      <Show when={host()} fallback={<>
                        <div class="access-facts">
                          <Show when={item().state !== 'works' && item().state !== 'not-added'}><span>{item().stateText}</span></Show>
                          <Show when={item().note}><span class="muted">{item().note}</span></Show>
                          <Show when={item().guide?.login && id.startsWith('forge:')}><code>{item().guide!.login}</code></Show>
                          <Show when={item().usedBy?.length}><span class="muted">Profiles · {item().usedBy!.join(', ')}</span></Show>
                          <Show when={item().lastCheck?.callerRejection}>{text => <span class="muted">{text()}</span>}</Show>
                          <Show when={!item().lastCheck?.callerRejection && item().lastCheck && !item().lastCheck!.ok && item().lastCheck!.text && !item().stateText.includes(item().lastCheck!.text)}><span class="muted">Last check · {item().lastCheck!.text}</span></Show>
                        </div>
                        <div class="access-actions">
                          <Show when={item().next && item().next?.action !== 'login' && item().next?.action !== 'check'} fallback={
                            <Show when={item().state !== 'not-added' && item().state !== 'works' && !item().guide?.checkUnavailable}>
                              <Button label="Check" kind="quiet" disabledReason={props.checking ? 'Checking' : undefined} onClick={() => props.check(item())} />
                            </Show>
                          }>
                            <Button label={item().next!.label} returnKey={`action:${id}`} kind="quiet" onClick={event => props.action(item(), 'next', event)} />
                          </Show>
                          <Show when={id.startsWith('account:') || id.startsWith('connection:')}>
                            <Button label={id.startsWith('account:') ? `${glossary.account.label} settings` : 'Connection settings'}
                              kind="quiet" returnKey={`settings:${id}`} onClick={event => props.action(item(), 'open', event)} />
                          </Show>
                          <Show when={id.startsWith('connection:')}>
                            <Button label="Limit" icon="gauge" kind="quiet" onClick={event => props.action(item(), 'limit', event)} />
                          </Show>
                        </div>
                      </>}>{h => <>
                        <div class="access-host-detail">
                          <strong>{label(h().hostId)}</strong>
                          <StateBadge family="accessHost" state={hostState(h())} />
                          <span class="muted">{h().stateText}</span>
                          <Show when={h().observedAt}>{at => <AgeChip t={at()} />}</Show>
                        </div>
                        <Show when={hostState(h()) !== 'not-signed-in'}><div class="access-actions">
                          <Show when={canSignIn(item())}>
                            <Button label={`Sign in on ${label(h().hostId)}`} kind="primary"
                              returnKey={`sign-in:${id + ':host:' + h().hostId}`} disabledReason={login() ? 'Sign-in is open' : undefined}
                              onClick={event => props.signIn(item(), h(), event, 'row')} />
                          </Show>
                          <Button label={`Check ${label(h().hostId)}`} icon="rotate-cw" iconOnly kind="quiet"
                            disabledReason={props.checking ? 'Checking' : undefined} onClick={() => props.check(item(), h())} />
                        </div></Show>
                        {props.loginPanel?.(id, selectedHostId()!)}
                        <Show when={props.hostError?.key === `${id}:host:${h().hostId}`}><ErrorBanner text={props.hostError!.text} /></Show>
                      </>}</Show>
                      {props.inlinePanel?.(id)}
                    </td></TableRow>
                  </Show>
                </>;
                }}</For>
              </Show>;
            }}</For>
          </DataTable>
        </div>
      </Show>
  </>;
}
