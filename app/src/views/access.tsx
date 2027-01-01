import { createEffect, createMemo, createSignal, For, Match, onCleanup, onSettled, Show, Switch } from 'solid-js';
import {
  AccessLedger, AccessRunCapabilities, AccessSubscriptionsByHost, Button, Choice, DetailHead, DetailSection, ErrorBanner, ExternalAgents, InlineForm, KvRow, Skeleton, StateBadge, TextField,
  copyText, focusOnMount,
  type AccessHostRuntime, type AccessSelection,
} from '../../../packages/ui/src/index.ts';
import { op, OpError, type Ops } from '../api.ts';
import { capturePane, restorePane, type PaneSnapshot } from '../route-return.ts';
import { useSearch } from '../router.ts';
import { useOp } from '../store.ts';
import { useHostName } from '../host-names.ts';
import { AccessServers, useAccessGrants } from './access-grants.tsx';
import { MachineAccess } from './machine-access.tsx';
import { LocalAgentRefresh, LocalAgents, useLocalAgents } from './local-agents.tsx';

type Status = Ops['access_status']['reply'];
type Item = Status['items'][number];
type AccessHost = NonNullable<Item['hosts']>[number];

const PROVIDERS = [
  { id: 'anthropic', label: 'Anthropic' }, { id: 'openai', label: 'OpenAI' }, { id: 'google-ai', label: 'Google AI' },
  { id: 'tavily', label: 'Tavily' }, { id: 'meshy', label: 'Meshy' }, { id: 'tripo', label: 'Tripo' },
];

type ReturnTarget = { opener: HTMLElement; snapshot?: PaneSnapshot; fallback?: string };
type Flow =
  | { kind: 'key'; provider?: string; row?: string; target?: Item; returnTo?: ReturnTarget }
  | { kind: 'login'; item: Item; host: AccessHost; source: 'needs' | 'row'; returnTo: ReturnTarget }
  | { kind: 'limit'; item: Item; returnTo: ReturnTarget };

export function Access(props: { onOpen: (path: string, opener?: HTMLElement) => void }) {
  const status = useOp('access_status', {}, { quiet: 5000 });
  const hosts = useOp('hosts_list', {}, { every: 15_000, quiet: 5000 });
  const me = useOp('me', {});
  const local = useLocalAgents();
  // Reread on changes and at least every minute: a new failed call must replace an old success.
  const external = useOp('agent_connections_list', { includeTools: true }, { every: 60_000, quiet: 5000 });
  const [refreshReturn, setRefreshReturn] = createSignal<ReturnTarget>();
  // The Servers group's read starts with access_status, not after it: the group renders below the others, but its read
  // is the same doc and is already on its way (or answered) when the group mounts.
  useAccessGrants(() => undefined);
  const hostRuntimes = createMemo<AccessHostRuntime[]>(() => {
    const reply = hosts.data;
    if (!reply || hosts.error) return [];
    const now = reply.serverNow;
    const stale = reply.staleAfterMs;
    return reply.hosts
      .filter(h => !h.removedAt)
      .map(h => {
        const online = h.lastSeenAt != null && (now - h.lastSeenAt) < stale;
        const proof = h.sandboxWriteProof as { state?: AccessHostRuntime['sandboxWrite']; detail?: string } | undefined;
        const withoutBrowser = (h.readiness ?? []).filter(e => e.check === 'browser-grant' && e.state === 'failed').map(e => e.project);
        const browserProblem = h.problems.find(p => p.kind === 'browser-production-unready');
        return {
          id: h.id,
          name: h.name,
          online,
          executes: h.executes !== false,
          sandboxWrite: proof?.state,
          sandboxReason: proof?.state === 'passed' ? undefined : proof?.detail,
          hasSandboxWriteCapability: h.capabilities.includes('antigravity-sandbox-write-v1'),
          browserAvailable: h.capabilities.includes('tool:browser') && h.capabilities.includes('agent-site-access-v1'),
          browserUnready: !!browserProblem,
          browserNote: online ? [browserProblem?.detail,
            withoutBrowser.length ? `not granted to ${withoutBrowser.join(', ')}` : undefined,
          ].filter(Boolean).join(' · ') || undefined : undefined,
        };
      });
  });
  const search = useSearch();
  const [selected, setSelected] = createSignal<AccessSelection>();
  createEffect(search, query => {
    const params = new URLSearchParams(query);
    const id = params.get('item');
    if (id) setSelected({ id, hostId: params.get('host') ?? undefined });
  });
  const [flow, setFlow] = createSignal<Flow | null>(null);
  const [checking, setChecking] = createSignal<string | null>(null);
  const [err, setErr] = createSignal('');
  const [hostErr, setHostErr] = createSignal<{ key: string; text: string }>();
  let page: HTMLElement | undefined;
  let stopRestore: (() => void) | undefined;
  onCleanup(() => stopRestore?.());
  const items = createMemo(() => status.data?.items ?? []);
  const canSignIn = (item: Item) => !!(me.data?.owner || me.data?.email && me.data.email === item.holder);
  const activeLogin = createMemo(() => {
    const current = flow();
    if (current?.kind !== 'login') return;
    const item = items().find(item => item.id === current.item.id);
    if (item && canSignIn(item) && item.hosts?.some(host => host.hostId === current.host.hostId && host.binding === current.host.binding))
      return current;
  });
  const bindingKey = (it: Item, hostId: string) => `${it.id}:host:${hostId}`;
  const byKey = (key: string) => page?.querySelector<HTMLElement>(`[data-return-key="${CSS.escape(key)}"]`);
  const remember = (event: MouseEvent, fallback?: string): ReturnTarget => {
    const opener = event.currentTarget as HTMLElement;
    return { opener, snapshot: capturePane(opener), fallback };
  };
  const restore = (target?: ReturnTarget) => {
    stopRestore?.();
    if (!target) return;
    requestAnimationFrame(() => {
      const pane = page?.closest<HTMLElement>('.work-route');
      if (!pane?.isConnected || pane.inert) return;
      if (target.opener.isConnected && target.snapshot) {
        stopRestore = restorePane(pane, target.snapshot, target.opener);
      } else {
        const fallback = (target.fallback && byKey(target.fallback)) || byKey('add-access');
        fallback?.focus();
        fallback?.scrollIntoView({ block: 'nearest' });
      }
    });
  };
  const closeFlow = (current: Flow) => {
    setFlow(null);
    restore(current.returnTo);
    status.reload();
  };
  const check = (it: Item, hostId?: string) => {
    if (checking()) return;
    const key = hostId ? bindingKey(it, hostId) : it.id;
    setChecking(key);
    setErr('');
    setHostErr(undefined);
    void op('access_check', { id: it.id, hostId }).then(() => {
      setChecking(null);
      status.reload();
    }, e => {
      setChecking(null);
      const text = String(e.message ?? e);
      if (hostId) setHostErr({ key, text });
      else setErr(text);
    });
  };
  const checkAll = async () => {
    if (checking()) return;
    setErr('');
    for (const it of items()) {
      if (it.state === 'not-added' || it.state === 'needs-key' || it.guide?.checkUnavailable) continue;
      setChecking(it.id);
      try { await op('access_check', { id: it.id }); } catch (e) { setErr(`${it.name}: ${String((e as Error).message ?? e)}`); }
    }
    setChecking(null); status.reload();
  };
  const next = (it: Item, event: MouseEvent) => {
    const n = it.next;
    if (!n) return;
    const returnTo = remember(event, `access:${it.id}`);
    switch (n.action) {
      case 'add-key': case 'add-connection': return setFlow({
        kind: 'key', row: it.id, provider: it.provider, target: it.id.startsWith('connection:') ? it : undefined, returnTo,
      });
      case 'billing': return n.url ? void window.open(n.url, '_blank', 'noopener') : undefined;
      case 'limit': return setFlow({ kind: 'limit', item: it, returnTo });
      default: return check(it);
    }
  };
  const signIn = (it: Item, host: AccessHost, event: MouseEvent, source: 'needs' | 'row') => {
    if (!canSignIn(it)) return;
    stopRestore?.();
    const returnTo = remember(event, `host:${it.id}:${host.hostId}`);
    if (source === 'row') setSelected({ id: it.id, hostId: host.hostId });
    setFlow({ kind: 'login', item: it, host, source, returnTo });
  };
  const loginInNeeds = () => {
    const f = activeLogin();
    return f?.source === 'needs' ? f : undefined;
  };
  const open = (it: Item, opener?: HTMLElement) => {
    const [kind, id] = [it.id.slice(0, it.id.indexOf(':')), it.id.slice(it.id.indexOf(':') + 1)];
    if (kind === 'account') props.onOpen(`/hosts/limits/${encodeURIComponent(id)}`, opener);
    else if (kind === 'connection') props.onOpen(`/keys/${encodeURIComponent(id)}`, opener);
  };

  const inlineFlow = (row?: string) => <Switch>
    <Match when={(() => { const f = flow(); return f?.kind === 'key' && f.row === row && f; })()} keyed>{keyFlow =>
      <KeyFlow flow={keyFlow} onChanged={status.reload} onDone={() => closeFlow(keyFlow)} />}
    </Match>
    <Match when={(() => { const f = flow(); return f?.kind === 'limit' && f.item.id === row && f; })()} keyed>{limit =>
      <LimitFlow flow={limit} onDone={() => closeFlow(limit)} />}
    </Match>
  </Switch>;
  const startIntervention = (it: Item, event: MouseEvent) => {
    setSelected({ id: it.id });
    if (it.next?.action === 'add-key') {
      next(it, event);
    } else {
      setFlow(null);
      requestAnimationFrame(() => (byKey(`action:${it.id}`) ?? byKey(`access:${it.id}`))?.focus());
    }
  };
  const countText = createMemo(() => {
    const counts = status.data?.counts;
    return counts && [counts.works && `${counts.works} work`, counts.notAdded && `${counts.notAdded} not added`].filter(Boolean).join(' · ');
  });
  const readError = createMemo(() => {
    const statusErr = status.error && !status.data ? status.error : '';
    const hostsErr = hosts.error ?? '';
    if (!statusErr && !hostsErr) return null;
    const text = statusErr && hostsErr && statusErr !== hostsErr
      ? `${statusErr} · ${hostsErr}`
      : (statusErr || hostsErr);
    return {
      text,
      retry: () => {
        if (statusErr) status.reload();
        if (hostsErr) hosts.reload();
      },
    };
  });

  return <article ref={el => { page = el; }} class="detail access-ledger-page" data-ui="detail" tabindex={-1} aria-label="Access">
    <DetailHead title="Access"
      state={<Show when={status.data} fallback={<Show when={!status.error}><span class="muted">Reading…</span></Show>}>
        <Show when={countText()}>{counts => <span class="muted">{counts()}</span>}</Show>
      </Show>}
      actions={<>
        <Button label="Add access" icon="plus" returnKey="add-access" onClick={event => setFlow({ kind: 'key', returnTo: remember(event) })} />
        <Button label="Check all" icon="rotate-cw" iconOnly disabledReason={checking() ? 'Checking' : undefined} onClick={() => void checkAll()} />
      </>} />
    <Show when={err()}>{e => <ErrorBanner text={e()} />}</Show>
    <Show when={readError()}>{e => <ErrorBanner text={e().text} onRetry={e().retry} />}</Show>
    {inlineFlow()}
    {/* An empty list is left out of the reply. */}
    <ExternalAgents agents={external.data ? external.data.externalAgents ?? [] : undefined} error={external.error ?? undefined} onRetry={external.reload} />
    <Show when={status.data} fallback={<Show when={!status.error}><Skeleton rows={8} /></Show>}>
      <AccessLedger items={items()} hosts={hostRuntimes()} excludeSubscriptions
        selection={selected()} setSelection={value => { setFlow(null); setSelected(value); }}
        canSignIn={canSignIn} checking={checking()}
        activeLogin={(() => {
          const f = activeLogin();
          return f && { id: f.item.id, hostId: f.host.hostId, source: f.source };
        })()} hostError={hostErr()}
        check={(item, host) => check(item, host?.hostId)} signIn={signIn} intervene={startIntervention}
        refresh={{
          count: local.drift().length, newest: local.newestDrift(), busy: !!local.busy(),
          run: event => { setRefreshReturn(remember(event)); void local.refreshDrift(); },
        }}
        refreshPanel={<LocalAgentRefresh model={local} onClose={() => { local.closeRefresh(); restore(refreshReturn()); }} />}
        beforeLedger={<>
          <AccessSubscriptionsByHost items={items()} hosts={hostRuntimes()}
            selection={selected()} setSelection={value => { setFlow(null); setSelected(value); }}
            canSignIn={canSignIn} checking={checking()}
            activeLogin={(() => {
              const f = activeLogin();
              return f && { id: f.item.id, hostId: f.host.hostId, source: f.source };
            })()} hostError={hostErr()}
            check={(item, host) => check(item, host?.hostId)} signIn={signIn}
            openSettings={(item, event) => open(item, event.currentTarget as HTMLElement)}
            loginPanel={(itemId, hostId) => <Show when={(() => {
              const f = activeLogin();
              return f?.source === 'row' && f.item.id === itemId && f.host.hostId === hostId && f;
            })()} keyed>{f => <LoginFlow accountId={f.item.id.slice('account:'.length)} accountName={f.item.name} host={f.host} source={f.source} onDone={() => closeFlow(f)} />}</Show>} />
          <LocalAgents model={local} />
          <AccessRunCapabilities hosts={hostRuntimes()} hostError={hosts.error ?? undefined} />
        </>}
        action={(item, action, event) => {
          switch (action) {
            case 'next': return next(item, event);
            case 'open': return open(item, event.currentTarget as HTMLElement);
            case 'limit': return setFlow({ kind: 'limit', item, returnTo: remember(event, `access:${item.id}`) });
          }
        }}
        needsLoginPanel={<Show when={loginInNeeds()} keyed>{f => <LoginFlow accountId={f.item.id.slice('account:'.length)} accountName={f.item.name} host={f.host} source={f.source} onDone={() => closeFlow(f)} />}</Show>}
        inlinePanel={inlineFlow} />
      <Show when={status.data?.managesMachines}>
        <MachineAccess grants={status.data?.machineGrants ?? []} onChange={status.reload} />
      </Show>
      <AccessServers />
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
  const live = useOp('access_status', {}, { quiet: 5000 });
  const item = () => live.data?.items.find(i => i.id === `connection:${guide()?.connection}`) ?? null;
  const healthAt = () => item()?.lastCheck?.healthAt ?? item()?.lastCheck?.at ?? 0;
  const result = createMemo(() => {
    const before = added(), it = item();
    return before !== null && it && (late() || healthAt() > before) ? it : null;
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
    const before = healthAt();
    // The value goes once to connections_key_add and is dropped here; only its fingerprint comes back.
    void op('connections_key_add', { connection: g.connection, value: v })
      .then(() => {
        if (closed) return;
        setValue('');
        if (g.guide?.checkUnavailable) {
          props.onChanged(); props.onDone();
          return;
        }
        setAdded(before); timer = window.setTimeout(() => setLate(true), 30_000);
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
          <Button label={guide()?.guide?.checkUnavailable ? 'Add key' : 'Add and check'} kind="primary"
            disabledReason={busy() ? 'Saving' : !value().trim() ? 'Paste a key' : undefined} onClick={add} />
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
        <div><StateBadge family="access" state={r().state} /> <span>{r().stateText}</span></div>
        <Show when={r().lastCheck?.callerRejection}>{text => <span class="muted">{text()}</span>}</Show>
        <Show when={healthAt() <= added()!}><span class="muted">Key added. Fleet has not recorded a new check yet.</span></Show>
        <Show when={r().state !== 'works' && r().guide?.billingUrl}>{u => <Button label="Open billing" icon="external-link" onClick={() => window.open(u(), '_blank', 'noopener')} />}</Show>
        <div class="res-bar"><Button label="Done" kind="primary" onClick={props.onDone} /></div>
      </>}</Show>
    </div>
  </DetailSection>;
}

/** Sign a subscription in on a host: Fleet starts the vendor login there only on Sign in, then shows the link and code
 * the host printed; the owner signs in in the browser and Fleet never sees the password. */
export function LoginFlow(props: {
  accountId: string; accountName: string; host: Pick<AccessHost, 'hostId' | 'login'> & { binding?: string };
  source: 'needs' | 'row' | 'account'; prepare?: boolean; onDone: () => void;
}) {
  const { host } = props;
  const hostName = useHostName();
  const [binding, setBinding] = createSignal(host.binding);
  const [executionId, setExecutionId] = createSignal<string>();
  const target = () => ({ accountId: props.accountId, hostId: host.hostId, binding: binding() });
  let panel!: HTMLDivElement;
  const closeKey = 'close-host-sign-in';
  const [started, setStarted] = createSignal<number | null>(null);
  const [starting, setStarting] = createSignal(false);
  const [err, setErr] = createSignal('');
  const [code, setCode] = createSignal('');
  const [sending, setSending] = createSignal(false);
  const [submitted, setSubmitted] = createSignal(false);
  const [restartAt, setRestartAt] = createSignal<number>();
  const restart = () => restartAt() !== undefined;
  const flowRequest = new AbortController();
  onCleanup(() => flowRequest.abort());
  // Only the active sign-in form rereads Access while the host is working.
  const live = useOp('access_status', () => (started() !== null ? {} : null), { every: 3000 });
  const observedHost = () => live.data?.items.find(i => i.id === `account:${props.accountId}`)?.hosts?.find(
    x => x.hostId === host.hostId && x.binding === binding(),
  );
  const prompt = createMemo(() => {
    const before = started();
    const current = observedHost()?.login ?? host.login;
    return before !== null && current && current.startedAt > before ? current : null;
  });
  const job = useOp('execution_status', () => executionId() && !prompt() ? { executionId: executionId()! } : null, { every: 3000 });
  const startFailed = () => !prompt() && !!job.data && job.data.executionId === executionId() && (
    job.data.state === 'failed' || job.data.state === 'cancelled' || job.data.observation === 'unconfirmed'
  );
  const needsCode = () => prompt()?.needsCode ?? /paste code here/i.test(prompt()?.text ?? '');
  const start = async () => {
    const before = observedHost()?.login ?? host.login;
    const replaces = props.source === 'account' ? restartAt() : undefined;
    setErr('');
    setCode('');
    setSubmitted(false);
    setStarting(true);
    setStarted(null);
    setExecutionId(undefined);
    try {
      const reply = await op('access_onboard', { kind: 'login', ...target(), binding: host.binding, start: true, startedAt: replaces }, { signal: flowRequest.signal });
      if (reply.binding) setBinding(reply.binding);
      setExecutionId(reply.executionId);
      setStarted(props.source === 'account' ? reply.afterStartedAt ?? 0 : before?.startedAt ?? 0);
    } catch (e) {
      if (e instanceof OpError && e.reason === 'login-code-in-progress') {
        setRestartAt(undefined);
        setSubmitted(true);
        setStarted(0);
      } else {
        setErr(props.prepare ? `Fleet couldn’t prepare sign-in on ${hostName(host.hostId)}.`
          : e instanceof OpError ? e.message : 'Could not start sign-in.');
      }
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
      if (e instanceof OpError && e.reason === 'login-code-in-progress') {
        setSubmitted(true);
      } else if (e instanceof OpError && e.status === 409) {
        setRestartAt(current.startedAt);
        setErr('This login is no longer waiting for a code. Start sign-in again if needed.');
      } else {
        setErr('Fleet could not confirm the code submission. Check the sign-in status before trying again.');
      }
    } finally {
      setSending(false);
    }
  };
  const closeButton = () => panel.querySelector<HTMLElement>(`[data-return-key="${closeKey}"]`);
  onSettled(() => {
    panel.scrollIntoView({ block: props.source === 'needs' ? 'nearest' : 'center', behavior: 'instant' });
    closeButton()?.focus({ preventScroll: true });
    if (host.login?.state === 'waiting') {
      setStarted(Math.max(0, host.login.startedAt - 1));
    } else {
      void start();
    }
  });
  createEffect(prompt, current => {
    if (current && current.startedAt !== restartAt()) setRestartAt(undefined);
    if (current?.state !== 'waiting') return;
    requestAnimationFrame(() => {
      if (!panel.isConnected) return;
      const active = document.activeElement;
      if (active !== closeButton() && !(props.source === 'account' && active === document.body)) return;
      const target = panel.querySelector('a') ?? panel.querySelector('input');
      if (props.source === 'needs') {
        focusOnMount(target);
      } else {
        panel.scrollIntoView({ block: 'center', behavior: 'instant' });
        target?.focus({ preventScroll: true });
      }
    });
  });
  return <div class="access-host-login" ref={panel}>
    <DetailSection title={`Sign in · ${props.accountName} · ${hostName(host.hostId)}`}>
      <div class="stack sys-form">
        <Show when={err() || (startFailed() && (props.prepare ? `Fleet couldn’t prepare sign-in on ${hostName(host.hostId)}.` : 'Could not start sign-in.'))}>{e => <ErrorBanner text={e()} />}</Show>
        <Show when={starting() || (started() !== null && !startFailed())}>
          <Show when={prompt()} fallback={<span class="t-running" role="status">{props.prepare ? `Preparing sign-in on ${hostName(host.hostId)}…` : `Waiting for ${hostName(host.hostId)}…`}</span>}>{p => <Switch>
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
            <Match when={p().state === 'signed-in'}>
              <span role="status" class={observedHost()?.readiness === 'ready' ? 't-success' : 'muted'}>
                {observedHost()?.readiness === 'ready' ? 'Signed in and verified.' : observedHost()?.stateText ?? 'Sign-in finished. Check the account to verify it.'}
              </span>
            </Match>
            <Match when={p().state === 'failed'}><ErrorBanner text={p().text ?? 'The host could not complete sign-in.'} /></Match>
          </Switch>}</Show>
        </Show>
        <div class="res-bar">
          <Show when={!starting() && (started() === null || startFailed() || restart() || prompt()?.state === 'failed')}>
            <Button label="Start sign-in again"
              onClick={() => {
                void start();
                if (props.source === 'account') closeButton()?.focus({ preventScroll: true });
              }} />
          </Show>
          <Button label="Close" returnKey={closeKey} kind="quiet" onClick={props.onDone} />
        </div>
      </div>
    </DetailSection>
  </div>;
}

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
