// The task card's Dependencies section: blocks links on a live task, through task_dependency_set (the same op agents call).
import { For, Show, createSignal } from 'solid-js';
import { Button, DetailSection, EntityCode } from '../../../packages/ui/src/index.ts';
import { TextField } from '../../../packages/ui/src/controls/forms.tsx';
import { op, online } from '../api.ts';
import type { Ops } from '../api.ts';
import { isSubmitEnter } from '../../../packages/ui/src/keys.ts';

type Task = Ops['task_get']['reply'];
type Dep = Task['dependencies'][number];

/** What the predecessor's state means for this task: only an accepted one unblocks it. */
export function dependencyStatus(d: Pick<Dep, 'state' | 'waitReason' | 'ready' | 'accepted'>): { text: string; cls: string } {
  if (d.ready) return d.accepted ? { text: 'Accepted', cls: 't-success' } : { text: 'Completed · nothing to accept', cls: 't-success' };
  if (d.state === 'waiting' && d.waitReason === 'delivered') return { text: 'Delivered · awaiting acceptance', cls: 't-attention' };
  if (d.state === 'failed' || d.state === 'cancelled') return { text: `${d.state === 'failed' ? 'Failed' : 'Cancelled'} · replace or remove the link`, cls: 't-danger' };
  const s = (d.state ?? 'unknown').replace(/_/g, ' ');
  return { text: s.charAt(0).toUpperCase() + s.slice(1), cls: 'muted' };
}

export function TaskDependencies(props: { task: Task }) {
  const [adding, setAdding] = createSignal(false);
  const [code, setCode] = createSignal('');
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const control = () => props.task.canLinkTasks === true && !['completed', 'failed', 'cancelled'].includes(props.task.state);
  const blocks = () => props.task.dependencies.filter(d => d.kind === 'blocks');
  const suggestions = () => props.task.dependencySuggestions ?? [];
  const call = async (dependsOn: string, action: 'add' | 'remove') => {
    if (busy() || !online.value) return false;
    setBusy(true);
    setError('');
    try {
      await op('task_dependency_set', { taskId: props.task.id, dependsOn, action });
      return true;
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      return false;
    } finally { setBusy(false); }
  };
  const submit = async () => {
    const v = code().trim();
    if (!v) { setError('Enter the predecessor task code'); return; }
    if (await call(v, 'add')) { setAdding(false); setCode(''); }
  };
  return (
    <Show when={blocks().length > 0 || suggestions().length > 0 || control()}>
      <DetailSection title="Dependencies" action={
        <Show when={control() && !adding()}>
          <Button label="Add dependency" icon="plus" iconOnly onClick={() => { setError(''); setAdding(true); }} />
        </Show>
      }>
        <ul class="deps-list">
          <For each={blocks()}>{d => {
            const st = () => dependencyStatus(d);
            return (
              <li class="dep-row">
                <EntityCode code={d.code} id={d.id} kind="task" cls="inline" />
                <span class="dep-title">{d.title ?? 'Task not readable by you'}</span>
                <span class="grow" />
                <Show when={control()}>
                  <Button label={`Remove dependency ${d.code ?? d.id}`} icon="x" iconOnly disabledReason={busy() ? 'Saving' : undefined} onClick={() => void call(d.code ?? d.id, 'remove')} />
                </Show>
                <span class={`dep-status ${st().cls}`}>{st().text}</span>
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
        <Show when={control() && adding()}>
          <div class="dep-add" onKeyDown={e => { if (isSubmitEnter(e)) { e.preventDefault(); void submit(); } }}>
            <TextField label="Predecessor task code" value={code()} onChange={v => { setCode(v); setError(''); }} error={error()} focus />
            <div class="row">
              <Button label="Add link" kind="primary" busy={busy()} onClick={() => void submit()} />
              <Button label="Cancel" onClick={() => { setAdding(false); setCode(''); setError(''); }} />
            </div>
          </div>
        </Show>
        <Show when={!adding() && error()}><p class="t-danger" role="alert">{error()}</p></Show>
      </DetailSection>
    </Show>
  );
}
