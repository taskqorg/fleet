// Per-person preferences, stored server-side in the person's settings (person_settings_get / person_settings_set,
// docs/designs/fleet-people-access.md section 8 "Preferences"): section pins, row pins, saved views, focus, focus
// presets and ignored projects, column widths, the open side panels (the collapsed navigation among them), the navigation counter views, the last list views and the folded list groups. Agents read and write the same fields through the same operations.
import { cell } from './signal.ts';
import { op, type Ops } from './api.ts';
import { ensureAccessGeneration } from './access.ts';
import { onClear } from './offline.ts';
import { persist, restore } from './persist.ts';
import type { View } from '../../packages/view-url/view-url.ts';
import { NAV_COUNTER_DEFAULTS } from './system-views.ts';
import { workspaces } from '../../packages/ui/src/registry.ts';
import { railPinOrder } from '../../packages/ui/src/controls/rail-pinned-rows.ts';

type Settings = Ops['person_settings_get']['reply'];
type Patch = Omit<Ops['person_settings_set']['request'], 'email'>;
const empty: Settings = { email: '', order: 'list', pins: [], views: [], focus: [], focusPresets: [], ignored: [], widths: {}, rowPins: {}, navCollapsed: false, railPinned: false, lastViews: {}, listGroups: {}, navCounters: {}, panels: {}, timezone: '' };
export const prefs = cell<Settings>(empty);
/**
 * The person's preferences are known: read (or the read failed, so lists still load). Focus-dependent loads (useList, the
 * Overview and Delivery docs) wait for it, so a focused person does not load an unfocused list first. A store clear resets it.
 */
export const prefsRead = cell(false);

// A cleared store (signed out, another person, new grants) forgets the previous person's preferences too.
onClear.add(() => { seq++; epoch++; readSeq++; refreshAfterSave = false; pending = 0; prefs.value = empty; prefsRead.value = false; restorePrefs(); loadPrefs(); });
/** The mirror's copy of the preferences opens focus-dependent loads at once; the read replaces it when it answers. */
function restorePrefs() {
  const e = epoch;
  void restore('prefs').then(v => { if (v && e === epoch && !prefsRead.peek()) { prefs.value = v.data as Settings; prefsRead.value = true; } });
}

// ponytail: last write wins; seq drops a stale reply. Each save sends only what changed: one item (viewPut, viewDelete,
// rowPin, focusPresetPut, focusPresetDelete), one width, or a value the person set whole (focus, section pins in their
// order). The server applies it to the stored copy under the person lock, so saves from other devices and agents survive.
// Saves from this tab still run in order. A failed save shows the server copy again (or the state before it, when unreachable).
// epoch: a store clear drops saves still queued for the previous person; pending: a read never overwrites a save in flight.
let readSeq = 0, refreshAfterSave = false, inflight: { epoch: number; seq: number; done: Promise<void> } | null = null;
let seq = 0, epoch = 0, pending = 0, chain: Promise<unknown> = Promise.resolve();
// Any answer of the current person's read opens the gate (one held back by a save keeps the shown copy, the server's plus
// that save); an answer for a person cleared meanwhile (epoch) does not.
let primed: { epoch: number; settings: Settings } | null = null;
/** The person's settings as boot answered them (main.tsx validator): shown at once, and the next read takes them. */
export function primePrefs(s: Settings) {
  primed = { epoch, settings: s };
  if (!pending) { prefs.value = s; persist('prefs', s); prefsRead.value = true; }
}
export function loadPrefs(): Promise<void> {
  // A setting-change during a local save must be read after the last queued patch settles.
  if (pending) { refreshAfterSave = true; prefsRead.value = true; return Promise.resolve(); }
  // A read already on its way for this person, with no save since it started, answers this call too.
  if (inflight && inflight.epoch === epoch && inflight.seq === seq) return inflight.done;
  const n = seq, e = epoch, read = ++readSeq;
  const done = () => { if (e === epoch) prefsRead.value = true; };
  // The settings boot answered for this person (primePrefs) answer the read the store's clear asked for at the start.
  const asked = ensureAccessGeneration().then(() => {
    if (primed && primed.epoch === e) { const p = primed.settings; primed = null; return p; }
    return op('person_settings_get', {});
  });
  const answered = asked.then(s => {
    if (e !== epoch || read !== readSeq) return;
    if (seq === n && !pending) { prefs.value = s; persist('prefs', s); }
    else if (pending) refreshAfterSave = true;
    else void loadPrefs(); // a save finished while this older read was in flight
    done();
  }, done).finally(() => { if (inflight?.done === answered) inflight = null; });
  inflight = { epoch: e, seq: n, done: answered };
  return answered;
}
function refreshAfterWrites() {
  if (!pending && refreshAfterSave) { refreshAfterSave = false; void loadPrefs(); }
}
/**
 * Show the change at once and send its patch. keepalive (pagehide, a hidden tab): the request outlives the page. It still
 * waits for the saves before it, so an older patch of the same key never lands last; with none in flight it starts at once.
 */
export function savePrefs(change: (s: Settings) => Partial<Settings>, patch: Patch, keepalive = false) {
  const n = ++seq, e = epoch, before = prefs.value;
  prefs.value = { ...before, ...change(before) };
  pending++;
  const send = () => e !== epoch ? null : op('person_settings_set', patch, { keepalive });
  chain = chain.then(send)
    .then(s => { if (e !== epoch) return; pending--; if (s && seq === n) prefs.value = s; refreshAfterWrites(); }, () => { if (e !== epoch) return; pending--; if (seq === n) { prefs.value = before; loadPrefs(); } refreshAfterWrites(); });
}

/** Settles when this tab's queued preference saves have reached the server (a read after it sees them). */
export const prefsSaved = () => chain.then(() => {}, () => {});

const standardScreens = workspaces.filter(w => w.nav).map(w => w.id);
const screenKey = (id: string) => 'screen:' + id;
const standardMenu = standardScreens.map(screenKey);
export const PIN_LISTS = { conversations: 'conversations', bots: 'library', projects: 'projects', order: 'nav' } as const;
export const viewID = (list: string, name: string) => 'view:' + list + ':' + name;

function menuKeyForRow(list: string, id: string): string | undefined {
  if (list === PIN_LISTS.conversations) return 'session:' + id;
  if (list === PIN_LISTS.bots && id.startsWith('bot:')) return id;
  if (list === PIN_LISTS.projects) return 'project:' + id;
}

/** Before the first menu edit, project the old pin groups without changing the stored preferences. */
export function menuOrder(s: Settings): string[] {
  if (s.menu) return s.menu.standard ? standardMenu : s.menu.items;
  const screens = railPinOrder(s.pins, standardScreens).map(screenKey);
  if (!s.railPinned) return screens;
  const bots = (s.rowPins[PIN_LISTS.bots] ?? []).filter(id => id.startsWith('bot:'));
  const conversations = (s.rowPins[PIN_LISTS.conversations] ?? []).map(id => 'session:' + id);
  return [...screens, ...railPinOrder(s.rowPins[PIN_LISTS.order] ?? [], [...bots, ...conversations])];
}

/** Update only the personal menu. An empty custom menu remains distinct from the product defaults. */
export function saveMenu(items: string[]) {
  const menu = { items };
  savePrefs(() => ({ menu }), { menu });
}

export function resetMenu() {
  const menu = { standard: true, items: [] };
  savePrefs(() => ({ menu }), { menu });
}

/** Move visible entries within their slots, retaining unavailable entries and their place. */
export function orderVisibleMenu(ordered: string[]) {
  const shown = new Set(ordered);
  const next = ordered.values();
  saveMenu(menuOrder(prefs.peek()).map(key => shown.has(key) ? next.next().value ?? key : key));
}

const menuWith = (s: Settings, key: string, pinned: boolean) => {
  const items = menuOrder(s);
  return { items: pinned ? [...new Set([...items, key])] : items.filter(id => id !== key) };
};

export function toggleMenuEntry(key: string) {
  const s = prefs.peek(), pinned = !menuOrder(s).includes(key);
  const list = key.startsWith('session:') ? PIN_LISTS.conversations : key.startsWith('bot:') ? PIN_LISTS.bots : key.startsWith('project:') ? PIN_LISTS.projects : undefined;
  if (!list) { saveMenu(menuWith(s, key, pinned).items); return; }
  setRowPin(list, list === PIN_LISTS.bots ? key : key.slice(key.indexOf(':') + 1), pinned);
}

function setRowPin(list: string, id: string, pinned: boolean) {
  const before = prefs.peek(), key = menuKeyForRow(list, id);
  const menu = key && menuOrder(before).includes(key) !== pinned ? menuWith(before, key, pinned) : undefined;
  savePrefs(s => {
    const previous = s.rowPins[list] ?? [];
    const ids = pinned ? [...new Set([...previous, id])] : previous.filter(x => x !== id);
    return { rowPins: { ...s.rowPins, [list]: ids }, ...(menu && { menu }) };
  }, { rowPin: { list, id, pinned }, ...(menu && { menu }) });
}

export function usePins(list: string) {
  return {
    get ids() { return prefs.value.rowPins[list] ?? []; },
    has: (id: string) => (prefs.value.rowPins[list] ?? []).includes(id),
    toggle: (id: string) => {
      const pinned = !(prefs.peek().rowPins[list] ?? []).includes(id); // the live state, not the render's
      setRowPin(list, id, pinned);
    },
    /** A new order of the pins (drag to reorder): the given ids first, then pins the caller did not show, as they were. */
    order: (ids: string[]) => {
      const cur = prefs.peek().rowPins[list] ?? [], given = ids.filter(x => cur.includes(x));
      const next = [...given, ...cur.filter(x => !given.includes(x))];
      savePrefs(s => ({ rowPins: { ...s.rowPins, [list]: next } }), { rowPins: { [list]: next } });
    },
  };
}

/** A saved view: a name and the view keys it sets (docs/designs/fleet-view-urls-and-list-path.md §1). */
export type SavedView = { name: string; view: View; system?: boolean };
/** System presets (fixed, from the app) come first, then the person's own views of this list. */
export function useViews(list: string, system: SavedView[]) {
  const isSystem = (n: string) => system.some(s => s.name === n);
  return {
    get list() {
      const mine: SavedView[] = prefs.value.views.filter(v => v.list === list).map(v => ({ name: v.name, view: v.view as unknown as View }));
      return [...system.map(s => ({ ...s, system: true })), ...mine.filter(v => !isSystem(v.name))];
    },
    save: (v: SavedView) => {
      if (isSystem(v.name)) return;
      const item = { list, name: v.name, view: v.view as unknown as Record<string, unknown> };
      savePrefs(s => { const i = s.views.findIndex(x => x.list === list && x.name === v.name); const vs = [...s.views]; if (i < 0) vs.push(item); else vs[i] = item; return { views: vs }; }, { viewPut: item });
    },
    remove: (n: string) => savePrefs(s => ({
      views: s.views.filter(x => !(x.list === list && x.name === n)),
      ...(s.menu && { menu: { ...s.menu, items: s.menu.items.filter(id => id !== viewID(list, n)) } }),
    }), { viewDelete: { list, name: n } }),
  };
}

/** The focused projects ('-' is no project); empty: every project. An ignored project is never focused. */
export const setFocus = (projects: string[]) => { const f = projects.filter(p => !prefs.value.ignored.includes(p)); savePrefs(() => ({ focus: f }), { focus: f }); };
/** Ignore a project (OR-34): hidden from this person's lists, counts, focus picker and search; it leaves the focus. Or restore it. */
export const setIgnored = (project: string, ignored: boolean) => savePrefs(s => {
  const rest = s.ignored.filter(x => x !== project);
  return { ignored: ignored ? [...rest, project] : rest, focus: ignored ? s.focus.filter(x => x !== project) : s.focus };
}, { ignore: { project, ignored } });
/**
 * The scope of lists and feeds that name no project, as two filters of an operation ('-' is no project): `projectIds`,
 * the focus without ignored projects (undefined: every project), and `excludeProjectIds`, the ignored projects, which the
 * server leaves out (questions_list, executions_list, delivery_status, artifact_list; task_page, sessions_list and
 * list_membership take them as filter.projectId and filter.excludeProjectId). A focus never holds an ignored project, so
 * the exclusion is sent only without one; work outside projects and projects missing from the project list stay visible.
 * withFocus false: every project except ignored projects.
 */
export function scopeIds(withFocus = true): { projectIds?: string[]; excludeProjectIds?: string[] } {
  const { focus, ignored } = prefs.value, f = withFocus ? focus.filter(p => !ignored.includes(p)) : [];
  return f.length ? { projectIds: f } : ignored.length ? { excludeProjectIds: ignored } : {};
}
/** A scope id as a list filter value: '-' (no project) is null. */
export const noProject = (p: string) => p === '-' ? null : p;
/** A saved all-projects view keeps ignoring the current focus, while still excluding ignored projects. */
export function viewScope(v: View, withCurrentFocus = true): ReturnType<typeof scopeIds> {
  return v.project?.length ? { projectIds: v.project.map(id => id ?? '-') }
    : scopeIds(withCurrentFocus && v.extra?.scope !== 'all');
}
/**
 * The project of an item that needs the person lies outside the focus (the "N need you outside focus" count): a focus is
 * set and does not hold it, and it is not ignored. Ignore is full silence; with no focus (All projects) nothing is outside.
 */
export function outsideFocus(project: string | null | undefined) {
  const { focus, ignored } = prefs.value, p = project ?? '-', f = focus.filter(x => !ignored.includes(x));
  return f.length > 0 && !f.includes(p) && !ignored.includes(p);
}
// Views whose URL codec has a project key, so the focus is part of the list key (store and IndexedDB identity).
const FOCUSED = ['tasks', 'results', 'conversations'];
/**
 * A view with the focus as its project filter, or the ignored projects as its exclusion, when the view names no project
 * itself (an explicit project wins, also an ignored one).
 */
export function withFocus(v: View): View {
  if (v.project?.length || !FOCUSED.includes(v.view)) return v;
  const { projectIds, excludeProjectIds } = viewScope(v, !(v.view === 'tasks' && v.triage && v.extra?.all === '1'));
  return projectIds ? { ...v, project: projectIds.map(noProject) } : excludeProjectIds ? { ...v, exclude: excludeProjectIds.map(noProject) } : v;
}
export function saveFocusPreset(name: string, projects = prefs.value.focus) {
  const item = { name, projects };
  savePrefs(s => { const i = s.focusPresets.findIndex(p => p.name === name); const ps = [...s.focusPresets]; if (i < 0) ps.push(item); else ps[i] = item; return { focusPresets: ps }; }, { focusPresetPut: item });
}
export const removeFocusPreset = (name: string) => savePrefs(s => ({ focusPresets: s.focusPresets.filter(p => p.name !== name) }), { focusPresetDelete: name });

/**
 * The view a section's navigation counter counts (nav-rail.md, Counters): a view name of that list, null to turn the
 * counter off, or the section's default, which is stored as no choice so a later default change reaches the person.
 */
export function setNavCounter(section: string, name: string | null) {
  const v = name === null ? '-' : name === NAV_COUNTER_DEFAULTS[section] ? '' : name;
  savePrefs(s => { const c = { ...s.navCounters }; if (v) c[section] = v; else delete c[section]; return { navCounters: c }; }, { navCounters: { [section]: v } });
}

/**
 * Which side panels are open, by panel key (side-panel.md): `nav` is the navigation (stored as navCollapsed), every other
 * panel is in panels. A key left out is open.
 */
export const panelsOf = (s: Settings): Record<string, boolean> => ({ ...s.panels, nav: !s.navCollapsed });
export const setPanel = (key: string, open: boolean) => key === 'nav'
  ? savePrefs(() => ({ navCollapsed: !open }), { navCollapsed: !open })
  : savePrefs(s => ({ panels: { ...s.panels, [key]: open } }), { panels: { [key]: open } });

/** Explicitly set the person's IANA time zone (or empty to clear); never called automatically on page load. */
export const setTimezone = (timezone: string) => savePrefs(() => ({ timezone }), timezone ? { timezone, timezoneExplicit: true } : { timezone });

/** A column or side-panel width in px by key (nav, control, session-context); 0 resets to the default. */
export const setWidth = (key: string, px: number) =>
  savePrefs(s => { const w = { ...s.widths }; if (px) w[key] = Math.round(px); else delete w[key]; return { widths: w }; }, { widths: { [key]: Math.round(px) } });

/**
 * Where the person left each section's list (path and query: sort, grouping, filters, search; never the open item or the
 * checked rows), so the navigation returns to it. This tab's current value is kept here and sent once, when the person
 * leaves the section or the tab hides, through savePrefs like any other preference.
 */
const here = new Map<string, string>();
onClear.add(() => here.clear());
export function noteView(section: string, url: string) { here.set(section, url); }
type Pending = { change: (s: Settings) => Partial<Settings>; patch: Patch };
function viewPatch(section: string): Pending | null {
  const url = here.get(section);
  if (!url || prefs.value.lastViews?.[section] === url) return null;
  return { change: s => ({ lastViews: { ...s.lastViews, [section]: url } }), patch: { lastViews: { [section]: url } } };
}
/** The path the navigation opens for a section: its list as last left (this tab first, then the stored one), or the section. */
export const sectionPath = (section: string) => here.get(section) ?? prefs.value.lastViews?.[section] ?? '/' + section;

/**
 * The groups of each list (`<section>:<grouping>`, `<section>:pinned` for the Pinned group) whose collapse the person
 * flipped away from the page default. A toggle shows at once from this tab's copy and is sent debounced, and at once when
 * the person leaves the section or the tab hides, through savePrefs like any other preference.
 */
const groupsHere = cell<Record<string, string[]>>({});
let groupsTimer: ReturnType<typeof setTimeout> | undefined;
onClear.add(() => { clearTimeout(groupsTimer); groupsHere.value = {}; });
/** The flipped group keys of a list: this tab's unsent toggles first, then the stored ones. */
export const listGroups = (list: string): string[] => groupsHere.value[list] ?? prefs.value.listGroups?.[list] ?? [];
/** At most this many flips per list are kept (the server bound); the oldest go first. */
const MAX_FLIPS = 256;
export function setListGroups(list: string, flipped: string[]) {
  groupsHere.value = { ...groupsHere.value, [list]: flipped.slice(-MAX_FLIPS) };
  clearTimeout(groupsTimer); groupsTimer = setTimeout(saveListGroups, 500);
}
/** Send this tab's unsent toggles when the debounce ends (a section leave and the tab hiding send them with saveOnLeave). */
export function saveListGroups() {
  const p = groupsPatch();
  if (p) savePrefs(p.change, p.patch);
}
function groupsPatch(): Pending | null {
  clearTimeout(groupsTimer); groupsTimer = undefined;
  const here = groupsHere.value, stored = prefs.value.listGroups ?? {};
  const patch = Object.fromEntries(Object.entries(here).filter(([k, v]) => JSON.stringify(v) !== JSON.stringify(stored[k] ?? [])));
  groupsHere.value = {};
  if (!Object.keys(patch).length) return null;
  return { change: s => {
    const next = { ...s.listGroups };
    for (const [k, v] of Object.entries(patch)) if (v.length) next[k] = v; else delete next[k];
    return { listGroups: next };
  }, patch: { listGroups: patch } };
}
/**
 * The person leaves a section, or the page hides or goes away (visibilitychange hidden, pagehide; keepalive, so the
 * request outlives the page): the section's list view and the unsent group toggles go in one request.
 */
export function saveOnLeave(section: string | null, keepalive = true) {
  const ps = [section ? viewPatch(section) : null, groupsPatch()].filter((p): p is Pending => !!p);
  if (ps.length) savePrefs(s => Object.assign({}, ...ps.map(p => p.change(s))), Object.assign({}, ...ps.map(p => p.patch)), keepalive);
}

restorePrefs();
