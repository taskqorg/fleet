import { For, Show, createSignal } from 'solid-js';
import { Button, DetailSection, ErrorBanner, KvRow, TextField } from '../../../../../../src/index.ts';

export const failure = (code: string) => ({
  readonly: 'Read-only fixture. The saved values are visible.',
  denied: 'This role cannot read this scope.',
  unavailable: 'The source did not answer. The current value is unknown.',
} as Record<string,string>)[code];

export type Field = { label: string; value: string; source?: string; multiline?: boolean };
type Snapshot = { revision: number; fields: Field[] };
export type Port = {
  save: (revision: number, fields: Field[]) => Promise<{ revision: number }>;
  read: () => Promise<Snapshot>;
};
export function FixtureEditor(p: {
  title: string; snapshot: Snapshot; state: string; port: Port; revisionLabel?: string; privateValues?: boolean; onVerified?: (snapshot: Snapshot) => void;
}) {
  const [draft, setDraft] = createSignal<Field[] | null>(null, { ownedWrite: true });
  const [saved, setSaved] = createSignal<Snapshot | null>(null, { ownedWrite: true });
  const [status, setStatus] = createSignal('', { ownedWrite: true });
  const [error, setError] = createSignal('', { ownedWrite: true });
  const [busy, setBusy] = createSignal(false, { ownedWrite: true });
  const [pending, setPending] = createSignal<Field[] | null>(null, { ownedWrite: true });
  const read = () => saved() ?? p.snapshot;
  const blocked = () => p.state === 'readonly' || p.state === 'empty';
  let wrapper!: HTMLDivElement;
  const focus = (selector: string, reveal?: string) => requestAnimationFrame(() => {
    if (reveal) wrapper.querySelector<HTMLElement>(reveal)?.scrollIntoView({ block: 'nearest' });
    wrapper.querySelector<HTMLElement>(selector)?.focus({ preventScroll: true });
  });
  const Status = () => <p role="status" aria-live="polite">{status()}</p>;
  const close = () => {
    setDraft(null);
    setError('');
    setPending(null);
    focus('.fixture-edit');
  };
  const edit = () => {
    setStatus('');
    setDraft(read().fields.map(f => ({ ...f, value: p.privateValues ? '' : f.value })));
    focus('input, textarea');
  };
  const update = (index: number, value: string) => setDraft(rows => rows!.map((f,i) => i === index ? { ...f, value } : f));
  const check = async (sent: Field[], expected?: number) => {
    const actual = await p.port.read();
    if ((expected !== undefined && actual.revision !== expected) || actual.revision <= read().revision ||
      !sent.every(f => actual.fields.find(a => a.label === f.label)?.value === f.value)) {
      setStatus('Apply remains unconfirmed. Keep the draft and check the saved revision again.');
      return;
    }
    setSaved(actual);
    p.onVerified?.(actual);
    close();
    setStatus(`Simulated apply verified at revision ${actual.revision}.`);
  };
  const submit = async (verifyOnly = false) => {
    const fields = verifyOnly ? pending() : draft();
    if (!fields || busy()) return;
    setBusy(true);
    setError('');
    setStatus(verifyOnly ? 'Checking saved values…' : 'Saving fixture…');
    try {
      const ack = verifyOnly ? undefined : await p.port.save(read().revision, fields);
      setPending(fields);
      await check(fields, ack?.revision);
    } catch (e) {
      const problem = e as { status?: number; message?: string };
      setStatus('');
      if (problem.status === 504) {
        setPending(fields);
        setStatus('Apply outcome unknown. Check saved values before sending anything again.');
        focus('.fixture-readback', '[data-fixture-submit]');
      } else {
        setError(problem.status === 409
          ? 'Revision changed. Your draft is still here. Cancel to review the current revision.'
          : problem.message ?? 'Fixture operation failed.');
      }
    } finally { setBusy(false); }
  };
  return <div ref={wrapper} data-fixture-editor={p.title}>
    <DetailSection title={p.title} action={<Show when={!draft() && !blocked()}>
      <Button label={`Edit ${p.title}`} icon="pencil" iconOnly kind="quiet" cls="fixture-edit" onClick={edit} />
    </Show>}>
      <p class="muted">{p.revisionLabel ?? 'Revision'} {read().revision}</p>
      <Show when={p.state === 'readonly' && !p.privateValues}><p class="muted">{failure('readonly')}</p></Show>
      <Show when={draft()} fallback={<For each={read().fields}>{f =>
        <KvRow label={f.label} value={p.privateValues ? 'Private content' : f.value || 'Empty'} meta={f.source} />
      }</For>}>
        <fieldset class="stack" disabled={!!pending() || busy()} data-fixture-fields
          style={{ border: 'none', margin: 0, padding: 0, 'min-inline-size': 0 }}>
          <legend class="sr-only">{p.title}</legend>
          <For each={read().fields}>{(field,i) =>
            <TextField label={field.label} value={draft()?.[i()]?.value ?? ''} onChange={value => update(i(), value)}
              multiline={field.multiline} help={field.source} />
          }</For>
        </fieldset>
        <div data-fixture-submit>
          <Status />
          <div class="row fixture-actions">
            <Show when={pending()} fallback={<Button label="Save" kind="primary" busy={busy()} onClick={() => void submit()} />}>
              <Button label="Check saved values" kind="primary" cls="fixture-readback" busy={busy()} onClick={() => void submit(true)} />
            </Show>
            <Button label="Cancel" kind="quiet" disabledReason={busy() ? 'Checking saved values' : undefined} onClick={() => {
              const conflict = p.state === 'conflict' && !!error();
              close();
              setStatus(conflict ? 'Draft discarded. Checking the current revision…' : 'Draft discarded.');
              if (conflict) void p.port.read().then(d => { setSaved(d); setStatus('Current revision loaded.'); });
            }} />
          </div>
        </div>
      </Show>
      <Show when={error()}>{message => <ErrorBanner text={message()} />}</Show>
      <Show when={!draft()}><Status /></Show>
    </DetailSection>
  </div>;
}
