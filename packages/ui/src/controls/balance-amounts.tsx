import { createMemo, createSignal, createUniqueId, For, Show } from 'solid-js';
import { Slider, SliderControl, SliderThumb, SliderTrack } from '@ui-sdk/solid/slider';
import { Button, ErrorBanner } from './primitives.tsx';
import { FillBar } from './metrics.tsx';
import { harnesses, balanceHarnesses } from '../registry.ts';

export const kinds = balanceHarnesses.map(h => h.id);
export type AgentKind = typeof kinds[number];
const initials = Object.fromEntries(balanceHarnesses.map(h => [h.id, h.balanceToken]));
export type Weights = [number, number, number];
export type Pick = { kind: AgentKind; reason?: string };
export type ShareEnd = { until: number | null; setBy: string | null; restore: Weights | null };
const utc = (ms: number) => new Date(ms).toLocaleString('en-GB', { timeZone: 'UTC', day: 'numeric', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false }) + ' · UTC';
export type AmountChange = { field: 'weights'; value: Weights | null; until?: number } | { field: 'switchPct'; id: string; value: number | null };
export type AmountActions = {
  preview: (change: AmountChange) => Promise<string>;
  apply: (change: AmountChange) => Promise<string>;
  undo: (receipt: string) => Promise<void>;
};
export type Quota = { id: string; name: string; used: number | null; resetText: string; switchPct?: number | null };

function paneOf(el: HTMLElement) {
  let pane = el.parentElement;
  while (pane && !/auto|scroll/.test(getComputedStyle(pane).overflowY)) pane = pane.parentElement;
  return pane;
}

function AmountReview(p: {
  actions: AmountActions; change: AmountChange;
  cancel: () => void; applied: (receipt: string) => void;
}) {
  const [result, setResult] = createSignal('');
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  let preview: HTMLSpanElement | undefined;
  let apply: HTMLSpanElement | undefined;
  requestAnimationFrame(() => preview?.querySelector('button')?.focus({ preventScroll: true }));
  async function run(action: () => Promise<void>) {
    setBusy(true);
    setError('');
    try { await action(); }
    catch (err) { setError(err instanceof Error ? err.message : 'The change could not be completed.'); }
    finally { setBusy(false); }
  }
  return <div class="amount-review">
    <Show when={result()}>{message => <p role="status">{message()}</p>}</Show>
    <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
    <div class="amount-actions">
      <Show when={result()} fallback={<span ref={el => { preview = el; }}>
        <Button label="Preview" kind="primary" busy={busy()} onClick={() => run(async () => {
          setResult(await p.actions.preview(p.change));
          requestAnimationFrame(() => apply?.querySelector('button')?.focus({ preventScroll: true }));
        })} />
      </span>}>
        <span ref={el => { apply = el; }}><Button label="Apply" kind="primary" busy={busy()}
          onClick={() => run(async () => p.applied(await p.actions.apply(p.change)))} /></span>
      </Show>
      <Button label="Cancel" kind="quiet" disabledReason={busy() ? 'Change in progress' : undefined} onClick={p.cancel} />
    </div>
  </div>;
}

const slots = Array.from({ length: 10 }, (_, i) => i);
const toSlots = (weights: Weights) => kinds.flatMap((kind, i) => Array<AgentKind>(weights[i]).fill(kind));
const summarize = (values: readonly AgentKind[]) => kinds.map(kind => values.filter(value => value === kind).length) as Weights;
const quotaName = (quota: Quota) => 'Quota line for ' + quota.name;
type Anchor = { opener: HTMLElement; pane: HTMLElement | null; top: number };
function anchorFor(opener: HTMLElement): Anchor {
  const pane = paneOf(opener);
  return { opener, pane, top: pane?.scrollTop ?? 0 };
}
function restore(anchor: Anchor) {
  requestAnimationFrame(() => {
    anchor.opener.focus({ preventScroll: true });
    if (anchor.pane) anchor.pane.scrollTop = anchor.top;
  });
}

export function ConversationShares(p: {
  weights: Weights | null; initialWeights: Weights; picks: Pick[] | null; actions: AmountActions; editable: boolean; ends?: ShareEnd | null;
}) {
  const [minutes, setMinutes] = createSignal('');
  const [endAt, setEndAt] = createSignal<number>();
  const minutesId = createUniqueId();
  const [draft, setDraft] = createSignal<AgentKind[] | null>();
  const [anchor, setAnchor] = createSignal<Anchor>();
  const [review, setReview] = createSignal(false);
  const [receipt, setReceipt] = createSignal('');
  const [error, setError] = createSignal('');
  const values = () => draft() ?? (p.weights ? toSlots(p.weights) : []);
  const counts = createMemo(() => summarize(values()));
  const hasZero = () => !!draft() && counts().includes(0);
  const validMinutes = () => !hasZero() || (Number.isInteger(Number(minutes())) && Number(minutes()) >= 1 && Number(minutes()) <= 10080);
  const change = (): AmountChange => ({ field: 'weights', value: draft() ? counts() : null, until: hasZero() ? endAt() : undefined });
  const toReview = (clear = false) => { setEndAt(hasZero() && !clear ? Date.now() + Number(minutes()) * 60000 : undefined); setReview(true); };
  let firstToken: HTMLButtonElement | undefined;
  const begin = (opener: HTMLElement) => {
    setAnchor(anchorFor(opener));
    setDraft(toSlots(p.weights ?? p.initialWeights));
    requestAnimationFrame(() => firstToken?.focus({ preventScroll: true }));
  };
  function close(next?: string) {
    const source = anchor();
    setAnchor(undefined);
    setDraft(undefined);
    setReview(false);
    setMinutes('');
    setEndAt(undefined);
    if (next) setReceipt(next);
    if (source) restore(source);
  }
  function cycle(i: number) {
    const next = [...values()];
    next[i] = kinds[(kinds.indexOf(next[i]) + 1) % kinds.length];
    setDraft(next);
  }
  let editButton: HTMLSpanElement | undefined;

  return <section class="panel amount-panel" aria-label="New conversations">
    <header class="amount-heading"><h2>New conversations</h2>
      <Show when={p.editable}><span hidden={!!anchor()} ref={el => { editButton = el; }}><Button label={p.weights ? 'Edit shares' : 'Set shares'} kind="quiet"
        onClick={event => begin(event.currentTarget as HTMLElement)} /></span></Show>
    </header>
    <div class="amount-pair">
      <div class="amount-column">
        <h3>Share per start</h3>
        <Show when={p.weights || draft()} fallback={<p class="muted">Uses the agent kind preference order.</p>}>
          <div class="amount-slots">
            <For each={slots}>{i => <Show when={anchor() && !review()}
              fallback={<span class="amount-slot" data-kind={values()[i]} aria-label={harnesses[values()[i]].label}>{initials[values()[i]]}</span>}>
              <button class="amount-slot" type="button" ref={el => { if (i === 0) firstToken = el; }} data-kind={values()[i]} aria-label={`Token ${i + 1}, ${harnesses[values()[i]].label}. Change agent kind`}
                onClick={() => cycle(i)}>{initials[values()[i]]}</button>
            </Show>}</For>
          </div>
          <p class="amount-sum" aria-live="polite">{kinds.map((kind, i) => `${harnesses[kind].label} ${counts()[i] * 10}%`).join(' · ')}</p>
        </Show>
        <Show when={anchor() && draft() && !review()}>
          <Slider class="amount-boundaries" min={0} max={10} step={1} value={[counts()[0], counts()[0] + counts()[1]]}
            onValueChange={value => {
              const positions = value as number[];
              setDraft(toSlots([positions[0], positions[1] - positions[0], 10 - positions[1]]));
            }}>
            <SliderControl class="amount-slider"><SliderTrack class="amount-track">
              <SliderThumb index={0} class="amount-thumb" aria-label="Codex and Antigravity boundary" />
              <SliderThumb index={1} class="amount-thumb" aria-label="Antigravity and Claude boundary" />
            </SliderTrack></SliderControl>
          </Slider>
          <p class="muted">Tap a token to change its kind, or drag a boundary.</p>
        </Show>
        <Show when={anchor() && !review() && hasZero()}>
          <label for={minutesId}>Restore after (minutes)</label>
          <input id={minutesId} class="quota-number" type="number" min="1" max="10080" step="1" required value={minutes()} aria-describedby={minutesId + '-help'}
            onInput={event => setMinutes(event.currentTarget.value)} />
          <p class="muted" id={minutesId + '-help'}>A zero share requires an end time, up to 7 days away.</p>
        </Show>
        <Show when={!anchor() && p.weights && p.ends?.until}>{until => <>
          <Show when={p.ends?.setBy}>{by => <p class="muted">Set by {by()}</p>}</Show>
          <p class="muted">Restores {p.ends?.restore ? 'previous shares' : 'preference order'} {utc(until())}</p>
        </>}</Show>
        <Show when={p.weights?.includes(0) || hasZero()}><p class="muted">A 0% kind can start when no kind with a share can take the task.</p></Show>
        <p class="muted">Each new conversation draws once. An unavailable kind passes the start to the next by weight.</p>
      </div>
      <div class="amount-column">
        <h3>Last ten starts</h3>
        <Show when={p.picks && p.picks.length} fallback={<p class="muted">{p.picks ? 'No new conversations yet.' : 'Recent routes unavailable.'}</p>}>
          <div class="amount-slots">
            <For each={slots}>{i => {
              const pick = () => p.picks?.[i];
              return <span class="amount-slot" data-kind={pick()?.kind} data-swap={pick()?.reason ? '' : undefined} aria-label={pick()?.reason ?? (pick() ? harnesses[pick()!.kind].label : 'No start')}>{pick() ? initials[pick()!.kind] : '·'}</span>;
            }}</For>
          </div>
          <For each={p.picks}>{(pick, i) => <Show when={pick.reason}><p class="amount-sum">Start {i() + 1} · {pick.reason}</p></Show>}</For>
        </Show>
      </div>
    </div>
    <Show when={anchor()}><Show when={review()} fallback={<div class="amount-actions">
      <Button label="Review shares" kind="primary" disabledReason={validMinutes() ? undefined : 'Enter minutes from 1 to 10080 for a zero share'} onClick={() => toReview()} />
      <Show when={p.weights}><Button label="Use preference order" kind="quiet" onClick={() => { setDraft(null); toReview(true); }} /></Show>
      <Button label="Cancel" kind="quiet" onClick={() => close()} />
    </div>}>
      <Show when={endAt()}>{at => <p>Zero shares end after {minutes()} minutes, at {utc(at())}. The earlier shares return then.</p>}</Show>
      <Show when={!draft()}><p>Return to Prefer, Normal and Avoid for new conversations.</p></Show>
      <AmountReview actions={p.actions} change={change()} cancel={() => close()} applied={close} />
    </Show></Show>
    <Show when={receipt() && !anchor()}><Button label="Undo shares" kind="quiet" onClick={async () => {
      try { await p.actions.undo(receipt()); setReceipt(''); setError(''); requestAnimationFrame(() => editButton?.querySelector('button')?.focus({ preventScroll: true })); }
      catch (err) { setError(err instanceof Error ? err.message : 'Undo failed.'); }
    }} /></Show>
    <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
  </section>;
}

export function AccountQuota(p: { quota: Quota; actions?: AmountActions }) {
  const [draft, setDraft] = createSignal<string>();
  const [review, setReview] = createSignal(false);
  const [receipt, setReceipt] = createSignal('');
  const [error, setError] = createSignal('');
  let anchor: Anchor | undefined;
  let input: HTMLInputElement | undefined;
  const id = createUniqueId();
  const line = () => draft() === undefined ? p.quota.switchPct ?? undefined : draft() === '' ? undefined : Number(draft());
  const valid = () => draft() === '' || (Number.isFinite(line()) && line()! > 0 && line()! <= 100);
  function begin(opener: HTMLElement) {
    anchor = anchorFor(opener);
    setDraft(String(p.quota.switchPct ?? 100));
    requestAnimationFrame(() => input?.focus({ preventScroll: true }));
  }
  function close(next?: string) {
    setDraft(undefined);
    setReview(false);
    if (next) setReceipt(next);
    if (anchor) restore(anchor);
  }
  return <div class="quota-amount">
    <div class="quota-bar">
      <FillBar total={p.quota.used == null ? null : 100} unit="percent"
        segments={p.quota.used == null ? [] : [{ label: 'Used', bytes: p.quota.used }]}
        lineAt={valid() || draft() === undefined ? line() : p.quota.switchPct ?? undefined} />
      <Show when={p.actions}>
        <input type="range" class="quota-range" min="1" max="100" step="1"
          value={(valid() ? line() : p.quota.switchPct) ?? 100}
          aria-label={quotaName(p.quota) + ', drag'}
          disabled={review()}
          aria-valuetext={line() == null ? 'No quota line' : `${line()} percent`}
          onInput={event => {
            if (draft() === undefined) anchor = anchorFor(event.currentTarget);
            setDraft(event.currentTarget.value);
          }} />
      </Show>
    </div>
    <div class="amount-actions quota-note">
      <span class="muted">{p.quota.resetText}</span>
      <Show when={p.actions} fallback={<Show when={p.quota.switchPct != null}><span>Line {p.quota.switchPct}%</span></Show>}>
        <button type="button" class="quota-edit" aria-label={quotaName(p.quota)}
          onClick={event => begin(event.currentTarget)}>{p.quota.switchPct != null ? 'Line ' + p.quota.switchPct + '%' : 'Set quota line'}</button>
      </Show>
    </div>
    <Show when={draft() !== undefined}>
      <Show when={review()} fallback={<div class="amount-review">
        <div class="amount-actions">
          <label for={id}>Do not go above</label>
          <input id={id} class="quota-number" ref={el => { input = el; }} type="number" min="0" max="100" step="any"
            value={draft()} onInput={event => setDraft(event.currentTarget.value)} />%
        </div>
        <p class="muted">Leave blank to clear the quota line.</p>
        <div class="amount-actions">
          <Button label="Review line" kind="primary" disabledReason={valid() ? undefined : 'Enter a percentage above 0 and up to 100'} onClick={() => setReview(true)} />
          <Button label="Cancel" kind="quiet" onClick={() => close()} />
        </div>
      </div>}>
        <p>{line() === undefined ? 'Clear the quota line.' : 'Do not go above ' + line() + '%.'}</p>
        <AmountReview actions={p.actions!} change={{ field: 'switchPct', id: p.quota.id, value: line() ?? null }} cancel={() => close()} applied={close} />
      </Show>
    </Show>
    <Show when={receipt() && draft() === undefined}><Button label="Undo quota line" kind="quiet" onClick={async () => {
      try { await p.actions!.undo(receipt()); setReceipt(''); setError(''); if (anchor) restore(anchor); }
      catch (err) { setError(err instanceof Error ? err.message : 'Undo failed.'); }
    }} /></Show>
    <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
  </div>;
}
