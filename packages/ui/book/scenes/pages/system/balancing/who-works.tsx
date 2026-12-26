import { createSignal, For, Show } from 'solid-js';
import { Button, Choice, ErrorBanner, Icon, InlineForm, Sparkline, count, duration, harnesses, utcDateRange } from '../../../../../src/index.ts';
type Worker = { harness: string; model: string; effort?: string; days: number[]; runs: number; usualMs: number | null };
type Revision = { head: number; message: string; synced: boolean };
export type RoleActivity = { dates: string[]; workers: Record<string, Worker[]>; revisions: Record<string, Revision> };
export const roleChangeMessage = 'Change the role order from Balancing';

const roles = [
  { id: 'coding', name: 'Coder', note: '' },
  { id: 'coding-recovery', name: 'Recovery', note: 'Stronger models for failed work.' },
  { id: 'reviewer', name: 'Reviewer', note: 'The one who did not write the change.' },
  { id: 'designer', name: 'Designer', note: 'Only Codex can do this now.' },
  { id: 'strong', name: 'PM', note: 'Project PM bots use this order too.' },
] as const;
type Role = typeof roles[number];
type SaveOrder = (id: string, revision: number, harness: string) => Promise<void>;
type UndoOrder = (id: string, revision: number) => Promise<void>;

const comparisons: Record<string, Record<string, string>> = {
  coding: {
    codex: 'One server fix: correct, 6 min',
    antigravity: 'One server fix: correct, 7 min',
    claude: 'One server fix: correct, 6 min, one small repair',
  },
  reviewer: {
    codex: 'Found the known fault, 50 s',
    claude: 'Missed the known fault, named other real ones, 62 s',
  },
  designer: { codex: 'Drew one page in 5 min; the owner chose another agent’s draft' },
};
const comparisonDate = '26 Dec 2026';
const modelNames: Record<string, string> = { 'gpt-6.2-sol': 'Sol', 'gemini-4-neon-medium': 'Neon', sonnet: 'Sonnet', opus: 'Opus' };
const agent = (harness: string) => harnesses[harness]?.label ?? harness;
const model = (w: Worker) => w.effort === 'high' && w.model === 'gpt-6.2-sol' ? 'Sol Pro' : modelNames[w.model] ?? w.model;
const label = (w: Worker) => [agent(w.harness), model(w)].filter(Boolean).join(' ');

function RolePanel(p: { role: Role; workers?: Worker[]; revision?: Revision; save?: SaveOrder; undo?: UndoOrder }) {
  const [draft, setDraft] = createSignal<{ revision: number; reserves: Worker[] }>();
  const [pick, setPick] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [notice, setNotice] = createSignal('');
  let panel: HTMLElement | undefined, opener: HTMLElement | undefined, scroller: HTMLElement | null, top: number;

  function remember(button: HTMLElement | undefined) {
    opener = button;
    scroller = opener?.parentElement ?? null;
    while (scroller && !/auto|scroll/.test(getComputedStyle(scroller).overflowY)) scroller = scroller.parentElement;
    top = scroller?.scrollTop ?? 0;
  }
  function begin(e: MouseEvent) {
    remember(e.currentTarget as HTMLElement);
    const reserves = p.workers!.slice(1);
    setPick(reserves.length === 1 ? reserves[0].harness : '');
    setError('');
    setDraft({ revision: p.revision!.head, reserves });
  }
  function close() {
    setDraft(undefined);
    setError('');
    requestAnimationFrame(() => {
      (opener?.isConnected ? opener : panel?.querySelector<HTMLElement>('.who-change'))?.focus({ preventScroll: true });
      if (scroller) scroller.scrollTop = top;
    });
  }
  async function run(action: () => Promise<void>) {
    if (busy()) return;
    setBusy(true);
    setError('');
    try { await action(); }
    catch (err) { setError(err instanceof Error ? err.message : 'Could not save the order.'); }
    finally { setBusy(false); }
  }
  function save() {
    void run(async () => {
      await p.save!(p.role.id, draft()!.revision, pick());
      setNotice('Order saved.');
      close();
    });
  }
  const effect = () => {
    const first = agent(pick());
    const review = pick() === 'codex' ? ' Claude may review more often.' : pick() === 'claude' ? ' Codex may review more often.' : ' Either Codex or Claude can review.';
    return p.role.id === 'coding'
      ? `${first} goes first in the coding order.${review}`
      : `${first} goes first in the PM order, including for project PM bots using it.`;
  };
  return <section class="who-role" aria-label={p.role.name} ref={el => { panel = el; }}>
    <header class="bal-title"><div><h3>{p.role.name}</h3><Show when={p.role.note}><div class="muted">{p.role.note}</div></Show></div>
      <div class="who-actions">
        <Show when={p.save && p.revision && (p.workers?.length ?? 0) > 1}>
          <Button label="Change" name={`Change ${p.role.name} order`} kind="quiet" cls="who-change" expanded={!!draft()} disabledReason={busy() ? 'Saving order' : undefined}
            onClick={e => draft() ? close() : begin(e)} />
        </Show>
        <Show when={!draft() && p.undo && p.revision?.message === roleChangeMessage}>
          <Button label="Undo" name={`Undo ${p.role.name} order change`} kind="quiet" busy={busy()}
            disabledReason={!p.revision?.synced ? 'Undo is available when the saved order reaches the repository.' : undefined}
            onClick={e => {
              remember((e.currentTarget as HTMLElement).parentElement?.querySelector<HTMLElement>('.who-change') ?? undefined);
              void run(async () => {
                await p.undo!(p.role.id, p.revision!.head);
                setNotice('Previous order restored.');
                close();
              });
            }} />
        </Show>
      </div>
    </header>
    <ul class="who-workers"><For each={p.workers} fallback={<li class="muted">Order and runs unknown</li>}>{(w, i) => {
      const main = () => i() === 0 && p.role.id !== 'reviewer';
      const comparison = () => comparisons[p.role.id]?.[w.harness];
      return <li class={{ 'who-main': main() }}>
        <div class="who-worker">
          <span class="who-name"><Show when={main()}><strong class="who-mark">Main</strong>{' '}</Show><strong>{agent(w.harness)}</strong> {model(w)}</span>
          <Sparkline values={w.days.map(n => n || null)} ceiling={Math.max(1, ...p.workers!.flatMap(worker => worker.days))}
            label={`${label(w)}, daily runs, oldest first. ${w.days.join(', ')}`} />
          <span class="who-stat mono"><span><Icon name="activity" label="Runs" /> {count(w.runs).text}</span>
            <span><span class="sr-only">Usual run time </span>{w.usualMs == null ? 'Unknown' : duration(w.usualMs / 1000).text}</span></span>
        </div>
        <div class="muted who-comparison"><Show when={comparison()} fallback="Not compared yet"><time datetime="2026-12-26">{comparisonDate}</time> · {comparison()}</Show></div>
      </li>;
    }}</For></ul>
    <Show when={draft()}>{d => <div class="bal-review who-edit" tabindex={-1} ref={el => requestAnimationFrame(() => el.focus())}>
      <InlineForm label={`Choose who gets new ${p.role.name} work first`} onSubmit={e => { e.preventDefault(); if (pick()) save(); }}
        onKeyDown={e => { if (e.key === 'Escape' && !busy()) close(); }}>
        <strong>Choose who gets new work first</strong>
        <Show when={d().reserves.length > 1}>
          <Choice wrapLabels label="Agent" options={d().reserves.map(w => ({ id: w.harness, label: label(w) }))} value={pick()} onChange={setPick} />
        </Show>
        <p><Show when={pick()}>{effect()}{' '}</Show>Shares and preferences apply first. New conversations only.</p>
        <div class="who-actions">
          <Button label="Save" type="submit" kind="primary" busy={busy()} disabledReason={!pick() ? 'Choose an agent' : undefined} />
          <Button label="Cancel" kind="quiet" disabledReason={busy() ? 'Saving order' : undefined} onClick={close} />
        </div>
      </InlineForm>
    </div>}</Show>
    <Show when={error()}>{msg => <ErrorBanner text={msg()} />}</Show>
    <span class="sr-only" role="status">{notice()}</span>
  </section>;
}

export function WhoWorks(p: { data?: RoleActivity | null; save?: SaveOrder; undo?: UndoOrder }) {
  const period = () => {
    const days = p.data?.dates;
    if (!days?.length) return 'Daily runs · UTC';
    return `Daily runs · ${utcDateRange(new Date(days[0]), new Date(days.at(-1)!))} UTC`;
  };
  return <section class="who-works" aria-label="Who works">
    <header class="bal-title"><h2>Who works</h2><span class="muted">{period()}</span></header>
    <div class="who-grid"><For each={roles}>{role => <RolePanel role={role} workers={p.data?.workers[role.id]}
      revision={p.data?.revisions[role.id]} save={p.save} undo={p.undo} />}</For></div>
  </section>;
}
