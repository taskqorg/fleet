// External agents on System › Access (docs/contracts/external-agents.md#63-system--access-visibility): one row per
// connection with its worst tool first; the row opens every tool, its recovery and its earlier checks. A tool's chat
// button shows that chat's evidence in place and Back returns to the row it came from.
import { glossary } from '../registry.ts';
import { createMemo, createSignal, For, Show } from 'solid-js';
import { Button, DetailSection, Empty, ErrorBanner } from '../controls/primitives.tsx';
import { DataTable, TableRow } from '../controls/tables.tsx';
import { MarkedStatus } from '../controls/status-line.tsx';
import { utcExact } from '../format.ts';

export type ExternalCheck = { at: number; ok: boolean; sameChat: boolean };
export type ExternalTool = {
  connection: string; tool: string; state: 'failed' | 'unknown' | 'recovered' | 'confirmed' | 'unverified'; at: number;
  chatId?: string; chatSince?: number; cause?: string; owner?: string; recovery?: string; history: ExternalCheck[];
};
export type ExternalAgent = {
  id: string; route: 'hub' | 'local'; client: string; machine?: string; person: string; tools: ExternalTool[];
};

const toolName = (t: ExternalTool) => `${t.connection === 'agent-hub' ? 'Fleet' : t.connection} · ${t.tool}`;
const toolKey = (t: ExternalTool) => `${t.connection}|${t.tool}|${t.chatId ?? ''}`;
const source = (a: ExternalAgent) => a.route === 'hub' ? 'Hub call log' : 'Local connector log';
const expected = (a: ExternalAgent) => a.route === 'hub' ? 'Available in the chat' : 'Available on the machine';

function stateText(a: ExternalAgent, t?: ExternalTool): string {
  if (!t || t.state === 'unverified') return a.route === 'hub' ? 'Unverified · no call in 24 h' : 'Unverified · no check recorded';
  if (a.route === 'local') return `${t.state === 'failed' ? 'Failed' : 'Confirmed'} on machine · chat unknown`;
  return { failed: 'Failed in this chat', unknown: 'Outcome unknown', recovered: 'Recovered in this chat', confirmed: 'Confirmed' }[t.state];
}

function Check(props: { at?: number; from?: string }) {
  return <Show when={props.at} fallback={<span class="muted">No check recorded</span>}>{at =>
    <span class="external-check"><span>{props.from}</span>
      <time datetime={new Date(at()).toISOString()}>{utcExact(at())}</time>
    </span>
  }</Show>;
}

function Trail(props: { agent: ExternalAgent; tool: ExternalTool; rowSummary?: boolean }) {
  return <div class="external-trail">
    <dl>
      <Show when={props.tool.recovery}><dt>Recovery</dt><dd>{props.tool.recovery}</dd></Show>
      <dt>Expected</dt><dd>{expected(props.agent)}</dd>
      <Show when={!props.rowSummary}>
        <dt>Evidence</dt><dd><Check at={props.tool.at} from={source(props.agent)} /></dd>
        <Show when={props.tool.cause}>
          <dt>Cause</dt><dd>{props.tool.cause}</dd>
          <dt>Responsible</dt><dd>{props.tool.owner}</dd>
        </Show>
      </Show>
    </dl>
    <Show when={props.tool.history.length}>
      <h4>Earlier checks</h4>
      <ul><For each={props.tool.history}>{check =>
        <li>{check.ok ? 'Succeeded' : 'Failed'} <Check at={check.at}
          from={`${source(props.agent)}${props.agent.route === 'hub' && !check.sameChat ? ' · another chat' : ''}`} /></li>
      }</For></ul>
    </Show>
  </div>;
}

export function ExternalAgents(props: { agents?: ExternalAgent[]; error?: string; onRetry: () => void }) {
  const [open, setOpen] = createSignal('');
  const [evidence, setEvidence] = createSignal('');
  const [chat, setChat] = createSignal<{ agent: string; tool: string }>();
  const rank = (a: ExternalAgent) => a.tools[0]?.state === 'failed' || a.tools[0]?.state === 'unknown' ? 0
    : a.tools[0] && a.tools[0].state !== 'unverified' ? 1 : 2;
  // A failed read shows nothing of the last reply: an old success is not the current state.
  const agents = createMemo(() => props.error ? [] : (props.agents ?? []).toSorted((left, right) => rank(left) - rank(right)));
  const shown = createMemo(() => {
    const at = chat();
    const agent = at && agents().find(a => a.id === at.agent);
    const tool = agent && agent.tools.find(t => toolKey(t) === at.tool);
    return agent && tool ? { agent, tool } : undefined;
  });
  let section: HTMLDivElement | undefined;
  let opener: HTMLElement | undefined;
  let scrollport: HTMLElement | null = null;
  let scrollTop = 0;
  const toggle = (id: string) => {
    setOpen(open() === id ? '' : id);
    setEvidence('');
  };
  const openChat = (agent: ExternalAgent, tool: ExternalTool, event: MouseEvent) => {
    opener = event.currentTarget as HTMLElement;
    scrollport = opener.parentElement;
    while (scrollport && (scrollport.scrollHeight <= scrollport.clientHeight
      || !/^(auto|scroll)$/.test(getComputedStyle(scrollport).overflowY))) {
      scrollport = scrollport.parentElement;
    }
    scrollTop = scrollport?.scrollTop ?? window.scrollY;
    setChat({ agent: agent.id, tool: toolKey(tool) });
    requestAnimationFrame(() => section?.querySelector<HTMLButtonElement>('[data-return-key="external-back"]')?.focus());
  };
  const closeChat = () => {
    setChat(undefined);
    requestAnimationFrame(() => {
      if (scrollport) scrollport.scrollTop = scrollTop;
      else window.scrollTo(0, scrollTop);
      opener?.focus({ preventScroll: true });
    });
  };
  const chatName = (t: ExternalTool) => `Chat since ${utcExact(t.chatSince ?? t.at)}`;

  const toolList = (agent: () => ExternalAgent, summary: () => ExternalTool | undefined) => <ul class="external-tools">
    <For each={agent().tools} keyed={toolKey}>{tool => {
      const key = () => toolKey(tool());
      const summed = () => !!summary() && key() === toolKey(summary()!);
      const expanded = () => evidence() === key();
      // A tool never called has no evidence to open.
      const checked = () => tool().state !== 'unverified';
      return <li>
        <div class="external-tool">
          <Show when={!summed()}>
            <div>
              <strong>{toolName(tool())}</strong>
              <div class={tool().state === 'failed' ? 't-danger' : 'muted'}>{stateText(agent(), tool())}</div>
              <Show when={checked() && !expanded()}><div class="muted"><Check at={tool().at} from={source(agent())} /></div></Show>
            </div>
          </Show>
          <Show when={tool().chatId}>
            <Button label={chatName(tool())} tip="View original chat evidence" icon="messages-square" kind="quiet"
              returnKey={`external-chat:${agent().id}:${key()}`} onClick={event => openChat(agent(), tool(), event)} />
          </Show>
          <Show when={!summed() && checked()}>
            <Button label="Evidence" name={`Evidence · ${toolName(tool())}`} icon="list" kind="quiet" expanded={expanded()}
              onClick={() => setEvidence(expanded() ? '' : key())} />
          </Show>
        </div>
        <Show when={summed() || expanded()}><Trail agent={agent()} tool={tool()} rowSummary={summed()} /></Show>
      </li>;
    }}</For>
  </ul>;

  return <div class="external-access" ref={el => { section = el; }}>
    <DetailSection title={glossary.externalAgent.plural}>
      <Show when={!props.agents && !props.error}><p role="status">Reading connection and tool evidence…</p></Show>
      <Show when={props.error}>{error => <ErrorBanner text={`Could not read external-agent evidence. Current state is unknown. ${error()}`} onRetry={props.onRetry} />}</Show>
      <Show when={!props.error && props.agents?.length === 0}><Empty text={`No ${glossary.externalAgent.plural.toLowerCase()} are connected.`} /></Show>
      <Show when={agents().length}>
        <DataTable label={glossary.connection.plural} cls="access-host-table" head={<tr>
          <th scope="col">{glossary.connection.label}</th><th scope="col">Tool state</th><th scope="col">Check source and time</th>
        </tr>}>
          <For each={agents()} keyed={agent => agent.id}>{agent => {
            const expanded = () => open() === agent().id;
            const tool = () => agent().tools[0]?.state === 'unverified' ? undefined : agent().tools[0];
            const incident = () => !!tool()?.cause;
            const panel = () => `external-tools-${agent().id}`;
            return <>
              <TableRow selected={expanded()} onOpen={() => toggle(agent().id)}>
                <th scope="row" class="access-identity">
                  <Button label={`${agent().client} · ${agent().machine ?? 'machine not reported'}`} kind="quiet" cls="access-name"
                    icon={expanded() ? 'chevron-down' : 'chevron-right'} expanded={expanded()} controls={expanded() ? panel() : undefined}
                    onClick={event => { event.stopPropagation(); toggle(agent().id); }} />
                  <small class="muted">{agent().person} · {agent().route === 'hub' ? 'Fleet Hub' : 'Local connector'}</small>
                </th>
                <td data-label="Tool state">
                  <div class="external-state">
                    <MarkedStatus cls={tool()?.state === 'failed' ? 'external-failed' : undefined}
                      icon={tool()?.state === 'failed' ? 'triangle-alert' : tool() && tool()!.state !== 'unknown' ? 'check' : 'message-circle-question'}>
                      {stateText(agent(), tool())}<Show when={incident()}> · {toolName(tool()!)}</Show>
                    </MarkedStatus>
                    <Show when={incident()}>
                      <span class="external-cause">{tool()!.cause} <span class="muted">Owner</span> <strong>{tool()!.owner}</strong></span>
                    </Show>
                  </div>
                </td>
                <td data-label="Check"><Check at={tool()?.at} from={source(agent())} /></td>
              </TableRow>
              <Show when={expanded()}><TableRow><td id={panel()} colspan={3} class="access-open">
                <Show when={agent().tools.length} fallback={<span class="muted">No tool is offered and no call is recorded.</span>}>
                  {toolList(agent, () => incident() ? tool() : undefined)}
                </Show>
              </td></TableRow></Show>
            </>;
          }}</For>
        </DataTable>
      </Show>
      <Show when={shown()}>{at => <DetailSection title={`${chatName(at().tool)} · Chat evidence`}>
        <div class="stack">
          <strong>{toolName(at().tool)} · {stateText(at().agent, at().tool)}</strong>
          <Trail agent={at().agent} tool={at().tool} />
          <Button label="Back to access" icon="undo-2" iconOnly kind="quiet" returnKey="external-back" onClick={closeChat} />
        </div>
      </DetailSection>}</Show>
    </DetailSection>
  </div>;
}
