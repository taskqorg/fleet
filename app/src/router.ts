// Lightweight History API router for Solid 2 replacing wouter-preact.
import { createContext, createEffect, createMemo, createSignal, useContext, type Accessor } from 'solid-js';
import { cell } from './signal.ts';
import { capturePane, type PaneSnapshot } from './route-return.ts';
import { internalUrl, targetUrl } from './routes.ts';

// The address bar shows target routes (routes.ts); views see the path they understand. An earlier path in the address bar
// (a bookmark, an outside link, Back to an old entry) is replaced by its target route, keeping the query and hash.
// A project's facet keeps its project in the path (routes.ts), so the query takes part in both translations.
const address = () => (location.pathname || '/') + location.search;
const redirect = () => {
  if (typeof location === 'undefined' || typeof history === 'undefined') return;
  const target = targetUrl(address());
  if (target !== address()) history.replaceState(history.state, '', target + location.hash);
};
redirect();
const readInternal = () => (typeof location !== 'undefined' ? internalUrl(address()) : '/');
const readPath = () => readInternal().split('?')[0];
const readQuery = () => readInternal().split('?').slice(1).join('?');

const locCell = cell(readPath());
const searchCell = cell(readQuery());

type ReturnState = { run: string; ids: number[]; parent?: string; snapshot?: PaneSnapshot };
export type TalkContext = { project?: string | null; bot?: string | null; preset?: string | null };
export type RouteFrame = {
  id: number;
  url: ReturnType<typeof cell<string>>;
  opener?: HTMLElement;
  openerLabel?: string | null;
  returning: ReturnType<typeof cell<{ url: string; snapshot: PaneSnapshot } | undefined>>;
  talk?: TalkContext;
  selection: ReturnType<typeof cell<string | undefined>>;
};
let frameSeq = 0;
const newFrame = (id = ++frameSeq): RouteFrame => ({
  id, url: cell(readInternal()), returning: cell<{ url: string; snapshot: PaneSnapshot } | undefined>(undefined),
  selection: cell<string | undefined>(undefined),
});
const frames = cell<RouteFrame[]>([newFrame()]);
export const routeFrames = () => frames.value;
export function useTalkContext(get: Accessor<TalkContext | undefined>) {
  const route = useContext(RouteFrameContext);
  if (!route) return;
  createEffect(get, next => {
    route.frame.talk = next;
    return () => { if (route.frame.talk === next) delete route.frame.talk; };
  });
}

export function useWorkSelection() {
  const route = useContext(RouteFrameContext);
  if (route) {
    const selection = route.frame.selection;
    return [() => selection.value, (key: string) => { selection.value = key; }] as const;
  }
  const [selected, setSelected] = createSignal<string>();
  return [selected, setSelected] as const;
}

export const RouteFrameContext = createContext<{ frame: RouteFrame; active: Accessor<boolean> } | null>(null);
const marker = 'fleetWorkRoute';
const run = crypto.randomUUID();
const returnState = (): ReturnState | undefined => history.state?.[marker];
const frameState = (ids: number[], parent?: string): ReturnState => ({ run, ids, parent });
const workEntry = (url: string) => /^\/(?:questions(?:\/[^/]+)?|(?:conversations|overview)\/[^/]+)\/?$/.test(url.split('?')[0]);

export function hasWorkOrigin(): boolean {
  return !!returnState()?.parent;
}

export function workParent(fallback: string): string {
  return returnState()?.parent ?? fallback;
}

export function closeWork(fallback: string) {
  if (returnState()?.parent) history.back();
  else navigate(fallback, { replace: true });
}

export function syncLocation(restore = false) {
  redirect();
  locCell.value = readPath();
  searchCell.value = readQuery();
  const current = frames.peek();
  const state = returnState();
  const ids = state?.run === run ? state.ids : undefined;
  const next = ids?.map(id => current.find(frame => frame.id === id) ?? newFrame(id))
    ?? [restore && state?.snapshot ? newFrame() : current[0]];
  // A forward entry can be reopened after its work panes were disposed. Missing source panes
  // are recreated only on Back, so opening or reloading a direct URL doesn't read the catalogue.
  const retained = next.filter((frame, index) => index === next.length - 1 || current.includes(frame));
  const top = retained.at(-1)!;
  const url = readInternal();
  if (top.url.peek().split('?')[0] !== url.split('?')[0]) top.selection.value = undefined;
  if (restore) {
    // Stall returns carry their own opener and scroll. A snapshot from an
    // earlier retained route (such as Balancing) must not compete with them.
    const stallReturn = history.state?.stallReturn;
    const snapshot = stallReturn ? undefined : state?.snapshot;
    top.returning.value = snapshot ? { url, snapshot } : undefined;
    if (snapshot) top.selection.value = snapshot.selected;
    if (stallReturn) {
      delete top.opener;
      delete top.openerLabel;
    }
  } else if (top.url.peek() !== url) top.returning.value = undefined;
  top.url.value = url;
  if (retained.length !== current.length || retained.some((frame, i) => frame !== current[i])) frames.value = retained;
}

if (typeof window !== 'undefined') {
  window.addEventListener('popstate', () => syncLocation(true));
}

export const pathname: Accessor<string> = () => locCell.value;
/** The view's path and query as they are now (not tracked): for a change built from the URL at the moment of the change. */
export const currentUrl = () => (typeof location !== 'undefined' ? readInternal() : locCell.value + (searchCell.value ? '?' + searchCell.value : ''));
export const search: Accessor<string> = () => searchCell.value;

export function navigate(to: string, opts?: { replace?: boolean; state?: unknown; retainSource?: boolean; opener?: HTMLElement }) {
  if (typeof location === 'undefined' || typeof history === 'undefined') {
    const [pathPart, ...rest] = internalUrl(to.split('#')[0] || '/').split('?');
    locCell.value = pathPart || '/';
    searchCell.value = rest.join('?');
    return;
  }
  const url = new URL(to, location.origin);
  const next = targetUrl(url.pathname + url.search) + url.hash;
  const state = opts?.state && typeof opts.state === 'object' ? opts.state : {};
  const current = frames.peek(), top = current.at(-1)!;
  const old = returnState(), nextInternal = internalUrl(next);
  // A detail may discover its project's canonical URL after loading. That replacement belongs
  // to the same history entry and must preserve its source.
  const canonicalizing = opts?.replace && old?.parent && nextInternal.split('/')[1] === readPath().split('/')[1];
  if ((canonicalizing || opts?.retainSource || workEntry(nextInternal)) && (next !== address() + location.hash || opts?.replace)) {
    if (opts?.replace && old?.parent) {
      history.replaceState({ ...state, [marker]: old }, '', next);
    } else if (!opts?.replace) {
      top.opener = opts?.opener ?? (typeof HTMLElement !== 'undefined' && document.activeElement instanceof HTMLElement ? document.activeElement : undefined);
      top.openerLabel = top.opener?.getAttribute('aria-label');
      const snapshot = typeof document === 'undefined' ? undefined : capturePane(top.opener, top.selection.peek());
      history.replaceState({ ...history.state, [marker]: { ...frameState(current.map(f => f.id), old?.parent), snapshot } }, '');
      history.pushState({ ...state, [marker]: frameState([...current.map(f => f.id), ++frameSeq], address() + location.hash) }, '', next);
    } else {
      history.replaceState(state, '', next);
    }
  } else {
    const entry = current.length > 1 ? { ...state, [marker]: frameState([++frameSeq]) } : opts?.state ?? null;
    if (opts?.replace) history.replaceState(entry, '', next);
    else if (!workEntry(nextInternal) || next !== address() + location.hash) history.pushState(entry, '', next);
  }
  syncLocation();
}

/** Reactive pathname accessor and imperative navigator, matching Solid 2 `[getter, action]` conventions. */
export function useLocation(): readonly [Accessor<string>, typeof navigate] {
  const route = useContext(RouteFrameContext);
  if (!route) return [pathname, navigate] as const;
  return [createMemo(() => route.frame.url.value.split('?')[0]), (to, opts) => {
    if (route.active()) navigate(to, opts);
  }] as const;
}

/** Reactive query string accessor (without leading `?`). */
export function useSearch(): Accessor<string> {
  const route = useContext(RouteFrameContext);
  return route ? createMemo(() => route.frame.url.value.split('?').slice(1).join('?')) : search;
}
