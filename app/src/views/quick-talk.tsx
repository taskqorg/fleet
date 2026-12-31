import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { Button, Composer, DetailHead, ErrorBanner } from '../../../packages/ui/src/index.ts';
import { authorizedDraftScope, createDraftPersistence, online, prepareSending, sendingId, talkDestination, unknownOutcome, useAlive, writeOnce, type Ops } from '../api.ts';
import { prefs, scopeIds } from '../prefs.ts';
import { useOp } from '../store.ts';

export const talkDraftTarget = { kind: 'project', id: 'talk', roleId: 'talk' } as const;

export const pmQuery = (project: string) => ({
  filter: { pmProject: project }, group: 'none', sort: '-activity', limit: 1,
} as const satisfies Ops['sessions_list']['request']);

type Bot = Ops['bot_list']['reply']['bots'][number];
type Recipient = { key: string; name: string; project: string; bot?: Bot };

export async function sendToBot(botId: string, text: string, signal: AbortSignal, onUnknown: () => void) {
  const scope = authorizedDraftScope({ kind: 'project', id: botId, roleId: 'talk-to-bot' });
  const requestId = sendingId(scope, text);
  try {
    const reply = await writeOnce('bot_run', { botId, text, requestId }, onUnknown, { signal });
    sendingId(scope, null, text);
    if (!reply.sessionId || reply.run?.state === 'failed') throw Error('The bot could not start.');
    return reply.sessionId;
  } catch (e) {
    if (!unknownOutcome(e) && !signal.aborted) sendingId(scope, null, text);
    throw e;
  }
}

export function QuickTalk(props: {
  project?: string; bot?: string | null; onClose?: () => void; onPreset?: () => void; onStarted: (id: string) => void;
  inlinePM?: { project: string; draftId: string; text: string; label: string; current: () => boolean };
}) {
  const projects = useOp('project_list', () => props.inlinePM ? null : {});
  const bots = useOp('bot_list', () => props.inlinePM ? null : scopeIds(false));
  const alive = useAlive();
  const [selected, select] = createSignal<string>();
  const [open, setOpen] = createSignal(false);
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  let root: HTMLElement | undefined;
  const focus = () => root?.querySelector('textarea')?.focus();
  onSettled(() => {
    const frame = root?.closest('.work-route');
    if (props.inlinePM || document.activeElement === frame || document.activeElement === document.body) focus();
  });

  const recipients = createMemo<Recipient[]>(() => [
    ...(projects.data?.projects ?? []).filter(p => !prefs.value.ignored.includes(String(p.id)) || p.id === props.project)
      .map(p => ({ key: 'pm:' + p.id, project: String(p.id), name: p.name + ' PM' })),
    ...(bots.data?.bots ?? []).map(bot => ({ key: 'bot:' + bot.id, name: bot.name, project: bot.projectId, bot })),
  ]);
  const target = () => {
    if (props.inlinePM) return { key: 'pm:' + props.inlinePM.project, name: props.inlinePM.label, project: props.inlinePM.project } satisfies Recipient;
    const picks = recipients();
    const picked = selected();
    if (picked) return picks.find(r => r.key === picked);
    if (props.bot) return picks.find(r => r.bot && (r.bot.id === props.bot || r.bot.code?.toUpperCase() === props.bot?.toUpperCase()));
    if (props.project) return picks.find(r => !r.bot && r.project === props.project);
  };
  const pm = useOp('sessions_list', () => {
    const r = target();
    return r && !r.bot ? pmQuery(r.project) : null;
  }, { revalidate: true });
  const presets = useOp('session_presets', () => {
    const r = target();
    return r && !r.bot && pm.data && !pm.data.sessions.length && !pm.error ? { projectId: r.project } : null;
  });
  const preset = () => presets.data?.presets.find(p => (p.role === 'pm' || p.profileId === 'pm') && !p.unavailable);
  const fresh = (read: { state: string; error: string | null; stale: boolean }) => read.state === 'current' && !read.error && !read.stale;
  const reason = () => {
    const r = target();
    if (!online.value) return 'Offline';
    if (props.inlinePM && !props.inlinePM.current()) return 'Release observation is unavailable or has changed';
    if (!r) return 'Choose a recipient';
    if (r.bot) return !fresh(bots) ? 'Bot unavailable' : r.bot.paused ? 'Bot paused' : undefined;
    if ((!props.inlinePM && !fresh(projects)) || pm.error) return 'Project manager unavailable';
    if (!pm.data || !fresh(pm)) return 'Checking the project manager';
    if (pm.data.sessions.length) return;
    if (!presets.data || !fresh(presets)) return presets.error ? 'Presets unavailable' : 'Loading presets';
    if (!preset()) return 'No available project manager preset';
  };
  const unknown = () => setError('Confirming send…');
  const sendPM = async (r: Recipient, text: string) => {
    const scope = authorizedDraftScope({ kind: 'project', id: r.project, roleId: 'quick-talk-pm' });
    let releaseDeliveryUnconfirmed = false;
    const onUnknown = () => {
      releaseDeliveryUnconfirmed = !!props.inlinePM;
      unknown();
    };
    const beforeSend = () => {
      if (props.inlinePM && !props.inlinePM.current()) throw Error('Release observation is unavailable or has changed');
    };
    try {
      let destination = talkDestination(scope, text);
      if (!destination) {
        const existing = (await pm.refresh()).sessions[0], selectedPreset = preset();
        if (target()?.key !== r.key || !online.value || (props.inlinePM && !props.inlinePM.current())) throw Error('Check the selected recipient and send again.');
        if (!existing && !selectedPreset) throw Error('No available project manager preset.');
        destination = talkDestination(scope, text, existing ? { sessionId: existing.id, code: existing.code } : { preset: selectedPreset!.id })!;
      }
      if ('sessionId' in destination) {
        const messageScope = authorizedDraftScope({ kind: 'session', id: destination.sessionId });
        const request = await prepareSending(messageScope, 'message_send', { sessionId: destination.sessionId, text });
        await writeOnce('message_send', request, onUnknown, { signal: alive, beforeSend });
        sendingId(messageScope, null, text);
        sendingId(scope, null, text);
        return destination.code ?? destination.sessionId;
      }
      const startScope = authorizedDraftScope({ kind: 'project', id: r.project, roleId: destination.preset });
      const request = await prepareSending(startScope, 'session_start', { projectId: r.project, preset: destination.preset, text });
      const reply = await writeOnce('session_start', request, onUnknown, { signal: alive, beforeSend });
      sendingId(startScope, null, text);
      sendingId(scope, null, text);
      return reply.sessionId;
    } catch (e) {
      if (!releaseDeliveryUnconfirmed && !unknownOutcome(e) && !alive.aborted) sendingId(scope, null, text);
      throw e;
    }
  };
  const send = async (text: string) => {
    const r = target(), blocked = reason();
    if (!r || blocked || busy()) throw Error(blocked ?? 'Sending');
    setBusy(true);
    setError('');
    try {
      const id = r.bot ? await sendToBot(r.bot.id, text, alive, unknown) : await sendPM(r, text);
      props.onStarted(id);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      throw e;
    } finally { setBusy(false); }
  };
  const draft = createMemo(() => createDraftPersistence(authorizedDraftScope(props.inlinePM
    ? { kind: 'project', id: props.inlinePM.project, roleId: 'service-release:' + props.inlinePM.draftId }
    : talkDraftTarget)));
  const initialDraft = props.inlinePM && !draft().read() ? { text: props.inlinePM.text, seq: 1 } : undefined;
  if (props.inlinePM) return <div ref={el => { root = el; }}>
    <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
    <Composer draftPersistence={draft()} placeholder={props.inlinePM.label}
      fill={initialDraft} sendDisabledReason={reason()} onSend={send} />
  </div>;
  const pick = (r: Recipient) => {
    select(r.key);
    setOpen(false);
    setError('');
    requestAnimationFrame(focus);
  };

  return <article ref={root} class="detail" data-ui="detail" data-initial-focus aria-label="Talk" tabindex={-1}>
    <DetailHead title="Talk" onClose={props.onClose} />
    <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
    <Show when={pm.error}><ErrorBanner text="Project manager unavailable." onRetry={pm.reload} /></Show>
    <Show when={presets.error}><ErrorBanner text="Presets unavailable." onRetry={presets.reload} /></Show>
    <Composer draftPersistence={draft()} placeholder={target()?.bot?.activeRunId ? 'Queue a message' : 'Write a message'}
      sendDisabledReason={reason()} onSend={send}
      target={<Button label={target()?.name ?? 'Choose recipient'} name="Choose recipient" icon="chevron-down"
        kind="quiet" expanded={open()} disabledReason={busy() ? 'Sending' : undefined} onClick={() => setOpen(!open())} />} />
    <Show when={target() && !target()?.bot && pm.data && fresh(pm)}>
      <p class="muted">{pm.data!.sessions.length ? 'Existing conversation' : preset() ? 'Starts a conversation' : ''}</p>
    </Show>
    <Show when={open()}>
      <Show when={projects.error}><ErrorBanner text="Projects unavailable." onRetry={projects.reload} /></Show>
      <Show when={bots.error}><ErrorBanner text="Bots unavailable." onRetry={bots.reload} /></Show>
      <ul class="live-list" aria-label="Recipients">
        <For each={recipients()}>{r => <li>
          <Button label={r.name} icon={r.bot ? 'bot' : 'messages-square'} kind="quiet" onClick={() => pick(r)} />
          <Show when={r.bot}>{bot => <span class="muted">{bot().paused ? 'Paused' : bot().activeRunId ? 'Working · queues messages' : 'Asleep'}</span>}</Show>
        </li>}</For>
        <li><Button label="New conversation with a preset" icon="plus" kind="quiet" onClick={props.onPreset} /></li>
      </ul>
    </Show>
  </article>;
}
