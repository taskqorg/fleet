// Schedule uses the same catalog, filters and editor on both routes.
import { createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import { Button, catalogTimeLabels, Choice, createDraft, DataTable, Disclosure, duration, Empty, ErrorBanner, GroupHeader, Icon, LiveChevron, money, PickMenu, ShellActions, Skeleton, TextField, timeOf, utcExact } from '../../../packages/ui/src/index.ts';
import { op, writeOnce, type Ops } from '../api.ts';
import { prefs } from '../prefs.ts';
import { useLocation, useSearch } from '../router.ts';
import { useOp, useView } from '../store.ts';
import { returningProblemTitle } from './problem-signals.ts';
import { HistorySearch, type SearchChoice } from './history-search.tsx';
import { ScheduleEditor, ScheduleQuickInterval, initialSchedule, scheduleTiming, type ScheduleDraft } from './schedule-editor.tsx';

export type ScheduleRow = Ops['schedule_view']['reply']['rows'][number];
type Row = ScheduleRow;
type History = NonNullable<Ops['schedule_view']['reply']['history']>;
type Run = History['runs'][number];
type View = 'Overview' | 'History' | 'Actions' | 'Agent';
const stateWord = { ok: 'On time', late: 'Late', failed: 'Failed', paused: 'Paused', unknown: 'Unknown' };
const sourceCause = { authorization: 'Read authorization unavailable', unavailable: 'Source unavailable', unreadable: 'Timer response unreadable' };
const resultWords: Record<string, string> = { failure: 'Failed', failed: 'Failed', timed_out: 'Timed out', action_required: 'Action required',
  success: 'Passed', succeeded: 'Completed', skipped: 'Skipped', cancelled: 'Cancelled', queued: 'Queued', preparing: 'Preparing',
  running: 'Running', completed: 'Completed', unknown: 'Unknown', in_progress: 'Running' };
const failed = (r: Run) => ['failure', 'failed', 'timed_out', 'action_required', 'startup_failure'].includes(r.state);
const passed = (r?: Run) => ['success', 'succeeded', 'completed'].includes(r?.state ?? '');
const result = (r: Run) => (resultWords[r.state] ?? 'Unknown') + (r.observation === 'unconfirmed' ? ' · Unconfirmed' : '');
const utcDate = (value?: string, showZone = true) => {
  const t = timeOf(value);
  return t == null ? '—' : showZone ? utcExact(t) : utcExact(t).slice(0, -4);
};
const reason = (r: Row) => r.reason?.text ?? ({ failed: 'Failure details unavailable', late: 'Expected check is overdue', unknown: 'Observation unavailable' } as const)[r.state as 'failed' | 'late' | 'unknown'];
const rank = (r: Row) => r.state === 'failed' ? 0 : r.state === 'late' ? 1 :
  r.state === 'unknown' && r.reason?.revision === r.revision &&
    (r.reason?.kind === 'required_check_missed' || r.reason?.kind === 'actionable_problem') ? 2 : 3;
const returning = 'Returning problems';
const systemTimers = 'Timers of the operating system';
const triggerGroup = (r: Row) => r.system ? systemTimers : r.group === 'returning' ? returning :
  r.group === 'next' ? 'Once' : r.group === 'change' ? 'On change' : r.group === 'notify' ? 'On event' :
    r.group === 'outside' ? 'Outside Fleet' : r.timing?.when === 'manual' ? 'On demand' : 'Recurring';
const group = (r: Row) => r.state === 'paused' ? 'Paused' : rank(r) < 3 ? 'Needs a look' : triggerGroup(r);
const checks = (r: Row) => r.nextCheck || r.group === 'change';
const nextTime = (r: Row, date: ReturnType<typeof catalogTimeLabels>['format']) => {
  if (r.state === 'paused') return 'Paused';
  if (r.state === 'late' && r.reason?.dueAt) return 'Due ' + date(r.reason.dueAt);
  if (r.nextAt) return (checks(r) ? 'Check ' : '') + date(r.nextAt);
  if (r.group === 'notify') return 'On event';
  if (r.timing?.when === 'manual') return 'On demand';
  if (r.group === 'next' && r.lastAt) return '—';
  return 'Time unknown';
};
const groups = ['Needs a look', 'On change', 'Recurring', 'On event', 'On demand', returning, 'Once', 'Outside Fleet', systemTimers, 'Paused'];
const rowName = (r: Row) => r.group === 'returning' ? returningProblemTitle(r.name) || r.problemCode || r.name : r.name;
const rowProject = (r: Row) => r.projectId || 'System';
const cadence = (r: Row, timeZone: string) => {
  if (r.timing?.when === 'at') return 'Once';
  const zone = r.timing?.dailyZone ?? (r.source === 'GitHub' && r.group === 'repeating' ? 'UTC' : undefined);
  return zone === timeZone ? r.when.replace(' ' + zone, '') : r.when;
};
const availableFilters = {
  Health: (r: Row) => stateWord[r.state],
  Trigger: triggerGroup,
  Target: (r: Row) => r.target || r.does,
  'Last result': (r: Row) => r.lastResult ? result(r.lastResult) : r.lastAt ? 'Woke' : 'No records',
};
type Field = keyof typeof availableFilters;
type Term = { field: Field; value: string; exclude?: boolean };
const fields = Object.keys(availableFilters) as Field[];

function restoreFocus(el?: HTMLElement, fallback?: () => HTMLElement | null, scroll?: number) {
  requestAnimationFrame(() => {
    const target = el?.isConnected ? el : fallback?.();
    if (scroll !== undefined) target?.closest('.pw-facet > .detail, .work-route')?.scrollTo({ top: scroll });
    target?.focus({ preventScroll: true });
  });
}

export function Schedule(props: { project?: string }) {
  const [, go] = useLocation();
  const search = useSearch();
  const project = createMemo(() => props.project ?? new URLSearchParams(search()).get('project') ?? '');
  const scope = () => ({ projectId: project() || undefined });
  const read = useView('schedule_view', scope);
  const outside = useOp('schedule_outside', scope, { liveObservation: true });
  const currentOutside = () => outside.error || outside.stale || outside.restored ? undefined : outside.data;
  const unavailableSources = () => currentOutside()?.unavailableSources ?? [];
  const projects = useOp('project_list', {});
  const all = createMemo(() => {
    const rows = [...(read.data?.rows ?? []), ...(currentOutside()?.rows ?? [])];
    return [...new Map(rows.map(r => [r.id, r])).values()];
  });

  const [paused, setPaused] = createSignal(false);
  const [systemOpen, setSystemOpen] = createSignal(false);
  const [returningOpen, setReturningOpen] = createSignal<boolean>();
  const times = createMemo(() => catalogTimeLabels(prefs.value.timezone || undefined));
  const [selected, select] = createSignal('');
  const [text, setText] = createSignal('');
  const [terms, setTerms] = createSignal<Term[]>([]);
  const [offers, setOffers] = createSignal(false);
  const [field, setField] = createSignal<Field>();
  const [editingTerm, editTerm] = createSignal<Term>();
  const [editor, setEditor] = createSignal<{ draft: ScheduleDraft; opener?: HTMLElement; scroll?: number }>();
  const [draftText, setDraftText] = createDraft('schedule:rules', '[]');
  const drafts = createMemo<ScheduleDraft[]>(() => {
    try { return JSON.parse(draftText()) as ScheduleDraft[]; } catch { return []; }
  });
  const rowById = (id: string) => all().find(r => r.id === id);
  const visibleDrafts = () => drafts().filter(d => d.rowId ? rowById(d.rowId)?.canChange : read.data?.canCreate && d.scope === project());
  const [notice, setNotice] = createSignal('');
  let root!: HTMLDivElement;
  const pane = () => root?.closest('.pw-facet > .detail, .work-route');
  const fallback = () => root?.querySelector<HTMLElement>('.schedule-row[aria-expanded=true], .schedule-draft, .schedule-search input') ?? null;
  const launch = (draft?: ScheduleDraft, r?: Row, opener = document.activeElement as HTMLElement) => {
    const d = draft ?? (r ? drafts().find(x => x.rowId === r.id) : undefined) ?? initialSchedule(project(), r);
    setEditor({ draft: d, opener, scroll: pane()?.scrollTop });
    requestAnimationFrame(() => {
      pane()?.scrollTo({ top: 0 });
      root.querySelector<HTMLElement>('.schedule-editor button')?.focus({ preventScroll: true });
    });
  };
  const leave = () => {
    const ctx = editor();
    setEditor(undefined);
    restoreFocus(ctx?.opener, fallback, ctx?.scroll);
  };
  const saveDraft = (draft: ScheduleDraft) => {
    setDraftText(JSON.stringify([draft, ...drafts().filter(d => d.id !== draft.id)]));
    setEditor(undefined);
    pane()?.scrollTo({ top: 0 });
    restoreFocus(undefined, () => root.querySelector('.schedule-draft'));
  };
  const discardDraft = (id: string) => setDraftText(JSON.stringify(drafts().filter(d => d.id !== id)));

  const base = () => all().filter(r => (r.state === 'paused') === paused());
  const matches = (r: Row, except?: Field) => fields.every(f => {
    if (f === except) return true;
    const relevant = terms().filter(t => t.field === f);
    const v = availableFilters[f](r);
    return !relevant.some(t => t.exclude && t.value === v) &&
      (!relevant.some(t => !t.exclude) || relevant.some(t => !t.exclude && t.value === v));
  });
  const tokens = () => text().toLowerCase().trim().split(/\s+/).filter(Boolean);
  const filtered = createMemo(() => {
    const query = tokens();
    return all().filter(r => {
      if (!matches(r)) return false;
      if (field() || !query.length) return true;
      const isReturn = r.group === 'returning';
      const values = [r.name, isReturn ? rowName(r) : undefined, r.target, r.does, r.when, r.problemCode,
        isReturn ? rowProject(r) : r.projectId, r.source, r.setBy, triggerGroup(r), stateWord[r.state], reason(r),
        availableFilters['Last result'](r)];
      return query.every(token => values.some(v => v?.toLowerCase().includes(token)));
    });
  });
  const shown = () => filtered().filter(r => (r.state === 'paused') === paused());
  const returnsOpen = () => returningOpen() ?? !!(tokens().length && !field() || terms().length);
  const closeSearch = () => { setOffers(false); setField(undefined); editTerm(undefined); };
  const resetSelection = () => { select(''); setReturningOpen(undefined); pane()?.scrollTo({ top: 0 }); };
  const changeTerms = (next: Term[]) => { setTerms(next); closeSearch(); resetSelection(); };
  const addTerm = (f: Field, value: string, exclude = false) => {
    setText('');
    changeTerms([...terms().filter(t => t !== editingTerm() && (t.field !== f || t.value !== value)), { field: f, value, exclude }]);
  };
  const suggestions = createMemo<{ heading?: string; rows: SearchChoice[] }[]>(() => {
    if (!field() && !text()) return [{ rows: fields.map(f => ({ key: f, label: f, next: true, select: () => setField(f) })) }];
    return fields.filter(f => !field() || field() === f).map(f => {
      const counts = new Map<string, number>();
      for (const r of base()) if (matches(r, f)) {
        const v = availableFilters[f](r); counts.set(v, (counts.get(v) ?? 0) + 1);
      }
      return { heading: f, rows: [...counts].filter(([v]) => v.toLowerCase().includes(text().toLowerCase())).map(([v, count]) =>
        ({ key: f + ':' + v, label: v, count, select: () => addTerm(f, v), alternate: { include: false, select: () => addTerm(f, v, true) } })) };
    }).filter(g => g.rows.length);
  });
  const entries = createMemo(() => groups.map(name => ({
    name,
    rows: shown().filter(r => group(r) === name).sort((a, b) => name === 'Needs a look' ? rank(a) - rank(b)
      : name === 'Once' || name === returning ? (timeOf(a.nextAt) ?? Infinity) - (timeOf(b.nextAt) ?? Infinity) : 0),
  })));

  const refresh = () => read.refresh();
  const revealFocus = (e: FocusEvent) => {
    const target = e.target;
    if (!(target instanceof HTMLElement) || !target.closest('.schedule-chart')) return;
    requestAnimationFrame(() => {
      if (document.activeElement !== target) return;
      const scroll = pane();
      const search = root.querySelector('.schedule-search');
      if (!scroll || !search) return;
      const viewport = scroll.getBoundingClientRect();
      const top = Math.max(viewport.top, search.getBoundingClientRect().bottom);
      const bottom = viewport.top + scroll.clientHeight;
      const chart = target.closest('.schedule-overview-chart')?.getBoundingClientRect();
      const area = chart && chart.height <= bottom - top ? chart : target.getBoundingClientRect();
      if (area.top < top) scroll.scrollTop += area.top - top;
      else if (area.bottom > bottom) scroll.scrollTop += area.bottom - bottom;
    });
  };
  return <div class="live schedule" data-ui="schedule" ref={root} onFocusIn={revealFocus}>
    <div hidden={!!editor()}>
      <Show when={!editor() && (props.project === undefined || read.data?.canCreate)}>
        <ShellActions>
          <Show when={props.project === undefined}><PickMenu label="Project" icon="folder-open" value={project()}
            options={[[ '', 'All projects' ], ...(projects.data?.projects ?? []).map(p => [String(p.id), String(p.name ?? p.id)] as const)]}
            onChange={p => { resetSelection(); closeSearch(); go('/schedule' + (p ? '?project=' + encodeURIComponent(p) : ''), { replace: true }); }} /></Show>
          <Show when={read.data?.canCreate}><Button label="New rule" icon="plus" iconOnly kind="quiet" onClick={() => launch()} /></Show>
        </ShellActions>
      </Show>
      <header class="schedule-search">
        <div class="schedule-filter">
          <HistorySearch label="Schedule" searchLabel="Search schedules…" text={text()} onInput={t => { setText(t); setOffers(true); resetSelection(); }}
            open={offers()} onOpen={() => setOffers(true)} onClose={closeSearch} onFields={() => setField(undefined)}
            onBackspace={() => changeTerms(terms().slice(0, -1))} onEnter={closeSearch} field={field()}
            groups={suggestions()} error={null} retry={() => {}}
            reset={!!(text() || paused() || terms().length)}
            onReset={() => { setText(''); setPaused(false); changeTerms([]); }}
            conditions={terms().map(t => ({
              label: (t.exclude ? 'Exclude ' : '') + t.field + ' · ' + t.value,
              edit: () => { setText(''); editTerm(t); setField(t.field); setOffers(true); },
              remove: () => changeTerms(terms().filter(other => other !== t)),
            }))}
            editing={editingTerm() ? {
              label: editingTerm()!.exclude ? 'Include' : 'Exclude',
              polarity: () => { const t = editingTerm()!; addTerm(t.field, t.value, !t.exclude); },
              remove: () => changeTerms(terms().filter(t => t !== editingTerm())),
            } : undefined} />
        </div>
      </header>
      <div class="schedule-bar schedule-counts">
        <span role="status">{shown().length} {shown().length === 1 ? 'rule' : 'rules'}</span>
        <Button kind="quiet" label={'Paused ' + filtered().filter(r => r.state === 'paused').length} pressed={paused()}
          onClick={() => { setPaused(!paused()); resetSelection(); closeSearch(); }} />
        <span>{times().zone}</span>
      </div>
      <Show when={unavailableSources().length}>
        <ErrorBanner text={'Server timers · ' + unavailableSources().map(s => s.source + ': ' + (sourceCause[s.cause] ?? sourceCause.unavailable)).join(' · ')} />
      </Show>
      <Show when={notice()}><p role="status">{notice()}</p></Show>
      <For each={visibleDrafts()}>{draft => <div class="schedule-saved">
        <Button label={draft.value.name} cls="schedule-draft" kind="quiet" onClick={e => launch(draft, undefined, (e.currentTarget as HTMLElement | null) ?? undefined)}>
          <span class="muted">Draft</span> <strong>{draft.value.name}</strong> <span>{scheduleTiming(draft.value)}</span>
        </Button>
        <Button label="Discard" kind="quiet" onClick={() => { discardDraft(draft.id); restoreFocus(undefined, fallback); }} />
      </div>}</For>
      <Show when={read.data} fallback={read.error ? <ErrorBanner text="The schedule is unavailable." onRetry={read.reload} /> : <Skeleton rows={5} />}>
        <Show when={!project() && !paused() && !text() && !terms().length}>
          <For each={read.data?.waitingBots ?? []}>{bot => <Disclosure cls="schedule-waiting" summary={<>{bot.botName} is paused · {bot.requests.length} {bot.requests.length === 1 ? 'request' : 'requests'} waiting</>}>
            <For each={bot.requests}>{request => <p>{request}</p>}</For>
            <a href={'/library/bots/' + encodeURIComponent(bot.botCode)}>Open bot</a>
          </Disclosure>}</For>
        </Show>
        <div class="schedule-columns" aria-hidden="true"><span>Rule</span><span>Target</span><span>Trigger</span><span>Last run / wake</span><span>Next</span></div>
        <For each={groups}>{name => {
          const rows = () => entries().find(g => g.name === name)?.rows ?? [];
          const disclosure = name === returning || name === systemTimers;
          const groupOpen = name === returning ? returnsOpen : systemOpen;
          const toggle = () => {
            if (name === returning) setReturningOpen(!returnsOpen());
            else setSystemOpen(!systemOpen());
            select('');
          };
          return <Show when={rows().length}>
          <section class={['schedule-group', { 'schedule-returns': name === returning }]} aria-label={name}>
            <Show when={disclosure} fallback={<h2>{name} <span>{rows().length}</span></h2>}>
              <GroupHeader label={name} count={rows().length} open={groupOpen()} onToggle={toggle} icon="clock"
                trailing={name === returning ? <time datetime={rows()[0]?.nextAt}>{times().format(rows()[0]?.nextAt)}</time> : undefined} />
            </Show>
            <Show when={!disclosure || groupOpen()}>
              <For each={rows().map(row => row.id)}>{id => {
                const r = () => rowById(id)!;
                let opener!: HTMLDivElement;
                let beforeOpen: number | undefined;
                const expanded = () => selected() === id;
                const close = () => { select(''); restoreFocus(opener.querySelector('button') ?? undefined, fallback, beforeOpen); };
                return <div ref={opener} onKeyDown={e => {
                  if (e.defaultPrevented || e.key !== 'Escape' || !expanded() || !(e.target as HTMLElement).closest('.schedule-row')) return;
                  e.stopPropagation(); close();
                }}>
                  <Button label={rowName(r())} kind="quiet" cls="schedule-row schedule-columns" expanded={expanded()}
                    onClick={() => {
                      if (expanded()) { close(); return; }
                      beforeOpen = pane()?.scrollTop;
                      select(id);
                      requestAnimationFrame(() => {
                        const bottom = opener.getBoundingClientRect().bottom;
                        if (bottom > (pane()?.getBoundingClientRect().bottom ?? Infinity)) opener.querySelector('button')?.scrollIntoView({ block: 'start' });
                      });
                    }}>
                    <span class="schedule-name"><LiveChevron /><span><strong class={r().group === 'returning' ? 'clamp' : undefined}>{rowName(r())}</strong>
                      <Show when={r().group === 'returning'}><small>{r().problemCode} · {rowProject(r())}</small></Show>
                      <Show when={reason(r())}><small class={'schedule-' + r().state}>{reason(r())}</small></Show></span></span>
                    <span class="schedule-target">{r().source === 'GitHub' ? r().source : r().target || (r().group === 'returning' ? '—' : r().does)}</span>
                    <span class="schedule-cadence"><Show when={r().timing?.ifChanged.length && r().timing?.when !== 'daily' && r().timing?.when !== 'manual'} fallback={r().group === 'returning' ? '' : cadence(r(), times().zone) || '—'}>
                      <Show when={r().timing?.when === 'at'}>Once · </Show>
                      {r().timing!.ifChanged.map(k => k.charAt(0).toUpperCase() + k.slice(1)).join(', ')}
                      <Show when={r().timing?.everyMs}><small class="schedule-change-interval">· {duration(r().timing!.everyMs! / 1000).text}</small></Show>
                    </Show></span>
                    <span class="schedule-result"><b class={r().state === 'ok' && r().lastResult && failed(r().lastResult!) ? 'schedule-failed'
                        : r().state === 'ok' && passed(r().lastResult) ? 'schedule-completed' : 'schedule-' + r().state}><Show when={r().state === 'ok' && passed(r().lastResult)}><Icon name="check" /> </Show>{r().state !== 'ok' ? stateWord[r().state] : r().lastResult ? result(r().lastResult!) : r().lastAt ? r().readOnlyTarget || r().source === 'Server timer' ? 'Ran' : 'Woke' : '—'}</b>
                      <Show when={r().lastResult?.at || r().lastAt}><time datetime={r().lastResult?.at || r().lastAt} title={r().lastResult?.at || r().lastAt}>{times().format(r().lastResult?.at || r().lastAt)}</time></Show></span>
                    <span class="schedule-next" title={r().nextAt}>{nextTime(r(), times().format)}</span>
                  </Button>
                  <Show when={expanded()}><ScheduleDetails row={r} project={project()} close={close}
                    edit={value => launch(value, r())} draft={drafts().find(d => d.rowId === id)}
                    saveDraft={saveDraft} changed={async (status, wasPaused) => {
                      setNotice(status);
                      await refresh();
                      const updated = rowById(id);
                      if (!updated) { close(); return; }
                      if (wasPaused !== undefined) {
                        setPaused(wasPaused); setText(''); changeTerms([]); select(id);
                        restoreFocus(undefined, fallback);
                      }
                    }} /></Show>
                </div>;
              }}</For>
            </Show>
          </section>
        </Show>; }}</For>
        <Show when={!shown().length}><Empty text="No matching rules" /></Show>
        <Show when={!currentOutside() && !outside.error}><Skeleton rows={2} /></Show>
        <Show when={outside.error}><ErrorBanner text="The entries outside Fleet could not be read." onRetry={outside.reload} /></Show>
        <Show when={currentOutside()?.note}>{note => <p class="muted">{note()}</p>}</Show>
        <Show when={props.project === undefined && !!read.data?.passes}>
          <p class="muted">{read.data?.passes} internal passes</p>
        </Show>
      </Show>
    </div>
    <Show when={editor()} keyed>{ctx => <ScheduleEditor draft={ctx.draft} current={() => ctx.draft.rowId ? rowById(ctx.draft.rowId) : undefined}
      canCreate={!!read.data?.canCreate} cancel={leave} save={saveDraft} applied={async (id, title) => {
        discardDraft(id); setNotice(title + ' saved'); leave(); await refresh();
      }} />}</Show>
  </div>;
}

function ScheduleDetails(p: { row: () => Row; project: string; close: () => void; edit: (draft?: ScheduleDraft) => void; draft?: ScheduleDraft; saveDraft: (d: ScheduleDraft) => void;
  changed: (text: string, paused?: boolean) => Promise<void> }) {
  const r = p.row;
  const [, go] = useLocation();
  const [view, setView] = createSignal<View>('Overview');
  const [back, setBack] = createSignal<View>('Overview');
  const [runId, setRunId] = createSignal('');
  const [comparison, setComparison] = createSignal<string[]>([]);
  const [day, setDay] = createSignal('');
  const [failedOnly, setFailedOnly] = createSignal(false);
  const [confirm, setConfirm] = createSignal(false);
  const [busy, setBusy] = createSignal(false);
  const [feedback, setFeedback] = createSignal('');
  const [ask, setAsk] = createDraft(() => view() === 'Agent' ? 'schedule:ask:' + r().id + ':' + runId() : undefined);
  let root!: HTMLDivElement;
  let runOpener: HTMLElement | undefined, viewOpener: HTMLElement | undefined;
  let deleteTimer: ReturnType<typeof setTimeout> | undefined;
  onCleanup(() => clearTimeout(deleteTimer));
  const isGit = () => r().source === 'GitHub';
  const scoped = () => ({ projectId: p.project || undefined, entryId: r().id });
  const internal = useView('schedule_view', () => r().hasHistory && !isGit() ? scoped() : null);
  const external = useOp('schedule_outside', () => r().hasHistory && isGit() ? scoped() : null);
  const gitJobs = (id: () => string) => useOp('schedule_outside', () => isGit() && view() === 'History' && id()
    ? { ...scoped(), runId: id() } : null);
  const jobs = gitJobs(runId), compareFirst = gitJobs(() => comparison()[0] ?? ''), compareSecond = gitJobs(() => comparison()[1] ?? '');
  const history = () => isGit() ? external.data?.history : internal.data?.history;
  const quickDraft = createMemo(() => p.draft ?? initialSchedule(p.project, r()));
  const error = () => isGit() ? external.error : internal.error;
  const run = () => history()?.runs.find(v => v.id === runId());
  const editRule = () => {
    const selected = run(), draft = quickDraft();
    const reference = selected ? selected.open ?? selected.id : undefined;
    if (view() === 'Agent') {
      p.edit({ ...draft, ask: ask(), reference });
    } else if (reference && reference !== draft.reference) {
      p.edit({ ...draft, ask: '', reference });
    } else {
      p.edit(draft);
    }
  };
  const compareReads = [compareFirst, compareSecond];
  const missingJobStatus = (read: typeof compareFirst) => {
    if (read.error) return 'Unavailable';
    if (!read.data) return 'Loading…';
    const history = read.data.history;
    return history?.complete && !history.jobsUnavailable ? 'Not recorded' : 'Unavailable';
  };
  const jobNames = createMemo(() => [...new Set(compareReads.flatMap(read =>
    read.data?.history?.jobs?.map(job => job.name) ?? []))]);
  const filtered = () => history()?.runs.filter(v => (!failedOnly() || failed(v)) && (!day() || v.at.startsWith(day()))) ?? [];
  const toHistory = (d = '', f = false) => {
    setView('History'); setDay(d); setFailedOnly(f); setRunId(''); setComparison([]);
  };
  const toSecondary = (v: View, el: HTMLElement | undefined) => {
    if (view() === v) { toPrevious(); return; }
    if (view() === 'Overview' || view() === 'History') setBack(view());
    viewOpener = el; setView(v); setFeedback('');
  };
  const toPrevious = () => { setView(back()); setConfirm(false); restoreFocus(viewOpener); };
  const change = async (action: 'pause' | 'run' | 'delete') => {
    const item = r();
    if (!item.canChange || !item.triggerId || item.revision === undefined || busy()) return;
    setBusy(true); setFeedback('');
    const base = { id: item.triggerId, baseRevision: item.revision };
    try {
      if (action === 'pause') {
        await writeOnce('trigger_save', { ...base, settings: { enabled: !item.enabled } }, () => setFeedback('Confirming the save…'));
        await p.changed(item.enabled ? 'Rule paused' : 'Rule resumed', !!item.enabled);
      } else if (action === 'delete') {
        await op('trigger_delete', base); await p.changed('Rule deleted');
      } else {
        const reply = await op('trigger_run', { id: item.triggerId });
        await p.changed(reply.sent ? 'Run requested' : 'Nothing was sent');
      }
    } catch (e) { setFeedback(e instanceof Error ? e.message : 'The operation could not be confirmed.'); }
    finally { setBusy(false); setConfirm(false); }
  };
  const openLocal = (e: MouseEvent & { currentTarget: HTMLAnchorElement }) => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0) return;
    e.preventDefault();
    go(e.currentTarget.href, { retainSource: true, opener: e.currentTarget });
  };
  const links = () => <div class="schedule-actions">
    <Show when={r().open}><a href={r().open} target={isGit() ? '_blank' : undefined} rel={isGit() ? 'noopener noreferrer' : undefined} onClick={e => {
      if (!isGit()) openLocal(e);
    }}>Open source</a></Show>
    <Show when={r().problemCode}><a href={'/problems/' + encodeURIComponent(r().problemCode!)} onClick={openLocal}>Open {r().problemCode}</a></Show>
  </div>;
  return <div class="schedule-detail" ref={root} onKeyDown={e => {
    if (e.key !== 'Escape' || e.defaultPrevented || (e.target as HTMLElement).matches('select, [role=combobox][aria-expanded=true], input[type=datetime-local]')) return;
    e.stopPropagation();
    if (confirm()) { setConfirm(false); restoreFocus(undefined, () => root.querySelector('.schedule-delete')); }
    else if (view() === 'History' && runId()) { setRunId(''); restoreFocus(runOpener); }
    else if (view() === 'Actions' || view() === 'Agent') toPrevious();
    else if (view() === 'History') { setView('Overview'); restoreFocus(undefined, () => root.querySelector('.schedule-actions button')); }
    else p.close();
  }}>
    <div class="schedule-bar">
      <Show when={view() === 'Overview' || view() === 'History'} fallback={<Button label={back()} icon="arrow-left" kind="quiet" onClick={toPrevious} />}>
        <Show when={history()?.runs.length} fallback={<strong>{r().group === 'returning' ? 'Snoozed' : stateWord[r().state]}</strong>}>
          <Choice label="Schedule view" options={[{ id: 'Overview', label: 'Overview' }, { id: 'History', label: 'History' }]}
            value={view()} onChange={v => v === 'History' ? toHistory() : setView('Overview')} />
        </Show>
      </Show>
      <div class="schedule-actions">
        <Show when={view() !== 'Agent' && r().canChange && r().timing}><Button label="Edit" kind="quiet" onClick={editRule} /></Show>
        <Button label="Ask agent" kind="quiet" icon="messages-square" pressed={view() === 'Agent'} onClick={e => toSecondary('Agent', (e.currentTarget as HTMLElement | null) ?? undefined)} />
        <Show when={r().canChange}><Button label="Actions" kind="quiet" pressed={view() === 'Actions'} onClick={e => toSecondary('Actions', (e.currentTarget as HTMLElement | null) ?? undefined)} /></Show>
      </div>
    </div>
    <Show when={view() === 'Overview'}>
      <Show when={r().hasHistory && !history() && !error()}><Skeleton rows={2} /></Show>
      <Show when={error()}><ErrorBanner text="Run history is unavailable." onRetry={isGit() ? external.reload : internal.reload} /></Show>
      <Show when={history()}>{h => <div class={['schedule-overview', { 'schedule-overview-pair': !!h().week }]}>
        <Show when={h().week}><Usage history={h()} /></Show>
        <div class="schedule-overview-chart">
          <span><strong>{stateWord[r().state]}</strong><Show when={r().lastAt}> · Last wake {utcDate(r().lastAt, false)}</Show></span>
          <Chart history={h()} day={day()} open={toHistory} />
        </div>
      </div>}</Show>
      <Disclosure summary="Details"><div class="schedule-info">
        <Show when={r().group !== 'returning'} fallback={
          <>
            <p class="schedule-problem-text">{r().name}</p>
            <span>{rowProject(r())}</span><Show when={r().target}><span>{r().target}</span></Show><span>Returns {utcDate(r().nextAt)}</span>
          </>
        }>
          <span><strong>{r().target || r().does}</strong> · {r().source ?? 'Fleet'}</span>
          <span>{r().timing?.when === 'at' && r().timing?.at ? 'Once at ' + utcDate(r().timing?.at, false) : cadence(r(), 'UTC') || r().does}<Show when={checks(r()) && r().group === 'repeating' && r().timing?.everyMs}>
            {' · Checks every ' + duration(r().timing!.everyMs! / 1000).long}
          </Show></span><Show when={r().projectId}><span>Project {r().projectId}</span></Show>
          <span>{r().setBy ? 'Set by ' + r().setBy : 'Initiator not recorded'}</span>
          <span>Times in UTC</span>
          <span>Last wake {utcDate(r().lastAt, false)}</span>
          <span>Last run {utcDate(history()?.runs[0]?.at || r().lastResult?.at, false)}</span>
          <span>{checks(r()) ? 'Next check' : 'Next'} {r().nextAt ? utcDate(r().nextAt, false) : nextTime(r(), () => 'Time unknown')}</span>
          <span>{r().canChange ? 'Can change' : 'Read only'}<Show when={r().revision !== undefined}> · Revision {r().revision}</Show></span>
          <Show when={r().reason}><span>Observed {utcDate(r().reason?.observedAt, false)}</span></Show>
          <Show when={r().evidence && r().evidence !== r().reason?.text && !/^https?:/.test(r().evidence!)}><span>{r().evidence}</span></Show>
          <Show when={r().reason?.dueAt}><span>Due {utcDate(r().reason?.dueAt, false)}</span></Show>
        </Show>
      </div>{links()}</Disclosure>
    </Show>
    <Show when={view() === 'History' && history()}>
      <Chart history={history()!} day={day()} open={toHistory} />
      <div class="schedule-bar">
        <span role="status">{failedOnly() ? 'Failed · ' : day() ? day() + ' · ' : ''}{filtered().length} of {history()!.runs.length} runs</span>
        <Show when={day() || failedOnly()}><Button label="Show all" kind="quiet" onClick={() => toHistory()} /></Show>
      </div>
      <Show when={r().id === 'workflow:pins.yml' && history()!.runs.length > 1}>
        <div class="schedule-actions">
          <Button label="Compare pins" kind="quiet" pressed={!!comparison().length} onClick={() => setComparison(comparison().length ? [] : history()!.runs.slice(0, 2).map(v => v.id))} />
        </div>
        <Show when={comparison().length}>
          <DataTable label="Compare pin jobs" cls="schedule-job-comparison" keepColumns head={<tr><th scope="col">Job</th>
            <For each={compareReads}>{(read, i) => <th scope="col">
              <PickMenu label={'Run ' + (i() + 1)} icon="clock" value={comparison()[i()]}
                options={history()!.runs.filter(v => v.id !== comparison()[1 - i()]).map(v => [v.id, utcDate(v.at, false)] as const)}
                onChange={value => setComparison(old => value === old[1 - i()] ? old : old.map((key, index) => index === i() ? value : key))} />
              <Show when={missingJobStatus(read) === 'Unavailable'}><small>Jobs unavailable or incomplete</small></Show>
              <Show when={missingJobStatus(read) === 'Loading…'}><small>Loading jobs…</small></Show>
            </th>}</For>
          </tr>}>
            <For each={jobNames()} fallback={<Show when={compareReads.every(read => missingJobStatus(read) === 'Not recorded')}>
              <tr><td colspan={3}>No jobs recorded.</td></tr>
            </Show>}>{name => <tr><th scope="row">{name}</th>
              <For each={compareReads}>{read => <td>
                <For each={read.data?.history?.jobs?.filter(job => job.name === name)}
                  fallback={<span>{missingJobStatus(read)}</span>}>
                  {job => <div><a href={job.open} target="_blank" rel="noopener noreferrer">{resultWords[job.state] ?? 'Unknown'}</a></div>}
                </For>
              </td>}</For>
            </tr>}</For>
          </DataTable>
        </Show>
      </Show>
      <For each={filtered()}>{v => <div>
        <Button label={utcDate(v.at, false)} kind="quiet" cls="schedule-run" expanded={runId() === v.id}
          onClick={e => { runOpener = (e.currentTarget as HTMLElement | null) ?? undefined; setRunId(runId() === v.id ? '' : v.id); }}>
          <span><LiveChevron /> <time>{utcDate(v.at, false)}</time></span><span>{v.host ?? v.session}</span>
          <strong class={failed(v) ? 'schedule-failed' : ''}>{result(v)}</strong>
        </Button>
        <Show when={runId() === v.id}>
          <div class="schedule-run-detail">
            <Show when={v.session}><span>Conversation {v.session}</span></Show>
            <Show when={failed(v)}><span>{v.reason || 'Failure details unavailable'}</span></Show>
            <Show when={v.endedAt}><span>{isGit() ? 'Updated' : 'Finished'} {utcDate(v.endedAt, false)}</span></Show>
            <Show when={v.verdict}><span>{v.verdict === 'true' ? 'No action' : v.verdict === 'false' ? 'Action recorded' : 'No verdict recorded'}</span></Show>
            <Show when={v.attempt}><span>Attempt {v.attempt}</span></Show>
            <Show when={isGit()}><WorkflowJobs history={jobs.data?.history} error={jobs.error} /></Show>
            <Show when={v.open}><a href={v.open} target={isGit() ? '_blank' : undefined} rel={isGit() ? 'noopener noreferrer' : undefined}
              onClick={e => { if (!isGit()) openLocal(e); }}>Open {isGit() ? 'workflow run' : 'execution'}</a></Show>
          </div>
        </Show>
      </div>}</For>
    </Show>
    <Show when={view() === 'Actions'}>
      {links()}
      <div class="schedule-actions">
        <Button label={r().enabled ? 'Pause' : 'Resume'} kind="quiet" busy={busy()} onClick={() => void change('pause')} />
        <Show when={r().enabled}><Button label="Run now" kind="quiet" busy={busy()} onClick={() => void change('run')} /></Show>
        <Show when={confirm()} fallback={<Button cls="schedule-delete" label="Delete…" kind="quiet" onClick={() => {
          setConfirm(true); clearTimeout(deleteTimer); deleteTimer = setTimeout(() => setConfirm(false), 6000);
        }} />}>
          <Button label="Keep" kind="quiet" onClick={() => setConfirm(false)} />
          <Button label="Delete for good" kind="danger" busy={busy()} onClick={() => void change('delete')} />
        </Show>
      </div>
      <Show when={r().canChange && r().timing?.when === 'every' && !!r().timing?.everyMs && r().timing!.everyMs! % 60000 === 0}>
        <ScheduleQuickInterval draft={quickDraft()} edit={p.edit} save={p.saveDraft} />
      </Show>
      <Show when={feedback()}><ErrorBanner text={feedback()} /></Show>
    </Show>
    <Show when={view() === 'Agent'}>
      <TextField label="Request to agent" value={ask()} onChange={setAsk} multiline />
      <Show when={r().canChange && r().timing}><Button label="Preview in editor" kind="quiet" onClick={editRule} /></Show>
      <Button label="Copy request" icon="copy" kind="quiet" onClick={async () => {
        const item = r(), selected = run();
        const isReturn = item.group === 'returning';
        const brief = ['Fleet Schedule · ' + (isReturn ? item.problemCode ?? item.name : item.name),
          isReturn && item.problemCode && item.problemCode !== item.name ? item.name : undefined,
          item.projectId, 'Source · ' + (item.source ?? 'Fleet'),
          item.triggerId && 'Rule ' + item.triggerId + ' · revision ' + item.revision, item.when, item.reason?.text,
          selected && 'Run · ' + (selected.open ?? selected.id) + ' · ' + selected.at + ' · ' + result(selected),
          ask().trim(), 'Verify current access, revision and evidence before acting.'].filter(Boolean).join('\n');
        try { await navigator.clipboard.writeText(brief); setFeedback('Request copied'); }
        catch { setFeedback('Clipboard unavailable'); }
      }} />
      <Show when={feedback()}><span role="status">{feedback()}</span></Show>
    </Show>
  </div>;
}

function WorkflowJobs(p: { history?: History; error?: unknown }) {
  return <Show when={p.history} fallback={p.error ? <p>Jobs unavailable</p> : <Skeleton rows={2} />}>{h =>
    <div class="schedule-jobs">
      <For each={h().jobs ?? []}>{job => <div><a href={job.open} target="_blank" rel="noopener noreferrer">{job.name}</a>
        <strong>{resultWords[job.state] ?? 'Unknown'}</strong></div>}</For>
      <Show when={h().jobsUnavailable}><p>Job observations are incomplete.</p></Show>
      <Show when={!h().jobsUnavailable && !h().jobs?.length}><p>No jobs recorded.</p></Show>
    </div>}
  </Show>;
}

function Chart(p: { history: History; day: string; open: (day?: string, failed?: boolean) => void }) {
  const series = createMemo(() => Array.from({ length: 7 }, (_, i) => {
    const day = new Date(Date.parse(p.history.from) + i * 86400000).toISOString().slice(0, 10);
    const runs = p.history.runs.filter(r => r.at.startsWith(day));
    return { day, count: runs.length, failures: runs.filter(failed).length };
  }));
  const max = () => Math.max(1, ...series().map(p => p.count));
  const failures = () => p.history.runs.filter(failed).length;
  return <div class="schedule-chart">
    <div class="schedule-days">
      <For each={series()}>{point => {
        const count = () => point.count || (p.history.complete ? '0' : '—');
        return <Button kind="quiet" label={point.day} pressed={p.day === point.day}
          disabledReason={!point.count && !p.history.complete ? 'Day unavailable' : undefined}
          name={point.day + ' · ' + count() + ' runs' + (point.failures ? ' · ' + point.failures + ' failed' : '')}
          onClick={() => p.open(p.day === point.day ? '' : point.day)}>
          <span>{count()}</span>
          <span class="schedule-day-bar" aria-hidden="true" style={{ height: point.count / max() * 24 + 'px' }}>
            <Show when={point.failures}><i style={{ height: point.failures / point.count * 100 + '%' }} /></Show>
          </span>
          <span>{Number(point.day.slice(8))}</span>
        </Button>;
      }}</For>
    </div>
    <div class="schedule-bar">
      <small>{p.history.from} – {p.history.through.slice(0, 10)} UTC · {p.history.runs.length} runs{p.history.complete ? '' : ' · Partial coverage'}</small>
      <Show when={failures()}><Button label={failures() + ' failed'} kind="quiet" cls="schedule-failed" onClick={() => p.open('', true)} /></Show>
    </div>
  </div>;
}

function Usage(p: { history: History }) {
  return <div class="schedule-usage">
    <DataTable label="Schedule usage" keepColumns head={<tr><th>Period</th><th>Runs</th><th title="Completed without changes or a message to a person">No action</th>
        <th title="No verdict recorded">Unknown</th><th>Cost</th><th>Model time</th></tr>}>
      <For each={['today', 'yesterday', 'week'] as const}>{key => {
        const u = () => p.history[key];
        return <tr><th scope="row">{{ week: '7 days', today: 'Today', yesterday: 'Yesterday' }[key]}</th>
          <td>{u()?.runs ?? '—'}</td><td>{u()?.noAction ?? '—'}</td><td>{u()?.unknownVerdicts ?? '—'}</td>
          <td>{u()?.subscriptionUsd == null ? '—' : money(u()!.subscriptionUsd!).text}</td>
          <td>{u()?.modelMs == null ? '—' : duration(u()!.modelMs! / 1000).text}</td></tr>;
      }}</For>
    </DataTable>
    <small>Cost · subscription equivalent</small>
  </div>;
}
