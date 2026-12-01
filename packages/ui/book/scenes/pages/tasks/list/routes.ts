import { botEntryView, botConversationTarget, botTalkOrigin, archiveBotPath } from './bot-entry/paths.ts';
import { ownsBotRuns } from './bot-runs/paths.ts';
import { projectRoute } from './project/paths.ts';
import { systemRoute } from './system/fixture.ts';
import { labRoute } from './lab/paths.ts';
import { executionRoute } from './execution/fixture.ts';
import { ownsShellState } from './shell-states/fixture.ts';
import { ownsSharedButton } from './shared-button/paths.ts';
import { ownsChanges } from './library-changes/paths.ts';
import { libraryRoute } from './library/paths.ts';
import { operatorRoute } from './operator/paths.ts';
import balancingManifest from './balancing/scene.json';
import { resourceComparison, sameShellRoutes } from './balancing/fixture.ts';
import formats from './result-formats/scene.json';
import { configureRoute, fleetSetupFocus } from './configure/paths.ts';
import { ownsResults } from './results-catalogue/fixture.ts';
import { ownsQuestionPath } from './questions/paths.ts';
import { quickPmPath } from './quick-fixture.ts';
import { answerCaseFor } from './answer-fixture.ts';
import { routes as contextual } from './context-fixture.ts';

const balancingPaths = new Set<string>([...Object.values(balancingManifest.states), ...sameShellRoutes]);
const quotaPaths = new Set<string>([...balancingPaths].filter(path => /^\/system\/balancing(?:-readonly|-paused|-scoped|-stale)?$/.test(path) || path === '/system/accounts?pilot=balancing-reuse' || path === resourceComparison)
  .flatMap(path => ['last-recorded', 'confirmed-fixture'].map(mode => path + (path.includes('?') ? '&' : '?') + 'quota=' + mode)));
const formatPaths = new Set<string>(Object.values(formats.states));
const sharedContextPaths = new Set<string>([contextual.projects, contextual.project, contextual.tasks,
  contextual.bot, contextual.library, contextual.questionTask]);
export const taskAccessDenied = (params: URLSearchParams) => params.get('case') === 'denied' || params.get('role') === 'denied';
export const taskReadOnly = (params: URLSearchParams) => params.get('case') === 'readonly' || params.get('role') === 'reader';
const ownedTaskDetails = new Set<string>([contextual.task, contextual.questionTask]);
const contextualPaths = new Set<string>(Object.values(contextual).map(path => path.split('?')[0]));

export const bookPath = '/tasks/connected';
export const quickPath = '/conversations/new?case=4';
export const quickConversation = '/conversations/C-FLT-8225?pilot=quick';
export const balancing = '/system/balancing';
export const catalogue = '/projects/tasks';
export const projectTasks = '/projects/FLT/tasks';
export const botTasks = '/library/bots/B-FLT-8149?tab=tasks';

export function contextPath(path: string) {
  const value = new URL(path, 'https://fleet.invalid');
  value.searchParams.set('pilot', 'context');
  return value.pathname + value.search;
}

export function taskReadContext(params: URLSearchParams) {
  const result = new URLSearchParams();
  for (const key of ['role', 'grant', 'case']) {
    const value = params.get(key);
    if (value && (key !== 'case' || ['readonly', 'denied'].includes(value))) result.set(key, value);
  }
  return result.size ? '?' + result : '';
}

export const contextAddress = (path: string) => '#' + contextPath(path);

export function contextLocalPath(path: string) {
  const value = new URL(path || contextual.start, 'https://fleet.invalid');
  value.searchParams.delete('pilot');
  return value.pathname + value.search;
}

export const readBookPath = () => location.hash.slice(1) || bookPath;
export const isLiveEntry = () => history.state?.bookInstance === performance.timeOrigin;

export function bookView(path: string) {
  if (path === bookPath) return 'book';
  if (!path.startsWith('/') || path.startsWith('//')) return 'unavailable';
  if (ownsShellState(path)) return 'shell-state';
  if (ownsSharedButton(path)) return 'shared-button';
  if (ownsQuestionPath(path)) return 'questions';
  if (formatPaths.has(path)) return 'formats';
  if (balancingPaths.has(path) || quotaPaths.has(path)) return 'balancing';
  if (systemRoute(path)) return 'system';
  if (path.startsWith('/home?') && answerCaseFor(contextLocalPath(path), 'compact')) return 'context';
  if (operatorRoute(path)) return 'operator';
  if (executionRoute(path)) return 'execution';
  if (labRoute(path)) return 'lab';
  if (ownsChanges(path)) return 'library-changes';
  if (libraryRoute(path)) return 'library';
  if (projectRoute(path)) return 'project';
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  if (base === '/projects/TST/tasks' || base === '/projects/ARC/tasks') return 'tasks';
  if (ownedTaskDetails.has(base)) return taskAccessDenied(params) ? 'tasks' : 'context';
  if (base === '/projects/TST/tasks/T-TST-1' && taskAccessDenied(params)) return 'tasks';
  if (configureRoute(path)) return 'configure';
  if (ownsBotRuns(path)) return 'bot-runs';
  if (botEntryView(path)) return 'bot-entry';
  if (base === archiveBotPath && params.get('tab') === 'tasks' && !params.has('pilot')) return 'tasks';
  if (botConversationTarget(base) || base === quickPmPath) return 'conversation';
  if (base === '/live' && params.get('pilot') === 'row') return 'tasks';
  if (base === '/conversations/new' || base === '/conversations/C-FLT-8225' && params.get('pilot') === 'quick') return 'quick';
  if (params.get('pilot') === 'context') return contextualPaths.has(base) ? 'context' : 'unavailable';
  if (ownsResults(path)) return 'results';
  if (base === '/conversations' || base === '/home/C-FLT-8147' ||
    /^\/conversations\/C-[A-Z0-9-]+$/i.test(base) && base !== '/conversations/C-FLT-8226' && !contextualPaths.has(base)) return 'conversation';
  if (contextualPaths.has(base) && !sharedContextPaths.has(base)) return 'context';
  if (base === contextual.bot && params.get('tab') === 'settings') return 'context';
  if (['/task-row-comparison', '/conversations/C-FLT-8226', '/tasks', '/tasks/active', '/tasks/held', '/tasks/completed', '/tasks/unconfirmed',
    '/projects', catalogue, '/projects/FLT', '/projects/NWK', projectTasks, '/projects/NWK/tasks',
    contextual.library, '/library/bots', contextual.bot].includes(base)
    || /^\/(?:tasks|projects\/tasks|projects\/[A-Z]+\/tasks)\/T-[A-Z]+-\d+$/.test(base)) return 'tasks';
  return 'unavailable';
}

export function historyChange() {
  // pushState and replaceState do not emit hashchange.
  window.dispatchEvent(new HashChangeEvent('hashchange'));
}

const searchFocus = 'shell-search';
export const entityCardFocusPrefix = 'entity-card:';
export const bookHasSearchReturn = () => isLiveEntry() && history.state?.bookReturn?.focus === searchFocus;
const shellScroll = () => document.querySelector<HTMLElement>('.shell-main');
const returnPanes = ['.split-list', '.split-view > .detail', '.conversation-scene [data-pilot-scroll]', '.conversation-scene [data-lifecycle-list]'] as const;
export const hasQuestionOpener = () => isLiveEntry() && history.state?.questionsEntry === true;

export function closeQuestionStep(parent: string) {
  if (hasQuestionOpener()) bookClose(parent);
  else {
    history.replaceState(null, '', '#' + parent);
    historyChange();
  }
}

export const bookHasContext = () => isLiveEntry() && history.state?.bookContext === true && !!history.state?.bookFrom;
export const bookHasContextReturn = () => isLiveEntry() && !!history.state?.bookReturn?.regions;

export function bookOpenContext(path: string, focus: string, regions: string[] = [], data: Record<string, unknown> = {}) {
  bookGo(path, focus, { ...data, bookContext: true }, regions);
}

export function bookOpenSearch(path: string) {
  const from = readBookPath();
  if (from === path) return;
  const feed = document.querySelector<HTMLElement>('[data-ui="history"][data-history-count]');
  const last = feed?.querySelector<HTMLElement>('[data-history-target]:last-child');
  const size = Number(feed?.dataset.historyCount);
  if (size && last?.dataset.historySeq) {
    history.replaceState({
      ...(isLiveEntry() ? history.state : {}),
      bookInstance: performance.timeOrigin,
      historyWindow: { path: from, size, last: Number(last.dataset.historySeq) },
    }, '');
  }
  bookOpenContext(path, searchFocus, [
    ...returnPanes, '.draft-vl .vl', '[data-task-scroll]', '[data-system-pane]', '[data-setup-resource-list] .vl', '.cat-tree .vl',
  ],
    { bookSearch: path.split('?')[0] });
}

export const bookHasSearchContext = () => bookHasContext() && history.state?.bookSearch === readBookPath().split('?')[0];

export function bookCloseSearch() {
  if (!bookHasSearchContext()) return false;
  bookClose(readBookPath());
  return true;
}

export function bookCloseContext(fallback: string, focus?: string) {
  if (bookHasContext()) return bookClose(fallback);
  history.replaceState(focus ? { bookInstance: performance.timeOrigin, bookReturn: { focus, top: 0 } } : null, '', '#' + fallback);
  historyChange();
}

type BookOuterReturn = { path: string; steps: number };

function bookOuterReturn(owns: (path: string) => boolean): BookOuterReturn | undefined {
  if (!isLiveEntry()) return;
  const scoped = history.state?.bookOuterReturn as BookOuterReturn | undefined;
  if (scoped && owns(scoped.path)) return scoped;
  const from = history.state?.bookFrom;
  return typeof from === 'string' && owns(from) ? { path: from, steps: 1 } : undefined;
}

/** Carry an outer Close through one explicit drill-down pushed on the book stack. */
export function continueBookOuterReturn(owns: (path: string) => boolean) {
  const outer = bookOuterReturn(owns);
  return outer ? { bookOuterReturn: { path: outer.path, steps: outer.steps + 1 } } : {};
}

export function closeBookOuter(owns: (path: string) => boolean) {
  const outer = bookOuterReturn(owns);
  if (!outer) return false;
  if (outer.steps === 1) bookClose(outer.path);
  else history.go(-outer.steps);
  return true;
}

export function bookGo(path: string, focus?: string, data: Record<string, unknown> = {}, regions?: string[]) {
  const from = readBookPath();
  if (path === from) return;
  const talk = botTalkOrigin(from);
  history.replaceState({
    ...(isLiveEntry() ? history.state : {}),
    bookInstance: performance.timeOrigin,
    botTalkReturn: talk && path === talk.conversation && data.botTalkOrigin === from && focus === talk.focus ? from : undefined,
    bookReturn: focus ? { focus, top: shellScroll()?.scrollTop ?? 0,
      regions: regions?.map(selector => ({ selector, top: document.querySelector<HTMLElement>(selector)?.scrollTop ?? 0 })),
      panes: data.questionsEntry ? returnPanes.map(selector => document.querySelector<HTMLElement>(selector)?.scrollTop ?? 0) : undefined,
    } : undefined,
  }, '');
  history.pushState({ ...data, bookFrom: from, bookInstance: performance.timeOrigin }, '', '#' + path);
  historyChange();
}

export function bookNavigate(path: string, options?: { replace?: boolean }) {
  if (path === readBookPath()) return;
  if (!options?.replace) return bookGo(path);
  history.replaceState(null, '', '#' + path);
  historyChange();
}

export function bookClose(fallback: string) {
  if (isLiveEntry() && history.state?.bookFrom) history.back();
  else {
    history.replaceState(null, '', '#' + fallback);
    historyChange();
  }
}

export function restoreBookReturn(path: string, previous?: string) {
  const state = history.state;
  const talk = botTalkOrigin(path);
  const persistedBotReturn = !!talk && state?.botTalkReturn === path && state?.bookReturn?.focus === talk.focus;
  const point = isLiveEntry() || persistedBotReturn ? state?.bookReturn : undefined;
  const view = bookView(path);
  const forwardQuestionDetail = previous?.startsWith('/questions/') && view === 'questions' && !path.startsWith('/questions');
  if (!point && (!previous || bookView(previous) === view && !forwardQuestionDetail && !['configure', 'operator'].includes(view))) return;
  const entityReturn = point?.focus?.startsWith(entityCardFocusPrefix);
  let retries = 0;
  let previousAnchor: HTMLElement | undefined;
  const restore = () => {
    if (readBookPath() !== path) return;
    const pane = shellScroll();
    if (pane) pane.scrollTop = point?.top ?? 0;
    if (point?.panes) returnPanes.forEach((selector, index) => {
      const scroll = document.querySelector<HTMLElement>(selector);
      if (scroll) scroll.scrollTop = point.panes[index];
    });
    const anchor = point?.focus === searchFocus
      ? document.querySelector<HTMLElement>('[data-ui="shell-header"] .shell-search')
      : entityReturn
      ? Array.from(document.querySelectorAll<HTMLElement>('[data-ui="entity-code"][aria-label="'
        + CSS.escape(point.focus.slice(entityCardFocusPrefix.length)) + '"]')).find(node => node.getClientRects().length > 0)
      : point
      ? Array.from(document.querySelectorAll<HTMLElement>('[data-book-focus="' + CSS.escape(point.focus) + '"]')).find(node => node.getClientRects().length > 0)
      : document.querySelector<HTMLElement>('[data-book-arrival]');
    const fleetSetupTab = point?.focus === fleetSetupFocus && anchor
      ? Array.from(anchor.querySelectorAll<HTMLElement>('[role=tab]'))
        .find(tab => tab.textContent?.trim() === 'Setup' && tab.getClientRects().length)
        ?? anchor.querySelector<HTMLElement>('[data-ui=tab-bar] button.tab-more')
      : undefined;
    const control = fleetSetupTab ?? (anchor?.matches('a,button,input,textarea,[tabindex]') ? anchor
      : anchor?.querySelector<HTMLElement>('[role=tab][aria-selected=true]') ?? anchor?.querySelector<HTMLElement>('a,button'));
    if (point?.regions) for (const { selector, top } of point.regions) {
      const region = document.querySelector<HTMLElement>(selector);
      if (region) region.scrollTop = top;
    }
    // A responsive virtual row can be replaced after restoring the scroll position.
    if (point?.regions && (!control || !control.getClientRects().length || entityReturn && control !== previousAnchor) && retries++ < 16) {
      previousAnchor = control ?? undefined;
      requestAnimationFrame(restore);
      return;
    }
    control?.focus({ preventScroll: true });
  };
  if (persistedBotReturn || entityReturn || point?.focus === fleetSetupFocus) {
    // The task list settles its row density and tab overflow after the return pane mounts.
    requestAnimationFrame(() => requestAnimationFrame(restore));
  } else requestAnimationFrame(restore);
}
