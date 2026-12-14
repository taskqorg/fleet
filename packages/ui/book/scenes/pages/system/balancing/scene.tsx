import { createMemo, createSignal, createStore, createUniqueId, For, onSettled, Show } from 'solid-js';
import { Button, Choice, DetailSection, Disclosure, ErrorBanner, AccountQuota, ConversationShares, Icon, ShareBar, duration, zonedTime, type AmountActions, type Weights } from '../../../../../src/index.ts';
import { clock, hour, initial, options, zeroShare, type Change, type Overview, type RowKind, type Window } from './fixture.ts';

const periods = [{ id: 'now', label: 'Now' }, { id: '24h', label: '24h' }, { id: '7d', label: '7d' }];
const presets = [
  { id: 'hour', label: 'One hour' },
  { id: 'evening', label: 'Until this evening' },
  { id: 'reset', label: 'Until its reset' },
  { id: 'manual', label: 'Until I change it' },
];
const sectionTitles = { agents: 'Agent kinds', accounts: 'Accounts', computers: 'Computers' };
const column = { display: 'grid', gap: 'var(--space-2)', 'min-inline-size': '0' };
const cluster = { display: 'flex', 'align-items': 'center', 'flex-wrap': 'wrap', gap: 'var(--space-2)' };
const panel = { padding: 'var(--space-3)', border: '1px solid var(--line)', 'border-radius': 'var(--radius-lg)' };
const stamp = (at: number) => zonedTime(at, 'UTC');
type Row = { id: string; name: string; value: string; until?: number | null; reset?: number | null };
type Edit = { kind: RowKind; row: Row; value: string; opener?: HTMLElement | null; pane?: HTMLElement; top: number };

export function BalancingStageOne(p: {
  data: Overview;
  window: Window;
  setWindow: (window: Window) => void;
  clock: number;
  /** The server's current time; the scene's fixed clock when absent. */
  now?: () => number | Promise<number>;
  preview: (change: Change) => Promise<string>;
  apply: (change: Change) => Promise<string | void>;
  undo: () => Promise<void>;
  openSpend: (opener: HTMLElement) => void;
  amounts?: AmountActions;
  startPreset?: boolean;
  startComputers?: boolean;
  startAccounts?: boolean;
}) {
  const [edit, setEdit] = createSignal<Edit | undefined>(p.startPreset ? { kind: 'accounts', row: p.data.accounts[2], value: 'out', top: 0 } : undefined);
  const [preset, setPreset] = createSignal(p.startPreset ? 'reset' : 'manual');
  const [review, setReview] = createSignal<{ change: Change; result: string }>();
  const [notice, setNotice] = createSignal('');
  const [appliedWarning, setAppliedWarning] = createSignal('');
  const [error, setError] = createSignal('');
  const [undoRow, setUndoRow] = createSignal<string>();
  const [busy, setBusy] = createSignal(false);
  const codingEffectId = createUniqueId();
  let editor: HTMLElement | undefined;
  let computers: HTMLDivElement | undefined;
  let accounts: HTMLDivElement | undefined;
  onSettled(() => {
    if (p.startPreset) editor?.scrollIntoView({ block: 'center' });
    if (p.startComputers) computers?.scrollIntoView({ block: 'start' });
    if (p.startAccounts) accounts?.scrollIntoView({ block: 'start' });
  });
  const availablePresets = () => presets.filter(x => x.id !== 'reset' || (edit()?.row.reset ?? 0) > p.clock);
  const split = createMemo(() => p.data.split[p.window].map((v, i) => ({
    label: ['Codex', 'Claude', 'Antigravity', 'Locked'][i], v, tone: (['d1', 'd2', 'd3', 'd4'] as const)[i], hatched: i === 3,
  })));

  function begin(kind: RowKind, row: Row, value: string, group?: HTMLElement) {
    if (busy() || value === row.value) return;
    const active = document.activeElement;
    const opener = active instanceof HTMLElement && group?.contains(active) ? active : group?.querySelector('button');
    let pane = group?.parentElement ?? undefined;
    while (pane && !/auto|scroll/.test(getComputedStyle(pane).overflowY)) pane = pane.parentElement ?? undefined;
    setError('');
    setReview(undefined);
    setPreset('manual');
    setEdit({ kind, row, value, opener, pane, top: pane?.scrollTop ?? 0 });
    requestAnimationFrame(() => editor?.focus());
  }

  function close(applied = false) {
    const source = edit();
    setEdit(undefined);
    setReview(undefined);
    setError('');
    requestAnimationFrame(() => {
      const selected = source?.opener?.parentElement?.querySelector<HTMLElement>('[aria-pressed="true"]');
      (applied ? selected ?? source?.opener : source?.opener)?.focus({ preventScroll: true });
      if (source?.pane) source.pane.scrollTop = source.top;
    });
  }

  async function run(action: () => Promise<void>) {
    if (busy()) return;
    setBusy(true);
    setError('');
    try { await action(); }
    catch (err) { setError(err instanceof Error ? err.message : 'Balancing could not be refreshed.'); }
    finally { setBusy(false); }
  }

  const returnTime = () => {
    if (preset() === 'hour') return p.clock + hour;
    if (preset() === 'reset') return edit()?.row.reset ?? null;
    if (preset() === 'evening') {
      const today = new Date(p.clock).setUTCHours(18, 0, 0, 0);
      return today > p.clock ? today : today + 24 * hour;
    }
    return null;
  };

  function switchFor(kind: RowKind, row: Row) {
    let group: HTMLDivElement | undefined;
    return <div ref={el => { group = el; }}>
      <Show when={kind !== 'agents' || p.data.installationEditable !== false}
        fallback={<span>{options[kind].find(option => option.id === row.value)?.label}</span>}>
        <Choice label={row.name + ' setting'} options={options[kind]} value={row.value} onChange={value => begin(kind, row, value, group)} />
      </Show>
      <Show when={row.until}>{at => <div class="muted">Returns {stamp(at())}</div>}</Show>
      <Show when={undoRow() === row.id}><Button label="Undo" icon="rotate-ccw" kind="quiet" busy={busy()} onClick={() => run(async () => {
        await p.undo();
        setUndoRow(undefined);
        setAppliedWarning('');
        setNotice('Previous setting and return time restored.');
        requestAnimationFrame(() => group?.querySelector<HTMLElement>('[aria-pressed="true"]')?.focus({ preventScroll: true }));
      })} /></Show>
      <Show when={undoRow() === row.id && appliedWarning()}>{warning => <p class="t-attention">{warning()}</p>}</Show>
    </div>;
  }

  function codingEffect(id: string, value: string) {
    const preferences = p.data.agents.find(agent => agent.id === id)?.codingPreferences;
    const effect = value === 'prefer' ? preferences?.prefer : value === 'avoid' ? preferences?.avoid : preferences?.default;
    if (!effect) return 'Ordinary coding model order is unavailable.';
    const first = 'First model with installation preferences: ' + effect.model + '.';
    return !effect.changesOrder
      ? 'Installation order stays the same. ' + first
      : first;
  }

  function editorFor(kind: RowKind, row: Row) {
    return <Show when={edit()?.kind === kind && edit()?.row.id === row.id && edit()}>{draft =>
      <section class="bal-review" aria-label="Review change" aria-describedby={kind === 'agents' ? codingEffectId : undefined} tabindex={-1} ref={el => { editor = el; }} style={{ ...panel, ...column }}>
        <strong>{draft().row.name} · {options[kind].find(x => x.id === draft().value)?.label}</strong>
        <Show when={kind === 'agents'}>
          <p id={codingEffectId} style={{ margin: 0 }}>{codingEffect(row.id, draft().value)}</p>
        </Show>
        <Show when={!review()}>
          <div class="muted">Return to the previous setting</div>
          <Choice label="Return time" options={availablePresets()} value={preset()} onChange={setPreset} />
        </Show>
        <div>{returnTime() ? 'Returns ' + stamp(returnTime()!) : 'Stays until you change it'}</div>
        <Show when={review()}>{r => <p role="status" style={{ margin: 0 }}>{r().result}</p>}</Show>
        <Show when={error()}>{msg => <ErrorBanner text={msg()} />}</Show>
        <div style={cluster}>
          <Show when={review()} fallback={<Button label="Preview" kind="primary" busy={busy()} onClick={() => run(async () => {
            const change = { kind, id: row.id, value: draft().value, until: returnTime() };
            setReview({ change, result: await p.preview(change) });
            requestAnimationFrame(() => editor?.querySelector<HTMLElement>('[data-bal-apply] button')?.focus({ preventScroll: true }));
          })} />}>{r => <span data-bal-apply><Button label="Apply" kind="primary" busy={busy()} onClick={() => run(async () => {
            const warning = await p.apply(r().change);
            setUndoRow(row.id);
            setAppliedWarning(warning || '');
            setNotice(warning || ('Change applied to ' + row.name + '.'));
            close(true);
          })} /></span>}</Show>
          <Button label="Cancel" kind="quiet" disabledReason={busy() ? 'Change in progress' : undefined} onClick={() => close()} />
        </div>
      </section>
    }</Show>;
  }

  const runs = (n: number) => <span style={cluster} aria-label={n + ' running'}><Icon name="activity" label="Running" /><span class="mono">{n}</span></span>;
  const initialWeights = (): Weights => {
    const first = p.data.agents.find(a => a.value === 'prefer') ?? p.data.agents[0];
    return first?.id === 'antigravity' ? [0, 10, 0] : first?.id === 'claude' ? [0, 0, 10] : [10, 0, 0];
  };
  const scope = () => <p class="muted" style={{ margin: '0 0 var(--space-1)' }}>Changes apply to new conversations only.</p>;

  return <article class="detail live" data-ui="balancing" data-balancing-ready aria-label="Balancing" style={{ ...column, gap: 'var(--space-3)' }}>
    <header class="bal-title"><h1 style={{ margin: 0 }}>Balancing</h1>
      <Button label="Spend" kind="quiet" onClick={e => p.openSpend(e.currentTarget as HTMLElement)} />
    </header>
    <section class="bal-now" aria-label="Now" style={panel}>
      <div style={column}><h2 style={{ margin: 0 }}>Now</h2>
        <strong>{p.data.next}</strong>
        <Show when={p.data.preferredBlocked}><span class="muted">{p.data.preferredBlocked}</span></Show>
      </div>
      <div style={column}>
        <strong>Runs now</strong>
        <dl class="bal-running"><For each={p.data.agents}>{a => <div><dt>{a.name}</dt><dd class="mono">{a.running}</dd></div>}</For></dl>
        <For each={p.data.queued} fallback={<span class="muted">No queued runs</span>}>{q =>
          <span style={cluster}><Icon name="clock" label="Queued" /> <strong class="mono">{q.count}</strong> <span>{q.reason}</span></span>
        }</For>
      </div>
    </section>
    <Show when={p.amounts}><ConversationShares weights={p.data.weights ?? null} initialWeights={initialWeights()} picks={p.data.picks ?? null} active={p.data.sharesActive} now={p.now ?? (() => p.clock)}
      actions={p.amounts!} editable={p.data.installationEditable !== false} /></Show>
    <DetailSection title="Actual split" action={<Choice label="Split window" options={periods} value={p.window} onChange={id => p.setWindow(id as Window)} />}>
      <ShareBar label="Actual split by subscription-equivalent value" parts={split()} value={String} percentOnly
        note="Locked work includes continuations and conversations tied to one agent kind." />
    </DetailSection>
    <span class="sr-only" role="status">{notice()}</span>
    <Show when={!edit() && error()}>{msg => <ErrorBanner text={msg()} />}</Show>
    <DetailSection title={sectionTitles.agents}>
      <p class="muted" style={{ margin: '0 0 var(--space-1)' }}>
        Installation preferences for new conversations.{' '}
        <Show when={p.data.installationEditable === false}>Owner access is required to edit.</Show>
      </p>
      <ul class="bal-list"><For each={p.data.agents}>{a => <li><div class="bal-row">
        <strong>{a.name}</strong><div>
          <div>Can start now · {a.availability}</div>
          <Show when={a.preference?.source === 'own'}>
            <div class="muted">Your preference · {options.agents.find(option => option.id === a.preference?.value)?.label}</div>
          </Show>
        </div>{switchFor('agents', a)}
      </div>{editorFor('agents', a)}</li>}</For></ul>
    </DetailSection>
    <div ref={el => { accounts = el; }} data-bal-accounts><DetailSection title={sectionTitles.accounts}>{scope()}
      <ul class="bal-list"><For each={p.data.accounts.map(account => account.id)}>{id => {
        const account = () => p.data.accounts.find(a => a.id === id)!;
        const quota = () => {
          const a = account();
          return { id: a.id, name: a.name, used: a.used, switchPct: a.switchPct,
            resetText: a.reset ? 'Resets in ' + duration((a.reset - p.clock) / 1000).text : 'Reset unknown' };
        };
        return <li><div class="bal-row">
          <strong>{account().name}</strong>
          <div class="bal-account">
            <AccountQuota quota={quota()} actions={(account().canEditQuota ?? (p.data.installationEditable !== false)) ? p.amounts : undefined} />
            <div class="bal-login"><div>Signed in · {account().ready.join(', ') || 'None'}</div>
              <Show when={account().unfinished.length}><div class="muted">Sign-in unfinished · {account().unfinished.join(', ')}</div></Show>
            </div>{runs(account().running)}
          </div>{switchFor('accounts', account())}
        </div>{editorFor('accounts', account())}</li>;
      }}</For></ul>
    </DetailSection>
    </div>
    <div ref={el => { computers = el; }} data-bal-computers><DetailSection title={sectionTitles.computers}>{scope()}
      <ul class="bal-list"><For each={p.data.computers}>{c => <li><div class="bal-row">
        <strong>{c.name}</strong><span style={cluster}><Icon name="activity" label="Running" /> <span class="mono">{c.running} / {c.slots}</span> slots</span>
        {switchFor('computers', c)}
      </div>{editorFor('computers', c)}</li>}</For></ul>
    </DetailSection>
    </div>
    <Disclosure summary="More settings">
      <ul><li>Recent picks</li><li>Model classes</li><li>Project restrictions</li><li>Soonest reset ordering</li><li>Model preferences</li></ul>
    </Disclosure>
  </article>;
}

export default function Scene(props: { path: string }) {
  const [window, setWindow] = createSignal<Window>('24h');
  const [data, setData] = createStore<Overview>(structuredClone(props.path.endsWith('-shares') ? zeroShare : initial));
  let previous: Change | undefined;
  let undoAmount: (() => void) | undefined;
  const amounts: AmountActions = {
    preview: async change => change.field === 'weights'
      ? (change.value ? 'Claude cannot start while Mac is out. Its draw goes to ' + (change.value[0] >= change.value[1] ? 'Codex.' : 'Antigravity.') : 'New conversations use the preference order.')
      : change.value == null ? 'Clear the quota line. Running work stays assigned.'
      : 'Stop assigning new conversations to this account at ' + change.value + '%. Running work stays assigned.',
    apply: async change => {
      if (change.field === 'weights') {
        const original = data.weights, active = data.sharesActive;
        undoAmount = () => setData(state => { state.weights = original; state.sharesActive = active; });
        setData(state => {
          state.weights = change.value;
          state.sharesActive = change.until ? { setBy: 'Alex Morgan', until: change.until, restores: original ? [...original] as Weights : null } : null;
        });
      } else {
        const original = data.accounts.find(account => account.id === change.id)?.switchPct;
        const update = (value: number | null | undefined) => setData(state => { const account = state.accounts.find(a => a.id === change.id); if (account) account.switchPct = value; });
        undoAmount = () => update(original);
        update(change.value);
      }
      return 'fixture-change';
    },
    undo: async () => { undoAmount?.(); undoAmount = undefined; },
  };
  const row = (c: Change) => data[c.kind].find(item => item.id === c.id);
  function update(c: Change) {
    setData(draft => {
      const item = draft[c.kind].find(entry => entry.id === c.id);
      if (item) Object.assign(item, { value: c.value, until: c.until });
    });
  }
  return <BalancingStageOne data={data} window={window()} setWindow={setWindow} clock={clock}
    amounts={amounts} startAccounts={props.path.endsWith('-accounts')}
    startPreset={props.path.endsWith('-preset')} startComputers={props.path.endsWith('-computers')}
    preview={async () => 'No queued runs would move. Running work stays assigned.'}
    apply={async c => {
      const item = row(c);
      if (!item) return;
      previous = { ...c, value: item.value, until: 'until' in item ? item.until as number | null : null };
      update(c);
    }}
    undo={async () => { if (previous) update(previous); previous = undefined; }}
    openSpend={() => { location.hash = '/spend/quota-headline'; }} />;
}
