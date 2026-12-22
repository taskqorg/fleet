import { createEffect, onCleanup, Show } from 'solid-js';
import {
  Button, StallRecovery, newRecoveryView, type RecoveryAction, type RecoveryResult, type RecoveryView,
} from '../../packages/ui/src/index.ts';
import type { WorkStallRecovery } from '../../contracts/generated/ops.ts';
import { accessGeneration, isAccessCurrent, onAccessInvalidated } from './access.ts';
import { op, OpError } from './api.ts';
import { navigate } from './router.ts';
import { cell, type Cell } from './signal.ts';

const unavailable = cell<ReadonlySet<string>>(new Set());
const pageViews = new Map<string, Map<string, Cell<RecoveryView>>>();
onAccessInvalidated.add(() => {
  unavailable.value = new Set();
  pageViews.clear();
});

type StallReturn = { key: string; offset: number; scroll: number; generation: number; scope: string };
type ProjectScope = { projectIds?: string[]; excludeProjectIds?: string[] };

export function useRecoveryPage(projects: () => ProjectScope) {
  const navigation = window.navigation;
  const currentEntry = cell(navigation?.currentEntry ?? null);
  const updateEntry = () => { currentEntry.value = navigation?.currentEntry ?? null; };
  navigation?.addEventListener('currententrychange', updateEntry);
  onCleanup(() => navigation?.removeEventListener('currententrychange', updateEntry));
  const scope = () => {
    const { projectIds, excludeProjectIds } = projects();
    return JSON.stringify([projectIds?.toSorted() ?? [], excludeProjectIds?.toSorted() ?? []]);
  };
  const fallback = new Map<string, Cell<RecoveryView>>();
  const state = () => {
    const entry = currentEntry.value;
    let views = entry ? pageViews.get(entry.key) : fallback;
    if (!views && entry) {
      const retained = new Set(window.navigation.entries().map(item => item.key));
      for (const key of pageViews.keys()) if (!retained.has(key)) pageViews.delete(key);
      views = new Map();
      pageViews.set(entry.key, views);
    }
    const key = scope();
    let view = views!.get(key);
    if (!view) {
      view = cell(newRecoveryView());
      views!.set(key, view);
    }
    return view;
  };
  return { state, scope };
}
type RecoveryRows = () => readonly WorkStallRecovery[];
const scrollPane = (element: HTMLElement | undefined) => element?.closest<HTMLElement>('.detail.home, .shell-main');

function openStallTask(task: string, opener: HTMLElement, key: string, scope: string) {
  const scroller = scrollPane(opener);
  const stallReturn: StallReturn = {
    key, scope, generation: accessGeneration(), scroll: scroller?.scrollTop ?? 0,
    offset: opener.getBoundingClientRect().top - (scroller?.getBoundingClientRect().top ?? 0),
  };
  history.replaceState({ ...history.state, stallReturn }, '');
  navigate('/tasks/' + encodeURIComponent(task), { state: { stallTaskOrigin: task } });
}

export function openStallRow(task: string, opener: HTMLElement, scope: string) {
  openStallTask(task, opener, 'row:' + task, scope);
}

export function closeStallTask(task: string | undefined): boolean {
  if (!task || history.state?.stallTaskOrigin !== task) return false;
  history.back();
  return true;
}

// An opener may render after its view, and mobile figures can change the height above it.
export function useStallReturn(root: () => HTMLElement, ready: () => boolean, scope: () => string | null) {
  const state = history.state ?? {};
  const { stallReturn, ...rest } = state as { stallReturn?: StallReturn };
  if (stallReturn) history.replaceState(rest, '');
  if (!stallReturn || stallReturn.generation !== accessGeneration()) return false;
  const returning = stallReturn;
  const rowReturn = returning.key.startsWith('row:');
  const input = new AbortController();
  let frame: number | undefined;
  let layout: ResizeObserver | undefined;
  let rows: MutationObserver | undefined;
  let focused: HTMLElement | null = null;
  const cancel = () => {
    if (frame !== undefined) cancelAnimationFrame(frame);
    layout?.disconnect();
    rows?.disconnect();
    input.abort();
  };
  const stop = (event: Event) => { if (event.type !== 'focusin' || event.target !== focused) cancel(); };
  for (const event of ['pointerdown', 'wheel', 'keydown', 'focusin']) {
    document.addEventListener(event, stop, { passive: true, capture: true, signal: input.signal });
  }
  const focus = (target: HTMLElement | null) => {
    focused = target;
    target?.focus({ preventScroll: true });
  };
  onCleanup(cancel);
  createEffect(() => [scope(), ready(), accessGeneration()] as const, ([effectiveScope, loaded, generation]) => {
    if (generation !== returning.generation || (effectiveScope !== null && effectiveScope !== returning.scope)) {
      cancel();
      return;
    }
    if (!loaded || frame !== undefined || input.signal.aborted || effectiveScope === null) return;
    frame = requestAnimationFrame(() => {
      const page = root();
      const scroller = scrollPane(page);
      if (!scroller) { cancel(); return; }
      let opener: HTMLElement | null = null;
      let fallback: HTMLElement | null = null;
      const restore = () => {
        if (!opener?.isConnected) {
          scroller.scrollTop = returning.scroll;
          if (rowReturn && fallback?.isConnected) fallback.scrollIntoView({ block: 'nearest' });
          return;
        }
        const relative = opener.getBoundingClientRect().top - scroller.getBoundingClientRect().top;
        const maximumTop = Math.max(0, scroller.clientHeight - opener.offsetHeight);
        const top = Math.max(0, Math.min(maximumTop, returning.offset));
        scroller.scrollTop += relative - top;
      };
      const restoreOpener = () => {
        if (opener?.isConnected) return;
        const anchor = [...page.querySelectorAll<HTMLElement>('[data-stall-return]')]
          .find(node => node.dataset.stallReturn === returning.key);
        opener = anchor?.matches('button') ? anchor : anchor?.querySelector('button') ?? null;
        if (opener) {
          restore();
          focus(opener);
          return;
        }
        fallback = rowReturn
          ? page.querySelector<HTMLElement>('[aria-label="In work"] .live-open') ?? page.querySelector<HTMLElement>('.li-window-day')
          : page.querySelector<HTMLElement>('.recovery-open');
        restore();
        if (fallback && focused === fallback) return;
        focus(fallback);
      };
      restoreOpener();
      // Live can replace the stalled opener with the active row after its separate task read settles, and a row that
      // leaves its stall group for ordinary work moves without changing the page's height: re-anchor on every change.
      if (rowReturn) {
        rows = new MutationObserver(() => { if (opener?.isConnected) restore(); else restoreOpener(); });
        rows.observe(page, { childList: true, subtree: true });
      } else if (!opener) { cancel(); return; }
      layout = new ResizeObserver(restore);
      layout.observe(page);
      layout.observe(scroller);
      for (const section of page.querySelectorAll('.recovery, .live-main')) layout.observe(section);
    });
  });
  return true;
}

async function readOutcome(decisionId: string, answer: string): Promise<RecoveryResult> {
  try {
    const reply = await op('questions_list', { questionId: decisionId, limit: 1 });
    const row = reply.questions[0];
    if (row?.state === 'answered' && row.answer === answer) return { decisionId, status: 'applied' };
    if (row && row.state !== 'open') {
      return { decisionId, status: 'refused', detail: 'This recovery decision has changed.' };
    }
  } catch { /* The coordinator did not confirm the effect. */ }
  return { decisionId, status: 'unconfirmed' };
}

// Each decision and its answer already form an idempotent write. Separate transactions
// keep a changed task from rolling back the rest of the selection.
async function applyRecovery(rows: RecoveryRows, currentScope: () => boolean, action: RecoveryAction, ids: string[]): Promise<RecoveryResult[]> {
  const generation = accessGeneration();
  const scoped = new Map(rows().map(row => [row.decisionId, row]));
  const results: RecoveryResult[] = [];
  for (const decisionId of ids) {
    const choice = scoped.get(decisionId)?.choices.find(item => item.action === action);
    if (!isAccessCurrent(generation) || !currentScope() || !choice || unavailable.value.has(decisionId) ||
        !rows().some(row => row.decisionId === decisionId && row.choices.some(item => item.action === action && item.answer === choice.answer))) {
      results.push({ decisionId, status: 'refused', detail: 'This action is no longer available for the task.' });
      continue;
    }
    unavailable.value = new Set([...unavailable.value, decisionId]);
    let result: RecoveryResult;
    try {
      const row = await op('questions_answer', { questionId: decisionId, answer: choice.answer });
      result = row?.state === 'answered' && row.answer === choice.answer
        ? { decisionId, status: 'applied' }
        : await readOutcome(decisionId, choice.answer);
    } catch (error) {
      if (isAccessCurrent(generation) && error instanceof OpError && [400, 404, 409].includes(error.status)) {
        result = { decisionId, status: 'refused', detail: error.message };
      } else {
        result = isAccessCurrent(generation) ? await readOutcome(decisionId, choice.answer) : { decisionId, status: 'unconfirmed' };
      }
    }
    if (result.status === 'refused' && isAccessCurrent(generation)) {
      const remaining = new Set(unavailable.value);
      remaining.delete(decisionId);
      unavailable.value = remaining;
    }
    results.push(result);
  }
  return results;
}

export function RecoveryPanel(p: {
  rows: readonly WorkStallRecovery[];
  ready: boolean;
  reload: () => void;
  page: ReturnType<typeof useRecoveryPage>;
}) {
  const rows = () => p.ready ? p.rows : [];
  return <Show when={p.page.state()} keyed>{view => <StallRecovery
    items={rows().filter(row => !unavailable.value.has(row.decisionId)).map(row => ({
      ...row, actions: row.choices.map(choice => choice.action),
    }))}
    view={view}
    apply={async (action, ids) => {
      const scope = p.page.scope();
      try { return await applyRecovery(rows, () => p.page.scope() === scope, action, ids); }
      finally { p.reload(); }
    }}
    taskLink={row => <span data-stall-return={'result:' + row.decisionId}>
      <Button label={row.taskCode} name={'Open task ' + row.taskCode} kind="quiet" cls="mono recovery-task"
        onClick={event => {
          if (event.currentTarget instanceof HTMLElement) {
            openStallTask(row.taskCode, event.currentTarget, 'result:' + row.decisionId, p.page.scope());
          }
        }} />
    </span>}
  />}</Show>;
}
