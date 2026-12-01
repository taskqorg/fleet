import { createSignal } from 'solid-js';

export const page = '/system/balancing';
export const livePreview = page + '-live';
export const system = '/system';
export const draftPath = page + '-draft';

type Project = 'FLT' | 'DZN';
export type Selection = { host?: string; account?: string; project: Project };
export type Draft = { context: Required<Selection>; text: string; recipient: 'hal0' | 'pm' };
type Point = { path: string; key: string; scroll: number; paneScroll?: number };
type Snapshot = { selection: Selection; drafts: Record<string, Draft>; active?: string };
type Entry = { instance?: number; from?: Point; restore?: Point; snapshot?: Snapshot };
type Launch = { from: Point; trigger: HTMLElement };
const launchers = new Map<string, Launch>();
let returning: Launch | undefined;

const entry = (): Entry => history.state?.fleetBalancing ?? {};
const initial = entry().snapshot;
export const [selection, setSelection] = createSignal<Selection>(initial?.selection ?? { project: 'FLT' }, { ownedWrite: true });
const [drafts, setDrafts] = createSignal<Record<string, Draft>>(initial?.drafts ?? {}, { ownedWrite: true });
export const [activeDraft, setActiveDraft] = createSignal(initial?.active, { ownedWrite: true });

export const getDraft = (key: string) => drafts()[key];
export const putDraft = (key: string, value: Draft) => setDrafts(all => ({ ...all, [key]: value }));
const pathNow = () => location.hash.slice(1) || page;
const main = () => document.getElementById('main');
const pane = () => main()?.querySelector<HTMLElement>('[data-system-pane]');
const activeFrom = () => entry().instance === performance.timeOrigin ? entry().from : undefined;
export const originPath = () => activeFrom()?.path ?? pathNow();
let lastPath = pathNow();
history.scrollRestoration = 'manual';
const snapshot = (): Snapshot => ({ selection: selection(), drafts: drafts(), active: activeDraft() });
const write = (change: Partial<Entry>) => {
  history.replaceState({ ...history.state, fleetBalancing: { ...entry(), ...change, instance: performance.timeOrigin } }, '');
};

function point(trigger?: HTMLElement): Point {
  const anchor = (trigger ?? document.activeElement)?.closest<HTMLElement>('[data-bal-anchor]');
  return { path: pathNow(), key: anchor?.dataset.balAnchor ?? 'balancing-title', scroll: main()?.scrollTop ?? 0, paneScroll: pane()?.scrollTop };
}

const focusable = 'button, a[href], textarea, [tabindex="-1"]';

function requestFocus(path: string, key: string, scroll?: number, trigger?: HTMLElement, paneScroll?: number) {
  requestAnimationFrame(() => requestAnimationFrame(() => {
    if (pathNow() !== path) return;
    const anchor = document.querySelector<HTMLElement>(`[data-bal-anchor="${CSS.escape(key)}"]`);
    const target = trigger?.isConnected && trigger.getClientRects().length ? trigger
      : anchor?.matches(focusable) ? anchor : anchor?.querySelector<HTMLElement>(focusable);
    if (!target || !target.getClientRects().length) return;
    if (scroll !== undefined) target.focus({ preventScroll: true });
    else target.focus();
    const work = main();
    if (work && scroll !== undefined) work.scrollTop = scroll;
    const detail = pane();
    if (detail && paneScroll !== undefined) detail.scrollTop = paneScroll;
    if (document.activeElement === target && returning?.from.path === path) returning = undefined;
  }));
}

export function restore(path: string) {
  const launch = returning?.from.path === path ? returning : undefined;
  const saved = launch?.from ?? entry().restore;
  if (saved?.path === path) requestFocus(path, saved.key, saved.scroll, launch?.trigger, saved.paneScroll);
}

function traverse() {
  const path = pathNow();
  if (path !== lastPath) {
    const launch = launchers.get(lastPath);
    if (launch?.from.path === path) returning = launch;
    lastPath = path;
  }
  restore(path);
}

addEventListener('popstate', traverse);
addEventListener('hashchange', traverse);

export function openChild(path: string, key: string, go: (path: string) => void, trigger: HTMLElement) {
  const from = point(trigger);
  launchers.set(path, { from, trigger });
  write({ restore: from, snapshot: snapshot() });
  go(path);
  lastPath = path;
  write({ from, restore: undefined, snapshot: snapshot() });
  requestFocus(path, key, 0);
}

export function replaceSystemScenario(path: string) {
  if (path !== page && !path.startsWith(page + '-')) return false;
  const [origin, query] = activeFrom()?.path.split('?') ?? [];
  if (origin !== system || new URLSearchParams(query).get('view') !== 'catalogue') return false;
  if (path !== pathNow()) {
    // Scenario switches stay within the catalogue's Balancing entry. Nested owners still push.
    history.replaceState(history.state, '', '#' + path);
    window.dispatchEvent(new HashChangeEvent('hashchange'));
    requestFocus(path, 'balancing-title', 0);
  }
  return true;
}

const fromBook = () => history.state?.bookFrom === '/tasks/connected'
  && history.state?.bookInstance === performance.timeOrigin;

export function parent(path: string, fallback?: string) {
  const from = activeFrom();
  if (from && from.path !== path) return from.path;
  if (path === page && fromBook()) return '/tasks/connected';
  return fallback ?? (path === draftPath ? page : system);
}

export function closeChild(path: string, fallback?: string) {
  const from = activeFrom();
  const launch = from ? launchers.get(path) : undefined;
  if (from && from.path !== path || path === page && fromBook()) {
    write({ snapshot: snapshot() });
    if (launch) returning = launch;
    history.back();
    return;
  }
  const to = parent(path, fallback);
  if (to === path) return;
  history.replaceState(null, '', '#' + to);
  window.dispatchEvent(new HashChangeEvent('hashchange'));
  requestFocus(to, to === page ? 'discuss'
    : /^\/system\/(hosts|accounts)\?/.test(to) ? 'comparison-title' : 'balancing-shortcut', 0);
}

export function beforeOwnerLink(trigger?: HTMLElement) {
  write({ restore: point(trigger), snapshot: snapshot() });
}
