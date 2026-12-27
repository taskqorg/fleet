import { createEffect, createMemo, createSignal, For, Show } from 'solid-js';
import {
  AgeChip, Avatar, Button, Disclosure, Empty, EntityCode, ErrorBanner, FactCount, Icon,
  ListDetail, ListEnd, ProblemRow, Skeleton, StateBadge, type StateOf,
} from '../../../packages/ui/src/index.ts';
import type { JSX } from '@solidjs/web';
import { formatView, toPageParams, type View } from '../../../packages/view-url/view-url.ts';
import type { BotListItem } from '../../../contracts/generated/ops-bots.ts';
import type { SessionRow } from '../../../contracts/generated/ops.ts';
import { online, op, useAlive, writeOnce } from '../api.ts';
import { botAvatarState, botColor, botPicture } from '../bot-view.ts';
import { useOpPages } from '../op-pages.ts';
import { hasWorkOrigin, useLocation, workParent } from '../router.ts';
import { WorkReturn } from '../work-return.tsx';
import { useOp } from '../store.ts';
import { SessionView } from './session.tsx';

type Confirmation = { executionId?: string; label: string };
const title = (row: SessionRow) => row.title ?? 'New conversation';

export function BotConversations(props: { code: string; view: View }) {
  const bots = useOp('bot_list', {});
  const bot = createMemo(() => bots.status === 403 || bots.status === 404
    ? undefined : bots.data?.bots.find(b => b.code?.toUpperCase() === props.code.toUpperCase() || b.id === props.code));
  return <><Show when={hasWorkOrigin() && workParent('').startsWith('/library/bots/')}><WorkReturn parent="/library/bots" close={false} /></Show>
  <Show when={bot()?.id} keyed fallback={<article class="detail">
    <Show when={bots.data || bots.error} fallback={<Skeleton rows={5} />}>
      <ErrorBanner text={bots.error ? 'Could not load the bot.' : 'Bot unavailable.'} onRetry={bots.error ? bots.reload : undefined} />
    </Show>
  </article>}>{id => <BotWorkspace botId={id} bot={bot()!} view={props.view}
    writable={bots.state === 'current' && !bots.stale && !bots.error} reloadBot={bots.reload} />}</Show></>;
}

function BotWorkspace(props: { botId: string; bot: BotListItem; view: View; writable: boolean; reloadBot: () => void }) {
  const [, go] = useLocation();
  const signal = useAlive();
  const sessions = useOpPages<'sessions_list', SessionRow, SessionRow['sortKey']>('sessions_list', () => ({
    ...toPageParams(props.view, props.botId), group: 'attention', sort: '-activity', limit: 50,
  }), {
    page: result => ({ rows: result.sessions, next: Array.isArray(result.nextAfter) ? result.nextAfter : null }), after: after => ({ after }), key: row => row.id,
  });
  const checks = useOpPages('bot_runs', () => ({ botId: props.botId, quiet: true, limit: 50 }), {
    page: result => ({ rows: result.runs, next: result.nextAfter ?? null }), after: after => ({ after }), key: row => row.id,
  });
  const [automatic, setAutomatic] = createSignal<string>();
  const [busy, setBusy] = createSignal(false);
  const [notice, setNotice] = createSignal('');
  const [error, setError] = createSignal('');
  const [confirm, setConfirm] = createSignal<Confirmation>();
  let opener: HTMLElement | undefined;
  let listScroll: number | undefined;
  let workspace: HTMLElement | undefined;
  let newChat: HTMLElement | undefined;

  const first = () => {
    const row = sessions.first.error ? undefined : sessions.first.data?.sessions[0];
    return row?.code || row?.id;
  };
  createEffect(first, id => { if (id && !automatic()) setAutomatic(id); });
  const routeChat = () => props.view.extra?.chat;
  const selected = () => routeChat() === '' ? undefined : routeChat() ?? automatic() ?? first();
  const listOnly = () => props.view.extra?.pane === 'list';
  const url = (chat: string | undefined, pane?: 'list') => formatView({
    ...props.view, focus: undefined, extra: { ...props.view.extra, chat, pane },
  });
  const close = () => {
    const narrow = matchMedia('(max-width: 1100px)').matches;
    go(narrow ? url(selected(), 'list') : url(''), { replace: true });
  };
  createEffect(() => [listOnly(), routeChat() === ''] as const, ([list, closed], previous) => {
    if (!previous || (!list && !closed) || (list === previous[0] && closed === previous[1])) return;
    const frame = requestAnimationFrame(() => {
      const scroller = workspace?.querySelector<HTMLElement>('.split-list');
      if (scroller && listScroll !== undefined) scroller.scrollTop = listScroll;
      const target = opener?.isConnected ? opener
        : scroller?.querySelector<HTMLElement>('[aria-current="true"]') ?? newChat?.querySelector('button');
      target?.focus({ preventScroll: true });
    });
    return () => cancelAnimationFrame(frame);
  });
  createEffect(() => listOnly() ? undefined : selected(), (id, previous) => {
    if (!id || id === previous || !routeChat()) return;
    const frame = requestAnimationFrame(() =>
      workspace?.querySelector<HTMLElement>('.bot-detail')?.focus({ preventScroll: true }));
    return () => cancelAnimationFrame(frame);
  });
  const settings = () => '/library/bots/' + encodeURIComponent(props.bot.code || props.botId);
  const active = () => props.bot.activeRuns;
  const avatarState = () => props.bot.paused ? 'paused' : active().length ? 'working' : botAvatarState(props.bot);
  const stopLabel = () => active().length === 1 ? 'Stop' : 'Stop all';
  const disabled = () => !online.value ? 'Offline' : !props.writable ? 'Checking the bot' : busy() ? 'Action in progress' : undefined;
  const reload = () => { props.reloadBot(); sessions.first.reload(); checks.first.reload(); };

  async function act(action: 'pause' | 'new' | 'stop') {
    if (disabled()) return;
    setBusy(true);
    setError('');
    setNotice('');
    try {
      if (action === 'pause') {
        const paused = !props.bot.paused;
        await writeOnce('bot_pause', { botId: props.botId, paused }, () => setNotice('Confirming bot state…'), { signal });
        setNotice(paused ? 'Bot paused' : 'Bot resumed');
      } else if (action === 'new') {
        const response = await writeOnce('session_start', { botId: props.botId, requestId: crypto.randomUUID() },
          () => setNotice('Confirming new chat…'), { signal });
        setNotice('');
        go(url(response.sessionId));
      } else {
        const target = confirm();
        if (!target) return;
        if (target.executionId) {
          const result = await op('bot_stop', { botId: props.botId, expectedExecutionId: target.executionId }, { signal });
          setNotice(!result.stopped || result.stop?.detail === 'already_finished' ? 'This run has already ended'
            : result.stop?.outcome === 'proven' ? 'Run stopped' : 'Stop requested. Waiting for confirmation.');
        } else {
          const result = await op('bot_stop_all', { botId: props.botId }, { signal });
          const count = result.outcomes.length;
          const pending = result.outcomes.filter(({ stop }) => stop.outcome !== 'proven').length;
          setNotice(!count ? 'No active runs' : pending
            ? `Stop requested for ${count} runs. Awaiting confirmation for ${pending}.`
            : `${count} ${count === 1 ? 'run has' : 'runs have'} ended.`);
        }
      }
    } catch (cause) {
      setNotice('');
      setError(cause instanceof Error ? cause.message : 'The action could not be completed.');
    } finally {
      if (!signal.aborted) {
        reload();
        setBusy(false);
        setConfirm(undefined);
      }
    }
  }

  const activeLabel = () => {
    const run = active()[0];
    const row = sessions.pages.rows.find(r => r.id === run?.sessionId);
    return row ? title(row) : 'the active run';
  };
  const rows = () => sessions.pages.rows;
  const attention = (row: SessionRow) => row.sortKey[0] !== '4';
  const automated = (row: SessionRow) => row.origin === 'trigger' || row.origin === 'bot';
  const bucket = (name: string, items: SessionRow[], tail?: JSX.Element) =>
    <Show when={items.length || tail}><section class="bot-bucket" aria-label={name}>
      <h2>{name}</h2>
      <For each={items} keyed={row => row.id}>{row => {
        const reason = () => ({ '1': 'Question open', '2': 'Failed', '3': 'Running' })[String(row().sortKey[0])];
        const at = () => Date.parse(row().activityAt ?? '');
        return <div class={['bot-row', { 'bot-selected': selected() === row().id || selected() === row().code }]}>
          <a class="bot-row-open" href={url(row().code || row().id)} aria-current={(selected() === row().id || selected() === row().code) ? 'true' : undefined}
            onClick={event => {
              if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
              event.preventDefault();
              opener = event.currentTarget;
              listScroll = opener.closest('.split-list')?.scrollTop;
              go(url(row().code || row().id));
            }}>
            <StateBadge family="session" state={(reason() === 'Question open' ? 'waiting' : row().state) as StateOf<'session'>} compact />
            <span class="bot-row-main"><span>{title(row())}</span>
              <Show when={reason()}><span class="bot-row-meta">{reason()}</span></Show>
            </span>
          </a>
          <EntityCode code={row().code} id={row().id} kind="conversation" />
          <Show when={Number.isFinite(at())}><AgeChip t={at()} /></Show>
        </div>;
      }}</For>
      {tail}
    </section></Show>;

  return <section class="bot-operator" data-list-only={listOnly() ? 'true' : undefined} ref={el => { workspace = el; }} aria-label={props.bot.name + ' conversations'}>
    <ListDetail
      list={<>
        <div class="bot-strip" aria-label="Bot controls">
          <div class="bot-identity">
            <Avatar size="md" letter={props.bot.name} picture={botPicture(props.bot)} color={botColor(props.bot)} state={avatarState()} />
            <div><strong>{props.bot.name}</strong>
              <div class="bot-state">
                <Show when={props.bot.paused}>Paused</Show>
                <Show when={active().length}><FactCount kind="working" n={active().length} />{active().length === 20 ? 'or more active' : 'Running'}</Show>
                <Show when={!props.bot.paused && !active().length}>{!props.writable ? 'Checking state…' : avatarState() === 'waiting' ? 'Waiting for an answer' : avatarState() === 'failed' ? 'Last run failed' : 'Idle'}</Show>
              </div>
            </div>
          </div>
          <div class="bot-actions">
            <span ref={el => { newChat = el; }}><Button label="New chat" icon="plus" kind="primary" onClick={() => void act('new')} disabledReason={disabled()} /></span>
            <Button label={props.bot.paused ? 'Resume' : 'Pause'} icon={props.bot.paused ? 'play' : 'pause'} kind="quiet" disabledReason={disabled()} onClick={() => void act('pause')} />
            <Show when={active().length}>
              <Button label={stopLabel()} icon="square" kind="quiet" disabledReason={disabled()}
                onClick={() => setConfirm(active().length === 1 ? { executionId: active()[0].executionId, label: `Stop ${activeLabel()}?` } : { label: 'Stop all active runs?' })} />
            </Show>
            <a class="btn quiet" href={settings()} onClick={event => {
              if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
              event.preventDefault();
              go(settings(), { retainSource: true, opener: event.currentTarget });
            }}>Settings &amp; Runs <Icon name="chevron-right" /></a>
          </div>
        </div>
        <Show when={confirm()}>{target => <ProblemRow severity="warning" title={target().label}
          facts={target().executionId ? undefined : 'This stops every run active when you confirm.'}
          actions={[{ label: 'Keep running', onClick: () => setConfirm(undefined) }]}
          extraAction={<Button label="Confirm stop" kind="primary" disabledReason={disabled()} onClick={() => void act('stop')} />} />}</Show>
        <Show when={notice()}><p class="bot-notice" role="status">{notice()}</p></Show>
        <Show when={error()}><ErrorBanner text={error()} /></Show>
        <Show when={!sessions.first.data && !sessions.first.error}><Skeleton rows={5} /></Show>
        <Show when={sessions.first.error}><ErrorBanner text="Conversations could not be loaded." onRetry={sessions.first.reload} /></Show>
        <Show when={sessions.first.data && !rows().length && !checks.pages.size}><Empty text="No conversations for this bot yet." /></Show>
        {bucket('Needs attention', rows().filter(attention))}
        {bucket('Direct chats', rows().filter(row => !attention(row) && !automated(row)))}
        {bucket('Automated work', rows().filter(row => !attention(row) && automated(row)),
          checks.pages.size || checks.first.error ? <>
        <Show when={checks.first.error}><ErrorBanner text="Routine checks could not be loaded." onRetry={checks.first.reload} /></Show>
        <Show when={checks.pages.size}>
          <div class="bot-routine" aria-label="Routine automation checks">
            <Disclosure summary={<><Icon name="circle-check" /> No action needed <span class="num">{checks.pages.size}{checks.pages.done ? '' : '+'}</span></>}>
              <ul class="bot-checks"><For each={checks.pages.rows} keyed={run => run.id}>{run =>
                <li><span>{run().automation?.name ?? 'Routine check'}</span><AgeChip t={Date.parse(run().createdAt)} /></li>
              }</For></ul>
              <ListEnd pages={checks.pages} what="Routine checks" />
            </Disclosure>
          </div>
        </Show></> : undefined)}
        <ListEnd pages={sessions.pages} what="Conversations" />
      </>}
      detail={<Show when={selected()} keyed>{id => <div class="bot-detail" tabindex={-1}>
        <div class="bot-return">
          <Button label="Bot conversations" name="Return to bot conversations" icon="arrow-left" iconOnly kind="quiet" onClick={close} />
          <span>{props.bot.name}</span>
        </div>
        <SessionView id={id} frame="conversations" scopedBot={props.botId} onClose={close} />
      </div>}</Show>}
      idle={<article class="detail"><Empty text="Open a conversation or start a new chat." /></article>}
    />
  </section>;
}
