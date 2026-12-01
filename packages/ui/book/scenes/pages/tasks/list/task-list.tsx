import { BookOnly } from './book-tools.tsx';
import { fleetSetupFocus, fleetSetupPath } from './configure/paths.ts';
import { botTalkOrigin, botsCatalogue, archiveBotPath, isBotBrowseRoute, libraryBotsArrival } from './bot-entry/paths.ts';
import { botWindowCursor, botWindowRows, botWindowTask, isBotWindowPosition, type BotTaskScope } from './bot-task-windows.ts';
import { FixtureTaskListRow, TaskExecutions } from './task-execution.tsx';
import { firstTaskPage, nextTaskPage, pagingRows, type TaskPageWindow } from './task-paging.ts';
import { NewBotLauncher } from './bot-entry/launch.tsx';
import { BotSectionIdentity, BotSectionTabs } from './configure/bot.tsx';
import { botRunsPath } from './bot-runs/paths.ts';
import { createEffect, createMemo, createSignal, For, onSettled, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  ActionMenu, Ago, Button, Choice, ContextMenu, DetailHead, DetailSection, Disclosure, Empty, EntityCode, ErrorBanner, Skeleton,
  Fact, FilterBar, GroupControl, GroupHeader, ListFrame, Presets, ProblemRow, ProjectTile, FactCounts, KvRow,
  SelectBar, SelectToggle, SortControl, StageChip, StateBadge, StateCounters, TabBar,
  TASK_PRIORITY_ORDER, TASK_ROW_HEIGHT, TASK_ROW_NARROW_WIDTH, VirtualList, copyText, matchSearch, taskPriorityLabel, type IconName, type TaskRowTrigger, type StateOf, type VirtualListHandle,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import {
  botBucket, botRow, botTasks, eligibility, isFinished, overviewExecutions, projectRow, scopedPage, taskPage,
  type Operation, type RowModel, type Surface,
} from './task-fixture.ts';

import { addressFor, relatedTitle as steeringRelatedTitle, sourceTitle as steeringTitle, taskScopeFor } from './steering/paths.ts';
import { ownsChanges } from './library-changes/paths.ts';
import { bookClose, bookCloseContext, bookGo, closeBookOuter, continueBookOuterReturn, bookCloseSearch, bookHasContext, bookHasContextReturn, bookHasSearchReturn, bookOpenContext, contextPath, historyChange, isLiveEntry, taskAccessDenied, taskReadContext, taskReadOnly } from './routes.ts';
import { closeTo } from './system/navigation.ts';
import { problemTask, problemTaskReturn, problemTaskRoute } from './system/problem-fixture.ts';
import { routes as contextual, task as contextualTask } from './context-fixture.ts';

const catalogue = '/projects/tasks';
const project = '/projects/FLT';
const projectTasks = project + '/tasks';
const projectNames: Record<string, string> = { FLT: 'Fleet', NWK: 'Network', TST: 'Harbor', ARC: 'ARC' };
const projectRoots = Object.keys(projectNames).map(code => '/projects/' + code);
const bot = '/library/bots/B-FLT-8149';
const botList = bot + '?tab=tasks';
const shared = 'T-FLT-8148';
const related = '/conversations/C-FLT-8226';
const compare = '/task-row-comparison';
const removed = 'T-FLT-8311';

export function matchDraftRoute(path: string) {
  const base = path.split('?')[0];
  return ['/tasks', '/projects', catalogue, ...projectRoots.flatMap(p => [p, p + '/tasks']), '/library', '/library/bots', bot, archiveBotPath, '/live', '/home', '/history', related, compare].includes(base)
    || /^\/(?:tasks|projects\/tasks|projects\/[A-Z]+\/tasks)\/T-[A-Z]+-\d+$/.test(base);
}

const listRoutes = [
  ['Global Tasks', catalogue, 'global'],
  ['Projects Summary', '/projects', 'summary'],
  ['Project Overview', project, 'overview'],
  ['Project Tasks', projectTasks, 'project'],
  ['HAL0 Activity', bot, 'activity'],
  ['HAL0 Bot Tasks', botList, 'bot'],
  ['Conversation Tasks', related + '?panel=context', 'related'],
  ['Live In work', '/live?pilot=row', 'live'],
] as const;
type RowContext = typeof listRoutes[number][2];
const routes = [['Compare task rows', compare], ['Global Tasks', catalogue], ['Project Tasks', projectTasks], ['Bot Tasks', botList]] as const;
const comparisonCases = [
  { id: shared, label: 'Active' }, { id: 'T-FLT-8153', label: 'Held' },
  { id: 'T-FLT-8155', label: 'Read-only' },
];
const projectTabs = ['Overview', 'Tasks', 'Pipelines', 'Results', 'Delivery', 'Setup', 'History'].map(label => ({ id: label, label }));
const crossTabs = ['Summary', 'Tasks', 'Delivery', 'Results'].map(label => ({ id: label, label }));
const taskTabs = ['Details', 'Executions', 'Results'].map(label => ({ id: label, label }));
const buckets = [
  { id: 'all', label: 'All' }, { id: 'active', label: 'Active' },
  { id: 'waiting', label: 'Waiting' }, { id: 'history', label: 'Historical' },
];
const groups = [['priority', 'Priority'], ['state', 'State'], ['project', 'Project'], ['agent', 'Agent'], ['host', 'Host'], ['none', 'None']] as const;
const botGroups = [['state', 'State'], ['project', 'Project'], ['none', 'None']] as const;
const taskSorts = [['changed', 'Changed'], ['created', 'Created']] as const;
const botSorts = [['changed', 'Updated']] as const;
type TaskState = StateOf<'task'>;
type Anchor = { key: string; offsetPx: number };
type Return = { url: string; selected: string; top: number; anchor: Anchor | null; density: number; keys: string[]; collapsed: string[]; removed: boolean; rowContext?: RowContext; trigger?: TaskRowTrigger };
type BotTaskWindow = { scope: BotTaskScope; url: string; pages: number; cursor?: string };
type Entry = { restore?: Return; from?: Return; bookFrom?: string; bookInstance?: number; botTaskWindow?: BotTaskWindow; projectTaskWindow?: TaskPageWindow };

// An opaque managed preview clears history.state and blocks storage on reload. Carry only the
// same document's synthetic window and presentation state through that private capture boundary.
const managedPreview = location.hostname === 'fleet-scene.invalid';
const botReloadKey = 'fleet-preview-bot-tasks:' + location.pathname + ':';
const sandboxReload: Entry | undefined = (() => {
  if (!managedPreview || !window.name.startsWith(botReloadKey)) return;
  const saved = window.name.slice(botReloadKey.length);
  window.name = '';
  if ((performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined)?.type !== 'reload') return;
  try { return JSON.parse(saved) as Entry; } catch { return; }
})();

function taskListEntry(url: string): Entry {
  const state: Entry = history.state ?? sandboxReload ?? {};
  if (isLiveEntry()) return state;
  const saved = state.botTaskWindow;
  const target = botTalkOrigin(url);
  if (!saved || saved.url !== url || saved.scope !== target?.scope
      || new URLSearchParams(url.split('?')[1]).get('tab') !== 'tasks'
      || !isBotWindowPosition(saved.scope, saved.pages, saved.cursor)) return {};
  // A reload keeps the same local fixture window. The prior document's other route state is not replayed.
  return { botTaskWindow: saved, restore: state.restore?.url === url ? state.restore : undefined };
}
type Group = { kind: 'group'; name: string; key: string; count: number };
type Line = Group | { kind: 'task'; task: RowModel; key: string };

const actionIcon: Record<Operation, IconName> = { Pause: 'pause', Release: 'rotate-cw', Continue: 'rotate-cw', Cancel: 'circle-slash' };
const fmtSpend = new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD' });
const stateNames: Partial<Record<TaskState, string>> = { in_progress: 'Working', held: 'Held', paused: 'Paused', waiting: 'Waiting', completed: 'Done', cancelled: 'Cancelled' };
const current = () => location.hash.slice(1) || catalogue;
const bucketOf = (t: RowModel) => botBucket(t.state);
const withParams = (url: string, changes: Record<string, string | undefined>) => {
  const [path, query] = url.split('?');
  const params = new URLSearchParams(query);
  for (const [key, value] of Object.entries(changes)) value ? params.set(key, value) : params.delete(key);
  return path + (params.size ? '?' + params : '');
};

function Link(p: { href: string; children: JSX.Element; current?: boolean }) {
  return <a class="btn quiet" href={'#' + p.href} aria-current={p.current ? 'page' : undefined}>{p.children}</a>;
}

function TaskFacts(p: { task: RowModel }) {
  return <>
    <Show when={p.task.delivery}>{stage => <StageChip stage={stage()} />}</Show>
    <Show when={p.task.questions !== undefined && (p.task.linkKind || p.task.questions > 0)}><Fact icon="message-circle-question" text={String(p.task.questions)} tip={p.task.questions + ' open questions'} /></Show>
    <Show when={p.task.attempts !== undefined}>
      <Fact icon="layers-2" text={String(p.task.attempts)} tip={p.task.attempts + ' executions'} />
    </Show>
    <Show when={p.task.spend !== undefined}>
      <Fact text={p.task.spend === null ? '—' : fmtSpend.format(p.task.spend!)} tip={p.task.spend === null ? 'Spend unavailable' : 'Recorded task spend'} />
    </Show>
  </>;
}

export default function Scene(props: SceneProps) {
  const [url, setUrl] = createSignal(location.hash ? current() : props.path);
  const [entry, setEntry] = createSignal<Entry>(taskListEntry(url()));
  const [page, setPage] = createSignal(taskPage);
  const [managed, setManaged] = createSignal(botTasks);
  const [pins, setPins] = createSignal<string[]>([]);
  const [selected, setSelected] = createSignal<string>();
  const [selectedContext, setSelectedContext] = createSignal<RowContext>();
  const [checked, setChecked] = createSignal<string[]>([]);
  const [selecting, setSelecting] = createSignal(false);
  const [saved, setSaved] = createSignal<Record<string, string>>({ 'UI verification': '?q=UI+verification&group=state' });
  const [collapsed, setCollapsed] = createSignal<string[]>([]);
  const [note, setNote] = createSignal('');
  const [menu, setMenu] = createSignal<{ t: RowModel; at: { x: number; y: number; trigger?: TaskRowTrigger }; context: RowContext }>();
  const [confirm, setConfirm] = createSignal<RowModel[]>([]);
  const [density, setDensity] = createSignal(TASK_ROW_HEIGHT.wide);
  const [detailTab, setDetailTab] = createSignal('Details');
  let root: HTMLElement | undefined;
  let detailPane: HTMLElement | undefined;
  const list: { current: VirtualListHandle | null } = { current: null };

  const path = () => url().split('?')[0];
  const listUrl = () => entry().from?.url ?? url();
  const params = createMemo(() => new URLSearchParams(listUrl().split('?')[1]));
  const presetCodes: Record<string, string> = { active: shared, held: 'T-FLT-8153', completed: 'T-FLT-8154', unconfirmed: 'T-FLT-8155' };
  const workTask = () => taskScopeFor(url());
  const linkedProblemTask = () => problemTaskRoute(url());
  const taskCode = () => presetCodes[path().replace('/tasks/', '')] ?? path().match(/\/(T-[A-Z]+-\d+)$/)?.[1];
  const sourcePath = () => entry().from?.url.split('?')[0] ?? path();
  const projectCode = () => projectRoots.find(p => sourcePath() === p || sourcePath().startsWith(p + '/'))?.split('/')[2];
  const scopePath = () => '/projects/' + (projectCode() ?? 'FLT');
  const scopedTasks = () => scopePath() + '/tasks';
  const surface = (): Surface => sourcePath().startsWith('/library') ? 'bot' : projectCode() ? 'project' : 'catalogue';
  const inheritGrant = (target: string) => {
    const parsed = new URL(target, location.origin);
    for (const [key, value] of new URLSearchParams(taskReadContext(params()))) {
      if (!parsed.searchParams.has(key)) parsed.searchParams.set(key, value);
    }
    return parsed.pathname + parsed.search;
  };
  const botScope = () => sourcePath() === archiveBotPath ? 'ARC' as const : 'FLT' as const;
  const botBase = () => botScope() === 'ARC' ? archiveBotPath : bot;
  const listBase = () => inheritGrant(surface() === 'bot' ? withParams(botBase(), { tab: 'tasks' }) : surface() === 'project' ? scopedTasks() : catalogue);
  const viewTab = () => surface() === 'bot' ? params().get('tab') ?? (taskCode() ? 'tasks' : 'activity')
    : path() === scopePath() ? 'Overview' : path() === '/projects' ? 'Summary' : params().get('facet') ?? 'Tasks';
  const isBotWindow = () => surface() === 'bot' && viewTab() === 'tasks';
  const botPages = () => {
    const window = entry().botTaskWindow;
    return window?.scope === botScope() ? window.pages : 1;
  };
  const activeManaged = () => isBotWindow() ? botWindowRows(botScope(), botPages()) : managed();
  const botCursor = () => isBotWindow() ? botWindowCursor(botScope(), botPages()) : undefined;
  function continueBotTasks(cursor: string) {
    if (!cursor || cursor !== botCursor()) return;
    const window = { scope: botScope(), url: url(), pages: botPages() + 1, cursor };
    const state: Entry = { ...history.state, bookInstance: performance.timeOrigin, botTaskWindow: window };
    history.replaceState(state, '');
    setEntry(state);
    rememberBotWindow();
  }
  const q = () => params().get('q') ?? '';
  const group = () => params().get('group') ?? (surface() === 'bot' ? 'none' : 'project');
  const sort = () => params().get('sort') ?? 'changed:desc';
  const filter = () => (params().get('state')?.split(',') ?? []) as TaskState[];
  const listState = () => params().get('demo');
  const paging = () => sourcePath() === projectTasks && viewTab() === 'Tasks' && listState() === 'paging';
  const canonicalSort = () => {
    const [field, direction] = sort().split(':');
    return direction === 'desc' ? '-' + field : field;
  };
  const stale = () => listState() === 'stale';
  const viewDenied = () => taskAccessDenied(params());
  const unavailable = () => viewDenied() || listState() === 'loading' || listState() === 'error';
  const readOnly = () => taskReadOnly(params());
  const grantRow = (task: RowModel): RowModel => readOnly() && task.access === 'write' ? { ...task, access: 'read' } : task;
  const scopedRows = createMemo(() => scopedPage(projectCode(), params()));
  const canonical = (t: RowModel) => {
    const target = '/projects/' + t.project + '/tasks/' + t.code;
    return t.code === contextualTask.code || target === contextual.questionTask ? contextPath(inheritGrant(target)) : inheritGrant(target);
  };
  const missing = () => entry().from?.removed || entry().restore?.removed;
  const context = (): RowContext => sourcePath() === '/live' ? 'live'
    : sourcePath() === related ? 'related'
      : sourcePath() === '/projects' ? 'summary'
        : sourcePath() === scopePath() ? 'overview'
          : surface() === 'bot' ? params().get('tab') === 'tasks' ? 'bot' : 'activity'
            : surface() === 'project' ? 'project' : 'global';
  const finite = () => path() === compare || ['/live', related, '/projects', scopePath()].includes(path())
    || path() === bot && viewTab() === 'activity';
  const passive = () => path() === '/home' || path() === '/history';
  const compareTask = () => params().get('case') || shared;
  const canView = (code: string) => !viewDenied() && (params().get('grant') !== 'limited' || code !== 'T-FLT-8153');
  const visibleOn = (t: RowModel, c: RowContext) => c === 'summary' || c === 'overview' || c === 'activity' || c === 'live'
    ? !isFinished(t.state) : true;
  const projection = (c: RowContext, code: string) => {
    if (c === 'project' && scopedRows()) return scopedRows()!.find(t => t.code === code);
    const input = page().find(t => t.code === code);
    if (!canView(code)) return undefined;
    if (c === 'bot' || c === 'activity') {
      const linked = activeManaged().find(t => t.code === code);
      return linked ? { ...botRow(linked), unconfirmed: input?.unconfirmed } : undefined;
    }
    if (!input) return undefined;
    const task = grantRow(projectRow(input));
    if (c === 'global' || c === 'project') return task;
    // The compact read supplies only its own commonly available facts.
    return {
      ...task, access: 'not-in-list' as const, spend: undefined, delivery: undefined,
      attempts: c === 'related' ? undefined : task.attempts,
      changedAt: c === 'related' ? undefined : task.changedAt,
    };
  };
  const rows = createMemo<RowModel[]>(() => unavailable() ? [] :
    (surface() === 'bot' ? activeManaged().map(botRow) : scopedRows() ?? (paging() ? [...page().map(projectRow), ...pagingRows] : page().map(projectRow)))
      .filter(t => (surface() !== 'project' || t.project === projectCode()) && canView(t.code) && (!missing() || t.code !== removed))
      .map(grantRow));
  const detail = createMemo<RowModel | undefined>(() => {
    const code = taskCode();
    if (!code || !canView(code) || missing() && code === removed) return;
    if (linkedProblemTask()) return problemTask;
    const work = workTask();
    if (work) return { code, title: work.related ? steeringRelatedTitle : steeringTitle,
      state: work.related ? 'queued' : 'in_progress', project: 'FLT', access: 'read',
      attempts: work.related ? 0 : 1, spend: null } satisfies RowModel;
    const scope = path().match(/^\/projects\/([A-Z]+)\/tasks\//)?.[1];
    const task = (scopedPage(scope, params()) ?? page().map(projectRow)).find(t => t.code === code && (!scope || t.project === scope));
    if (task) return grantRow(task);
    if (paging() && scope === 'FLT') return pagingRows.find(row => row.code === code);
    const linked = botWindowTask(code);
    return linked && (!scope || linked.project === scope) ? { ...botRow(linked), access: 'read' as const } : undefined;
  });


  const filteredQuery = createMemo(() => rows().filter(t =>
    (!params().has('focus') || t.project === params().get('focus')) &&
    matchSearch(q(), t.title + ' ' + t.code, { project: t.project, state: t.state, agent: t.agent, host: t.host })));
  const counts = createMemo(() => {
    const result: Partial<Record<TaskState, number>> = {};
    for (const t of filteredQuery()) result[t.state] = (result[t.state] ?? 0) + 1;
    return result;
  });
  const filtered = createMemo(() => filteredQuery().filter(t => surface() === 'bot'
    ? !params().has('bucket') || params().get('bucket') === 'all' || bucketOf(t) === params().get('bucket')
    : !filter().length || filter().includes(t.state)));
  const priorityGrouped = () => group() === 'priority' && surface() !== 'bot';
  const usesCanonicalSort = () => paging() || priorityGrouped();
  const priorityOrder = (task: RowModel) => task.priority === undefined ? TASK_PRIORITY_ORDER.length : TASK_PRIORITY_ORDER.indexOf(task.priority);
  const visible = createMemo(() => {
    const [key, direction] = usesCanonicalSort()
      ? [canonicalSort().replace(/^-/, ''), canonicalSort().startsWith('-') ? 'desc' : 'asc']
      : sort().split(':');
    const cmp = (a: RowModel, b: RowModel) => key === 'created' ? (a.createdAt ?? 0) - (b.createdAt ?? 0) : (a.changedAt ?? 0) - (b.changedAt ?? 0);
    return filtered().slice().sort((a, b) =>
      (priorityGrouped() ? priorityOrder(a) - priorityOrder(b) : 0) || (direction === 'asc' ? 1 : -1) * cmp(a, b));
  });
  const taskWindow = createMemo(() => {
    if (!paging() || unavailable()) return;
    const saved = entry().projectTaskWindow;
    return saved?.scope === listUrl() ? saved : firstTaskPage(visible(), listUrl());
  });
  function continueProjectTasks() {
    const window = taskWindow();
    if (!window?.nextAfter || taskCode()) return;
    const state: Entry = { ...history.state, bookInstance: performance.timeOrigin,
      projectTaskWindow: nextTaskPage(visible(), window) };
    history.replaceState(state, '');
    setEntry(state);
  }
  const listed = () => taskWindow()?.tasks ?? visible();
  const items = createMemo<Line[]>(() => {
    const sets = new Map<string, RowModel[]>();
    const priorityCounts = new Map<string, number>();
    if (priorityGrouped()) for (const task of visible()) {
      if (pins().includes(task.code)) continue;
      const label = taskPriorityLabel(task.priority);
      priorityCounts.set(label, (priorityCounts.get(label) ?? 0) + 1);
    }
    const pinned = (taskWindow()?.tasks ?? rows()).filter(t => pins().includes(t.code));
    if (pinned.length) sets.set('Pinned', pinned);
    for (const t of listed()) {
      if (pins().includes(t.code)) continue;
      const grouping = group();
      const name = grouping === 'project' ? (projectNames[t.project] ?? t.project)
        : grouping === 'state' ? stateNames[t.state] ?? t.state
          : priorityGrouped() ? taskPriorityLabel(t.priority)
            : grouping === 'agent' ? t.agent ?? 'Unassigned'
              : grouping === 'host' ? t.host ?? 'No host' : '';
      const set = sets.get(name) ?? [];
      set.push(t);
      sets.set(name, set);
    }
    return [...sets].flatMap(([name, ts]): Line[] => [
      ...(name ? [{ kind: 'group' as const, key: 'group-' + name, name, count: priorityCounts.get(name) ?? ts.length }] : []),
      ...(collapsed().includes(name) ? [] : ts.map(task => ({ kind: 'task' as const, task, key: task.code }))),
    ]);
  });
  const scroller = () => root?.querySelector<HTMLElement>('.draft-vl .vl, [data-task-scroll]');
  const listFallback = () => root?.querySelector<HTMLElement>('.draft-list [aria-label="Search tasks"]') ?? root;
  const focusRow = (code: string, where?: RowContext, trigger?: TaskRowTrigger) => {
    const parent = where ? root?.querySelector('[data-row-context="' + where + '"]') ?? root : root;
    const title = parent?.querySelector<HTMLElement>('[data-task-link="' + code + '"]');
    return trigger === 'actions' ? title?.closest('[data-ui=task-list-row]')?.querySelector<HTMLElement>('[data-slot=actions] button') ?? title : title;
  };
  function restore(state: Return) {
    const talkReturn = history.state?.botTalkReturn === state.url && history.state?.bookReturn?.focus === botTalkOrigin(state.url)?.focus;
    const stillVisible = finite() ? !!focusRow(state.selected, state.rowContext) || !!projection(state.rowContext ?? context(), state.selected)
      : items().some(item => item.kind === 'task' && item.key === state.selected);
    setSelected(stillVisible ? state.selected : undefined);
    setSelectedContext(state.rowContext);
    if (bookHasSearchReturn()) return;
    requestAnimationFrame(() => requestAnimationFrame(() => {
      const currentKeys = items().map(i => i.key);
      const anchorIndex = currentKeys.indexOf(state.anchor?.key ?? '');
      const sameWindow = state.density === density() && currentKeys.every((key, i) => state.keys?.[i] === key) && state.keys?.length === currentKeys.length;
      const scrollTop = finite() || sameWindow || anchorIndex < 0 ? state.top : anchorIndex * density() - state.anchor!.offsetPx;
      const reposition = () => {
        if (!finite() && state.anchor && anchorIndex >= 0 && list.current) {
          list.current.restoreAnchor(state.anchor.key, state.anchor.offsetPx);
        } else scroller()?.scrollTo({ top: scrollTop, behavior: 'instant' });
      };
      reposition();
      // The shared book return owns launcher focus after Talk to it.
      if (talkReturn) return;
      let attempts = 0;
      const focus = () => {
        const row = stillVisible ? focusRow(state.selected, state.rowContext, state.trigger) : undefined;
        if (url() !== state.url) return;
        if (!row && stillVisible && attempts++ < 16) {
          if (attempts === 4) reposition();
          requestAnimationFrame(focus);
          return;
        }
        (row || listFallback())
          ?.focus({ preventScroll: true });
      };
      requestAnimationFrame(focus);
    }));
  }
  function sync() {
    const next = current(), state = taskListEntry(next);
    const old = url();
    if (old === next && state.from?.url === entry().from?.url && state.restore?.selected === entry().restore?.selected) return;
    setUrl(next);
    setEntry(state);
    setMenu(undefined);
    if (state.restore) setCollapsed(state.restore.collapsed ?? []);
    setNote('');
  }
  function rememberBotWindow(point?: Return) {
    const saved = entry().botTaskWindow;
    if (!managedPreview || !isBotWindow() || taskCode() || saved?.url !== url()) return;
    const restore: Return = point ?? {
      url: url(), selected: selected() ?? '', top: scroller()?.scrollTop ?? 0,
      anchor: list.current?.getAnchor() ?? null, density: density(), keys: items().map(i => i.key),
      collapsed: collapsed(), removed: false, rowContext: context(),
    };
    window.name = botReloadKey + JSON.stringify({ botTaskWindow: saved, restore });
  }
  onSettled(() => {
    history.scrollRestoration = 'manual';
    if (!location.hash) history.replaceState({}, '', '#' + url());
    if (!isLiveEntry() && entry().botTaskWindow) {
      history.replaceState({ ...entry(), bookInstance: performance.timeOrigin }, '');
    }
    window.addEventListener('popstate', sync);
    window.addEventListener('hashchange', sync);
    const rememberOnReload = () => rememberBotWindow();
    window.addEventListener('pagehide', rememberOnReload);
    const resize = new ResizeObserver(([box]) => setDensity(box.contentRect.width < TASK_ROW_NARROW_WIDTH ? TASK_ROW_HEIGHT.narrow : TASK_ROW_HEIGHT.wide));
    if (root) resize.observe(root);
    if (entry().restore) setCollapsed(entry().restore!.collapsed ?? []);
    return () => {
      resize.disconnect();
      window.removeEventListener('popstate', sync);
      window.removeEventListener('hashchange', sync);
      window.removeEventListener('pagehide', rememberOnReload);
    };
  });
  createEffect(() => ({ code: taskCode(), state: entry(), path: path() }), ({ code, state }) => {
    if (code) {
      const work = workTask();
      setDetailTab(work?.tab === 'details' ? 'Details' : work?.tab === 'executions' ? 'Executions'
        : work?.tab === 'results' ? 'Results' : work ? 'History' : 'Details');
      if (!work || !bookHasContextReturn()) requestAnimationFrame(() => detailPane?.focus({ preventScroll: true }));
    } else if (state.restore) restore(state.restore);
    else { setSelected(undefined); setSelectedContext(undefined); }
  });
  function go(next: string, replace = false, state: Entry = {}) {
    if (replace) history.replaceState(state, '', '#' + next);
    else history.pushState(state, '', '#' + next);
    sync();
    // The surrounding book shell also reads the hash for the active rail section.
    historyChange();
  }
  function patch(change: Record<string, string | undefined>) {
    const next = withParams(url(), change);
    if (paging() && next === url()) return;
    const state: Entry = isBotWindow() && entry().botTaskWindow
      ? { botTaskWindow: { ...entry().botTaskWindow!, url: next }, bookInstance: performance.timeOrigin } : {};
    history.replaceState(state, '', '#' + next);
    setUrl(next);
    setEntry(state);
    setSelected(undefined);
    scroller()?.scrollTo({ top: 0 });
  }
  function open(t: RowModel, where = context(), trigger?: TaskRowTrigger) {
    const state: Return = {
      url: url(), selected: t.code, top: scroller()?.scrollTop ?? 0, anchor: list.current?.getAnchor() ?? null,
      density: density(), keys: items().map(i => i.key), collapsed: collapsed(), rowContext: where, trigger,
      removed: t.code === removed && new URLSearchParams(url().split('?')[1]).get('demo') === 'remove-on-open',
    };
    history.replaceState({ ...history.state, restore: state, bookInstance: performance.timeOrigin }, '', '#' + state.url);
    rememberBotWindow(state);
    go(canonical(t), false, { from: state, bookFrom: state.url, bookInstance: performance.timeOrigin, botTaskWindow: entry().botTaskWindow });
  }
  function close() {
    if (bookCloseSearch()) return;
    if (linkedProblemTask()) return closeTo(problemTaskReturn, 'card-task');
    if (workTask() && bookHasContext()) bookCloseContext('/projects/FLT/tasks');
    else if (bookHasContext() && ownsChanges(history.state.bookFrom)) bookCloseContext('/projects/tasks');
    else if (isLiveEntry() && history.state?.botRunsOrigin) bookClose(botRunsPath);
    else if (isLiveEntry() && (entry().from || history.state?.bookFrom)) history.back();
    else {
      go((path().slice(0, path().lastIndexOf('/')) || catalogue) + taskReadContext(params()), true);
      requestAnimationFrame(() => listFallback()?.focus({ preventScroll: true }));
    }
  }
  function mutate(action: Operation, tasks: RowModel[]) {
    const allowed = tasks.filter(t => !eligibility(t, action, stale()));
    const changes = new Map(allowed.map(t => [t.code, {
      state: (action === 'Cancel' ? 'cancelled' : action === 'Pause' ? 'paused' : action === 'Continue' ? t.beforePause ?? 'queued' : 'queued') as TaskState,
      beforePause: action === 'Pause' ? t.state : undefined,
      reason: action === 'Pause' ? 'Paused by the operator.' : undefined,
    }] as const));
    setPage(ts => ts.map(t => changes.has(t.code) ? { ...t, ...changes.get(t.code)! } : t));
    setManaged(ts => ts.map(t => changes.has(t.code) ? { ...t, ...changes.get(t.code)! } : t));
    setNote(allowed.length ? `${action} simulated for ${allowed.length} ${allowed.length === 1 ? 'task' : 'tasks'}.` : 'Action unavailable.');
    setConfirm([]);
  }
  function pin(code: string) {
    setPins(ps => ps.includes(code) ? ps.filter(p => p !== code) : [...ps, code]);
  }
  function select(code: string) {
    setSelecting(true);
    setChecked(cs => cs.includes(code) ? cs.filter(c => c !== code) : [...cs, code]);
  }
  const checkedRows = () => rows().filter(t => checked().includes(t.code));
  const exitSelect = () => { setSelecting(false); setChecked([]); };
  const commands = (t: RowModel) => {
    const action = t.state === 'held' ? 'Release' : t.state === 'paused' ? 'Continue' : 'Pause';
    return isFinished(t.state) || t.access === 'not-in-list' ? [] : [
      { label: action, icon: actionIcon[action], disabledReason: eligibility(t, action, stale()), onClick: () => mutate(action, [t]) },
    ];
  };
  function liveUpdate() {
    const t = page().find(t => t.code === shared)!;
    setPage(ts => ts.map(x => x.code === shared ? { ...x, spend: (t.spend ?? 0) + .07, executions: (t.executions ?? 0) + 1 } : x));
    setManaged(ts => ts.map(x => x.code === shared ? { ...x, executionCount: x.executionCount + 1 } : x));
    setNote('A new execution was reported for the verification task.');
  }

  function Row(p: { task: RowModel; context: RowContext; selecting?: boolean }) {
    const selectable = () => path() !== compare && ['global', 'project', 'bot'].includes(p.context);
    const projected = () => projection(p.context, p.task.code) ?? p.task;
    return <FixtureTaskListRow staleExecution={stale()} code={p.task.code} title={p.task.title}
      state={p.task.state} reason={p.task.reason} unconfirmed={projected().unconfirmed}
      priority={projected().priority} priorityGrouped={priorityGrouped() && ['project', 'global'].includes(p.context)}
      changedAt={projected().changedAt}
      project={p.context === 'project' || p.context === 'overview' ? undefined : { code: p.task.project, name: projectNames[p.task.project] ?? p.task.project }}
      href={'#' + canonical(p.task)} secondary={projected().linkKind && <span>{projected().linkKind}</span>}
      facts={<TaskFacts task={projected()} />}
      selected={selected() === p.task.code && selectedContext() === p.context || !!p.selecting && checked().includes(p.task.code)}
      checked={p.selecting && selectable() ? checked().includes(p.task.code) : undefined}
      pinned={pins().includes(p.task.code)}
      onPin={selectable() ? () => pin(p.task.code) : undefined}
      onSelect={selectable() ? () => select(p.task.code) : undefined}
      onOpen={() => open(projected(), p.context)}
      onMenu={at => setMenu({ t: projected(), at, context: p.context })} />;
  }
  function PreviewRows(p: { context: RowContext; tasks: RowModel[] }) {
    return <ul class="task-row-list draft-preview-rows" data-row-context={p.context}
      aria-label={listRoutes.find(r => r[2] === p.context)?.[0]}>
      <For each={p.tasks}>{task => <li><Row task={task} context={p.context} /></li>}</For>
    </ul>;
  }
  const briefRows = (where: RowContext) => {
    const source = where === 'related' ? page().filter(t => t.code === shared || t.code === 'T-FLT-8153') : page();
    const cap = where === 'activity' ? 8 : where === 'live' ? 5 : 6;
    return source.filter(t => where === 'summary' || t.project === (projectCode() ?? 'FLT'))
      .map(t => projection(where, t.code))
      .filter((t): t is RowModel => !!t && visibleOn(t, where)).slice(0, cap);
  };
  function ReferenceView() {
    const home = () => path() === '/home';
    return <div class="draft-neighbour">
      <h2>{home() ? 'Home' : 'History'}</h2>
      <DetailSection title={home() ? 'Working conversation' : 'Task event'}>
        <KvRow icon={home() ? 'messages-square' : 'activity'}
          label={home() ? 'Fleet design conversation' : 'A task started'}
          value={<EntityCode kind="task" code={shared} />} />
      </DetailSection>
      <a class="btn" href={'https://fleet.example.invalid' + path()}>Open {home() ? 'Home' : 'History'} in Fleet</a>
    </div>;
  }
  function Comparison() {
    return <div class="draft-neighbour" data-task-scroll>
      <h2>Task row comparison</h2>
      <Choice label="Representative task" value={compareTask()} options={comparisonCases}
        onChange={code => patch({ case: code === shared ? undefined : code })} />
      <div class="draft-compare">
        <For each={listRoutes}>{([label, href, id]) => {
          const example = () => projection(id, compareTask());
          return <DetailSection title={label} href={'#' + href}>
            <Show when={example()} fallback={<Empty text="This task is unavailable in this context." />}>
              {t => <PreviewRows context={id} tasks={[t()]} />}
            </Show>
          </DetailSection>;
        }}</For>
      </div>
    </div>;
  }
  const resultsProjectOrigin = () => path() === '/projects/FLT' && bookHasContext()
    && history.state.bookFrom.split('?')[0] === '/projects/FLT/results';
  const liveProjectOrigin = () => ['/projects/FLT', '/projects/NWK'].includes(path())
    && bookHasContext() && history.state.bookFrom.split('?')[0] === '/live';
  function TaskPreview() {
    const where = () => context();
    const label = () => where() === 'live' ? 'In work' : where() === 'activity' ? 'Active & waiting tasks' : where() === 'related' ? 'Tasks' : 'Active tasks';
    return <div class="draft-neighbour" data-task-scroll>
      <Show when={where() === 'summary'}>
        <DetailSection title="In flight">
          <KvRow lead={<ProjectTile code="FLT" size="sm" />} label="Fleet" value={<FactCounts facts={{ inFlight: rows().filter(t => !isFinished(t.state)).length }} />} />
        </DetailSection>
      </Show>
      <Show when={where() === 'related'}><h2>Conversation context</h2></Show>
      <Show when={where() === 'live'}><h2>Live</h2></Show>
      <DetailSection title={label()} href={'#' + listBase()}>
        <PreviewRows context={where()} tasks={briefRows(where())} />
      </DetailSection>
      <Show when={where() === 'overview'}><DetailSection title="Recent executions">
        <ul class="kv"><For each={overviewExecutions}>{run => <li class="row"><span class="grow">{run.title}</span><Ago t={run.startedAt} /></li>}</For></ul>
      </DetailSection></Show>
      <Show when={where() === 'live' || where() === 'related'}>
        <a class="btn" href={'https://fleet.example.invalid' + path()}>Open {where() === 'live' ? 'Live' : 'the conversation'} in Fleet</a>
      </Show>
    </div>;
  }

  return <section ref={root} class="draft-work" tabindex={-1} aria-label="Shared task list draft"
    data-book-focus={projectCode() === 'FLT' && surface() === 'project' ? fleetSetupFocus : undefined}>
    <Show when={!linkedProblemTask()}><nav class="draft-jump" aria-label="Preview entry paths">
      <For each={routes}>{([label, href]) => <Link href={inheritGrant(href)} current={url() === inheritGrant(href)}>{label}</Link>}</For>
      <Disclosure summary="All task routes" summaryClass="draft-guide">
        <nav class="draft-links" aria-label="Task list surfaces">
          <For each={listRoutes}>{([label, href]) => <Link href={href}>{label}</Link>}</For>
          <Link href="/projects/TST/tasks?role=reader">Harbor Tasks · reader</Link>
          <Link href="/projects/ARC/tasks?role=reader">ARC Tasks · reader</Link>
          <Link href="/home">Home</Link><Link href="/history">History</Link>
        </nav>
      </Disclosure>
    </nav></Show>
    <Show when={!passive()} fallback={<ReferenceView />}>
      <Show when={!taskCode() && ![compare, '/live', related].includes(path())}>
        <Show when={surface() === 'bot'}>
          <BotSectionIdentity scope={botScope()} talk={!!botTalkOrigin(url())}
            onClose={path() === bot && viewTab() === 'activity'
              ? () => { if (!closeBookOuter(isBotBrowseRoute)) bookCloseContext(botsCatalogue, libraryBotsArrival); }
              : undefined}
            closeLabel="Close bot and return to Library" />
        </Show>
        <header class="draft-head">
          <Show when={path() === '/projects/FLT' || liveProjectOrigin()}>
            <Button label={liveProjectOrigin() ? 'Close project and return to Live'
              : resultsProjectOrigin() ? 'Close Fleet and return to Results' : 'Close Fleet and return to Projects'} icon="x" iconOnly kind="quiet"
              onClick={() => bookCloseContext('/projects', 'project-catalogue-FLT')} />
          </Show>
          <Show when={surface() !== 'bot'}>
            <h2 class="draft-identity" tabindex={-1} data-book-arrival>
              <Show when={surface() === 'project'}><ProjectTile code={projectCode() ?? 'FLT'} size="sm" /></Show>
              {surface() === 'project' ? projectNames[projectCode() ?? 'FLT'] : 'All projects'}
            </h2>
          </Show>
          <Show when={path() === '/library/bots'}><NewBotLauncher /></Show>
          <BookOnly><Disclosure summary="Preview cases" summaryClass="draft-guide">
            <nav class="draft-links" aria-label="Representative states">
              <Show when={path() === projectTasks && viewTab() === 'Tasks'}>
                <Link href={withParams(listBase(), { demo: 'paging', group: 'none', sort: '-changed' })}>Paged task list</Link>
              </Show>
              <Link href={withParams(listBase(), { q: shared })}>Active row</Link>
              <Link href={withParams(listBase(), { q: 'T-FLT-8153' })}>Held row</Link>
              <Link href={withParams(listBase(), { q: 'T-FLT-8154' })}>Completed row</Link>
              <Link href={inheritGrant(projectTasks + '/T-FLT-8155')}>Unconfirmed · read-only detail</Link>
              <Link href={withParams(listBase(), { q: 'no matching tasks' })}>Empty list</Link>
              <Link href={withParams(listBase(), { demo: 'stale' })}>Stale list</Link>
              <Link href={withParams(listBase(), { demo: 'loading' })}>Loading list</Link>
              <Link href={withParams(listBase(), { demo: 'error' })}>Failed list</Link>
              <Link href={inheritGrant(projectTasks + '/T-FLT-8239')}>Missing task</Link>
              <Link href={inheritGrant(projectTasks + '/T-FLT-8153?grant=limited')}>View denied</Link>
              <Link href={withParams(listBase(), { demo: 'remove-on-open', q: removed })}>Row removed during open</Link>
              <Button label="Simulate a live update" kind="quiet" onClick={liveUpdate} />
            </nav>
          </Disclosure></BookOnly>
        </header>
        <Show when={surface() === 'bot'} fallback={
          <TabBar label={surface() === 'project' ? 'Project sections' : 'Project catalogue sections'}
            tabs={surface() === 'project' ? projectTabs : crossTabs} value={viewTab()}
            onChange={tab => {
              if (surface() === 'project' && projectCode() === 'FLT' && tab === 'Setup') {
                bookOpenContext(inheritGrant(fleetSetupPath), fleetSetupFocus, ['.draft-vl .vl', '[data-task-scroll]']);
              } else if (surface() === 'project' && ['FLT', 'ARC'].includes(projectCode() ?? '') && tab === 'Results') {
                go(inheritGrant(scopePath() + '/results'));
              } else go(inheritGrant(surface() === 'project'
                ? tab === 'Overview' ? scopePath() : tab === 'Tasks' ? scopedTasks() : withParams(scopedTasks(), { facet: tab })
                : tab === 'Summary' ? '/projects' : tab === 'Tasks' ? catalogue : withParams(catalogue, { facet: tab })));
            }} />
        }>
          <BotSectionTabs scope={botScope()} value={viewTab()}
            onChange={tab => {
              const next = inheritGrant(tab === 'activity' ? botBase() : withParams(botBase(), { tab }));
              if (path() === bot && viewTab() === 'activity' && tab === 'settings') {
                bookGo(next, undefined, continueBookOuterReturn(isBotBrowseRoute));
              } else go(next);
            }} />
        </Show>
      </Show>
      <Show when={taskCode() || !finite() && (viewTab() === 'Tasks' || viewTab() === 'tasks')} fallback={
        <Show when={path() === compare} fallback={
          <Show when={finite()} fallback={<Empty text={viewTab() + ' is outside the task-row draft.'} action={<Link href={listBase()}>Open Tasks</Link>} />}>
            <TaskPreview />
          </Show>
        }><Comparison /></Show>
      }>
        <Show when={!taskCode()}>
        <div class="draft-list" data-row-context={context()} data-bot-window-scope={isBotWindow() ? botScope() : undefined}
          data-bot-window-pages={isBotWindow() ? botPages() : undefined} data-bot-loaded={isBotWindow() ? rows().length : undefined}
          data-bot-next-cursor={botCursor()} data-bot-loaded-cursor={isBotWindow() ? entry().botTaskWindow?.cursor : undefined}
          data-paging-loaded={taskWindow()?.tasks.length} data-paging-total={taskWindow()?.total}
          data-paging-reads={taskWindow()?.reads} data-paging-duplicates={taskWindow()?.duplicates}
          data-paging-next={taskWindow() ? taskWindow()?.nextAfter?.[2] ?? 'end' : undefined}
          data-bot-duplicates={isBotWindow() ? rows().length - new Set(rows().map(t => t.code)).size : undefined}>
          <section class="panel">
            <ListFrame bar={<FilterBar placeholder="Search tasks" query={q()} onQuery={q => patch({ q })}
              shown={taskWindow()?.tasks.length ?? filtered().length} total={taskWindow()?.total ?? (isBotWindow() && botCursor() ? filtered().length : rows().length)}
              extra={<Show when={surface() !== 'bot'}>
                <Presets system={['Open tasks', 'Needs me']} presets={Object.keys(saved())}
                  systemTips={{ 'Open tasks': 'Tasks in progress, queued, waiting, held or paused' }}
                  active={params().get('view') === 'Running' ? 'Open tasks' : params().get('view')}
                  onPick={name => {
                    // Keep the existing view key and lifecycle states for retained links.
                    if (name === 'Open tasks') patch({ view: 'Running', state: 'in_progress,queued,waiting,held,paused' });
                    else if (name === 'Needs me') patch({ view: name, state: 'waiting,failed' });
                    else { const p = new URLSearchParams(saved()[name]); patch({ view: name, q: p.get('q') ?? undefined, group: p.get('group') ?? undefined, sort: p.get('sort') ?? undefined, state: p.get('state') ?? undefined, focus: p.get('focus') ?? undefined }); }
                  }}
                  onSave={name => { setSaved(s => ({ ...s, [name]: params().toString() })); patch({ view: name }); }}
                  onUnpin={name => { setSaved(s => Object.fromEntries(Object.entries(s).filter(([n]) => n !== name))); if (params().get('view') === name) patch({ view: undefined }); }} />
              </Show>}
              counters={surface() === 'bot'
                ? <Choice label="Managed task states" options={buckets.map(b => ({ ...b, label: b.label + ' (' + filteredQuery().filter(t => b.id === 'all' || bucketOf(t) === b.id).length + ')' }))}
                    value={params().get('bucket') ?? 'all'} onChange={bucket => patch({ bucket: bucket === 'all' ? undefined : bucket })} />
                : <StateCounters family="task" label="Tasks by state" counts={counts()} active={filter()}
                    onAll={() => patch({ state: undefined, view: undefined })}
                    onToggle={s => patch({ state: (filter().includes(s) ? filter().filter(x => s !== x) : [...filter(), s]).join(','), view: undefined })} />}
              tools={<>
                <SelectToggle on={selecting()} onClick={() => selecting() ? exitSelect() : setSelecting(true)} />
                <GroupControl value={group()} options={surface() === 'bot' ? botGroups : groups} onChange={group => patch({ group, view: undefined })} />
                <SortControl value={usesCanonicalSort() ? canonicalSort() : sort()} fields={surface() === 'bot' ? botSorts : taskSorts} onChange={sort => patch({ sort, view: undefined })} />
                <Show when={surface() === 'catalogue'}>
                  <Button label="Focus Fleet" kind="quiet" pressed={params().get('focus') === 'FLT'} onClick={() => patch({ focus: params().has('focus') ? undefined : 'FLT', view: undefined })} />
                </Show>
                <Show when={stale()}>
                  <Button label="Retry" icon="rotate-cw" onClick={() => patch({ demo: undefined })} />
                </Show>
                <Show when={missing()}>
                  <Button label="Reset removed-row case" onClick={() => patch({ demo: undefined, q: undefined })} />
                </Show>
              </>}
              selection={selecting() ? <SelectBar count={checked().length} total={listed().length}
                onAll={() => setChecked(listed().map(t => t.code))} onNone={() => setChecked([])} onExit={exitSelect}
                actions={[
                  { label: 'Pin', icon: 'pin', onClick: () => setPins(ps => [...new Set([...ps, ...checked()])]) },
                  { label: 'Unpin', icon: 'pin-off', onClick: () => setPins(ps => ps.filter(code => !checked().includes(code))) },
                  ...(surface() === 'bot' ? [] : (['Pause', 'Continue', 'Cancel'] as const).map(action => ({
                    label: action, icon: actionIcon[action], danger: action === 'Cancel',
                    disabledReason: checkedRows().some(t => !eligibility(t, action, stale())) ? undefined : 'No selected task allows ' + action.toLowerCase(),
                    onClick: () => action === 'Cancel' ? setConfirm(checkedRows().filter(t => !eligibility(t, action, stale()))) : mutate(action, checkedRows()),
                  }))),
                ]} /> : undefined} />}>
              <Show when={taskWindow()}>{window =>
                <p class="draft-status muted" role="status">Simulation · {window().tasks.length} of {window().total} tasks loaded
                  {window().nextAfter ? ' · Scroll for more' : ' · End of list'}</p>
              }</Show>
              <Show when={isBotWindow()}>
                <p class="draft-status muted" role="status">Simulation · {botCursor()
                  ? rows().length + ' tasks loaded · more tasks available'
                  : rows().length + ' tasks · End of list'}</p>
              </Show>
              <Show when={stale()}>
                <p class="draft-status muted" role="status">Showing the last confirmed list. Refresh failed.</p>
              </Show>
              <Show when={confirm().length > 0}><ProblemRow severity="warning" title={`Cancel ${confirm().length} selected ${confirm().length === 1 ? 'task' : 'tasks'}?`}
                facts="Running work would be asked to stop." actions={[
                  { label: 'Yes, cancel', primary: true, onClick: () => mutate('Cancel', confirm()) },
                  { label: 'Keep', onClick: () => setConfirm([]) },
                ]} /></Show>
              <Show when={!unavailable()} fallback={
                viewDenied() ? <ErrorBanner text="This caller cannot view tasks in this project." />
                  : listState() === 'loading' ? <Skeleton rows={5} />
                    : <ErrorBanner text="Task list could not load." onRetry={() => patch({ demo: undefined })} />
              }>
              <Show when={items().length} fallback={<Empty text="No tasks match this view." action={<Button label="Clear filters"
                onClick={() => patch({ q: undefined, state: undefined, bucket: undefined, focus: undefined, view: undefined })} />} />}>
                <Show when={listUrl()} keyed>{_listUrl => <VirtualList fill class="draft-vl task-row-list" label="Tasks" items={items()} getKey={r => r.key} rowHeight={density()}
                  follow="top" handle={list} keepRowFocus
                  endKey={taskWindow()?.nextAfter?.[2] ?? botCursor()}
                  onEnd={taskWindow()?.nextAfter ? continueProjectTasks : botCursor() ? () => continueBotTasks(botCursor()!) : undefined}
                  rowClass={r => r.kind === 'group' ? 'grp' : r.key === selected() || checked().includes(r.key) ? 'sel' : ''}
                  rowProps={r => r.kind === 'task' ? {
                    'data-task-row': r.key,
                    'aria-selected': r.key === selected() || checked().includes(r.key) ? 'true' : undefined,
                  } : undefined}
                  render={r => r.kind === 'group' ? <GroupHeader label={r.name} icon={r.name === 'Pinned' ? 'pin' : priorityGrouped() ? 'list-ordered' : 'folder-open'}
                    count={r.count} open={!collapsed().includes(r.name)} onToggle={() => setCollapsed(cs => cs.includes(r.name) ? cs.filter(c => c !== r.name) : [...cs, r.name])} />
                    : <Row task={r.task} context={context()} selecting={selecting()} />} />}</Show>
              </Show>
              </Show>
            </ListFrame>
          </section>
        </div>
        </Show>
        <Show when={taskCode()}>
          <article ref={detailPane} class="detail" data-ui="detail" tabindex={-1} aria-label="Task detail">
            <Show when={detail()} fallback={<>
              <DetailHead title="Task unavailable" onClose={close} />
              <Empty text="This task could not be opened. It may have been removed or be outside your access." />
            </>}>{t => <>
              <DetailHead title={t().title} crumb={<><EntityCode code={t().code} kind="task" /><span>{linkedProblemTask() ? 'Problem preview · synthetic' : projectNames[t().project] ?? t().project}</span></>}
                onClose={close} state={<StateBadge family="task" state={t().state} reason={t().reason} unconfirmed={t().unconfirmed} />}
                actions={<Show when={!linkedProblemTask()}>
                  <Show when={commands(t()).length}><ActionMenu label="Task actions" items={commands(t())} /></Show>
                  <Button label="Copy task link" icon="link" iconOnly onClick={() => copyText(location.href.split('#')[0] + '#' + canonical(t()))} />
                </Show>} />
              <TabBar label="Task sections" tabs={workTask() ? [...taskTabs, { id: 'History', label: 'History' }] : taskTabs} value={detailTab()} onChange={next => {
                if (workTask()) {
                  const q = new URLSearchParams(url().split('?')[1]);
                  q.set('tab', next.toLowerCase());
                  history.replaceState(history.state, '', '#' + path() + '?' + q);
                  historyChange();
                } else setDetailTab(next);
              }} />
              <Show when={workTask() && detailTab() === 'History' && workTask()}>{work =>
                <DetailSection title={work().related ? 'Related work' : 'Linked Conversation'}>
                  <Show when={!work().related} fallback={<p>This Task is related. It has no linked Conversation in this fixture, and supplies no action authority.</p>}>
                    <p>Review the same Conversation, with Task context. This link supplies no new authority.</p>
                    <span data-book-focus="steering-task-conversation"><Button label="Open linked Conversation" icon="messages-square"
                      onClick={() => bookOpenContext(addressFor(work().name, work().layout), 'steering-task-conversation',
                        ['.draft-work article.detail', '.draft-vl .vl'], { workControls: true })} /></span>
                  </Show>
                </DetailSection>}
              </Show>
              <Show when={detailTab() === 'Details'}>
                <Show when={t().project !== 'ARC' && t().project !== 'TST'}><DetailSection title="Outcome"><p>{linkedProblemTask() ? 'Inspect why the sample runner check reached its deadline.' : t().state === 'held' ? 'Confirm the new wording before it reaches the verification queue.' : t().state === 'completed' ? 'Check that every delivered result opens from its task.' : t().unconfirmed ? 'Recover the runner observation before resuming this check.' : 'Verify the task flow and retain a browser trace of the working path.'}</p></DetailSection></Show>
                <DetailSection title="Task facts">
                  <dl class="draft-detail-facts">
                    <dt>Spend</dt><dd>{t().spend == null ? 'Unavailable' : fmtSpend.format(t().spend!)}</dd>
                    <dt>Delivery</dt><dd>{linkedProblemTask() ? 'Unknown' : t().delivery ? <StageChip stage={t().delivery!} /> : 'No delivery reported'}</dd>
                    <dt>Executions</dt><dd>{t().attempts ?? 'Unavailable'}</dd>
                    <dt>Task controls</dt><dd>{t().access === 'read' ? 'Read-only access' : isFinished(t().state) ? 'Finished' : 'Available to this operator'}</dd>
                  </dl>
                </DetailSection>
              </Show>
              <Show when={detailTab() === 'Executions'}>
                <TaskExecutions code={t().code} attempts={t().attempts} stale={stale()} />
              </Show>
              <Show when={detailTab() === 'Results'}>
                <DetailSection title="Results"><p>{linkedProblemTask() ? 'Result evidence unavailable in this fixture.' : t().state === 'completed' ? 'Browser verification report retained by the task.' : 'No results yet.'}</p></DetailSection>
              </Show>
            </>}</Show>
          </article>
        </Show>
      </Show>
    </Show>
    <Show when={menu()} keyed>{m => <ContextMenu label={m.t.title} at={m.at}
      onClose={() => { setMenu(undefined); focusRow(m.t.code, m.context, m.at.trigger)?.focus({ preventScroll: true }); }}
      items={[
        { label: 'Open task', icon: 'external-link', onClick: () => open(m.t, m.context, m.at.trigger) },
        ...(['global', 'project', 'bot'].includes(m.context) && path() !== compare ? [
          { label: pins().includes(m.t.code) ? 'Unpin' : 'Pin', icon: 'pin' as const, onClick: () => pin(m.t.code) },
          { label: 'Select', icon: 'square' as const, onClick: () => select(m.t.code) },
        ] : []),
        { label: 'Copy code', icon: 'copy', onClick: () => copyText(m.t.code) },
        { label: 'Copy link', icon: 'link', onClick: () => copyText(location.href.split('#')[0] + '#' + canonical(m.t)) },
        ...commands(m.t),
      ]} />}</Show>
    <Show when={note()}><p class="draft-status" role="status">{note()}</p></Show>
  </section>;
}
