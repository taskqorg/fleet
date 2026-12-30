// View URL codec (docs/designs/fleet-view-urls-and-list-path.md §1): one canonical URL per operator-app view state.
// Its one import is contracts/vocabulary.json, the words it shares with the coordinator (view_link reads the same file).
import vocabulary from '../../contracts/vocabulary.json' with { type: 'json' };
export type ViewName = 'atlas' | 'tasks' | 'conversations' | 'hosts' | 'overview' | 'results' | 'projects' | 'delivery' | 'history' | 'problems';
export type View = {
  view: ViewName; focus?: string; group?: string; preset?: string; project?: (string | null)[];
  q?: string; sel?: string[]; sort?: string; state?: string[]; archived?: boolean; triage?: 'unacknowledged'; changedSince?: string;
  /** Conversations: the hidden pipeline and Lab steps instead of the list (filter.listed false); how they began (filter.origin). */
  steps?: boolean; origin?: string[]; bot?: string; extra?: Record<string, string | undefined>;
  /** History uses ordered repeated query parameters for its filter clauses and search terms. */
  condition?: string[]; text?: string[];
  /** Not in the URL: projects the list leaves out (the person's ignored ones, OR-34; null is no project). Part of listKey and toPageParams. */
  exclude?: (string | null)[];
};
export type PageParams = { filter: { view?: string; pins?: boolean; state?: string[]; search?: string; projectId?: (string | null)[]; excludeProjectId?: (string | null)[]; untriaged?: boolean; changedSince?: number; archived?: boolean; listed?: boolean; origin?: SessionOrigin[]; botId?: string[] }; group?: string; sort?: string };

// The one source of these lists is contracts/vocabulary.json; the coordinator reads the same file (go/contract Vocabulary).
const L = vocabulary.lists;
export const TASK_STATES = L.tasks.states;
export type TaskState = string;
export const SESSION_STATES = L.conversations.states;
/** How a conversation began (sessions_list origin, contract SessionOrigin). */
export type SessionOrigin = 'person' | 'trigger' | 'task' | 'telegram' | 'fork' | 'pipeline' | 'lab' | 'bot' | 'direct';
export const SESSION_ORIGINS = L.conversations.origins as SessionOrigin[];
export type SessionState = string;
export const TASK_GROUPS = L.tasks.groups;
/** Tasks are grouped by project unless the view says otherwise (owner, 2026-11-16). */
export const DEFAULT_TASK_GROUP = L.tasks.group;
/** Order inside a group (task_page sort): '-' is descending; the default is recently changed first. */
export const TASK_SORTS = L.tasks.sorts;
export const DEFAULT_TASK_SORT = L.tasks.sort;
/** Conversations (sessions_list group and sort): grouped by project, latest activity first unless the view says otherwise. */
export const SESSION_GROUPS = L.conversations.groups;
export const SESSION_SORTS = L.conversations.sorts;
export const DEFAULT_SESSION_GROUP = L.conversations.group;
export const DEFAULT_SESSION_SORT = L.conversations.sort;
export const ARTIFACT_STATES = L.results.states;
/** Delivery stages (delivery_status DeliveryStage); the Delivery list's state filter. */
export const DELIVERY_STAGES = L.delivery.states;
/** Delivery list grouping and order (attention order of stages inside a group); oldest in its stage first by default. */
export const DELIVERY_GROUPS = L.delivery.groups;
export const DELIVERY_SORTS = L.delivery.sorts;
export const DEFAULT_DELIVERY_GROUP = L.delivery.group;
export const DEFAULT_DELIVERY_SORT = L.delivery.sort;
export const VIEWS = vocabulary.views as ViewName[];
const NO_PROJECT = '-';

/**
 * Query syntax shared by list search and the palette (OR-32, OR-36): `key:value` words for the given keys, the rest free
 * text. The Go task_page reads the same syntax (searchTerms); a key a list does not know stays text ("http://x").
 */
export function splitTerms(q: string, keys: readonly string[]): { terms: Record<string, string>; text: string } {
  const terms: Record<string, string> = {}, text: string[] = [];
  for (const w of q.split(/\s+/).filter(Boolean)) {
    const i = w.indexOf(':'), k = w.slice(0, i).toLowerCase();
    if (i > 0 && i < w.length - 1 && keys.includes(k)) terms[k] = w.slice(i + 1); else text.push(w);
  }
  return { terms, text: text.join(' ') };
}

// Values: encodeURIComponent, so ',', '%', '&', '/', '+' and '#' inside a value are always percent-encoded; then ':' and '@'
// are put back for readability (both are legal in a path segment and in a query value).
const enc = (v: string) => encodeURIComponent(v).replace(/%3A/gi, ':').replace(/%40/gi, '@');
// Query values follow form encoding ('+' is a space); a path segment does not ('+' is literal).
const dec = (v: string, query: boolean) => { try { return decodeURIComponent(query ? v.replace(/\+/g, ' ') : v); } catch { return v; } };
const sorted = (xs: string[]) => [...new Set(xs)].sort();

type Key = {
  /** Merge one raw (still encoded) occurrence into the view; repeated keys merge for lists, last wins otherwise. */
  parse: (v: View, raw: string) => void;
  /** The canonical encoded value, or undefined when the view holds the default or nothing. */
  format: (v: View) => string | undefined;
  /** Part of the list key (store and IndexedDB identity of a list). */
  list: boolean;
};
const items = (raw: string) => raw.split(',').map(x => dec(x, true)).filter(Boolean);
const listKey_ = (field: 'state' | 'sel' | 'origin', allowed?: readonly string[]): Key => ({
  parse: (v, raw) => { const xs = items(raw).filter(x => !allowed || allowed.includes(x)); if (xs.length) v[field] = sorted([...(v[field] ?? []), ...xs]); },
  format: v => v[field]?.length ? sorted(v[field]!).map(enc).join(',') : undefined,
  list: field !== 'sel',
});
// Group and sort of a list view: only the view's own values are read, and its default is written as nothing.
const choice = (field: 'group' | 'sort', allowed: readonly string[], def: string): Key => ({
  parse: (v, raw) => { const x = dec(raw, true); if (allowed.includes(x)) v[field] = x; },
  format: v => v[field] && v[field] !== def ? enc(v[field]!) : undefined,
  list: true,
});
const text = (field: 'q' | 'preset' | 'bot', list: boolean): Key => ({
  parse: (v, raw) => { const x = dec(raw, true); if (x) v[field] = x; },
  format: v => v[field] ? enc(v[field]!) : undefined,
  list,
});
const project: Key = {
  // A bare '-' is "no project"; a project whose id is '-' is written %2D, so the two never collide.
  parse: (v, raw) => { const xs = raw.split(',').filter(Boolean).map(x => x === NO_PROJECT ? null : dec(x, true)).filter(x => x !== ''); if (xs.length) v.project = sortProjects([...(v.project ?? []), ...xs]); },
  format: v => v.project?.length ? sortProjects(v.project).map(p => p === null ? NO_PROJECT : p === NO_PROJECT ? '%2D' : enc(p)).join(',') : undefined,
  list: true,
};
const historyKeys = ['condition', 'text'] as const;
const repeated = (key: (typeof historyKeys)[number]): Key => ({
  parse: (v, raw) => { const value = dec(raw, true); if (value) (v[key] ??= []).push(value); },
  format: () => undefined,
  list: false,
});
// null ("no project") sorts first, as '-' would; equal views give equal URLs and equal page params.
function sortProjects(ps: (string | null)[]): (string | null)[] {
  const ids = sorted(ps.filter((p): p is string => p !== null));
  return ps.includes(null) ? [null, ...ids] : ids;
}

// One table per view: every key the view understands, with its parse and canonical format. Anything else goes to extra.
const TABLE: Record<ViewName, Record<string, Key>> = {
  atlas: {},
  tasks: {
    changedSince: {
      parse: (v, raw) => { if (/^[1-9]\d{0,14}$/.test(raw)) v.changedSince = raw; },
      format: v => v.changedSince, list: true,
    },
    triage: { parse: (v, raw) => { if (raw === 'unacknowledged') v.triage = 'unacknowledged'; },
      format: v => v.triage, list: true },
    group: choice('group', TASK_GROUPS, DEFAULT_TASK_GROUP),
    preset: text('preset', false), project, q: text('q', true), sel: listKey_('sel'), state: listKey_('state', TASK_STATES),
    sort: choice('sort', TASK_SORTS, DEFAULT_TASK_SORT),
  },
  conversations: {
    bot: text('bot', true),
    archived: { parse: (v, raw) => { if (raw === '1') v.archived = true; }, format: v => v.archived ? '1' : undefined, list: true },
    steps: { parse: (v, raw) => { if (raw === '1') v.steps = true; }, format: v => v.steps ? '1' : undefined, list: true },
    origin: listKey_('origin', SESSION_ORIGINS),
    group: choice('group', SESSION_GROUPS, DEFAULT_SESSION_GROUP),
    preset: text('preset', false), project, q: text('q', true), sel: listKey_('sel'), state: listKey_('state', SESSION_STATES),
    sort: choice('sort', SESSION_SORTS, DEFAULT_SESSION_SORT),
  },
  // Results (docs/designs/fleet-conversations.md Stage 4): task, execution, media and since ride in extra.
  results: { project, q: text('q', true), state: listKey_('state', ARTIFACT_STATES) },
  // Delivery: the list keys of a list view; the pace range and the picked bucket ride in extra (range, at).
  delivery: {
    group: choice('group', DELIVERY_GROUPS, DEFAULT_DELIVERY_GROUP),
    preset: text('preset', false), project, q: text('q', true), sel: listKey_('sel'), state: listKey_('state', DELIVERY_STAGES),
    sort: choice('sort', DELIVERY_SORTS, DEFAULT_DELIVERY_SORT),
  },
  hosts: {}, overview: {}, projects: {},
  // These screens already own their request query keys. Preserve them as extras on saved links.
  history: { condition: repeated('condition'), project, text: repeated('text') }, problems: {},
};
// The groups and sorts each list view takes, with its defaults (task_page and sessions_list).
const ORDER: Partial<Record<ViewName, { groups: readonly string[]; sorts: readonly string[]; group: string; sort: string }>> = {
  tasks: { groups: TASK_GROUPS, sorts: TASK_SORTS, group: DEFAULT_TASK_GROUP, sort: DEFAULT_TASK_SORT },
  conversations: { groups: SESSION_GROUPS, sorts: SESSION_SORTS, group: DEFAULT_SESSION_GROUP, sort: DEFAULT_SESSION_SORT },
  delivery: { groups: DELIVERY_GROUPS, sorts: DELIVERY_SORTS, group: DEFAULT_DELIVERY_GROUP, sort: DEFAULT_DELIVERY_SORT },
};

/**
 * Checks a view object from outside (an agent's view_link call): every field must be a known key of that view with a valid
 * value. Returns the first problem, or null. Nothing is dropped silently: a bad value is an error, not a broader link.
 */
export function viewProblem(v: unknown): string | null {
  if (!v || typeof v !== 'object' || Array.isArray(v)) return 'view must be an object';
  const o = v as Record<string, unknown>;
  if (!(VIEWS as string[]).includes(o.view as string)) return 'view.view must be one of ' + VIEWS.join(', ');
  const name = o.view as ViewName, table = TABLE[name];
  const strs = (x: unknown) => Array.isArray(x) && x.every(i => typeof i === 'string' && i !== '');
  const states: readonly string[] = name === 'tasks' ? TASK_STATES : name === 'results' ? ARTIFACT_STATES : name === 'delivery' ? DELIVERY_STAGES : SESSION_STATES;
  for (const [k, x] of Object.entries(o)) {
    if (k === 'view' || x === undefined) continue;
    if (k === 'focus') { if (typeof x !== 'string' || !x) return 'focus must be a non-empty string'; continue; }
    if (k === 'extra') { if (!x || typeof x !== 'object' || Object.values(x).some(i => typeof i !== 'string')) return 'extra must map keys to strings'; continue; }
    if (!Object.hasOwn(table, k)) return `${k} is not a key of the ${name} view`;
    if (k === 'state') { if (!strs(x) || !(x as string[]).every(i => states.includes(i))) return 'state must be a list of: ' + states.join(', '); }
    else if (k === 'group') { const gs = ORDER[name]!.groups; if (!gs.includes(x as string)) return 'group must be one of ' + gs.toSorted().join(', '); }
    else if (k === 'sort') { const ss = ORDER[name]!.sorts; if (!ss.includes(x as string)) return 'sort must be one of ' + ss.toSorted().join(', '); }
    else if (k === 'project') { if (!Array.isArray(x) || !x.every(i => i === null || (typeof i === 'string' && i !== ''))) return 'project must be a list of project ids or null'; }
    else if (k === 'sel') { if (!strs(x)) return 'sel must be a list of ids'; }
    else if (k === 'condition' || k === 'text') { if (!strs(x)) return k + ' must be a list of strings'; }
    else if (k === 'q' || k === 'preset' || k === 'bot') { if (typeof x !== 'string') return k + ' must be a string'; }
    else if (k === 'changedSince') { if (typeof x !== 'string' || !/^[1-9]\d{0,14}$/.test(x)) return 'changedSince must be an epoch time in milliseconds'; }
    else if (k === 'triage') { if (x !== 'unacknowledged') return 'triage must be unacknowledged'; }
    else if (k === 'archived' || k === 'steps') { if (typeof x !== 'boolean') return k + ' must be true or false'; }
    else if (k === 'origin') { if (!strs(x) || !(x as string[]).every(i => (SESSION_ORIGINS as string[]).includes(i))) return 'origin must be a list of: ' + SESSION_ORIGINS.join(', '); }
  }
  return null;
}

/**
 * Parses a path with query ('/tasks/a?state=failed') or a full URL (its pathname and search are used).
 * Returns null when the path is not an operator-app view, or when a full URL's origin is not opts.origin (when given;
 * without opts.origin any origin is accepted), so callers can reject it.
 */
export function parseView(input: string, opts: { origin?: string | null } = {}): View | null {
  let s = input;
  if (/^[a-z][a-z0-9+.-]*:\/\//i.test(s)) {
    let u: URL; try { u = new URL(s); } catch { return null; }
    if (opts.origin !== undefined) { let want: string; try { want = new URL(opts.origin ?? '').origin; } catch { return null; } if (u.origin !== want) return null; }
    s = u.pathname + u.search;
  }
  s = s.split('#')[0];
  const qi = s.indexOf('?'), path = qi < 0 ? s : s.slice(0, qi), query = qi < 0 ? '' : s.slice(qi + 1);
  const seg = path.split('/');
  if (seg[0] !== '' || seg.length > 3 || (seg.length === 3 && !seg[2])) return null;
  const name = dec(seg[1] ?? '', false);
  if (!(VIEWS as string[]).includes(name)) return null;
  const view: View = { view: name as ViewName };
  if (seg[2]) view.focus = dec(seg[2], false);
  const table = TABLE[view.view];
  for (const part of query.split('&').filter(Boolean)) {
    const eq = part.indexOf('='), k = dec(eq < 0 ? part : part.slice(0, eq), true), raw = eq < 0 ? '' : part.slice(eq + 1);
    if (Object.hasOwn(table, k)) table[k].parse(view, raw); else (view.extra ??= {})[k] = dec(raw, true);
  }
  return view;
}

const join = (ps: [string, string][]) => ps.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)).map(([k, x]) => `${k}=${x}`).join('&');
const known = (v: View, keep: (k: Key) => boolean): [string, string][] =>
  Object.entries(TABLE[v.view]).filter(([, k]) => keep(k)).map(([name, k]) => [name, k.format(v)] as [string, string | undefined])
    .filter((p): p is [string, string] => p[1] !== undefined);

export function formatView(v: View): string {
  // Legacy Delivery views carried the project in the URL's extras.
  if (v.view === 'delivery' && !v.project?.length && v.extra?.project) {
    const old = v.extra.project;
    v = { ...v, project: old.split(',').filter(Boolean).map(id => id === NO_PROJECT ? null : id) };
  }
  const ps = known(v, () => true), table = TABLE[v.view];
  if (v.view === 'history') {
    for (const key of historyKeys) for (const x of v[key] ?? (v.extra?.[key] ? [v.extra[key]!] : [])) ps.push([key, enc(x)]);
  }
  // An absent value (undefined) is no parameter, never the text "undefined".
  for (const [k, x] of Object.entries(v.extra ?? {})) if (x !== undefined && !Object.hasOwn(table, k)) ps.push([enc(k), enc(x)]);
  const q = join(ps);
  // A dot segment ('.', '..') would be resolved away by the browser, so its dots are escaped.
  const focus = v.focus === '.' || v.focus === '..' ? v.focus.replace(/\./g, '%2E') : v.focus && enc(v.focus);
  return `/${v.view}${focus ? '/' + focus : ''}${q ? '?' + q : ''}`;
}

/** Decode the tuple shared by History filter chips and saved shortcuts. */
export function historyCondition(token: string): [field: string, value: string, label: string, exclude: boolean] | undefined {
  try {
    const parsed: unknown = JSON.parse(token);
    if (!Array.isArray(parsed)) return;
    const [field, value, label, exclude] = parsed;
    if (typeof field === 'string' && typeof value === 'string' && value && typeof label === 'string' && label) {
      return [field, value, label, exclude === true];
    }
  } catch { /* Malformed URL filters have no effect. */ }
}

/** The store and IndexedDB key of a list: view plus canonical query without focus, sel, preset and unknown keys, plus the excluded projects. */
export function listKey(v: View): string {
  const q = join(known(v, k => k.list)), x = v.exclude?.length ? project.format({ ...v, project: v.exclude }) : undefined;
  return v.view + (q ? '?' + q : '') + (x ? '#exclude=' + x : '');
}

/** resolvedBotId is the caller-scoped identity of the bot code in the URL. */
export function toPageParams(v: View, resolvedBotId?: string): PageParams {
  const filter: PageParams['filter'] = {};
  // A state set equal to a Tasks system view travels by name: the coordinator resolves its states (counts-are-views). The
  // request follows the states alone, which the list key holds, so one key always sends one request.
  const named = v.view === 'tasks' && v.state?.length ? (vocabulary.systemViews.tasks as { name: string; state?: string[] }[]).find(p => p.state && sorted(p.state).join() === sorted(v.state!).join()) : undefined;
  if (named) filter.view = named.name;
  else if (v.state?.length) filter.state = sorted(v.state);
  if (v.view === 'tasks' && v.triage) filter.untriaged = true;
  // The person's pinned tasks join the rows and the counts inside the project scope (OR-12, counts-are-views).
  if (v.view === 'tasks') {
    if (v.changedSince) filter.changedSince = Number(v.changedSince);
    filter.pins = true;
  }
  if (v.q) filter.search = v.q;
  if (v.project?.length) filter.projectId = sortProjects(v.project);
  if (v.exclude?.length) filter.excludeProjectId = sortProjects(v.exclude);
  if (v.view === 'conversations') {
    filter.archived = !!v.archived;
    if (v.bot && resolvedBotId) filter.botId = [resolvedBotId];
    if (v.steps) filter.listed = false;
    if (v.origin?.length) filter.origin = sorted(v.origin) as SessionOrigin[];
  }
  const o = ORDER[v.view];
  return o ? { filter, group: v.group ?? o.group, sort: v.sort ?? o.sort } : { filter };
}
