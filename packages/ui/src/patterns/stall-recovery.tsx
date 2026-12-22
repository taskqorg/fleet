import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { EntityCode } from '../controls/overlays.tsx';
import { Button } from '../controls/primitives.tsx';
import { RowCheck, SelectBar } from '../controls/lists.tsx';
import type { IconName } from '../registry.ts';

export type RecoveryAction = 'retry' | 'diagnose' | 'master' | 'cancel';
export type RecoveryItem = { decisionId: string; taskCode: string; title: string; actions: RecoveryAction[] };
export type RecoveryResult = {
  decisionId: string;
  status: 'applied' | 'refused' | 'unconfirmed';
  detail?: string;
};

export type RecoveryReceipt = { action: RecoveryAction; rows: (RecoveryItem & RecoveryResult)[] };
export type RecoveryView = {
  open: boolean;
  busy: boolean;
  selection: string[];
  receipt: RecoveryReceipt | null;
  handled: string[];
};
export const newRecoveryView = (): RecoveryView => ({ open: false, busy: false, selection: [], receipt: null, handled: [] });

const actionInfo: { id: RecoveryAction; label: string; icon: IconName; done: string }[] = [
  { id: 'retry', label: 'Retry', icon: 'rotate-ccw', done: 'Continuation admitted' },
  { id: 'diagnose', label: 'Diagnose', icon: 'activity', done: 'Diagnosis queued' },
  // Offered instead of Diagnose when no duty or PM bot can take the turn: the task's master gets an addressed item.
  { id: 'master', label: 'Master investigates', icon: 'bot', done: 'Master notified' },
  { id: 'cancel', label: 'Cancel', icon: 'circle-x', done: 'Cancellation applied' },
];

/** Shared recovery composition. Callers provide only decisions already actionable for this person. */
export function StallRecovery(p: {
  items: RecoveryItem[];
  apply: (action: RecoveryAction, ids: string[]) => Promise<RecoveryResult[]>;
  view?: { value: RecoveryView };
  taskLink?: (row: RecoveryItem) => JSX.Element;
}) {
  const [local, setLocal] = createSignal(newRecoveryView());
  const localView = { get value() { return local(); }, set value(value: RecoveryView) { setLocal(value); } };
  const view = p.view ?? localView;
  const update = (patch: Partial<RecoveryView>) => { view.value = { ...view.value, ...patch }; };
  const open = () => view.value.open;
  const busy = () => view.value.busy;
  const selection = () => view.value.selection;
  const receipt = () => view.value.receipt;
  const [confirmation, setConfirmation] = createSignal<RecoveryItem[] | null>(null);
  let root: HTMLElement | undefined;
  const focus = (selector: string) => requestAnimationFrame(() => root?.querySelector<HTMLElement>(selector)?.focus({ preventScroll: true }));
  const available = createMemo(() => p.items.filter(row => !view.value.handled.includes(row.decisionId)));
  const checked = createMemo(() => available().filter(row => selection().includes(row.decisionId)));
  const eligible = (id: RecoveryAction) => checked().filter(row => row.actions.includes(id));
  const protectedChange = () => busy() || !!confirmation();
  const dismiss = () => {
    setConfirmation(null);
    focus('.select-bar button:last-of-type');
  };
  const exit = () => {
    if (busy()) return;
    if (confirmation()) { dismiss(); return; }
    update({ selection: [], open: false });
    focus('.recovery-open');
  };
  const toggle = (id: string) => {
    const selected = selection();
    update({ selection: selected.includes(id) ? selected.filter(x => x !== id) : [...selected, id] });
  };
  const run = async (action: RecoveryAction, target: RecoveryItem[]) => {
    if (busy() || target.length === 0) return;
    update({ busy: true });
    setConfirmation(null);
    const ids = target.map(row => row.decisionId);
    let reply: RecoveryResult[] = [];
    try { reply = await p.apply(action, ids); } catch { /* A missing result is unconfirmed. */ }
    const rows = target.map(row => {
      const result = reply.find(item => item.decisionId === row.decisionId);
      return { ...row, ...(result ?? { status: 'unconfirmed' as const }) };
    });
    update({
      receipt: { action, rows },
      handled: [...view.value.handled, ...rows.filter(row => row.status !== 'refused').map(row => row.decisionId)],
      selection: selection().filter(id => !ids.includes(id)),
      busy: false,
    });
    focus('.recovery-outcome');
  };
  const choose = (action: RecoveryAction) => {
    const target = eligible(action);
    if (protectedChange() || !target.length) return;
    if (action === 'cancel') {
      setConfirmation(target);
      focus('[aria-label="Keep working"]');
    } else void run(action, target);
  };
  // Master investigates replaces Diagnose on a card; it is shown only while some task offers it.
  const shown = createMemo(() => actionInfo.filter(action => action.id !== 'master' || available().some(row => row.actions.includes('master'))));
  const mixed = () => shown().filter(action => eligible(action.id).length < checked().length);
  const labelFor = (status: RecoveryResult['status']) =>
    status === 'applied' ? actionInfo.find(x => x.id === receipt()?.action)?.done :
      status === 'refused' ? 'Refused' : 'Unconfirmed';
  return (
    <Show when={p.items.length || open()}>
      <section class="recovery" aria-label="Task recovery" ref={el => { root = el; }}>
        <div class="recovery-entry">
          <Button cls="recovery-open" label="Select recovery items" icon="square" kind="quiet" pressed={open()}
            disabledReason={busy() ? 'Applying recovery action' : undefined}
            onClick={() => {
              if (open()) exit();
              else { update({ open: true }); focus('.select-bar input'); }
            }} />
        </div>
        <Show when={open()}>
          <div class="recovery-work">
            <SelectBar labelledActions locked={protectedChange() || !available().length} count={checked().length} total={available().length}
              onAll={() => { if (!protectedChange()) update({ selection: available().map(row => row.decisionId) }); }}
              onNone={() => { if (!protectedChange()) update({ selection: [] }); }}
              onExit={exit}
              actions={shown().map(({ id, label, icon }) => ({
                label: label + ' ' + eligible(id).length,
                icon,
                disabledReason: protectedChange() ? 'Finish the current action' : eligible(id).length ? undefined : 'No selected task is eligible',
                onClick: () => choose(id),
              }))}
            />
            <Show when={available().length}><p class="recovery-hint" aria-live="polite">
              <Show when={checked().length > 0} fallback="Choose the tasks to act on.">
                {mixed().length ? mixed().map(a => a.label + ' applies to ' + eligible(a.id).length + ' of ' + checked().length).join('. ') + '.' :
                  'Any action applies to the selection.'}
              </Show>
            </p></Show>
            <Show when={confirmation()} keyed>{target => (
              <section class="recovery-confirm" aria-label="Confirm cancellation">
                <strong>Cancel {target.length} {target.length === 1 ? 'task' : 'tasks'}?</strong>
                <p>{target.map(row => row.taskCode).join(', ')}</p>
                <div class="recovery-buttons">
                  <Button label="Keep working" name="Keep working" onClick={dismiss} />
                  <Button label={'Cancel ' + target.length + (target.length === 1 ? ' task' : ' tasks')} kind="danger"
                    onClick={() => void run('cancel', target)} />
                </div>
              </section>
            )}</Show>
            <Show when={busy()}><p role="status">Applying action…</p></Show>
            <div role="status" tabindex={-1} class="recovery-outcome">
              <Show when={receipt()} keyed>{r => <>
                <strong>{actionInfo.find(a => a.id === r.action)?.label} results</strong>
                <ul>
                  <For each={r.rows}>{row => (
                    <li>{p.taskLink ? p.taskLink(row) : <EntityCode kind="task" code={row.taskCode} form="code" />} · {labelFor(row.status)}
                      <Show when={row.detail || row.status === 'unconfirmed'}>
                        <span class="recovery-detail">{row.detail ?? 'Check the task before acting again.'}</span>
                      </Show>
                    </li>
                  )}</For>
                </ul>
              </>}</Show>
            </div>
            <Show when={available().length > 0}>
              <div class="recovery-items" role="group" aria-label="Eligible recovery tasks">
                <For each={available()} keyed={row => row.decisionId}>{row => (
                  <label class="recovery-item">
                    <RowCheck disabled={protectedChange()} checked={selection().includes(row().decisionId)} label={'Select ' + row().taskCode + ' ' + row().title}
                      onToggle={() => { if (!protectedChange()) toggle(row().decisionId); }} />
                    <span>{row().taskCode} · {row().title}
                      <Show when={row().actions.length < shown().length}>
                        <small class="recovery-detail">{actionInfo.filter(action => row().actions.includes(action.id))
                          .map((action, index) => index ? action.label.toLowerCase() : action.label).join(' or ')}</small>
                      </Show>
                    </span>
                  </label>
                )}</For>
              </div>
            </Show>
          </div>
        </Show>
      </section>
    </Show>
  );
}
