// System › Accounts & limits: one subscription (docs/design-system/pages/system.md, /system/accounts/<id>) and the narrow
// limits read the System tree and readiness share. J5 (docs/designs/fleet-ia-and-journeys.md §3): where the account can
// run, per host, from the account's own inspections, so an account no host can start shows before work is routed to it.
import { createEffect, createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import {
  AgeChip, Button, Choice, DataTable, DetailHead, DetailSection, Empty, ErrorBanner, FillBar, HarnessMark, KvRow, SettingField, Skeleton, StateBadge,
  count, countdown, exact, money, notBilledText, harnesses, type Harness,
  useTick,
} from '../../../packages/ui/src/index.ts';
import type { AccountHost, Billing, LimitPeriod, LimitSubscription, Ops } from '../../../contracts/generated/ops.ts';
import { useOp } from '../store.ts';
import { op } from '../api.ts';
import { BILLING_OPTIONS } from './keys.tsx';
import { useHostName } from '../host-names.ts';
import { capturePane, restorePane, type PaneSnapshot } from '../route-return.ts';
import { LoginFlow } from './access.tsx';
import { accountProfiles, compatProfiles, modelSkips, type CompatAccount, type ModelBinding } from '../compat.ts';

const HOUR = 36e5;
/** The profiles for J5 checks: profiles_list is an architect read, so others ask nothing and see no profile rows. */
export function useCompatProfiles() {
  const me = useOp('me', {});
  const list = useOp('profiles_list', () => (me.data && (me.data.owner || me.data.roles.includes('architect')) ? {} : null));
  return createMemo(() => compatProfiles(list.data?.profiles as Record<string, unknown>[] | undefined));
}


/** The limits read without chart history: the last hour only, so the tree and readiness stay light. The request changes
 *  once an hour, so every view in that hour shares one read. */
export function useAccountLimits() {
  const tick = useTick(60_000);
  const hour = createMemo(() => Math.floor(tick() / HOUR) * HOUR);
  return useOp('subscription_limits', () => ({ windowHours: 3, from: hour() - HOUR, to: hour() + HOUR }), { every: 60_000 });
}

export const accountName = (s: LimitSubscription) => typeof s.name === 'string' && s.name ? s.name : s.id;
export const accountHarness = (h: string): Harness | undefined => h in harnesses ? h as Harness : undefined;

/** The period that limits the account first: the one with the least left. */
export function tightest(s: LimitSubscription): LimitPeriod | undefined {
  return s.periods.filter(p => p.left !== null).toSorted((a, b) => a.left! - b.left!)[0] ?? s.periods[0];
}

/** Near its limit: below its own Low mark, projected empty before the reset, or under 15% left. */
export function nearLimit(p: LimitPeriod | undefined): boolean {
  return !!p && (p.low || p.firstEmpty.state === 'at' || (p.left !== null && p.left < 15));
}

type AccountLogin = {
  hostId: string; prepare: boolean; opener: HTMLElement; snapshot?: PaneSnapshot;
};

type Check = { hostId: string; binding?: string | null; readiness: string; reason?: string | null; observedAt?: number };
type Account = { id: string; name: string; harness?: string; holder?: string; intake?: string; plan?: string | null;
  billing?: Billing; billingSince?: number; monthlyFeeUsd?: number | null; updatedAt?: number;
  bindings?: (ModelBinding & { observedAt?: number })[]; checks?: Check[] };

/** A binding's probed models in words (J5): the list, or why it is unknown. */
export function modelsText(b: ModelBinding | undefined): string {
  if (!b?.models) return 'models not probed yet: the router does not skip on unknown';
  return b.models.length ? b.models.join(' · ') : 'offers no models';
}

/** Host readiness of an account: its latest inspection per host, else the binding's own readiness. */
export function accountHosts(a: Account | undefined): Check[] {
  if (!a) return [];
  const latest = new Map<string, Check>();
  for (const b of a.bindings ?? []) latest.set(b.hostId, { hostId: b.hostId, binding: b.binding, readiness: b.readiness ?? 'unknown', observedAt: b.observedAt });
  // The newer observation wins: a check older than the binding's own reading does not override it.
  for (const c of (a.checks ?? []).toSorted((x, y) => (x.observedAt ?? 0) - (y.observedAt ?? 0))) {
    const cur = latest.get(c.hostId);
    if (!cur || (c.observedAt ?? 0) >= (cur.observedAt ?? 0)) latest.set(c.hostId, c);
  }
  return [...latest.values()];
}

/** Why a binding cannot start runs, in words; the reason code stays in the tooltip. */
export const readinessText = (c: Check) => c.readiness === 'ready' ? 'ready'
  : c.reason === 'binding-unprovisioned' ? 'login not set up on this host'
    : c.reason ? c.reason.replaceAll('-', ' ') : c.readiness;

export function AccountDetail(props: { id: string; onClose: () => void; onOpen: (path: string) => void }) {
  const hostName = useHostName();
  const limits = useAccountLimits();
  const accounts = useOp('account_list', {});
  const hostsOp = useOp('hosts_list', {}, { every: 5000, quiet: 5000 });
  const sub = createMemo(() => limits.data?.subscriptions.find(s => s.id === props.id));
  const acct = createMemo(() => (accounts.data?.accounts as Account[] | undefined)?.find(a => a.id === props.id));
  const name = () => sub() ? accountName(sub()!) : acct()?.name ?? props.id;
  const now = () => limits.data?.serverNow ?? Date.now();
  const hostLogins = useOp('account_hosts', () => ({ accountId: props.id }));
  const currentHostLogins = () => hostLogins.state === 'current' && !hostLogins.stale && !hostLogins.error;
  const month = useOp('account_month', () => ({ accountId: props.id }));
  const [paidError, setPaidError] = createSignal<string>();
  const save = (change: Omit<Ops['account_update']['request'], 'accountId'>) => op('account_update', { accountId: props.id, ...change })
    .then(() => { setPaidError(undefined); void accounts.reload(); }, e => setPaidError(e instanceof Error ? e.message : String(e)));
  const saveFee = (text: string) => {
    const fee = text.trim() === '' ? null : Number(text);
    return fee !== null && !(fee > 0) ? setPaidError('The fee is a positive number of dollars, or empty') : void save({ monthlyFeeUsd: fee });
  };
  const me = useOp('me', {});
  const canSignIn = () => !!(me.data?.owner || me.data?.email && me.data.email === (acct()?.holder ?? sub()?.holder));
  const [login, setLogin] = createSignal<AccountLogin>();
  let detail!: HTMLElement;
  let stopRestore: (() => void) | undefined;
  onCleanup(() => stopRestore?.());
  const openLogin = (host: AccountHost, event: MouseEvent) => {
    if (!canSignIn() || !currentHostLogins()) return;
    stopRestore?.();
    const opener = event.currentTarget as HTMLElement;
    setLogin({ hostId: host.id, prepare: !!host.canPrepare && !host.freeSlot, opener, snapshot: capturePane(opener) });
  };
  const closeLogin = (current: AccountLogin, row: HTMLElement) => {
    void hostLogins.refresh().catch(() => undefined);
    setLogin(undefined);
    requestAnimationFrame(() => {
      const pane = detail.closest<HTMLElement>('.work-route:not([inert])');
      if (!pane) return;
      const target = current.opener.isConnected ? current.opener : row;
      if (current.snapshot) stopRestore = restorePane(pane, current.snapshot, target);
      else target.focus({ preventScroll: true });
    });
  };
  const harness = () => accountHarness(sub()?.harness ?? acct()?.harness ?? '');
  const hostRow = (id: string) => hostsOp.data?.hosts.find(h => h.id === id);
  const cli = (id: string) => hostRow(id)?.harnessVersions?.find(v => v.harness === (sub()?.harness ?? acct()?.harness));
  // J5: profiles of this harness and the hosts that serve their model; the router's model skips over the last day.
  const compatList = useCompatProfiles();
  const skipsOp = useOp('route_decisions', () => ({ subscriptionId: props.id }), { every: 60_000 });
  const binding = (host: string) => acct()?.bindings?.find(b => b.hostId === host);
  const profiles = createMemo(() => acct() ? accountProfiles(acct() as CompatAccount, compatList()) : []);
  const skips = createMemo(() => modelSkips(skipsOp.data?.decisions ?? [], props.id));
  const models = createMemo(() => {
    const by = new Map<string, { model: string; names: string[]; serving: string[]; refusing: string[]; of: number }>();
    for (const p of profiles()) {
      const g = by.get(p.profile.model!) ?? { model: p.profile.model!, names: [], serving: p.serving, refusing: p.refusing, of: p.of };
      g.names.push(p.profile.id);
      by.set(g.model, g);
    }
    return [...by.values()].toSorted((a, b) => b.refusing.length - a.refusing.length || b.names.length - a.names.length);
  });
  return (
    <article ref={detail} class="detail" data-ui="detail" tabindex={-1} aria-label={name()}>
      <DetailHead crumb="system · account" onClose={props.onClose}
        title={<>{harness() && <HarnessMark h={harness()!} />} {name()}</>}
        state={<Show when={sub()}>{s => <><StateBadge family="subscription" state={s().intake === 'paused' ? 'paused' : 'all'} compact /> <span class="muted">{String(s().holder ?? '')}</span></>}</Show>}
        actions={<Button label="Limits" icon="gauge" kind="quiet" onClick={() => props.onOpen('/hosts/limits')} />} />
      <Show when={limits.error ?? accounts.error}>{e => <ErrorBanner text={e()} onRetry={() => { void limits.reload(); void accounts.reload(); }} />}</Show>
      <Show when={limits.data || accounts.data} fallback={<Skeleton rows={5} />}>
        <Show when={sub() || acct()} fallback={<Empty text={`Account "${props.id}" not found.`} />}>
          <DetailSection title="Left">
            <Show when={sub()?.periods.length} fallback={<span class="muted">No reading yet: a run or a refresh reports one.</span>}>
              <For each={sub()!.periods}>{p => (
                <KvRow icon="gauge" label={p.period}
                  value={<span class="limit-cell">
                    {p.left !== null
                      ? <FillBar total={100} segments={[{ label: 'used', bytes: 100 - p.left }]} warnAt={sub()!.lowPct ?? undefined} unit="percent" />
                      : <span class="muted" data-tip={p.status ?? 'No reading'}>—</span>}
                    <Show when={p.resetsAt}>{r => <time data-tip={exact(r())} aria-label={`resets ${countdown(r(), now()).long}`}>{countdown(r(), now()).text}</time>}</Show>
                    {p.pace !== 'unknown' && <span class={`chip${p.pace === 'ahead' ? ' t-attention' : ''}`} data-tip="pace against the period's elapsed share">{p.pace}</span>}
                    <Show when={p.readingAt}>{r => <AgeChip t={r()} />}</Show>
                  </span>} />
              )}</For>
            </Show>
          </DetailSection>
          <DetailSection title="Paid">
            <Show when={paidError()}>{e => <ErrorBanner text={e()} />}</Show>
            <KvRow icon="activity" label="Paid" meta={acct()?.billingSince ? `Since ${new Date(acct()!.billingSince!).toISOString().slice(0, 10)}; earlier runs keep their own mark` : 'Runs keep the mark they had'}
              value={<Choice label="How this account is paid" options={BILLING_OPTIONS} value={acct()?.billing ?? 'unknown'} onChange={id => void save({ billing: id as Billing })} />} />
            <SettingField label="Plan" value={acct()?.plan ?? ''} help="As the service names it" now={now()} status={{ kind: 'applied', at: acct()?.updatedAt ?? 0 }} onSave={v => void save({ plan: v })} />
            <SettingField label="Monthly fee, USD" value={acct()?.monthlyFeeUsd ? String(acct()!.monthlyFeeUsd) : ''} help="From the vendor's price list. It is in no spend figure and belongs to no run" now={now()} status={{ kind: 'applied', at: acct()?.updatedAt ?? 0 }} onSave={saveFee} />
            <Show when={month.error}>{e => <ErrorBanner text={e()} onRetry={month.reload} />}</Show>
            <Show when={month.data}>{m =>
              <KvRow icon="gauge" label="This month's work" value={<span class="num" data-tip="What the same tokens would cost at list prices">{notBilledText(m().subscriptionUsd, m().partial)}</span>}
                meta={`${count(m().runs).text} runs you can read · tokens: ${count(m().tokensInput).text} input, ${count(m().tokensOutput).text} output, ${count(m().tokensCacheRead).text} cache read, ${count(m().tokensCacheWrite).text} cache write${acct()?.monthlyFeeUsd ? ` · the plan costs ${money(acct()!.monthlyFeeUsd!).text} a month` : ''}`} />
            }</Show>
          </DetailSection>
          <DetailSection title="Runs on">
            <Show when={hostLogins.data} fallback={
              <Show when={hostLogins.error} fallback={<Skeleton rows={2} />}>{e =>
                <ErrorBanner text={e()} onRetry={hostLogins.reload} />
              }</Show>
            }>
              <Show when={hostLogins.data!.hosts.length} fallback={<span class="muted">No hosts are available for this account.</span>}>
                <For each={hostLogins.data!.hosts} keyed={host => host.id}>{host => {
                  let row!: HTMLDivElement;
                  const id = host().id;
                  const active = () => login()?.hostId === id ? login() : undefined;
                  const state = () => host().state;
                  const available = () => host().freeSlot || host().canPrepare || (!!host().binding && (!host().reason || state() === 'failed'));
                  const showAction = () => canSignIn() && (state() === 'not-signed-in' || (state() === 'failed' && available()));
                  let actionFocused = false;
                  createEffect(showAction, visible => {
                    if (!visible && actionFocused && (document.activeElement === document.body || row.contains(document.activeElement))) {
                      row.focus({ preventScroll: true });
                    }
                  });
                  const disabled = () => active() ? 'Sign-in is open'
                    : login() ? 'Close the open sign-in first'
                    : state() !== 'failed' && host().reason ? host().reason
                    : !currentHostLogins() ? 'Waiting for current host status'
                    : (available() && host().onboardingSupported && host().connectivity === 'online'
                      ? undefined : 'No free login slot yet');
                  const notes = () => state() === 'signed-in'
                    ? [modelsText(binding(id)), cli(id)?.observed].filter(Boolean).join(' · ')
                    : host().reason;
                  return <div class="account-host-row" ref={row} tabindex={-1}
                    onFocusIn={event => { actionFocused = (event.target as HTMLElement).dataset.returnKey === `account-sign-in:${id}`; }}
                    onFocusOut={event => { if (event.relatedTarget) actionFocused = false; }}>
                    <KvRow icon="panels-top-left" label={hostName(id)}
                      value={<Show when={state()}>{s => <StateBadge family="accountHost" state={s()} />}</Show>} />
                    <Show when={showAction()} fallback={
                      <Show when={notes()}>{n => <div class="account-host-meta muted">{n()}</div>}</Show>
                    }>
                      <div class="account-host-meta">
                        <Button label={`Sign in on ${hostName(id)}`} icon="shield" kind={available() ? 'attention' : 'default'}
                          disabledReason={disabled()} expanded={!!active()} returnKey={`account-sign-in:${id}`}
                          onClick={event => openLogin(host(), event)} />
                        <Show when={host().reason}>{reason => <span class="muted">{reason()}</span>}</Show>
                      </div>
                    </Show>
                    <Show when={active()} keyed>{current =>
                      <LoginFlow accountId={props.id} accountName={name()}
                        host={{ hostId: id }} prepare={current.prepare} source="account" onDone={() => closeLogin(current, row)} />
                    }</Show>
                  </div>;
                }}</For>
              </Show>
            </Show>
          </DetailSection>
          <Show when={models().length}>
            {/* One row per model: many profiles share a model, and the hosts that serve it are the model's (J5). */}
            <DetailSection title={`Profiles on this account ${profiles().length}`}>
              <For each={models()}>{g => (
                <KvRow icon={g.refusing.length ? 'triangle-alert' : 'bot'} label={g.model}
                  meta={`${g.names.slice(0, 3).join(', ')}${g.names.length > 3 ? ` +${g.names.length - 3}` : ''}${g.refusing.length ? ` · ${g.serving.length ? `only ${g.serving.map(hostName).join(', ')} offers it` : 'no host offers it'}; ${g.refusing.map(hostName).join(', ')} skipped` : ''}`}
                  value={<span class={g.serving.length ? 'mono' : 'mono t-attention'}>{g.serving.length} of {g.of}</span>} />
              )}</For>
            </DetailSection>
          </Show>
          <Show when={skips().length}>
            <DetailSection title={`Router skips, 24 h ${skips().length}`}>
              <DataTable label="Router skips" head={<tr><th scope="col">Execution · reason</th><th scope="col" class="num">Skipped</th><th scope="col" class="num">Won</th><th scope="col" class="num">Age</th></tr>}>
                <For each={skips()}>{k => (
                  <tr>
                    <th scope="row" data-tip={k.executionId}>{k.reason.includes('modelNotFound') ? `${k.model}: rejected after start (modelNotFound)` : `${k.model} not offered (probe)`}</th>
                    <td data-label="Skipped" class="num mono">{hostName(k.host)}</td>
                    <td data-label="Won" class="num mono">{k.won ? hostName(k.won) : '—'}</td>
                    <td data-label="Age" class="num"><AgeChip t={Date.parse(k.at)} /></td>
                  </tr>
                )}</For>
              </DataTable>
            </DetailSection>
          </Show>
        </Show>
      </Show>
    </article>
  );
}
