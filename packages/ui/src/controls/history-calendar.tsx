import { createEffect, createMemo, createSignal, For, Show } from 'solid-js';
import { clock, dateLabel, day, dayOfMonthLabel, dayStart, monthLabel } from '../format.ts';
import { Button, Icon } from './primitives.tsx';
import { isSubmitEnter } from '../keys.ts';
import { historyBucketCount, historyBucketSpan, historyDefaultSpan, historyMinute, historySpan, historyWidth, type HistoryRange } from './history-period.ts';

const lengths = [1, 5, 15, 30, 60, 360, 720, 1440, 10080, 43200].map(n => n * historyMinute);
const startOfMonth = (time: number, offset = 0) => {
  const d = new Date(time);
  return new Date(d.getFullYear(), d.getMonth() + offset, 1).getTime();
};
const timeText = (t: number) => {
  const time = clock(t);
  return time.endsWith(':00') ? time.slice(0, 5) : time;
};
const endText = (t: number) => t === dayStart(t) ? '24:00' : timeText(t);
const fullDays = (a: number, b: number): HistoryRange => ({
  since: Math.min(a, b), until: dayStart(Math.max(a, b), 1),
});

function localTime(date: number, text: string, end: boolean): number {
  if (end && text === '24:00') return dayStart(date, 1);
  const match = /^(\d{1,2}):([0-5]\d)(?::([0-5]\d)(?:\.(\d{1,3}))?)?$/.exec(text);
  if (!match || +match[1] >= 24) return NaN;
  const t = new Date(date);
  const result = t.setHours(+match[1], +match[2], +(match[3] ?? 0), +(match[4]?.padEnd(3, '0') ?? 0));
  // A skipped local wall time must be corrected by the operator.
  return t.getHours() === +match[1] && t.getMinutes() === +match[2] ? result : NaN;
}

export function HistoryCalendar(p: {
  initial?: HistoryRange;
  adjusted?: HistoryRange;
  preview: (range?: HistoryRange) => void;
  close: () => void;
  apply: (period: HistoryRange | number) => void;
}) {
  const now = Date.now(), today = dayStart(now), thisMonth = startOfMonth(now);
  const initial = p.initial ?? { since: now - historyDefaultSpan, until: now };
  const [base, setBase] = createSignal(initial);
  const [mode, setMode] = createSignal<'any' | 'now' | 'exact'>(p.initial ? 'exact' : 'any');
  const [month, setMonth] = createSignal(startOfMonth(initial.until - 1));
  const [focused, setFocused] = createSignal(dayStart(initial.until - 1));
  const [origin, setOrigin] = createSignal<number>();
  const [hover, setHover] = createSignal<number>();
  const [from, setFrom] = createSignal(timeText(initial.since));
  const [to, setTo] = createSignal(endText(initial.until));
  const [editedEnd, setEditedEnd] = createSignal(true);
  let grid: HTMLDivElement | undefined;

  const range = createMemo(() => {
    const { since, until } = base();
    return {
      since: from() === timeText(since) ? since : localTime(dayStart(since), from(), false),
      until: to() === endText(until) ? until : localTime(dayStart(until - 1), to(), true),
    };
  });
  const wrongFrom = () => !Number.isFinite(range().since) || !editedEnd() && range().since >= range().until;
  const wrongTo = () => !Number.isFinite(range().until) || editedEnd() && range().since >= range().until;
  const valid = () => !wrongFrom() && !wrongTo();
  createEffect(() => ({ mode: mode(), range: range() }), next => {
    if (next.mode === 'any') p.preview();
    else if (valid()) p.preview(next.range);
  });
  const width = () => valid() ? historyWidth(range()) : historyWidth(base());
  const displayWidth = () => {
    const rounded = Math.round(width() / 1000) * 1000;
    return rounded ? historyBucketSpan(rounded).replace(/(\d)([dhms])/g, '$1 $2 ').replace(' m ', ' min ').trim() : '<1 s';
  };
  const dayRange = () => mode() === 'any' ? undefined :
    origin() !== undefined && hover() !== undefined ? fullDays(origin()!, hover()!) : valid() ? range() : base();
  const days = createMemo(() => {
    const start = month(), end = startOfMonth(start, 1);
    const values: number[] = [];
    for (let date = start; date < end; date = dayStart(date, 1)) values.push(date);
    return values;
  });

  const showMonth = (date: number) => {
    setMonth(startOfMonth(date));
    setFocused(date);
  };
  const fill = (next: HistoryRange, nextMode: 'exact' | 'now' = 'exact') => {
    setOrigin(undefined);
    setHover(undefined);
    setMode(nextMode);
    setBase(next);
    setFrom(timeText(next.since));
    setTo(endText(next.until));
    showMonth(dayStart(next.until - 1));
  };
  createEffect(() => p.adjusted, next => { if (next) fill(next); });
  const chooseDay = (date: number) => {
    const first = origin();
    fill(fullDays(first ?? date, date));
    if (first === undefined) setOrigin(date);
    showMonth(date);
  };
  const changeTime = (end: boolean, value: string) => {
    setMode('exact');
    setOrigin(undefined);
    setHover(undefined);
    setEditedEnd(end);
    (end ? setTo : setFrom)(value);
  };
  const inRange = (date: number) => {
    const period = dayRange();
    return !!period && period.since < dayStart(date, 1) && period.until > date;
  };
  const apply = () => {
    if (mode() === 'any') p.apply(0);
    else if (valid()) p.apply(mode() === 'now' ? width() : range());
  };
  const focusDate = () => grid?.querySelector<HTMLButtonElement>(`[data-date="${focused()}"]`)?.focus({ preventScroll: true });
  const dayKey = (e: KeyboardEvent, date: number) => {
    const offsets: Record<string, number> = { ArrowLeft: -1, ArrowRight: 1, ArrowUp: -7, ArrowDown: 7 };
    const offset = offsets[e.key];
    if (offset === undefined && e.key !== 'PageUp' && e.key !== 'PageDown') return;
    e.preventDefault();
    const target = offset !== undefined ? dayStart(date, offset) : startOfMonth(date, e.key === 'PageUp' ? -1 : 1);
    if (target > today) return;
    showMonth(target);
    setHover(target);
    queueMicrotask(focusDate);
  };
  const changeMonth = (offset: number) => showMonth(startOfMonth(month(), offset));

  return <div class="history-calendar" role="group" aria-label="Choose time range"
    onKeyDown={e => {
      if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); p.close(); }
      if (isSubmitEnter(e) && e.target instanceof HTMLInputElement) { e.preventDefault(); apply(); }
    }}>
    <div>
      <div class="history-calendar-month">
        <Button cls="history-scale-less" label="Previous month" icon="chevron-right" iconOnly kind="quiet" onClick={() => changeMonth(-1)} />
        <Button label={monthLabel(month())} name={`Select all of ${monthLabel(month())}`} kind="quiet"
          onClick={() => fill({ since: month(), until: startOfMonth(month(), 1) })} />
        <Button label="Next month" icon="chevron-right" iconOnly kind="quiet"
          disabledReason={month() >= thisMonth ? 'Current month' : undefined} onClick={() => changeMonth(1)} />
      </div>
      <div class="history-calendar-days" ref={el => { grid = el; queueMicrotask(focusDate); }} onPointerLeave={() => setHover(undefined)}>
        <For each={['Mo', 'Tu', 'We', 'Th', 'Fr', 'Sa', 'Su']}>{name => <span aria-hidden="true">{name}</span>}</For>
        <For each={days()}>{date => <button type="button" data-date={date} aria-label={dateLabel(date)}
          class={{ 'history-calendar-first': inRange(date) && dayRange()!.since >= date,
            'history-calendar-last': inRange(date) && dayRange()!.until <= dayStart(date, 1) }}
          aria-pressed={inRange(date) ? 'true' : 'false'} disabled={date > today} tabindex={date === focused() ? 0 : -1}
          style={{ 'grid-column-start': date === month() ? String((new Date(date).getDay() + 6) % 7 + 1) : undefined }}
          onFocus={() => setFocused(date)} onPointerEnter={() => setHover(date)}
          onKeyDown={e => dayKey(e, date)} onClick={() => chooseDay(date)}>{dayOfMonthLabel(date)}</button>}</For>
      </div>
    </div>
    <div class="history-calendar-presets">
      <div class="history-calendar-span">
        <strong>{mode() === 'any' ? 'Any time' : valid() ? displayWidth() : '—'}</strong>
        <Show when={mode() !== 'any'}><span><Icon name="chart-no-axes-column" /> {valid() ? historyBucketSpan(width() / historyBucketCount) : '—'} / bar</span></Show>
      </div>
      <div class="history-calendar-lengths" role="group" aria-label="Window length">
        <For each={lengths}>{length => <Button label={historySpan(length)} kind="quiet" pressed={mode() !== 'any' && valid() && width() === length}
          onClick={() => {
            const until = mode() === 'any' ? now : valid() ? range().until : base().until;
            fill({ since: until - length, until });
          }} />}</For>
      </div>
      <div class="history-calendar-shortcuts" role="group" aria-label="Time presets">
        <Button label="Yesterday" kind="quiet" pressed={mode() === 'exact' && range().since === dayStart(today, -1) && range().until === today}
          onClick={() => fill(fullDays(dayStart(today, -1), dayStart(today, -1)))} />
        <Button label="Today" kind="quiet" pressed={mode() === 'exact' && range().since === today && range().until === now}
          onClick={() => fill({ since: today, until: Math.max(today + 1, now) })} />
        <Button label="To now" kind="quiet" pressed={mode() === 'now'} onClick={() => fill({ since: now - width(), until: now }, 'now')} />
        <Button label="Any time" kind="quiet" pressed={mode() === 'any'} onClick={() => {
          setMode('any'); setOrigin(undefined); setHover(undefined);
        }} />
      </div>
    </div>
    <div class="history-calendar-times">
      <div class="history-calendar-inputs">
        <label>From · {day(base().since)}<input value={from()} disabled={mode() === 'any'} aria-invalid={wrongFrom() && mode() !== 'any' ? 'true' : undefined}
          onFocus={e => e.currentTarget.select()} onInput={e => changeTime(false, e.currentTarget.value)} /></label>
        <label>To · {day(base().until - 1)}<input value={to()} disabled={mode() === 'any'} aria-invalid={wrongTo() && mode() !== 'any' ? 'true' : undefined}
          onFocus={e => e.currentTarget.select()} onInput={e => changeTime(true, e.currentTarget.value)} /></label>
      </div>
      <div class="history-calendar-actions">
        <span aria-live="polite">{mode() !== 'any' && !valid() ? 'Invalid time' : origin() !== undefined ? 'Pick end date' : ''}</span>
        <Button label="Cancel" kind="quiet" onClick={p.close} />
        <Button label="Apply" kind="primary" disabledReason={mode() !== 'any' && !valid() ? 'Check times' : undefined} onClick={apply} />
      </div>
    </div>
  </div>;
}
