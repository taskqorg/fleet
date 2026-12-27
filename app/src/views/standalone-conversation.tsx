import { Match, Show, Switch, createMemo, createSignal, onSettled, useContext } from 'solid-js';
import { Button, Composer, DetailHead, DetailSection, DropZone, ErrorBanner, Skeleton } from '../../../packages/ui/src/index.ts';
import { AccessChanged, authorizedDraftScope, createDraftPersistence, online, prepareSending, sendingId, submissionKey, unknownOutcome, useAlive, writeOnce } from '../api.ts';
import { botChangeDraft } from '../bot-conversation-route.ts';
import { isCode } from '../codes.ts';
import { RouteFrameContext, closeWork, useLocation, useSearch } from '../router.ts';
import { useOp } from '../store.ts';
import { useAttachments } from '../uploads.ts';
import { access } from '../access.ts';
import { WorkReturn, workFault } from '../work-return.tsx';
import { QuickTalk, sendToBot } from './quick-talk.tsx';
import { NewConversation } from './conversation-new.tsx';
import { EffortChoice, effortName, SessionView } from './session.tsx';

export function StandaloneConversation(props: { id: string }) {
  const search = useSearch();
  const message = () => new URLSearchParams(search()).get('message') ?? undefined;
  return <>
    <WorkReturn parent="/conversations" />
    <Show when={history.state?.talkSent === props.id}><p role="status" class="muted">Message sent</p></Show>
    <SessionView id={props.id} frame="conversations" message={message()} />
  </>;
}

export function StartConversation() {
  const search = useSearch(), [, go] = useLocation();
  const args = createMemo(() => new URLSearchParams(search()));
  const project = () => args().get('in');
  const preset = () => args().get('preset');
  const bot = () => preset() || args().get('role') ? null : args().get('bot');
  const projects = useOp('project_list', () => project() && project() !== '-' ? {} : null);
  const chosen = createMemo(() => {
    const match = projects.data?.projects.find(p => p.id === project() || String(p.code ?? '').toUpperCase() === project()?.toUpperCase());
    return typeof match?.id === 'string' ? match.id : undefined;
  });
  const fault = () => workFault('Project selection', projects.status);
  const close = () => closeWork('/conversations');
  const frame = useContext(RouteFrameContext);
  onSettled(() => {
    const escape = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || event.defaultPrevented || !frame?.active()) return;
      if (event.target instanceof Element && event.target.closest('dialog, [role=menu], [role=combobox], [role=listbox], [popover]')) return;
      if (document.querySelector('dialog[open], [popover]:popover-open')) return;
      close();
    };
    addEventListener('keydown', escape);
    return () => removeEventListener('keydown', escape);
  });
  const quick = () => args().has('talk') && !preset() && !args().get('role');
  const started = (id: string) => go('/conversations/' + encodeURIComponent(id), {
    replace: true, state: quick() || args().has('talkDraft') ? { talkSent: id } : undefined,
  });
  return <>
    <WorkReturn parent="/conversations" close={false} />
    <Switch fallback={<NewConversation initialProject={chosen() ?? null} noDefault={project() === '-'}
      talk={args().has('talk')} keepTalkDraft={args().has('talkDraft')} initialRole={args().get('role')} initialPreset={preset()} onClose={close} onStarted={started} />}>
      <Match when={project() && project() !== '-' && !chosen()}>
        <article class="detail" data-ui="detail" aria-label="New conversation">
          <DetailHead title="New conversation" onClose={close} />
          <Switch fallback={<Skeleton rows={2} />}>
            <Match when={projects.error}><ErrorBanner text={fault().text} onRetry={fault().retry ? projects.reload : undefined} /></Match>
            <Match when={projects.data}><ErrorBanner text="The selected project is unavailable." /></Match>
          </Switch>
        </article>
      </Match>
      <Match when={quick()}><QuickTalk project={chosen()} bot={bot()} onClose={close} onStarted={started}
        onPreset={() => {
          const next = new URLSearchParams(args());
          next.delete('talk');
          next.delete('bot');
          next.set('talkDraft', '1');
          go('/conversations/new' + (next.size ? '?' + next : ''), { replace: true });
        }} /></Match>
      <Match when={bot()} keyed>{id => <Show when={args().has('separate')} fallback={<BotTalk id={id} project={chosen()} onClose={close} onStarted={started} />}>
        <SeparateBotChat id={id} project={chosen()} onClose={close} onStarted={started} />
      </Show>}</Match>
    </Switch>
  </>;
}

function BotTalk(props: { id: string; project?: string; onClose: () => void; onStarted: (id: string) => void }) {
  const named = isCode(props.id);
  const resolved = useOp('entity_resolve', () => named ? { code: props.id } : null);
  const id = () => named ? resolved.data?.type === 'B' ? resolved.data.id : undefined : props.id;
  const read = useOp('bot_get', () => id() ? { botId: id()! } : null);
  const bot = () => read.status === 403 || read.status === 404 ? undefined : read.data?.bot;
  const project = useOp('project_list', {});
  const alive = useAlive();
  const [error, setError] = createSignal<string | null>(null);
  const failed = () => resolved.error ? resolved : read.error ? read : undefined;
  const fault = () => workFault('Bot', failed() ? failed()!.status : 404);
  const mismatch = () => !!props.project && bot()?.projectId !== props.project;
  const send = async (text: string) => {
    const botId = id();
    if (!botId || !bot() || !online.value || read.state !== 'current' || mismatch() || failed()) throw Error('The bot is unavailable.');
    setError(null);
    try {
      props.onStarted(await sendToBot(botId, text, alive, () => setError('Confirming send…')));
    } catch (e) {
      setError(e instanceof Error ? e.message : 'The bot could not start.');
      throw e;
    }
  };
  return <article class="detail" data-ui="detail" aria-label="Talk to bot">
    <DetailHead title={bot()?.settings.name ?? 'Talk to bot'} onClose={props.onClose} />
    <Switch fallback={<Skeleton rows={2} />}>
      <Match when={failed() || (resolved.data && !id())}><ErrorBanner text={fault().text} onRetry={fault().retry ? failed()?.reload : undefined} /></Match>
      <Match when={mismatch() && bot()}><ErrorBanner text="The bot is unavailable in the selected project." /></Match>
      <Match when={bot()} keyed>{target => <>
        <Show when={project.data?.projects.find(p => p.id === target.projectId)?.name}>{name => <p class="muted">{name()}</p>}</Show>
        <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
        <Composer placeholder={target.activeRunId ? 'Queue a message' : 'Send a message'}
          draftPersistence={createDraftPersistence(authorizedDraftScope({ kind: 'project', id: target.id, roleId: 'talk-to-bot' }))}
          disabledReason={!online.value ? 'offline' : undefined} onSend={send} />
      </>}</Match>
    </Switch>
  </article>;
}


function SeparateBotChat(props: { id: string; project?: string; onClose: () => void; onStarted: (id: string) => void }) {
  const read = useOp('bot_get', { botId: props.id }, { revalidate: true });
  const target = () => read.state === 'current' && !read.error && !read.stale ? read.data?.bot : undefined;
  const profiles = useOp('profiles_list', () => target() ? {} : null);
  const files = useAttachments(() => ({ projectId: target()?.projectId }));
  const alive = useAlive();
  const [error, setError] = createSignal('');
  const [open, setOpen] = createSignal(false);
  const [effort, setEffort] = createSignal<{ generation: number; profile: string; value?: string }>();
  const chosen = () => effort()?.generation === access.value.generation && effort()?.profile === target()?.settings.profileId ? effort()?.value : undefined;
  const change = () => botChangeDraft(props.id);
  const scope = () => authorizedDraftScope({ kind: 'project', id: props.id, roleId: 'new-chat-with-bot' }, change()?.source);
  const draft = createMemo(() => access.value.identity ? createDraftPersistence(scope()) : undefined);
  const fill = createMemo(() => {
    const persistence = draft(), request = change();
    if (!target() || !request || !persistence) return;
    try {
      return { text: persistence.read() || request.text, seq: access.value.generation };
    } catch {
      // The shared composer reports a draft read failure. Do not overwrite an unread draft.
      return undefined;
    }
  });
  const reason = () => !online.value ? 'Offline'
    : read.error ? 'Bot unavailable' : !target() ? 'Checking the bot'
    : read.data?.canEdit === false ? 'This account can only read this bot'
    : props.project && props.project !== target()?.projectId ? 'The bot is outside the selected project' : undefined;
  let panelRoot: HTMLElement | undefined;
  const close = () => {
    setOpen(false);
    queueMicrotask(() => panelRoot?.querySelector<HTMLElement>('[data-fact="model"]')?.focus({ preventScroll: true }));
  };
  const send = async (text: string) => {
    const bot = target(), selected = chosen(), draftScope = scope();
    if (!bot || reason()) throw Error(reason() ?? 'Bot unavailable');
    setError('');
    let key: string | undefined;
    try {
      const attachments = await files.ready();
      if (bot.id !== target()?.id || bot.settings.profileId !== target()?.settings.profileId || selected !== chosen() || reason()) {
        throw Error('The bot or effort changed. Review the settings and send again.');
      }
      const body = { botId: bot.id, projectId: bot.projectId, text, attachments,
        ...(selected ? { effort: selected, firstTurnEffortOnly: true } : {}),
      };
      key = submissionKey(body);
      const request = await prepareSending(draftScope, 'session_start', body);
      if (request.effort !== body.effort || request.firstTurnEffortOnly !== body.firstTurnEffortOnly || request.projectId !== body.projectId) {
        key = undefined;
        throw Error('This draft has an unresolved send with different settings. Restore those settings to retry.');
      }
      const reply = await writeOnce('session_start', request, () => setError('Confirming send…'), { signal: alive });
      sendingId(draftScope, null, key);
      files.clear(attachments);
      props.onStarted(reply.sessionId);
    } catch (e) {
      if (key && !(e instanceof AccessChanged) && !alive.aborted && !unknownOutcome(e)) sendingId(draftScope, null, key);
      setError(e instanceof Error ? e.message : 'The bot could not start.');
      throw e;
    }
  };
  return <article class="detail new-conversation" data-ui="detail" aria-label="New conversation">
    <DetailHead title={target() ? `New chat with ${target()!.settings.name}` : 'New conversation'} onClose={props.onClose} />
    <Show when={error() || read.error}>{text => <ErrorBanner text={text()} />}</Show>
    <DropZone onFiles={files.add} disabledReason={reason()}>
      <div class="sv-composer" ref={el => { panelRoot = el; }} onKeyDown={event => {
        if (event.key === 'Escape' && open()) { event.stopPropagation(); close(); }
      }}>
        <Show when={open() && target()}>
          {bot => <DetailSection title="Switch profile, model or effort">
            <EffortChoice options={profiles.data?.profileEfforts?.[bot().settings.profileId]} value={chosen()}
              onChange={value => setEffort({ generation: access.value.generation, profile: bot().settings.profileId, value })} />
            <Button label="Apply" kind="primary" onClick={close} />
          </DetailSection>}
        </Show>
        <Composer placeholder="Message" disabledReason={reason()} draftPersistence={draft()} fill={fill()} onSend={send}
          onAttach={files.add} attachments={files.items} onRemoveAttachment={files.remove}
          chips={target() ? [{ key: 'model', icon: 'bot', label: chosen() ? `${effortName(chosen()!)} effort override` : target()!.settings.profileId,
            tip: 'Switch profile, model or effort', onClick: () => setOpen(v => !v) }] : []} />
      </div>
    </DropZone>
  </article>;
}
