// Local agents on System › Access (docs/designs/fleet-connections.md#13-local-agents; board screens/local-agents.bl):
// a person's own Claude Code, Codex and Antigravity on a Fleet host, connected by choice. The report reads
// local_agents: one row per machine and harness with its state, connections and last call; a row opens the
// connections with their last success and failure, Refresh and Disconnect. Connect picks a machine and harnesses and
// shows one command per harness (local_agent_connect); a new token's value is inside its command, shown once.
import { createMemo, createSignal, For, Show } from 'solid-js';
import { glossary, AgeChip, Button, Choice, CopyButton, DataTable, DetailSection, ErrorBanner, KvRow, TableRow, focusOnMount, harnesses } from '../../../packages/ui/src/index.ts';
import { op, type Ops } from '../api.ts';
import { useOp } from '../store.ts';

type Agent = Ops['local_agents']['reply']['agents'][number];
type Connected = Ops['local_agent_connect']['reply'];

// The harnesses a local agent can be: those of the vocabulary with a command-line agent (not a bound ACP agent).
const HARNESSES = Object.keys(harnesses).filter(id => id !== 'acp');
const HARNESS = (id: string) => harnesses[id]?.label ?? id;
const canConnect = (a: Agent) => a.otherHolder === undefined;

/** The row's sentence: what works, what to do. */
function sentence(a: Agent): string {
  switch (a.state) {
    case 'refresh': return canConnect(a)
      ? `${a.missing.join(', ')} ${a.missing.length === 1 ? 'is' : 'are'} new for you: refresh, then run the command`
      : `Missing from this token: ${a.missing.join(', ')}`;
    case 'unused': return canConnect(a)
      ? 'Connected; no call yet. Run the command on the machine, or start a new session in the agent app'
      : 'Connected; no call yet';
    case 'disconnected': return 'Disconnected: its token is revoked';
    default: {
      const failed = a.connections.filter(c => c.failAt && (!c.okAt || c.failAt > c.okAt)).length;
      const answered = a.connections.filter(c => c.okAt).length;
      return failed ? `${failed} of ${a.connections.length} failed last time` : `${answered} of ${a.connections.length} connections answered`;
    }
  }
}

export function useLocalAgents() {
  const read = useOp('local_agents', {});
  const [err, setErr] = createSignal('');
  const [busy, setBusy] = createSignal('');
  const [commands, setCommands] = createSignal<Connected[]>([]);
  const [refresh, setRefresh] = createSignal<{ commands: Connected[]; errors: string[] }>();
  const agents = createMemo(() => read.data?.agents ?? []);
  const drift = createMemo(() => agents().filter(a => a.state === 'refresh' && canConnect(a)));
  const newestDrift = createMemo(() => Math.max(0, ...drift().map(a => a.lastOkAt ?? a.connectedAt ?? 0)) || undefined);
  const connect = (machine: string, harness: string, reissue = false) => {
    if (busy()) return Promise.resolve();
    setBusy(machine + harness); setErr('');
    return op('local_agent_connect', { machine, harness, ...(reissue ? { reissue } : {}) }).then(r => {
      setBusy(''); read.reload();
      setCommands(cs => [...cs.filter(c => c.name !== r.name), r]);
      return r;
    }, e => { setBusy(''); setErr(String(e.message ?? e)); });
  };
  const disconnect = (a: Agent) => {
    if (busy()) return;
    setBusy(a.name); setErr('');
    void op('local_agent_disconnect', { machine: a.machine, harness: a.harness }).then(() => { setBusy(''); read.reload(); }, e => { setBusy(''); setErr(String(e.message ?? e)); });
  };
  const refreshDrift = async () => {
    if (busy() || !drift().length) return;
    setBusy('drift');
    const targets = drift();
    // Keep commands from earlier successes if the remaining targets need another try.
    const refreshed = new Map(refresh()?.commands.map(c => [c.name, c]));
    const errors: string[] = [];
    for (const a of targets) {
      try {
        const command = await op('local_agent_connect', { machine: a.machine, harness: a.harness });
        // A retry against stale status can return a command without the newly issued token.
        if (!refreshed.get(command.name)?.newToken || command.newToken) refreshed.set(command.name, command);
      } catch (e) {
        errors.push(`${HARNESS(a.harness)} · ${a.machine}: ${e instanceof Error ? e.message : String(e)}`);
      }
    }
    setRefresh({ commands: [...refreshed.values()], errors });
    setBusy('');
    read.reload();
  };
  return { agents, busy, err, readErr: () => read.error, reload: read.reload, commands, connect, disconnect, drift, newestDrift, refresh, refreshDrift, closeRefresh: () => setRefresh(undefined) };
}

type LocalAgentModel = ReturnType<typeof useLocalAgents>;

function localEvidenceCell(a: Agent): { text: string; tone: '' | 't-attention' | 't-danger'; needsAction: boolean } {
  if (a.state === 'refresh') return { text: 'Refresh needed', tone: 't-attention', needsAction: true };
  if (a.state === 'disconnected') return { text: 'Disconnected', tone: '', needsAction: true };
  if (a.state === 'unused' || !a.connections.length) return { text: 'Unverified', tone: '', needsAction: false };
  const unverified = a.connections.filter(c => !c.okAt).length;
  if (unverified > 0) {
    return { text: `Unverified (${a.connections.length - unverified} of ${a.connections.length})`, tone: 't-attention', needsAction: true };
  }
  return { text: 'Connected', tone: '', needsAction: false };
}

export function LocalAgentRefresh(props: { model: LocalAgentModel; onClose: () => void }) {
  return <Show when={props.model.busy() === 'drift' || props.model.refresh()}>
    <DetailSection title={`Refresh ${glossary.localAgent.plural.toLowerCase()}`}>
      <div class="stack access-detail" tabindex={-1} ref={focusOnMount}>
        <Show when={props.model.busy() === 'drift'}><span role="status">Refreshing {glossary.localAgent.plural.toLowerCase()}…</span></Show>
        <For each={props.model.refresh()?.errors}>{error => <ErrorBanner text={error} />}</For>
        <For each={props.model.refresh()?.commands}>{command =>
          <div class="stack"><strong>{HARNESS(command.harness)}</strong><Command c={command} /></div>
        }</For>
        <div class="res-bar">
          <Button label="Close" kind="quiet" disabledReason={props.model.busy() === 'drift' ? 'Refreshing' : undefined} onClick={props.onClose} />
        </div>
      </div>
    </DetailSection>
  </Show>;
}

export function LocalAgents(props: { model: LocalAgentModel }) {
  const { agents, busy, err, readErr, reload, commands, connect, disconnect } = props.model;
  const [open, setOpen] = createSignal('');
  const [connecting, setConnecting] = createSignal(false);
  return <DetailSection title={glossary.localAgent.plural} count={agents().length || undefined}
    action={<Button label={`Connect a ${glossary.localAgent.label.toLowerCase()}`} icon="plus" kind="primary" onClick={() => setConnecting(v => !v)} />}>
    <div class="stack">
    <Show when={err()}>{e => <ErrorBanner text={e()} />}</Show>
    <Show when={!agents().length ? readErr() : undefined}>{e => <ErrorBanner text={e()} onRetry={reload} />}</Show>
    <Show when={connecting()}><ConnectFlow busy={busy()} onConnect={(m, h) => connect(m, h)} commands={commands()} /></Show>
    <Show when={agents().length}>
      <DataTable label={`${glossary.localAgent.label} grants and installation`} cls="access-host-table" head={<tr>
        <th scope="col">Agent</th>
        <th scope="col">Granted</th>
        <th scope="col">Local evidence</th>
        <th scope="col">Action</th>
      </tr>}>
        <For each={agents()}>{a => {
          const granted = a.connections.length;
          const total = granted + a.missing.length;
          const grantedText = a.missing.length ? `${granted} of ${total}` : `${granted} ${granted === 1 ? 'connection' : 'connections'}`;
          const evidence = localEvidenceCell(a);
          const isOpen = () => open() === a.name;
          const panelId = `local-agent-detail-${encodeURIComponent(a.name)}`;
          return <>
            <TableRow selected={isOpen()} onOpen={() => setOpen(o => o === a.name ? '' : a.name)}>
              <th scope="row" class="access-identity">
                <Button label={`${HARNESS(a.harness)} · ${a.machine}`} kind="quiet" cls="access-name"
                  expanded={isOpen()} controls={isOpen() ? panelId : undefined}
                  onClick={event => { event.stopPropagation(); setOpen(o => o === a.name ? '' : a.name); }} />
              </th>
              <td data-label="Granted">{grantedText}</td>
              <td data-label="Local evidence" class={evidence.tone || undefined}>{evidence.text}</td>
              <td data-label="Action">
                <Show when={evidence.needsAction && canConnect(a)} fallback={<span class="muted">—</span>}>
                  <Button label={a.state === 'disconnected' ? 'Connect again' : 'Refresh'}
                    name={`${a.state === 'disconnected' ? 'Connect again' : 'Refresh'} ${HARNESS(a.harness)} · ${a.machine}`}
                    busyLabel="Refreshing" busy={busy() === a.machine + a.harness} icon="rotate-cw" kind="quiet"
                    disabledReason={busy() ? 'Working' : undefined}
                    onClick={event => { event.stopPropagation(); setOpen(a.name); void connect(a.machine, a.harness, a.state === 'disconnected'); }} />
                </Show>
              </td>
            </TableRow>
            <Show when={isOpen()}>
              <TableRow><td id={panelId} colspan={4} class="access-open">
                <div class="stack access-detail">
                  <span class="muted">{sentence(a)}</span>
                  <span class="muted">Token {a.name}{a.otherHolder ? ` · held by ${a.otherHolder}` : ''}{a.connectedAt ? ' · connected ' : ''}<Show when={a.connectedAt}>{t => <AgeChip t={t()} />}</Show></span>
                  <For each={a.connections}>{c =>
                    <KvRow icon="shield" label={c.name} meta={c.okTool ?? c.failTool ?? 'no call yet'}
                      value={<span class="res-bar">
                        <Show when={c.okAt}>{t => <span class="t-success">ok <AgeChip t={t()} /></span>}</Show>
                        <Show when={c.failAt}>{t => <span class="t-danger">failed <AgeChip t={t()} />{c.failCode ? `: ${c.failCode}` : ''}</span>}</Show>
                      </span>} />}</For>
                  <Show when={a.state !== 'disconnected'}>
                    <span class="muted">Tools in a session: {a.connections.slice(0, 2).map(c => `mcp__${c.name}__…`).join(', ')}</span>
                  </Show>
                  <Show when={commands().find(c => c.name === a.name)}>{c => <Command c={c()} />}</Show>
                  <div class="res-bar">
                    <Show when={canConnect(a)}>
                      <Button label={a.state === 'disconnected' ? 'Connect again' : 'Refresh'} busyLabel="Refreshing" busy={busy() === a.machine + a.harness} icon="rotate-cw"
                        disabledReason={busy() ? 'Working' : undefined} onClick={() => void connect(a.machine, a.harness, a.state === 'disconnected')} />
                    </Show>
                    <Show when={a.state !== 'disconnected'}>
                      <Button label="Disconnect" icon="circle-slash" kind="quiet" disabledReason={busy() ? 'Working' : undefined} onClick={() => disconnect(a)} />
                    </Show>
                  </div>
                </div>
              </td></TableRow>
            </Show>
          </>;
        }}</For>
      </DataTable>
    </Show>
    </div>
  </DetailSection>;
}

/** One harness's command with Copy; it holds the token value only when it was just minted. */
function Command(props: { c: Connected }) {
  return <div class="stack">
    <span class="muted">Run on {props.c.machine} in a terminal{props.c.newToken ? '. The key is inside and shown once' : ''}:</span>
    <pre class="access-lines">{props.c.command}</pre>
    <div class="res-bar"><CopyButton label="Copy command" value={props.c.command} /></div>
  </div>;
}

function ConnectFlow(props: { busy: string; commands: Connected[]; onConnect: (machine: string, harness: string) => Promise<unknown> }) {
  const hosts = useOp('hosts_list', {}, { quiet: 5000 });
  const [machine, setMachine] = createSignal('');
  const [harnesses, setHarnesses] = createSignal<string[]>(HARNESSES);
  const machines = createMemo(() => (hosts.data?.hosts ?? []).map(h => h.id));
  const pick = () => machine() || machines()[0] || '';
  const toggle = (h: string) => setHarnesses(hs => hs.includes(h) ? hs.filter(x => x !== h) : [...hs, h]);
  const go = async () => { for (const h of harnesses()) await props.onConnect(pick(), h); };
  return <div class="stack access-detail">
    <span class="muted">1. Machine: a Fleet host you work on</span>
    <Choice label="Machine" options={machines().map(id => ({ id, label: id }))} value={pick()} onChange={setMachine} />
    <span class="muted">2. {glossary.agentApp.plural}</span>
    <Choice label={glossary.agentApp.plural} options={HARNESSES.map(id => ({ id, label: HARNESS(id) }))} value={harnesses()} onChange={toggle} />
    <div class="res-bar">
      <Button label="Get commands" busyLabel="Getting commands" busy={!!props.busy} icon="terminal" kind="primary"
        disabledReason={!pick() ? 'No host' : !harnesses().length ? `Pick an ${glossary.agentApp.label.toLowerCase()}` : props.busy ? 'Working' : undefined} onClick={() => void go()} />
    </div>
    <span class="muted">3. Run each command on {pick() || 'the machine'}. It saves the key, adds Fleet tools to the {glossary.agentApp.label.toLowerCase()} and calls each connection once. Settings that are not Fleet tools stay as they are.</span>
    <For each={props.commands.filter(c => c.machine === pick())}>{c =>
      <div class="stack"><b>{HARNESS(c.harness)}</b><Command c={c} /></div>}</For>
  </div>;
}
