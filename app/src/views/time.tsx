import { createEffect, createMemo, createSignal, For, Show } from 'solid-js';
import { Button, Empty, ErrorBanner, Icon, InlineForm, Skeleton, TextField } from '../../../packages/ui/src/index.ts';
import { scopeIds } from '../prefs.ts';
import { closeWork, useLocation, useSearch } from '../router.ts';
import { useOp } from '../store.ts';
import { change, count, dateTime, day, dur, periods, shownTime, taskTime } from './time-data.ts';

const path = '/history/time';

export function Time() {
  const [, go] = useLocation(), search = useSearch();
  const [anchor, setAnchor] = createSignal(Date.now());
  const query = createMemo(() => new URLSearchParams(search()));
  const period = createMemo(() => periods.find(p => p.name.toLowerCase() === query().get('period')) ?? periods[1]);
  const to = createMemo(() => period().width ? anchor() : Math.min(Number(query().get('to')) || anchor(), anchor()));
  const from = createMemo(() => period().width ? to() - period().width : Number(query().get('from')) || to() - 3 * day);
  const valid = () => from() >= -62135596800000 && from() < to();
  const read = useOp('analytics_task_time', () => valid() ? { ...scopeIds(), window: { from: from(), to: to() } } : null);
  const data = createMemo(() => taskTime(read.data?.tasks ?? [], from(), to()));
  const detail = () => query().get('detail');
  const drill = createMemo(() => data().drill(detail()));
  const selection = (name: string, start = from(), end = to()) => go(`${path}?period=${name}${name === 'own' ? `&from=${start}&to=${end}` : ''}`);
  const open = (id: string, opener: EventTarget | null) => {
    const next = new URLSearchParams(query()); next.set('detail', id);
    selected = id;
    scrollPort = opener instanceof HTMLElement ? opener.closest<HTMLElement>('.work-route') ?? undefined : undefined;
    scrollTop = scrollPort?.scrollTop ?? 0;
    go(`${path}?${next}`, { state: { timeDetail: true } });
  };
  let selected: string | undefined, detailHeading: HTMLHeadingElement | undefined;
  let scrollPort: HTMLElement | undefined, scrollTop = 0;
  createEffect(detail, next => {
    queueMicrotask(() => {
      if (next) detailHeading?.focus();
      else if (selected && scrollPort) {
        scrollPort.querySelector<HTMLElement>(`[data-return-key="${CSS.escape(selected)}"]`)?.focus({ preventScroll: true });
        scrollPort.scrollTop = scrollTop;
      }
    });
  });
  const back = () => {
    if (history.state?.timeDetail) history.back();
    else {
      const next = new URLSearchParams(query()); next.delete('detail');
      go(next.size ? `${path}?${next}` : path, { replace: true });
    }
  };
  const [editFrom, setFrom] = createSignal<string>(), [editTo, setTo] = createSignal<string>();
  const [rangeError, setRangeError] = createSignal('');
  const apply = (e: Event) => {
    e.preventDefault();
    const start = Date.parse((editFrom() ?? dateTime(from())) + 'Z');
    const end = Date.parse((editTo() ?? dateTime(to())) + 'Z');
    if (!(start < Math.min(end, anchor()))) return setRangeError('“From” has to be earlier than “To” and in the past.');
    setRangeError(''); setFrom(undefined); setTo(undefined);
    selection('own', start, end);
  };
  const reset = () => { setAnchor(Date.now()); setRangeError(''); setFrom(undefined); setTo(undefined); go(path); };
  return <div class="time-page" data-ui="time">
    <nav class="time-nav" aria-label="Time navigation"><Button kind="quiet" icon="arrow-left" label="History" onClick={() => closeWork('/history')} />
      <Button kind="quiet" icon="rotate-ccw" label="Reset" onClick={reset} /></nav>
    <h1>Time</h1>
    <div class="presets" role="group" aria-label="Period"><For each={periods}>{p =>
      <Button kind="quiet" label={p.name} pressed={period() === p} onClick={() => { setRangeError(''); setFrom(undefined); setTo(undefined); selection(p.name.toLowerCase()); }} />}
    </For></div>
    <Show when={!period().width}><InlineForm cls="time-form" onSubmit={apply}>
      <TextField type="datetime-local" label="From (UTC)" value={editFrom() ?? dateTime(from())} onChange={setFrom} />
      <TextField type="datetime-local" label="To (UTC)" value={editTo() ?? dateTime(to())} onChange={setTo} />
      <Button type="submit" label="Apply" /><Show when={rangeError()}><p role="alert">{rangeError()}</p></Show>
    </InlineForm></Show>
    <Show when={valid()} fallback={<Empty text="“From” has to be earlier than “To” and in the past." />}>
      <p class="muted">{period().intro && `${period().intro} · `}{shownTime(from())} – {shownTime(to())} UTC · compared with {period().before}</p>
      <Show when={read.data && !read.error} fallback={<Show when={read.error} fallback={<Skeleton rows={4} />}><ErrorBanner text="Task times could not be read." onRetry={read.reload} /></Show>}>
        <Show when={data().current.length} fallback={<Empty text={`No task finished in this period. Before: ${count(data().before.length)}. Pick a longer period.`} />}>
          <div class="time-columns" data-open={!!drill()}>
            <section class="panel time-overview">
              <Button cls="time-row time-hero" kind="quiet" label="Average time for one task, start to proof" returnKey="slowest" onClick={e => open('slowest', e.currentTarget)}>
                <span><small>Average time for one task, start to proof</small><span class="time-average"><b class="mono">{dur(data().avg)}</b> {data().compare ? change(data().avg, data().prior) : 'Too few tasks to compare fairly'}</span>
                  <small>{count(data().current.length)} finished · before: {data().before.length > 0 && `${dur(data().prior)}, `}{count(data().before.length)}</small></span><Icon name="chevron-right" />
              </Button>
              <For each={data().overview}>{s => <Button cls="time-row time-stage" kind="quiet" label={s.name} returnKey={s.name.toLowerCase()} name={`${s.name}, ${s.now === null ? 'no recorded time' : dur(s.now)}${s.before === null ? '' : `, before ${dur(s.before)}`}`} onClick={e => open(s.name.toLowerCase(), e.currentTarget)}>
                <span><b>{s.name}</b><small>{s.sub}</small></span>
                <span class="time-track" aria-hidden="true"><i style={{ width: `${(s.now ?? 0) / data().longest * 100}%` }} />
                  <Show when={s.before !== null}><em style={{ left: `${s.before! / data().longest * 100}%` }} /></Show></span>
                <span class="mono">{s.now === null ? '—' : dur(s.now)}</span>
                <small>{s.before !== null && <span aria-label={`Before: ${dur(s.before)}`}>{s.now !== null && Math.abs(s.now - s.before) >= Math.max(120000, s.before * .05) ? `${dur(Math.abs(s.now - s.before))} ${s.now < s.before ? 'faster' : 'slower'}` : ''}</span>}</small>
                <Icon name="chevron-right" />
              </Button>}</For>
              <small class="time-key"><i />This period <Show when={data().compare}>│ Before</Show></small>
            </section>
            <Show when={drill()} fallback={<div class="time-side">
              <Show when={data().biggest.length}><section class="panel"><h2>{data().biggest.length === 3 ? 'Three biggest delays' : 'Delays'}</h2>
                <For each={data().biggest}>{d => <Button cls="time-row" kind="quiet" label={d.name} returnKey={d.id} onClick={e => open(d.id, e.currentTarget)}>
                  <span><b>{d.name}</b><small>{d.step} · {count(d.rows.length)}</small></span>
                  <span class="time-value"><span class="mono">{dur(d.lost)}</span><small>lost in total</small></span><Icon name="chevron-right" />
                </Button>}</For></section></Show>
              <section class="panel"><h2>Over the period</h2>
                <p class="muted">Tallest bar {dur(data().tallest)} per task. Tap a bar to open that time.</p>
                <div class="time-bars" role="group" aria-label="Average time by period">
                  <For each={data().bars}>{b => <Button cls="time-bar" kind="quiet"
                    label={`${shownTime(b.start)} – ${shownTime(b.end)} UTC, ${b.n ? dur(b.ms) + ' per task, ' + count(b.n) : 'no task finished'}`}
                    name={`${shownTime(b.start)} – ${shownTime(b.end)} UTC, ${b.n ? dur(b.ms) + ' per task, ' + count(b.n) : 'no task finished'}`}
                    tip={`${shownTime(b.start)} – ${shownTime(b.end)} UTC`} onClick={() => selection('own', b.start, b.end)}>
                    <span aria-hidden="true" style={{ height: b.n ? `${b.ms / data().chartTop * 100}%` : undefined }}>{b.n ? '' : '–'}</span>
                  </Button>}</For>
                  <Show when={data().compare}><i class="time-baseline" style={{ bottom: `${data().prior / data().chartTop * 100}%` }} /></Show>
                </div>
                <div class="time-axis mono"><small>{shownTime(from())}</small><small>{shownTime(to())} UTC</small></div>
                <small class="time-key"><i />This period <Show when={data().compare}>│ Average before: {dur(data().prior)}</Show></small>
                <p class="muted time-note">Counts finished tasks only, with all their time, even if they started earlier. When there is no live proof, time ends at recorded merge or completion.</p>
              </section>
            </div>}>{d => <section class="panel time-detail">
              <Button kind="quiet" icon="arrow-left" label="Back" onClick={back} />
              <h2 ref={detailHeading} tabindex={-1}>{d().title}</h2><p class="muted">{d().note}</p>
              <Show when={d().heading}><h3>{d().heading}</h3></Show>
              <For each={[...d().rows].sort((a, b) => d().value(b) - d().value(a))}>{t => <Button cls="time-row" kind="quiet" label={t.title}
                onClick={e => go(`/tasks/${encodeURIComponent(t.id)}`, { retainSource: true, opener: e.currentTarget as HTMLElement })}>
                <span><b>{t.title}</b><small>{t.code && `${t.code} · `}Done {shownTime(t.at)} UTC</small></span>
                <span class="time-value mono">{dur(d().value(t))}</span><Icon name="chevron-right" />
              </Button>}</For>
            </section>}</Show>
          </div>
        </Show>
      </Show>
    </Show>
  </div>;
}
