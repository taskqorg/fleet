// Figure tile: one headline figure on Live with its recent trend (controls/figure-tile.md), and its sparkline.
import { createMemo, For, Show } from 'solid-js';
import { type Measured, type Kind } from '../format.ts';
import type { JSX } from '@solidjs/web';
import { Num } from './primitives.tsx';

/**
 * Bars of one figure over a range, the latest last. A null bar is a gap (no reading), drawn as a dot on the base.
 * `alertFrom` turns the bars from that index on to the danger tone.
 */
export function Sparkline(p: { values: readonly (number | null)[]; label: string; alertFrom?: number;
  /** A change at this index: a marker before its bar, and the bars from it on in the success tone (agent gaps after a fix). */
  changeAt?: number; ceiling?: number; toneFor?: (index: number) => 'danger' | 'attention' | undefined }) {
  const max = createMemo(() => p.ceiling ?? Math.max(1, ...p.values.map(v => v ?? 0)));
  return (
    <span class="spark" data-ui="sparkline" role="img" aria-label={p.label}>
      <For each={p.values}>
        {(v, i) => (
          <i
            data-tone={p.toneFor?.(i())}
            class={{ gap: v === null, zero: v === 0, alert: p.alertFrom !== undefined && i() >= p.alertFrom, after: p.changeAt !== undefined && i() >= p.changeAt, mark: p.changeAt === i(), clip: v !== null && p.ceiling !== undefined && v > p.ceiling }}
            style={{ height: v === null ? undefined : `${Math.min(100, Math.max(8, v / max() * 100))}%` }}
          />
        )}
      </For>
    </span>
  );
}

export function FigureTile(p: {
  label: string; shortLabel?: string; value: Measured; kind?: Kind;
  /** "4 / 8": the whole the value is part of. */
  of?: number;
  suffix?: string;
  focusValue?: boolean;
  valueDescription?: string;
  /** A second figure that must stay with the value: compact layouts hide `sub`, never this value. */
  note?: string;
  noteLabel?: string;
  /** One line under the value; in alert it names the cause. */
  sub?: string;
  trend: readonly (number | null)[]; trendLabel: string; history?: JSX.Element;
  /** The figure means trouble: the value and the latest bars turn danger. */
  alert?: boolean;
  /** How many of the latest bars are part of the trouble (default 3). */
  alertBars?: number;
  stale?: boolean;
  /** Opens the list behind the figure. Omit in wall mode. */
  onOpen?: () => void;
}) {
  const defaultName = () => `${p.label}: ${p.value.value !== null && p.value.partial ? `${p.value.partial} ` : ''}${p.value.value ?? `unknown${p.value.reason ? `, ${p.value.reason}` : ''}`}${p.value.value !== null && p.suffix ? ` ${p.suffix}` : ''}${p.of !== undefined ? ` of ${p.of}` : ''}${p.value.value !== null && p.note ? `, ${p.noteLabel ?? p.note}` : ''}${p.value.value !== null && p.sub ? `, ${p.sub}` : ''}`;
  const name = () => `${p.valueDescription ?? defaultName()}${p.stale ? ', stale' : ''}`;
  const body = () => (
    <>
      <span class="ft-text">
        <span class="ft-label">{p.shortLabel ?? p.label}</span>
        <span class="ft-values">
          <Show when={p.focusValue && !p.onOpen} fallback={
            <span class="ft-value" data-tip={p.shortLabel && p.value.value !== null ? name() : undefined}>
              <Show when={p.value.value !== null} fallback={<span data-tip={p.value.reason}>–</span>}>
                <Num m={p.value} kind={p.kind ?? 'count'} />
                <Show when={p.suffix}><span class="ft-sub"> {p.suffix}</span></Show>
              </Show>
              <Show when={p.of !== undefined}><span class="ft-of"> / {p.of}</span></Show>
            </span>
          }>
            <button type="button" class="ft-value ft-value-tip" aria-label={name()} data-tip={name()} data-tip-activate>
              <Show when={p.value.value !== null} fallback="–"><Num m={p.value} kind={p.kind ?? 'count'} suppressTip /></Show>
            </button>
          </Show>
          <Show when={p.value.value !== null && p.note}><span class="ft-note" data-tip={p.noteLabel}
            tabindex={p.noteLabel && !p.onOpen ? 0 : undefined}>{p.note}</span></Show>
        </span>
        <Show when={p.value.value === null && p.value.reason} fallback={<Show when={p.sub}><span class={['ft-sub', { 'ft-sub-wrap': !!p.suffix }]}>{p.sub}</span></Show>}><span class="ft-sub ft-sub-wrap ft-reason">{p.value.reason}</span></Show>
      </span>
      {p.history ?? <Sparkline values={p.trend} label={p.trendLabel} alertFrom={p.alert ? p.trend.length - (p.alertBars ?? 3) : undefined} />}
    </>
  );
  return (
    <div class="ftile" data-state={p.stale ? 'stale' : p.alert ? 'alert' : 'normal'} data-ui="figure-tile" role="group" aria-label={name()}>
      <Show when={p.onOpen && !p.stale} fallback={<span class="ft-in">{body()}</span>}>
        <button type="button" class="ft-in" onClick={() => p.onOpen?.()}>{body()}</button>
      </Show>
    </div>
  );
}

/** A shared five-minute history control. All plots in a group receive the same selected bucket. */
export function LiveHistoryPlot(p: {
  label: string;
  values: readonly (number | null)[];
  describe: (index?: number) => string;
  selected?: number;
  onPreview?: (index?: number) => void;
  onSelect?: (index?: number) => void;
  ceiling?: number;
  toneFor?: (index: number) => 'danger' | 'attention' | undefined;
}) {
  const pointerIndex = (event: PointerEvent & {currentTarget: HTMLSpanElement}) => {
    const {left, width} = event.currentTarget.getBoundingClientRect();
    return Math.max(0, Math.min(p.values.length - 1, Math.floor((event.clientX - left) * p.values.length / width)));
  };
  return <span class="live-history-plot"
    onPointerMove={e => { if (e.pointerType === 'mouse') p.onPreview?.(pointerIndex(e)); }}
    onPointerLeave={() => p.onPreview?.()}>
    <Sparkline label={p.label} values={p.values} ceiling={p.ceiling} toneFor={p.toneFor} />
    <Show when={p.selected != null}>
      <i class="live-history-cursor" aria-hidden="true" style={{left: (p.selected! + .5) / p.values.length * 100 + '%'}} />
    </Show>
    <Show when={p.onSelect}>
      <input type="range" min="0" max={p.values.length} step="1" value={p.selected ?? p.values.length}
        aria-label={p.label} aria-valuetext={p.describe(p.selected)} data-tip={p.describe(p.selected)}
        onInput={e => {
          p.onPreview?.();
          const index = e.currentTarget.valueAsNumber;
          p.onSelect?.(index === p.values.length ? undefined : index);
        }}
        onKeyDown={e => {
          if (e.key === 'Escape') {
            e.preventDefault();
            p.onPreview?.();
            p.onSelect?.();
          }
        }} />
    </Show>
  </span>;
}
