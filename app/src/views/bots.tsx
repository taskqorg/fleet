// A persistent bot's definition in Library (pages/library.md, Bots root): runtime controls, automations, tasks, runs and
// settings. Its open questions show on Home; its cost is a purpose on System > Spend (OR-54).
import { For, Match, Show, Switch, createEffect, createMemo, createSignal, useContext, untrack } from 'solid-js';
import { closeWork, RouteFrameContext, useLocation, useWorkSelection } from '../router.ts';
import { botReturnView } from '../bot-conversation-route.ts';
import {
  Ago, Avatar, Button, Choice, ConfigurationFacts, ConfigurationSource, DataTable, DiffRow, FactCount, Fact, Icon, InheritedRows, FilterBar, ListFrame, matchSearch, DetailSection, Empty, EntityCode, EntityPicker, ErrorBanner,
  KvRow, ListEnd, PolicyObservation, ProblemRow, RunHistoryRow, SearchField, Skeleton, StateBadge, TabBar, TextField, states as uiStates, causeOf, type Pager,
  type StateOf,
} from '../../../packages/ui/src/index.ts';
import { online, OpError, writeOnce, useAlive, type Ops } from '../api.ts';
import {
  BOT_TABS, botAvatarState, botPicture, botColor, botStatusBadge, classifyBotTaskBucket, filterBotRuns, filterBotTasks, reasonLabel, serverRunFilter, sourceLabel, wakeLabel,
  type BotRunFilter, type BotTab, type BotTaskBucket,
  pausedLine,
} from '../bot-view.ts';

const VALID_BOT_RUN_STATES = new Set<string>(Object.keys(uiStates.botRun));
const VALID_TASK_STATES = new Set<string>(Object.keys(uiStates.task));
const asBotRunState = (s: string | null | undefined): StateOf<'botRun'> =>
  s && VALID_BOT_RUN_STATES.has(s) ? (s as StateOf<'botRun'>) : 'queued';
const asTaskState = (s: string): StateOf<'task'> | undefined =>
  VALID_TASK_STATES.has(s) ? (s as StateOf<'task'>) : undefined;
import { canonical, useOp } from '../store.ts';
import { reapplyConfigurationEdits, useConfigurationDraft } from '../configuration-draft.ts';
import { usePins } from '../prefs.ts';
import { PIN_LISTS } from '../rail-pinned.ts';
import { useSearchBox } from '../url.ts';
import { targetUrl } from '../routes.ts';
import { formatView } from '../../../packages/view-url/view-url.ts';
import { useOpPages } from '../op-pages.ts';
import { parseMs as ms } from '../task-facts.ts';
import { projectFacetPath } from './project-overview.tsx';
import { BotAutomations } from './bot-automations.tsx';
import { botChangeComposer } from '../bot-conversation-route.ts';
import { BotAvatarField, BotIdentityField } from './bot-avatar.tsx';

type Bot = Ops['bot_get']['reply']['bot'];
type Settings = Bot['settings'];
type BotRun = Ops['bot_runs']['reply']['runs'][number];
/** A failed or cancelled run's cause in words (formats.md); a finished run that carries a problem did not fail. */
const runCause = (r: BotRun) => r.state === 'failed' || r.state === 'cancelled' ? causeOf(r.failure, r.problem) : undefined;
type BotTask = Ops['bot_tasks']['reply']['tasks'][number];

/** The Overview hero's state line, in the words of the avatar's light (controls/avatar.md). */
const botAvatarWords = { asleep: 'Asleep', working: 'Working now', waiting: 'Waiting for you', failed: 'Last run failed', paused: 'Paused' } as const;

const blank: Settings = { name: '', purpose: '', profileId: '', instructions: '', soul: '' };
/** A bot's Library route: its D17 code (B-FLT-1), else its id. */
export const botPath = (b: { id: string; code?: string | null }) => '/library/bots/' + encodeURIComponent(b.code || b.id);
const path = (b: { id: string; code?: string | null }) => botPath(b);


export function BotCreateForm(props: {
  projects: { id: string; label: string; icon: 'folder-open' }[]; onClose: () => void; onSaved: (bot: Bot) => void;
}) {
  return (
    <article class="detail" data-ui="detail" tabindex={-1} aria-label="New bot">
      <header class="detail-h">
        <h2 class="detail-title">New bot</h2>
        <Button label="Close" icon="x" iconOnly onClick={() => props.onClose()} />
      </header>
      <BotSettingsForm onSaved={props.onSaved} projects={props.projects} />
    </article>
  );
}

export function BotDetail(props: {
  bot: Bot;
  waiting?: Ops['bot_get']['reply']['waiting'];
  model?: Ops['bot_get']['reply']['model'];
  canEdit?: boolean;
  botReadStale: boolean;
  projectNames: Map<string, string>;
  projects: { id: string; label: string; icon: 'folder-open' }[];
  onClose: () => void;
  onReload: () => void;
  suspended?: boolean;
  search?: string;
}) {
  const [, go] = useLocation();
  // The bot's pin (nav-rail.md, Pinned): its Library pin, also the navigation's Pinned zone.
  const pins = usePins(PIN_LISTS.bots);
  const params = createMemo(() => new URLSearchParams(props.search));
  let pane: HTMLElement | undefined;
  const tree = () => pane?.closest('[data-ui=list-detail]')?.querySelector<HTMLElement>('[data-ui=catalogue-tree] .vl');
  const work = () => pane?.closest('main');
  const botRef = () => props.bot.code || props.bot.id;
  const conversations = () => formatView({ view: 'conversations', bot: botRef() });
  const restoreOpener = () => {
    if (props.suspended || !pane?.isConnected) return;
    const originView = botReturnView();
    pane.querySelector<HTMLElement>('[data-return-key="bot-conversations"]')?.focus({ preventScroll: true });
    if (!originView) return;
    pane.scrollTop = originView.detail;
    const list = tree();
    if (list) list.scrollTop = originView.tree;
    const main = work();
    if (main) main.scrollTop = originView.work;
  };
  const tab = () => BOT_TABS.find(t => t.id === params().get('tab'))?.id ?? 'activity';
  const tabPath = (tab: BotTab, extra: Record<string, string> = {}) => tab === 'activity' ? path(props.bot)
    : path(props.bot) + '?' + new URLSearchParams({ tab, ...extra });
  const openFrom = (url: string, opener: HTMLElement) => go(url, { retainSource: true, opener });
  const showTab = (tab: BotTab) => go(tabPath(tab));
  const setTab = (tab: BotTab) => showTab(tab);
  const configurationTab = () => tab() === 'settings' || tab() === 'automations' || tab() === 'runs';
  const automationId = () => tab() === 'runs' ? params().get('automation') : null;
  const runId = () => tab() === 'runs' ? params().get('run') : null;
  const projectName = () => props.projectNames.get(props.bot.projectId) ?? 'Project unavailable';
  const runQuery = () => params().get('runQuery') ?? '';
  const runsPath = (query = runQuery()) => tabPath('runs', {
    ...(automationId() ? { automation: automationId()! } : {}), ...(query ? { runQuery: query } : {}),
  });
  const closeDetail = () => {
    if (runId()) closeWork(runsPath());
    else if (automationId()) closeWork(tabPath('automations'));
    else if (tab() === 'automations' && (params().has('edit') || params().has('source'))) closeWork(tabPath('automations'));
    else if (tab() === 'settings' && params().has('source')) closeWork(tabPath('settings', params().has('section') ? { section: 'memory' } : {}));
    else if (tab() === 'settings' && params().get('section') === 'memory') closeWork(tabPath('settings'));
    else props.onClose();
  };
  const [actionBusy, setActionBusy] = createSignal(false);
  const [actionNote, setActionNote] = createSignal('');
  const [actionError, setActionError] = createSignal('');
  const signal = useAlive();

  // Runs and tasks load a page at a time as their tables scroll near the end (OR-65); the overview previews the first page.
  const runsPaged = useOpPages('bot_runs', () => ({ botId: props.bot.id, limit: 50 }), {
    page: r => ({ rows: r.runs, next: r.nextAfter ?? null }), after: after => ({ after }), key: r => r.id,
  });
  const runsOp = runsPaged.first;
  // One automation or one state is asked of the server: a match may be older than every loaded run (FLT-62).
  const runFilter = () => tab() === 'runs' ? serverRunFilter(runQuery()) : undefined;
  const narrowed = () => !!automationId() || !!runFilter();
  const narrowPaged = useOpPages('bot_runs', () => {
    const id = automationId();
    return narrowed() ? { botId: props.bot.id, ...(id ? { automationId: id } : {}), ...runFilter(), limit: 50 } : null;
  }, { page: r => ({ rows: r.runs, next: r.nextAfter ?? null }), after: after => ({ after }), key: r => r.id });
  const narrowRuns = narrowPaged.first;
  const runDetail = useOp('bot_runs', () => runId()
    ? { botId: props.bot.id, runId: runId()!, ...(automationId() ? { automationId: automationId()! } : {}) }
    : null);
  const scopedAutomations = useOp('trigger_list', () => automationId() ? { botId: props.bot.id } : null);
  const automationName = () => scopedAutomations.data?.triggers.find(t => t.id === automationId())?.settings.name
    ?? narrowRuns.data?.runs.find(run => run.automation)?.automation?.name;
  const tasksPaged = useOpPages('bot_tasks', () => ({ botId: props.bot.id, limit: 50 }), {
    page: r => ({ rows: r.tasks, next: r.nextAfter ?? null }), after: after => ({ after }), key: t => t.taskId,
  });
  const tasksOp = tasksPaged.first;
  const originReady = createMemo(() => !!((tasksOp.data || tasksOp.error) && (runsOp.data || runsOp.error)));
  createEffect(() => !props.suspended && originReady(), ready => {
    if (!ready || (!botReturnView() && !history.state?.focusTalkToBot)) return;
    // The revealed split view and virtual tree need one layout before restoring their scroll ranges.
    let frame = requestAnimationFrame(() => { frame = requestAnimationFrame(restoreOpener); });
    return () => cancelAnimationFrame(frame);
  });

  const reloadAll = () => {
    props.onReload();
    runsOp.reload();
    narrowRuns.reload();
    runDetail.reload();
    tasksOp.reload();
  };

  const runs = createMemo(() => runsPaged.pages.rows);
  const tasks = createMemo(() => tasksPaged.pages.rows);
  const statusBadge = createMemo(() => botStatusBadge({
    paused: props.bot.paused,
    activeRunId: props.bot.activeRunId,
    lastRunState: props.bot.lastRunState,
  }));

  const tabsWithCounts = createMemo(() => BOT_TABS.map(t => {
    // Counts only for a complete list: a list that loads on scroll knows no total (OR-65).
    if (t.id === 'tasks') return { ...t, count: tasksPaged.pages.done ? tasks().length : 0 };
    if (t.id === 'runs') return { ...t, count: runsPaged.pages.done ? runs().length : 0 };
    return t;
  }));

  const botControlsDisabled = () => !online.value ? 'Offline' : props.botReadStale || props.canEdit === undefined
    ? 'Checking the bot' : !props.canEdit ? 'This account can only read this bot' : undefined;
  const runAction = async (kind: 'new' | 'pause' | 'stop', opener: HTMLElement) => {
    if (actionBusy() || botControlsDisabled()) return;
    setActionBusy(true); setActionError(''); setActionNote('');
    try {
      if (kind === 'new') {
        const reply = await writeOnce('session_start', { botId: props.bot.id, requestId: crypto.randomUUID() },
          () => setActionNote('Confirming new chat…'), { signal });
        if (!signal.aborted) {
          setActionNote('');
          openFrom('/conversations/' + encodeURIComponent(reply.sessionId), opener);
        }
        return;
      } else if (kind === 'pause') {
        const nextPaused = !props.bot.paused;
        await writeOnce('bot_pause', { botId: props.bot.id, paused: nextPaused }, () => setActionNote(nextPaused ? 'Pausing…' : 'Resuming…'), { signal });
        setActionNote(nextPaused ? 'Bot paused.' : 'Bot resumed.');
      } else {
        const rep = await writeOnce('bot_stop', { botId: props.bot.id }, () => setActionNote('Stopping active run…'), { signal });
        setActionNote(rep.stopped ? `Stop requested (${rep.stop?.outcome ?? 'pending'}).` : 'No active run to stop.');
      }
      reloadAll();
    } catch (e) {
      if (!signal.aborted) { setActionNote(''); setActionError(e instanceof Error ? e.message : String(e)); }
    } finally {
      if (!signal.aborted) setActionBusy(false);
    }
  };

  // Outer CSS grid keeps TabBar fixed at the top while .detail remains the column's sole vertical scroller (OR-25).
  return (
    <div style={{ display: 'grid', 'grid-template-rows': 'auto minmax(0, 1fr)', 'grid-template-columns': 'minmax(0, 1fr)', 'min-width': 0, 'min-height': 0, background: 'var(--surface)' }}>
      <div style={{ 'padding-inline': 'clamp(var(--space-3), calc(8% - var(--space-7)), var(--space-6))', 'padding-top': 'var(--space-3)' }}>
        <TabBar cls="detail-tabs" label="Bot sections" tabs={tabsWithCounts()} value={tab()} onChange={setTab} />
      </div>
      <article ref={el => { pane = el; }} class={configurationTab() ? 'detail bot-library-detail configuration-pane' : 'detail bot-library-detail'} data-ui="detail" tabindex={-1} aria-label={`${props.bot.settings.name} ${tab()}`}>
        <header class="detail-h bot-library-head">
          <Avatar letter={props.bot.settings.name} tone="success" size="lg" picture={botPicture(props.bot)} color={botColor(props.bot)} state={botAvatarState(props.bot)} />
          <div class="stack" style={{ gap: 'var(--space-1)', 'min-width': 0, flex: '1 1 auto' }}>
            <div class="row" style={{ gap: 'var(--space-2)', 'flex-wrap': 'wrap', 'align-items': 'center' }}>
              <h2 class="detail-title">{props.bot.settings.name}</h2>
              <Show when={statusBadge()}>
                {st => (
                  <Show when={st().family === 'task'} fallback={<StateBadge family="botRun" state={asBotRunState(st().state)} />}>
                    <Show when={asTaskState(st().state)} fallback={<span class="muted">Unknown</span>}>{state => <StateBadge family="task" state={state()} />}</Show>
                  </Show>
                )}
              </Show>
              <Show when={props.bot.paused}><span class="badge t-attention">Paused</span></Show>
            </div>
            <div class="row bot-library-meta muted">
              <span>{projectName()}</span>
              <Show when={!statusBadge() && !props.bot.paused}><StateBadge family="session" state="idle" compact /></Show>
            </div>
            <Show when={props.bot.paused}>
              <p class="muted" style={{ margin: 0 }}>{pausedLine(props.bot)}</p>
            </Show>
          </div>
          <div class="row bot-library-actions">
            <a class="btn default" data-return-key="bot-conversations" href={conversations()} onClick={event => {
              if (event.button || event.altKey || event.metaKey || event.ctrlKey || event.shiftKey) return;
              event.preventDefault();
              openFrom(conversations(), event.currentTarget);
            }}>Open conversations <Icon name="arrow-right" /></a>
            <Button label="New chat" icon="plus" kind="primary" returnKey="bot-new-chat" busy={actionBusy()}
              disabledReason={botControlsDisabled()} onClick={e => void runAction('new', e.currentTarget as HTMLElement)} />
            <Button label={props.bot.paused ? 'Resume bot' : 'Pause bot'} icon={props.bot.paused ? 'play' : 'pause'}
              iconOnly busy={actionBusy()} disabledReason={botControlsDisabled()} onClick={e => void runAction('pause', e.currentTarget as HTMLElement)} />
            <Show when={props.bot.activeRunId}>
              <Button label="Stop" icon="circle-slash" iconOnly={configurationTab()} kind="danger" busy={actionBusy()} disabledReason={botControlsDisabled()} onClick={e => void runAction('stop', e.currentTarget as HTMLElement)} />
            </Show>
            <Button label={pins.has('bot:' + props.bot.id) ? 'Unpin' : 'Pin to navigation'} icon="pin" iconOnly pressed={pins.has('bot:' + props.bot.id)} onClick={() => pins.toggle('bot:' + props.bot.id)} />
            <Button label="Close" icon="x" iconOnly onClick={closeDetail} />
          </div>
        </header>

        <Show when={actionError()}>{err => <ErrorBanner text={err()} />}</Show>
        <Show when={actionNote()}>{msg => <p role="status" class="muted">{msg()}</p>}</Show>

        <div role="tabpanel" aria-label={BOT_TABS.find(t => t.id === tab())?.label ?? tab()} class="stack">
          <Switch>
            <Match when={tab() === 'activity'}>
              <BotOverviewTab
                bot={props.bot} waiting={props.waiting} model={props.model}
                projectNames={props.projectNames}
                tasks={tasks()}
                runs={runsOp.data?.runs ?? []}
                runsRead={runsOp}
                onSelectTab={setTab}
                tabHref={t => path(props.bot) + '?' + new URLSearchParams({ tab: t })}
              />
            </Match>
            <Match when={tab() === 'automations'}>
              <BotAutomations bot={props.bot} projectName={projectName()}
                edit={params().get('edit')} source={params().get('source') === 'automation' ? params().get('automation') : null}
                onSource={(id, opener) => id && opener ? openFrom(tabPath('automations', { source: 'automation', automation: id }), opener) : closeWork(tabPath('automations'))}
                onEdit={(id, opener) => id && opener ? openFrom(tabPath('automations', { edit: id }), opener) : closeWork(tabPath('automations'))}
                onHistory={(id, opener) => openFrom(tabPath('runs', { automation: id }), opener)}
                onRun={reloadAll} />
            </Match>
            <Match when={tab() === 'tasks'}>
              <BotTasksTab pages={tasksPaged.pages} tasks={tasks()} projectNames={props.projectNames} loading={!tasksOp.data && !tasksOp.error} error={tasksOp.error} onRetry={tasksOp.reload}
                bucket={params().get('bucket')} query={params().get('q') ?? ''}
                onFilter={(key, value) => {
                  const next = new URLSearchParams(params());
                  if (value) next.set(key, value); else next.delete(key);
                  go(path(props.bot) + '?' + next, { replace: true });
                }} />
            </Match>
            <Match when={tab() === 'runs'}>
              <Show when={runId()} fallback={
                <BotRunsTab pages={narrowed() ? narrowPaged.pages : runsPaged.pages}
                  runs={narrowed() ? narrowPaged.pages.rows : runs()} projectName={projectName()} botName={props.bot.settings.name}
                  automation={automationId() ? automationName() ?? 'Automation' : undefined}
                  read={narrowed() ? narrowRuns : runsOp} query={runQuery()}
                  onSearch={query => go(runsPath(query), { replace: true })}
                  href={run => runsPath() + '&run=' + encodeURIComponent(run.id)}
                  onOpen={(run, opener) => openFrom(runsPath() + '&run=' + encodeURIComponent(run.id), opener)}
                  onCloseScope={() => closeWork(tabPath('automations'))} />
              }>
                <DetailSection title="Run observation" action={<Button label="Close run observation" icon="x" iconOnly onClick={() => closeWork(runsPath())} />}>
                  <Show when={runDetail.data && (runDetail.stale || runDetail.state !== 'current')}><p class="muted" role="status">Showing the last run observation. Current outcome is unknown.</p></Show>
                  <Show when={!runDetail.error} fallback={<ErrorBanner text="Run observation unavailable." onRetry={runDetail.reload} />}>
                    <Show when={runDetail.data} fallback={<Skeleton rows={3} />}>
                      <Show when={runDetail.data?.runs[0]} keyed fallback={<Empty text={runDetail.stale || runDetail.state !== 'current' ? 'Current run observation unavailable.' : 'This run is unavailable in the current scope.'} />}>
                        {run => <ConfigurationFacts rows={[
                          { label: 'Run', value: run.automation?.name || wakeLabel(run.cause) },
                          { label: 'State', value: <RunState run={run} /> },
                          { label: 'Scope', value: [run.automation?.name, props.bot.settings.name, props.projectNames.get(run.projectId) ?? 'Project unavailable'].filter(Boolean).join(' · ') },
                          { label: 'Trigger', value: wakeLabel(run.cause) },
                          ...(run.automation ? [{ label: 'Automation revision', value: run.automation.revision ?? 'Unavailable' }] : []),
                          { label: 'Evidence', value: runEvidence(run, props.projectNames.get(run.projectId) ?? 'Project unavailable') },
                          { label: 'Execution', value: run.executionId ? <EntityCode kind="execution" id={run.executionId} /> : 'No execution started' },
                          ...(run.sessionId ? [{ label: 'Conversation', value: <EntityCode kind="conversation" id={run.sessionId} /> }] : []),
                          ...(run.linkedTaskIds.length ? [{ label: 'Linked work', value: <For each={run.linkedTaskIds}>{id => <EntityCode kind="task" id={id} />}</For> }] : []),
                        ]} />}
                      </Show>
                    </Show>
                  </Show>
                </DetailSection>
              </Show>
            </Match>
            <Match when={tab() === 'settings'}>
              <BotConfiguration bot={props.bot} projects={props.projects} projectName={projectName()}
                canEdit={props.canEdit} stale={props.botReadStale} chatDisabled={botControlsDisabled()} params={params()} onIdentitySaved={props.onReload} />
            </Match>
          </Switch>
        </div>
      </article>
    </div>
  );
}

function BotOverviewTab(props: {
  bot: Bot;
  waiting?: Ops['bot_get']['reply']['waiting'];
  model?: Ops['bot_get']['reply']['model'];
  projectNames: Map<string, string>;
  tasks: BotTask[];
  runs: BotRun[];
  runsRead: ReturnType<typeof useOp<'bot_runs'>>;
  onSelectTab: (tab: BotTab) => void;
  tabHref: (tab: BotTab) => string;
}) {
  const [, go] = useLocation();
  const currentRunHistory = () => !!props.runsRead.data && props.runsRead.state === 'current'
    && !props.runsRead.stale && !props.runsRead.error;
  const activeOrWaitingTasks = createMemo(() => props.tasks.filter(t => classifyBotTaskBucket(t.state) !== 'history'));
  // Read on their own: the newest page of a busy bot may hold none of them (FLT-62). No total is known, so none is shown.
  const failedRuns = useOp('bot_runs', () => ({ botId: props.bot.id, state: 'failed', limit: 3 }));
  const unconfirmedRuns = useOp('bot_runs', () => ({ botId: props.bot.id, observation: 'unconfirmed', limit: 3 }));
  const runProblems = createMemo(() => {
    const rows = [...failedRuns.data?.runs ?? [], ...unconfirmedRuns.data?.runs ?? [], ...props.runs.filter(r => !!r.problem)];
    return [...new Map(rows.map(r => [r.id, r])).values()].sort((a, b) => ms(b.createdAt)! - ms(a.createdAt)!).slice(0, 3);
  });

  return (
    <div class="stack">
      <div class="bot-hero">
        <Avatar letter={props.bot.settings.name} tone="success" size="xl" picture={botPicture(props.bot)} color={botColor(props.bot)} state={botAvatarState(props.bot)} />
        <div class="stack" style={{ gap: 'var(--space-1)', 'min-width': 0 }}>
          <span class="muted type-sm">{botAvatarWords[botAvatarState(props.bot)]}</span>
          <p style={{ margin: 0 }}>{props.bot.settings.purpose || 'No purpose set'}</p>
        </div>
      </div>
      <Show when={props.waiting} keyed>{waiting =>
        <DetailSection title="Requests waiting" count={waiting.requests.length}>
          <ul><For each={waiting.requests}>{request => <li>{request}</li>}</For></ul>
        </DetailSection>
      }</Show>
      <DetailSection title="Status">
        <Show when={props.model} keyed>{m => <>
          <KvRow icon="layers-2" label="Model" meta={m.unchecked ? <span>new model, not checked</span> : undefined}
            value={<span>{m.line}, now {m.model}</span>} />
          <Show when={m.previousModel} keyed>{previous => <KvRow icon="history" label="Previous model" value={<span>{previous}</span>} />}</Show>
          <Show when={m.mismatch} keyed>{text => <KvRow icon="triangle-alert" label="Model mismatch" value={<span>{text}</span>} />}</Show>
        </>}</Show>
        <Show when={props.bot.lastRunAt} keyed>
          {at => (
            <KvRow
              icon="activity"
              label="Last run"
              meta={<Ago t={ms(at)!} />}
              value={<StateBadge family="botRun" state={asBotRunState(props.bot.lastRunState)} />}
            />
          )}
        </Show>
      </DetailSection>


      <Show when={runProblems().length > 0}>
        <DetailSection title="Run problems & unconfirmed runs" href={props.tabHref('runs')} onOpen={() => props.onSelectTab('runs')}>
          <For each={runProblems()}>
            {r => (
              <ProblemRow
                severity={r.state === 'failed' || r.problem ? 'failure' : 'warning'}
                title={runCause(r)?.text ?? (r.observation === 'unconfirmed' ? 'Run outcome unconfirmed' : `Run ${r.state}`)}
                code={runCause(r)?.long}
                facts={<>{wakeLabel(r.cause)} · <Ago t={ms(r.createdAt)!} /></>}
                actions={r.sessionId ? [{ label: 'Open conversation', onClick: () => go('/conversations/' + encodeURIComponent(r.sessionId!)) }] : []}
              />
            )}
          </For>
        </DetailSection>
      </Show>

      {/* Previews of the first rows; the title opens the tab, which loads the rest on scroll (OR-65). */}
      <DetailSection title="Active & waiting tasks" href={props.tabHref('tasks')} onOpen={() => props.onSelectTab('tasks')}>
        <Show when={activeOrWaitingTasks().length > 0} fallback={<Empty text="No active or waiting tasks." />}>
          <BotTasksTable tasks={activeOrWaitingTasks().slice(0, 8)} projectNames={props.projectNames} />
        </Show>
      </DetailSection>

      <DetailSection title="Recent runs" href={props.tabHref('runs')} onOpen={() => props.onSelectTab('runs')}>
        <Show when={props.runs.length > 0} fallback={
          <Switch>
            <Match when={props.runsRead.error}><ErrorBanner text="Run history unavailable." onRetry={props.runsRead.reload} /></Match>
            <Match when={!props.runsRead.data && props.runsRead.state === 'current'}><Skeleton rows={3} /></Match>
            <Match when={true}><Empty text={currentRunHistory() ? 'No runs recorded yet.' : 'Current run history is unknown.'} /></Match>
          </Switch>
        }>
          <BotRunsTable runs={props.runs.slice(0, 8)} projectNames={props.projectNames} lastObserved={!currentRunHistory()} />
        </Show>
      </DetailSection>
    </div>
  );
}

function BotTasksTab(props: {
  pages: Pager; tasks: BotTask[]; projectNames: Map<string, string>; loading: boolean; error: string | null; onRetry: () => void;
  bucket: string | null; query: string; onFilter: (key: string, value: string) => void;
}) {
  const bucket = (): BotTaskBucket => props.bucket === 'active' || props.bucket === 'waiting' || props.bucket === 'history' ? props.bucket : 'all';
  const [text, setText] = useSearchBox(() => props.query, q => props.onFilter('q', q));
  const searched = createMemo(() => props.tasks.filter(t => matchSearch(props.query, [t.title, t.taskCode, t.linkKind].join(' '))));
  const filtered = createMemo(() => filterBotTasks(searched(), bucket()));

  return <div class="stack">
    <Show when={props.error}>{err => <ErrorBanner text={err()} onRetry={props.onRetry} />}</Show>
    <ListFrame pending={props.loading} bar={<>
      <FilterBar query={text()} onQuery={setText} placeholder="Search bot tasks" shown={filtered().length} total={props.tasks.length} />
      <Choice label="Task state" value={bucket()} onChange={v => props.onFilter('bucket', v === 'all' ? '' : v)}
        options={(['all', 'active', 'waiting', 'history'] as const).map((id, i) => ({
          id, label: `${['All', 'Active', 'Waiting', 'Historical'][i]} (${filterBotTasks(searched(), id).length})`,
        }))} />
    </>}>
      <Show when={!props.loading} fallback={<Skeleton rows={4} />}>
        <Show when={filtered().length > 0} fallback={<Empty text="No loaded tasks match these filters." />}>
          <BotTasksTable tasks={filtered()} projectNames={props.projectNames} />
        </Show>
        <ListEnd pages={props.pages} what="Older tasks" />
      </Show>
    </ListFrame>
  </div>;
}

function BotTasksTable(props: { tasks: BotTask[]; projectNames: Map<string, string> }) {
  const [, go] = useLocation();
  const [selected, select] = useWorkSelection();
  return <ul class="live-list" aria-label="Bot tasks">
    <For each={props.tasks} keyed={t => t.taskId}>{task => {
      const state = () => task().pauseReason === 'held' ? 'held' : asTaskState(task().state);
      const reason = () => task().waitReason ?? task().pauseReason ?? undefined;
      const href = () => targetUrl('/tasks/' + encodeURIComponent(task().taskCode ?? task().taskId) +
        '?' + new URLSearchParams({ project: task().projectId }));
      return <li class="lrow" data-key={task().taskId}>
        <div class="lr-in">
          <Show when={state()} fallback={<span class="muted">Unknown</span>}>
            {s => <StateBadge family="task" state={s()} reason={reason()} compact />}
          </Show>
          <span class="lr-main lr-two">
            <a class="title row-link" href={href()} aria-current={selected() === task().taskId ? 'true' : undefined} onClick={e => {
              if (e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
              e.preventDefault();
              select(task().taskId);
              go(href(), { retainSource: true, opener: e.currentTarget });
            }}>{task().title}</a>
            <span class="muted type-sm"><EntityCode kind="task" code={task().taskCode} id={task().taskId} form="code" />
              {' · '}{props.projectNames.get(task().projectId) ?? 'Unknown project'}{' · '}{task().linkKind}
            </span>
            <Show when={reason()}>{r => <span class="muted type-sm">{r()}</span>}</Show>
          </span>
          <span class="rz"><FactCount kind="questions" n={task().openQuestions} /> <Fact tip="Executions"><Icon name="layers-2" />{task().executionCount}</Fact> <Ago t={ms(task().updatedAt)!} /></span>
        </div>
      </li>;
    }}</For>
  </ul>;
}

function RunState(props: { run: BotRun; lastObserved?: boolean }) {
  return (
    <Show when={props.run.observation === 'unconfirmed' || !VALID_BOT_RUN_STATES.has(props.run.state)} fallback={
      <><StateBadge family="botRun" state={asBotRunState(props.run.state)} reason={reasonLabel(props.run.reason)} />
        <Show when={props.lastObserved}><span class="muted">Last observed</span></Show>
        <Show when={props.run.quiet}><span class="muted">No action needed</span></Show></>
    }>
      <span class="badge t-attention bot-run-unknown"><Icon name="circle-dashed" /> Unknown outcome</span>
    </Show>
  );
}

function runEvidence(run: BotRun, fallback: string) {
  return run.observation === 'unconfirmed' ? reasonLabel(run.reason) || 'Run outcome could not be confirmed'
    : runCause(run)?.text ?? (reasonLabel(run.reason) || (run.quiet ? 'No action needed' : sourceLabel(run.source) || fallback));
}

const runFilters = new Set<string>(['active', 'quiet', 'skipped', 'queued', 'failed', 'unconfirmed']);
function BotRunsTab(props: {
  pages: Pager; runs: BotRun[]; projectName: string; botName: string; automation?: string;
  read: ReturnType<typeof useOp<'bot_runs'>>; href: (run: BotRun) => string;
  onOpen: (run: BotRun, opener: HTMLAnchorElement) => void; onCloseScope: () => void;
  query: string; onSearch: (query: string) => void;
}) {
  const [query, setQuery] = useSearchBox(() => props.query, props.onSearch);
  const frame = useContext(RouteFrameContext);
  const current = () => props.read.state === 'current' && !props.read.stale && !props.read.error;
  const currentRuns = createMemo(() => new Set(current() ? props.read.data?.runs.map(run => run.id) : []));
  createEffect(() => {
    const focus = frame?.frame.returning.value?.snapshot.focus;
    const missing = focus?.match(/data-return-key="run-([^"]+)"/)?.[1];
    return !!(frame?.active() && missing && current() && props.read.data && !props.pages.loading && !props.pages.done
      && !props.pages.error && !props.runs.some(run => CSS.escape(run.id) === missing));
  }, load => { if (load) props.pages.more(); });
  const filtered = createMemo(() => {
    const query = props.query.trim();
    const state = /^state:(\w+)$/i.exec(query)?.[1].toLowerCase();
    if (state && runFilters.has(state)) return filterBotRuns(props.runs, state as BotRunFilter);
    return props.runs.filter(row => matchSearch(query, [row.automation?.name, wakeLabel(row.cause), runEvidence(row, props.projectName)].join(' '),
      { state: row.observation === 'unconfirmed' ? 'unconfirmed' : row.state, host: row.hostId, project: props.projectName }));
  });
  return (
    <DetailSection title={props.automation ? props.automation + ' · Runs' : 'Run history'} action={
      <div class="row">
        <SearchField label="Search bot runs" value={query()} onInput={setQuery} onSearch={() => props.onSearch(query())} />
        <Show when={props.automation}><Button label="Automations" icon="arrow-left" iconOnly onClick={props.onCloseScope} /></Show>
      </div>
    }>
      <p class="muted">{props.automation ? 'This automation' : 'All runs'} · {props.botName} within {props.projectName}</p>
      <Show when={props.read.data && !current() && !props.read.error}><p class="muted" role="status">Showing the last observed runs. Current outcomes are unknown.</p></Show>
      <Show when={props.read.error}>
        <ErrorBanner text={props.runs.length ? 'Current run history unavailable. Showing the last observed runs.' : 'Run history unavailable. Current outcomes are unknown.'} onRetry={props.read.reload} />
      </Show>
      <Show when={props.read.data} fallback={<Show when={!props.read.error}><Skeleton rows={4} /></Show>}>
        <Show when={filtered().length} fallback={<Show when={!props.read.error}>
          <Empty text={!current() ? 'Current run history is unknown.' : props.runs.length ? 'No loaded runs match this search.' : props.query.trim() ? 'No runs match this search.' : 'No runs recorded for this scope.'} />
        </Show>}>
          <ul class="bot-run-history" aria-label="Bot runs">
            <For each={filtered()} keyed={row => row.id}>{row =>
                <RunHistoryRow state={<RunState run={row()} lastObserved={!currentRuns().has(row().id)} />} title={row().automation?.name || wakeLabel(row().cause)}
                summary={[
                  wakeLabel(row().cause),
                  row().automation ? `Revision ${row().automation?.revision ?? 'unavailable'}` : undefined,
                  runEvidence(row(), props.projectName),
                ].filter(Boolean).join(' · ')}
                href={props.href(row())} returnKey={'run-' + row().id} at={ms(row().startedAt ?? row().createdAt)!}
                onOpen={opener => props.onOpen(row(), opener)} />
            }</For>
          </ul>
        </Show>
        <Show when={current()}><ListEnd pages={props.pages} what="Older runs" /></Show>
      </Show>
    </DetailSection>
  );
}

function BotRunsTable(props: { runs: BotRun[]; projectNames: Map<string, string>; lastObserved: boolean }) {
  return (
    <DataTable
      label="Bot runs"
      head={
        <tr>
          <th scope="col">State</th>
          <th scope="col">Cause &amp; Triggers</th>
          <th scope="col">Details / Reason</th>
          <th scope="col">Refs</th>
          <th scope="col">Host / Source</th>
          <th scope="col">Created</th>
        </tr>
      }
    >
      <For each={props.runs}>
        {r => (
          <tr>
            <td data-label="State">
              <div class="row" style={{ gap: 'var(--space-1)', 'flex-wrap': 'wrap' }}>
                <RunState run={r} lastObserved={props.lastObserved} />
              </div>
            </td>
            <td data-label="Cause &amp; Triggers">
              <div><strong>{wakeLabel(r.cause)}</strong></div>
              <Show when={r.automation}>{a => <div>{a().name || 'Automation'} · revision {a().revision ?? 'unavailable'}</div>}</Show>
            </td>
            <td data-label="Details / Reason">
              <Show when={runCause(r)} keyed>{c => <div><span class="badge t-danger" data-tip={c.long}>{c.text}</span></div>}</Show>
              <Show when={!runCause(r) && r.reason}><span class="muted">{reasonLabel(r.reason)}</span></Show>
              <Show when={!runCause(r) && !r.reason}><span class="muted">{props.projectNames.get(r.projectId) ?? 'Project not in view'}</span></Show>
            </td>
            <td data-label="Refs">
              <div class="row" style={{ gap: 'var(--space-1)', 'flex-wrap': 'wrap' }}>
                <Show when={r.executionId} keyed>{eid => <EntityCode kind="execution" id={eid} />}</Show>
                <Show when={r.sessionId} keyed>{sid => <EntityCode kind="conversation" id={sid} />}</Show>
                <For each={r.linkedTaskIds}>{tid => <EntityCode kind="task" id={tid} />}</For>
              </div>
            </td>
            <td data-label="Host / Source" class="muted">{[r.hostId, r.sentBy, sourceLabel(r.source)].filter(Boolean).join(' · ') || '—'}</td>
            <td data-label="Created"><Ago t={ms(r.startedAt ?? r.createdAt)!} /></td>
          </tr>
        )}
      </For>
    </DataTable>
  );
}




function BotConfiguration(props: {
  bot: Bot; projects: { id: string; label: string; icon: 'folder-open' }[]; projectName: string;
  canEdit?: boolean; stale: boolean; chatDisabled?: string; params: URLSearchParams; onIdentitySaved: () => void;
}) {
  const [, go] = useLocation();
  const memory = () => props.params.get('section') === 'memory';
  const source = () => props.params.get('source') === (memory() ? 'memory' : 'settings');
  const settingsPath = () => path(props.bot) + '?tab=settings';
  const memoryPath = () => settingsPath() + '&section=memory';
  const sectionPath = () => memory() ? memoryPath() : settingsPath();
  const sourceLabel = () => memory() ? 'Bot project memory' : 'Bot definition';
  const [editing, setEditing] = createSignal(false);
  const [confirmedRevision, setConfirmedRevision] = createSignal<number>();
  const revision = () => memory() ? props.bot.memoryRevision : props.bot.revision;
  const presets = useOp('session_presets', () => ({ projectId: props.bot.projectId }));
  const profile = () => presets.data?.presets.find(p => p.profileId === props.bot.settings.profileId && !p.unavailable)?.name;
  const profileHref = () => '/library/agents/' + encodeURIComponent(props.bot.settings.profileId);
  const profileLink = () => props.bot.settings.profileId ? <a href={profileHref()} onClick={e => {
    if (e.button || e.altKey || e.metaKey || e.ctrlKey || e.shiftKey) return;
    e.preventDefault();
    go(profileHref(), { retainSource: true, opener: e.currentTarget });
  }}>{profile() ?? 'Saved Fleet profile'}</a> : 'No profile selected';
  const projectSetup = () => projectFacetPath(props.bot.projectId, 'setup');
  const authority = () => props.stale ? 'Observation is stale. Refresh before relying on access.'
    : props.canEdit === undefined ? 'Access observation unavailable.'
      : props.canEdit ? 'Fleet permits this account to edit these values.' : 'Read-only access to these values.';
  let editorRegion: HTMLElement | undefined;
  let opener: HTMLElement | undefined;
  const closeEditor = () => {
    setEditing(false);
    requestAnimationFrame(() => opener?.focus({ preventScroll: true }));
  };

  return (
    <div class="stack">
      <Show when={source()} fallback={
        <>
          <Show when={!memory()} fallback={
            <DetailSection title="Memory (bot notes)">
              <ConfigurationFacts rows={[
                { label: 'Memory', value: props.bot.memory || 'No memory saved' },
                { label: 'Revision', value: String(props.bot.memoryRevision) },
              ]} />
            </DetailSection>
          }>
            <BotConfigurationRead bot={props.bot} stale={props.stale} canEdit={props.canEdit} chatDisabled={props.chatDisabled} />
          </Show>
          <div class="row bot-configuration-actions">
            <Show when={props.canEdit}>
              <Button label={memory() ? 'Edit memory' : 'Edit bot settings'} icon="pencil"
                returnKey={memory() ? 'memory-edit' : 'settings-edit'} disabledReason={editing() ? 'Already editing' : props.stale ? 'Access observation is stale' : undefined}
                onClick={e => {
                  opener = e.currentTarget as HTMLElement;
                  setConfirmedRevision(undefined);
                  setEditing(true);
                  requestAnimationFrame(() => editorRegion?.querySelector<HTMLElement>('input,textarea')?.focus({ preventScroll: true }));
                }} />
            </Show>
            <Button label={sourceLabel()} icon="file-text" returnKey={memory() ? 'memory-source' : 'settings-source'}
              onClick={e => go(sectionPath() + '&source=' + (memory() ? 'memory' : 'settings'), { retainSource: true, opener: e.currentTarget as HTMLElement })} />
            <Show when={!memory()} fallback={
              <Button label="Return to Configuration" icon="arrow-left" iconOnly onClick={() => closeWork(settingsPath())} />
            }>
              <Button label="Open memory" icon="chevron-right"
                returnKey="bot-memory" onClick={e => go(memoryPath(), { retainSource: true, opener: e.currentTarget as HTMLElement })} />
            </Show>
            <Button label="Open project Setup" icon="folder-open" returnKey="bot-setup"
              onClick={e => go(projectSetup(), { retainSource: true, opener: e.currentTarget as HTMLElement })} />
          </div>
          <Show when={!props.stale && confirmedRevision() === revision()}>
            <p role="status" class="t-success">Confirmed readback for revision {revision()}.</p>
          </Show>
          <Show when={editing()}>
            <div ref={el => { editorRegion = el; }}>
              <BotSettingsForm bot={props.bot} memoryOnly={memory()} canEdit={props.canEdit && !props.stale}
                projects={props.projects} onCancel={closeEditor} onIdentitySaved={props.onIdentitySaved} onSaved={saved => {
                  setConfirmedRevision(memory() ? saved.memoryRevision : saved.revision);
                  closeEditor();
                }} />
            </div>
          </Show>
          <PolicyObservation><p>{authority()}</p></PolicyObservation>
        </>
      }>
        <ConfigurationSource onClose={() => closeWork(sectionPath())} rows={[
          { label: 'Source', value: sourceLabel() },
          { label: 'Scope', value: props.bot.settings.name + ' within ' + props.projectName },
          { label: 'Inherited from', value: memory() ? 'No shared memory' : profileLink() },
        ]} />
      </Show>
    </div>
  );
}

type BotRevisionAuthor = NonNullable<NonNullable<Ops['bot_get']['reply']['settingsRevision']>['provenance']>;
type ConfigurationValue = {
  key: string; title: string; value: string; source: string; author?: string; revision?: number; stale?: boolean; base?: string;
};

function botRevisionAuthor(author: BotRevisionAuthor | undefined, bot: Bot) {
  if (author?.actor === 'human') return author.authorName || 'Human operator';
  if (author?.actor === 'agent') return 'Fleet agent';
  if (author?.actor === 'fleet') return 'Fleet';
  if (author?.actor === 'bot:' + bot.id) return bot.settings.name;
  if (author?.actor.startsWith('bot:')) return 'Fleet bot';
  return 'Author unavailable';
}

function BotConfigurationRead(props: { bot: Bot; canEdit?: boolean; stale: boolean; chatDisabled?: string }) {
  const [, go] = useLocation();
  const routeFrame = useContext(RouteFrameContext);
  let blurSoulOnReturn = false;
  createEffect(() => routeFrame?.active() ?? false, active => {
    if (!active || !blurSoulOnReturn) return;
    blurSoulOnReturn = false;
    const raf = requestAnimationFrame(() => {
      if (document.activeElement?.getAttribute('data-return-key') === 'bot-change-soul') {
        (document.activeElement as HTMLElement).blur();
      }
    });
    return () => cancelAnimationFrame(raf);
  });
  const revisions = useOp('bot_get', () => ({
    botId: props.bot.id, standingInstructions: true,
    ...(props.canEdit ? {
      settingsRevision: props.bot.revision,
      ...(props.bot.memoryRevision > 0 ? { memoryRevision: props.bot.memoryRevision } : {}),
    } : {}),
  }));
  const triggers = useOp('trigger_list', () => ({ botId: props.bot.id }));
  const current = (read: { stale: boolean; error: unknown; state: string }) => !read.stale && !read.error && read.state === 'current';
  const presets = useOp('session_presets', () => ({ projectId: props.bot.projectId }));
  const profileSource = () => presets.data?.presets.find(p => p.profileId === props.bot.settings.profileId && !p.unavailable)?.name ?? 'Fleet profile';
  const profile = () => revisions.data?.standingInstructions;
  const settingsRow = (key: 'purpose' | 'soul' | 'instructions', title: string): ConfigurationValue => ({
    key, title, value: props.bot.settings[key], source: 'Bot settings', revision: props.bot.revision, stale: props.stale, base: blank[key],
    author: botRevisionAuthor(current(revisions) && revisions.data?.settingsRevision?.revision === props.bot.revision
      ? revisions.data.settingsRevision.provenance : undefined, props.bot),
  });
  const action = (event: MouseEvent, value?: ConfigurationValue) => {
    blurSoulOnReturn = value?.key === 'soul' && 'pointerType' in event && event.pointerType === 'touch';
    const opener = event.currentTarget as HTMLElement;
    const source = value && [value.source, value.revision === undefined ? undefined : 'revision ' + value.revision].filter(Boolean).join(', ');
    const text = value ? `Please propose a change to ${value.title} for ${props.bot.settings.name} (${source}).

Requested change: `
      : `Please propose a configuration change for ${props.bot.settings.name} (bot settings, revision ${props.bot.revision}).

Requested change: `;
    go('/conversations/new?' + new URLSearchParams({ bot: props.bot.id, separate: '1' }), {
      retainSource: true, opener, state: botChangeComposer(props.bot.id, (value?.key ?? 'configuration') + ':' + (value?.revision ?? props.bot.revision), text),
    });
  };
  const reason = () => props.chatDisabled;
  const standing = (): ConfigurationValue => ({
    key: 'profile', title: 'Standing instructions',
    value: profile()?.text || (profile() ? 'No standing instructions saved' : 'Standing instructions unavailable'),
    source: profileSource(), revision: profile()?.revision, author: profile()?.author || 'Author unavailable',
    stale: !profile() || !current(revisions),
  });
  const inheritedKeys = createMemo(() => (['purpose', 'soul', 'instructions'] as const).filter(key => props.bot.settings[key] === blank[key]));
  const inheritedTitles = { purpose: 'Purpose', soul: 'Persona', instructions: 'Operator directives' } as const;
  const runtimeDefaults = () => [
    { label: 'Model', value: 'Profile default' },
    ...(!props.bot.settings.homeHost ? [{ label: 'Home host', value: 'Fleet server default' }] : []),
  ];
  return <DetailSection title="Configuration" action={
    <Button label="Instruct bot to change…" kind="quiet" returnKey="bot-change-configuration" disabledReason={reason()}
      onClick={e => action(e)} />
  }>
    <Show when={props.stale}><p class="muted" role="status">Showing the last saved values. Current configuration is unavailable.</p></Show>
    <Show when={!!props.bot.settings.purpose}>
      <ConfigurationReadRow value={settingsRow('purpose', 'Purpose')} disabled={reason()} onChange={action} />
    </Show>
    <Show when={!!(revisions.data || revisions.error)} fallback={<Skeleton rows={1} />}>
      <ConfigurationReadRow value={standing()} disabled={reason()} onChange={action} />
    </Show>
    <Show when={!!props.bot.settings.soul}>
      <ConfigurationReadRow value={settingsRow('soul', 'Persona')} disabled={reason()} onChange={action} />
    </Show>
    <Show when={!!(triggers.data || triggers.error)} fallback={<Skeleton rows={1} />}>
      <Show when={triggers.error}><ErrorBanner text="Automation prompts unavailable." onRetry={triggers.reload} /></Show>
      <For each={triggers.data?.triggers} keyed={trigger => trigger.id}>{trigger => {
        const revision = useOp('trigger_revision_get', () => triggers.data?.canManage
          ? { id: trigger().id, revision: trigger().revision } : null);
        return <Show when={!!trigger().settings.text}>
          <ConfigurationReadRow value={{
            key: 'automation:' + trigger().id, title: 'Automation prompt', value: trigger().settings.text,
            source: trigger().settings.name, revision: trigger().revision, stale: !current(triggers),
            author: botRevisionAuthor(current(revision) && revision.data?.revision === trigger().revision
              ? revision.data?.provenance : undefined, props.bot),
          }} disabled={reason()} onChange={action} />
        </Show>;
      }}</For>
    </Show>
    <Show when={!!props.bot.settings.instructions}>
      <ConfigurationReadRow value={settingsRow('instructions', 'Operator directives')} disabled={reason()} onChange={action} />
    </Show>
    <Show when={!!props.bot.memory}>
      <ConfigurationReadRow value={{
        key: 'memory', title: 'Memory (bot notes)', value: props.bot.memory,
        source: 'Bot project memory', revision: props.bot.memoryRevision || undefined, stale: props.stale,
        author: botRevisionAuthor(current(revisions) && revisions.data?.memoryRevision?.revision === props.bot.memoryRevision
          ? revisions.data.memoryRevision.provenance : undefined, props.bot),
      }} disabled={reason()} onChange={action} />
    </Show>
    <InheritedRows count={inheritedKeys().length + runtimeDefaults().length}>
      <ConfigurationFacts rows={runtimeDefaults()} />
      <For each={inheritedKeys()}>{key =>
        <ConfigurationReadRow value={{ ...settingsRow(key, inheritedTitles[key]), value: 'Empty default', base: undefined }} disabled={reason()} onChange={action} />
      }</For>
    </InheritedRows>
  </DetailSection>;
}

function ConfigurationReadRow(props: {
  value: ConfigurationValue; disabled?: string; onChange: (event: MouseEvent, value: ConfigurationValue) => void;
}) {
  const v = createMemo(() => props.value);
  return <div class="bot-source-row">
    <Show when={v().base !== undefined} fallback={
      <ConfigurationFacts rows={[{ label: v().title, value: v().value }]} />
    }>
      <DiffRow field={v().title} value={v().value} base={v().base || 'Empty'} />
    </Show>
    <div class="bot-source-meta">
      <span class="muted">{v().source} · {v().author}{v().revision === undefined ? '' : ` · ${v().stale ? 'Last observed revision' : 'Revision'} ${v().revision}`}</span>
      <Button label={`Instruct bot to change ${v().title}`} name={`Instruct bot to change ${v().title} (${v().source})`}
        icon="messages-square" iconOnly kind="quiet" returnKey={'bot-change-' + v().key}
        disabledReason={props.disabled || (v().stale ? 'Read the current source before requesting a change' : undefined)}
        onClick={e => props.onChange(e, v())} />
    </div>
  </div>;
}

function BotSettingsForm(props: {
  bot?: Bot; projects: { id: string; label: string; icon: 'folder-open' }[]; onSaved: (bot: Bot) => void;
  memoryOnly?: boolean; canEdit?: boolean; onCancel?: () => void; onIdentitySaved?: (bot: Bot) => void;
}) {
  const initial = untrack(() => props.bot);
  const botId = initial?.id ?? crypto.randomUUID();
  const [projectId, setProjectId] = createSignal(initial?.projectId ?? '');
  const settingsDraft = useConfigurationDraft(untrack(() => props.bot && !props.memoryOnly ? 'bot-settings:' + botId : undefined), initial?.settings ?? blank, initial?.revision ?? 0);
  const memoryDraft = useConfigurationDraft(untrack(() => props.bot && props.memoryOnly ? 'bot-memory:' + botId : undefined), initial?.memory ?? '', initial?.memoryRevision ?? 0);
  const settings = () => settingsDraft.draft().value;
  const memory = () => memoryDraft.draft().value;
  const [busy, setBusy] = createSignal(false);
  const [status, setStatus] = createSignal('');
  const [error, setError] = createSignal('');
  const [conflict, setConflict] = createSignal<Bot>();
  const signal = useAlive();
  const readback = useOp('bot_get', () => props.bot ? { botId } : null);
  const presets = useOp('session_presets', () => (projectId() ? { projectId: projectId() } : null));
  const profiles = createMemo(() => {
    const map = new Map<string, { id: string; label: string; sub: string; icon: 'bot' }>();
    for (const preset of presets.data?.presets ?? []) {
      if (preset.profileId && !preset.unavailable && !map.has(preset.profileId)) {
        map.set(preset.profileId, { id: preset.profileId, label: preset.name, sub: [preset.harness, preset.model].filter(Boolean).join(' · '), icon: 'bot' });
      }
    }
    const curProfileId = settings().profileId;
    if (curProfileId && !map.has(curProfileId)) {
      map.set(curProfileId, { id: curProfileId, label: 'Saved profile', sub: '', icon: 'bot' });
    }
    return [...map.values()];
  });
  const field = (key: keyof Settings, value: string) => settingsDraft.write({ ...settings(), [key]: value });

  const save = async (kind: 'settings' | 'memory') => {
    if (busy() || (props.bot && !props.canEdit) || conflict()) return;
    setBusy(true); setError(''); setStatus('');
    const submittedSettings = settings();
    const submittedMemory = memory();
    try {
      const earlierReceipt = kind === 'settings' ? settingsDraft.draft().acknowledged : memoryDraft.draft().acknowledged;
      if (props.bot && earlierReceipt !== undefined) {
        setConflict((await readback.refresh()).bot);
        setStatus('Review the current value before saving again.');
        return;
      }
      const reply = kind === 'settings'
        ? await writeOnce('bot_settings_save', { botId, projectId: projectId(), baseRevision: settingsDraft.draft().revision, settings: submittedSettings }, () => setStatus('Confirming save…'), { signal })
        : await writeOnce('bot_memory_save', { botId, baseRevision: memoryDraft.draft().revision, memory: submittedMemory }, () => setStatus('Confirming save…'), { signal });
      if (!props.bot) {
        props.onSaved(reply.bot);
        return;
      }
      if (kind === 'settings') settingsDraft.acknowledge(submittedSettings);
      else memoryDraft.acknowledge(submittedMemory);
      setStatus('Checking the saved revision…');
      const observed = (await readback.refresh()).bot;
      const match = kind === 'settings'
        ? observed.revision === reply.bot.revision && canonical(observed.settings) === canonical(reply.bot.settings)
        : observed.memoryRevision === reply.bot.memoryRevision && observed.memory === reply.bot.memory;
      if (!match) {
        setConflict(observed);
        setError('Saved revision could not be confirmed. Review the current value before retrying.');
        setStatus('');
        return;
      }
      if (signal.aborted) return;
      if (props.bot && (kind === 'settings' ? canonical(settings()) !== canonical(submittedSettings) : memory() !== submittedMemory)) {
        if (kind === 'settings') settingsDraft.rebase(observed.settings, observed.revision,
          reapplyConfigurationEdits(submittedSettings, settings(), observed.settings));
        else memoryDraft.rebase(observed.memory ?? '', observed.memoryRevision, memory());
        setStatus('Your newer edits are still here.');
        return;
      }
      if (kind === 'settings') settingsDraft.clear();
      else memoryDraft.clear();
      props.onSaved(observed);
    } catch (e) {
      if (!signal.aborted) {
        setStatus('');
        if (e instanceof OpError && e.status === 409) {
          setError('Revision changed. Your draft is still here.');
          try {
            setConflict((await readback.refresh()).bot);
          } catch {
            if (!signal.aborted) setError('Revision changed. The current value is unavailable. Your draft is still here.');
          }
        } else {
          setError(e instanceof OpError && e.status === 403 ? 'Access denied. Your draft is still here.'
            : e instanceof Error ? e.message : String(e));
        }
      }
    } finally {
      if (!signal.aborted) setBusy(false);
    }
  };

  const saveDisabled = () => conflict() ? 'Review the current saved revision' : props.bot && !props.canEdit ? 'Read-only access'
    : !projectId() ? 'Select a project first' : undefined;

  return (
    <div class="stack">
      <Show when={error()}>{err => <ErrorBanner text={err()} />}</Show>
      <Show when={conflict()} keyed>{current =>
        <DetailSection title="Current saved value">
          <ConfigurationFacts rows={props.memoryOnly ? [
            { label: 'Memory', value: current.memory || 'No memory saved' },
            { label: 'Revision', value: String(current.memoryRevision) },
          ] : [
            { label: 'Name', value: current.settings.name },
            { label: 'Purpose', value: current.settings.purpose },
            { label: 'Profile', value: profiles().find(p => p.id === current.settings.profileId)?.label ?? 'Saved Fleet profile' },
            { label: 'Instructions', value: current.settings.instructions },
            { label: 'SOUL', value: current.settings.soul },
            { label: 'Revision', value: String(current.revision) },
          ]} />
          <Button label="Keep draft and use this revision" onClick={() => {
            if (props.memoryOnly) {
              const draft = memoryDraft.draft();
              const saved = current.memory ?? '';
              memoryDraft.rebase(saved, current.memoryRevision, draft.value === (draft.acknowledged ?? draft.base) ? saved : draft.value);
            } else {
              const draft = settingsDraft.draft();
              settingsDraft.rebase(current.settings, current.revision,
                reapplyConfigurationEdits(draft.acknowledged ?? draft.base, draft.value, current.settings));
            }
            setConflict(undefined);
            setError('');
          }} />
        </DetailSection>
      }</Show>
      <Show when={!props.memoryOnly} fallback={
        <DetailSection title="Edit project memory">
          <TextField label="Memory" multiline value={memory()} onChange={value => memoryDraft.write(value)} />
          <Button label={memoryDraft.draft().acknowledged === undefined ? 'Save memory' : 'Review saved memory'}
            kind="primary" busy={busy()} disabledReason={saveDisabled()} onClick={() => void save('memory')} />
        </DetailSection>
      }>
      <DetailSection title={props.bot ? 'Edit bot settings' : 'Settings'}>
        <Show when={!props.bot}>
          <EntityPicker label="Project" nodes={props.projects} value={projectId() || null} onChange={id => { setProjectId(id ?? ''); field('profileId', ''); }} />
        </Show>
        <TextField label="Name" value={settings().name} onChange={v => field('name', v)} />
        <TextField label="Purpose" multiline value={settings().purpose} onChange={v => field('purpose', v)} />
        <EntityPicker label="Fleet profile" nodes={profiles()} value={settings().profileId || null} onChange={v => field('profileId', v ?? '')}
          disabledReason={projectId() ? undefined : 'Select a project first'} loading={!!projectId() && !presets.data && !presets.error} error={presets.error} onRetry={presets.reload} />
        <TextField label="Instructions" multiline value={settings().instructions} onChange={v => field('instructions', v)} />
        <TextField label="SOUL" multiline value={settings().soul} onChange={v => field('soul', v)} />
        <Button label={props.bot ? settingsDraft.draft().acknowledged === undefined ? 'Save settings' : 'Review saved settings' : 'Create bot'}
          kind="primary" busy={busy()} disabledReason={saveDisabled()} onClick={() => void save('settings')} />
      </DetailSection>
      <Show when={props.canEdit && props.bot}>{bot => <BotAvatarField bot={bot()} onSaved={b => props.onIdentitySaved?.(b)} />}</Show>
      <Show when={props.canEdit && props.bot}>{bot => <BotIdentityField bot={bot()} onSaved={b => props.onIdentitySaved?.(b)} />}</Show>
      </Show>
      <Show when={props.onCancel}><Button label="Cancel" disabledReason={busy() ? 'Save pending' : undefined} onClick={props.onCancel} /></Show>
      <p role="status">{status()}</p>
    </div>
  );
}
