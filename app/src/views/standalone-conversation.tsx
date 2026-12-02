import { Match, Show, Switch, createMemo, createSignal, onSettled, useContext } from 'solid-js';
import { Composer, DetailHead, ErrorBanner, Skeleton } from '../../../packages/ui/src/index.ts';
import { authorizedDraftScope, createDraftPersistence, online, sendingId, unknownOutcome, useAlive, writeOnce } from '../api.ts';
import { isCode } from '../codes.ts';
import { RouteFrameContext, closeWork, useLocation, useSearch } from '../router.ts';
import { useOp } from '../store.ts';
import { WorkReturn, workFault } from '../work-return.tsx';
import { NewConversation } from './conversation-new.tsx';
import { SessionView } from './session.tsx';

export function StandaloneConversation(props: { id: string; home: boolean }) {
  const search = useSearch();
  const message = () => new URLSearchParams(search()).get('message') ?? undefined;
  return <>
    <WorkReturn parent={props.home ? '/home' : '/conversations'} />
    <SessionView id={props.id} frame={props.home ? 'home' : 'conversations'} message={message()} />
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
  const started = (id: string) => go('/conversations/' + encodeURIComponent(id), { replace: true });
  return <>
    <WorkReturn parent="/conversations" close={false} />
    <Switch fallback={<NewConversation initialProject={chosen() ?? null} noDefault={project() === '-'}
      talk={args().has('talk')} initialRole={args().get('role')} initialPreset={preset()} onClose={close} onStarted={started} />}>
      <Match when={project() && project() !== '-' && !chosen()}>
        <article class="detail" data-ui="detail" aria-label="New conversation">
          <DetailHead title="New conversation" onClose={close} />
          <Switch fallback={<Skeleton rows={2} />}>
            <Match when={projects.error}><ErrorBanner text={fault().text} onRetry={fault().retry ? projects.reload : undefined} /></Match>
            <Match when={projects.data}><ErrorBanner text="The selected project is unavailable." /></Match>
          </Switch>
        </article>
      </Match>
      <Match when={bot()} keyed>{id => <BotTalk id={id} project={chosen()} onClose={close} onStarted={started} />}</Match>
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
    if (!botId || !bot() || mismatch() || failed()) throw Error('The bot is unavailable.');
    const scope = authorizedDraftScope({ kind: 'project', id: botId, roleId: 'talk-to-bot' });
    const requestId = sendingId(scope, text);
    setError(null);
    try {
      const reply = await writeOnce('bot_run', { botId, text, requestId }, () => setError('Confirming send…'), { signal: alive });
      sendingId(scope, null, text);
      if (!reply.sessionId || reply.run?.state === 'failed') throw Error('The bot could not start.');
      props.onStarted(reply.sessionId);
    } catch (e) {
      if (!unknownOutcome(e)) sendingId(scope, null, text);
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
