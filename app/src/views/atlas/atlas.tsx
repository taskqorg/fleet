import { For, Show, createEffect, createMemo, createSignal, onCleanup, onSettled, untrack, useContext } from 'solid-js';
import { Button, PickMenu, Presets, SearchBox, VirtualList, glossary } from '../../../../packages/ui/src/index.ts';
import { prefs, prefsRead, savePrefs, scopeIds, useViews } from '../../prefs.ts';
import { RouteFrameContext, useSearch } from '../../router.ts';
import type { View as SavedViewShape } from '../../../../packages/view-url/view-url.ts';
import { access, isAccessCurrent } from '../../access.ts';
import { op, OpError, type Ops } from '../../api.ts';
import { feedState } from '../../feed.ts';
import { personalTabKey } from '../../persist.ts';
import { useView, type DocFetchState } from '../../store.ts';
import { Go } from '../project-overview.tsx';
import {
  accepts, action, activityMs, dayMs, fields, lensLabels, marks, mergeAtlasReply, outcomes, sources, value,
  type AtlasReply, type Condition, type ConditionField, type Focus, type Lens, type Mark, type Source,
} from './model.ts';
import { Timeline, advance, adjustWindow, clamp, duration, minSpan, repeatModes, speeds, through, utc, type Direction, type RangeHandle, type RepeatMode, type Speed } from './timeline.tsx';
import { createMap, type Extensions } from './map.js';
import { access as accessKind, colonyPrefix, consequence, context, rowOperation, singletonBuckets, uniqueSuffixes } from './observations.ts';

const perspectives = Object.entries(lensLabels);
const presets: Record<string, Partial<View>> = {
  Events: { lens: 'events' }, Hosts: { lens: 'host' }, Actors: { lens: 'actor' },
  Failures: { lens: 'task', filters: [{ field: 'outcome', value: 'Failed' }] },
};
const viewDefaults = { z: 1, cx: .5, cy: .5, query: '', filters: [], inside: false, panel: false } as const;
const sourceKeys = Object.keys(sources) as Source[];
const fieldKeys = Object.keys(fields) as ConditionField[];
const formatCount = (n: number) => n.toLocaleString();
const enc = encodeURIComponent;
const failures = (m: readonly Mark[]) => m.filter(x => x.outcome === 'error').length;
const refusals = (m: readonly Mark[]) => m.filter(x => x.outcome === 'refused').length;

type View = {
  lens: Lens;
  focus?: Focus;
  event?: string;
  bundle?: { ids: readonly string[]; timeline?: true };
  operation?: string;
  inside: boolean;
  panel: boolean;
  filters: readonly Condition[];
  query: string;
  historyStart?: number;
  historyEnd?: number;
  fixedStart?: number;
  span: number;
  speed: Speed;
  mode: RepeatMode;
  playing: boolean;
  solo: boolean;
  depth: 'all' | 'groups';
  preset: string | null;
  z: number;
  cx: number;
  cy: number;
};

type Camera = Pick<View, 'z' | 'cx' | 'cy'>;
const sameCamera = (a: Camera, b: Camera) =>
  Math.abs(a.z - b.z) < 1e-9 && Math.abs(a.cx - b.cx) < 1e-9 && Math.abs(a.cy - b.cy) < 1e-9;

const overview: View = {
  ...viewDefaults, lens: 'events', span: activityMs, speed: 30, mode: 'bounce', playing: true, solo: false, preset: 'Events', depth: 'all',
};
type NamedView = Pick<View, 'lens' | 'filters' | 'query' | 'z' | 'cx' | 'cy' | 'solo' | 'depth'>;
const namedView = ({ lens, filters, query, z, cx, cy, solo, depth }: View): NamedView =>
  ({ lens, filters, query, z, cx, cy, solo, depth });
const resumeValue = (view: View, offset: number, direction: Direction) => ({
  view: { ...namedView(view), span: view.span, historyEnd: view.historyEnd, historyStart: view.historyStart,
    fixedStart: view.fixedStart, preset: view.preset, panel: view.panel, playing: view.playing, mode: view.mode,
    event: view.event, speed: view.speed },
  offset: Math.round(offset), direction,
});
const namedValue = (view: View, offset: number, direction: Direction) =>
  JSON.stringify(resumeValue({ ...view, preset: null, panel: false, event: undefined }, offset, direction));

function decode(raw: string | undefined) {
  try { return JSON.parse(raw ?? '') as Record<string, unknown> | null; } catch { return null; }
}

function readNamed(raw: Record<string, unknown>): NamedView {
  const number = (value: unknown, fallback: number, low: number, high: number) =>
    typeof value === 'number' && Number.isFinite(value) ? clamp(value, low, high) : fallback;
  return {
    lens: typeof raw.lens === 'string' && Object.hasOwn(lensLabels, raw.lens) ? raw.lens as Lens : overview.lens,
    filters: Array.isArray(raw.filters) ? raw.filters.filter((x): x is Condition => x &&
      Object.hasOwn(fields, x.field) && typeof x.value === 'string' && (x.exclude === undefined || typeof x.exclude === 'boolean')) : [],
    query: typeof raw.query === 'string' ? raw.query : '',
    z: number(raw.z, 1, 1, 8), cx: number(raw.cx, .5, 0, 1), cy: number(raw.cy, .5, 0, 1),
    solo: raw.solo === true, depth: raw.depth === 'groups' ? 'groups' : 'all',
  };
}

function restoreResume(raw: string | undefined, reduced: boolean) {
  const state = decode(raw);
  const data = state && typeof state.view === 'object' && state.view ? state.view as Record<string, unknown> : {};
  const stamp = (value: unknown) => typeof value === 'number' && Number.isSafeInteger(value) &&
    value >= dayMs && value <= Date.now() ? value : undefined;
  const span = typeof data.span === 'number' && Number.isFinite(data.span) ? clamp(data.span, minSpan, dayMs) : activityMs;
  const end = stamp(data.historyEnd);
  const fixed = stamp(data.fixedStart);
  const history = stamp(data.historyStart);
  const view: View = {
    ...overview, ...readNamed(data), span,
    historyEnd: end, historyStart: end && history ? clamp(history, end - dayMs, end - span) : undefined,
    fixedStart: end && fixed ? clamp(fixed, history ?? end - dayMs, end - span) : undefined,
    preset: data.preset === null || typeof data.preset === 'string' ? data.preset : overview.preset,
    panel: data.panel === true,
    playing: typeof data.playing === 'boolean' ? data.playing : !reduced,
    mode: repeatModes.includes(data.mode as RepeatMode) ? data.mode as RepeatMode : 'bounce',
    event: typeof data.event === 'string' ? data.event : undefined,
    speed: speeds.includes(data.speed as Speed) ? data.speed as Speed : overview.speed,
  };
  return {
    view,
    direction: state?.direction === -1 ? -1 as const : 1 as const,
    offset: typeof state?.offset === 'number' && Number.isFinite(state.offset) ? clamp(state.offset, 0, span) : 0,
  };
}

const searchId = 'atlas-suggestions';

type Choice = { id: string; label: string; count?: number; pressed?: boolean; select: () => void };

function fitCaptions(canvas: HTMLElement) {
  const bounds = canvas.getBoundingClientRect();
  const labels = [...canvas.querySelectorAll<SVGTextElement>('.canvas-caption text')];
  const matrix = canvas.querySelector('svg')?.getScreenCTM();
  if (!matrix || !labels.length) return;
  const dots = [...canvas.querySelectorAll<SVGCircleElement>('.spot > circle:last-child')].map(dot => ({
    x: dot.cx.baseVal.value * matrix.a + matrix.e,
    y: dot.cy.baseVal.value * matrix.d + matrix.f,
  }));
  const occupied: DOMRect[] = [];
  labels.sort((a, b) => Number(b.parentElement?.getAttribute('data-caption') ?? 12)
    - Number(a.parentElement?.getAttribute('data-caption') ?? 12));
  // Read every text box before writing any caption position.
  const measured = labels.map(label => ({ label, box: label.getBoundingClientRect() }));
  const fits = (box: DOMRect) => box.left >= bounds.left + 2 && box.right <= bounds.right - 2 &&
    box.top >= bounds.top + 2 && box.bottom <= bounds.bottom - 2 &&
    !occupied.some(other => box.left < other.right + 5 && box.right + 5 > other.left &&
      box.top < other.bottom + 3 && box.bottom + 3 > other.top) &&
    !dots.some(dot => dot.x > box.left - 2 && dot.x < box.right + 2 && dot.y > box.top - 2 && dot.y < box.bottom + 2);
  for (const { label, box } of measured) {
    const caption = label.parentElement;
    const x = Number(label.getAttribute('x')), y = Number(label.getAttribute('y'));
    const positions = [[x, y]];
    const below = caption?.getAttribute('data-below');
    if (below) positions.push([x, Number(below)]);
    const near = caption?.getAttribute('data-near');
    if (near) {
      const [cx, cy, radius] = near.split(',').map(Number);
      const offset = radius + box.width / (2 * matrix.a) + 8;
      positions.push([cx, cy - radius - 14], [cx + offset, cy],
        [cx - offset, cy], [cx, cy + radius + 16]);
    }
    const placement = positions.map(([px, py]) => ({
      px, py, bounds: new DOMRect(box.x + (px - x) * matrix.a, box.y + (py - y) * matrix.d, box.width, box.height),
    })).find(candidate => fits(candidate.bounds));
    if (!placement) {
      label.setAttribute('visibility', 'hidden');
      continue;
    }
    occupied.push(placement.bounds);
    if (placement.px !== x) label.setAttribute('x', String(placement.px));
    if (placement.py !== y) label.setAttribute('y', String(placement.py));
  }
}

function tabStorage() {
  try { return window.sessionStorage; } catch { return undefined; }
}

const atlasOverlapMs = 2 * 60_000;
const atlasMaxDeltaAgeMs = 10 * 60_000;

async function fetchAtlasView(rawReq: unknown, signal?: AbortSignal, state?: DocFetchState): Promise<AtlasReply> {
  const req = rawReq as Ops['atlas_view']['request'];
  const prev = state?.previous as AtlasReply | null | undefined;
  const elapsed = state ? Date.now() - state.fetchedAt : -1;
  const canDelta = !!state?.incremental && !!prev && req.day === true && req.until === undefined
    && prev.sources.length > 0 && prev.sources.every(s => s.state === 'complete')
    && elapsed >= 0 && elapsed <= atlasMaxDeltaAgeMs;
  if (!canDelta) return op('atlas_view', req, { signal });
  const since = Math.max(0, Math.floor(prev.at) - atlasOverlapMs);
  try {
    const delta = await op('atlas_view', { ...req, since }, { signal });
    if (delta.at < prev.at) return op('atlas_view', req, { signal });
    return mergeAtlasReply(prev, delta);
  } catch (err) {
    if (err instanceof OpError && err.status === 400) return op('atlas_view', req, { signal });
    throw err;
  }
}

export function Atlas(props: { extensions?: Extensions }) {
  const search = useSearch();
  const relation = createMemo(() => {
    const params = new URLSearchParams(search());
    const step = params.get('step'), run = params.get('pipelineRun');
    return step ? { kind: 'pipelineStepId' as const, id: step } :
      run ? { kind: 'pipelineRunId' as const, id: run } : undefined;
  });
  const route = useContext(RouteFrameContext);
  const active = () => route?.active() ?? true;
  const [paintCamera, setPaintCamera] = createSignal<Camera>(overview, { equals: sameCamera });
  let cameraEnd: ReturnType<typeof setTimeout> | undefined;
  const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches;
  const [view, setView] = createSignal<View>({ ...overview, playing: !reduced });
  const [offset, setOffset] = createSignal(0);
  const [direction, setDirection] = createSignal<Direction>(1);
  const [readyScope, setReadyScope] = createSignal('');
  const [showViews, setShowViews] = createSignal(false);
  const viewList = useViews('atlas', Object.entries(presets).map(([name, settings]) => ({
    name, view: { view: 'atlas', extra: { settings: namedValue({ ...overview, ...settings, playing: !reduced }, 0, 1) } } as SavedViewShape,
  })));
  let pendingSave: ReturnType<typeof setTimeout> | undefined;
  let lastResume = '';
  let entered = false;
  let resumeScope: { generation: number; key: string } | undefined;
  const patch = (data: Partial<View>) => setView(v => ({ ...v, ...data }));
  type Entry = { view: View; offset: number; direction: Direction; scroll: number; routeScroll: number; opener?: Element; returnKey?: string };
  const [back, setBack] = createSignal<Entry[]>([]);
  const [forward, setForward] = createSignal<Entry[]>([]);
  const [wheelActive, setWheelActive] = createSignal(false);
  const [size, setSize] = createSignal({ width: 1, height: 1 });
  type ScopedSnapshot = { scope: string; until?: number; reply: AtlasReply };
  const [retained, setRetained] = createSignal<ScopedSnapshot | null>(null);
  const [projection, setProjection] = createSignal<ScopedSnapshot | null>(null);
  const [showSearch, setSearch] = createSignal(false);
  const [field, setField] = createSignal<ConditionField>();
  const [draft, setDraft] = createSignal('');
  const [activeChoice, setActiveChoice] = createSignal(-1);
  const [held, setHeld] = createSignal<ScopedSnapshot | null>(null);
  const [clock, setClock] = createSignal(Date.now());
  let root: HTMLElement | undefined, canvas: HTMLElement | undefined, graphics: HTMLDivElement | undefined;
  let activityLayer: HTMLCanvasElement | undefined;
  const panel = () => root?.querySelector<HTMLElement>('.atlas-items > .vl');
  let gesture: { x: number; y: number; cx: number; cy: number; moved: boolean } | undefined;
  let wheel: { start: Entry; camera: Camera } | undefined;
  let wheelFrame = 0;
  let wheelEnd: ReturnType<typeof setTimeout> | undefined;
  const map = createMap(props.extensions, tabStorage());
  const { key, matches } = map;

  const preferenceScope = createMemo(() => {
    const { projectIds, excludeProjectIds } = scopeIds();
    return JSON.stringify([projectIds?.toSorted() ?? [], excludeProjectIds?.toSorted() ?? []]);
  });
  const scope = createMemo(() => JSON.stringify([access.value.generation, preferenceScope()]));
  const historyEnd = createMemo(() => view().historyEnd);
  const scopedReply = (entry: ScopedSnapshot | null) =>
    entry?.scope === scope() && (entry.until === historyEnd() ||
      (entry.until === undefined && entry.reply.at === historyEnd())) ? entry.reply : null;
  const request = () => access.value.state === 'open' && prefsRead.value && active() && readyScope() === scope()
    ? { ...scopeIds(), day: true, until: historyEnd() } : null;
  const feed = useView('atlas_view', request, { quiet: 6_000, afterCurrent: true, revalidate: true, fetch: fetchAtlasView });
  createEffect(() => [scope(), access.value.state === 'open' && prefsRead.value] as const, ([key, ready]) => {
    saveResume(true);
    resumeScope = ready ? { generation: access.value.generation, key: preferenceScope() } : undefined;
    entered = false;
    lastResume = '';
    setReadyScope('');
    setHeld(null);
    setRetained(null);
    setProjection(null);
    rangeEntry = undefined;
    rangeAnchor = undefined;
    rangePreview = undefined;
    cancelAnimationFrame(wheelFrame);
    clearTimeout(wheelEnd);
    wheel = undefined;
    setWheelActive(false);
    wheelFrame = 0;
    setBack([]);
    setForward([]);
    clearTimeout(cameraEnd);
    const stored = ready ? prefs.peek().atlasResume?.[preferenceScope()] : undefined;
    let checkpoint: string | undefined;
    try {
      const key = ready ? personalTabKey('atlas:' + preferenceScope()) : undefined;
      checkpoint = key ? tabStorage()?.getItem(key) ?? undefined : undefined;
    } catch { /* The person's server setting remains available. */ }
    const newer = Number(decode(checkpoint)?.at ?? 0) > Number(decode(stored)?.at ?? 0);
    const resume = restoreResume(newer ? checkpoint : stored, reduced);
    setPaintCamera(resume.view);
    setView(resume.view);
    setOffset(resume.offset);
    setDirection(resume.direction);
    workFocus = undefined;
    setSearch(false);
    setShowViews(false);
    setField(undefined);
    setDraft(resume.view.query);
    if (ready) setReadyScope(key);
  });
  createEffect(() => feed.data, reply => {
    const current = request();
    if (!reply || !current) return;
    const next: ScopedSnapshot = { scope: scope(), until: current.until, reply };
    setRetained(next);
    if (!scopedReply(projection()) || projection()?.until !== next.until || !view().playing)
      setProjection(next);
  });
  const snapshot = createMemo(() => access.value.state === 'open'
    ? scopedReply(held()) ?? scopedReply(projection())
    : null);
  const end = createMemo(() => historyEnd() ?? snapshot()?.at ?? clock());
  const floor = () => end() - dayMs;
  const history = createMemo(() => view().historyStart ?? floor());
  const span = createMemo(() => view().span);
  const start = createMemo(() => view().fixedStart ?? end() - span());

  function saveResume(keepalive = false) {
    clearTimeout(pendingSave);
    if (!entered || rangeEntry || !resumeScope || !isAccessCurrent(resumeScope.generation)) return;
    const { key } = resumeScope;
    const state = resumeValue(view(), offset(), direction());
    const comparable = JSON.stringify(state);
    if (lastResume === comparable) return;
    lastResume = comparable;
    const value = JSON.stringify({ ...state, at: Date.now() });
    try {
      const tabKey = personalTabKey('atlas:' + key);
      if (tabKey) tabStorage()?.setItem(tabKey, value);
    } catch { /* Keep saving the person's setting when storage is blocked. */ }
    savePrefs(s => ({ atlasResume: { ...s.atlasResume, [key]: value } }), { atlasResume: { [key]: value } }, keepalive);
  }
  function changed() {
    entered = true;
    clearTimeout(pendingSave);
    pendingSave = setTimeout(saveResume, 200);
  }
  createEffect(view, () => { if (entered) changed(); });
  createEffect(active, visible => { if (!visible) saveResume(true); });
  const [shown, setShown] = createSignal(!document.hidden);
  onSettled(() => {
    const leave = () => saveResume(true);
    const visibility = () => { setShown(!document.hidden); if (document.hidden) leave(); };
    window.addEventListener('pagehide', leave);
    document.addEventListener('visibilitychange', visibility);
    return () => {
      window.removeEventListener('pagehide', leave);
      document.removeEventListener('visibilitychange', visibility);
    };
  });
  onCleanup(() => { if (entered) saveResume(true); });

  createEffect(() => active() && shown() && !!snapshot() && view().playing, playing => {
    if (!playing) return;
    let last = performance.now();
    let frame = requestAnimationFrame(tick);
    function tick(now: number) {
      if (!view().playing || access.value.state !== 'open' || !active() || !shown()) return;
      const previous = direction();
      const before = offset(), mode = view().mode;
      const next = advance(before, previous, Math.max(0, now - last) * view().speed, span(), mode);
      last = now;
      entered = true;
      setOffset(next.offset);
      setDirection(next.direction);
      const restarted = mode === 'bounce' ? next.direction === 1 && previous === -1
        : mode === 'loop' && (next.offset - before) * previous < 0;
      if ((restarted || next.stopped) && !historyEnd() && !showSearch() && scopedReply(retained())) setProjection(retained());
      if (next.stopped) { patch({ playing: false }); changed(); }
      else frame = requestAnimationFrame(tick);
    }
    return () => cancelAnimationFrame(frame);
  });

  onSettled(() => {
    const resize = new ResizeObserver(([entry]) => {
      const { width, height } = entry.contentRect;
      if (width <= 0 || height <= 0) return;
      const next = { width: Math.round(width), height: Math.round(height) };
      setSize(previous => previous.width === next.width && previous.height === next.height ? previous : next);
    });
    if (canvas) resize.observe(canvas);
    const timer = setInterval(() => { if (active() && !document.hidden) setClock(Date.now()); }, 6_000);
    return () => { resize.disconnect(); clearInterval(timer); };
  });

  const lens = createMemo(() => view().lens);
  const query = createMemo(() => view().query);
  const filters = createMemo(() => view().filters);
  const focus = createMemo(() => view().focus);
  const event = createMemo(() => view().event);
  const bundle = createMemo(() => view().bundle);
  const inside = createMemo(() => view().inside);
  const operation = createMemo(() => view().operation);
  const solo = createMemo(() => view().solo);
  const allMarks = createMemo(() => { const data = snapshot(); return data ? marks(data) : []; });
  const rangeMarks = createMemo(() => {
    const target = relation();
    return allMarks().filter(r => r.at >= history() && r.at <= end() && (!target || r.fact[target.kind] === target.id));
  });
  const filtered = createMemo(() => rangeMarks().filter(r => accepts(r, query(), filters())));
  const trailEnd = createMemo(() => through(filtered(), start()));
  const activityEnd = createMemo(() => through(filtered(), start() + span()));
  const trail = createMemo(() => filtered().slice(0, trailEnd()));
  const activity = createMemo(() => filtered().slice(trailEnd(), activityEnd()));
  const visible = createMemo(() => solo() ? activity() : filtered().slice(0, activityEnd()));
  const trailFailures = createMemo(() => failures(trail()));
  const shownFailures = () => (solo() ? 0 : trailFailures()) + failures(activeRows());
  const reached = createMemo(() => through(activity(), start() + offset()));
  const activeRows = createMemo(() => activity().slice(0, reached()));
  const revealedAt = () => activeRows().at(-1)?.at ?? start();
  const groupCounts = (rows: readonly Mark[]) => {
    const counts = new Map<string, number>();
    for (const row of rows) {
      const name = key(row, lens());
      counts.set(name, (counts.get(name) ?? 0) + 1);
    }
    return counts;
  };
  const activeGroups = createMemo(() => groupCounts(activeRows()));
  const activityTotals = createMemo(() => groupCounts(activity()));
  const activityErrors = createMemo(() => groupCounts(activity().filter(row => row.outcome === 'error')));
  const reachedErrors = createMemo(() => groupCounts(activeRows().filter(row => row.outcome === 'error')));
  const groupFailures = (name: string, rows: readonly Mark[]) => solo() ? reachedErrors().get(name) ?? 0
    : failures(rows) - (activityErrors().get(name) ?? 0) + (reachedErrors().get(name) ?? 0);
  const atlasDepth = createMemo(() => view().depth);
  const colonies = createMemo(() => singletonBuckets(visible()));
  const suffixes = createMemo(() => uniqueSuffixes(visible()));
  const suffix = (r: Mark) => suffixes().get(r.run ?? '');
  const colonyByRun = createMemo(() => new Map(colonies().flatMap(([name, rows]) => rows.map(r => [r.run!, name] as const))));
  const chosen = createMemo(() => {
    const selection = bundle();
    const ids = selection && new Set(selection.ids);
    return visible().filter(r => ids ? ids.has(r.id) : matches(r, focus()));
  });
  const selectionRows = createMemo(() => {
    const name = operation();
    if (bundle()?.timeline) return chosen().toReversed();
    const rows = chosen().slice(0, through(chosen(), revealedAt())).toReversed();
    if (!name) return rows;
    const runCounts = Object.groupBy(visible(), r => r.run ?? '');
    const exceptions = visible().filter(r => r.tool === name && r.run && runCounts[r.run]?.length === 1 &&
      (r.outcome === 'error' || r.outcome === 'refused'));
    return [...exceptions, ...rows];
  });
  const selectionContext = createMemo(() => {
    if (!operation()) return undefined;
    const rows = selectionRows();
    const first = rows[0] && context(rows[0]);
    return first && rows.every(row => context(row) === first) ? first : undefined;
  });
  const selected = createMemo(() => visible().find(r => r.id === event()));
  const groups = createMemo(() => Object.entries(Object.groupBy(visible(), r => key(r, lens())))
    .flatMap(([name, rows]) => rows ? [{ name, rows }] : [])
    .sort((a, b) => Number(!!b.rows[0].run) - Number(!!a.rows[0].run) || refusals(b.rows) - refusals(a.rows) || failures(b.rows) - failures(a.rows) ||
      b.rows.length - a.rows.length || a.name.localeCompare(b.name, 'en', { numeric: true })));
  const railGroups = createMemo(() => {
    const rows = groups();
    if (lens() !== 'runs') return rows;
    const grouped = colonies().map(([name, rows]) => ({ name, rows })).sort((a, b) => b.rows.length - a.rows.length);
    const individual = rows.filter(g => !g.rows[0].run || !colonyByRun().has(g.rows[0].run));
    const exceptional = (g: typeof rows[number]) => failures(g.rows) + refusals(g.rows) > 0;
    return [...individual.filter(g => g.rows[0].run && exceptional(g)), ...grouped,
      ...individual.filter(g => !g.rows[0].run || !exceptional(g))];
  });
  const singleton = (rows: readonly Mark[]) => view().lens === 'runs' && rows.length === 1 && !!rows[0].run;
  const isColony = (name: string) => name.startsWith(colonyPrefix);
  const colonyName = (name: string) => name.slice(colonyPrefix.length);
  const selectedHeading = () => {
    if (view().bundle && !selected()) return view().operation ?? 'Observations';
    if (selected()) return action(selected()!);
    const focus = view().focus;
    if (focus) {
      const host = focus.lens === 'runs' && view().inside ? chosen().find(r => r.host)?.host : undefined;
      return [host, focus.key].filter(Boolean).join(' · ');
    }
    if (view().lens === 'runs' && !relation())
      return 'Groups · ' + formatCount(railGroups().length);
    return (relation() ? relationName() : lensLabels[view().lens]) + ' · ' + groups().filter(g => view().lens !== 'runs' || g.rows[0].run).length;
  };
  const empty = () => feed.error ? 'Atlas unavailable' : snapshot() ? 'No records in this window' : 'Reading Atlas…';
  const relationName = () => relation()?.kind === 'pipelineStepId' ? 'Pipeline step' : 'Pipeline run';
  const camera = createMemo((previous?: Camera): Camera => {
    const { z, cx, cy } = view();
    const next = { z, cx, cy };
    return previous && sameCamera(previous, next) ? previous : next;
  });
  const art = createMemo(() => {
    if (size().width < 20 || size().height < 20) return '';
    const { z, cx, cy } = inside() ? camera() : paintCamera();
    return map.paint({
      ...size(), start: solo() ? start() : history(), from: 0, span: solo() ? span() : Math.max(1, end() - history()), lens: lens(),
      marks: visible(), focus: focus(), inside: inside(), event: event(),
      highlight: operation() ? new Set(chosen().map(r => r.id)) : undefined,
      operationMembers: operation() ? new Set(selectionRows().map(r => r.id)) : undefined,
      suffixes: suffixes(),
      z, cx, cy, depth: atlasDepth(), empty: empty(),
      // A restored document may be shown while the live read is pending. Its
      // layout must not seed the authoritative window or another project.
      layoutKey: JSON.stringify([scope(), relation(), query(), filters()]),
      provisional: feed.restored,
      remember: !relation() && lens() === 'runs' && !query() && !filters().length
        && solo() === false,
    });
  });

  const drawActivity = (rows: readonly Mark[]) => {
    const target = activityLayer;
    if (!target) return;
    const { width, height } = untrack(size);
    const pixelRatio = devicePixelRatio;
    const pixelsWide = Math.round(width * pixelRatio), pixelsTall = Math.round(height * pixelRatio);
    if (target.width !== pixelsWide || target.height !== pixelsTall) {
      target.width = pixelsWide;
      target.height = pixelsTall;
    }
    const context = target.getContext('2d');
    if (!context) return;
    context.setTransform(pixelRatio, 0, 0, pixelRatio, 0, 0);
    context.clearRect(0, 0, width, height);
    if (untrack(atlasDepth) === 'groups' || !rows.length) return;
    const activityColor = getComputedStyle(target).color;
    const failureControl = root?.querySelector('.atlas-failure');
    const failureColor = failureControl ? getComputedStyle(failureControl).color : activityColor;
    const selectedFocus = untrack(focus);
    for (const row of rows) {
      if (selectedFocus && !matches(row, selectedFocus)) continue;
      const point = map.point(row.id);
      if (!point) continue;
      const [x, y] = point;
      const failed = row.outcome === 'error' || row.outcome === 'refused';
      context.fillStyle = failed ? failureColor : activityColor;
      context.beginPath();
      if (failed) {
        context.moveTo(x, y - 3); context.lineTo(x + 3, y);
        context.lineTo(x, y + 3); context.lineTo(x - 3, y);
      } else context.arc(x, y, 2, 0, Math.PI * 2);
      context.fill();
    }
  };
  createEffect(activeRows, drawActivity);

  // Replacing the SVG after an update must keep keyboard focus on the same group.
  createEffect(art, svg => {
    if (!canvas || !graphics) return;
    const focus = document.activeElement;
    const command = focus && canvas.contains(focus) ? focus.getAttribute('data-do') : undefined;
    graphics.innerHTML = svg;
    drawActivity(untrack(activeRows));
    fitCaptions(canvas);
    projectCamera();
    if (command) {
      const next = canvas.querySelector<SVGElement>('[data-do="' + CSS.escape(command) + '"]');
      (next ?? canvas).focus({ preventScroll: true });
    }
  });
  const routeScroll = () => root?.closest<HTMLElement>('.work-route');
  let workFocus: Element | undefined;
  const activeOpener = () => {
    const element = document.activeElement;
    return element?.closest('.atlas-explore') ? workFocus : element ?? undefined;
  };
  const remember = (opener = activeOpener()): Entry => ({
    view: wheel ? { ...view(), ...wheel.camera } : view(), offset: offset(), direction: direction(), scroll: panel()?.scrollTop ?? 0, routeScroll: routeScroll()?.scrollTop ?? 0, opener,
    returnKey: opener?.getAttribute('data-return-key') ?? undefined,
  });
  const record = (entry: Entry) => {
    entered = true;
    setBack(stack => [...stack.slice(-79), entry]);
    setForward([]);
  };
  const flushWheel = () => {
    cancelAnimationFrame(wheelFrame);
    wheelFrame = 0;
    if (wheel) patch(sameCamera(wheel.camera, wheel.start.view) ? { z: wheel.start.view.z, cx: wheel.start.view.cx, cy: wheel.start.view.cy } : wheel.camera);
  };
  const finishWheel = () => {
    clearTimeout(wheelEnd);
    if (!wheel) return;
    flushWheel();
    const { start, camera } = wheel;
    wheel = undefined;
    setWheelActive(false);
    const changed = !sameCamera(start.view, camera);
    if (changed) record(start);
    setPaintCamera(changed ? camera : start.view);
    return changed ? start : undefined;
  };
  const push = (opener = activeOpener()) => {
    const entry = remember(opener);
    finishWheel();
    record(entry);
  };
  const restore = (later = false) => {
    const current = remember();
    const wheelEdit = finishWheel();
    if (later && wheelEdit) return;
    const [stack, setStack, setOther] = later ? [forward, setForward, setBack] : [back, setBack, setForward];
    const previous = wheelEdit ?? stack().at(-1);
    if (!previous) return;
    setOther(entries => [...entries.slice(-79), current]);
    setStack(entries => entries.slice(0, -1));
    clearTimeout(cameraEnd);
    setPaintCamera(previous.view);
    setView(previous.view);
    setOffset(previous.offset);
    setDirection(previous.direction);
    setDraft(previous.view.query);
    requestAnimationFrame(() => {
      if (view() !== previous.view || !root?.isConnected) return;
      const list = panel();
      if (list) list.scrollTop = previous.scroll;
      const scrollport = routeScroll();
      if (scrollport) scrollport.scrollTop = previous.routeScroll;
      if (previous.opener instanceof HTMLElement && previous.opener.isConnected) previous.opener.focus({ preventScroll: true });
      else if (previous.returnKey) {
        (root?.querySelector<HTMLElement>('[data-return-key="' + CSS.escape(previous.returnKey) + '"]') ?? canvas)?.focus({ preventScroll: true });
      }
      else if (previous.opener instanceof SVGElement) {
        const command = previous.opener.getAttribute('data-do') ?? '';
        (canvas?.querySelector<SVGElement>('[data-do="' + CSS.escape(command) + '"]') ?? canvas)?.focus({ preventScroll: true });
      } else if (previous.view.panel) (panel()?.querySelector<HTMLElement>('button') ?? canvas)?.focus({ preventScroll: true });
      else canvas?.focus({ preventScroll: true });
    });
  };
  const closeSearch = () => {
    setSearch(false);
    setHeld(null);
    setField(undefined);
    setDraft(view().query);
    setActiveChoice(-1);
  };
  const openSearch = () => {
    if (showSearch()) return;
    setHeld(projection());
    setSearch(true);
  };
  const setQuery = () => {
    if (view().query === draft()) { closeSearch(); return; }
    push();
    patch({ query: draft(), focus: undefined, event: undefined, inside: false, bundle: undefined, operation: undefined });
    closeSearch();
  };

  const choiceGroups = createMemo<{ heading?: string; grid?: boolean; items: Choice[] }[]>(() => {
    const f = field();
    if (f) return [{ items: popular(f, 60) }];
    const facet = (k: ConditionField): Choice => ({
      id: k,
      label: fields[k],
      count: new Set(rangeMarks().map(r => value(r, k)).filter(Boolean)).size,
      select: () => { setField(k); setDraft(''); setActiveChoice(-1); },
    });
    const available = fieldKeys.filter(k => !['tool', 'outcome', 'layer', 'actor', 'app', 'run', 'task', 'host', 'conversation'].includes(k));
    return [
      { heading: 'Frequent', items: popular('tool', 4) },
      { heading: 'What', grid: true, items: (['tool', 'outcome', 'layer'] as const).map(facet) },
      { heading: 'Who', grid: true, items: (['actor', 'app', 'run'] as const).map(facet) },
      { heading: 'Where', grid: true, items: (['task', 'host', 'conversation', ...available] as const).map(facet).filter(row => row.count) },
    ];
  });
  const choices = createMemo(() => choiceGroups().flatMap(g => g.items));
  function popular(f: ConditionField, max: number) {
    const counts = new Map<string, number>();
    for (const r of rangeMarks()) {
      if (!accepts(r, '', view().filters.filter(t => t.field !== f))) continue;
      const label = value(r, f);
      if (label && label.toLowerCase().includes(draft().toLowerCase())) counts.set(label, (counts.get(label) ?? 0) + 1);
    }
    return [...counts].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0])).slice(0, max).map(([label, count]) => ({
      id: f + ':' + label,
      label,
      count,
      select: () => selectCondition(f, label),
    }));
  }
  function selectCondition(f: ConditionField, label: string, exclude = false) {
    push();
    patch({ filters: [...view().filters.filter(t => t.field !== f), { field: f, value: label, exclude }],
      query: '', focus: undefined, event: undefined, inside: false, bundle: undefined, operation: undefined });
    closeSearch();
  }
  const toggleCondition = (c: Condition) => {
    push();
    patch({ filters: view().filters.map(t => t === c ? { ...c, exclude: !c.exclude } : t) });
  };
  const removeCondition = (c: Condition) => {
    push();
    patch({ filters: view().filters.filter(t => t !== c) });
  };
  const drawerButton = () => root?.querySelector<HTMLElement>('.atlas-map-controls .atlas-drawer');
  const closeObservations = () => {
    patch({ panel: false });
    drawerButton()?.focus({ preventScroll: true });
  };
  const escape = () => {
    if (showSearch()) closeSearch();
    else if (showViews()) setShowViews(false);
    else if (view().panel && drawerButton()?.getClientRects().length) closeObservations();
    else restore();
  };
  const onSearchKey = (event: KeyboardEvent) => {
    if (event.isComposing) return false;
    if (event.key === 'Escape') {
      event.preventDefault();
      escape();
      return true;
    }
    if (event.key === 'Backspace' && !draft() && view().filters.length && !field()) {
      removeCondition(view().filters.at(-1)!);
      return true;
    }
    if (event.key === 'Enter') {
      event.preventDefault();
      const current = choices()[activeChoice()];
      if (showSearch() && current) current.select();
      else if (showSearch() && field() && choices()[0]) choices()[0].select();
      else setQuery();
      return true;
    }
    if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') return false;
    event.preventDefault();
    openSearch();
    const count = choices().length;
    if (count) {
      const delta = event.key === 'ArrowDown' ? 1 : -1;
      const current = activeChoice();
      setActiveChoice(current < 0 ? delta === 1 ? 0 : count - 1 : (current + delta + count) % count);
      requestAnimationFrame(() => root?.querySelector('#atlas-option-' + activeChoice())?.scrollIntoView({ block: 'nearest' }));
    }
    return true;
  };

  const changeLens = (lens: Lens) => {
    if (view().lens === lens) return;
    push();
    patch({ lens, focus: undefined, event: undefined, inside: false, bundle: undefined, operation: undefined });
  };
  const group = (name: string, lens = view().lens, inside = true, opener?: Element) => {
    if (lens === 'runs' && isColony(name)) {
      const rows = colonies().find(([id]) => id === name)?.[1];
      if (!rows) return;
      push(opener);
      patch({ focus: undefined, event: undefined, inside: false, panel: true, operation: colonyName(name), bundle: { ids: rows.map(r => r.id) } });
      requestAnimationFrame(() => {
        panel()?.scrollTo(0, 0);
        panel()?.querySelector<HTMLElement>('button.atlas-item')?.focus({ preventScroll: true });
      });
      return;
    }
    if (view().focus?.lens === lens && view().focus?.key === name && view().inside === inside &&
        view().panel && !view().event && !view().bundle) return;
    push(opener);
    patch({ operation: undefined, focus: { lens, key: name }, inside, event: undefined, bundle: undefined, panel: true });
    panel()?.scrollTo(0, 0);
  };
  const pick = (id: string, opener?: Element, showPanel = true) => {
    const r = visible().find(m => m.id === id);
    if (!r || (view().event === id && (view().panel || !showPanel))) return;
    push(opener);
    selectMark(r, showPanel);
  };
  const selectMark = (mark: Mark, showPanel: boolean) =>
    patch({ event: mark.id, operation: undefined, bundle: undefined, panel: showPanel || view().panel, focus: { lens: view().lens,
      key: key(mark, view().lens) }, inside: true });
  const openBundle = (ids: readonly string[], position?: number) => {
    const mark = ids.length === 1 ? visible().find(row => row.id === ids[0]) : undefined;
    push();
    if (position !== undefined) seek(position);
    if (mark) { selectMark(mark, true); return; }
    patch({ bundle: { ids, timeline: position === undefined ? undefined : true }, operation: undefined,
      event: undefined, panel: true, inside: false });
    panel()?.scrollTo(0, 0);
  };
  const command = (target: Element, pointer?: MouseEvent) => {
    let dot = target.closest('[data-i]')?.getAttribute('data-i');
    if (!dot && pointer && pointer.detail > 0 && target.localName !== 'text' && graphics) {
      const bounds = graphics.getBoundingClientRect();
      if (bounds.width && bounds.height) dot = map.picked((pointer.clientX - bounds.left) * size().width / bounds.width,
        (pointer.clientY - bounds.top) * size().height / bounds.height);
    }
    if (dot) { pick(dot, undefined, false); return; }
    const cmd = target.closest('[data-do]')?.getAttribute('data-do');
    if (cmd?.startsWith('group:')) group(cmd.slice(6), view().lens, true, target.closest('[data-do]') ?? undefined);
    else if (cmd?.startsWith('follow:task:')) group(cmd.slice(12), 'task', false, target.closest('[data-do]') ?? undefined);
    else if (cmd === 'surface' && (view().inside || view().event)) {
      push(target.closest('[data-do]') ?? undefined);
      patch({ inside: false, event: undefined });
    }
  };
  const cameraAt = (current: Pick<View, 'z' | 'cx' | 'cy'>, by: number, x = .5, y = .5) => {
    if (by === 0) return { z: 1, cx: .5, cy: .5 };
    const z = clamp(current.z * by, 1, 8), edge = .5 / z;
    return {
      z,
      cx: clamp(current.cx + (x - .5) * (1 / current.z - 1 / z), edge, 1 - edge),
      cy: clamp(current.cy + (y - .5) * (1 / current.z - 1 / z), edge, 1 - edge),
    };
  };
  // Reuse the overview drawing while the camera moves. A drilldown has
  // separate camera rules for the open cell and its neighbours, so draw it directly.
  function projectCamera() {
    if (!graphics || !activityLayer) return;
    if (inside()) {
      graphics.style.transform = '';
      activityLayer.style.transform = '';
      return;
    }
    const camera = view(), painted = paintCamera();
    const zoom = camera.z / painted.z;
    const x = (painted.cx - camera.cx) * size().width * camera.z;
    const y = (painted.cy - camera.cy) * size().height * camera.z;
    const transform = sameCamera(camera, painted) ? '' : 'translate(' + x + 'px,' + y + 'px) scale(' + zoom + ')';
    graphics.style.transform = transform;
    activityLayer.style.transform = transform;
  }
  createEffect(camera, () => projectCamera());
  const moveCamera = (next: Camera) => {
    patch(next);
    clearTimeout(cameraEnd);
    cameraEnd = setTimeout(() => setPaintCamera(untrack(camera)), 160);
  };
  const zoom = (by: number) => {
    const current = wheel?.camera ?? view();
    const next = cameraAt(current, by);
    if (sameCamera(current, next)) return;
    push();
    moveCamera(next);
  };
  onSettled(() => {
    const target = canvas;
    if (!target) return;
    const onWheel = (event: WheelEvent) => {
      if (event.ctrlKey || event.metaKey || event.altKey || event.shiftKey ||
          Math.abs(event.deltaX) > Math.abs(event.deltaY) || !event.deltaY) return;
      if (!event.cancelable) return;
      const bounds = target.getBoundingClientRect();
      if (!bounds.width || !bounds.height) return;
      const delta = event.deltaY * (event.deltaMode === 1 ? 16 : event.deltaMode === 2 ? bounds.height : 1);
      const current = wheel?.camera ?? view();
      const next = cameraAt(current, Math.exp(-delta / 300),
        (event.clientX - bounds.left) / bounds.width, (event.clientY - bounds.top) / bounds.height);
      if (sameCamera(current, next) && !wheel) return;
      event.preventDefault();
      wheel = { start: wheel?.start ?? remember(), camera: next };
      setWheelActive(true);
      clearTimeout(cameraEnd);
      if (!wheelFrame) wheelFrame = requestAnimationFrame(flushWheel);
      clearTimeout(wheelEnd);
      // ponytail: use event silence to delimit the wheel sequence; use native gesture phases if Chromium exposes them.
      wheelEnd = setTimeout(finishWheel, 160);
    };
    target.addEventListener('wheel', onWheel, { passive: false });
    return () => {
      target.removeEventListener('wheel', onWheel);
      cancelAnimationFrame(wheelFrame);
      clearTimeout(wheelEnd);
      clearTimeout(cameraEnd);
    };
  });
  let rangeEntry: Entry | undefined;
  let rangeAnchor: { start: number; history: number; end: number } | undefined;
  let rangePreview: ReturnType<typeof adjustWindow> | undefined;
  const beginRange = () => {
    rangeEntry = remember();
    finishWheel();
    rangePreview = undefined;
    rangeAnchor = { start: start(), history: history(), end: end() };
    patch({ playing: false });
  };
  const adjustRange = (handle: RangeHandle, delta: number) => {
    if (!rangeEntry || !rangeAnchor) return;
    const original = rangeEntry.view;
    const next = adjustWindow({ ...rangeAnchor, floor: rangeAnchor.end - dayMs, span: original.span, offset: rangeEntry.offset }, handle, delta);
    rangePreview = next;
    patch({ historyStart: next.history, historyEnd: rangeAnchor.end, fixedStart: next.start, span: next.span, playing: false });
    setOffset(next.offset);
  };
  const finishRange = () => {
    const before = rangeEntry, origin = rangeAnchor, next = rangePreview;
    rangeEntry = undefined;
    rangeAnchor = undefined;
    rangePreview = undefined;
    if (!before || !origin) return;
    // The final keyboard edit and its commit can run inside the same DOM event.
    if (!next || next.start === origin.start && next.span === before.view.span && next.history === origin.history) {
      setView(before.view);
      setOffset(before.offset);
      return;
    }
    record(before);
    changed();
  };
  const seek = (next: number) => {
    patch({ playing: false });
    setOffset(clamp(next, 0, span()));
    changed();
  };
  const latest = () => {
    push();
    const next = scopedReply(retained());
    if (!historyEnd() && next) setProjection(retained());
    patch({ historyStart: undefined, historyEnd: undefined, fixedStart: undefined, span: activityMs });
    setOffset(activityMs);
    setDirection(-1);
    changed();
  };
  const play = () => {
    if (!view().playing && view().mode === 'once' && (direction() > 0 ? offset() >= span() : offset() <= 0))
      setOffset(direction() > 0 ? 0 : span());
    patch({ playing: !view().playing });
    changed();
  };
  const selectView = (name: string) => {
    const selected = viewList.list.find(item => item.name === name);
    if (!selected?.view.extra?.settings) return;
    push();
    const next = restoreResume(selected.view.extra.settings, reduced);
    setView({ ...next.view, preset: name, panel: view().panel });
    setOffset(next.offset);
    setDirection(next.direction);
    setPaintCamera(next.view);
    setDraft(next.view.query);
    setShowViews(false);
    root?.querySelector<HTMLElement>('.atlas-views-trigger')?.focus({ preventScroll: true });
  };
  const saveNamed = (name: string) => {
    if (Object.hasOwn(presets, name)) return;
    viewList.save({ name, view: { view: 'atlas', extra: { settings: namedValue(view(), offset(), direction()) } } as SavedViewShape });
    patch({ preset: name });
    changed();
  };
  const cleanView = createMemo(() => {
    const selected = viewList.list.find(item => item.name === view().preset);
    const raw = selected?.view.extra?.settings;
    if (!raw) return null;
    const saved = restoreResume(raw, reduced);
    const position = view().playing ? saved.offset : offset();
    return raw === namedValue(view(), position, direction()) ? selected.name : null;
  });
  const viewsLabel = () => {
    const current = view().preset;
    if (!current) return 'Views';
    if (!cleanView()) return current + ' · Modified';
    return Object.hasOwn(presets, current) ? 'Views' : current;
  };
  const viewSummary = (state: View, name?: string) => {
    const group = lensLabels[state.lens];
    const last = state.historyEnd ?? end();
    const fragment = state.fixedStart ?? last - state.span;
    const trail = state.solo ? 'Solo' : duration(Math.max(0, fragment - (state.historyStart ?? last - dayMs)));
    return [
      name === group ? '' : group,
      ...state.filters.map(c => (c.exclude ? 'Exclude ' : '') + c.value),
      state.query,
      trail + ' + ' + duration(state.span),
      name || state.historyEnd !== undefined ? utc(fragment) : '',
      Math.round(state.z * 100) + '%',
    ].filter(Boolean).join(' · ');
  };
  const freshness = () => {
    const reply = snapshot();
    if (feed.error || feed.state === 'offline' || feed.state === 'signed-out') return 'Freshness unknown';
    if (feedState.value !== 'live') return reply ? 'Freshness unknown' : 'Loading…';
    if (feed.awaitingReply || feed.state === 'updating' || !reply) return 'Loading…';
    if (historyEnd()) return 'History';
    if (feed.stale || feed.restored || !reply.sources.some(s => s.state !== 'unavailable') ||
        clock() - reply.at > 60_000) return 'Freshness unknown';
    return 'Live';
  };
  const sourceCondition = (name: Source) => {
    const current = view().filters.find(f => f.field === 'layer' && f.value === sources[name]);
    if (current) removeCondition(current);
    else selectCondition('layer', sources[name]);
  };

  function eventMeta(r: Mark) {
    return [r.actor, r.host, r.task, r.read ? 'Read' : undefined,
      r.outcome === 'observed' ? undefined : outcomes[r.outcome]?.name].filter(Boolean).join(' · ');
  }

  const relatedGroups = createMemo(() => {
    const focus = view().focus;
    if (!focus || view().inside || focus.lens === view().lens || selected()) return [];
    const lens = view().lens;
    const totals = Object.groupBy(visible(), r => key(r, lens));
    return Object.entries(Object.groupBy(chosen(), r => key(r, lens)))
      .sort(([a], [b]) => (totals[b]?.length ?? 0) - (totals[a]?.length ?? 0))
      .map(([name, events]) => ({ name, count: events?.length ?? 0 }));
  });
  const details = createMemo(() => {
    const r = selected();
    if (!r) return [];
    const axes = [
      ['task', r.task], ['runs', r.run], ['actor', r.actor], ['host', r.host], ['app', r.app],
    ] as const;
    return axes.flatMap(([axis, label]) => label ? [{
      axis, label,
      here: chosen().filter(row => key(row, axis) === label).length,
      all: visible().filter(row => key(row, axis) === label).length,
    }] : []);
  });
  type GroupRow = ReturnType<typeof railGroups>[number];
  type RelatedRow = ReturnType<typeof relatedGroups>[number];
  const panelRows = createMemo((): { id: string; group?: GroupRow; event?: Mark; related?: RelatedRow }[] =>
    view().focus || view().event || view().bundle
      ? [...relatedGroups().map(related => ({ id: 'related:' + related.name, related })),
        ...selectionRows().map(event => ({ id: 'event:' + event.id, event }))]
      : railGroups().map(group => ({ id: 'group:' + group.name, group })));
  const renderGroupRow = (g: GroupRow) => <Button cls="atlas-item" kind="quiet" label={g.name} name={isColony(g.name) ? colonyName(g.name) + ' · ' + g.rows.length + ' successful reads' : undefined} returnKey={'atlas-group:' + g.name} onClick={e => group(g.name, view().lens, true, e.currentTarget as Element)}>
    <i data-family="" data-outcome={singleton(g.rows) ? g.rows[0].outcome : undefined} class={failures(g.rows) ? 'atlas-failed' : undefined}
      style={{ '--atlas-family-tone': map.tone(g.rows.find(r => r.outcome !== 'error') ?? g.rows[0]) }} aria-hidden="true" /><span>
      <b>{isColony(g.name) ? colonyName(g.name) : singleton(g.rows) ? rowOperation(g.rows[0])
        : [view().lens === 'runs' ? g.rows.find(r => r.run && r.host)?.host : undefined, g.name].filter(Boolean).join(' · ')}</b>
      <small>{isColony(g.name) ? (g.rows.every(r => r.read === true) ? 'Reads' : g.rows.every(r => r.read === false) ? 'Changes' : '')
        : singleton(g.rows) ? [context(g.rows[0]), accessKind(g.rows[0]), suffix(g.rows[0])].filter(Boolean).join(' · ')
        : [view().lens === 'runs' ? g.rows.find(r => r.task)?.task : undefined, g.rows.some(r => r.layer === 'Tools') ? g.rows.filter(r => r.layer === 'Tools').length + ' tools' : '',
        refusals(g.rows) ? refusals(g.rows) + ' refused' : '', groupFailures(g.name, g.rows) ? groupFailures(g.name, g.rows) + ' failed' : ''].filter(Boolean).join(' · ')}</small>
    </span><time data-observations={g.rows.length}>{isColony(g.name) ? '×' : ''}{formatCount(!solo() && !isColony(g.name) ? g.rows.length - (activityTotals().get(g.name) ?? 0) : g.rows.length)}</time>
    <small class="atlas-activity-label">{formatCount(activeGroups().get(g.name) ?? 0)}</small>
  </Button>;
  const renderEventRow = (r: Mark) => <Button cls="atlas-item" kind="quiet" label={action(r)} name={view().operation ? [rowOperation(r), context(r), suffix(r), utc(r.at)].filter(Boolean).join(' · ') : undefined} pressed={view().event === r.id} returnKey={'atlas-event:' + r.id} onClick={e => pick(r.id, e.currentTarget as Element)}>
    <i data-family="" data-outcome={r.outcome} style={{ '--atlas-family-tone': map.tone(r) }} aria-hidden="true" /><span><b>{view().operation ? [consequence(r), suffix(r)].filter(Boolean).join(' · ') : action(r)}</b>
      <Show when={!view().operation || (!selectionContext() && context(r))}>
        <small>{view().operation ? context(r) : eventMeta(r)}</small>
      </Show></span>
    <time datetime={new Date(r.at).toISOString()}>{utc(r.at)}</time>
  </Button>;
  const renderRelatedRow = (entry: RelatedRow) => <Button cls="atlas-item" label={entry.name} kind="quiet" onClick={() => {
    openBundle(chosen().filter(r => key(r, view().lens) === entry.name).map(r => r.id));
  }}>
    <i aria-hidden="true" /><span><b>{entry.name}</b><small>Within selection</small></span><time>{entry.count}</time>
  </Button>;
  return <section class="atlas" aria-label="Atlas" ref={el => { root = el; }} onFocusIn={e => {
    if (e.target instanceof Element && !e.target.closest('.atlas-explore')) workFocus = e.target;
  }} onKeyDown={e => {
    if (e.defaultPrevented || e.isComposing) return;
    if (e.key === '/' && !(e.target instanceof HTMLInputElement)) {
      e.preventDefault();
      root?.querySelector<HTMLInputElement>('input[type="search"]')?.focus();
      openSearch();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      escape();
    }
  }}>
    <div class="atlas-top">
      <div class="atlas-explore" role="group" aria-label="Exploration history">
        <Button label={viewsLabel()} icon="layers-2" cls="atlas-views-trigger" kind="quiet"
          name={viewsLabel() === 'Views' ? 'Atlas views' : viewsLabel()}
          expanded={showViews()} onClick={() => { closeSearch(); setShowViews(!showViews()); }}>
          <span class="atlas-views-label">{viewsLabel()}</span>
        </Button>
        <Show when={showViews()}>
          <div class="atlas-view-menu" role="group" aria-label="Atlas views">
            <div class="atlas-view-current">
              <small>{view().preset && !cleanView() ? 'Modified view' : 'Current view'}</small>
              <span>{viewSummary(view())}</span>
            </div>
            <Presets system={Object.keys(presets)} presets={viewList.list.filter(item => !item.system).map(item => item.name)}
              detail={name => viewSummary(restoreResume(viewList.list.find(item => item.name === name)?.view.extra?.settings, reduced).view, name)}
              saveLabel="Save current view"
              active={cleanView()} onPick={selectView} onSave={saveNamed} onUnpin={name => {
                viewList.remove(name);
                if (view().preset === name) { patch({ preset: null }); changed(); }
              }} />
            <div class="atlas-source-status" role="group" aria-label="Observation sources">
              <span role="status" data-state={freshness()}>{freshness()}</span>
              <For each={sourceKeys}>{source => {
                const read = () => snapshot()?.sources.find(s => s.source === source);
                return <Button label={sources[source] + ' ' + (read()?.count ?? '—') + (read()?.state === 'partial' ? '+' : '')}
                  name={sources[source] + (!read() ? ' unknown' : read()?.state === 'unavailable' ? ' unavailable' : read()?.state === 'partial' ? ' partial' : '')}
                  pressed={filters().some(f => f.field === 'layer' && f.value === sources[source])}
                  kind="quiet" onClick={() => sourceCondition(source)} />;
              }}</For>
            </div>
          </div>
        </Show>
        <Button label="Back in exploration" icon="arrow-left" iconOnly kind="quiet"
          disabledReason={!back().length && !wheelActive() ? 'No previous view' : undefined} onClick={() => restore()} />
        <Button label="Forward in exploration" icon="arrow-right" iconOnly kind="quiet"
          disabledReason={!forward().length ? 'No next view' : undefined} onClick={() => restore(true)} />
      </div>
      <div class="atlas-finder" onFocusOut={e => {
        if (!(e.relatedTarget instanceof Node) || !e.currentTarget.contains(e.relatedTarget)) closeSearch();
      }}>
        <For each={view().filters}>{c => <div class="atlas-condition">
          <Button label={(c.exclude ? 'Exclude ' : '') + fields[c.field] + ' · ' + c.value} kind="quiet" onClick={() => toggleCondition(c)} />
          <Button label={'Remove ' + c.value} icon="x" iconOnly kind="quiet" onClick={() => removeCondition(c)} />
        </div>}</For>
        <SearchBox always label="Search events" value={draft()} onSearchFocus={openSearch} onSearchKey={onSearchKey}
          onInput={v => {
            openSearch();
            if (!field()) {
              if (v !== view().query && (!view().query || forward().length)) push();
              patch({ query: v, focus: undefined, event: undefined, inside: false, bundle: undefined, operation: undefined });
            }
            setDraft(v);
            setActiveChoice(-1);
          }}
          suggestions={{ id: searchId, open: showSearch(), activeId: activeChoice() < 0 ? undefined : 'atlas-option-' + activeChoice() }} />
        <Button cls={JSON.stringify(namedView(view())) === JSON.stringify(namedView(overview)) ? 'atlas-hidden' : undefined} label={glossary.resetHistory.label} icon="rotate-ccw" iconOnly kind="quiet" onClick={() => {
          push(); patch({ ...namedView(overview), focus: undefined, event: undefined, inside: false, bundle: undefined, operation: undefined, preset: overview.preset }); setPaintCamera(overview); setDraft(''); closeSearch();
        }} />
        <Show when={showSearch()}>
          <div id={searchId} class="atlas-suggestions" role="grid" aria-label="Event search">
            <Show when={field()}>{f => <Button label={fields[f()]} kind="quiet" icon="arrow-left" onClick={() => { setField(undefined); setDraft(''); }} />}</Show>
            <For each={choiceGroups()}>{g => <div role="rowgroup">
              <Show when={g.heading}><small class="atlas-choice-heading">{g.heading}</small></Show>
              <div class={g.grid ? 'atlas-choice-grid' : undefined}>
                <For each={g.items}>{choice => {
                  const i = () => choices().indexOf(choice);
                  return <div role="row" class={activeChoice() === i() ? 'active' : undefined}>
                    <div role="gridcell" id={'atlas-option-' + i()}>
                      <Button label={choice.label} kind="quiet" pressed={choice.pressed} onClick={() => {
                        root?.querySelector<HTMLInputElement>('input[type="search"]')?.focus({ preventScroll: true });
                        choice.select();
                      }}><span>{choice.label}</span><Show when={choice.count !== undefined}><small>{formatCount(choice.count!)}</small></Show></Button>
                    </div>
                  </div>;
                }}</For>
              </div>
            </div>}</For>
          </div>
        </Show>
      </div>
    </div>
    <div class="atlas-map-controls" role="group" aria-label="Map view">
          <span class="atlas-control-caption">Group by</span>
          <PickMenu label="Group by" icon="layers-2" value={lens()} options={perspectives} onChange={value => changeLens(value as Lens)} />
          <span class="atlas-depth-picker"><PickMenu label="Map depth" icon="layers-2" value={atlasDepth()} options={[[ 'all', 'All marks' ], [ 'groups', 'Groups' ]]}
            onChange={value => { push(); patch({ depth: value as View['depth'] }); }} /></span>
          <Button label="Zoom out" icon="minus" iconOnly kind="quiet" disabledReason={view().z <= 1 ? "Map is fitted" : undefined} onClick={() => zoom(2 / 3)} />
          <Button label={Math.round(view().z * 100) + '%'} name="Fit map" tip="Fit map" cls="atlas-magnification" kind="quiet" disabledReason={view().z <= 1 ? 'Map is fitted' : undefined} onClick={() => zoom(0)} />
          <Button label="Zoom in" icon="plus" iconOnly kind="quiet" disabledReason={view().z >= 8 ? "Maximum map zoom" : undefined} onClick={() => zoom(1.5)} />
          <Button cls="atlas-drawer" label="Observations" icon="list" iconOnly kind="quiet" expanded={view().panel}
            onClick={() => {
              if (view().panel) { closeObservations(); changed(); return; }
              push();
              patch({ panel: true });
              requestAnimationFrame(() => panel()?.querySelector<HTMLElement>('button')?.focus());
            }} />
          <span class="atlas-map-counts">
            <Show when={snapshot()} fallback={<span role="status">{freshness()}</span>}>
              <span>Trail <b>{formatCount(solo() ? 0 : trail().length)}</b></span>
              <span>Activity <b>{formatCount(reached())}/{formatCount(activity().length)}</b></span>
              <Button label={'Failed ' + formatCount(shownFailures())} cls="atlas-failure" kind="quiet"
                pressed={filters().some(f => f.field === 'outcome' && f.value === 'Failed')} onClick={() => {
                  const current = filters().find(f => f.field === 'outcome' && f.value === 'Failed');
                  if (current) removeCondition(current); else selectCondition('outcome', 'Failed');
                }} />
            </Show>
            <Show when={feed.error || snapshot()?.sources.some(source => source.state !== 'complete')}>
              <span class="atlas-source-warning" role="status">{feed.error || snapshot()?.sources.every(source => source.state === 'unavailable') ? 'Sources unavailable' : 'Partial source data'}</span>
            </Show>
          </span>
    </div>
    <div class={['atlas-workspace', { 'atlas-open': view().panel }]}>
      <div class="atlas-world">
        <div class="atlas-map" aria-label="Event map" tabindex={0} data-zoomed={view().z > 1} ref={el => { canvas = el; }}
          onClick={e => {
            if (!gesture?.moved && e.target instanceof Element) command(e.target, e);
            gesture = undefined;
          }}
          onKeyDown={e => {
            if (e.isComposing) return;
            if (!e.ctrlKey && !e.metaKey && !e.altKey && ['+', '=', '-', '0'].includes(e.key)) {
              e.preventDefault();
              zoom(e.key === '0' ? 0 : e.key === '-' ? 2 / 3 : 1.5);
            }
            if (e.target instanceof Element && e.target.closest('[data-do]') && (e.key === 'Enter' || e.key === ' ')) {
              e.preventDefault(); if (e.key === 'Enter') command(e.target);
            }
          }}
          onKeyUp={e => {
            if (e.isComposing) return;
            if (e.target instanceof Element && e.target.closest('[data-do]') && e.key === ' ') {
              e.preventDefault(); command(e.target);
            }
          }}
          onPointerDown={e => {
            if (!e.isPrimary || e.button !== 0) return;
            finishWheel();
            gesture = { x: e.clientX, y: e.clientY, cx: view().cx, cy: view().cy, moved: false };
          }}
          onPointerMove={e => {
            if (!gesture || !e.buttons || view().z <= 1 || !e.isPrimary) return;
            const dx = e.clientX - gesture.x, dy = e.clientY - gesture.y;
            if (!gesture.moved && Math.hypot(dx, dy) < 5) return;
            if (!gesture.moved) {
              gesture.moved = true;
              push();
              e.currentTarget.setPointerCapture(e.pointerId);
            }
            const z = view().z, edge = .5 / z;
            moveCamera({ z, cx: clamp(gesture.cx - dx / (size().width * z), edge, 1 - edge),
              cy: clamp(gesture.cy - dy / (size().height * z), edge, 1 - edge) });
          }}
          onPointerCancel={() => { gesture = undefined; }}>
          <div class="atlas-map-graphics" ref={el => { graphics = el; }} />
          <canvas class="atlas-map-activity" aria-hidden="true" ref={el => { activityLayer = el; }} />
        </div>
      </div>
      <aside class="atlas-detail" aria-label="Observations">
        <div class="atlas-heading">
          <div class="atlas-heading-line">
            <h2>{selectedHeading()}</h2>
            <Show when={!view().focus && !view().event}><small>Trail · <span class="atlas-activity-label">Activity</span></small></Show>
            <Button cls="atlas-drawer" label="Close observations" icon="x" iconOnly kind="quiet" onClick={closeObservations} />
          </div>
          <Show when={selected()} fallback={<Show when={view().focus || view().event || view().bundle}>
            <p>{view().operation ? [
              formatCount(selectionRows().length) + ' observations',
              formatCount(chosen().length) + ' successful reads',
              failures(selectionRows()) ? formatCount(failures(selectionRows())) + ' failed' : '',
              refusals(selectionRows()) ? formatCount(refusals(selectionRows())) + ' refused' : '',
            ].filter(Boolean).join(' · ') : view().inside ? formatCount(chosen().length) + ' events · ' + formatCount(failures(chosen())) + ' failed'
              : formatCount(chosen().length) + ' of ' + formatCount(visible().length) + ' observations'}</p>
            <Show when={selectionContext()}>{value => <p>{value()}</p>}</Show>
            <Show when={view().focus?.lens === 'task' && view().lens === 'runs'}>
              <Button label="Group by task" kind="quiet" onClick={() => { push(); patch({ lens: 'task', inside: true }); }} />
            </Show>
            <Show when={view().event}><p>Selected event is outside the current view.</p></Show>
          </Show>}>{r => <>
            <p>{r().layer}{r().route ? ' · ' + r().route : ''}</p>
            <strong class="atlas-outcome" data-outcome={r().outcome}>
              {[outcomes[r().outcome]?.name ?? 'Unknown', r().fact.status, r().fact.reason].filter(v => v != null && v !== 'none').join(' · ')}
            </strong>
            <Show when={r().ms !== undefined}>
              <div class="atlas-exchange" data-outcome={r().outcome}
                style={{ width: 24 + 64 * clamp(Math.log10(1 + r().ms!) / 4, 0, 1) + '%' }} aria-hidden="true">
                <i /><b /><i />
              </div>
            </Show>
            <p class="atlas-interval">
              {r().s !== undefined ? utc(r().s!, 3) + ' → ' : ''}{utc(r().at, 3)} UTC
              <Show when={r().ms !== undefined}><b>{Number(r().ms!.toFixed(2))} ms</b></Show>
            </p>
            <div class="atlas-links">
              <Show when={r().fact.taskCode}>{code => <Go retainSource to={'/tasks/' + enc(code())}>{code()}</Go>}</Show>
              <Show when={r().fact.sessionId}>{id => <Go retainSource to={'/conversations/' + enc(id())}>{r().fact.conversationCode ?? "Conversation"}</Go>}</Show>
              <Show when={r().fact.experimentId}>{id => <Go retainSource to={'/lab/' + enc(r().experiment ?? id())}>{r().experiment ?? 'Lab'}</Go>}</Show>
              <Show when={r().fact.pipelineRunId}>{id => <Go retainSource to={'/atlas?pipelineRun=' + enc(id())}>Pipeline run</Go>}</Show>
              <Show when={r().fact.pipelineStepId}>{id => <Go retainSource to={'/atlas?step=' + enc(id())}>Pipeline step</Go>}</Show>
              <Show when={r().fact.pipelineId && r().fact.projectId}><Go retainSource to={'/projects/' + enc(r().fact.projectId!) +
                '/pipelines/' + enc(r().fact.pipelineId!)}>Pipeline</Go></Show>
            </div>
            <For each={details()}>{entry => <Button cls="atlas-fact-link" label={entry.label} kind="quiet"
              onClick={() => group(entry.label, entry.axis, false)}>
              <span>{entry.label}</span><small>{entry.here} here　↗ {entry.all}</small>
            </Button>}</For>
            <Button label="Records" icon="arrow-left" kind="quiet" onClick={() => { push(); patch({ event: undefined }); }} />
          </>}</Show>
        </div>
        <VirtualList items={panelRows()} getKey={row => row.id} label="Observations list" class="atlas-items"
          follow="top" fill dynamic keepRowFocus rowHeight={51} renderReactive={row => {
            const g = () => row().group, r = () => row().event, entry = () => row().related;
            return <Show when={g()} keyed fallback={<Show when={entry()} keyed fallback={<Show when={r()} keyed>{eventRow =>
              renderEventRow(eventRow)
            }</Show>}>{relatedRow => renderRelatedRow(relatedRow)}</Show>}>{groupRow => renderGroupRow(groupRow)}</Show>;
          }} />
      </aside>
    </div>
    <Timeline floor={floor()} history={history()} end={end()} start={start()} span={span()} all={filtered()} activity={activity()}
      offset={offset()} direction={direction()} playing={view().playing} speed={view().speed} mode={view().mode} solo={solo()}
      selected={selected()?.id} play={play} reverse={() => { setDirection(direction() === 1 ? -1 : 1); changed(); }}
      changeSpeed={speed => { patch({ speed }); changed(); }} repeat={() => { patch({ mode: repeatModes[(repeatModes.indexOf(view().mode) + 1) % repeatModes.length] }); changed(); }}
      seek={seek} soloToggle={() => { push(); patch({ solo: !solo() }); }} latest={latest} open={openBundle}
      begin={beginRange} finish={finishRange} adjust={adjustRange} />
  </section>;
}
