import { ownsChanges } from '../library-changes/paths.ts';
import { bookCloseContext, bookHasContext, bookGo, bookNavigate, historyChange, isLiveEntry, readBookPath } from '../routes.ts';
import { systemRoute } from './fixture.ts';

const addressBase = 'https://system-preview.invalid';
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
const reloadPrefix = 'fleet-system-preview:';
function retainArrival(arrival: Arrival | undefined) {
  // Fleet's sandboxed managed document clears history.state and blocks sessionStorage on reload.
  // This tab-local backup contains only an allowlisted fixture route, focus key and scroll offsets.
  if (!window.name || window.name.startsWith(reloadPrefix)) {
    window.name = arrival ? reloadPrefix + JSON.stringify({ length: history.length, arrival }) : '';
  }
}
function reloadedArrival(): Arrival | undefined {
  if (performance.getEntriesByType('navigation')[0]?.toJSON().type !== 'reload' ||
    !window.name.startsWith(reloadPrefix)) return undefined;
  try {
    const saved = JSON.parse(window.name.slice(reloadPrefix.length));
    const from = saved.arrival?.from;
    if (saved.length === history.length && saved.arrival.route === current() && from &&
      systemRoute(from.route) && /^[a-z:.-]+$/.test(from.target) &&
      Number.isFinite(from.pane) && Number.isFinite(from.tree)) return saved.arrival;
  } catch { /* An invalid or expired backup uses the direct-entry fallback. */ }
}
const pane = () => document.querySelector<HTMLElement>('[data-system-pane]');
const tree = () => document.querySelector<HTMLElement>('.system-list [data-ui=catalogue-tree] .vl');
const byKey = (key: string) => [...document.querySelectorAll<HTMLElement>('[data-system-key]')]
  .find(e => e.dataset.systemKey === key && e.getClientRects().length > 0);
function target(key: string) {
  if (key.startsWith('tree:')) return [...document.querySelectorAll<HTMLElement>('[data-node-id]')]
    .find(e => e.dataset.nodeId === key.slice(5) && e.getClientRects().length > 0);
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

export function advance(destination: string, fromKey: string, nextKey?: string, bookFocus?: string) {
  const route = current();
  if (route === destination) return;
  const from: Place = { route, target: fromKey, pane: pane()?.scrollTop ?? 0, tree: tree()?.scrollTop ?? 0 };
  history.replaceState({ ...(isLiveEntry() ? history.state : {}), bookInstance: performance.timeOrigin, systemPlace: from }, '');
  const arrival = { route: destination, from };
  bookGo(destination, bookFocus, { systemArrival: arrival });
  retainArrival(arrival);
  if (nextKey) focusPane(destination, nextKey);
}
export function restoreEntry(route: string) {
  const here = isLiveEntry() ? history.state?.systemPlace as Place | undefined : undefined;
  if (here?.route === route) focusPane(route, here.target, here);
  if (isLiveEntry() && history.state?.systemArrival) retainArrival(history.state.systemArrival);
}
export function closeTo(fallback: string, fallbackKey: string) {
  if (bookHasContext() && ownsChanges(history.state.bookFrom)) return bookCloseContext(fallback);
  const arrival = isLiveEntry() ? history.state?.systemArrival as Arrival | undefined : undefined;
  if (arrival?.route === current() && systemRoute(arrival.from.route)) {
    history.back();
    return;
  }
  const recovered = reloadedArrival()?.from;
  retainArrival(undefined);
  bookNavigate(recovered?.route ?? fallback, { replace: true });
  focusPane(recovered?.route ?? fallback, recovered?.target ?? fallbackKey, recovered);
}

export function replaceKeepingArrival(destination: string) {
  if (destination === current()) return;
  const previous = isLiveEntry() ? history.state : {};
  const from = (previous?.systemArrival as Arrival | undefined)?.from ?? reloadedArrival()?.from;
  const arrival = from ? { route: destination, from } : undefined;
  history.replaceState({ ...previous, bookInstance: performance.timeOrigin, systemArrival: arrival }, '', '#' + destination);
  retainArrival(arrival);
  historyChange();
}
