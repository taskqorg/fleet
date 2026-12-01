import { savedBotAvatar } from '../configure/bot-appearance.tsx';
import { createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import { Ago, Avatar, Button, DetailHead, DetailSection, Empty, EntityCode, ErrorBanner, KvRow, ListEnd,
  PickMenu, Skeleton, StateBadge, TabBar, createPages, type EntityCardSource, type Pager } from '../../../../../../src/index.ts';
import { bookCloseContext, bookGo, bookNavigate, bookOpenContext, closeBookOuter, continueBookOuterReturn, isLiveEntry, readBookPath } from '../routes.ts';
import { conversationCards } from '../conversation/scene.tsx';
import { taskPage } from '../task-fixture.ts';
import { causeLabel, matches, readBotRuns, requestsFor, runById, runTitle, type Cursor, type Request, type Run, type RunPage } from './fixture.ts';
import { automationRunsFocus, automationsPath, botPath, botTabs, conversationOwner, executionId, filters,
  isAutomationLauncher, readinessAutomation, runAddress, runsAddress, runScope, taskOwner, type RunFilter } from './paths.ts';

const listFocus = 'bot-runs-filter';
const runScroll = ['[data-bot-runs]'];
const runKey = (run: Run) => run.id + ':run';
const failureText = (run: Run) => run.reason ?? run.problem;
type Visit = { path: string; window?: RunPage; reads: Request[] };
const visits = new Map<number,Visit>();
let visitNumber = 0;

function visitFor(path: string): Visit {
  const key = isLiveEntry() ? history.state?.botRunsVisit : undefined;
  const earlier = visits.get(key);
  if (earlier?.path === path) return earlier;
  const visit: Visit = { path, reads: [] };
  const id = ++visitNumber;
  visits.set(id, visit);
  history.replaceState({ ...(isLiveEntry() ? history.state : {}), bookInstance: performance.timeOrigin, botRunsVisit: id }, '');
  return visit;
}
const inBook = (path: string) => '#' + path;
const taskCode = 'T-FLT-8148';
const linkedTask = taskPage.find(task => task.code === taskCode);

export const botRunsCards: EntityCardSource = {
  useCard(ref) {
    if (ref.kind === 'execution') {
      const run = runById(ref.id ?? '');
      if (run) return { data: {
        kind: 'execution', id: run.executionId, title: runTitle(run), path: inBook(runAddress(run.executionId,readBookPath())),
        state: run.observation === 'confirmed' && !['queued','skipped'].includes(run.state) ? run.state : null,
        at: run.createdAt, facts: [
          { label: 'Wake cause', type: 'text', value: causeLabel(run) },
          ...(run.observation === 'unconfirmed' ? [{ label: 'Observation', type: 'text' as const, value: 'Unconfirmed' }] : []),
        ],
      }, error: null };
    }
    if (ref.kind === 'conversation' && (ref.code ?? ref.id) === 'C-FLT-8147') return conversationCards.useCard(ref);
    if (ref.kind === 'task' && (ref.code ?? ref.id) === taskCode && linkedTask) return { data: {
      kind: 'task', id: taskCode, code: taskCode, title: linkedTask.title, state: linkedTask.state,
      path: inBook(taskOwner), facts: [],
    }, error: null };
    return { data: null, error: 'This reference is outside the Bot Runs fixture.' };
  },
  open(href) {
    const anchor = document.activeElement?.closest<HTMLElement>('[data-book-focus]');
    const focus = anchor?.dataset.bookFocus;
    if (!focus || !href.startsWith('#/')) return;
    const path = href.slice(1);
    const related = path === conversationOwner || path === taskOwner;
    if (!related && !executionId(path)) return;
    bookOpenContext(path, focus, runScroll, { botRunsOrigin: related });
  },
};

function Relations(p: { run: Run; owner?: boolean }) {
  const anchor = (key: string) => (p.owner ? 'owner:' : p.run.id + ':') + key;
  return <div class="bot-run-refs">
    <Show when={p.run.sessionId}>{code => <span data-book-focus={anchor('conversation')}>
      <EntityCode kind="conversation" code={code()} />
    </span>}</Show>
    <For each={p.run.linkedTaskIds}>{code => <span data-book-focus={anchor('task:' + code)}>
      <EntityCode kind="task" code={code} />
    </span>}</For>
  </div>;
}

function RunState(p: { run: Run }) {
  return <div class="bot-run-state">
    <StateBadge family="botRun" state={p.run.state} unconfirmed={p.run.observation === 'unconfirmed'} />
    <Show when={p.run.quiet}><span class="chip">Quiet</span></Show>
  </div>;
}
function RunLine(p: { run: Run }) {
  return <li class="bot-run-line" data-bot-run={p.run.id} data-run-state={p.run.state}
    data-run-observation={p.run.observation} data-run-quiet={String(p.run.quiet)}>
    <span data-book-focus={runKey(p.run)} class="bot-run-identity">
      <EntityCode kind="execution" id={p.run.executionId} title={runTitle(p.run)} form="full" />
    </span>
    <RunState run={p.run} />
    <span class="bot-run-age"><Ago t={Date.parse(p.run.startedAt ?? p.run.createdAt)} /></span>
    <Show when={failureText(p.run) || p.run.automation}>
      <div class="bot-run-reason muted">{failureText(p.run) ?? causeLabel(p.run)}
        <Show when={p.run.automation}>{a => <span> · Revision {a().revision}</span>}</Show>
      </div>
    </Show>
    <Show when={p.run.sessionId || p.run.linkedTaskIds.length}><Relations run={p.run} /></Show>
  </li>;
}

function RunOwner(p: { path: string; id: string }) {
  const { filter, mode, automation } = runScope(p.path);
  const record = () => {
    const run = runById(p.id);
    return automation === null || run?.automation?.id === automation ? run : undefined;
  };
  const close = () => bookCloseContext(runsAddress(filter,mode,automation), listFocus);
  return <article class="detail bot-run-owner stack" data-bot-runs data-ui="detail" data-book-arrival aria-label="Run owner" tabindex={-1}>
    <DetailHead title={record() ? runTitle(record()!) : 'Run unavailable'} closeLabel="Close run and return to Bot Runs"
      onClose={close} lead={<Avatar letter="HAL0" tone="neutral" size="md" />} />
    <Show when={record()} keyed fallback={<Empty text="This run was not found in the synthetic history." />}>
      {run => <>
        <RunState run={run} />
        <DetailSection title="Run evidence">
          <KvRow label="Wake cause" value={causeLabel(run)} />
          <KvRow label="Observation" value={run.observation === 'unconfirmed' ? 'Unconfirmed · last known state only' : 'Confirmed in fixture'} />
          <KvRow label="Reason" value={failureText(run) ?? 'No reason recorded'} />
          <KvRow label="Revisions" value={<>Bot {run.botRevision} · Memory {run.memoryRevision}</>} />
          <Show when={run.automation}>{a => <KvRow label="Recorded trigger" value={a().name + ' · revision ' + a().revision} />}</Show>
          <KvRow label="Recorded" value={<Ago t={Date.parse(run.createdAt)} />} />
        </DetailSection>
        <Show when={run.sessionId || run.linkedTaskIds.length}>
          <DetailSection title="Related fixture records"><Relations run={run} owner /></DetailSection>
        </Show>
      </>}
    </Show>
  </article>;
}

function RunsList(p: { path: string }) {
  const { filter, mode, automation } = runScope(p.path);
  const unconfirmed = filter === 'unconfirmed';
  const label = filters.find(([name]) => name === filter)![1];
  const visit = visitFor(p.path);
  const scopes = requestsFor(filter,mode,automation);
  const [initial, setInitial] = createSignal<RunPage | null>(visit.window ?? null);
  const [reads, setReads] = createSignal<Request[]>([...visit.reads]);
  const [firstError, setFirstError] = createSignal('');
  const initialRead = new AbortController();
  onCleanup(() => initialRead.abort());

  async function read(after: Cursor | null, signal: AbortSignal): Promise<RunPage> {
    const indexed = after ?? scopes.map((_,index) => ({ index, after: undefined }));
    const requests = indexed.map(c => ({ ...scopes[c.index], ...(c.after ? { after: c.after } : {}) }));
    const hadSameRequest = visit.reads.some(req => requests.some(next => JSON.stringify(req) === JSON.stringify(next)));
    visit.reads.push(...requests);
    setReads([...visit.reads]);
    await new Promise(resolve => setTimeout(resolve, mode === 'loading' && unconfirmed ? 6000 : mode === 'loading' ? 1250 : 145));
    if (signal.aborted) throw signal.reason;
    if (!hadSameRequest && (mode === 'first-error' && !after || mode === 'cursor-error' && !!after)) {
      throw new Error(unconfirmed && !after ? 'Unconfirmed runs could not be read.' : 'The fixture read did not finish.');
    }
    const replies = requests.map(req => readBotRuns(req,mode));
    const next = replies.flatMap((reply,i) => reply.nextAfter ? [{ index: indexed[i].index, after: reply.nextAfter }] : []);
    return { rows: replies.flatMap(reply => reply.runs).toSorted((a,b) => b.createdAt.localeCompare(a.createdAt)),
      next: next.length ? next : null };
  }

  const pages = createPages<Run,Cursor>({
    first: initial,
    key: run => run.executionId,
    'fetch': async (after, signal) => {
      const page = await read(after,signal);
      visit.window = { rows: [...pages.rows, ...page.rows], next: page.next };
      return page;
    },
  });

  let viewport: HTMLElement;
  const listEnd: Pager = {
    get size() { return pages.size; },
    get loading() { return pages.loading; },
    get error() { return pages.error; },
    get done() { return pages.done; },
    retry: pages.retry,
    more() {
      // The shared end's observer can still be near for one frame after rows append.
      requestAnimationFrame(() => {
        const marker = viewport?.querySelector('.list-sentinel');
        if (marker && viewport.isConnected && marker.getBoundingClientRect().top <= viewport.getBoundingClientRect().bottom + 200) {
          pages.more();
        }
      });
    },
  };

  async function first() {
    setFirstError('');
    try {
      const page = await read(null,initialRead.signal);
      visit.window = page;
      setInitial(page);
    } catch (error) {
      if (!initialRead.signal.aborted) setFirstError((error as Error).message);
    }
  }
  onSettled(() => {
    if (!initial()) void first();
    if (isLiveEntry() && history.state?.botRunsFilterEntry && !history.state?.bookReturn) {
      requestAnimationFrame(() => document.querySelector<HTMLElement>('[data-book-focus="' + listFocus + '"] button')?.focus({ preventScroll: true }));
    }
  });
  const visible = createMemo(() => mode === 'window' ? pages.rows.filter(run => matches(run,filter)) : pages.rows);
  const ready = () => initial() !== null;
  const explanation = () => {
    if (firstError()) return unconfirmed ? 'Count unavailable' : 'Matching count unknown.';
    if (!ready()) return unconfirmed ? 'Reading unconfirmed runs…' : 'Reading selected scope…';
    if (mode === 'window') return visible().length + ' matches in ' + pages.size + ' loaded runs' + (pages.done ? '' : ' · Older runs unread');
    if (unconfirmed) {
      if (pages.done && !pages.size) return 'Scope complete';
      const loaded = pages.size + ' loaded';
      if (pages.loading) return loaded + ' · Reading older runs…';
      if (pages.error) return loaded + ' · Older runs unavailable';
      return loaded + (pages.done ? ' · Scope complete' : ' · More available');
    }
    if (!pages.done) return pages.size + ' runs loaded · More available';
    return pages.size + (pages.size === 1 ? ' run' : ' runs') + ' · Scope complete';
  };
  function choose(value: string, nextMode = mode) {
    bookGo(runsAddress(value as RunFilter,nextMode,automation), listFocus, {
      botRunsFilterEntry: true, ...continueBookOuterReturn(isAutomationLauncher),
    }, runScroll);
  }
  function close() {
    if (automation !== null && closeBookOuter(isAutomationLauncher)) return;
    if (automation !== null) bookCloseContext(automationsPath, automationRunsFocus);
    else bookNavigate(botPath, { replace: true });
  }
  const scopeName = automation === readinessAutomation.id ? readinessAutomation.name : automation !== null ? 'Automation Runs' : 'General Runs';
  return <article ref={el => { viewport = el; }} class="detail bot-runs stack" data-bot-runs data-ui="detail" tabindex={-1} aria-label={automation === null ? 'HAL0 general Runs' : 'HAL0 · ' + scopeName}
    data-bot-run-filter={filter} data-bot-run-automation={automation ?? undefined} data-bot-run-mode={mode} data-bot-run-reads={JSON.stringify(reads())}
    data-bot-run-count={pages.size} data-book-arrival>
    <div data-book-focus="bot-runs-tabs">
      <TabBar cls="detail-tabs" label="Bot sections" tabs={botTabs} value="runs"
        onChange={id => { if (id !== 'runs') bookGo(id === 'activity' ? botPath : botPath + '?tab=' + id,'bot-runs-tabs'); }} />
    </div>
    <DetailHead title="HAL0" aside={scopeName} state={<span class="muted">Fleet · Synthetic read</span>}
      lead={<Avatar letter="HAL0" tone="neutral" size="lg" {...savedBotAvatar('B-FLT-8149')} />}
      closeLabel={automation !== null ? 'Close Automation Runs and return to Automations' : 'Close Bot Runs and return to HAL0'}
      onClose={close} />
    <div class="bot-runs-controls">
      <span data-book-focus={listFocus}>
        <PickMenu label="Run filter" icon="list-filter" value={filter} options={filters} onChange={choose} />
      </span>
      <span role="status" data-bot-run-count-label>{explanation()}</span>
      <Show when={mode === 'window'}><Button label={'Search all runs for ' + label} kind="quiet"
        onClick={() => choose(filter,'normal')} /></Show>
    </div>
    <Show when={firstError()}><ErrorBanner text={firstError()} onRetry={() => void first()} /></Show>
    <Show when={!ready() && !firstError()}><div aria-busy="true" aria-label="Reading Bot Runs"><Skeleton rows={5} /></div></Show>
    <Show when={ready()}>
      <Show when={visible().length} fallback={<Show when={pages.done || !unconfirmed && mode !== 'window'}><Empty text={unconfirmed ? 'No unconfirmed runs in this scope.' : 'No runs match this completed scope.'} /></Show>}>
        <ul class="bot-runs-list" aria-label={automation === null ? "General bot runs" : scopeName + " runs"}>
          <For each={visible()}>{run => <RunLine run={run} />}</For>
        </ul>
      </Show>
      <Show when={mode !== 'window'}><ListEnd pages={listEnd} what="Older runs" /></Show>
    </Show>
  </article>;
}

export function BotRuns(p: { path: string }) {
  const id = executionId(p.path);
  return id ? <RunOwner path={p.path} id={id} /> : <RunsList path={p.path} />;
}
