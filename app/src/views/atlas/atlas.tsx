import { For, Show, createEffect, createMemo, createSignal, onSettled, useContext } from 'solid-js';
import { Button, SearchBox, glossary } from '../../../../packages/ui/src/index.ts';
import { prefsRead, scopeIds } from '../../prefs.ts';
import { RouteFrameContext, useSearch } from '../../router.ts';
import { useView } from '../../store.ts';
import { Go } from '../project-overview.tsx';
import {
  accepts, action, fields, key, lensLabels, marks, matches, outcomes, sources, value, windowMs,
  type AtlasReply, type Condition, type ConditionField, type Focus, type Lens, type Mark, type Source,
} from './model.ts';
import { createMap } from './map.js';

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

export function Atlas() {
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
  const [back, setBack] = createSignal<{ view: View; scroll: number; opener?: Element }[]>([]);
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
  const map = createMap();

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
    const added = next && previous && next.at > previous.at && !frozen()
      ? next.facts.filter(f => !known.has(f.id) && f.at > previous.at - 20_000).map(f => f.id) : [];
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
  const chosen = createMemo(() => visible().filter(r => matches(r, view().focus)));
  const selected = createMemo(() => visible().find(r => r.id === view().event));
  const groups = createMemo(() => Object.entries(Object.groupBy(visible(), r => key(r, view().lens)))
    .flatMap(([name, rows]) => rows ? [{ name, rows }] : [])
    .sort((a, b) => Number(!!b.rows[0].run) - Number(!!a.rows[0].run) || refusals(b.rows) - refusals(a.rows) || failures(b.rows) - failures(a.rows) ||
      b.rows.length - a.rows.length || a.name.localeCompare(b.name, 'en', { numeric: true })));
  const selectedHeading = () => {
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
      layoutKey: JSON.stringify([state.query, state.filters]),
    });
  });

  // Replacing the SVG after an update must keep keyboard focus on the same group.
  createEffect(art, svg => {
    if (!canvas) return;
    const focus = document.activeElement;
    const command = focus && canvas.contains(focus) ? focus.getAttribute('data-do') : undefined;
    canvas.innerHTML = svg;
    if (command) {
      const next = canvas.querySelector<SVGElement>('[data-do="' + CSS.escape(command) + '"]');
      (next ?? canvas).focus({ preventScroll: true });
    }
  });
  const push = () => {
    const entry = { view: view(), scroll: panel?.scrollTop ?? 0, opener: document.activeElement ?? undefined };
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

  const choices = createMemo(() => {
    const f = field();
    if (!f) return [
      ...fieldKeys.map(k => ({ id: k, label: fields[k], select: () => { setField(k); setDraft(''); setActiveChoice(-1); } })),
      ...popular('tool', 4),
    ];
    return popular(f, 60);
  });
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
  const group = (name: string, lens = view().lens, inside = true) => {
    push();
    patch({ focus: { lens, key: name }, inside, event: undefined, panel: true });
    if (panel) panel.scrollTop = 0;
  };
  const pick = (id: string) => {
    const r = visible().find(m => m.id === id);
    if (!r) return;
    push();
    patch({ event: id, panel: true, focus: { lens: view().lens, key: key(r, view().lens) }, inside: true });
  };
  const command = (target: Element) => {
    const dot = target.closest('[data-i]')?.getAttribute('data-i');
    if (dot) { pick(dot); return; }
    const cmd = target.closest('[data-do]')?.getAttribute('data-do');
    if (cmd?.startsWith('group:')) group(cmd.slice(6));
    else if (cmd?.startsWith('follow:task:')) group(cmd.slice(12), 'task', false);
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
      <Button label="Back" icon="arrow-left" iconOnly kind="quiet" disabledReason={!back().length ? 'No previous selection' : undefined} onClick={restore} />
      <div class="atlas-finder" onFocusOut={e => {
        if (!(e.relatedTarget instanceof Node) || !e.currentTarget.contains(e.relatedTarget)) closeSearch();
      }}>
        <For each={view().filters}>{c => <div class="atlas-condition">
          <Button label={(c.exclude ? 'Exclude ' : '') + c.value} kind="quiet" onClick={() => toggleCondition(c)} />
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
        <Button label={glossary.resetHistory.label} icon="rotate-ccw" iconOnly kind="quiet" onClick={() => {
          push(); setView(overview); setDraft(''); closeSearch();
        }} />
        <Show when={showSearch()}>
          <div id={searchId} class="atlas-suggestions" role="grid" aria-label="Event search">
            <Show when={field()}>{f => <Button label={fields[f()]} kind="quiet" icon="arrow-left" onClick={() => { setField(undefined); setDraft(''); }} />}</Show>
            <For each={choices()}>{(choice, i) => <div role="row" class={activeChoice() === i() ? 'active' : undefined}>
              <div role="gridcell" id={'atlas-option-' + i()}>
                <Button label={choice.label} kind="quiet" onClick={() => {
                  root?.querySelector<HTMLInputElement>('input[type="search"]')?.focus({ preventScroll: true });
                  choice.select();
                }}><span>{choice.label}</span><Show when={'count' in choice}><small>{formatCount((choice as { count: number }).count)}</small></Show></Button>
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
        <div class="atlas-map" aria-label="Event map" tabindex={0} ref={el => { canvas = el; }}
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
          <Show when={selected()} fallback={<Show when={view().focus || view().event}>
            <p>{formatCount(chosen().length)} events · {formatCount(failures(chosen()))} failed</p>
            <Show when={view().event}><p>Selected event is outside the current view.</p></Show>
          </Show>}>{r => <>
            <p>{r().layer}{r().route ? ' · ' + r().route : ''}</p>
            <strong class="atlas-outcome" data-outcome={r().outcome}>
              {[outcomes[r().outcome]?.name ?? 'Unknown', r().fact.status, r().fact.reason].filter(v => v != null && v !== 'none').join(' · ')}
            </strong>
            <p class="atlas-interval">
              {r().s !== undefined ? utc(r().s!, 3) + ' → ' : ''}{utc(r().at, 3)} UTC
              <Show when={r().ms !== undefined}><b>{Number(r().ms!.toFixed(2))} ms</b></Show>
            </p>
            <div class="atlas-links">
              <Show when={r().fact.taskCode}>{code => <Go retainSource to={'/tasks/' + enc(code())}>{code()}</Go>}</Show>
              <Show when={r().fact.sessionId}>{id => <Go retainSource to={'/conversations/' + enc(id())}>Conversation</Go>}</Show>
              <Show when={r().fact.experimentId}>{id => <Go retainSource to={'/lab/' + enc(r().experiment ?? id())}>{r().experiment ?? 'Lab'}</Go>}</Show>
              <Show when={r().fact.pipelineRunId}>{id => <Go retainSource to={'/atlas?pipelineRun=' + enc(id())}>Pipeline run</Go>}</Show>
              <Show when={r().fact.pipelineStepId}>{id => <Go retainSource to={'/atlas?step=' + enc(id())}>Pipeline step</Go>}</Show>
              <Show when={r().fact.pipelineId && r().fact.projectId}><Go retainSource to={'/projects/' + enc(r().fact.projectId!) +
                '/pipelines/' + enc(r().fact.pipelineId!)}>Pipeline</Go></Show>
              <Show when={r().run}><Button label={r().run!} kind="quiet" onClick={() => group(r().run!, 'runs')} /></Show>
            </div>
          </>}</Show>
        </div>
        <div class="atlas-items" ref={el => { panel = el; }}>
          <Show when={view().focus || view().event} fallback={
            <For each={groups()}>{(g, i) => <>
              <Show when={view().lens === 'runs' && !g.rows[0].run && (i() === 0 || groups()[i() - 1].rows[0].run)}>
                <p class="atlas-separate">Without a run · {groups().filter(g => !g.rows[0].run).reduce((n, g) => n + g.rows.length, 0)}</p>
              </Show>
              <Button cls="atlas-item" kind="quiet" label={g.name} onClick={() => group(g.name)}>
              <i class={failures(g.rows) ? 'atlas-failed' : undefined} aria-hidden="true" /><span>
                <b>{[g.rows.find(r => r.run && r.host)?.host, g.name].filter(Boolean).join(' · ')}</b>
                <small>{[g.rows.find(r => r.task)?.task, g.rows.some(r => r.layer === 'Tools') ? g.rows.filter(r => r.layer === 'Tools').length + ' tools' : '',
                  refusals(g.rows) ? refusals(g.rows) + ' refused' : '', failures(g.rows) ? failures(g.rows) + ' failed' : ''].filter(Boolean).join(' · ')}</small>
              </span><time>{formatCount(g.rows.length)}</time>
            </Button></>}</For>
          }>
            <For each={[...chosen()].reverse()}>{r => <Button cls="atlas-item" kind="quiet" label={action(r)} pressed={view().event === r.id} onClick={() => pick(r.id)}>
              <i data-outcome={r.outcome} aria-hidden="true" /><span><b>{action(r)}</b><small>{eventMeta(r)}</small></span>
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
        selection={view().focus ? chosen() : []} pick={pick} move={moveTime} zoom={period} />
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
  pick: (id: string) => void; move: (by: number) => void; zoom: () => void;
}) {
  const positions = [0, .25, .5, .75, 1];
  const bins = createMemo(() => Object.entries(Object.groupBy(p.all, r => clamp(Math.floor(120 * (r.at - p.start) / p.span), 0, 119))));
  const trail = createMemo(() => {
    const groups = new Map<number, Mark[]>();
    for (const row of p.selection) {
      const bucket = Math.floor(30 * (row.at - p.start) / p.span);
      const list = groups.get(bucket) ?? [];
      list.push(row);
      groups.set(bucket, list);
    }
    return [...groups].map(([bucket, rows]) => ({
      bucket, count: rows.length,
      mark: rows.find(r => r.id === p.selected) ?? rows.find(r => r.outcome === 'refused' || r.outcome === 'error') ?? rows[0],
    }));
  });
  return <>
    <Show when={trail().length}>
      <div class="atlas-trail" aria-label="Events in selection">
        <For each={trail()}>{g => <span style={{ left: clamp(100 * (g.mark.at - p.start) / p.span, 2, 98) + '%' }}>
          <Button kind="quiet" cls="atlas-trail-mark" label={String(g.count)} name={utc(g.mark.at) + ' · ' + action(g.mark)} pressed={g.mark.id === p.selected} onClick={() => p.pick(g.mark.id)} />
        </span>}</For>
      </div>
    </Show>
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
