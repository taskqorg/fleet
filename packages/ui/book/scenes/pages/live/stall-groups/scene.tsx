// fdesign round 2 for Live (docs/design-system/pages/live.md): the approved compact Live 2.1 composition with today's
// data, and the owner's two asks: charts grouped with the figures, and stalls shown once per cause (OR-58, OR-56).
// States: before (today's composition), default (revision: stalls band under the charts), lead (alternative: grouped
// stalls lead In work), clear (a confirmed zero) and unconfirmed (the stall read failed).
import { For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  AgeChip, Disclosure, ErrorBanner, FigureTile, HostBand, LiveIndices, LiveProjectHeader, LiveProjectRow, LiveRow,
  LiveStallAge, LiveStallReason, StallRecovery, StatusPill, WorkFacts, type Life, type Stage, type Tone,
} from '../../../../../src/index.ts';
import { LiveHostResources, LiveIntake, createHistoryCursor, hostNames } from './app-parts.tsx';
import type { SceneProps } from '../../../../scene-shell.tsx';
import {
  NOW, delivery, figures, hostHistory, hostRefusals, hosts, indices, projects, recovery, selectedHour, startStalls, work, workStalls,
} from './fixture.ts';

type Variant = 'before' | 'revision' | 'lead' | 'clear' | 'unconfirmed';
type Stall = (typeof workStalls)[number];
const m = (value: number | null) => ({ value, basis: value == null ? 'unavailable' as const : 'measured' as const });
const spark = (xs: number[]) => xs;

/** The cause in words for a stall kind (target: work_stalls_view carries a typed cause; today Live prints "Task stalled"). */
const CAUSE: Record<string, { text: string; tone: 'danger' | 'attention' }> = {
  preparing: { text: 'No host accepts the start', tone: 'danger' },
  recovery_exhausted: { text: 'Recovery lease expired without a result', tone: 'danger' },
  delivery_proof: { text: 'Waiting for delivery proof', tone: 'danger' },
  review_replan: { text: 'Replan awaits an owner decision, question not open', tone: 'danger' },
  unrecorded: { text: 'Stalled, cause not recorded', tone: 'danger' },
};

export default function Scene(props: SceneProps) {
  const variant = (): Variant => {
    const tail = props.path.split('-').at(-1);
    return tail === 'before' || tail === 'lead' || tail === 'clear' || tail === 'unconfirmed' ? tail : 'revision';
  };
  const revised = () => variant() !== 'before';
  const clear = () => variant() === 'clear';
  const unconfirmed = () => variant() === 'unconfirmed';
  // Revision: a completed task is not a stall (data fix), so the two Done rows leave the list.
  const stalls = () => clear() ? [] : revised() ? workStalls.filter(s => s.state !== 'done') : workStalls;
  const starts = () => clear() ? [] : startStalls;
  const total = () => stalls().length + starts().length;
  const shownHosts = () => revised() && !clear()
    ? hosts.map(h => hostRefusals.find(r => r.id === h.id && r.danger) ? { ...h, problems: [{ kind: 'refuses_starts', route: '', status: 0, location: null, detail: '' }] } : h)
    : hosts;
  const cursor = createHistoryCursor();

  const pill = () => {
    if (unconfirmed()) return <StatusPill state="stalled" text="Stalled tasks not confirmed" />;
    if (clear()) return <StatusPill state="working" text="Operational" />;
    if (!revised()) return <StatusPill state="stalled" text={`${total()} tasks stalled`} />;
    // Something breaks: the danger pill names the first problem, the other causes are counted (OR-56, OR-58).
    return <StatusPill state="problem" text={`Starts refused ×${starts().length}`} more={groups().length} />;
  };

  const figuresBlock = () => <section class="live-figures" aria-label="Figures">
    <FigureTile label="Agents working" shortLabel="Agents" value={m(figures.agents[0])} of={figures.agents[1]} trend={spark([4, 6, 5, 3, 2, 2, 3, 6, 7, 5, 2, 2])} trendLabel="Agents, last hour" />
    <FigureTile label="Agent runs today" shortLabel="Runs · UTC" value={m(figures.runs)} trend={spark([2, 3, 1, 4, 5, 3, 2, 6, 8, 7, 3, 1])} trendLabel="Runs by hour" />
    <FigureTile label="Tasks done today" shortLabel="Done · local" value={m(figures.done)} trend={spark([0, 1, 0, 0, 2, 0, 0, 5, 1, 0, 0, 0])} trendLabel="Done by hour" />
    <FigureTile label="Tokens today" shortLabel="Tokens · UTC" value={m(figures.tokens)} kind="count" trend={spark([1, 2, 1, 3, 2, 1, 1, 3, 4, 3, 2, 1])} trendLabel="Tokens by hour" />
    <FigureTile label="Spend today" shortLabel="Spend · UTC" value={{ ...m(figures.spend), partial: '≥' } as never} kind="money" trend={spark([2, 3, 2, 5, 4, 3, 2, 6, 7, 5, 3, 1])} trendLabel="Spend by hour" />
    <FigureTile label="Failed starts, 6 hours" shortLabel="Failed · 6h" value={{ ...m(figures.failed), partial: '≥' } as never} trend={spark([0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0])} trendLabel="Failed starts by hour" />
  </section>;

  const intake = () => <>
    <header class="live-bar">
      {pill()}
      <Disclosure summary="Balancing"><p class="muted">Balancing (unchanged)</p></Disclosure>
    </header>
    <LiveIntake hosts={shownHosts()} history={hostHistory} fresh={() => true} stale={false} historyStale={false} passive={false} onHost={() => {}} />
  </>;

  // Before: today's start-stall rows, each with the full refusal text in the danger tone.
  const beforeStartRow = (s: Stall) => <LiveRow kind="task" state="waiting" stateLabel="Start stalled" code={s.code} title={s.title} onOpen={() => {}}
    facts={<WorkFacts before={<LiveStallReason reason={s.reason} tone="danger" />} time={<LiveStallAge since={s.since} />} />} />;
  const beforeBand = () => <Show when={starts().length}>
    <section class="live-start-stalls" aria-label="Start stalls">
      <h2 class="live-h">Start stalls</h2>
      <ul class="live-list"><For each={starts()}>{beforeStartRow}</For></ul>
    </section>
  </Show>;

  /** One heading per cause: the cause once, in its tone, with ×N (OR-58, OR-68); the rows under it are short task rows. */
  const group = (cause: { text: string; tone: 'danger' | 'attention' }, rows: Stall[], details?: JSX.Element, startRow = false) =>
    <div class="stall-group" data-tone={cause.tone}>
      <h3 class="stall-cause">
        <LiveStallReason reason={cause.text} tone={cause.tone} />
        <Show when={rows.length > 1}><span class="mono stall-n" aria-label={`${rows.length} tasks`}>×{rows.length}</span></Show>
        <span class="stall-newest"><span class="sr-only">Newest </span><AgeChip t={Math.max(...rows.map(r => r.since))} /></span>
      </h3>
      {details}
      <ul class="live-list">
        <For each={rows}>{s => <LiveRow kind="task" state={(s.state === 'working' ? 'working' : 'waiting') as Life}
          stateLabel={startRow ? 'Start stalled' : undefined} code={s.code} title={s.title} onOpen={() => {}}
          workStatus={s.work}
          facts={<WorkFacts attempts={s.attempts} time={<LiveStallAge compact since={s.since} />} />} />}</For>
      </ul>
    </div>;

  const refusals = () => <Disclosure summary={<span class="stall-details-sum">Host refusals · Mac, Windows overloaded · PDS-18 has no Claude subscription</span>}>
    <ul class="stall-refusals">
      <For each={hostRefusals}>{r => <li><b>{r.host}</b> <span class={r.danger ? 't-danger' : 'muted'}>{r.text}</span></li>}</For>
    </ul>
  </Disclosure>;

  const startGroup = () => <Show when={starts().length}>
    <section class="live-start-stalls" aria-label="Start stalls">
      <h2 class="live-h">Start stalls <span class="mono">{starts().length}</span></h2>
      {group(CAUSE.preparing, starts(), refusals(), true)}
    </section>
  </Show>;

  const groups = () => {
    const by = new Map<string, Stall[]>();
    for (const s of stalls()) by.set(s.kind, [...(by.get(s.kind) ?? []), s]);
    // Causes in onset order of their oldest task; tasks in onset order inside a cause.
    return [...by.entries()].map(([kind, rows]) => ({ kind, rows: rows.toSorted((a, b) => a.since - b.since) }))
      .toSorted((a, b) => a.rows[0].since - b.rows[0].since);
  };

  const workRow = (t: (typeof work)[number]) => <LiveRow kind="task" state={t.state as Life} code={t.code} title={t.title} onOpen={() => {}}
    facts={<WorkFacts attempts={t.attempts} agent="claude" workAt={t.at} />} />;

  const inWork = () => <section aria-label="In work">
    <h2 class="live-h"><a class="live-open" href="#">In work <span class="mono">{35 - (revised() ? 2 : 0)}</span></a></h2>
    <Show when={!clear()}><StallRecovery items={recovery} apply={async () => []} /></Show>
    <Show when={variant() === 'lead'}>{startGroup()}</Show>
    <Show when={revised()} fallback={
      <ul class="live-list"><For each={stalls()}>{s => <LiveRow kind="task" state={(s.state === 'done' ? 'done' : 'waiting') as Life} code={s.code} title={s.title} onOpen={() => {}}
        workStatus={s.work}
        facts={<WorkFacts attempts={s.attempts} before={<LiveStallReason reason="Task stalled" tone="danger" />} time={<LiveStallAge compact since={s.since} />} />} />}</For></ul>}>
      <Show when={stalls().length}>
        <div class="stall-groups" aria-label={`Stalled ${stalls().length}`}>
          <h3 class="live-h">Stalled <span class="mono">{stalls().length}</span></h3>
          <For each={groups()}>{g => group(CAUSE[g.kind] ?? CAUSE.unrecorded, g.rows)}</For>
        </div>
      </Show>
    </Show>
    <Show when={revised() && stalls().length}><h3 class="live-h">Not stalled <span class="mono">{work.length}</span></h3></Show>
    <ul class="live-list"><For each={work}>{workRow}</For></ul>
  </section>;

  const band = (id: string) => {
    const h = shownHosts().find(x => x.id === id)!;
    const r = hostRefusals.find(x => x.id === id);
    const trouble = revised() && !clear() && r?.danger;
    return <HostBand name={hostNames.get(id) ?? id} state={trouble ? 'problem' : 'normal'} facts={h.platform ?? undefined} onOpen={() => {}}
      problem={trouble ? `Refuses starts for 40m · ${r!.text.replace(/^Overloaded: /, '')} · ${h.running ? `${h.running} runs continue` : 'polls and CI work'}` : undefined}
      history={<LiveHostResources host={h} now={NOW} history={hostHistory} historyStale={false} cursor={cursor} online passive={false} />}
      slotSummary={<span class="hb-slot-facts mono">{h.running} / {h.slotLimit}</span>} />;
  };

  return <div class="live" data-ui="live" data-fd={variant()}>
    <style>{`
      [data-fd] .stall-group { display: flex; flex-direction: column; gap: var(--space-1); }
      [data-fd] .stall-cause { display: flex; align-items: baseline; gap: var(--space-2); margin: 0; padding-inline: var(--space-3);
        font-size: var(--font-size-sm); font-weight: var(--font-weight-medium); }
      [data-fd] .stall-cause .stall-reason { flex: 0 1 auto; }
      [data-fd] .stall-n { color: var(--fg-muted); }
      [data-fd] .stall-newest { margin-inline-start: auto; color: var(--fg-muted); font-weight: normal; }
      [data-fd] .stall-groups { display: flex; flex-direction: column; gap: var(--space-3); }
      [data-fd] .stall-refusals { margin: 0; padding: var(--space-1) var(--space-3) var(--space-2) var(--space-6); display: grid; gap: var(--space-1); font-size: var(--font-size-sm); list-style: none; }
      [data-fd] .stall-refusals b { display: inline-block; min-inline-size: 5rem; }
      [data-fd] .stall-details-sum { font-size: var(--font-size-sm); color: var(--fg-muted); }
      [data-fd]:not([data-fd=before]) .li[data-composition]:not([data-details]) .li-stat .li-hour { display: inline; font-family: var(--font-mono); }
      [data-fd] .spark i.clip { box-shadow: inset 0 2px 0 var(--fg); }
    `}</style>
    <LiveIndices data={indices} timezone="UTC" hourInStat={revised()} initial={{ hour: selectedHour }}
      composition={{
        intake: intake(),
        figures: figuresBlock(),
        diagnostics: <>
          <Show when={unconfirmed()}><ErrorBanner text="Current task stalls could not be confirmed." onRetry={() => {}} /></Show>
          <Show when={variant() === 'before'}>{beforeBand()}</Show>
        </>,
      }} />
    <Show when={variant() === 'revision' || variant() === 'unconfirmed'}>{startGroup()}</Show>
    <div class="live-cols">
      <div class="live-main">{inWork()}</div>
      <aside class="live-side" aria-label="Now">
        <section class="live-projects" aria-label="Projects">
          <h2 class="live-h">Projects <span class="mono">{projects.length}</span></h2>
          <LiveProjectHeader />
          <ul class="live-list"><For each={projects}>{p => <LiveProjectRow name={p.name} running={p.running} open={p.open} queued={p.queued} done={p.done}
            history={p.history} completed={<p class="muted">Completed tasks</p>} onOpen={() => {}} />}</For></ul>
        </section>
        <section class="live-hosts" aria-label="Hosts">
          <h2 class="live-h">Hosts · 1h <span class="mono">3</span><span class="live-resource-time mono">Now</span></h2>
          <div class="live-resource-head" aria-hidden="true"><span>CPU</span><span>RAM</span><span>Disk</span></div>
          {band('owner-mac')}{band('windows')}{band('pds18-native')}
        </section>
        <section aria-label="Delivery">
          <h2 class="live-h">Delivery <span class="mono">{delivery.length}</span></h2>
          <ul class="live-list"><For each={delivery}>{d => <LiveRow kind="delivery" tone={d.tone as Tone} code={d.code} title={d.title} stage={d.stage as Stage}
            trouble={d.trouble} onOpen={() => {}} facts={<WorkFacts workAt={d.opened} />} />}</For></ul>
        </section>
        <section aria-label="Routes">
          <h2 class="live-h">Routes <span class="mono">30</span></h2>
          <ul class="live-list">
            <LiveRow kind="route" tone="danger" name="windows · antigravity · unnamed account · Fleet" fact="down · preparation · check due" />
            <LiveRow kind="route" tone="success" name="29 routes healthy" fact="" />
          </ul>
        </section>
      </aside>
    </div>
  </div>;
}
