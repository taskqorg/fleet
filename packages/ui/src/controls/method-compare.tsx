// Method for a purpose (docs/design-system/pages/laboratory.md, Method for a purpose; owner choice Q-FLT-2172, option A
// Compare): the active recommendation, every method's evidence side by side, and a review step before a change.
import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { msMeasured, type Measured } from '../format.ts';
import { Button, Icon, Num, ProblemRow } from './primitives.tsx';
import { Skeleton } from './primitives.tsx';
import { ReflowTable } from './tables.tsx';

/** One method's figures. Null is unknown, never zero; every figure is over the same comparable trials. */
export type MethodCompareRow = {
  id: string; name: string; revision?: number;
  trials: number; expectedTrials: number; failedTrials: number; score: number | null; wallMs: number | null;
  /** USD per trial: billed and the list price of subscription work, never added; `priced` trials have a known price. */
  cost: { billedUsd: number; subscriptionUsd: number; estimated?: boolean } | null; priced: number;
  /** Revisions the trials ran, when they are not the current one. */
  measuredOn?: number[];
  /** A newer experiment that gave no scored trial: the figures are from an older one. */
  newerUnscored?: string;
  /** It has scored trials, but none that can be compared with the others. */
  scoredApart?: boolean;
  experiment?: { code: string; href: string };
};

const METRICS = [
  { key: 'trials', label: 'Comparable trials', narrow: 'trials' }, { key: 'score', label: 'Quality', narrow: 'quality' },
  { key: 'cost', label: 'Cost / trial', narrow: 'per trial' }, { key: 'time', label: 'Median time', narrow: 'median' },
] as const;

/** The cost entries of a row: the bill, and the subscription list price when the trials ran on one. */
function costEntries(m: MethodCompareRow): Measured[] {
  const c = m.cost;
  if (!c) return [];
  const partial = m.priced < m.trials ? `${m.priced} of ${m.trials} trials have a full price` : undefined;
  return [
    ...(c.billedUsd > 0 || c.subscriptionUsd === 0 ? [{ value: c.billedUsd, basis: c.estimated ? 'estimated' as const : 'measured' as const, partial }] : []),
    ...(c.subscriptionUsd > 0 ? [{ value: c.subscriptionUsd, basis: 'subscription' as const, partial }] : []),
  ];
}

export function MethodCompare(p: {
  project: string; purpose: string;
  /** The active recommendation's method id and where it comes from; null when nothing is recommended. */
  recommended: string | null; source?: string;
  /** Null while the first read runs. */
  methods: readonly MethodCompareRow[] | null;
  /** What the trials have in common, or why they are few: one line above the table. */
  context: string; partial?: boolean;
  /** False: the person sees the evidence and no way to change it. */
  canChange: boolean;
  /** Saves the choice; a rejection's message is shown as the refusal. */
  onApply: (id: string) => Promise<void>;
  onOpenExperiment?: (href: string, opener: HTMLElement) => void;
}) {
  let root!: HTMLElement;
  const [picked, pick] = createSignal<string | null>(null);
  const [step, setStep] = createSignal<'choose' | 'review' | 'applied'>('choose');
  const [busy, setBusy] = createSignal(false);
  const [refusal, setRefusal] = createSignal<string | null>(null);
  // Best measured quality first; a method without comparable trials is unranked and stands last, in catalogue order.
  const rows = createMemo(() => p.methods?.toSorted((a, b) => (b.trials ? b.score ?? -1 : -2) - (a.trials ? a.score ?? -1 : -2)) ?? null);
  const selected = createMemo(() => {
    const all = rows() ?? [];
    return all.find(m => m.id === picked()) ?? all.find(m => m.id === p.recommended) ?? all[0];
  });
  const focus = (selector: string) => requestAnimationFrame(() => {
    const to = root.querySelector<HTMLElement>(selector);
    to?.focus();
    to?.closest('.mth-commit')?.scrollIntoView({ block: 'nearest' }); // the step's buttons too, on a phone
  });
  const choose = (id: string) => { if (busy()) return; pick(id); setStep('choose'); setRefusal(null); };
  const back = () => { setStep('choose'); setRefusal(null); focus('.mth-commit .primary'); };
  const apply = async () => {
    const id = selected()?.id;
    if (!id || busy()) return;
    setBusy(true); setRefusal(null);
    try {
      await p.onApply(id);
      pick(id); setStep('applied'); focus('[data-applied]');
    } catch (e) {
      setRefusal(e instanceof Error ? e.message : String(e));
    } finally { setBusy(false); }
  };
  const unknown = () => <span class="muted">Unknown</span>;
  const metric = (m: MethodCompareRow, key: (typeof METRICS)[number]['key']): JSX.Element => {
    if (key === 'trials') return <span data-tip={m.trials < m.expectedTrials ? `${m.trials} of ${m.expectedTrials} planned trials can be compared` : undefined}>
      <Num kind="count" m={{ value: m.trials, basis: 'measured' }} /></span>;
    if (key === 'cost') return <Show when={costEntries(m).length} fallback={unknown()}>
      <span class="mth-cost"><For each={costEntries(m)}>{c => <Num kind="money" m={c} />}</For></span></Show>;
    const value = () => key === 'score' ? m.score : m.wallMs;
    return <Show when={value() !== null} fallback={unknown()}>
      <Num kind={key === 'score' ? 'score' : 'duration'} m={key === 'score' ? { value: m.score, basis: 'measured' } : msMeasured(m.wallMs)} /></Show>;
  };
  const version = (m: MethodCompareRow | undefined) => m?.revision === undefined ? '' : `r${m.revision}`;

  return <article class="mth" data-ui="method-compare" ref={el => { root = el; }} aria-busy={p.methods ? undefined : 'true'}>
    <header class="mth-intro">
      <div class="mth-path"><Icon name="network" /> {p.project}</div>
      <h1>Method for {p.purpose}</h1>
    </header>
    <div class="mth-current">
      <Icon name={p.methods && p.recommended ? 'check' : 'circle-dashed'} />
      <div><span class="mth-caption">Active recommendation</span>
        <strong>{p.methods ? p.recommended ?? 'None' : 'Loading…'}</strong></div>
      <Show when={p.methods && p.recommended && p.source}><span class="mth-source">{p.source}</span></Show>
    </div>

    <section class="panel mth-table" aria-labelledby="mth-table-title" data-partial={p.partial ? '' : undefined}>
      <header class="mth-section"><h2 id="mth-table-title">Compare methods</h2></header>
      <p class={['mth-context', { muted: !p.partial }]} role="status">{p.methods ? p.context : 'Loading evidence…'}</p>
      <Show when={rows()} fallback={<Skeleton rows={3} />}>{all => <>
        <ReflowTable label="Method evidence" head={['Method / version', ...METRICS.map(m => m.label), 'Experiment']}
          cols="minmax(9rem, 1.6fr) minmax(5.4rem,.8fr) minmax(3rem,.6fr) minmax(4rem,.7fr) minmax(4rem,.7fr) minmax(5rem,.8fr)">
          <For each={all()} keyed={m => m.id}>{m => <div class={['reflow-row', { sel: selected()?.id === m().id }]} role="row">
            <span class="reflow-name" role="rowheader">
              <span class="mth-marker"><Show when={selected()?.id === m().id}><Icon name="check" /></Show></span>
              <Show when={p.canChange} fallback={<span class="mth-name">{m().name}</span>}>
                <Button cls="mth-pick" kind="quiet" label={m().name} name={`Select ${m().name}`} pressed={selected()?.id === m().id} onClick={() => choose(m().id)} />
              </Show>
              <span class="reflow-subtitle">{[m().id, version(m()), m().measuredOn?.length ? `measured on ${m().measuredOn!.map(r => `r${r}`).join(', ')}` : '', m().failedTrials ? `${m().failedTrials} of ${m().expectedTrials} trials failed` : '', m().newerUnscored ? `newer ${m().newerUnscored} gave no scored trial` : '', m().scoredApart ? 'scored on another rubric or too few shared tasks' : ''].filter(Boolean).join(' · ')}</span>
            </span>
            <For each={METRICS}>{x => <span class="reflow-meta" role="cell">
              <span class="mth-cell">{metric(m(), x.key)}<span class="mth-narrow">{x.narrow}</span></span>
            </span>}</For>
            <span class="reflow-time" role="cell">
              <Show when={m().experiment} fallback={<span class="muted" aria-label="No experiment">—</span>}>{x =>
                <a class="mth-link mono" href={x().href} onClick={e => {
                  if (!p.onOpenExperiment || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
                  e.preventDefault(); p.onOpenExperiment(x().href, e.currentTarget);
                }}>{x().code}</a>}</Show>
            </span>
          </div>}</For>
        </ReflowTable>
        <p class="mth-note muted"><span class="mth-unknown">Unknown</span> means no comparable measurement. 0 is measured. A method with 0 comparable trials is unranked.</p>
      </>}</Show>
    </section>

    <Show when={p.canChange && selected()}>{m => <section class="panel mth-commit" aria-label="Review recommendation">
      <Show when={step() === 'choose'}>
        <div><span class="mth-caption">Selected method</span><strong>{m().id} <span class="mono muted">{version(m())}</span></strong></div>
        <Button label="Review change" icon="check" kind="primary" onClick={() => { setStep('review'); focus('[data-review-title]'); }}
          disabledReason={m().id === p.recommended ? 'This method is already recommended' : undefined} />
      </Show>
      <Show when={step() === 'review'}>
        <div><h2 tabindex={-1} data-review-title>Review project recommendation</h2>
          <p>{p.project} / {p.purpose} · {p.recommended ?? 'None'} → {m().id} <span class="mono muted">{version(m())}</span></p></div>
        <div class="mth-actions">
          <Button label="Return to selection" icon="arrow-left" iconOnly kind="quiet" onClick={back} />
          <Button label="Apply" name="Apply recommendation" kind="primary" busy={busy()} onClick={() => void apply()}
            disabledReason={m().id === p.recommended ? 'This method is already recommended' : undefined} />
        </div>
        <Show when={refusal()}>{text => <div class="mth-refusal" role="alert"><ProblemRow title="Change not confirmed" facts={text()} severity="failure" actions={[]} /></div>}</Show>
      </Show>
      <Show when={step() === 'applied'}>
        <p role="status" tabindex={-1} data-applied><Icon name="check" /> <strong>{m().id}</strong> is now recommended for {p.purpose} in {p.project}.</p>
        <Button label="Done" kind="quiet" onClick={() => { setStep('choose'); focus('.mth-pick[aria-pressed=true]'); }} />
      </Show>
    </section>}</Show>
  </article>;
}
