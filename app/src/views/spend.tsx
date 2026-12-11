// Spend breakdown and efficiency ("What it bought") screen (FLT-7, docs/designs/fleet-analytics.md).
import { For, Show, createMemo, createSignal } from 'solid-js';
import {
  Button, Choice, ConfigurationComparison, DataTable, DetailSection, Empty, EntityCode, ErrorBanner, GroupControl, Icon, Num,
  ShellStatus, OfflineMarker, Skeleton, SortColHead, Sparkline, StateBadge, count, healthRange, money, states, utcClock, utcDayLabel,
  type CostFigureLike, type StateOf,
} from '../../../packages/ui/src/index.ts';
import { accessGeneration } from '../access.ts';
import { scopeIds, prefsRead } from '../prefs.ts';
import { canonical, useOp, useView } from '../store.ts';
import { hasWorkOrigin, useLocation } from '../router.ts';
import { WorkReturn } from '../work-return.tsx';
import type { Ops } from '../api.ts';
import type { SpendConfigurationSplit, SpendGroupBy, SpendOutcomeAmounts, SpendTopItem } from '../../../contracts/generated/ops.ts';

const WINDOWS = [
  { id: '1', label: 'Today' },
  { id: '7', label: '7d' },
  { id: '30', label: '30d' },
  { id: '90', label: '90d' },
  { id: 'restart', label: 'Since restart' },
] as const;

const GROUP_OPTIONS: readonly (readonly [SpendGroupBy, string])[] = [
  ['purpose', 'Purpose'],
  ['project', 'Project'],
  ['category', 'Category'],
  ['profile', 'Agent'],
  ['model', 'Model'],
  ['host', 'Host'],
  ['bot', 'Bot'],
];

const PURPOSE_LABELS: Record<string, string> = {
  task: 'Tasks',
  lab: 'Lab experiments',
  conversation: 'Conversations',
  system: 'System maintenance',
  other: 'Other',
};

type ShareBasis = 'billed' | 'subscription';
type SortCol = 'label' | 'runs' | 'usd';
const DAY_MS = 86_400_000;
const HOUR_MS = 3_600_000;
const groupOrder = new Intl.Collator(undefined, { numeric: true, sensitivity: 'base' });

export { usdOf } from '../../../packages/ui/src/format.ts';
import { usdOf } from '../../../packages/ui/src/format.ts';

function matchesShareBasis(figure: CostFigureLike, basis: ShareBasis): boolean {
  return figure.currency === 'USD' && (basis === 'subscription'
    ? figure.basis === 'subscription'
    : figure.basis === 'measured' || figure.basis === 'estimated');
}

function shareAmount(cost: readonly CostFigureLike[], basis: ShareBasis): number | null {
  let amount: number | null = null;
  for (const figure of cost) {
    if (figure.value != null && matchesShareBasis(figure, basis)) amount = (amount ?? 0) + figure.value;
  }
  return amount;
}

export function listPriceValue(cost: readonly CostFigureLike[]) {
  return {
    value: cost.some(c => matchesShareBasis(c, 'billed') && c.value != null
      || matchesShareBasis(c, 'subscription') && c.value != null) ? usdOf(cost) : null,
    basis: 'estimated' as const,
    reason: 'No priced USD usage',
  };
}

export function paidSpend(cost: readonly CostFigureLike[]): string {
  const billed = shareAmount(cost, 'billed');
  return `API billed ${billed == null ? 'unavailable' : money(billed).text} · subscriptions, flat`;
}

export function partialTaskCost(cost: readonly CostFigureLike[]): string | undefined {
  return cost.some(c => c.basis === 'unavailable' || c.value == null || c.currency !== 'USD') ? 'Partial pricing' : undefined;
}

export function windowBounds(days: number, restart?: string): { from: string; to: string } {
  const now = new Date();
  if (restart) return { from: restart, to: now.toISOString() };
  const to = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() + 1));
  const from = new Date(to.getTime() - days * DAY_MS);
  return { from: from.toISOString(), to: to.toISOString() };
}

function periodLabel(bounds: { from: string; to: string }, restart: boolean): string {
  const start = new Date(bounds.from);
  const end = new Date(Date.parse(bounds.to) - (restart ? 0 : 1));
  const first = utcDayLabel(start);
  const last = utcDayLabel(end);
  if (restart) return `${first === last ? first + ", " : ""}${healthRange(start.getTime(), end.getTime(), "UTC")} UTC`;
  return first === last ? `${first} UTC` : `${first}–${last} UTC`;
}

/** One value per UTC day of the last `days` days, oldest first, from a spend_summary by:'day' reply (row key YYYY-MM-DD):
 *  a covered day without runs is 0; no reply yet is an empty series (the tile shows no sparkline). */
export function dailySeries(reply: Ops['spend_summary']['reply'] | null | undefined, days: number,
  pick: (row: Ops['spend_summary']['reply']['rows'][number]) => number): number[] {
  if (!reply) return [];
  const byKey = new Map(reply.rows.map(r => [r.key, r]));
  const { to } = windowBounds(days);
  const end = Date.parse(to);
  return Array.from({ length: days }, (_, i) => {
    const row = byKey.get(new Date(end - (days - i) * DAY_MS).toISOString().slice(0, 10));
    return row ? pick(row) : 0;
  });
}

/** A Spend read in the person's focus. */
export function spendRequest(days: number, by: SpendGroupBy = 'purpose'): Ops['spend_summary']['request'] & { window: ReturnType<typeof windowBounds> } {
  const sc = scopeIds();
  const sp = sc.projectIds?.length === 1 && sc.projectIds[0] !== '-' ? sc.projectIds[0] : undefined;
  return {
    window: windowBounds(days), by,
    ...(sp ? { projectId: sp } : {
      ...(sc.projectIds?.length ? { projectIds: sc.projectIds } : {}),
      ...(sc.excludeProjectIds?.length ? { excludeProjectIds: sc.excludeProjectIds } : {}),
    }),
  };
}

function SpendAmount(props: { value?: number | null; hourly?: boolean; partial?: boolean | string }) {
  return <Show when={props.value != null} fallback={<span class="muted" aria-label="USD spend unavailable" data-tip="USD spend unavailable">—</span>}>
    <Num m={{ value: props.value ?? null, basis: 'estimated', partial: typeof props.partial === 'string' ? props.partial : props.partial ? 'Partial pricing' : undefined }} kind="money" />{props.hourly ? '/h' : ''}
  </Show>;
}

function SpendOutcomeSplit(props: { amounts: SpendOutcomeAmounts; label: string }) {
  const rows = () => [
    { label: 'Delivered', value: props.amounts.delivered, coverage: props.amounts.deliveredCoverage },
    { label: 'Not delivered', value: props.amounts.notDelivered, coverage: props.amounts.notDeliveredCoverage },
    { label: 'In flight', value: props.amounts.inFlight, coverage: props.amounts.inFlightCoverage },
  ];
  return <dl class="spend-outcomes" aria-label={props.label}>
    <For each={rows()} keyed={row => row.label}>{row => {
      const coverage = () => {
        const value = row().coverage;
        return value ? `${value.priced.toLocaleString()} of ${value.total.toLocaleString()} executions fully priced` : undefined;
      };
      return <div><dt>{row().label}</dt><dd>
        <SpendAmount value={row().value} partial={coverage()} />
        <Show when={coverage()}>{label => <small class="muted">{label()}</small>}</Show>
      </dd></div>;
    }}</For>
  </dl>;
}

function SpendBar(props: { value?: number | null; max?: number | null; quiet?: boolean }) {
  const width = () => {
    const value = props.value;
    const max = props.max;
    return value != null && max != null && value >= 0 && max > 0 && value <= max + Math.abs(max) * Number.EPSILON * 4
      ? Math.min(100, value / max * 100) : 0;
  };
  return <span aria-hidden="true" class={['spend-bar', { quiet: props.quiet }]}><i style={{ width: `${width()}%` }} /></span>;
}

function SpendItemState(props: { item: SpendTopItem }) {
  const task = () => props.item.kind === 'task' && Object.hasOwn(states.task, props.item.state);
  const session = () => props.item.kind === 'session' && Object.hasOwn(states.session, props.item.state);
  return <Show when={task()} fallback={
    <Show when={session()} fallback={<span class="muted">Unknown</span>}>
      <StateBadge family="session" state={props.item.state as StateOf<'session'>} />
    </Show>
  }>
    <StateBadge family="task" state={props.item.state as StateOf<'task'>} />
  </Show>;
}

export function Spend() {
  const [, go] = useLocation();
  const [period, setPeriod] = createSignal('30');
  const [restartAt, setRestartAt] = createSignal<string>();
  const [comparisonSplit, setComparisonSplit] = createSignal<SpendConfigurationSplit>('none');
  const [selectedProject, setSelectedProject] = createSignal<string | null>();
  const [comparisonOpen, setComparisonOpen] = createSignal(false);
  const projects = useOp('project_list', () => comparisonOpen() ? {} : null);
  const [by, setBy] = createSignal<SpendGroupBy>('purpose');
  const [sortCol, setSortCol] = createSignal<SortCol>('usd');
  const [sortDir, setSortDir] = createSignal<'ascending' | 'descending'>('descending');

  const scope = createMemo(() => scopeIds());
  const comparisonProjects = createMemo(() => {
    const { projectIds, excludeProjectIds } = scope();
    return (projects.data?.projects ?? [])
      .map(p => ({ id: String(p.id), name: String(p.name ?? p.id) }))
      .filter(p => (!projectIds?.length || projectIds.includes(p.id)) && !excludeProjectIds?.includes(p.id));
  });
  const comparisonProject = createMemo(() => {
    const available = comparisonProjects();
    const selected = selectedProject();
    if (selected !== undefined) return available.some(p => p.id === selected) ? selected : null;
    const preferred = scope().projectIds?.length === 1 ? scope().projectIds?.[0] : 'fleet';
    return available.find(p => p.id === preferred)?.id ?? null;
  });

  const bounds = createMemo(() => period() === 'restart' ? windowBounds(1, restartAt()) : windowBounds(Number(period())));
  const req = createMemo(() => ({
    ...spendRequest(1, by()), window: bounds(), includeDaily: true, includeOverview: true,
    ...(period() === 'restart' ? { sinceRestart: true } : { calendarDays: Number(period()) }),
  }));
  const summary = useView('spend_summary', () => prefsRead.value ? req() : null, { quiet: 30_000, revalidate: true });
  const requestScope = createMemo(() => canonical(scope()));
  const selected = createMemo((previous?: {
    generation: number; scope: string; period: string; window: ReturnType<typeof windowBounds>; data: Ops['spend_summary']['reply'];
  } | null) => {
    const generation = accessGeneration();
    const scope = requestScope();
    const data = summary.data;
    if (data) return { generation, scope, period: period(), window: data.overview ?? req().window, data };
    return previous?.generation === generation && previous.scope === scope ? previous : null;
  });
  const data = () => selected()?.data;
  const overview = () => data()?.overview;
  const selectedDates = () => {
    const show = selected();
    return show ? periodLabel(show.window, show.period === 'restart') : '';
  };
  function changePeriod(value: string) {
    if (value === 'restart') setRestartAt(overview()?.restartAt);
    setPeriod(value);
  }

  const chooseProject = () => !!projects.data && selectedProject() === undefined && comparisonProject() == null;
  const comparison = useOp('spend_configurations', () => {
    const current = selected();
    if (!current || !comparisonOpen() || !prefsRead.value || (!projects.data && selectedProject() === undefined) || chooseProject()) return null;
    return { projectId: comparisonProject() ?? '-', split: comparisonSplit(), window: { from: current.window.from, to: current.window.to } };
  }, { quiet: 30_000 });

  const totalCost = () => data()?.totals.cost ?? [];
  const totalUsd = () => listPriceValue(totalCost()).value;
  const billedUsd = () => totalCost().filter(c => c.basis === 'measured' && c.currency === 'USD' && c.value != null);
  const previousUsd = () => overview()?.previousUsd;
  const previousDates = () => {
    const value = overview();
    return value?.previousFrom ? periodLabel({ from: value.previousFrom, to: value.from }, selected()?.period === 'restart') : '';
  };
  const comparisonMax = () => Math.max(totalUsd() ?? 0, previousUsd() ?? 0);
  const perHour = () => {
    const window = selected()?.window;
    const usd = totalUsd();
    if (!window || usd == null) return null;
    const hours = (Date.parse(window.to) - Date.parse(window.from)) / HOUR_MS;
    return hours > 0 ? usd / hours : null;
  };
  const topItems = () => overview()?.items ?? [];
  const restart = () => overview()?.restartAt;
  const restartKey = () => restart()?.slice(0, 10);
  const dailyRows = () => data()?.activity?.days ?? [];
  const restartInPeriod = () => {
    const window = selected()?.window;
    const at = Date.parse(restart() ?? '');
    return !!window && at >= Date.parse(window.from) && at < Date.parse(window.to);
  };
  const restartDay = () => dailyRows().find(d => d.key === restartKey());
  const largestDay = createMemo(() => Math.max(0, ...dailyRows().map(d => d.priced ? d.usd : 0)));
  const trend = createMemo(() => {
    const window = selected()?.window;
    if (!window) return [];
    const first = Date.parse(window.from.slice(0, 10));
    const days = Math.ceil((Date.parse(window.to) - first) / DAY_MS);
    const values = new Map(dailyRows().map(d => [d.key, d.priced ? d.usd : null]));
    return Array.from({ length: days }, (_, i) => {
      const key = new Date(first + i * DAY_MS).toISOString().slice(0, 10);
      return { key, value: values.get(key) ?? null };
    });
  });
  const shownBy = () => data()?.by ?? by();
  const groupLabel = () => GROUP_OPTIONS.find(([id]) => id === shownBy())?.[1] ?? shownBy();
  const rowLabel = (row: { key: string; label: string }) => shownBy() === 'purpose' ? PURPOSE_LABELS[row.key] ?? row.label
    : shownBy() === 'category' && row.key === 'unknown' ? 'Unknown category' : row.label;
  const toggleSort = (col: SortCol) => {
    if (sortCol() === col) setSortDir(d => d === 'ascending' ? 'descending' : 'ascending');
    else {
      setSortCol(col);
      setSortDir(col === 'label' ? 'ascending' : 'descending');
    }
  };
  const sortedRows = createMemo(() => {
    const dir = sortDir() === 'ascending' ? 1 : -1;
    const col = sortCol();
    return (data()?.rows ?? []).toSorted((a, b) => {
      if (col === 'label') return dir * groupOrder.compare(rowLabel(a), rowLabel(b));
      if (col === 'runs') return dir * (a.runs - b.runs);
      const left = listPriceValue(a.cost).value;
      const right = listPriceValue(b.cost).value;
      if (left === null || right === null) return Number(left === null) - Number(right === null);
      return dir * (left - right);
    });
  });
  const totalUnpriced = () => data()?.rows.reduce((n, r) => n + r.unpriced, 0) ?? 0;

  function itemHref(item: SpendTopItem) {
    const section = item.kind === 'task' ? 'tasks' : 'conversations';
    return `/${section}/${encodeURIComponent(item.code || item.id)}`;
  }

  return (
    <article class="detail stack spend-page" aria-label="Spend">
      <Show when={hasWorkOrigin()}><WorkReturn parent="/system" close={false} /></Show>
      <ShellStatus><OfflineMarker state={summary.state} now={Date.now()} /></ShellStatus>
      <header class="spend-header">
        <h1>Spend</h1>
        <div class="spend-period">
          <Choice label="Period" value={period()} options={[...WINDOWS]} onChange={changePeriod} />
          <Button label="Refresh" icon="rotate-ccw" iconOnly kind="quiet" onClick={summary.reload} />
        </div>
      </header>
      <Show when={summary.error}>{err => <ErrorBanner text={err()} onRetry={summary.reload} />}</Show>
      <Show when={!data() && !summary.error}><Skeleton rows={6} /></Show>
      <Show when={data()}>
        <section class="panel spend-lead" aria-label="Period totals">
          <div>
            <div class="spend-date"><b>Spend at list price</b><span>{selectedDates()}</span></div>
            <div class="spend-total"><SpendAmount value={totalUsd()} /></div>
            <div class="muted">API billed <strong>{billedUsd().length ? money(usdOf(billedUsd())).text : '—'}</strong> · Subscriptions, flat</div>
          </div>
          <div class="spend-compare">
            <b>Period comparison</b>
            <div class="spend-compare-row"><span>This period</span><SpendBar value={totalUsd()} max={comparisonMax()} /><b><SpendAmount value={totalUsd()} /></b></div>
            <div class="spend-compare-row">
              <span>Previous<Show when={previousDates()}><small>{previousDates()}</small></Show></span>
              <SpendBar value={previousUsd()} max={comparisonMax()} quiet /><b><SpendAmount value={previousUsd()} /></b>
            </div>
          </div>
          <Show when={overview()?.outcomeSpend}>{amounts =>
            <div class="spend-task-totals">
              <div class="spend-task-heading"><b>Task spend</b><span class="muted">State now</span></div>
              <SpendOutcomeSplit amounts={amounts()} label="Task spend by outcome" />
              <div class="spend-task-note">
                <span><strong><SpendAmount value={overview()?.failedRunUsd} partial={overview()?.failedRunPartial} /></strong> on cancelled and failed runs</span>
                <span class="muted">{overview()?.stateFallback
                  ? 'Uses current task state where delivery evidence is unavailable.'
                  : 'Based on delivery evidence.'} Waiting and paused work is in flight.</span>
              </div>
            </div>
          }</Show>
        </section>
        <section class="panel spend-now" aria-label="Now">
          <b><span class="spend-now-dot" aria-hidden="true" />Now</b>
          <span><strong><SpendAmount value={overview()?.lastHourUsd} hourly /></strong> last hour</span>
          <span><strong><SpendAmount value={perHour()} hourly /></strong> period average</span>
          <span><strong>{overview()?.activeRuns?.toLocaleString() ?? '—'}</strong> in progress · <strong><SpendAmount value={overview()?.activeUsd} /></strong> so far</span>
        </section>
        <Show when={!summary.data && !summary.error}><p class="small-note" role="status">Updating spend…</p></Show>
        <section class="panel spend-card">
          <header><h2>Top items</h2><span class="muted">Tasks and conversations by estimated spend</span></header>
          <Show when={topItems().length} fallback={<Empty text="No priced tasks or conversations in this period." />}>
            <DataTable keepColumns cls="spend-items" label="Top items" head={<tr>
              <th scope="col">Item</th><th scope="col">State</th><th scope="col" class="num">Runs</th><th scope="col" class="num">Est. spend</th>
            </tr>}>
              <For each={topItems()} keyed={item => item.kind + ':' + item.id}>{item => (
                <tr>
                  <th scope="row">
                    <a class="spend-item" data-tip={item().label || undefined} href={itemHref(item())} onClick={event => {
                      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
                      event.preventDefault();
                      go(itemHref(item()), { retainSource: true, opener: event.currentTarget });
                    }}>
                      <Icon name={item().kind === 'task' ? 'list' : 'messages-square'} />
                      <span><b>{item().label || item().code || (item().kind === 'task' ? 'Task' : 'Conversation')}</b>
                        <small class="muted">{item().code}</small></span>
                    </a>
                  </th>
                  <td><SpendItemState item={item()} /></td>
                  <td class="num">{item().runs.toLocaleString()}</td>
                  <td class="num"><span class="spend-item-amount"><SpendBar value={item().usd} max={topItems()[0]?.usd} /><b><SpendAmount value={item().usd} /></b></span></td>
                </tr>
              )}</For>
            </DataTable>
          </Show>
          <Show when={overview()?.reviewSpendSince}>{since =>
            <p class="small-note spend-review-note">Task spend includes reviews recorded from {utcDayLabel(new Date(since()))} UTC. Earlier independent reviews stay under Conversations.</p>
          }</Show>
        </section>
        <div class="spend-details">
          <section class="panel spend-card">
            <header><h2>Over time</h2><span class="muted">Daily · UTC</span></header>
            <div class="spend-chart">
              <Sparkline values={trend().map(d => d.value)} label="Daily estimated spend" changeAt={restartInPeriod() ? trend().findIndex(d => d.key === restartKey()) : undefined} />
              <div class="spend-chart-dates muted"><span>{trend()[0] ? utcDayLabel(new Date(trend()[0].key)) : ''}</span>
                <span>{trend().length > 1 ? utcDayLabel(new Date(trend().at(-1)!.key)) : ''}</span></div>
            </div>
            <div class="spend-marks">
              <div><Icon name="pause" /><span>Paused days<strong data-tip="Fleet-wide pause history is unavailable">Unavailable</strong></span></div>
              <div><Icon name="rotate-ccw" /><span>Restart day<strong><SpendAmount value={restartInPeriod() && restartDay()?.priced ? restartDay()?.usd : null} /></strong></span></div>
            </div>
            <DataTable keepColumns cls="spend-daily" label="Daily spend and delivered tasks" head={<tr>
              <th scope="col">Date</th><th scope="col" class="num">Est. spend</th><th scope="col" class="num">Tasks delivered</th><th scope="col" class="num">Est. / delivered task</th>
            </tr>}>
              <For each={dailyRows().toReversed()} keyed={d => d.key}>{d => <>
                <tr>
                  <th scope="row"><time datetime={d().key}>{utcDayLabel(new Date(d().key))}</time>
                    <Show when={restartInPeriod() && d().key === restartKey()}><small class="muted">Restart {utcClock(Date.parse(restart()!)).replace(/ UTC$/, "")}</small></Show>
                  </th>
                  <td class="num"><span class="spend-day-amount">
                    <SpendBar value={d().priced ? d().usd : null} max={largestDay()} />
                    <SpendAmount value={d().priced ? d().usd : null} />
                  </span></td>
                  <td class="num">{d().delivered?.toLocaleString() ?? '—'}</td>
                  <td class="num"><SpendAmount value={d().delivered && d().deliveredUsd != null ? d().deliveredUsd! / d().delivered! : null} partial={d().deliveredPartial} />
                    <Show when={d().deliveredPartial && d().deliveredUsd != null}><small class="muted">Partial</small></Show></td>
                </tr>
                <Show when={d().outcomeSpend}>{amounts =>
                  <tr class="spend-daily-outcomes"><td colspan={4}>
                    <SpendOutcomeSplit amounts={amounts()} label={`Task spend by outcome on ${utcDayLabel(new Date(d().key))}`} />
                  </td></tr>
                }</Show>
              </>}</For>
            </DataTable>
            <p class="small-note">Cost per delivered task uses spend attributed to those tasks. A dash means the figure is unavailable.</p>
          </section>

          <section class="panel spend-card">
            <header><h2>Breakdown</h2><GroupControl value={by()} options={GROUP_OPTIONS} onChange={setBy} /></header>
            <Show when={sortedRows().length} fallback={<Empty text="No execution activity in this period." />}>
              <DataTable keepColumns cls="spend-breakdown" label={`Spend breakdown by ${shownBy()}`} head={<tr>
                <SortColHead label={groupLabel()} active={sortCol() === 'label'} dir={sortDir()} onSort={() => toggleSort('label')} />
                <SortColHead label="Est. spend" active={sortCol() === 'usd'} dir={sortDir()} numeric onSort={() => toggleSort('usd')} />
                <SortColHead label="Runs" active={sortCol() === 'runs'} dir={sortDir()} numeric onSort={() => toggleSort('runs')} />
              </tr>}>
                <For each={sortedRows()} keyed={r => r.key}>{r => <tr>
                  <th scope="row">
                    <Show when={shownBy() === 'project' && r().key !== 'unknown' && r().key !== '-'} fallback={rowLabel(r())}>
                      <EntityCode kind="project" id={r().key} code={rowLabel(r())} />
                    </Show>
                    <SpendBar value={listPriceValue(r().cost).value} max={totalUsd()} />
                  </th>
                  <td class="num"><SpendAmount value={listPriceValue(r().cost).value} /></td>
                  <td class="num">{r().runs.toLocaleString()}</td>
                </tr>}</For>
              </DataTable>
              <p class="small-note">Bars show share of known list-price spend.
                <Show when={totalUnpriced() > 0}> {totalUnpriced().toLocaleString()} pricing gaps are excluded.</Show>
              </p>
            </Show>
          </section>
        </div>

        <DetailSection title="What it bought">
          <div><b>Delivered tasks</b> {count(data()!.bought.completedTasks).text}</div>
          <ConfigurationComparison projects={comparisonProjects()} project={comparisonProject()} onProject={setSelectedProject}
            dates={selectedDates()} split={comparisonSplit()} onSplit={setComparisonSplit}
            data={comparison.data} onToggle={setComparisonOpen} chooseProject={chooseProject()} error={comparison.error ?? projects.error}
            onRetry={projects.error ? projects.reload : comparison.status === 400 ? undefined : comparison.reload}
            labLink={<a href="/lab" class="lab-link" onClick={event => {
              if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
              event.preventDefault();
              go('/lab', { retainSource: true, opener: event.currentTarget });
            }}>Controlled comparisons in Lab</a>} />
        </DetailSection>
      </Show>
    </article>
  );
}
