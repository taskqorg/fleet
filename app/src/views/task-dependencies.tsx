// The task card's Dependencies section: blocks links on a live task, through task_dependency_set (the same op agents call).
import { For, Show, createSignal } from 'solid-js';
import { Button, DetailSection, EntityCode, StateBadge, states, type StateOf } from '../../../packages/ui/src/index.ts';
import { TextField } from '../../../packages/ui/src/controls/forms.tsx';
import { op, online } from '../api.ts';
import type { Ops } from '../api.ts';
import { isSubmitEnter } from '../../../packages/ui/src/keys.ts';

type Task = Ops['task_get']['reply'];
type Dep = Task['dependencies'][number];

/** What the predecessor's state means for this task: only an accepted one unblocks it. A hidden predecessor has no state. */
export function dependencyStatus(d: Pick<Dep, 'state' | 'waitReason' | 'ready' | 'accepted'>): { state?: StateOf<'task'>; label?: string; reason?: string } {
  if (d.ready) return d.accepted ? { state: 'completed', label: 'Accepted' } : { state: 'completed', reason: 'Nothing to accept' };
  if (d.state === 'completed') return { state: 'waiting', label: 'Not accepted', reason: 'Completed without acceptance · still blocks' };
  if (d.state === 'waiting' && d.waitReason === 'delivered') return { state: 'waiting', label: 'Delivered', reason: 'Awaiting acceptance' };
  if (d.state === 'failed' || d.state === 'cancelled') return { state: d.state, reason: 'Replace or remove the link' };
  if (!d.state) return { reason: 'Not readable by you · still blocks until accepted' };
  return d.state in states.task ? { state: d.state as StateOf<'task'> } : { reason: d.state.replace(/_/g, ' ') };
}

export function TaskDependencies(props: { task: Task }) {
  const [adding, setAdding] = createSignal(false);
  const [code, setCode] = createSignal('');
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const control = () => props.task.canLinkTasks === true && !['completed', 'failed', 'cancelled'].includes(props.task.state);
  const blocks = () => props.task.dependencies.filter(d => d.kind === 'blocks');
  const suggestions = () => props.task.dependencySuggestions ?? [];
  // The link being replaced (its row id), while the replacement form is open.
  const [replacing, setReplacing] = createSignal<Dep | undefined>();
  let list: HTMLUListElement | undefined;
  const replaceLabel = (d: Dep) => `Replace dependency ${d.code ?? d.id}`;
  // Closing the form returns focus to the control that opened it, or to Add dependency once that row is gone.
  const refocus = (label: string) => requestAnimationFrame(() => {
    const section = list?.closest('section');
    const el = section?.querySelector<HTMLElement>(`[aria-label="${CSS.escape(label)}"]`) ?? section?.querySelector<HTMLElement>('[aria-label="Add dependency"]');
    el?.focus();
  });
  const call = async (dependsOn: string, action: 'add' | 'remove' | 'replace', replaceWith = '') => {
    if (busy() || !online.value) return false;
    setBusy(true);
    setError('');
    try {
      if (action === 'replace') await op('task_update', { taskId: props.task.id, waiveDependencyId: dependsOn, replaceDependencyId: replaceWith });
      else await op('task_dependency_set', { taskId: props.task.id, dependsOn, action });
      return true;
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      return false;
    } finally { setBusy(false); }
  };
  const submit = async () => {
    const v = code().trim();
    if (!v) { setError(replacing() ? 'Enter the replacement task code' : 'Enter the predecessor task code'); return; }
    const old = replacing();
    if (await (old ? call(old.id, 'replace', v) : call(v, 'add'))) { setAdding(false); setReplacing(undefined); setCode(''); refocus('Add dependency'); }
  };
  const closeForm = () => {
    const r = replacing();
    setAdding(false); setReplacing(undefined); setCode(''); setError('');
    refocus(r ? replaceLabel(r) : 'Add dependency');
  };
  return (
    <Show when={blocks().length > 0 || suggestions().length > 0 || control()}>
      <DetailSection title="Dependencies" action={
        <Show when={control() && !adding()}>
          <Button label="Add dependency" icon="plus" iconOnly onClick={() => { setError(''); setReplacing(undefined); setAdding(true); }} />
        </Show>
      }>
        <ul class="deps-list" ref={list}>
          <For each={blocks()}>{d => {
            const st = () => dependencyStatus(d);
            return (
              <li class="dep-row dep-linked">
                <div class="dep-line">
                  <span class="dep-info">
                    <EntityCode code={d.code} id={d.id} kind="task" cls="inline" />
                    <Show when={d.projectName ?? d.projectId}><span class="dep-project muted" title={d.projectName ?? d.projectId ?? undefined}>{d.projectName ?? d.projectId}</span></Show>
                    <Show when={st().state} keyed>{state => <StateBadge family="task" state={state} label={st().label} />}</Show>
                  </span>
                  <Show when={control()}>
                    <span class="dep-actions">
                      <Button label={replaceLabel(d)} icon="repeat" iconOnly disabledReason={busy() ? 'Saving' : undefined} onClick={() => { setError(''); setCode(''); setAdding(false); setReplacing(d); }} />
                      <Button label={`Remove dependency ${d.code ?? d.id}`} icon="x" iconOnly disabledReason={busy() ? 'Saving' : undefined} onClick={() => void call(d.code ?? d.id, 'remove').then(ok => { if (ok) { setAdding(false); setReplacing(undefined); setCode(''); refocus('Add dependency'); } })} />
                    </span>
                  </Show>
                </div>
                <Show when={d.title}><span class="dep-title">{d.title}</span></Show>
                <Show when={st().reason}><span class="dep-status muted">{st().reason}</span></Show>
              </li>
            );
          }}</For>
          <For each={suggestions()}>{s => (
            <li class="dep-row">
              <EntityCode code={s.code} id={s.id} kind="task" cls="inline" />
              <span class="dep-title">{s.title}</span>
              <span class="grow" />
              <Show when={control()}>
                <Button label="Link task" icon="link" disabledReason={busy() ? 'Saving' : undefined} onClick={() => void call(s.code, 'add')} />
              </Show>
              <span class="dep-status muted">Suggested from task text · does not block</span>
            </li>
          )}</For>
        </ul>
        <Show when={control() && (adding() || replacing())}>
          <div class="dep-add" onKeyDown={e => { if (isSubmitEnter(e)) { e.preventDefault(); void submit(); } }}>
            <Show when={replacing()}>{r => <p>Replace dependency <EntityCode code={r().code} id={r().id} kind="task" cls="inline" /></p>}</Show>
            <TextField label={replacing() ? 'Replacement task code' : 'Predecessor task code'} value={code()} onChange={v => { setCode(v); setError(''); }} error={error()} focus />
            <div class="row">
              <Button label={replacing() ? 'Replace link' : 'Add link'} kind="primary" busy={busy()} onClick={() => void submit()} />
              <Button label="Cancel" onClick={closeForm} />
            </div>
          </div>
        </Show>
        <Show when={!adding() && !replacing() && error()}><p class="t-danger" role="alert">{error()}</p></Show>
      </DetailSection>
    </Show>
  );
}
