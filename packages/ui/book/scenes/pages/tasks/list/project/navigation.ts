import { createContext, useContext } from 'solid-js';
import { bookGo, bookNavigate, isLiveEntry, readBookPath } from '../routes.ts';
import { toTarget } from './port.ts';
import { pipelinePath } from './paths.ts';

export const Route = createContext<() => string>();
export const useSearch = () => {
  const read = useContext(Route)!;
  return () => read().split('?')[1] ?? '';
};
export function useLocation() {
  return [useContext(Route)!, navigate] as const;
}

// This adapter is private preview code. It preserves the exact control and pane in the same-tab journey.
type Snapshot = {
  focus?: { tag: string; label: string; index: number };
  scroll: { kind: string; occurrence: number; top: number }[];
};
const snapshots = new Map<string,Snapshot>();
let generation = 0;
const controls = () => [...document.querySelectorAll<HTMLElement>('main a[href],main button,main input,main textarea,.tab-more,button[aria-label="New project"]')]
  .filter(x => x.getClientRects().length);
const label = (e: HTMLElement) => e.getAttribute('aria-label') ?? e.getAttribute('href') ?? e.innerText.trim();
const regions = () => [...document.querySelectorAll<HTMLElement>('main *')]
  .filter(e => e.clientHeight>35 && /auto|scroll/.test(getComputedStyle(e).overflowY));
const kindOf = (e: HTMLElement) => e.dataset.ui ?? e.className.toString();
function rememberPreviewRoute(route: string) {
  const active = document.activeElement;
  const focus = active?.closest('[role="menu"]')
    ? document.querySelector('.tab-more[aria-expanded="true"]') ?? active
    : active;
  const panes = regions();
  const snap: Snapshot = {
    scroll: panes.flatMap((e,i) => e.scrollTop ? [{ kind: kindOf(e), occurrence: panes.slice(0,i).filter(x=>kindOf(x)===kindOf(e)).length, top: e.scrollTop }] : []),
  };
  if (focus instanceof HTMLElement && focus !== document.body && (focus.closest('main') || focus.matches('button[aria-label="New project"],.tab-more'))) {
    const key = label(focus);
    const index = controls().filter(e => e.tagName===focus.tagName && label(e)===key).indexOf(focus);
    if (index>=0) snap.focus = { tag: focus.tagName, label: key, index };
  }
  snapshots.set(route,snap);
}

export function restorePreviewRoute(route: string) {
  const restore = snapshots.get(route);
  const activeGeneration = ++generation;
  if (!restore) return;
  let trials = 0;
  const attempt = () => {
    if (activeGeneration!==generation) return;
    const panes = regions();
    const focus = restore.focus;
    const control = focus && controls().filter(e => e.tagName===focus.tag && label(e)===focus.label)[focus.index];
    const positions = restore.scroll.map(x => [panes.filter(e=>kindOf(e)===x.kind)[x.occurrence],x.top] as const);
    if ((focus && !control || positions.some(([el])=>!el)) && trials++ < 8) {
      requestAnimationFrame(attempt);
      return;
    }
    for (const [el,top] of positions) if (el) el.scrollTop=top;
    control?.focus({preventScroll:true});
  };
  requestAnimationFrame(() => requestAnimationFrame(attempt));
}

export function openPreviewDetail(_go: (path: string) => void, path: string) {
  const from = readBookPath();
  const target = toTarget(path);
  if (target === from) return;
  rememberPreviewRoute(from);
  bookGo(target, undefined, { projectDetailOrigin: from });
}

function navigate(path: string, options?: { replace?: boolean }) {
  const from = readBookPath();
  const target = toTarget(path);
  if (target === from) return;
  if (options?.replace) return bookNavigate(target, options);
  rememberPreviewRoute(from);
  bookGo(target, undefined, target.split('?')[0] === pipelinePath && new URLSearchParams(target.split('?')[1]).get('tab') === 'experiments'
    ? { projectDetailOrigin: from } : {});
}

export function closePreviewDetail(fallback: () => void) {
  if (isLiveEntry() && history.state?.projectDetailOrigin) history.back();
  else {
    fallback();
    restorePreviewRoute(readBookPath());
  }
}

export function replaceProject(path: string) {
  bookNavigate(toTarget(path), { replace: true });
}
