import { FixtureTaskListRow } from '../task-execution.tsx';
import { createSignal, Show } from 'solid-js';
import {
  ActionMenu, Button, ContextPanel, CopyButton, DetailSection, Disclosure, EntityCode, EntityPicker, ErrorBanner,
  KvRow, SidePanel, Skeleton, TextField, type RelatedTask,
} from '../../../../../../src/index.ts';
import { taskReadContext } from '../routes.ts';
import { fleet, routes as oldRoutes } from '../context-fixture.ts';
import { actionNames, identity, projectName, type Action, type Actor, type Conversation } from './lifecycle-fixture.ts';

const alternateProfile = [
  { id: 'reviewer', label: 'Fleet reviewer', icon: 'bot' as const, sub: 'Sample eligible profile' },
];
type LinkedTask = RelatedTask & { state: 'waiting' };
const related: LinkedTask[] = [
  { id: 'related-198', code: 'T-FLT-8165', title: 'Fleet publisher socket recovery', state: 'waiting', href: '#/projects/FLT/tasks/T-FLT-8165' },
];
type Panel = Action | 'details' | '';

export function LifecycleMenu(p: {
  record: Conversation;
  actor: Actor;
  canRetry: boolean;
  pinned: boolean;
  setPinned: (pinned: boolean) => void;
  choose: (target: Panel, returnKey: string) => void;
}) {
  const readOnly = () => p.actor === 'viewer' ? 'Current access is read only' : undefined;
  return <span data-return="lifecycle-actions">
    <ActionMenu label="Actions" items={[
      { label: 'Details', icon: 'info', onClick: () => p.choose('details', 'lifecycle-actions') },
      { label: p.pinned ? 'Unpin' : 'Pin to navigation', icon: p.pinned ? 'pin-off' : 'pin', onClick: () => p.setPinned(!p.pinned) },
      { label: actionNames.retry, icon: 'rotate-ccw', disabledReason: readOnly() ?? (p.canRetry ? undefined : 'No retained last message in this example'), onClick: () => p.choose('retry', 'lifecycle-actions') },
      { label: actionNames.handoff, icon: 'bot', disabledReason: readOnly(), onClick: () => p.choose('handoff', 'lifecycle-actions') },
      { label: actionNames.fresh, icon: 'git-merge', disabledReason: readOnly() ?? (p.canRetry ? undefined : 'No retained context in this example'), onClick: () => p.choose('fresh', 'lifecycle-actions') },
      { label: actionNames.fork, icon: 'git-merge', disabledReason: readOnly(), onClick: () => p.choose('fork', 'lifecycle-actions') },
      ...(p.record.archived
        ? [{ label: actionNames.unarchive, icon: 'archive-restore' as const, disabledReason: readOnly(), onClick: () => p.choose('unarchive', 'lifecycle-actions') }]
        : []),
    ]} />
  </span>;
}

export function LifecycleWork(p: {
  record: Conversation;
  recipient: string;
  actor: Actor;
  panel: Panel;
  fromChild?: boolean;
  choose: (panel: Panel, returnKey: string) => void;
  dismiss: () => void;
  open: (route: string, key?: string) => void;
  execute: (action: Action, text: string) => void;
  status: string;
}) {
  const [profile, setProfile] = createSignal<string | null>(null);
  const [instruction, setInstruction] = createSignal('');
  const [confirm, setConfirm] = createSignal(false);
  const sameTarget = () => p.panel === 'retry' || p.panel === 'unarchive';
  const mutation = () => p.panel !== 'details' && p.panel !== '';
  const denied = () => p.actor === 'viewer' ? 'Current access is read only' : undefined;
  const act = () => p.panel as Action;
  const stage = () => p.panel === 'handoff' ? 'Fleet reviewer · sample profile' : 'Same profile · new conversation';
  const validReason = () => denied() ??
    (p.panel === 'handoff' && !profile() ? 'Pick a profile' : p.panel === 'fresh' && !instruction().trim() ? 'Enter the next instruction' : undefined);
  const cancel = () => { setConfirm(false); setProfile(null); p.dismiss(); };
  const done = () => {
    if (validReason()) return;
    setConfirm(false);
    p.execute(act(), instruction().trim());
    setInstruction('');
    setProfile(null);
  };
  return <>
    <Show when={p.record.state === 'failed'}>
      <section class="life-failure" aria-label="Failed run">
        <div class="life-failure-copy">
          <strong>The last run failed</strong>
          <span>{p.record.code === identity.failed ? 'Preparation failed: native account/session binding mismatch' : p.record.summary}</span>
          <Show when={denied()}><small>{denied()}</small></Show>
        </div>
        <span data-return="lifecycle-retry"><Button label="Retry" kind="primary" disabledReason={denied()} onClick={() => p.choose('retry', 'lifecycle-retry')} /></span>
      </section>
    </Show>
    <Show when={p.record.archived}>
      <div class="life-membership">
        <span>Archived</span>
        <span class="muted">{p.actor === 'viewer' ? 'Read-only access' : 'Archive membership is separate from your action access.'}</span>
        <span data-return="lifecycle-unarchive"><Button label="Unarchive" icon="archive-restore" kind="quiet" disabledReason={denied()}
          onClick={() => p.choose('unarchive', 'lifecycle-unarchive')} /></span>
      </div>
    </Show>
    <Show when={p.record.parent}>
      <DetailSection title="Lineage">
        <KvRow icon="git-merge" label="Source conversation" value={
          <span data-return="lineage-source"><Button label={p.record.parent!} onClick={() => p.open('/conversations/' + p.record.parent, 'lineage-source')} /></span>
        } />
        <KvRow label="Continuation" value={<span>{p.record.strategy === 'handoff' ? 'Context handoff · Fleet reviewer' : p.record.strategy === 'fresh' ? 'Fresh session with retained context' : 'Fork from the source'} · Simulation</span>} />
      </DetailSection>
    </Show>
    <Show when={p.panel === 'details'}>
      <section class="life-panel" tabindex="-1" data-return="lifecycle-panel" aria-label="Conversation details">
        <DetailSection title="Details" action={<Button label="Close details" icon="x" iconOnly kind="quiet" onClick={p.dismiss} />}>
          <KvRow icon="messages-square" label="Conversation" value={<EntityCode code={p.record.code} />} />
          <KvRow icon="folder-open" label="Scope" value={<span>{projectName(p.record.project)}</span>} />
          <KvRow label="Resolved recipient" value={<EntityCode code={p.recipient} />} />
          <CopyButton label="Copy conversation address" value={fleet + '/conversations/' + p.record.code} />
          <Disclosure summary="Related work">
            <Show when={p.record.code === identity.failed || p.record.code === identity.research}
              fallback={<p class="muted">{p.record.code === identity.bot ? 'Related work did not settle in the live sample.' : 'No related rows in this sample.'}</p>}>
              <p class="muted">Scoped task and run data. The example shows relationship fields.</p>
              <KvRow label="Task" value={<EntityCode code={p.record.code === identity.failed ? 'T-FLT-8165' : 'T-FLT-8137'} />} />
            </Show>
          </Disclosure>
        </DetailSection>
      </section>
    </Show>
    <Show when={mutation()}>
      <section class="life-panel life-action" tabindex="-1" data-return="lifecycle-panel" aria-label={actionNames[act()]}>
        <DetailSection title={actionNames[act()]}>
          <p class="muted">Simulation · Changes stay in this draft.</p>
          <KvRow label="Source" value={<EntityCode code={p.record.code} />} />
          <KvRow label={p.panel === 'unarchive' ? 'Destination' : 'Recipient'} value={
            p.panel === 'unarchive' ? <span>Active conversations</span>
              : p.panel === 'retry' ? <EntityCode code={p.recipient} />
              : <span>{p.panel === 'handoff' && !profile() ? 'Choose who receives the handoff' : stage()}</span>
          } />
          <Show when={p.panel === 'retry'}><p class="life-panel-copy">Replay the last message in the resolved conversation. Your current draft stays in the composer.</p></Show>
          <Show when={p.panel === 'fresh'}>
            <TextField label="Next instruction" value={instruction()} multiline onChange={setInstruction} />
            <p class="life-panel-copy">The new conversation carries the retained context and this instruction. The source stays available.</p>
          </Show>
          <Show when={p.panel === 'handoff'}>
            <EntityPicker label="Profile" nodes={alternateProfile} value={profile()} placeholder="Pick a profile" onChange={setProfile} />
            <p class="life-panel-copy">This example hands off retained context to a separate conversation. Your source draft stays here.</p>
          </Show>
          <Show when={p.panel === 'fork'}><p class="life-panel-copy">Create a separate conversation with the same starting context and a link back to this source.</p></Show>
          <Show when={p.panel === 'unarchive'}><p class="life-panel-copy">Return this conversation to the active catalogue. The transcript and draft stay here.</p></Show>
          <Show when={denied()}><p class="muted">{denied()}</p></Show>
          <div class="life-inline-actions">
            <Show when={confirm()} fallback={
              <Button label={p.panel === 'fresh' ? 'Start fresh' : 'Review ' + (sameTarget() ? p.panel : p.panel === 'handoff' ? 'handoff' : 'fork')}
                kind="primary" disabledReason={validReason()} onClick={() => setConfirm(true)} />
            }>
              <p class="life-confirm">Confirm {p.panel === 'fresh' ? 'fresh context' : p.panel} for {p.record.code}?</p>
              <Button label={p.panel === 'fresh' ? 'Confirm start fresh' : 'Confirm ' + p.panel} kind="primary" disabledReason={validReason()} onClick={done} />
            </Show>
            <Button label="Cancel" kind="quiet" onClick={cancel} />
          </div>
        </DetailSection>
      </section>
    </Show>
    <Show when={p.status}><div class="life-status" role="status">{p.status}</div></Show>
  </>;
}

export function LifecycleContext(p: { record: Conversation; reveal: number; open: (path: string, key?: string) => void; selected?: string; query: URLSearchParams; keep: () => (() => void) }) {
  const tasks = (): LinkedTask[] | undefined => p.record.code === identity.failed ? related
    : p.record.code === identity.research
      ? [{ id: 'navigation', code: 'T-FLT-8137', title: 'Research contextual navigation', state: 'waiting', href: '#' + oldRoutes.questionTask }]
      : undefined;
  return <SidePanel setting="session-context" name="context" label="Conversation context" lo={220} hi={420} defaultOpen={false} reveal={p.reveal} onLayout={p.keep}>
    {(where, close) => <ContextPanel
      tasks={tasks()}
      taskRow={task => {
        const key = 'context-task-' + task.code;
        const href = task.href + taskReadContext(p.query);
        return <div class="task-row-list" data-return={key}>
          <FixtureTaskListRow code={task.code} title={task.title} state={task.state} href={href}
            selected={p.selected === key} onOpen={() => p.open(href.slice(1), key)} />
        </div>;
      }}
      onHide={where === 'sheet' ? close : undefined}
      onOpen={path => p.open(path.replace(/^#/, ''))}
    />}
  </SidePanel>;
}

export function ConversationReadState(p: { kind: 'loading' | 'error' | 'missing' | 'denied'; onBack: () => void; onRetry: () => void }) {
  const title = () => ({
    loading: 'Opening conversation', error: 'Conversation did not load',
    missing: 'Conversation unavailable', denied: 'Access denied',
  })[p.kind];
  return <section class="life-read-state">
    <h2 tabindex="-1" data-return="heading">{title()}</h2>
    <Show when={p.kind !== 'loading'} fallback={<Skeleton rows={5} />}>
      <Show when={p.kind === 'error'} fallback={
        <p class="muted">{p.kind === 'denied'
          ? 'Your current access does not include this conversation. This example simulates an explicit role denial.'
          : 'Fleet could not find a conversation at this address. Check the link or return to the catalogue.'}</p>
      }><ErrorBanner text="The view response failed. Conversation state is unknown." onRetry={p.onRetry} /></Show>
    </Show>
    <Button label="Return to Conversations" icon="arrow-left" kind="quiet" onClick={p.onBack} />
  </section>;
}
