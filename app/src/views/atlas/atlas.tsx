import { For, Show, createEffect, createMemo, createSignal, onSettled, useContext } from 'solid-js';
import { Button, SearchBox, glossary } from '../../../../packages/ui/src/index.ts';
import { prefsRead, scopeIds } from '../../prefs.ts';
import { RouteFrameContext, useSearch } from '../../router.ts';
import { useView } from '../../store.ts';
import { Go } from '../project-overview.tsx';
import {
  accepts, action, fields, lensLabels, marks, outcomes, sources, value, windowMs,
  type AtlasReply, type Condition, type ConditionField, type Focus, type Lens, type Mark, type Source,
} from './model.ts';
import { createMap, type Extensions } from './map.js';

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

const overview: View = {
  lens: 'runs', inside: false, panel: false, filters: [], query: '', from: 0, span: windowMs,
  z: 1, cx: .5, cy: .5,
};
const searchId = 'atlas-suggestions';

type Choice = { id: string; label: string; count?: number; pressed?: boolean; select: () => void };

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
  const [view, setView] = createSignal<View>(overview);
  const patch = (data: Partial<View>) => setView(v => ({ ...v, ...data }));
  const [back, setBack] = createSignal<{ view: View; scroll: number; opener?: Element; returnKey?: string }[]>([]);
  const [size, setSize] = createSignal({ width: 1, height: 1 });
  const [retained, setRetained] = createSignal<AtlasReply | null>(null);
  const [frozen, setFrozen] = createSignal<AtlasReply | null>(null);
  const [showSearch, setSearch] = createSignal(false);
  const [showPerspectives, setPerspectives] = createSignal(false);
  const [field, setField] = createSignal<ConditionField>();
  const [draft, setDraft] = createSignal('');
  const [activeChoice, setActiveChoice] = createSignal(-1);
  const [held, setHeld] = createSignal<AtlasReply | null>(null);
  const [arrivals, setArrivals] = createSignal<ReadonlySet<string>>(new Set<string>());
  const [clock, setClock] = createSignal(Date.now());
  let root: HTMLElement | undefined, panel: HTMLElement | undefined, canvas: HTMLElement | undefined;
  let gesture: { x: number; y: number; cx: number; cy: number; moved: boolean } | undefined;
  const map = createMap(props.extensions, tabStorage());
  const { key, matches } = map;

  const scope = createMemo(() => JSON.stringify(scopeIds()));
  const request = () => prefsRead.value && active() && !frozen() ? scopeIds() : null;
  const feed = useView('atlas_view', request, { quiet: 6_000, afterCurrent: true, revalidate: true });
  createEffect(scope, () => {
    setFrozen(null);
    setHeld(null);
    setRetained(null);
    setBack([]);
    setView(overview);
    setSearch(false);
    setField(undefined);
    setDraft('');
  }, { defer: true });
  createEffect(() => feed.data, reply => { if (reply) setRetained(reply); });
  const snapshot = createMemo(() => frozen() ?? held() ?? feed.data ?? retained());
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
      if (width > 0 && height > 0) setSize({ width: Math.round(width), height: Math.round(height) });
    });
    if (canvas) resize.observe(canvas);
    const timer = setInterval(() => { if (active() && !document.hidden) setClock(Date.now()); }, 6_000);
    return () => { resize.disconnect(); clearInterval(timer); };
  });

  const start = () => (snapshot()?.at ?? clock()) - windowMs;
  const rangeMarks = createMemo(() => {
    const data = snapshot();
    if (!data) return [];
    const from = start() + view().from, until = from + view().span;
    const target = relation();
    return marks(data).filter(r => r.at > from && r.at <= until && (!target || r.fact[target.kind] === target.id));
  });
  const visible = createMemo(() => rangeMarks().filter(r => accepts(r, view().query, view().filters)));
  const chosen = createMemo(() => {
    const bundle = view().bundle ? new Set(view().bundle) : null;
    return visible().filter(r => matches(r, view().focus) && (!bundle || bundle.has(r.id)));
  });
  const selected = createMemo(() => visible().find(r => r.id === view().event));
  const groups = createMemo(() => Object.entries(Object.groupBy(visible(), r => key(r, view().lens)))
    .flatMap(([name, rows]) => rows ? [{ name, rows }] : [])
    .sort((a, b) => Number(!!b.rows[0].run) - Number(!!a.rows[0].run) || refusals(b.rows) - refusals(a.rows) || failures(b.rows) - failures(a.rows) ||
      b.rows.length - a.rows.length || a.name.localeCompare(b.name, 'en', { numeric: true })));
  const selectedHeading = () => {
    if (view().bundle && !selected()) return 'Observations';
    if (selected()) return action(selected()!);
    const focus = view().focus;
    if (focus) {
      const host = focus.lens === 'runs' && view().inside ? chosen().find(r => r.host)?.host : undefined;
      return [host, focus.key].filter(Boolean).join(' · ');
    }
    return (relation() ? relationName() : lensLabels[view().lens]) + ' · ' + groups().filter(g => view().lens !== 'runs' || g.rows[0].run).length;
  };
  const empty = () => feed.error ? 'Atlas unavailable' : snapshot() ? 'No records in this window' : 'Reading Atlas…';
  const relationName = () => relation()?.kind === 'pipelineStepId' ? 'Pipeline step' : 'Pipeline run';
  const art = createMemo(() => {
    const state = view();
    if (size().width < 20 || size().height < 20) return '';
    return map.paint({
      ...size(), start: start(), from: state.from, span: state.span, lens: state.lens,
      marks: visible(), focus: state.focus, inside: state.inside, event: state.event,
      z: state.z, cx: state.cx, cy: state.cy, arrivals: arrivals(), empty: empty(),
      // A restored document may be shown while the live read is pending. Its
      // layout must not seed the authoritative window or another project.
      layoutKey: JSON.stringify([scope(), relation(), state.query, state.filters]),
      provisional: feed.restored,
      remember: !relation() && state.lens === 'runs' && !state.query && !state.filters.length
        && state.from === 0 && state.span === windowMs,
    });
  });

  // Replacing the SVG after an update must keep keyboard focus on the same group.
  createEffect(art, svg => {
    if (!canvas) return;
    const focus = document.activeElement;
    const command = focus && canvas.contains(focus) ? focus.getAttribute('data-do') : undefined;
    canvas.innerHTML = svg;
    if (getComputedStyle(canvas).getPropertyValue('--atlas-fit-captions').trim() === '1') {
      // Measure captions together, then hide overlaps without moving their cells.
      const captions = [...canvas.querySelectorAll<SVGTextElement>('.canvas-caption text')]
        .map(label => ({ label, box: label.getBoundingClientRect() }));
      const visibleBoxes: DOMRect[] = [];
      for (const { label, box } of captions) {
        if (visibleBoxes.some(other => box.left < other.right + 3 && box.right + 3 > other.left
          && box.top < other.bottom + 3 && box.bottom + 3 > other.top)) {
          label.setAttribute('visibility', 'hidden');
        } else {
          visibleBoxes.push(box);
        }
      }
    }
    if (command) {
      const next = canvas.querySelector<SVGElement>('[data-do="' + CSS.escape(command) + '"]');
      (next ?? canvas).focus({ preventScroll: true });
    }
  });
  const push = (opener = document.activeElement ?? undefined) => {
    const entry = { view: view(), scroll: panel?.scrollTop ?? 0, opener,
      returnKey: opener?.getAttribute('data-return-key') ?? undefined };
    setBack(stack => [...stack.slice(-79), entry]);
  };
  const restore = () => {
    const previous = back().at(-1);
    if (!previous) return;
    setBack(stack => stack.slice(0, -1));
    setView(previous.view);
    setDraft(previous.view.query);
    requestAnimationFrame(() => {
      if (panel) panel.scrollTop = previous.scroll;
      if (previous.opener instanceof HTMLElement && previous.opener.isConnected) previous.opener.focus({ preventScroll: true });
      else if (previous.returnKey) {
        (root?.querySelector<HTMLElement>('[data-return-key="' + CSS.escape(previous.returnKey) + '"]') ?? canvas)?.focus({ preventScroll: true });
      }
      else if (previous.view.panel) panel?.querySelector<HTMLElement>('button')?.focus({ preventScroll: true });
      else if (previous.opener instanceof SVGElement) {
        const command = previous.opener.getAttribute('data-do') ?? '';
        (canvas?.querySelector<SVGElement>('[data-do="' + CSS.escape(command) + '"]') ?? canvas)?.focus({ preventScroll: true });
      } else canvas?.focus({ preventScroll: true });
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
    setHeld(snapshot());
    setSearch(true);
  };
  const setQuery = () => {
    if (view().query !== draft()) push();
    patch({ query: draft(), focus: undefined, event: undefined, inside: false });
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
      query: '', focus: undefined, event: undefined, inside: false });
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
  const onSearchKey = (event: KeyboardEvent) => {
    if (event.key === 'Escape') {
      event.preventDefault();
      if (showSearch()) closeSearch();
      else restore();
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
    push();
    patch({ lens: view().lens === lens ? 'runs' : lens, focus: undefined, event: undefined, inside: false });
  };
  const group = (name: string, lens = view().lens, inside = true, opener?: Element) => {
    push(opener);
    patch({ focus: { lens, key: name }, inside, event: undefined, bundle: undefined, panel: true });
    if (panel) panel.scrollTop = 0;
  };
  const pick = (id: string, opener?: Element, showPanel = true) => {
    const r = visible().find(m => m.id === id);
    if (!r) return;
    push(opener);
    patch({ event: id, bundle: undefined, panel: showPanel || view().panel, focus: { lens: view().lens, key: key(r, view().lens) }, inside: true });
  };
  const openBundle = (ids: readonly string[]) => {
    if (ids.length === 1) { pick(ids[0]); return; }
    push();
    patch({ bundle: ids, event: undefined, panel: true, inside: false });
    if (panel) panel.scrollTop = 0;
  };
  const command = (target: Element) => {
    const dot = target.closest('[data-i]')?.getAttribute('data-i');
    if (dot) { pick(dot, undefined, false); return; }
    const cmd = target.closest('[data-do]')?.getAttribute('data-do');
    if (cmd?.startsWith('group:')) group(cmd.slice(6), view().lens, true, target.closest('[data-do]') ?? undefined);
    else if (cmd?.startsWith('follow:task:')) group(cmd.slice(12), 'task', false, target.closest('[data-do]') ?? undefined);
    else if (cmd === 'surface') patch({ inside: false, event: undefined });
  };
  const zoom = (by: number) => {
    push();
    if (by === 0) { patch({ z: 1, cx: .5, cy: .5 }); return; }
    const z = clamp(view().z * by, 1, 8), edge = .5 / z;
    patch({ z, cx: clamp(view().cx, edge, 1 - edge), cy: clamp(view().cy, edge, 1 - edge) });
  };
  const period = () => {
    push();
    const span = periods[(periods.indexOf(view().span) + 1) % periods.length];
    patch({ span, from: clamp(view().from + view().span - span, 0, windowMs - span) });
  };
  const moveTime = (by: number) => {
    push();
    patch({ from: clamp(view().from + view().span * by, 0, windowMs - view().span) });
  };
  const freeze = () => {
    if (frozen()) {
      setFrozen(null);
      feed.reload();
    } else if (snapshot()) {
      const current = snapshot();
      closeSearch();
      setFrozen(current);
    }
  };
  const freshness = () => {
    if (frozen()) return 'Paused';
    if (feed.error || feed.stale || feed.restored || !snapshot()?.sources.some(s => s.state !== 'unavailable') || clock() - snapshot()!.at > 60_000) return 'Freshness unknown';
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
  return <section class="atlas" aria-label="Atlas" ref={el => { root = el; }} onKeyDown={e => {
    if (e.defaultPrevented) return;
    if (e.key === '/' && !(e.target instanceof HTMLInputElement)) {
      e.preventDefault();
      root?.querySelector<HTMLInputElement>('input[type="search"]')?.focus();
      openSearch();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      if (showSearch()) closeSearch();
      else restore();
    }
  }}>
    <div class="atlas-top">
      <Button cls={!back().length ? 'atlas-hidden' : undefined} label="Back" icon="arrow-left" iconOnly kind="quiet" disabledReason={!back().length ? 'No previous selection' : undefined} onClick={restore} />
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
              if (!view().query && v) push();
              patch({ query: v, focus: undefined, event: undefined, inside: false });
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
          <Button label="Zoom out" icon="minus" iconOnly kind="quiet" onClick={() => zoom(2 / 3)} />
          <Button label={+view().z.toFixed(1) + '×'} name="Fit map" kind="quiet" onClick={() => zoom(0)} />
          <Button label="Zoom in" icon="plus" iconOnly kind="quiet" onClick={() => zoom(1.5)} />
          <Button cls="atlas-drawer" label="Observations" icon="list" iconOnly kind="quiet" expanded={view().panel}
            onClick={() => { patch({ panel: !view().panel }); if (view().panel) requestAnimationFrame(() => panel?.querySelector<HTMLElement>('button')?.focus()); }} />
        </div>
        <div class="atlas-map" aria-label="Event map" tabindex={0} data-zoomed={view().z > 1} ref={el => { canvas = el; }}
          onClick={e => {
            if (!gesture?.moved && e.target instanceof Element) command(e.target);
            gesture = undefined;
          }}
          onKeyDown={e => {
            if (e.target instanceof Element && e.target.closest('[data-do]') && (e.key === 'Enter' || e.key === ' ')) {
              e.preventDefault(); if (e.key === 'Enter') command(e.target);
            }
          }}
          onKeyUp={e => {
            if (e.target instanceof Element && e.target.closest('[data-do]') && e.key === ' ') {
              e.preventDefault(); command(e.target);
            }
          }}
          onPointerDown={e => {
            if (!e.isPrimary || e.button !== 0) return;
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
            patch({ cx: clamp(gesture.cx - dx / (size().width * z), edge, 1 - edge),
              cy: clamp(gesture.cy - dy / (size().height * z), edge, 1 - edge) });
          }}
          onPointerCancel={() => { gesture = undefined; }} />
      </div>
      <aside class="atlas-detail" aria-label="Observations">
        <div class="atlas-heading">
          <div class="atlas-heading-line">
            <h2>{selectedHeading()}</h2>
            <Button cls="atlas-drawer" label="Close observations" icon="x" iconOnly kind="quiet" onClick={() => {
              patch({ panel: false }); root?.querySelector<HTMLElement>('.atlas-lens .atlas-drawer')?.focus();
            }} />
          </div>
          <Show when={selected()} fallback={<Show when={view().focus || view().event || view().bundle}>
            <p>{view().inside ? formatCount(chosen().length) + ' events · ' + formatCount(failures(chosen())) + ' failed'
              : formatCount(chosen().length) + ' of ' + formatCount(visible().length) + ' observations'}</p>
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
            <For each={groups()}>{(g, i) => <>
              <Show when={view().lens === 'runs' && !g.rows[0].run && (i() === 0 || groups()[i() - 1].rows[0].run)}>
                <p class="atlas-separate">Without a run · {groups().filter(g => !g.rows[0].run).reduce((n, g) => n + g.rows.length, 0)}</p>
              </Show>
              <Button cls="atlas-item" kind="quiet" label={g.name} returnKey={'atlas-group:' + g.name} onClick={e => group(g.name, view().lens, true, e.currentTarget as Element)}>
              <i data-family="" class={failures(g.rows) ? 'atlas-failed' : undefined}
                style={{ '--atlas-family-tone': map.tone(g.rows.find(r => r.outcome !== 'error') ?? g.rows[0]) }} aria-hidden="true" /><span>
                <b>{[g.rows.find(r => r.run && r.host)?.host, g.name].filter(Boolean).join(' · ')}</b>
                <small>{[g.rows.find(r => r.task)?.task, g.rows.some(r => r.layer === 'Tools') ? g.rows.filter(r => r.layer === 'Tools').length + ' tools' : '',
                  refusals(g.rows) ? refusals(g.rows) + ' refused' : '', failures(g.rows) ? failures(g.rows) + ' failed' : ''].filter(Boolean).join(' · ')}</small>
              </span><time>{formatCount(g.rows.length)}</time>
            </Button></>}</For>
          }>
            <For each={relatedGroups()}>{entry => <Button cls="atlas-item" label={entry.name} kind="quiet" onClick={() => {
              openBundle(chosen().filter(r => key(r, view().lens) === entry.name).map(r => r.id));
            }}>
              <i aria-hidden="true" /><span><b>{entry.name}</b><small>Within selection</small></span><time>{entry.count}</time>
            </Button>}</For>
            <For each={[...chosen()].reverse()}>{r => <Button cls="atlas-item" kind="quiet" label={action(r)} pressed={view().event === r.id} returnKey={'atlas-event:' + r.id} onClick={e => pick(r.id, e.currentTarget as Element)}>
              <i data-family="" data-outcome={r.outcome} style={{ '--atlas-family-tone': map.tone(r) }} aria-hidden="true" /><span><b>{action(r)}</b><small>{eventMeta(r)}</small></span>
              <time datetime={new Date(r.at).toISOString()}>{utc(r.at)}</time>
            </Button>}</For>
          </Show>
        </div>
      </aside>
    </div>
    <div class="atlas-scale">
      <div class="atlas-keys" role="group" aria-label="Observation sources and time">
        <Button label={formatCount(visible().length) + ' events'} kind="quiet" onClick={() => { push(); patch({ focus: undefined, event: undefined, inside: false, filters: [], query: '' }); setDraft(''); }} />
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
        <Button label="Earlier" icon="arrow-left" iconOnly kind="quiet" onClick={() => moveTime(-1)} />
        <Button label={view().span / 60_000 + 'm'} name="Change time zoom" kind="quiet" onClick={period} />
        <Button label="Later" icon="chevron-right" iconOnly kind="quiet" onClick={() => moveTime(1)} />
        <span class="atlas-spacer" />
        <span class="atlas-window">{utc(start() + view().from)} – {utc(start() + view().from + view().span)} UTC</span>
      </div>
      <Timeline start={start() + view().from} span={view().span} all={visible()} selected={selected()?.id}
        selection={view().focus || view().bundle ? chosen() : []} open={openBundle} move={moveTime} zoom={period} />
      <div class="atlas-keys atlas-sources" role="group" aria-label="Observation source counts">
        <Button label={freshness()} name={frozen() ? 'Resume live' : 'Pause live'} pressed={!!frozen()} kind="quiet" onClick={freeze} />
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
  open: (ids: readonly string[]) => void; move: (by: number) => void; zoom: () => void;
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
      } else if (e.key === '+' || e.key === '-') {
        e.preventDefault(); p.zoom();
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
