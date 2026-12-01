import { bookCloseContext, bookHasContext, bookHasContextReturn, historyChange, bookNavigate as navigate, readBookPath } from '../routes.ts';

const addressBase = 'https://lab-preview.invalid';
export const current = readBookPath;
export const parsed = (path: string) => new URL(path, addressBase);
export function withQuery(path: string, changes: Record<string, string | undefined>) {
  const url = parsed(path);
  for (const [key, value] of Object.entries(changes)) {
    if (value === undefined) url.searchParams.delete(key);
    else url.searchParams.set(key, value);
  }
  return url.pathname + url.search;
}

type Place = { route: string; target: string; pane: number; tree: number };
type Arrival = { route: string; from: Place };
const pane = () => document.querySelector<HTMLElement>('[data-lab-pane]');
const tree = () => document.querySelector<HTMLElement>('.lab-list [data-ui=catalogue-tree] .vl');
const byKey = (key: string) => [...document.querySelectorAll<HTMLElement>('[data-lab-key]')]
  .find(e => e.dataset.labKey === key && e.getClientRects().length > 0);
function target(key: string) {
  if (key.startsWith('tree:')) return [...document.querySelectorAll<HTMLElement>('[data-node-id]')]
    .find(e => e.dataset.nodeId === key.slice(5) && e.getClientRects().length > 0);
  if (key.startsWith('tab:')) return [...document.querySelectorAll<HTMLElement>('[role=tab]')]
    .find(e => e.textContent?.trim() === key.slice(4) && e.getClientRects().length > 0);
  if (key.startsWith('filter:')) return [...document.querySelectorAll<HTMLElement>('[data-lab-key=filter] button')]
    .find(e => e.textContent?.trim() === key.slice(7));
  const wrapper = byKey(key);
  if (!wrapper) return undefined;
  return wrapper.matches('button,a,[tabindex]') ? wrapper : wrapper.querySelector<HTMLElement>('button,a,[tabindex]') ?? undefined;
}

export function focusPane(route: string, key: string, previous?: Place) {
  let attempt = 0;
  const apply = () => {
    if (current() !== route) return;
    const node = target(key);
    if (!node && attempt++ < 40) { requestAnimationFrame(apply); return; }
    (node ?? pane())?.focus({ preventScroll: true });
    if (previous) {
      const scroller = pane(), catalogue = tree();
      if (scroller) scroller.scrollTop = previous.pane;
      if (catalogue) catalogue.scrollTop = previous.tree;
    } else node?.scrollIntoView({ block: 'nearest' });
  };
  requestAnimationFrame(apply);
}

export function advance(destination: string, fromKey: string, nextKey?: string) {
  const route = current();
  if (route === destination) return;
  const from: Place = { route, target: fromKey, pane: pane()?.scrollTop ?? 0, tree: tree()?.scrollTop ?? 0 };
  history.replaceState({ ...history.state, bookInstance: performance.timeOrigin, labPlace: from }, '');
  navigate(destination);
  history.replaceState({ ...history.state, labArrival: { route: destination, from } satisfies Arrival }, '');
  if (nextKey) focusPane(destination, nextKey);
}
export function restoreEntry(route: string) {
  if (bookHasContextReturn()) return;
  const here = history.state?.labPlace as Place | undefined;
  if (here?.route === route) focusPane(route, here.target, here);
}
export function closeTo(fallback: string, fallbackKey: string, openers: string[] = [fallbackKey]) {
  if (bookHasContext()) return bookCloseContext(fallback);
  const arrival = history.state?.labArrival as Arrival | undefined;
  if (arrival?.route === current() && (arrival.from.route === fallback || openers.includes(arrival.from.target))) {
    history.back();
  } else {
    navigate(fallback, { replace: true });
    focusPane(fallback, fallbackKey);
  }
}

export function replaceKeepingArrival(destination: string) {
  if (bookHasContext()) {
    history.replaceState(history.state, '', '#' + destination);
    historyChange();
    return;
  }
  const from = (history.state?.labArrival as Arrival | undefined)?.from;
  navigate(destination, { replace: true });
  if (from) history.replaceState({ ...history.state, labArrival: { route: destination, from } satisfies Arrival }, '');
}
