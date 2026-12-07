// System › Access (docs/design-system/pages/system.md "Access"; canvas board/screens/system.bl, frame "System › Access:
// status and onboarding (approved)"): every subscription login, model API key and service key in three groups, each with
// its kind, state in plain words, limit or credits, where it serves, the last check and one next-step button. The add
// flows (a key, a host login, a monthly limit) open in the same work area. Every fact and write is an operation agents
// call too (access_status, access_check, access_onboard, connections_key_add, account_login_handoff). A check is
// read-only and never starts a login.
import { createEffect, createMemo, createSignal, For, Match, onCleanup, Show, Switch } from 'solid-js';
import {
  AgeChip, Button, Choice, DataTable, DetailHead, DetailSection, Empty, ErrorBanner, InlineForm, KvRow, Skeleton, StateBadge, TableRow, TextField,
  copyText, focusOnMount,
} from '../../../packages/ui/src/index.ts';
import { op, OpError, type Ops } from '../api.ts';
import { capturePane, restorePane, type PaneSnapshot } from '../route-return.ts';
import { useOp } from '../store.ts';
import { AccessServers, useAccessGrants } from './access-grants.tsx';
import { MachineAccess } from './machine-access.tsx';
import { LocalAgents } from './local-agents.tsx';

type Status = Ops['access_status']['reply'];
type Item = Status['items'][number];
type Group = Item['group'];

const GROUPS: { id: Group; label: string }[] = [
  { id: 'subscription', label: 'Subscriptions · login on a host' },
  { id: 'model-key', label: 'Model API keys · credits' },
  { id: 'service', label: 'Services' },
];
const PROVIDERS = [
  { id: 'anthropic', label: 'Anthropic' }, { id: 'openai', label: 'OpenAI' }, { id: 'google-ai', label: 'Google AI' },
  { id: 'tavily', label: 'Tavily' }, { id: 'meshy', label: 'Meshy' }, { id: 'tripo', label: 'Tripo' },
];

const needsYou = (s: Item['state']) => s === 'failing' || s === 'needs-login' || s === 'needs-key' || s === 'not-added';

type Flow =
  | { kind: 'key'; provider?: string; target?: Item; trigger?: HTMLElement }
  | { kind: 'login'; item: Item; hostId?: string; returnTo?: PaneSnapshot }
  | { kind: 'limit'; item: Item };

export function Access(props: { onOpen: (path: string) => void }) {
  const status = useOp('access_status', {});
  const me = useOp('me', {});
  // The Servers group's read starts with access_status, not after it: the group renders below the others, but its read
  // is the same doc and is already on its way (or answered) when the group mounts.
  useAccessGrants(() => undefined);
  const [flow, setFlow] = createSignal<Flow | null>(null);
  const [checking, setChecking] = createSignal<string | null>(null);
  const [err, setErr] = createSignal('');
  let page: HTMLElement | undefined;
  let stopRestore: (() => void) | undefined;
  onCleanup(() => stopRestore?.());
  const items = createMemo(() => status.data?.items ?? []);
  const check = (it: Item) => {
    setChecking(it.id); setErr('');
    void op('access_check', { id: it.id }).then(() => { setChecking(null); status.reload(); }, e => { setChecking(null); setErr(String(e.message ?? e)); });
  };
  const checkAll = async () => {
    setErr('');
    for (const it of items()) {
      if (it.state === 'not-added' || it.state === 'needs-key') continue;
      setChecking(it.id);
      try { await op('access_check', { id: it.id }); } catch (e) { setErr(`${it.name}: ${String((e as Error).message ?? e)}`); }
    }
    setChecking(null); status.reload();
  };
  const next = (it: Item, event: MouseEvent) => {
    const n = it.next;
    if (!n) return;
    switch (n.action) {
      case 'login': return signIn(it, event, n.hostId);
      case 'add-key': case 'add-connection': return setFlow({
        kind: 'key', provider: it.provider, target: it.id.startsWith('connection:') ? it : undefined,
        trigger: event.currentTarget instanceof HTMLElement ? event.currentTarget : undefined,
      });
      case 'billing': return n.url ? void window.open(n.url, '_blank', 'noopener') : undefined;
      case 'limit': return setFlow({ kind: 'limit', item: it });
      default: return check(it);
    }
  };
  const signIn = (it: Item, event: MouseEvent, hostId?: string) => setFlow({
    kind: 'login', item: it, hostId,
    returnTo: capturePane(event.currentTarget instanceof HTMLElement ? event.currentTarget : undefined),
  });
  const open = (it: Item) => {
    const [kind, id] = [it.id.slice(0, it.id.indexOf(':')), it.id.slice(it.id.indexOf(':') + 1)];
    if (kind === 'account') props.onOpen(`/hosts/limits/${encodeURIComponent(id)}`);
    else if (kind === 'connection') props.onOpen(`/keys/${encodeURIComponent(id)}`);
    else if (kind === 'forge') check(it); // a host's forge login: its guide is the row's tip; the host re-checks it
    else setFlow({ kind: 'key', provider: it.provider });
  };

  return <article ref={el => { page = el; }} class="detail" data-ui="detail" tabindex={-1} aria-label="Access">
    <DetailHead crumb="system · access" title="Accounts & keys"
      state={<Show when={status.data} fallback={<span class="muted">Reading…</span>}>{s =>
        <span class="muted">{s().counts.works} work · <span class={s().counts.needYou ? 't-attention' : undefined}>{s().counts.needYou} need you</span> · {s().counts.notAdded} not added</span>}</Show>}
      actions={<>
        <Button label="Add access" icon="plus" kind="primary" onClick={() => setFlow({ kind: 'key' })} />
        <Button label="Check all" icon="rotate-cw" disabledReason={checking() ? 'Checking' : undefined} onClick={() => void checkAll()} />
      </>} />
    <Show when={err()}>{e => <ErrorBanner text={e()} />}</Show>
    <Show when={status.error && !status.data}><ErrorBanner text={status.error ?? ''} onRetry={status.reload} /></Show>
    <Show when={status.data?.managesMachines}>
      <MachineAccess grants={status.data?.machineGrants ?? []} onChange={status.reload} />
    </Show>
    <Show when={flow()}>{f => <Switch>
      <Match when={f().kind === 'key' && f() as Flow & { kind: 'key' }} keyed>{keyFlow =>
        <KeyFlow flow={keyFlow} onChanged={status.reload} onDone={() => {
          setFlow(null);
          status.reload();
          focusOnMount(keyFlow.trigger ?? null);
        }} />}
      </Match>
      <Match when={f().kind === 'login' && f() as Flow & { kind: 'login' }} keyed>{loginFlow =>
        <LoginFlow flow={loginFlow} onDone={() => {
          setFlow(null);
          stopRestore?.();
          void status.refresh().catch(() => {}).then(() => {
            const pane = page?.closest<HTMLElement>('.work-route');
            if (pane?.isConnected && loginFlow.returnTo && !flow() && document.activeElement === document.body) {
              stopRestore = restorePane(pane, loginFlow.returnTo);
            }
          });
        }} />}
      </Match>
      <Match when={f().kind === 'limit'}><LimitFlow flow={f() as Flow & { kind: 'limit' }} onDone={() => { setFlow(null); status.reload(); }} /></Match>
    </Switch>}</Show>
    <Show when={status.data} fallback={<Skeleton rows={8} />}>
      <For each={GROUPS}>{g => {
        const rows = createMemo(() => items().filter(i => i.group === g.id));
        return <Show when={rows().length}>
          <DetailSection title={g.label}>
            <DataTable label={g.label} cls="access-table" head={<tr>
              <th>Account · kind</th><th>State</th><th>Limit · credits</th><th>Where · used by</th><th>Last check</th><th>Next step</th>
            </tr>}>
              <For each={rows()}>{it => <TableRow onOpen={() => open(it)}>
                <td><div data-tip={it.note}>{it.name}</div>
                  <div class="muted">{it.kind}{it.keys != null && it.keys > 0 ? ` · ${it.keys} key${it.keys > 1 ? 's' : ''}` : ''}</div></td>
                <td><StateBadge family="access" state={it.state} /><Show when={it.state !== 'not-added' && it.state !== 'works'}><div class="muted">{it.stateText}</div></Show></td>
                <td class="muted">{it.limit?.text ?? '—'}</td>
                <td class="muted" data-tip={it.usedBy?.join(', ')}>{[it.where, it.usedBy?.length ? `${it.usedBy.length} profile${it.usedBy.length > 1 ? 's' : ''}` : ''].filter(Boolean).join(' · ') || '—'}</td>
                <td><Show when={it.lastCheck} fallback={<span class="muted">—</span>}>{c =>
                  <span class={c().ok ? 'muted' : 't-danger'} data-tip={c().text}><AgeChip t={c().at} /></span>}</Show></td>
                <td onClick={e => e.stopPropagation()}>
                  <Show when={it.next} fallback={<Show when={it.state !== 'not-added'}>
                    <Button label={checking() === it.id ? 'Checking' : 'Check'} returnKey={it.id} kind="quiet" disabledReason={checking() ? 'Checking' : undefined} onClick={() => check(it)} />
                  </Show>}>{n =>
                    <Button label={n().label} returnKey={it.id} kind={needsYou(it.state) ? 'primary' : 'quiet'} disabledReason={checking() === it.id ? 'Checking' : undefined} onClick={e => next(it, e)} />}
                  </Show>
                  <Show when={it.group === 'subscription' && it.hosts?.length && it.next?.action !== 'login' &&
                    (me.data?.owner || !!me.data?.email && me.data.email === it.holder)}>
                    <Button label="Sign in on a host" returnKey={`sign-in:${it.id}`} kind="quiet" onClick={e => signIn(it, e)} />
                  </Show>
                  <Show when={it.id.startsWith('connection:')}>
                    <Button label="Limit" icon="gauge" iconOnly kind="quiet" onClick={() => setFlow({ kind: 'limit', item: it })} />
                  </Show>
                </td>
              </TableRow>}</For>
            </DataTable>
          </DetailSection>
        </Show>;
      }}</For>
      {/* Servers (approved 2026-11-26): the project servers Fleet's provisioner reaches (access-grants.tsx). */}
      <AccessServers />
      {/* Local agents (board drafts/local-agents): a person's own harnesses connected to Fleet's connections. */}
      <LocalAgents />
      <DetailSection title="Browser only (links)">
        <span class="muted">Flow · Gemini Notebook · Genie · Gemini in Chrome · Veo 3.1 (blocked: needs a Google Cloud sign-in, not a key).</span>
      </DetailSection>
      <Show when={!items().length}><Empty text="Fleet has no accounts or keys yet." /></Show>
    </Show>
  </article>;
}

/** Add an API key: provider, where the key comes from, paste once, Fleet checks at once and explains a failure. */
function KeyFlow(props: { flow: Flow & { kind: 'key' }; onDone: () => void; onChanged: () => void }) {
  const target = props.flow.target;
  const [provider, setProvider] = createSignal(props.flow.provider ?? 'anthropic');
  const [name, setName] = createSignal('');
  const [guide, setGuide] = createSignal<Pick<Ops['access_onboard']['reply'], 'connection' | 'guide' | 'steps'> | null>(
    target ? { connection: target.name, guide: target.guide, steps: [] } : null,
  );
  const [value, setValue] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [err, setErr] = createSignal('');
  // added: the connection's last check time before the add (0: none). The server checks every added key at once
  // (connections_key_add, by any path) and its change rereads access_status (the read the list shares); the first
  // check after that is this key's result. late: none came within 30 s; the item shows as it is, with its Check button.
  const [added, setAdded] = createSignal<number | null>(null);
  const [late, setLate] = createSignal(false);
  const live = useOp('access_status', {});
  const item = () => live.data?.items.find(i => i.id === `connection:${guide()?.connection}`) ?? null;
  const result = createMemo(() => {
    const before = added(), it = item();
    return before !== null && it && (late() || (it.lastCheck && it.lastCheck.at > before)) ? it : null;
  });
  let timer = 0;
  let closed = false;
  onCleanup(() => { closed = true; clearTimeout(timer); });
  const prepare = () => {
    setBusy(true); setErr('');
    void op('access_onboard', { kind: 'key', provider: provider(), ...(name().trim() ? { connection: name().trim() } : {}) })
      .then(r => { setBusy(false); setGuide(r); if (r.created) props.onChanged(); }, e => { setBusy(false); setErr(String(e.message ?? e)); });
  };
  const add = () => {
    const g = guide(); const v = value().trim();
    if (!g?.connection || !v) return;
    setBusy(true); setErr('');
    const before = item()?.lastCheck?.at ?? 0;
    // The value goes once to connections_key_add and is dropped here; only its fingerprint comes back.
    void op('connections_key_add', { connection: g.connection, value: v })
      .then(() => {
        if (closed) return;
        setValue(''); setAdded(before); timer = window.setTimeout(() => setLate(true), 30_000);
      }, e => { setBusy(false); setValue(''); setErr(String(e.message ?? e)); });
  };
  return <DetailSection title={target ? `Add an API key · ${target.name}` : 'Add an API key'}>
    <div class="stack sys-form">
      <Show when={!guide()} fallback={<>
        <Show when={guide()!.steps.length}><ol class="access-steps"><For each={guide()!.steps}>{s => <li>{s}</li>}</For></ol></Show>
        <Show when={guide()!.guide?.keyUrl || guide()!.guide?.billingUrl}>
          <div class="res-bar"><Show when={guide()!.guide?.keyUrl}>{u => <Button label="Open the key page" icon="external-link" onClick={() => window.open(u(), '_blank', 'noopener')} />}</Show>
            <Show when={guide()!.guide?.billingUrl}>{u => <Button label="Open billing" icon="external-link" kind="quiet" onClick={() => window.open(u(), '_blank', 'noopener')} />}</Show></div>
        </Show>
        <Show when={guide()!.guide?.note}>{n => <span class="muted">{n()}</span>}</Show>
        <TextField label="Key" type="password" focus value={value()} onChange={setValue} help="Sent once to Fleet's key store, never shown again; Fleet keeps only its fingerprint." />
        <div class="res-bar">
          <Button label="Add and check" kind="primary" disabledReason={busy() ? 'Checking' : !value().trim() ? 'Paste a key' : undefined} onClick={add} />
          <Button label="Cancel" kind="quiet" onClick={props.onDone} />
        </div>
        <span role="status"><Show when={added() !== null && !result()}><span class="t-running">Key added. Waiting for a new check…</span></Show></span>
      </>}>
        <Choice label="Provider" options={PROVIDERS} value={provider()} onChange={setProvider} />
        <TextField label="Connection name" value={name()} onChange={setName} help={`Empty: ${provider()}. A second account of one provider takes its own name (openai-work).`} />
        <div class="res-bar"><Button label="Next" kind="primary" disabledReason={busy() ? 'Preparing' : undefined} onClick={prepare} />
          <Button label="Cancel" kind="quiet" onClick={props.onDone} /></div>
      </Show>
      <Show when={err()}>{e => <ErrorBanner text={e()} />}</Show>
      <Show when={result()}>{r => <>
        <div><StateBadge family="access" state={r().state} /> <span>{r().stateText}{r().lastCheck && !r().lastCheck!.ok ? `: ${r().lastCheck!.text}` : ''}</span></div>
        <Show when={!(r().lastCheck && r().lastCheck!.at > added()!)}><span class="muted">Key added. Fleet has not recorded a new check yet.</span></Show>
        <Show when={r().state !== 'works' && r().guide?.billingUrl}>{u => <Button label="Open billing" icon="external-link" onClick={() => window.open(u(), '_blank', 'noopener')} />}</Show>
        <div class="res-bar"><Button label="Done" kind="primary" onClick={props.onDone} /></div>
      </>}</Show>
    </div>
  </DetailSection>;
}

/** Sign a subscription in on a host: Fleet starts the vendor login there only on Sign in, then shows the link and code
 * the host printed; the owner signs in in the browser and Fleet never sees the password. */
function LoginFlow(props: { flow: Flow & { kind: 'login' }; onDone: () => void }) {
  const it = () => props.flow.item;
  const [host, setHost] = createSignal(props.flow.hostId ?? it().hosts?.[0]?.hostId ?? '');
  const selected = () => it().hosts?.find(h => h.hostId === host());
  const target = () => ({
    accountId: it().id.slice('account:'.length),
    hostId: host(),
    binding: selected()?.binding ?? '',
  });
  const [started, setStarted] = createSignal<number | null>(null);
  const [starting, setStarting] = createSignal(false);
  const [checking, setChecking] = createSignal(false);
  const [err, setErr] = createSignal('');
  const [code, setCode] = createSignal('');
  const [sending, setSending] = createSignal(false);
  const [submitted, setSubmitted] = createSignal(false);
  const [restart, setRestart] = createSignal(false);
  const flowRequest = new AbortController();
  onCleanup(() => flowRequest.abort());
  // Only the active sign-in form rereads Access while the host is working.
  const live = useOp('access_status', () => (started() !== null ? {} : null), { every: 3000 });
  const observed = () => live.data?.items.find(i => i.id === it().id)?.hosts?.find(
    x => x.hostId === host() && x.binding === target().binding,
  )?.login;
  const prompt = createMemo(() => {
    const before = started();
    const current = observed();
    return before !== null && current && current.startedAt > before ? current : null;
  });
  const needsCode = () => prompt()?.needsCode ?? /paste code here/i.test(prompt()?.text ?? '');
  const start = async () => {
    const where = target();
    const before = observed() ?? selected()?.login;
    setErr('');
    setCode('');
    setSubmitted(false);
    setRestart(false);
    setStarting(true);
    try {
      await op('access_onboard', { kind: 'login', ...where, start: true }, { signal: flowRequest.signal });
      setStarted(before?.startedAt ?? 0);
    } catch (e) {
      setErr(e instanceof OpError ? e.message : 'Could not start sign-in.');
    } finally {
      setStarting(false);
    }
  };
  const submit = async () => {
    const current = prompt();
    const value = code().trim();
    if (!current || current.state !== 'waiting' || !value || sending() || submitted() || restart()) return;
    setCode('');
    setErr('');
    setSending(true);
    try {
      await op('access_onboard', { kind: 'login', ...target(), startedAt: current.startedAt, code: value }, { signal: flowRequest.signal });
      setSubmitted(true);
    } catch (e) {
      if (e instanceof OpError && e.status === 409) {
        setRestart(true);
        setErr('This login is no longer waiting for a code. Start sign-in again if needed.');
      } else {
        setErr('Fleet could not confirm the code submission. Check the sign-in status before trying again.');
      }
    } finally {
      setSending(false);
    }
  };
  const recheck = async () => {
    setChecking(true);
    setErr('');
    try {
      await op('access_check', { id: it().id }, { signal: flowRequest.signal });
      props.onDone();
    } catch (e) {
      setErr(e instanceof OpError ? e.message : 'Could not check the account.');
    } finally {
      setChecking(false);
    }
  };
  let checked: number | undefined;
  let displayed: number | undefined;
  createEffect(prompt, current => {
    if (current && displayed !== current.startedAt) {
      displayed = current.startedAt;
      setCode('');
      setSubmitted(false);
    }
    if (current?.state === 'signed-in' && checked !== current.startedAt) {
      checked = current.startedAt;
      void recheck();
    }
  });
  return <DetailSection title={`Sign in ${it().name}`}>
    <div class="stack sys-form">
      <Show when={started() === null}>
        <Show when={(it().hosts ?? []).length} fallback={<span class="muted">No host has a login place for this account yet. Add the account on a host first (System › Hosts).</span>}>
          <Choice label="Host" options={(it().hosts ?? []).map(h => ({ id: h.hostId, label: h.hostId }))} value={host()} onChange={v => { if (!starting()) setHost(v); }} />
        </Show>
        <span class="muted">Sign in as {it().name} on the provider’s page. Enter your password there.</span>
      </Show>
      <Show when={err()}>{e => <ErrorBanner text={e()} />}</Show>
      <Show when={started() !== null} fallback={<div class="res-bar">
        <Button label={`Sign in on ${host() || 'host'}`} kind="primary" busy={starting()} disabledReason={target().binding ? undefined : 'Pick a host with a binding'} onClick={() => void start()} />
        <Button label="Cancel" kind="quiet" onClick={props.onDone} /></div>}>
        <Show when={prompt()} fallback={<span class="t-running" role="status">Waiting for the host…</span>}>{p => <Switch>
          <Match when={p().state === 'waiting'}>
            <Show when={p().url}>{u => <KvRow icon="external-link" label="Open" value={<a href={u()} target="_blank" rel="noopener noreferrer">Provider sign-in</a>} />}</Show>
            <Show when={needsCode()} fallback={
              <Show when={p().code}>{c => <KvRow icon="shield" label="Device code" value={<code>{c()}</code>} meta={<Button label="Copy" icon="copy" iconOnly kind="quiet" onClick={() => copyText(c())} />} />}</Show>
            }>
              <Show when={!restart() && !submitted()} fallback={<Show when={submitted()}><span class="t-running" role="status">Waiting for the host to finish sign-in…</span></Show>}>
                <InlineForm cls="stack" postAction="/api/ops/access_onboard" label="Submit authorization code"
                  onSubmit={event => { event.preventDefault(); void submit(); }}>
                  <TextField name="code" label="Authorization code" type="password" value={code()} onChange={setCode} disabledReason={sending() ? 'Sending code' : undefined} />
                  <div class="res-bar">
                    <Button type="submit" label="Submit code" kind="primary" busy={sending()} disabledReason={code().trim() || sending() ? undefined : 'Paste the authorization code'} />
                  </div>
                </InlineForm>
              </Show>
            </Show>
            <span class="muted">The host waits up to 15 minutes for you to finish.</span>
          </Match>
          <Match when={p().state === 'signed-in'}><span class="t-success" role="status">{checking() ? 'Signed in. Checking the account…' : 'Signed in.'}</span></Match>
          <Match when={p().state === 'failed'}><ErrorBanner text={p().text ?? 'The host could not complete sign-in.'} /></Match>
        </Switch>}</Show>
        <div class="res-bar">
          <Show when={prompt()?.state === 'waiting' && !needsCode()}><Button label="Check" busy={checking()} onClick={() => void recheck()} /></Show>
          <Show when={restart() || prompt()?.state === 'failed'}><Button label="Start sign-in again" busy={starting()} onClick={() => void start()} /></Show>
          <Show when={prompt()?.state === 'signed-in' && !checking() && err()}><Button label="Retry check" onClick={() => void recheck()} /></Show>
          <Button label="Close" kind="quiet" onClick={props.onDone} />
        </div>
      </Show>
    </div>
  </DetailSection>;
}

/** The monthly limit Fleet counts a connection's spend against (a warn budget). */
function LimitFlow(props: { flow: Flow & { kind: 'limit' }; onDone: () => void }) {
  const it = () => props.flow.item;
  const [amount, setAmount] = createSignal(String(it().limit?.budget?.limit ?? ''));
  const [unit, setUnit] = createSignal(it().limit?.budget?.unit ?? 'calls');
  const [err, setErr] = createSignal('');
  const save = () => {
    const n = Number(amount());
    if (!(n > 0)) return;
    void op('access_onboard', { kind: 'limit', connection: it().name, limit: { amount: n, unit: unit(), period: 'month' } })
      .then(props.onDone, e => setErr(String(e.message ?? e)));
  };
  return <DetailSection title={`Monthly limit · ${it().name}`}>
    <div class="stack sys-form">
      <span class="muted">Where the provider does not report credits for a key, Fleet counts this connection's calls against your limit and warns when it is reached.</span>
      <TextField label="Amount per month" type="number" value={amount()} onChange={setAmount} />
      <Choice label="Unit" options={[{ id: 'calls', label: 'calls' }, { id: 'tokens', label: 'tokens' }, { id: 'credits', label: 'credits' }]} value={unit()} onChange={setUnit} />
      <Show when={err()}>{e => <ErrorBanner text={e()} />}</Show>
      <div class="res-bar"><Button label="Save" kind="primary" disabledReason={Number(amount()) > 0 ? undefined : 'Enter an amount'} onClick={save} />
        <Button label="Cancel" kind="quiet" onClick={props.onDone} /></div>
    </div>
  </DetailSection>;
}
