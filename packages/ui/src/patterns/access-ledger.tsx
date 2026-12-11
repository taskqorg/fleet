import { createMemo, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { Ops } from '../../../../contracts/generated/ops.ts';
import { AgeChip, Button, Empty, ErrorBanner, Icon, StateBadge } from '../controls/primitives.tsx';
import { DataTable, TableRow } from '../controls/tables.tsx';
import { states } from '../registry.ts';

export type AccessStatus = Ops['access_status']['reply'];
export type AccessItem = AccessStatus['items'][number];
export type AccessHost = NonNullable<AccessItem['hosts']>[number];
export type AccessSelection = { id: string; hostId?: string };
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

export function AccessLedger(props: {
  items: Item[];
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
  loginPanel?: (itemId: string, hostId: string) => JSX.Element;
  inlinePanel?: (itemId: string) => JSX.Element;
}) {
  const items = () => props.items;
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
        const state = hostState(host);
        return state === 'expired' || state === 'needs-login' || (state === 'failed' && host.readiness === 'unavailable');
      })
        .map(host => ({
          item, host, label: `Sign in · ${item.name} · ${host.hostId}`,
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
                <span>Local agents ×{props.refresh!.count}</span>
                <Button label="Refresh" name="Refresh local agents" icon="rotate-cw" kind="attention" returnKey="access-refresh"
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
    <Show when={items().length} fallback={<Empty text="Fleet has no accounts or keys yet." />}>
      <div class="access-ledger-frame">
        <DataTable label="Accounts and keys" cls="access-ledger" head={<tr>
          <th scope="col">Account or service</th><th scope="col">State</th>
          <th scope="col">Hosts · limits · use</th><th scope="col">Last check</th>
        </tr>}>
          <For each={GROUPS}>{group => {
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
                            return <Button label={hostId} cls={`access-host ${item().pausedWith && state() === 'works' ? 'paused' : state()}`} kind="quiet"
                              icon={states.accessHost[state()].icon}
                              name={`${hostId} · ${states.accessHost[state()].label} · ${item().name}`}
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
                            <Button label={id.startsWith('account:') ? 'Account settings' : 'Connection settings'}
                              kind="quiet" returnKey={`settings:${id}`} onClick={event => props.action(item(), 'open', event)} />
                          </Show>
                          <Show when={id.startsWith('connection:')}>
                            <Button label="Limit" icon="gauge" kind="quiet" onClick={event => props.action(item(), 'limit', event)} />
                          </Show>
                        </div>
                      </>}>{h => <>
                        <div class="access-host-detail">
                          <strong>{h().hostId}</strong>
                          <StateBadge family="accessHost" state={hostState(h())} />
                          <span class="muted">{h().stateText}</span>
                          <Show when={h().observedAt}>{at => <AgeChip t={at()} />}</Show>
                        </div>
                        <Show when={hostState(h()) !== 'not-signed-in'}><div class="access-actions">
                          <Show when={canSignIn(item())}>
                            <Button label={`Sign in on ${h().hostId}`} kind="primary"
                              returnKey={`sign-in:${id + ':host:' + h().hostId}`} disabledReason={login() ? 'Sign-in is open' : undefined}
                              onClick={event => props.signIn(item(), h(), event, 'row')} />
                          </Show>
                          <Button label={`Check ${h().hostId}`} icon="rotate-cw" iconOnly kind="quiet"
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
