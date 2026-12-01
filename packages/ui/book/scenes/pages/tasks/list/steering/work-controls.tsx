import { For, Match, Show, Switch, createSignal, onSettled, untrack } from 'solid-js';
import { Button, Choice, EntityCode, Icon, TextField } from '../../../../../../src/index.ts';
import { bookCloseContext, bookOpenContext, historyChange, isLiveEntry, readBookPath } from '../routes.ts';
import { BookOnly } from '../book-tools.tsx';
import { addressFor, linkedTask, relatedTask, scopeFor, sourceCode, targetCode, taskAddress } from './paths.ts';
import {
  authorized, caseNames, initial, perCaseHarness, steerDestination,
  type Block, type Case, type Draft, type Event, type RecordState,
} from './model.ts';

const caseLabels: Record<Case, string> = {
  stack: 'Multiple blocks', empty: 'Empty stack', lifecycle: 'Goal lifecycle', delivery: 'Steering receipts',
  denied: 'Permission denied', claude: 'Claude Code', acp: 'ACP', antigravity: 'Antigravity',
  'no-steer': 'Host steering unavailable', attachments: 'Attachment fallback', handoff: 'Resume or hand off',
};
type Scope = NonNullable<ReturnType<typeof scopeFor>>;
const memory = new Map<string, RecordState>();
const memoryKey = (code: string, name: Case) => code + ':' + (code === sourceCode ? linkedTask : 'unlinked') + ':' + name;
const regions = ['.conversation-scene [data-pilot-scroll]', '.conversation-scene [data-lifecycle-list]', '[data-steering-thread]', '.t239-scroll'];

export function WorkControls(props: { scope: Scope; canOperate: boolean }) {
  const { name, copy: destinationCopy, code, origin, layout } = props.scope;
  const key = memoryKey(code, destinationCopy ? origin : name);
  const harness = destinationCopy ? 'Claude Code' : perCaseHarness(name);
  const canWrite = () => props.canOperate && authorized(name) && (!destinationCopy || memory.has(key));
  const [record, setRecord] = createSignal<RecordState>(memory.get(key) ?? initial(destinationCopy ? 'empty' : name));
  const phone = matchMedia('(max-width: 720px)');
  const [narrow, setNarrow] = createSignal(phone.matches);
  const saved = isLiveEntry() && history.state?.steeringVisit?.key === key ? history.state.steeringVisit : undefined;
  const [revealed, setRevealed] = createSignal(Boolean(saved?.revealed));
  const compact = () => layout === 'compact' && narrow();
  const expanded = () => !compact() || revealed();
  onSettled(() => {
    const update = () => setNarrow(phone.matches);
    phone.addEventListener('change', update);
    return () => phone.removeEventListener('change', update);
  });
  const [opened, open] = createSignal<string | undefined>(saved?.opened);
  const [editing, edit] = createSignal<string | undefined>(saved?.editing);
  const [tab, setTab] = createSignal<'history' | 'transfer' | 'add' | undefined>(saved?.tab);
  const [dragOver, setDragOver] = createSignal<string>();
  const [announcement, announce] = createSignal('');
  const [resumed, setResumed] = createSignal(false);
  let dragging: string | undefined;
  let root!: HTMLElement;
  let list!: HTMLDivElement;
  let lastListScroll = 0;

  const locate = (id: string, label: string) =>
    root.querySelector<HTMLElement>('[data-block="' + CSS.escape(id) + '"] [aria-label="' + CSS.escape(label) + '"]');
  const after = (fn: () => void) => requestAnimationFrame(() => requestAnimationFrame(fn));
  function commit(next: RecordState) {
    if (!canWrite()) return;
    setRecord(next);
    memory.set(key, next);
  }
  function replace(block: Block, action: string) {
    const prev = untrack(record);
    const event: Event = { action, id: block.id, revision: block.revision, text: block.text,
      ...(block.kind === 'Steering' ? { destination: block.destination, receipt: block.receipt } : {}) };
    const drafts = { ...prev.drafts };
    if (action.startsWith('Saved draft')) delete drafts[block.id];
    commit({ ...prev, history: [...prev.history, event], drafts,
      blocks: prev.blocks.map(b => b.id === block.id ? block : b) });
    announce(action + '. ' + block.text);
  }
  function add(kind: Block['kind']) {
    if (!canWrite()) return;
    const prev = untrack(record);
    const id = 'block-' + prev.sequence;
    const base = { id, revision: 0, text: '', state: 'Draft' as const };
    const block: Block = kind === 'Goal' ? { ...base, kind, scope: 'Conversation' } : { ...base, kind };
    commit({ ...prev, sequence: prev.sequence + 1, blocks: [...prev.blocks, block] });
    revealEditor(block);
  }
  const draftOf = (b: Block): Draft => record().drafts[b.id] ?? { text: b.text,
    scope: b.kind === 'Goal' ? b.scope : 'Conversation', attachment: b.kind === 'Steering' && !!b.attachment };
  function modify(b: Block, patch: Partial<Draft>) {
    const prev = untrack(record);
    commit({ ...prev, drafts: { ...prev.drafts, [b.id]: { ...untrack(() => draftOf(b)), ...patch } } });
  }
  function revealEditor(b: Block) {
    setTab(undefined);
    open(b.id);
    edit(b.id);
    after(() => root.querySelector<HTMLElement>('[data-block="' + CSS.escape(b.id) + '"] [data-ui=text-field] textarea')?.focus());
  }
  const returnTo = (b: Block) => after(() => locate(b.id, 'Actions for ' + b.kind)?.focus({ preventScroll: true }));
  function save(b: Block) {
    const draft = untrack(() => draftOf(b));
    if (!canWrite() || !draft.text.trim()) return;
    const fields = { text: draft.text.trim(), revision: b.revision + 1 };
    replace(b.kind === 'Goal' ? { ...b, ...fields, scope: draft.scope } : { ...b, ...fields, attachment: draft.attachment }, 'Saved draft of revision ' + fields.revision);
    edit(undefined);
    returnTo(b);
  }
  function move(id: string, next: number, focus?: HTMLElement) {
    if (!canWrite()) return;
    const prev = untrack(record);
    const index = prev.blocks.findIndex(b => b.id === id);
    if (index < 0 || next < 0 || next >= prev.blocks.length || next === index) return;
    const order = [...prev.blocks];
    const [block] = order.splice(index, 1);
    order.splice(next, 0, block);
    commit({ ...prev, blocks: order });
    announce((block.text || block.kind + ' draft') + ' moved to position ' + (next + 1) + ' of ' + order.length + '.');
    if (focus) after(() => focus.focus({ preventScroll: true }));
  }
  function remove(b: Block) {
    if (!canWrite()) return;
    const prev = untrack(record);
    const drafts = { ...prev.drafts };
    delete drafts[b.id];
    commit({ ...prev, drafts, blocks: prev.blocks.filter(other => other.id !== b.id), history: [...prev.history, {
      action: b.state === 'Draft' ? 'Draft removed' : 'Removed from view', id: b.id, revision: b.revision, text: b.text || draftOf(b).text,
      ...(b.kind === 'Steering' ? { destination: b.destination, receipt: b.receipt } : {}),
    }] });
    open(undefined);
    edit(undefined);
    announce(b.kind + ' removed from the stack. Its history is retained.');
    after(() => root.querySelector<HTMLElement>('[aria-label="Add work block"]')?.focus({ preventScroll: true }));
  }
  function travel(route: string, focus: string) {
    history.replaceState({ ...(isLiveEntry() ? history.state : {}),
      bookInstance: performance.timeOrigin,
      steeringVisit: { key, tab: tab(), opened: opened(), editing: editing(), revealed: revealed() } }, '');
    bookOpenContext(route, focus, regions, { workControls: true });
  }
  function changeLayout() {
    const next = addressFor(name, layout === 'full' ? 'compact' : 'full', destinationCopy, origin);
    if (readBookPath() === next) return;
    history.replaceState(history.state, '', '#' + next);
    historyChange();
    after(() => document.querySelector<HTMLElement>('[data-book-focus="steering-layout"] button')?.focus({ preventScroll: true }));
  }
  function handoff() {
    if (!canWrite() || destinationCopy) return;
    const prev = untrack(record);
    const copied = prev.blocks.flatMap(b => b.kind === 'Goal' && b.scope === 'Conversation' && b.state === 'Active'
      ? [{ ...b, state: 'Draft' as const, handoff: true }] : []);
    const copy: RecordState = { blocks: copied, drafts: {}, sequence: prev.sequence, history: copied.map(b => ({
      action: 'Intent copied for review', id: b.id, revision: b.revision, text: b.text, destination: targetCode + ' · Claude Code',
    })) };
    memory.set(memoryKey(targetCode, name), copy);
    travel(addressFor('handoff', layout, true, name), 'steering-transfer');
  }
  const fallback = (b: Extract<Block, { kind: 'Steering' }>) => steerDestination(harness, b, !destinationCopy && name !== 'no-steer');
  const disabled = () => canWrite() ? undefined : 'This viewer can read this work only';
  const removeReason = (b: Block) => disabled() ?? (['Active', 'Pending', 'Next turn', 'Sending', 'Unknown'].includes(b.state)
    ? 'Resolve or dismiss before removing' : undefined);
  const isEditable = (b: Block) => b.kind === 'Goal'
    ? ['Draft', 'Active', 'Paused'].includes(b.state) : b.state === 'Draft';
  function steer(b: Extract<Block, { kind: 'Steering' }>) {
    if (!canWrite() || !b.text || b.state !== 'Draft') return;
    const destination = fallback(b);
    replace({ ...b, destination, state: destination.startsWith('Codex') ? 'Pending' : 'Next turn' },
      destination.startsWith('Codex') ? 'Pending' : 'Scheduled for next eligible turn');
  }
  function reconcile(b: Extract<Block, { kind: 'Steering' }>) {
    if (b.outcome === 'Delivered') replace({ ...b, state: 'Delivered', receipt: 'Fixture receipt: harness accepted the input' }, 'Delivered');
    else if (b.outcome === 'Rejected') replace({ ...b, state: 'Rejected', receipt: 'Fixture receipt: turn target rejected' }, 'Rejected');
    else replace({ ...b, state: 'Unknown', receipt: undefined }, 'Delivery unknown');
  }
  function toggle(next: NonNullable<ReturnType<typeof tab>>) {
    if (!tab()) lastListScroll = list.scrollTop;
    setRevealed(true);
    const target = tab() === next ? undefined : next;
    setTab(target);
    after(() => { if (list.isConnected) list.scrollTop = target ? 0 : lastListScroll; });
    open(undefined);
    edit(undefined);
  }

  return (<>
    <BookOnly>
      <div class="t239-panel" aria-label="Work controls fixtures">
        <span data-book-focus="steering-layout"><Button label={layout === 'compact' ? 'Full stack' : 'Compact summary'} kind="quiet" onClick={changeLayout} /></span>
        <div class="t239-actions" data-book-focus="steering-cases"><For each={caseNames}>{example =>
          <Button label={caseLabels[example]} cls={"t239-case-" + example} kind="quiet" pressed={name === example} onClick={() => travel(addressFor(example, layout), 'steering-cases')} />
        }</For></div>
      </div>
    </BookOnly>
    <section ref={root} class={['t239', { 'steering-compact': compact() }]} aria-label="Work controls" data-steering-layout={layout} data-steering-expanded={String(expanded())} data-steering-case={name} data-steering-target={code}>
      <header class="t239-header">
        <h3>Work controls</h3>
        <Show when={compact()}><Button label={expanded() ? 'Collapse work blocks' : 'Expand work blocks'}
          icon={expanded() ? 'arrow-up' : 'chevron-down'} kind="quiet" iconOnly pressed={expanded()} onClick={() => setRevealed(!revealed())} /></Show>
        <span class="grow" />
        <Button label="Block history" icon="history" kind="quiet" iconOnly pressed={tab() === 'history'} onClick={() => toggle('history')} />
        <span data-book-focus="steering-transfer"><Button label="Resume or hand off" icon="git-merge" kind="quiet" iconOnly pressed={tab() === 'transfer'} onClick={() => toggle('transfer')} /></span>
        <Button label="Add work block" icon="plus" iconOnly disabledReason={disabled()} pressed={tab() === 'add'} onClick={() => toggle('add')} />
      </header>
      <Show when={!expanded()}><div class="steering-summary" aria-label="Work summary">
        <span>{record().blocks.filter(b => b.kind === 'Goal' && b.state === 'Active').length} active goals</span>
        <span>{record().blocks.filter(b => b.kind === 'Steering').length} steering</span>
        <Show when={record().blocks.some(b => b.state === 'Unknown')}><span>Delivery unknown</span></Show>
      </div></Show>
      <div class="t239-scroll" hidden={!expanded()} ref={list} tabindex={0} role="region" aria-label="Work blocks and details">
        <Switch>
          <Match when={tab() === 'history'}>
            <div class="t239-panel" aria-label="Block history and receipts">
              <h4>Block history</h4>
              <Show when={record().history.length} fallback={<p>No block changes or delivery receipts yet.</p>}>
                <ol class="t239-history"><For each={[...record().history].reverse()}>{event =>
                  <li><strong>{event.action}</strong><span>{event.text || 'Empty draft'} · rev {event.revision}</span>
                    <Show when={event.destination}><span>{event.destination}</span></Show>
                    <Show when={event.receipt}><span>{event.receipt}</span></Show>
                  </li>}</For></ol>
              </Show>
            </div>
          </Match>
          <Match when={tab() === 'transfer'}>
            <div class="t239-panel" aria-label="Resume and handoff">
              <h4>{destinationCopy ? 'Handoff review' : 'Resume or hand off'}</h4>
              <Show when={!destinationCopy} fallback={<p>Portable intent from <EntityCode code={sourceCode} /> is a draft here. Existing receipts and unknown delivery stay at the origin.</p>}>
                <p><strong>Local resume</strong> · <EntityCode code={sourceCode} /> · Same {harness} binding and scope. Drafts, unresolved delivery and receipts stay here.</p>
                <p><strong>Handoff</strong> · <EntityCode code={targetCode} /> · Claude Code. Copy active conversation Goal revisions as drafts for review. Task-scoped Goals, Steering and receipts stay here.</p>
                <div class="t239-actions">
                  <Button label="Preview local resume" icon="play" disabledReason={disabled()} onClick={() => { setResumed(true); announce('Local preview resumed in the same conversation.'); }} />
                  <Button label="Preview handoff" icon="git-merge" disabledReason={disabled()} onClick={handoff} />
                </div>
                <Show when={resumed()}><p>Preview resumed locally. Destination and delivery history stay with this conversation.</p></Show>
              </Show>
              <div class="t239-actions">
                <Button label={destinationCopy ? 'Return to origin' : 'Open linked task'} icon={destinationCopy ? 'arrow-left' : 'link'}
                  onClick={() => destinationCopy ? bookCloseContext(addressFor(origin, layout)) : travel(taskAddress(linkedTask, name, layout), 'steering-transfer')} />
                <Show when={!destinationCopy}>
                  <Button label="View related task" icon="external-link" onClick={() => travel(taskAddress(relatedTask, name, layout), 'steering-transfer')} />
                </Show>
              </div>
              <Show when={!destinationCopy}><p>Only <EntityCode code={linkedTask} /> is linked. <EntityCode code={relatedTask} /> is related and has its own authority.</p></Show>
            </div>
          </Match>
          <Match when={tab() === 'add'}>
            <div class="t239-panel" aria-label="Add Goal or Steering">
              <div class="t239-actions">
                <Button label="Add Goal" icon="focus" onClick={() => add('Goal')} />
                <Button label="Add Steering" icon="messages-square" onClick={() => add('Steering')} />
              </div>
              <p>A Goal guides eligible turns. Steering is a single instruction.</p>
            </div>
          </Match>
          <Match when={true}>
            <Show when={record().blocks.length} fallback={<div class="t239-panel"><p>Add a Goal to guide work over time, or a Steering block for a single instruction.</p></div>}>
              <ol class="t239-blocks" aria-label="Ordered work blocks">
                <For each={record().blocks} keyed={b => b.id}>{(b, index) => (
                  <li class="t239-block" data-block={b().id} data-state={b().state} data-revision={b().revision} data-destination={b().kind === 'Steering' ? (b() as Extract<Block,{kind:'Steering'}>).destination : undefined} data-drop={dragOver() === b().id}
                    onDragOver={e => { if (!dragging || dragging === b().id) return; e.preventDefault(); if (e.dataTransfer) e.dataTransfer.dropEffect = 'move'; setDragOver(b().id); }}
                    onDragLeave={e => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragOver(undefined); }}
                    onDrop={e => { e.preventDefault(); if (dragging) move(dragging, index()); dragging = undefined; setDragOver(undefined); }}>
                    <div class="t239-row">
                      <span class="t239-handle" draggable={canWrite() && record().blocks.length > 1 ? 'true' : 'false'} aria-hidden="true"
                        onDragStart={e => {
                          dragging = b().id;
                          if (e.dataTransfer) { e.dataTransfer.effectAllowed = 'move'; e.dataTransfer.setData('text/plain', b().id); }
                        }}
                        onDragEnd={() => { dragging = undefined; setDragOver(undefined); }}><Icon name="grip" /></span>
                      <div class="t239-copy">
                        <div class="t239-facts">
                          <strong>{b().kind}</strong>
                          <span class="t239-state">{b().state}</span>
                          <Show when={b().kind === 'Goal'}><span class="t239-scope">{(b() as Extract<Block,{kind:'Goal'}>).scope}</span></Show>
                        </div>
                        <div class="t239-title">{b().text || 'Untitled draft'}</div>
                      </div>
                      <Button label={'Actions for ' + b().kind} tip="Block actions" icon="ellipsis" kind="quiet" iconOnly
                        pressed={opened() === b().id} onClick={() => {
                          edit(undefined);
                          open(opened() === b().id ? undefined : b().id);
                        }} />
                    </div>
                    <Show when={opened() === b().id}>
                      <div class="t239-panel t239-inline">
                        <Show when={b().kind === 'Goal'}><p><EntityCode code={(b() as Extract<Block,{kind:'Goal'}>).scope === 'Linked task' ? linkedTask : code} /> · Persistent intent on eligible turns.</p></Show>
                        <Show when={b().kind === 'Steering' && b() as Extract<Block,{kind:'Steering'}>}>{s =>
                          <p>{s().destination ?? fallback(s())} · One instruction.
                            <Show when={s().attachment}> Attachment requires the next turn.</Show>
                            <Show when={name === 'no-steer'}> No current-turn capability reported by this host.</Show>
                            <Show when={s().state === 'Next turn' && s().receipt}> {s().receipt}</Show>
                            <Show when={s().state === 'Unknown'}> Delivery unconfirmed. Keep this attempt for reconciliation.</Show>
                            <Show when={s().state === 'Rejected'}> {s().receipt}</Show>
                            <Show when={s().state === 'Delivered'}> {s().receipt}.</Show>
                            <Show when={s().state === 'Denied'}> The destination is outside your action grant.</Show>
                          </p>
                        }</Show>
                        <Show when={!canWrite()}><p class="t239-denial"><Icon name="shield" /> Read only. Goal and Steering changes require Conversation authority.</p></Show>
                        <Show when={editing() === b().id} fallback={
                          <div class="t239-actions">
                            <Button label="Move up" icon="arrow-up" name="Move up" kind="quiet" disabledReason={disabled() ?? (index() === 0 ? 'Already first' : undefined)} onClick={e => move(b().id, index() - 1, e.currentTarget as HTMLElement)} />
                            <Button label="Move down" icon="arrow-down" name="Move down" kind="quiet" disabledReason={disabled() ?? (index() === record().blocks.length - 1 ? 'Already last' : undefined)} onClick={e => move(b().id, index() + 1, e.currentTarget as HTMLElement)} />
                            <Show when={isEditable(b())}><Button label={record().drafts[b().id] ? 'Continue edit' : 'Edit'} icon="pencil" kind="quiet" disabledReason={disabled()} onClick={() => revealEditor(b())} /></Show>
                          </div>
                        }>
                          <TextField label={b().kind === 'Goal' ? 'Outcome' : 'Instruction'} multiline value={draftOf(b()).text} onChange={text => modify(b(), { text })} />
                          <Show when={b().kind === 'Goal' && !destinationCopy}>
                            <Choice label="Goal scope" value={draftOf(b()).scope} options={[{ id: 'Conversation', label: 'Conversation' }, { id: 'Linked task', label: 'Linked task' }]}
                              onChange={scope => modify(b(), { scope: scope as Draft['scope'] })} />
                          </Show>
                          <Show when={b().kind === 'Steering'}>
                            <Choice label="Payload" value={draftOf(b()).attachment ? 'attachment' : 'text'} options={[{ id: 'text', label: 'Text only' }, { id: 'attachment', label: 'With attachment' }]}
                              onChange={v => modify(b(), { attachment: v === 'attachment' })} />
                          </Show>
                          <div class="t239-actions">
                            <Button label="Save draft" icon="save" kind="primary" disabledReason={disabled() ?? (!draftOf(b()).text.trim() ? 'Enter text first' : undefined)} onClick={() => save(b())} />
                            <Button label="Close editor" kind="quiet" onClick={() => { edit(undefined); returnTo(b()); }} />
                          </div>
                          <Show when={record().blocks.length > 1}>
                            <div class="t239-actions">
                              <Button label="Move up" icon="arrow-up" kind="quiet" disabledReason={index() === 0 ? 'Already first' : undefined} onClick={e => move(b().id, index() - 1, e.currentTarget as HTMLElement)} />
                              <Button label="Move down" icon="arrow-down" kind="quiet" disabledReason={index() === record().blocks.length - 1 ? 'Already last' : undefined} onClick={e => move(b().id, index() + 1, e.currentTarget as HTMLElement)} />
                            </div>
                          </Show>
                        </Show>
                        <Show when={editing() !== b().id}>
                          <div class="t239-actions">
                            <Show when={b().kind === 'Goal' && b() as Extract<Block,{kind:'Goal'}>}>{g =>
                              <For each={goalActions(g().state)}>{action =>
                                <Button label={action.label} icon={action.icon} disabledReason={disabled() ?? (!g().text ? 'Save an outcome first' : undefined)}
                                  onClick={() => replace({ ...g(), state: action.state }, action.label)} />
                              }</For>
                            }</Show>
                            <Show when={b().kind === 'Steering' && b() as Extract<Block,{kind:'Steering'}>}>{s =>
                              <Switch>
                                <Match when={s().state === 'Draft'}>
                                  <Button label={fallback(s()).startsWith('Codex') ? 'Simulate steer' : 'Queue for next turn'} icon="play" disabledReason={disabled() ?? (!s().text ? 'Save an instruction first' : undefined)} onClick={() => steer(s())} />
                                </Match>
                                <Match when={s().state === 'Pending' || s().state === 'Next turn'}>
                                  <Button label={s().state === 'Next turn' ? 'Simulate eligible turn' : 'Simulate dispatch'} icon="play" disabledReason={disabled()}
                                    onClick={() => replace({ ...s(), outcome: 'Delivered', state: 'Sending' }, 'Sending')} />
                                  <Button label="Dismiss unsent" icon="x" disabledReason={disabled()} onClick={() => replace({ ...s(), state: 'Dismissed' }, 'Dismissed before dispatch')} />
                                </Match>
                                <Match when={s().state === 'Sending'}>
                                  <Button label="Read fixture receipt" icon="check" disabledReason={disabled()} onClick={() => reconcile(s())} />
                                  <Button label="Simulate adapter rejection" icon="rotate-ccw" disabledReason={disabled()} onClick={() => replace({
                                    ...s(), state: 'Next turn', destination: 'This conversation · next eligible turn',
                                    receipt: 'The running turn rejected the input. The same request is waiting for the next eligible turn.',
                                  }, 'Running turn rejected; same request queued')} />
                                  <Button label="Simulate missing receipt" icon="circle-question-mark" disabledReason={disabled()} onClick={() => replace({ ...s(), state: 'Unknown', outcome: undefined }, 'Delivery unknown')} />
                                </Match>
                                <Match when={s().state === 'Unknown'}>
                                  <Button label="Check receipt" icon="search" disabledReason={disabled()} onClick={() => announce('No receipt in this fixture. Delivery remains unknown.')} />
                                </Match>
                                <Match when={s().state === 'Rejected'}>
                                  <Button label="Copy to new draft" icon="copy" disabledReason={disabled()} onClick={() => {
                                    const prev = untrack(record);
                                    const copy = { ...s(), id: 'block-' + prev.sequence, state: 'Draft' as const, destination: undefined, receipt: undefined, outcome: undefined, revision: 0 };
                                    commit({ ...prev, sequence: prev.sequence + 1, blocks: [...prev.blocks, copy] });
                                    revealEditor(copy);
                                  }} />
                                </Match>
                                <Match when={s().state === 'Denied'}>
                                  <Button label="Queue for next turn" icon="play" disabledReason="Destination not authorized" />
                                </Match>
                              </Switch>
                            }</Show>
                            <Button label={b().state === 'Draft' ? 'Remove draft' : 'Remove from view'} icon="trash-2" kind="quiet" disabledReason={removeReason(b())} onClick={() => remove(b())} />
                          </div>
                        </Show>
                      </div>
                    </Show>
                  </li>
                )}</For>
              </ol>
            </Show>
          </Match>
        </Switch>
      </div>
      <footer class="t239-footer">
        <span class="steering-footer-scope">{destinationCopy ? 'Handoff review' : harness} · {canWrite() ? destinationCopy ? 'Conversation scope' : 'Conversation and linked task' : 'Read only'}</span>
      </footer>
      <p class="steering-order-note">Display order only</p>
      <p role="status" class="t239-announcement">{announcement()}</p>
    </section>
  </>);
}

const goals = {
  Draft: [{ label: 'Activate', icon: 'play', state: 'Active' }],
  Active: [{ label: 'Pause', icon: 'pause', state: 'Paused' }, { label: 'Mark ready', icon: 'check', state: 'Ready to accept' }, { label: 'Dismiss goal', icon: 'x', state: 'Dismissed' }],
  Paused: [{ label: 'Resume goal', icon: 'play', state: 'Active' }, { label: 'Dismiss goal', icon: 'x', state: 'Dismissed' }],
  'Ready to accept': [{ label: 'Accept goal', icon: 'check', state: 'Accepted' }, { label: 'Dismiss goal', icon: 'x', state: 'Dismissed' }],
  Accepted: [], Dismissed: [],
} as const;
const goalActions = (s: keyof typeof goals) => goals[s] as ReadonlyArray<(typeof goals)[keyof typeof goals][number]>;
