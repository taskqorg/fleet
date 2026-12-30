import { For, Show, createEffect, createMemo, createSignal, onSettled, untrack, useContext } from 'solid-js';
import { Button, SearchBox, glossary } from '../../../../packages/ui/src/index.ts';
import { prefsRead, scopeIds } from '../../prefs.ts';
import { RouteFrameContext, useSearch } from '../../router.ts';
import { access } from '../../access.ts';
import { feedState } from '../../feed.ts';
import { useView } from '../../store.ts';
import { Go } from '../project-overview.tsx';
import {
  accepts, action, fields, lensLabels, marks, outcomes, sources, value, windowMs,
  type AtlasReply, type Condition, type ConditionField, type Focus, type Lens, type Mark, type Source,
} from './model.ts';
import { createMap, type Extensions } from './map.js';
import { access as accessKind, colonyPrefix, consequence, context, rowOperation, singletonBuckets, uniqueSuffixes } from './observations.ts';

const periods = [windowMs, 5 * 60_000, 60_000];
const perspectives: readonly Lens[] = ['work', 'task', 'actor', 'host', 'ops'];
const sourceKeys = Object.keys(sources) as Source[];
const fieldKeys = Object.keys(fields) as ConditionField[];
const utc = (at: number, precision = 0) => new Date(at).toISOString().slice(11, precision ? 23 : 19);
const formatCount = (n: number) => n.toLocaleString();
const enc = encodeURIComponent;
const clamp = (value: number, min: number, max: number) => Math.max(min, Math.min(max, value));
const failures = (m: readonly Mark[]) => m.filter(x => x.outcome === 'error').length;
const refusals = (m: readonly Mark[]) => m.filter(x => x.outcome === 'refused').length;

type View = {
  lens: Lens;
  focus?: Focus;
  event?: string;
  bundle?: readonly string[];
  operation?: string;
  inside: boolean;
  panel: boolean;
  filters: readonly Condition[];
  query: string;
  from: number;
  span: number;
  z: number;
  cx: number;
  cy: number;
};

type Camera = Pick<View, 'z' | 'cx' | 'cy'>;
const sameCamera = (a: Camera, b: Camera) =>
  Math.abs(a.z - b.z) < 1e-9 && Math.abs(a.cx - b.cx) < 1e-9 && Math.abs(a.cy - b.cy) < 1e-9;

const overview: View = {
  lens: 'runs', inside: false, panel: false, filters: [], query: '', from: 0, span: windowMs,
  z: 1, cx: .5, cy: .5,
};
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
  const [view, setView] = createSignal<View>(overview);
  const patch = (data: Partial<View>) => setView(v => ({ ...v, ...data }));
  type Entry = { view: View; scroll: number; routeScroll: number; opener?: Element; returnKey?: string };
  const [back, setBack] = createSignal<Entry[]>([]);
  const [forward, setForward] = createSignal<Entry[]>([]);
  const [wheelActive, setWheelActive] = createSignal(false);
  const [size, setSize] = createSignal({ width: 1, height: 1 });
  type ScopedSnapshot = { scope: string; reply: AtlasReply };
  const [retained, setRetained] = createSignal<ScopedSnapshot | null>(null);
  const [paused, setFrozen] = createSignal<ScopedSnapshot | null>(null);
  const [showSearch, setSearch] = createSignal(false);
  const [showPerspectives, setPerspectives] = createSignal(false);
  const [field, setField] = createSignal<ConditionField>();
  const [draft, setDraft] = createSignal('');
  const [activeChoice, setActiveChoice] = createSignal(-1);
  const [held, setHeld] = createSignal<ScopedSnapshot | null>(null);
  const [arrivals, setArrivals] = createSignal<ReadonlySet<string>>(new Set<string>());
  const [clock, setClock] = createSignal(Date.now());
  let root: HTMLElement | undefined, panel: HTMLElement | undefined, canvas: HTMLElement | undefined;
  let gesture: { x: number; y: number; cx: number; cy: number; moved: boolean } | undefined;
  let wheel: { start: Entry; camera: Camera } | undefined;
  let wheelFrame = 0;
  let wheelEnd: ReturnType<typeof setTimeout> | undefined;
  const map = createMap(props.extensions, tabStorage());
  const { key, matches } = map;

  const scope = createMemo(() => JSON.stringify([access.value.generation, scopeIds()]));
  const scopedReply = (entry: ScopedSnapshot | null) => entry?.scope === scope() ? entry.reply : null;
  const frozen = () => scopedReply(paused());
  const tag = (reply: AtlasReply): ScopedSnapshot => ({ scope: scope(), reply });
  const request = () => access.value.state === 'open' && prefsRead.value && active() && !frozen() ? scopeIds() : null;
  const feed = useView('atlas_view', request, { quiet: 6_000, afterCurrent: true, revalidate: true });
  createEffect(scope, () => {
    setFrozen(null);
    setHeld(null);
    setRetained(null);
    cancelAnimationFrame(wheelFrame);
    clearTimeout(wheelEnd);
    wheel = undefined;
    setWheelActive(false);
    wheelFrame = 0;
    setBack([]);
    setForward([]);
    clearTimeout(cameraEnd);
    setPaintCamera(overview);
    setView(overview);
    workFocus = undefined;
    setSearch(false);
    setField(undefined);
    setDraft('');
  }, { defer: true });
  createEffect(() => feed.data, reply => { if (reply) setRetained(tag(reply)); });
  const snapshot = createMemo(() => access.value.state === 'open'
    ? frozen() ?? scopedReply(held()) ?? feed.data ?? scopedReply(retained())
    : null);
  createEffect(snapshot, (next, previous) => {
    const known = new Set(previous?.facts.map(f => f.id));
    const added = next && previous && next.at > previous.at && next.at - previous.at < 60_000 && !frozen()
      ? next.facts.filter(f => !known.has(f.id) && f.at > next.at - 20_000).map(f => f.id) : [];
    setArrivals(new Set(added));
    if (added.length) {
      const timer = setTimeout(() => setArrivals(new Set<string>()), 4_500);
      return () => clearTimeout(timer);
    }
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

  const start = () => (snapshot()?.at ?? clock()) - windowMs;
  const from = createMemo(() => view().from);
  const span = createMemo(() => view().span);
  const lens = createMemo(() => view().lens);
  const query = createMemo(() => view().query);
  const filters = createMemo(() => view().filters);
  const focus = createMemo(() => view().focus);
  const event = createMemo(() => view().event);
  const bundle = createMemo(() => view().bundle);
  const inside = createMemo(() => view().inside);
  const operation = createMemo(() => view().operation);
  const allMarks = createMemo(() => { const data = snapshot(); return data ? marks(data) : []; });
  const rangeMarks = createMemo(() => {
    const first = start() + from(), until = first + span();
    const target = relation();
    return allMarks().filter(r => r.at > first && r.at <= until && (!target || r.fact[target.kind] === target.id));
  });
  const visible = createMemo(() => rangeMarks().filter(r => accepts(r, query(), filters())));
  const colonies = createMemo(() => singletonBuckets(visible()));
  const suffixes = createMemo(() => uniqueSuffixes(visible()));
  const suffix = (r: Mark) => suffixes().get(r.run ?? '');
  const colonyByRun = createMemo(() => new Map(colonies().flatMap(([name, rows]) => rows.map(r => [r.run!, name] as const))));
  const chosen = createMemo(() => {
    const ids = bundle() ? new Set(bundle()) : null;
    return visible().filter(r => matches(r, focus()) && (!ids || ids.has(r.id)));
  });
  const selectionRows = createMemo(() => {
    const name = operation();
    const rows = chosen().toReversed();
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
  const timelineSelection = createMemo(() => focus() || bundle() ? chosen() : []);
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
      ...size(), start: start(), from: from(), span: span(), lens: lens(),
      marks: visible(), focus: focus(), inside: inside(), event: event(),
      highlight: operation() ? new Set(chosen().map(r => r.id)) : undefined,
      operationMembers: operation() ? new Set(selectionRows().map(r => r.id)) : undefined,
      suffixes: suffixes(),
      z, cx, cy, arrivals: arrivals(), empty: empty(),
      // A restored document may be shown while the live read is pending. Its
      // layout must not seed the authoritative window or another project.
      layoutKey: JSON.stringify([scope(), relation(), query(), filters()]),
      provisional: feed.restored,
      remember: !relation() && lens() === 'runs' && !query() && !filters().length
        && from() === 0 && span() === windowMs,
    });
  });

  // Replacing the SVG after an update must keep keyboard focus on the same group.
  createEffect(art, svg => {
    if (!canvas) return;
    const focus = document.activeElement;
    const command = focus && canvas.contains(focus) ? focus.getAttribute('data-do') : undefined;
    canvas.innerHTML = svg;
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
    view: view(), scroll: panel?.scrollTop ?? 0, routeScroll: routeScroll()?.scrollTop ?? 0, opener,
    returnKey: opener?.getAttribute('data-return-key') ?? undefined,
  });
  const record = (entry: Entry) => {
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
    if (!sameCamera(start.view, camera)) record(start);
    setPaintCamera(sameCamera(start.view, camera) ? start.view : camera);
  };
  const push = (opener = activeOpener()) => {
    finishWheel();
    record(remember(opener));
  };
  const restore = (later = false) => {
    finishWheel();
    const [stack, setStack, setOther] = later ? [forward, setForward, setBack] : [back, setBack, setForward];
    const previous = stack().at(-1);
    if (!previous) return;
    setOther(entries => [...entries.slice(-79), remember()]);
    setStack(entries => entries.slice(0, -1));
    clearTimeout(cameraEnd);
    setPaintCamera(previous.view);
    setView(previous.view);
    setDraft(previous.view.query);
    requestAnimationFrame(() => {
      if (view() !== previous.view || !root?.isConnected) return;
      if (panel) panel.scrollTop = previous.scroll;
      const scrollport = routeScroll();
      if (scrollport) scrollport.scrollTop = previous.routeScroll;
      if (previous.opener instanceof HTMLElement && previous.opener.isConnected) previous.opener.focus({ preventScroll: true });
      else if (previous.returnKey) {
        (root?.querySelector<HTMLElement>('[data-return-key="' + CSS.escape(previous.returnKey) + '"]') ?? canvas)?.focus({ preventScroll: true });
      }
      else if (previous.opener instanceof SVGElement) {
        const command = previous.opener.getAttribute('data-do') ?? '';
        (canvas?.querySelector<SVGElement>('[data-do="' + CSS.escape(command) + '"]') ?? canvas)?.focus({ preventScroll: true });
      } else if (previous.view.panel) (panel?.querySelector<HTMLElement>('button') ?? canvas)?.focus({ preventScroll: true });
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
    const current = snapshot();
    setHeld(current ? tag(current) : null);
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
      { heading: 'Group by', grid: true, items: (['runs', 'streams', 'task', 'host', 'actor', 'ops'] as Lens[]).map(lens => ({
        id: 'group:' + lens, label: lensLabels[lens], pressed: view().lens === lens, select: () => { changeLens(lens); closeSearch(); },
      })) },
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
  const drawerButton = () => root?.querySelector<HTMLElement>('.atlas-lens .atlas-drawer');
  const closeObservations = () => {
    patch({ panel: false });
    drawerButton()?.focus({ preventScroll: true });
  };
  const escape = () => {
    if (showSearch()) closeSearch();
    else if (showPerspectives()) setPerspectives(false);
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
    setPerspectives(false);
    if (lens === 'runs' && view().lens === 'runs') return;
    push();
    patch({ lens: view().lens === lens ? 'runs' : lens, focus: undefined, event: undefined, inside: false, bundle: undefined, operation: undefined });
  };
  const group = (name: string, lens = view().lens, inside = true, opener?: Element) => {
    if (lens === 'runs' && isColony(name)) {
      const rows = colonies().find(([id]) => id === name)?.[1];
      if (!rows) return;
      push(opener);
      patch({ focus: undefined, event: undefined, inside: false, panel: true, operation: colonyName(name), bundle: rows.map(r => r.id) });
      requestAnimationFrame(() => {
        if (panel) panel.scrollTop = 0;
        panel?.querySelector<HTMLElement>('button.atlas-item')?.focus({ preventScroll: true });
      });
      return;
    }
    if (view().focus?.lens === lens && view().focus?.key === name && view().inside === inside &&
        view().panel && !view().event && !view().bundle) return;
    push(opener);
    patch({ operation: undefined, focus: { lens, key: name }, inside, event: undefined, bundle: undefined, panel: true });
    if (panel) panel.scrollTop = 0;
  };
  const pick = (id: string, opener?: Element, showPanel = true) => {
    const r = visible().find(m => m.id === id);
    if (!r || (view().event === id && (view().panel || !showPanel))) return;
    push(opener);
    patch({ event: id, operation: undefined, bundle: undefined, panel: showPanel || view().panel, focus: { lens: view().lens,
      key: key(r, view().lens) }, inside: true });
  };
  const openBundle = (ids: readonly string[]) => {
    if (ids.length === 1) { pick(ids[0]); return; }
    push();
    patch({ bundle: ids, operation: undefined, event: undefined, panel: true, inside: false });
    if (panel) panel.scrollTop = 0;
  };
  const command = (target: Element) => {
    const dot = target.closest('[data-i]')?.getAttribute('data-i');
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
    const svg = canvas?.querySelector('svg');
    if (!svg || inside()) return;
    const camera = view(), painted = paintCamera();
    const zoom = camera.z / painted.z;
    const x = (painted.cx - camera.cx) * size().width * camera.z;
    const y = (painted.cy - camera.cy) * size().height * camera.z;
    svg.style.transform = sameCamera(camera, painted) ? '' : 'translate(' + x + 'px,' + y + 'px) scale(' + zoom + ')';
  }
  createEffect(camera, () => projectCamera());
  const moveCamera = (next: Camera) => {
    patch(next);
    clearTimeout(cameraEnd);
    cameraEnd = setTimeout(() => setPaintCamera(untrack(camera)), 160);
  };
  const zoom = (by: number) => {
    finishWheel();
    const next = cameraAt(view(), by);
    if (sameCamera(view(), next)) return;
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
  const period = (direction?: -1 | 1) => {
    const index = periods.indexOf(view().span);
    const next = direction === undefined ? (index + 1) % periods.length
      : clamp(index + direction, 0, periods.length - 1);
    const span = periods[next];
    if (span === view().span) return;
    push();
    patch({ span, from: clamp(view().from + view().span - span, 0, windowMs - span) });
  };
  const timeTarget = (by: number) => clamp(view().from + view().span * by, 0, windowMs - view().span);
  const moveTime = (by: number) => {
    const from = timeTarget(by);
    if (from === view().from) return;
    push();
    patch({ from });
  };
  const freeze = () => {
    if (frozen()) {
      setFrozen(null);
    } else if (snapshot()) {
      const current = snapshot();
      closeSearch();
      if (current) setFrozen(tag(current));
    }
  };
  const freshness = () => {
    if (frozen()) return 'Paused';
    const reply = snapshot();
    if (feed.error || feed.state === 'offline' || feed.state === 'signed-out') return 'Freshness unknown';
    if (feedState.value !== 'live') return reply ? 'Freshness unknown' : 'Loading…';
    if (feed.awaitingReply || feed.state === 'updating' || !reply) return 'Loading…';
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
        <span>Explore</span>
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
        <Button cls={view() === overview ? 'atlas-hidden' : undefined} label={glossary.resetHistory.label} icon="rotate-ccw" iconOnly kind="quiet" onClick={() => {
          push(); setView(overview); setDraft(''); closeSearch();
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
    <div class={['atlas-workspace', { 'atlas-open': view().panel }]}>
      <div class="atlas-world">
        <div class="atlas-lens" role="group" aria-label="Map view">
          <Button label={view().lens === 'runs' ? 'Perspectives' : lensLabels[view().lens]} icon="rows-3" iconOnly={view().lens === 'runs'}
            name="Map perspectives" kind="quiet" expanded={showPerspectives()} onClick={() => setPerspectives(!showPerspectives())} />
          <Show when={showPerspectives()}>
            <div class="atlas-perspectives" onFocusOut={e => {
              if (e.relatedTarget instanceof Node && !e.currentTarget.parentElement?.contains(e.relatedTarget)) setPerspectives(false);
            }}>
              <For each={['runs', ...perspectives, 'streams'] as Lens[]}>{lens =>
                <Button label={lensLabels[lens]} kind="quiet" pressed={view().lens === lens} onClick={() => changeLens(lens)} />
              }</For>
            </div>
          </Show>
          <Button label="Zoom out" icon="minus" iconOnly kind="quiet" disabledReason={view().z <= 1 ? "Map is fitted" : undefined} onClick={() => zoom(2 / 3)} />
          <Button label={+view().z.toFixed(2) + '×'} name="Fit map" tip="Fit map" cls="atlas-magnification" kind="quiet" disabledReason={view().z <= 1 ? 'Map is fitted' : undefined} onClick={() => zoom(0)} />
          <Button label="Zoom in" icon="plus" iconOnly kind="quiet" disabledReason={view().z >= 8 ? "Maximum map zoom" : undefined} onClick={() => zoom(1.5)} />
          <span class="atlas-wheel-hint">Scroll to zoom</span>
          <Button cls="atlas-drawer" label="Observations" icon="list" iconOnly kind="quiet" expanded={view().panel}
            onClick={() => {
              if (view().panel) { closeObservations(); return; }
              patch({ panel: true });
              requestAnimationFrame(() => panel?.querySelector<HTMLElement>('button')?.focus());
            }} />
        </div>
        <div class="atlas-map" aria-label="Event map" tabindex={0} data-zoomed={view().z > 1} ref={el => { canvas = el; }}
          onClick={e => {
            if (!gesture?.moved && e.target instanceof Element) command(e.target);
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
          onPointerCancel={() => { gesture = undefined; }} />
      </div>
      <aside class="atlas-detail" aria-label="Observations">
        <div class="atlas-heading">
          <div class="atlas-heading-line">
            <h2>{selectedHeading()}</h2>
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
        <div class="atlas-items" ref={el => { panel = el; }}>
          <Show when={view().focus || view().event || view().bundle} fallback={
            <For each={railGroups()}>{(g, i) => <>
              <Show when={view().lens === 'runs' && !g.rows[0].run && (i() === 0 || railGroups()[i() - 1].rows[0].run)}>
                <p class="atlas-separate">Without a run · {groups().filter(g => !g.rows[0].run).reduce((n, g) => n + g.rows.length, 0)}</p>
              </Show>
              <Button cls="atlas-item" kind="quiet" label={g.name} name={isColony(g.name) ? colonyName(g.name) + ' · ' + g.rows.length + ' successful reads' : undefined} returnKey={'atlas-group:' + g.name} onClick={e => group(g.name, view().lens, true, e.currentTarget as Element)}>
              <i data-family="" data-outcome={singleton(g.rows) ? g.rows[0].outcome : undefined} class={failures(g.rows) ? 'atlas-failed' : undefined}
                style={{ '--atlas-family-tone': map.tone(g.rows.find(r => r.outcome !== 'error') ?? g.rows[0]) }} aria-hidden="true" /><span>
                <b>{isColony(g.name) ? colonyName(g.name) : singleton(g.rows) ? rowOperation(g.rows[0])
                  : [g.rows.find(r => r.run && r.host)?.host, g.name].filter(Boolean).join(' · ')}</b>
                <small>{isColony(g.name) ? (g.rows.every(r => r.read === true) ? 'Reads' : g.rows.every(r => r.read === false) ? 'Changes' : '')
                  : singleton(g.rows) ? [context(g.rows[0]), accessKind(g.rows[0]), suffix(g.rows[0])].filter(Boolean).join(' · ')
                  : [g.rows.find(r => r.task)?.task, g.rows.some(r => r.layer === 'Tools') ? g.rows.filter(r => r.layer === 'Tools').length + ' tools' : '',
                  refusals(g.rows) ? refusals(g.rows) + ' refused' : '', failures(g.rows) ? failures(g.rows) + ' failed' : ''].filter(Boolean).join(' · ')}</small>
              </span><time data-observations={g.rows.length}>{isColony(g.name) ? '×' : ''}{formatCount(g.rows.length)}</time>
            </Button></>}</For>
          }>
            <For each={relatedGroups()}>{entry => <Button cls="atlas-item" label={entry.name} kind="quiet" onClick={() => {
              openBundle(chosen().filter(r => key(r, view().lens) === entry.name).map(r => r.id));
            }}>
              <i aria-hidden="true" /><span><b>{entry.name}</b><small>Within selection</small></span><time>{entry.count}</time>
            </Button>}</For>
            <For each={selectionRows()}>{r => <Button cls="atlas-item" kind="quiet" label={action(r)} name={view().operation ? [rowOperation(r), context(r), suffix(r), utc(r.at)].filter(Boolean).join(' · ') : undefined} pressed={view().event === r.id} returnKey={'atlas-event:' + r.id} onClick={e => pick(r.id, e.currentTarget as Element)}>
              <i data-family="" data-outcome={r.outcome} style={{ '--atlas-family-tone': map.tone(r) }} aria-hidden="true" /><span><b>{view().operation ? [consequence(r), suffix(r)].filter(Boolean).join(' · ') : action(r)}</b>
                <Show when={!view().operation || (!selectionContext() && context(r))}>
                  <small>{view().operation ? context(r) : eventMeta(r)}</small>
                </Show></span>
              <time datetime={new Date(r.at).toISOString()}>{utc(r.at)}</time>
            </Button>}</For>
          </Show>
        </div>
      </aside>
    </div>
    <div class="atlas-scale">
      <div class="atlas-keys" role="group" aria-label="Observation sources and time">
        <Button label={formatCount(visible().length) + ' events'} kind="quiet" onClick={() => { push(); patch({ focus: undefined, event: undefined, inside: false, filters: [], query: '', bundle: undefined, operation: undefined }); setDraft(''); }} />
        <Button label={formatCount(failures(visible())) + ' failed'} cls="atlas-failure" kind="quiet"
          pressed={view().filters.some(f => f.field === 'outcome' && f.value === 'Failed')} onClick={() => {
            const current = view().filters.find(f => f.field === 'outcome' && f.value === 'Failed');
            if (current) removeCondition(current); else selectCondition('outcome', 'Failed');
          }} />
        <Show when={refusals(visible()) || view().filters.some(f => f.value === 'Refused')}>
          <Button label={formatCount(refusals(visible())) + ' refused'} cls="atlas-refusal" kind="quiet" onClick={() => {
            const current = view().filters.find(f => f.field === 'outcome' && f.value === 'Refused');
            if (current) removeCondition(current); else selectCondition('outcome', 'Refused');
          }} />
        </Show>
        <div class="atlas-time-steps" role="group" aria-label="Time window controls">
          <span>Time</span>
          <Button label="Earlier window" icon="chevron-right" iconOnly cls="atlas-earlier" kind="quiet"
            disabledReason={timeTarget(-1) === view().from ? 'Start of available window' : undefined} onClick={() => moveTime(-1)} />
          <Button label={view().span / 60_000 + 'm'} name="Change time window" tip="Change time window" kind="quiet" onClick={() => period()} />
          <Button label="Later window" icon="chevron-right" iconOnly kind="quiet"
            disabledReason={timeTarget(1) === view().from ? 'End of available window' : undefined} onClick={() => moveTime(1)} />
        </div>
        <span class="atlas-spacer" />
        <span class="atlas-window">{utc(start() + view().from)} – {utc(start() + view().from + view().span)} UTC</span>
      </div>
      <Timeline start={start() + view().from} span={view().span} all={visible()} selected={selected()?.id}
        selection={timelineSelection()} open={openBundle} move={moveTime} zoom={period} />
      <div class="atlas-keys atlas-sources" role="group" aria-label="Observation source counts">
        <div class="atlas-broadcast" role="group" aria-label="Atlas feed">
          <span class="atlas-freshness" role="status" data-state={freshness()}>{freshness()}</span>
          <Show when={snapshot()}>
            <time datetime={new Date(snapshot()!.at).toISOString()} title="Snapshot time">{utc(snapshot()!.at)} UTC</time>
          </Show>
          <Button label={frozen() ? 'Resume' : 'Pause'} icon={frozen() ? 'play' : 'pause'} cls="atlas-broadcast-action"
            kind="quiet" disabledReason={!snapshot() ? 'Waiting for snapshot' : undefined} onClick={freeze} />
        </div>
        <For each={sourceKeys}>{source => {
          const observation = () => snapshot()?.sources.find(s => s.source === source);
          return <Button label={sources[source] + ' ' + (observation()?.count ?? '—') + (observation()?.state === 'partial' ? '+' : '')}
            name={sources[source] + (observation()?.state === 'unavailable' ? ' unavailable' : observation()?.state === 'partial' ? ' partial' : '')}
            pressed={view().filters.some(f => f.field === 'layer' && f.value === sources[source])}
            tip={observation()?.latestAt !== undefined ? 'Latest ' + utc(observation()!.latestAt!, 3) + ' UTC' : 'No observed event time'}
            kind="quiet" onClick={() => sourceCondition(source)} />;
        }}</For>
      </div>
    </div>
  </section>;
}

function Timeline(p: {
  start: number; span: number; all: readonly Mark[]; selected?: string; selection: readonly Mark[];
  open: (ids: readonly string[]) => void; move: (by: number) => void; zoom: (direction: -1 | 1) => void;
}) {
  const positions = [0, .25, .5, .75, 1];
  const bins = createMemo(() => Object.entries(Object.groupBy(p.all, r => clamp(Math.floor(120 * (r.at - p.start) / p.span), 0, 119))));
  const [width, setWidth] = createSignal(900);
  let band: HTMLElement | undefined;
  onSettled(() => {
    const observer = new ResizeObserver(([entry]) => setWidth(entry.contentRect.width));
    if (band) observer.observe(band);
    return () => observer.disconnect();
  });
  const trail = createMemo(() => {
    const groups: Mark[][] = [];
    for (const row of p.selection) {
      const last = groups.at(-1);
      if (!last || (row.at - last[0].at) * (width() - 24) / p.span >= 27) groups.push([row]);
      else last.push(row);
    }
    return groups.map(rows => ({
      ids: rows.map(row => row.id), count: rows.length,
      left: 12 + (rows[0].at - p.start) * (width() - 24) / p.span,
      mark: rows.find(r => r.id === p.selected) ?? rows.find(r => r.outcome === 'refused' || r.outcome === 'error') ?? rows[0],
    }));
  });
  return <>
    <div class={['atlas-trail', { 'atlas-trail-active': !!trail().length }]} aria-label="Events in selection" ref={el => { band = el; }}>
      <For each={trail()}>{g => <span data-outcome={g.mark.outcome} style={{ left: g.left + 'px' }}>
        <Button kind="quiet" cls="atlas-trail-mark" label={g.count === 1 ? '•' : String(g.count)}
          name={utc(g.mark.at) + ' · ' + action(g.mark)} pressed={g.mark.id === p.selected} onClick={() => p.open(g.ids)} />
      </span>}</For>
    </div>
    <div class="atlas-time" tabindex={0} aria-label="Time window, UTC" onKeyDown={e => {
      if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
        e.preventDefault(); p.move(e.key === 'ArrowLeft' ? -.25 : .25);
      } else if (!e.ctrlKey && !e.metaKey && !e.altKey && (e.key === '+' || e.key === '=' || e.key === '-')) {
        e.preventDefault(); p.zoom(e.key === '-' ? -1 : 1);
      }
    }}>
      <div class="atlas-time-plot" aria-hidden="true">
        <For each={bins()}>{([index, rows]) =>
          <div class="atlas-time-bin" style={{ left: ((Number(index) + .5) / 1.2) + '%' }}>
            <For each={rows?.slice(0, 11)}>{row => <i data-source={row.fact.source} />}</For>
            <Show when={rows?.some(r => r.outcome === 'refused')} fallback={
              <Show when={rows?.some(r => r.outcome === 'error')}><i data-event="error" /></Show>
            }><i data-event="refused" /></Show>
          </div>}
        </For>
      </div>
      <div class="atlas-time-labels"><For each={positions}>{pos =>
        <time datetime={new Date(p.start + p.span * pos).toISOString()}>{utc(p.start + p.span * pos)}</time>
      }</For></div>
    </div>
  </>;
}
