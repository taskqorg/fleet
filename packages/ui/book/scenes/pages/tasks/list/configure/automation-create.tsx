import { createSignal, onSettled, Show } from 'solid-js';
import { Button, Choice, DetailSection, isSubmitEnter, KvRow, TextField } from '../../../../../../src/index.ts';

const triggerOptions = [
  { id: 'manual', label: 'Manual' },
  { id: 'schedule', label: 'Daily schedule' },
  { id: 'needs_you', label: 'Needs you' },
];
const eventOptions = [
  { id: 'all', label: 'Questions and problems' },
  { id: 'question', label: 'Questions' },
  { id: 'execution', label: 'Execution problems' },
];

export type AutomationDraft = {
  name: string; instructions: string; kind: string; time: string; zone: string; event: string;
};

function validZone(zone: string) {
  try {
    new Intl.DateTimeFormat('en', { timeZone: zone });
    return zone === 'UTC' || zone.includes('/');
  } catch { return false; }
}

export function AutomationCreate(p: { close: () => void; create: (draft: AutomationDraft) => void }) {
  const [draft, setDraft] = createSignal<AutomationDraft>({ name: '', instructions: '', kind: 'manual', time: '', zone: '', event: 'all' });
  const [errors, setErrors] = createSignal<Partial<Record<keyof AutomationDraft, string>>>({});
  const change = (field: keyof AutomationDraft, value: string) => {
    setDraft(current => ({ ...current, [field]: value }));
    setErrors(current => ({ ...current, [field]: undefined }));
  };
  const changeKind = (kind: string) => {
    setDraft(current => ({ ...current, kind, time: '', zone: kind === 'schedule' ? 'Etc/UTC' : '', event: 'all' }));
    setErrors(current => ({ name: current.name }));
  };
  let fields!: HTMLDivElement;
  let submitted = false;
  onSettled(() => fields.querySelector('input')?.focus());

  const submit = () => {
    if (submitted) return;
    const current = draft();
    const name = current.name.trim();
    const invalid: Partial<Record<keyof AutomationDraft, string>> = {};
    if (!name) invalid.name = 'Enter an automation name.';
    if (current.kind === 'schedule') {
      if (!/^([01]\d|2[0-3]):[0-5]\d$/.test(current.time.trim())) invalid.time = 'Enter a time in HH:MM.';
      if (!validZone(current.zone.trim())) invalid.zone = 'Enter an IANA time zone.';
    }
    setErrors(invalid);
    if (Object.keys(invalid).length) {
      requestAnimationFrame(() => fields.querySelector<HTMLElement>('.text-field:has([role=alert]) input')?.focus());
      return;
    }
    submitted = true;
    p.create({ ...current, name, time: current.time.trim(), zone: current.zone.trim() });
  };

  return <DetailSection title="New automation" action={
    <Button label="Close new automation" icon="x" iconOnly kind="quiet" onClick={p.close} />
  }>
    <div class="stack" role="group" aria-label="Automation fields" ref={fields} data-automation-create onKeyDown={event => {
      if (event.defaultPrevented) return;
      if (event.key === 'Escape') p.close();
      if (!(event.target instanceof HTMLInputElement) || !isSubmitEnter(event)) return;
      event.preventDefault();
      if (!event.repeat) submit();
    }}>
      <KvRow icon="folder-open" label="Project" value="Fleet" />
      <KvRow icon="bot" label="Profile and tools" value="Inherited from the bot" />
      <TextField label="Name" value={draft().name} error={errors().name} onChange={value => change('name', value)} />
      <TextField label="Instructions" multiline value={draft().instructions} onChange={value => change('instructions', value)} />
      <Choice label="Trigger type" value={draft().kind} options={triggerOptions} onChange={changeKind} />
      <Show when={draft().kind === 'schedule'}>
        <TextField label="Daily wake time" value={draft().time} error={errors().time} help="Local time in HH:MM."
          onChange={value => change('time', value)} />
        <TextField label="Time zone" value={draft().zone} error={errors().zone} help="Use an IANA time zone, such as Europe/Paris."
          onChange={value => change('zone', value)} />
        <p class="muted">After downtime, Fleet catches up today’s eligible wake. A clock change can skip the chosen time.</p>
      </Show>
      <Show when={draft().kind === 'needs_you'}>
        <Choice label="Event filter" value={draft().event} options={eventOptions} onChange={value => change('event', value)} />
      </Show>
      <div class="row fixture-actions">
        <Button label="Create automation" kind="primary" onClick={submit} />
        <Button label="Cancel" kind="quiet" onClick={p.close} />
      </div>
    </div>
  </DetailSection>;
}
