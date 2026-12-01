import { closeTo } from '../system/navigation.ts';
import { problemDiscussion, problemDiscussionReturn } from '../system/problem-fixture.ts';
import { WorkControls } from '../steering/work-controls.tsx';
import { addressFor, linkedTask, scopeFor } from '../steering/paths.ts';
import { botConversationTarget, botTalkOrigin } from '../bot-entry/paths.ts';
import { quickExistingPm, quickPmCodePath, quickPmPath } from '../quick-fixture.ts';
import { botRunsPath } from '../bot-runs/paths.ts';
import { createEffect, createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Avatar, Button, Composer, CopyButton, EntityCode, Icon, ListDetail, PickMenu, StateBadge, TextRow,
  formatView, parseView, type ComposerPersistence, type EntityCardSource, type IconName, type View } from '../../../../../../src/index.ts';
import { fleet } from '../context-fixture.ts';
import { bookClose, bookCloseContext, bookCloseSearch, bookHasContextReturn, bookHasSearchReturn, bookGo, bookNavigate, historyChange, isLiveEntry } from '../routes.ts';
import { ConversationCatalogue, ConversationSummary } from './conversation-catalogue.tsx';
import { Hal0Overview } from './hal0-overview.tsx';
import { ConversationReadState, LifecycleContext, LifecycleMenu, LifecycleWork } from './conversation-lifecycle.tsx';
import { conversations, forkChildren, homeEntry, identity, lookupConversation, originNames, projectName, scenarioPaths,
  type Action, type Actor, type Conversation } from './lifecycle-fixture.ts';

type RouteLink = { path: string; label: string; icon?: IconName; meta?: string };
type Origin = { source: string; label: string };
type Point = { focus?: string; list: number; detail: number; selecting: boolean };
type Visit = { origin?: Origin; point?: Point; listScroll?: number; preserveFocus?: boolean };

const address = (path: string) => '#' + path;
const drafts = new Map<string, string>();
const [actor, setActor] = createSignal<Actor>('operator');
const [records, setRecords] = createSignal<Conversation[]>(conversations.slice());
const [pinned, setPinned] = createSignal<string[]>([identity.research]);

export const conversationEntries = [
  { path: scenarioPaths.list, label: 'Conversation catalogue', ids: ['DB-CONV-LIST'] },
  { path: scenarioPaths.failed, label: 'Failed conversation', ids: ['DB-CONV-FAILED'] },
  { path: scenarioPaths.archived, label: 'Archived conversation', ids: ['DB-CONV-ARCHIVED'] },
  { path: scenarioPaths.handoff, label: 'Handoff', ids: ['DB-CONV-HANDOFF-FORK'] },
  { path: '/conversations/C-FLT-8147?panel=fork', label: 'Fork', ids: ['DB-CONV-HANDOFF-FORK'] },
  { path: '/conversations/C-FLT-8147?panel=fresh', label: 'Fresh context', ids: ['DB-CONV-HANDOFF-FORK'] },
  { path: scenarioPaths.context, label: 'Conversation context', ids: ['DB-CONV-CONTEXT'] },
  { path: '/conversations/C-FLT-8147?panel=details', label: 'Conversation details', ids: ['DB-CONV-CONTEXT'] },
  { path: scenarioPaths.unavailable, label: 'Conversation unavailable', ids: ['DB-CONV-UNAVAILABLE'] },
  { path: scenarioPaths.denied, label: 'Conversation access denied', ids: ['DB-CONV-ACCESS-DENIED'] },
  { path: homeEntry, label: 'Conversation launcher in Home', ids: ['DB-HOME-CONVERSATION'] },
  { path: scenarioPaths.home, label: 'Same conversation in Home', ids: ['DB-HOME-CONVERSATION'] },
];

export function ConversationAccess() {
  return <PickMenu label="Preview access" icon="shield" value={actor()}
    options={ [['operator', 'Operator'], ['viewer', 'Read only']] } onChange={next => setActor(next === 'viewer' ? 'viewer' : 'operator')} />;
}

export const conversationCards: EntityCardSource = {
  useCard: ref => {
    const code = ref.code ?? ref.id ?? '';
    const row = code === problemDiscussion.code ? problemDiscussion : records().find(item => item.code === code) ?? lookupConversation(code);
    if (!row) return { data: null, error: 'This reference is outside the preview.' };
    return { data: { kind: 'conversation', id: row.code, code: row.code, title: row.title,
      projectId: row.project, path: '#/conversations/' + row.code, state: row.state, facts: [] }, error: null };
  },
  open: to => bookGo(to.slice(1)),
};

export default function ConversationPreview(p: { path: string }) {
  const path = () => p.path;
  const page = () => path().split('?')[0];
  const query = () => new URLSearchParams(path().split('?')[1]);
  const isCatalogue = () => page() === scenarioPaths.list;
  const homeThread = () => page() === scenarioPaths.home;
  const canonicalBot = () => botConversationTarget(page());
  const contextualDam = () => canonicalBot()?.scope === 'ARC';
  const quickPm = () => page() === quickPmPath || page() === quickPmCodePath;
  const pmRecord: Conversation = { ...quickExistingPm, project: 'archive', origin: 'person', activity: 0, created: 0,
    summary: 'Discuss the sample with the ARC PM.', synthetic: true };
  const talkEntry = () => isLiveEntry() && history.state?.quickTalkEntry === page();
  const visibleConversation = () => quickPm() ? pmRecord.code : canonicalBot()?.code ?? page().split('/').at(-1)?.toUpperCase() ?? '';
  const linkedProblemDiscussion = () => visibleConversation() === problemDiscussion.code;
  const selectedRecord = () => quickPm() ? pmRecord : linkedProblemDiscussion() ? problemDiscussion : records().find(item => item.code === visibleConversation()) ?? lookupConversation(visibleConversation());
  const isThread = () => !!selectedRecord() && !query().has('pilotRead') && query().get('pilot') !== 'denied';
  const title = () => canonicalBot()?.name ?? selectedRecord()?.title ?? 'Conversations';
  const listView = createMemo<View>(() => {
    const view = parseView(path());
    return view?.view === 'conversations' ? view : { view: 'conversations' };
  });
  const [selecting, setSelecting] = createSignal(false);
  const [contextReveal, setContextReveal] = createSignal(0);
  const [visit, setVisit] = createSignal<Visit>({});
  const origin = () => visit().origin;
  let typing = false;
  let scroll: HTMLElement | undefined;
  let frame = 0;
  const motion = (callback: () => void) => {
    cancelAnimationFrame(frame);
    frame = requestAnimationFrame(() => { frame = requestAnimationFrame(callback); });
  };
  onCleanup(() => cancelAnimationFrame(frame));

  const setMembership = (codes: string[], archived: boolean) => setRecords(list => list.map(record => codes.includes(record.code) ? { ...record, archived } : record));
  const setPins = (codes: string[], on: boolean) => setPinned(list => on ? [...new Set([...list, ...codes])] : list.filter(code => !codes.includes(code)));
  const draftKey = (value: string) => value.split('?')[0] === quickPmPath ? pmRecord.code : botConversationTarget(value.split('?')[0])?.code ?? value.match(/^\/(?:home|conversations)\/(C-[A-Z0-9-]+)(?:[?]|$)/i)?.[1]?.toUpperCase() ?? value;
  const saveDraft = (text: string) => drafts.set(draftKey(path()), text);
  const persistence = (): ComposerPersistence => {
    const key = draftKey(path());
    return {
      key, read: () => drafts.get(key) ?? '',
      write: text => { drafts.set(key, text); },
      clearIfUnchanged: text => { if (drafts.get(key) === text) drafts.delete(key); },
    };
  };
  const focusTarget = (key: string) => {
    const target = [...document.querySelectorAll<HTMLElement>(`.conversation-scene [data-return="${CSS.escape(key)}"]`)]
      .find(element => element.getClientRects().length);
    return target?.matches('a,button,input,textarea,[tabindex]') ? target
      : target?.querySelector<HTMLElement>('button,a,input,textarea,[tabindex]') ?? null;
  };
  const catalogueScroller = () => document.querySelector<HTMLElement>('.conversation-scene [data-lifecycle-list]');
  const keepScroll = () => {
    const previous = scroll?.scrollTop ?? 0;
    return () => { if (scroll?.isConnected) scroll.scrollTop = previous; };
  };
  const snapshot = (key?: string): Point => ({
    detail: scroll?.isConnected ? scroll.scrollTop : 0,
    list: catalogueScroller()?.scrollTop ?? 0,
    selecting: selecting(),
    focus: key ?? document.activeElement?.closest<HTMLElement>('[data-return]')?.dataset.return,
  });
  function savePoint(key?: string) {
    history.replaceState({ ...(isLiveEntry() ? history.state : {}), bookInstance: performance.timeOrigin,
      conversationVisit: { ...visit(), point: snapshot(key), preserveFocus: false } }, '');
  }
  createEffect(path, () => {
    const next: Visit = isLiveEntry() ? history.state?.conversationVisit ?? {} : {};
    setVisit(next);
    setSelecting(next.point?.selecting ?? !!listView().sel?.length);
    if (query().get('panel') === 'context') setContextReveal(n => n + 1);
    if (bookHasSearchReturn() || scopeFor(path()) && bookHasContextReturn() || next.preserveFocus || isLiveEntry() && history.state?.bookReturn?.panes) return;
    motion(() => {
      const point = next.point;
      const list = catalogueScroller();
      if (list && (point || next.listScroll !== undefined)) list.scrollTop = point?.list ?? next.listScroll ?? 0;
      const anchor = point?.focus ? focusTarget(point.focus) : null;
      if (isCatalogue()) (anchor ?? list)?.focus({ preventScroll: true });
      else {
        if (scroll?.isConnected) scroll.scrollTop = point?.detail ?? 0;
        (anchor ?? focusTarget('heading'))?.focus({ preventScroll: true });
      }
    });
  });
  function go(next: string, options?: { key?: string; launch?: boolean; draft?: string }) {
    if (next === path()) return;
    typing = false;
    if (options?.draft !== undefined) drafts.set(draftKey(next), options.draft);
    savePoint(options?.key);
    const origin = options?.launch ? { source: path(), label: isCatalogue() ? 'Conversations' : 'Source conversation ' + visibleConversation() } : undefined;
    bookGo(next, undefined, { conversationVisit: { origin, listScroll: isCatalogue() ? catalogueScroller()?.scrollTop : undefined } });
  }
  function updateList(patch: Partial<View>, textEdit = false) {
    const next = formatView({ ...listView(), ...patch, view: 'conversations' });
    if (next === path()) return;
    const nextVisit = { origin: origin(), preserveFocus: true };
    if (textEdit && typing) {
      history.replaceState({ ...history.state, conversationVisit: nextVisit }, '', address(next));
      historyChange();
    } else {
      savePoint();
      bookGo(next, undefined, { conversationVisit: nextVisit });
    }
    typing = textEdit;
  }
  const launchConversation = (code: string, key: string) => go(formatView({ ...listView(), focus: code }), { key, launch: true });
  const closeConversation = () => {
    if (bookCloseSearch()) return;
    if (talkEntry()) return bookClose('/live');
    if (linkedProblemDiscussion()) return closeTo(problemDiscussionReturn, 'card-conversation');
    const work = scopeFor(path());
    if (work) return bookCloseContext(work.copy ? addressFor(work.origin, work.layout) : '/conversations');
    const bot = canonicalBot();
    if (bot) {
      const state = history.state;
      // The adjoining history entry may survive a reload. Match the bot and the origin URL.
      if (state?.bookFrom === state?.botTalkOrigin && botTalkOrigin(state?.botTalkOrigin) === bot) history.back();
      else bookNavigate(bot.scope === 'ARC' ? bot.bot + '?tab=tasks' : bot.bot, { replace: true });
      return;
    }
    if (isLiveEntry() && history.state?.botRunsOrigin) return bookClose(botRunsPath);
    const { extra, ...view } = listView();
    const fallback = homeThread() ? homeEntry : formatView({ ...view, focus: undefined,
      extra: { ...extra, panel: undefined, pilot: undefined, pilotRead: undefined, message: undefined } });
    if (origin() || homeThread() && isLiveEntry() && history.state?.bookFrom === homeEntry) bookClose(fallback);
    else bookNavigate(fallback, { replace: true });
  };
  const takeReturn = (event: MouseEvent, close: () => void) => {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
    event.preventDefault();
    close();
  };
  const follow = (to: string, event: MouseEvent, key?: string) => takeReturn(event, () => go(to, { key }));

  const Link = (p: RouteLink & { returnKey?: string; selected?: boolean; row?: boolean }) => (
    <a class={['pilot-link', { 'pilot-row': !!p.row, 'is-selected': !!p.selected }]} href={address(p.path)}
      data-return={p.returnKey} aria-current={p.selected ? 'page' : undefined}
      onClick={e => follow(p.path, e, p.returnKey)}>
      <Show when={p.icon} keyed>{icon => <Icon name={icon} />}</Show>
      <span>{p.label}<Show when={p.meta}><small>{p.meta}</small></Show></span>
    </a>
  );
  const Header = (p: { context?: JSX.Element; eyebrow?: JSX.Element; badge?: JSX.Element; mark?: JSX.Element; actions?: JSX.Element }) => (
    <header class="pilot-heading">
      {p.context}
      <div class="pilot-heading-row">
        {p.mark}
        <div class="pilot-title">
          <h2 tabindex="-1" data-return="heading">{title()}</h2>
          <Show when={p.eyebrow}><div class="pilot-heading-facts">{p.eyebrow}</div></Show>
        </div>
        <Show when={p.badge}><div class="pilot-heading-badge">{p.badge}</div></Show>
        <Show when={p.actions}><div class="pilot-heading-actions">{p.actions}</div></Show>
      </div>
    </header>
  );
  const ThreadView = () => {
    const record = () => selectedRecord()!;
    const bot = visibleConversation() === identity.bot;
    const threadActor = () => contextualDam() ? 'viewer' : actor();
    const failed = visibleConversation() === identity.failed;
    const work = scopeFor(path());
    let workThread: HTMLDivElement | undefined;
    onSettled(() => {
      if (!workThread || !work) return;
      const thread = workThread;
      let followTail = !bookHasContextReturn();
      const showLatest = () => {
        if (followTail) thread.scrollTop = thread.scrollHeight;
      };
      const remember = () => { followTail = thread.scrollHeight - thread.scrollTop - thread.clientHeight < 48; };
      const size = new ResizeObserver(showLatest);
      size.observe(thread);
      thread.addEventListener('scroll', remember, { passive: true });
      showLatest();
      return () => { size.disconnect(); thread.removeEventListener('scroll', remember); };
    });
    const panelChoices = ['retry', 'handoff', 'fresh', 'fork', 'unarchive', 'details'] as const;
    type ThreadPanel = typeof panelChoices[number] | '';
    const requested = query().get('panel');
    const [panel, setPanel] = createSignal<ThreadPanel>(panelChoices.find(value => value === requested) ?? '');
    const [actionStatus, setActionStatus] = createSignal('');
    let actionFrom = 'lifecycle-actions';
    const choose = (target: ThreadPanel, key: string) => {
      actionFrom = key;
      setPanel(target);
      motion(() => focusTarget('lifecycle-panel')?.focus());
    };
    const dismiss = () => {
      setPanel('');
      motion(() => focusTarget(actionFrom)?.focus({ preventScroll: true }));
    };
    const simulate = (action: Action, text: string) => {
      if (threadActor() !== 'operator') return;
      if (action === 'retry' || action === 'unarchive') {
        if (action === 'retry') {
          setRecords(list => list.map(row => row.code === record().code ? { ...row, state: 'preparing', summary: 'Retry prepared in preview' } : row));
          setActionStatus('Simulation · Retry staged for ' + targetCode() + '. Your draft stays here.');
        } else {
          setMembership([record().code], false);
          setActionStatus('Simulation · This conversation returned to Active.');
        }
        setPanel('');
        motion(() => (focusTarget(actionFrom) ?? focusTarget('heading'))?.focus({ preventScroll: true }));
        return;
      }
      const child = forkChildren.find(row => row.strategy === action);
      if (!child) return;
      setRecords(list => list.some(row => row.code === child.code) ? list : [...list, child]);
      setPanel('');
      go('/conversations/' + child.code, { key: 'lifecycle-actions', launch: true, draft: text ? 'Next instruction · ' + text : undefined });
    };
    const [draftStatus, setDraftStatus] = createSignal('');
    const targetCode = visibleConversation;
    return <>
      <Header mark={<Avatar letter={linkedProblemDiscussion() ? 'S' : canonicalBot()?.name ?? (bot ? 'HAL0' : 'Fleet')} tone={linkedProblemDiscussion() ? 'neutral' : 'success'} size="lg" />}
        eyebrow={<><EntityCode kind="conversation" code={visibleConversation()} form="code" />
          <Show when={!linkedProblemDiscussion()} fallback={<span class="muted">Sample duty bot · read only</span>}>
            <Link path={record().project === 'archive' ? '/projects/ARC' : '/projects/FLT'} label={projectName(record().project)} icon="folder-open" />
            <span class="muted">Started by {originNames[record().origin]}</span>
          </Show>
          </>}
        badge={<StateBadge family="session" state={record().state} />}
        actions={<>
          <Show when={!linkedProblemDiscussion()}>
            <CopyButton label="Copy conversation link" value={fleet + page()} iconOnly />
            <LifecycleMenu record={record()} actor={threadActor()} pinned={pinned().includes(record().code)}
              setPinned={on => setPins([record().code], on)} canRetry={failed || bot} choose={choose} />
          </Show>
          <Button label={talkEntry() ? 'Close conversation and return to Talk to' : work ? 'Close work conversation' : canonicalBot() ? 'Close conversation and return to ' + canonicalBot()!.name : homeThread() ? 'Return to Home' : origin() ? 'Return to ' + origin()!.label : 'Close conversation'}
            icon={!talkEntry() && !work && !canonicalBot() && (homeThread() || origin()) ? 'arrow-left' : 'x'} iconOnly onClick={closeConversation} />
        </>} />
      <div class="pilot-body pilot-thread" ref={el => { if (work) workThread = el; }} data-steering-thread={work ? true : undefined}>
        <Show when={!linkedProblemDiscussion()}>
          <LifecycleWork record={record()} recipient={targetCode()} actor={threadActor()} panel={panel()}
            status={actionStatus()} choose={choose} dismiss={dismiss} execute={simulate}
            open={(to, key) => go(to, { key, launch: !!key })} />
        </Show>
        <Show when={origin() && !homeThread()}>
          <p class="pilot-source"><span>Opened from</span><a class="pilot-link" href={address(origin()!.source)}
            onClick={e => takeReturn(e, closeConversation)}>{origin()!.label}</a></p>
        </Show>
        <Show when={bot}><Hal0Overview go={(to, key) => go(to, { key })} /></Show>
        <Show when={!bot}><div class="pilot-transcript" data-steering-transcript={work ? true : undefined}>
          <Show when={work && !work.copy}><TextRow quiet who="operator" markdown="Verify the handoff packet before the next review." />
            <TextRow quiet who="agent" markdown="I’ll keep the independent draft open for the task integrator." /></Show>
          <Show when={failed} fallback={<TextRow quiet who="agent" markdown={contextualDam() ? 'Read-only preview of the ARC PM conversation.' : record().summary || record().title} />}>
            <TextRow quiet who="operator" markdown="Check the publisher socket under coordinator isolation and retain evidence." />
            <TextRow quiet who="agent" markdown="The independent review completed. The next preparation stopped before the intended session could start." />
            <TextRow quiet who="agent" markdown="The previous evidence is still available. Check the resolved recipient before retrying the last message." />
          </Show>
        </div></Show>
        <Show when={work}>{scope => <WorkControls scope={scope()} canOperate={actor() === 'operator'} />}</Show>
      </div>
      <Show when={!linkedProblemDiscussion()}><div class={['pilot-compose', { 'steering-compose': !!work }]} data-return="composer">
        <div class="pilot-compose-to">
          <span class="muted">Reply or ask</span>
          <strong>{canonicalBot()?.name ?? (bot ? 'HAL0' : 'Conversation')}</strong>
          <EntityCode kind="conversation" code={targetCode()} />
        </div>
        <Composer draftPersistence={persistence()}
          placeholder={bot ? 'Draft a message to HAL0' : 'Draft a reply or question'}
          disabledReason={threadActor() === 'viewer' ? 'Current access is read only' : undefined}
          onSend={text => {
            saveDraft(text);
            setDraftStatus('Simulation only. Your draft stays in the composer.');
            return Promise.reject(new Error('No live message was sent.'));
          }}
        />
        <Show when={draftStatus() || threadActor() === 'viewer'}>
          <p class="pilot-compose-note" role="status">{draftStatus() || 'Current access is read only.'}</p>
        </Show>
      </div></Show>
    </>;
  };
  const testLinks = [
    { path: scenarioPaths.failed, label: 'Failed' }, { path: scenarioPaths.archived, label: 'Archived' },
    { path: scenarioPaths.handoff, label: 'Handoff' }, { path: scenarioPaths.context, label: 'Context' },
    { path: scenarioPaths.unavailable, label: 'Unavailable' }, { path: scenarioPaths.denied, label: 'Access denied' },
    { path: homeEntry, label: 'Home entry' }, { path: '/conversations?pilotList=loading', label: 'List loading' },
    { path: '/conversations?pilotList=error', label: 'List error' }, { path: '/conversations?q=missing-example-227', label: 'Empty search' },
  ];
  const Cases = () => <div class="life-cases"><For each={testLinks}>{item => <Link {...item} returnKey={'case-' + item.label} />}</For></div>;
  const LiveCatalogue = () => <ConversationCatalogue view={listView()} rows={records()} actor={actor()} pinned={pinned()} selecting={selecting()}
    setSelecting={setSelecting} patch={updateList} endTyping={() => { typing = false; }} launch={launchConversation}
    pin={setPins} archive={setMembership} cases={<Cases />} />;
  const CatalogSummary = () => <ConversationSummary rows={records()} view={listView()} launch={launchConversation} />;

  const Body = (screen: { route: string }) => {
    if (isThread()) return <ThreadView />;
    const sample = new URLSearchParams(screen.route.split('?')[1]).get('pilotRead');
    const kind = query().get('pilot') === 'denied' ? 'denied' : sample === 'loading' ? 'loading' : sample === 'error' ? 'error' : 'missing';
    return <ConversationReadState kind={kind} onBack={closeConversation}
      onRetry={() => bookNavigate(formatView({ ...listView(), extra: { ...listView().extra, pilotRead: undefined } }), { replace: true })} />;
  };

  return <div class={['pilot-shell pilot-root conversation-scene', { 'life-home': homeThread() || linkedProblemDiscussion() }]} data-conversation-preview>
    <ListDetail list={homeThread() || linkedProblemDiscussion() ? null : <LiveCatalogue />}
      idle={isCatalogue() ? <CatalogSummary /> : undefined}
      detail={isCatalogue() ? undefined :
      <article class={['pilot-work', { 'life-work': isThread() }]} data-ui="detail" aria-label={title()}>
        <div class="pilot-scroll" ref={el => { scroll = el; }} data-pilot-scroll>
          <Show when={path()} keyed>{current => <Body route={current} />}</Show>
        </div>
        <Show when={isThread() && !linkedProblemDiscussion()}><LifecycleContext record={selectedRecord()!}
          reveal={query().get('panel') === 'context' ? contextReveal() : 0} open={(to, key) => go(to, { key })}
          selected={visit().point?.focus} query={query()} keep={keepScroll} /></Show>
      </article>} />
  </div>;
}
