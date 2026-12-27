import { createSignal, createStore, createUniqueId, For, onSettled, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Button, Choice, DetailSection, ErrorBanner, AccountQuota, ConversationShares, Icon, duration, zonedTime, type AmountActions, type Weights } from '../../../../../src/index.ts';
import { clock, hour, initial, initialRoles, options, zeroShare, type Change, type Overview, type RowKind } from './fixture.ts';

import { roleChangeMessage, WhoWorks } from './who-works.tsx';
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
type WriteResult = { warning?: string | null; unconfirmed?: true };

export function BalancingFrame(p: { openSpend: (opener: HTMLElement) => void; children: JSX.Element }) {
  return <article class="detail live" data-ui="balancing" aria-label="Balancing" style={{ ...column, gap: 'var(--space-2)' }}>
    <header class="bal-title"><h1 style={{ margin: 0 }}>Balancing</h1>
      <Button label="Spend" kind="quiet" onClick={e => p.openSpend(e.currentTarget as HTMLElement)} />
    </header>
    {p.children}
  </article>;
}

export function BalancingStageOne(p: {
  data: Overview;
  clock: number;
  /** The server's current time; the scene's fixed clock when absent. */
  now?: () => number | Promise<number>;
  preview: (change: Change) => Promise<string>;
  apply: (change: Change) => Promise<WriteResult | void>;
  undo: () => Promise<WriteResult | void>;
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

  function begin(kind: RowKind, row: Row, value: string, group?: HTMLElement) {
    const replaceTimedPrefer = kind === 'agents' && value === 'prefer' && !!row.until;
    if (busy() || (value === row.value && !replaceTimedPrefer)) return;
    const active = document.activeElement;
    const opener = active instanceof HTMLElement && group?.contains(active) ? active : group?.querySelector('button');
    let pane = group?.parentElement ?? undefined;
    while (pane && (pane.scrollHeight <= pane.clientHeight || !/auto|scroll/.test(getComputedStyle(pane).overflowY))) {
      pane = pane.parentElement ?? undefined;
    }
    setError('');
    setReview(undefined);
    setPreset(kind === 'agents' && value === 'avoid' ? 'hour' : 'manual');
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

  function showUnconfirmed() {
    setUndoRow(undefined);
    setAppliedWarning('');
    setError('The result could not be confirmed. Review the saved setting before making another change.');
  }

  const returnTime = (at = p.clock) => {
    if (preset() === 'hour') return at + hour;
    if (preset() === 'reset') return edit()?.row.reset ?? null;
    if (preset() === 'evening') {
      const today = new Date(at).setUTCHours(18, 0, 0, 0);
      return today > at ? today : today + 24 * hour;
    }
    return null;
  };

  function switchFor(kind: RowKind, row: () => Row) {
    let group: HTMLDivElement | undefined;
    return <div ref={el => { group = el; }}>
      <Show when={kind !== 'agents' || p.data.installationEditable !== false}
        fallback={<span>{options[kind].find(option => option.id === row().value)?.label}</span>}>
        <Choice label={row().name + ' setting'} options={options[kind]} value={row().value} onChange={value => begin(kind, row(), value, group)} />
      </Show>
      <Show when={row().until}>{at => <div class="muted">Returns {stamp(at())}</div>}</Show>
      <Show when={undoRow() === row().id}><Button label="Undo" icon="rotate-ccw" kind="quiet" busy={busy()} onClick={() => run(async () => {
        const result = await p.undo();
        if (result?.unconfirmed) {
          showUnconfirmed();
          requestAnimationFrame(() => group?.querySelector<HTMLElement>('[aria-pressed="true"]')?.focus({ preventScroll: true }));
          return;
        }
        setUndoRow(undefined);
        setAppliedWarning('');
        setNotice('Previous setting and return time restored.');
        requestAnimationFrame(() => group?.querySelector<HTMLElement>('[aria-pressed="true"]')?.focus({ preventScroll: true }));
      })} /></Show>
      <Show when={undoRow() === row().id && appliedWarning()}>{warning => <p class="t-attention">{warning()}</p>}</Show>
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

  function editorFor(kind: RowKind, id: string) {
    const showDuration = () => kind !== 'agents' || edit()?.value !== 'default';
    const shownReturn = () => {
      const preview = review();
      return preview ? preview.change.until : returnTime();
    };
    return <Show when={edit()?.kind === kind && edit()?.row.id === id && edit()}>{draft =>
      <section class="bal-review" aria-label="Review change" aria-describedby={kind === 'agents' ? codingEffectId : undefined} tabindex={-1} ref={el => { editor = el; }} style={{ ...panel, ...column }}>
        <strong>{draft().row.name} · {options[kind].find(x => x.id === draft().value)?.label}</strong>
        <Show when={kind === 'agents'}>
          <p id={codingEffectId} style={{ margin: 0 }}>{codingEffect(id, draft().value)}</p>
        </Show>
        <Show when={!review() && showDuration()}>
          <div class="muted">{kind === 'agents' ? 'Duration' : 'Return to the previous setting'}</div>
          <Choice label={kind === 'agents' ? 'Duration' : 'Return time'} options={availablePresets()} value={preset()} onChange={value => { if (!busy()) setPreset(value); }} />
        </Show>
        <Show when={showDuration() && (kind !== 'agents' || preset() !== 'manual' || review())}><div>{shownReturn() ? 'Returns ' + stamp(shownReturn()!) : 'Stays until you change it'}</div></Show>
        <Show when={review()}>{r => <p role="status" style={{ margin: 0 }}>{r().result}</p>}</Show>
        <Show when={error()}>{msg => <ErrorBanner text={msg()} />}</Show>
        <div style={cluster}>
          <Show when={review()} fallback={<Button label="Preview" kind="primary" busy={busy()} onClick={() => run(async () => {
            const change = { kind, id, value: draft().value, until: returnTime(p.now && (preset() === 'hour' || preset() === 'evening') ? await p.now() : p.clock) };
            setReview({ change, result: await p.preview(change) });
            requestAnimationFrame(() => editor?.querySelector<HTMLElement>('[data-bal-apply] button')?.focus({ preventScroll: true }));
          })} />}>{r => <span data-bal-apply><Button label="Apply" kind="primary" busy={busy()} onClick={() => run(async () => {
            const result = await p.apply(r().change);
            if (result?.unconfirmed) {
              close(true);
              showUnconfirmed();
              return;
            }
            const warning = result?.warning;
            setUndoRow(id);
            setAppliedWarning(warning || '');
            setNotice(warning || ('Change applied to ' + draft().row.name + '.'));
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

  return <div data-balancing-ready style={column}>
    <Show when={p.amounts}><ConversationShares weights={p.data.weights ?? null} initialWeights={initialWeights()} picks={p.data.picks ?? null} active={p.data.sharesActive} now={p.now ?? (() => p.clock)}
      actions={p.amounts!} editable={p.data.installationEditable !== false} /></Show>
    <DetailSection title="Runs now">
      <dl class="bal-running"><For each={p.data.agents}>{a => <div><dt>{a.name}</dt><dd class="mono">{a.running}</dd></div>}</For></dl>
      <For each={p.data.queued} fallback={<span class="muted">No queued runs</span>}>{q =>
        <span style={cluster}><Icon name="clock" label="Queued" /> <strong class="mono">{q.count}</strong> <span>{q.reason}</span></span>
      }</For>
    </DetailSection>
    <span class="sr-only" role="status">{notice()}</span>
    <Show when={!edit() && error()}>{msg => <ErrorBanner text={msg()} />}</Show>
    <DetailSection title={sectionTitles.agents}>
      <p class="muted" style={{ margin: '0 0 var(--space-1)' }}>
        Preferences apply to new conversations.{' '}
        <Show when={p.data.installationEditable === false}>Owner access is required to edit.</Show>
      </p>
      <ul class="bal-list"><For each={p.data.agents.map(agent => agent.id)}>{id => {
        const agent = () => p.data.agents.find(a => a.id === id)!;
        return <li><div class="bal-row">
          <strong>{agent().name}</strong><div>
            <div>Can start now · {agent().availability}</div>
            <Show when={agent().preference?.source === 'own'}>
              <div class="muted">Your preference · {options.agents.find(option => option.id === agent().preference?.value)?.label}</div>
            </Show>
          </div>{switchFor('agents', agent)}
        </div>{editorFor('agents', id)}</li>;
      }}</For></ul>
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
          </div>{switchFor('accounts', account)}
        </div>{editorFor('accounts', id)}</li>;
      }}</For></ul>
    </DetailSection>
    </div>
    <div ref={el => { computers = el; }} data-bal-computers><DetailSection title={sectionTitles.computers}>{scope()}
      <ul class="bal-list"><For each={p.data.computers}>{c => <li><div class="bal-row">
        <strong>{c.name}</strong><span style={cluster}><Icon name="activity" label="Running" /> <span class="mono">{c.running} / {c.slots}</span> slots</span>
        {switchFor('computers', () => c)}
      </div>{editorFor('computers', c.id)}</li>}</For></ul>
    </DetailSection>
    </div>
  </div>;
}

export default function Scene(props: { path: string }) {
  const [roles, setRoles] = createSignal(initialRoles);
  const undoRole = new Map<string, typeof initialRoles.workers[string]>();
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
  return <BalancingFrame openSpend={() => { location.hash = '/spend/quota-headline'; }}>
    <WhoWorks data={roles()} save={async (id, _revision, harness) => {
      const previous = roles();
      const workers = previous.workers[id];
      undoRole.set(id, workers);
      setRoles({ ...previous,
        revisions: { ...previous.revisions, [id]: { head: 2, message: roleChangeMessage } },
        workers: { ...previous.workers, [id]: [...workers.filter(w => w.harness === harness), ...workers.filter(w => w.harness !== harness)] },
      });
    }} undo={async id => {
      const current = roles();
      setRoles({ ...current, revisions: { ...current.revisions, [id]: initialRoles.revisions[id] },
        workers: { ...current.workers, [id]: undoRole.get(id)! },
      });
    }} />
    <BalancingStageOne data={data} clock={clock}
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
    />
  </BalancingFrame>;
}
