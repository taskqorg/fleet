import { createMemo, createSignal, Match, Show, Switch } from 'solid-js';
import { Button, Choice, DetailHead, DetailSection, EntityPicker, ErrorBanner, Icon, InlineForm, KvRow, TextField, type CatalogueTreeNode } from '../../../../../../src/index.ts';

export const onboardingRoutes = {
  host: { path: '/system/hosts/new', id: 'DB-SYSTEM-HOST-NEW', title: 'New host', action: 'Add host', crumb: 'System · Hosts' },
  connection: { path: '/system/connections/new', id: 'DB-SYSTEM-CONNECTION-NEW', title: 'New connection', action: 'Add connection', crumb: 'System · Connections' },
  person: { path: '/system/people/new', id: 'DB-SYSTEM-PERSON-NEW', title: 'Add person', action: 'Add human', crumb: 'System · People' },
} as const;
export type OnboardingKind = keyof typeof onboardingRoutes;
export type OnboardingMode = 'simulate' | 'reader' | 'denied' | 'unavailable';
export const onboardingKind = (pathname: string): OnboardingKind | undefined =>
  (Object.keys(onboardingRoutes) as OnboardingKind[]).find(key => onboardingRoutes[key].path === pathname);
export type OnboardingBodyProps = {
  kind: OnboardingKind;
  mode: OnboardingMode;
  onReturn: (reason: 'close' | 'cancel' | 'done') => void;
};

type Field = 'id' | 'email' | 'name' | 'holder' | 'comment' | 'roles' | 'harnesses' | 'grants';
const titles: Record<Field, string> = {
  id: 'Host id', email: 'Sign-in email', name: 'Name', holder: 'Holder', comment: 'Comment',
  roles: 'Roles', harnesses: 'Harnesses', grants: 'Explicit project grants',
};
const fakeEmail = /^[a-z0-9._+-]+@[a-z0-9.-]+\.invalid$/i;
const slug = /^[a-z][a-z0-9-]*$/;
const sampleProvider = 'fixture';
const providers: CatalogueTreeNode[] = [
  { id: sampleProvider, label: 'Sample provider', icon: 'network' },
  { id: 'text', label: 'Text service', icon: 'network' },
  { id: 'vision', label: 'Vision service', icon: 'network' },
  { id: 'embeddings', label: 'Embedding service', icon: 'network' },
  { id: 'transcription', label: 'Transcription service', icon: 'network' },
  { id: 'storage', label: 'Object storage', icon: 'network' },
];
const roleOptions = [{ id: 'operator', label: 'Operator' }, { id: 'architect', label: 'Architect' }];
const fieldsByKind: Record<OnboardingKind, readonly Field[]> = {
  host: ['id', 'holder', 'roles', 'harnesses'],
  connection: ['name', 'holder', 'comment'],
  person: ['email', 'name', 'grants'],
};
const exampleValues: Record<OnboardingKind, Partial<Record<Field, string>>> = {
  host: { id: 'sample-linux-node', holder: 'sample-holder@example.invalid', roles: 'publication', harnesses: 'claude, codex' },
  connection: { name: 'sample-service-link', holder: 'sample-holder@example.invalid', comment: 'Invented sample for form review.' },
  person: { email: 'sample-person@example.invalid', name: 'Sample Person', grants: 'sample-project' },
};

// This body has no coordinator adapter, persisted draft, provider calls or credentials.
export function OnboardingBody(p: OnboardingBodyProps) {
  let pane: HTMLElement | undefined;
  const details = () => onboardingRoutes[p.kind];
  const [values, setValues] = createSignal<Partial<Record<Field, string>>>(p.kind === 'host' ? { harnesses: 'claude, codex' } : {});
  const [touched, setTouched] = createSignal<Partial<Record<Field, true>>>({});
  const [provider, setProvider] = createSignal<string | null>(null);
  const chosenProvider = () => providers.find(item => item.id === provider());
  const [roles, setRoles] = createSignal(['operator']);
  const [personalLab, setPersonalLab] = createSignal(false);
  const [step, setStep] = createSignal<'fields' | 'review' | 'receipt'>('fields');
  const mode = () => p.mode;
  const value = (key: Field) => values()[key] ?? '';
  const required = () => p.kind === 'host' ? 'id' : p.kind === 'connection' ? 'name' : 'email';
  const error = (key: Field): string | undefined => {
    const text = value(key);
    if (key === required() && !text) return 'Enter an invented ' + (key === 'email' ? 'sign-in email.' : key === 'id' ? 'host id.' : 'connection name.');
    if (text && (key === 'id' || key === 'name' && p.kind === 'connection')) {
      const max = key === 'id' ? 80 : 63;
      if (!slug.test(text) || text.length > max || text === 'new') return 'Use a lowercase letter first, then letters, digits or dashes. Maximum ' + max + ' characters.';
      if (!text.startsWith('sample-')) return 'Use an invented name starting with sample-.';
    }
    if (text && (key === 'email' || key === 'holder') && !fakeEmail.test(text.trim())) return 'Use an invented address ending in .invalid.';
    if (text && key === 'roles' && text.split(',').some(token => !/^(publication|inspector-for:sample-[a-z0-9-]{1,73})$/.test(token.trim())))
      return 'Use publication or inspector-for:sample- followed by an invented host id.';
    if (text && key === 'grants' && text.split(',').some(token => !/^sample-[a-z0-9-]+$/.test(token.trim()))) return 'Use sample- project IDs separated by commas.';
  };
  const block = createMemo(() => {
    if (mode() === 'reader') return 'This fixture can only read the form.';
    const fieldError = fieldsByKind[p.kind].map(error).find(Boolean);
    if (fieldError) return fieldError;
    if (p.kind === 'connection' && !chosenProvider()) return 'Choose a sample provider.';
    if (p.kind === 'person' && !roles().length) return 'Choose a sample role.';
  });
  const focus = (key: string) => {
    requestAnimationFrame(() => requestAnimationFrame(() => {
      const el = pane?.querySelector<HTMLElement>('[data-onboarding-focus="' + key + '"]');
      (el?.querySelector<HTMLElement>('button') ?? el)?.focus();
    }));
  };
  const move = (next: ReturnType<typeof step>, key = 'title') => {
    setStep(next);
    focus(key);
  };
  const review = () => {
    if (mode() === 'simulate' && !block()) move('review');
  };
  const sample = () => {
    setValues({ ...exampleValues[p.kind] });
    if (p.kind === 'connection') setProvider(sampleProvider);
    if (p.kind === 'person') { setRoles(['operator']); setPersonalLab(false); }
  };
  function Field(f: { id: Field; help?: string }) {
    return <div data-onboarding-field={f.id} onFocusOut={() => setTouched(current => ({ ...current, [f.id]: true }))}>
      <TextField label={titles[f.id]} value={value(f.id)} onChange={v => setValues(previous => ({ ...previous, [f.id]: v }))}
        multiline={f.id === 'comment'} error={touched()[f.id] ? error(f.id) : undefined} help={f.help}
        disabledReason={mode() === 'reader' ? 'Read-only fixture' : undefined} />
    </div>;
  }
  const scope = () => mode() === 'reader' ? 'Read only · fixture access' : mode() === 'denied' ? 'Access denied · fixture'
    : mode() === 'unavailable' ? 'Evidence unavailable · fixture' : 'Simulation · sample data only';
  const title = () => step() === 'review' ? 'Review sample' : step() === 'receipt' ? 'Simulated receipt' : details().title;
  return <article ref={el => { pane = el; }} class="detail onboarding-pane" data-ui="detail" data-system-pane data-onboarding-body={p.kind}
    data-scenario={details().id} tabindex={-1} aria-label={title()}>
    <DetailHead crumb={details().crumb} onClose={() => p.onReturn('close')}
      title={<span tabindex={-1} data-onboarding-focus="title" data-system-key="heading">{title()}</span>}
      state={<span class="onboarding-scope"><Icon name="shield" />{scope()}</span>} />
    <Switch>
      <Match when={mode() === 'denied'}>
        <ErrorBanner text="This fixture actor cannot open the form." />
      </Match>
      <Match when={mode() === 'unavailable'}>
        <DetailSection title="Required evidence unavailable">
          <KvRow label={p.kind === 'host' ? 'Host onboarding data' : p.kind === 'connection' ? 'Provider catalogue' : 'Project access evidence'}
            value="Unknown · no fixture evidence" />
        </DetailSection>
      </Match>
      <Match when={step() === 'review'}>
        <DetailSection title="Local form check">
          <KvRow label={titles[required()]} value={value(required()).trim()} />
          <Show when={p.kind === 'connection' && chosenProvider()}>{item =>
            <KvRow label="Sample provider" value={item().label} />
          }</Show>
          <Show when={p.kind === 'host'}><KvRow label="Secret SHA-256" value="Unavailable in this sample" /></Show>
          <p class="onboarding-note">Record a receipt for this sample form in this view. The receipt represents a local check only.</p>
          <div class="onboarding-actions">
            <Button label="Record simulated receipt" kind="primary" onClick={() => {
              if (mode() === 'simulate' && !block()) { setValues({}); move('receipt'); }
            }} />
            <Button label="Edit fields" onClick={() => move('fields', 'review')} />
            <Button label="Cancel" kind="quiet" onClick={() => p.onReturn('cancel')} />
          </div>
        </DetailSection>
      </Match>
      <Match when={step() === 'receipt'}>
        <DetailSection title={details().title}>
          <div role="status" class="onboarding-note">Local form check complete. This receipt exists only in this view.</div>
          <div class="onboarding-actions"><Button label="Done" kind="primary" onClick={() => p.onReturn('done')} /></div>
        </DetailSection>
      </Match>
      <Match when={true}>
        <InlineForm cls="stack sys-form onboarding-form" onSubmit={e => e.preventDefault()}>
          <Switch>
            <Match when={p.kind === 'host'}>
              <Field id="id" help="Required. Example sample-linux-node." />
              <Field id="holder" help="Optional sample address ending in .invalid." />
              <KvRow label="Secret SHA-256" value={<span class="muted">Unavailable in this sample</span>} />
              <Field id="roles" help="Optional. Example publication." />
              <Field id="harnesses" help="Comma-separated harness names." />
            </Match>
            <Match when={p.kind === 'connection'}>
              <Field id="name" help="Required. Example sample-service-link." />
              <Show when={mode() === 'simulate'} fallback={<KvRow label="Provider" value="Unavailable to this reader" />}>
                <div class="onboarding-provider">
                  <EntityPicker label="Provider" placeholder="Choose a provider" searchPlaceholder="Search providers"
                    nodes={providers} value={provider()} onChange={setProvider}
                    field={{ recents: [], browseLabel: 'Browse providers', recentLabel: 'Recent providers', emptyText: 'No matching providers.' }} />
                  <span class="muted">Sample provider definitions. Selection only fills this local form.</span>
                </div>
              </Show>
              <Field id="holder" help="Optional sample address ending in .invalid." />
              <Field id="comment" help="Optional sample description." />
            </Match>
            <Match when={p.kind === 'person'}>
              <Field id="email" help="Required. Example sample-person@example.invalid." />
              <Field id="name" help="Example Sample Person." />
              <div class="onboarding-choice"><b>Roles</b>
                <Show when={mode() === 'simulate'} fallback={<span class="muted">Operator · sample default</span>}>
                  <Choice label="Roles" options={roleOptions} value={roles()} onChange={id =>
                    setRoles(old => old.includes(id) ? old.filter(r => r !== id) : [...old, id])} />
                </Show>
              </div>
              <Field id="grants" help="Optional sample- project IDs separated by commas." />
              <Button label="Personal Lab" pressed={personalLab()} disabledReason={mode() === 'reader' ? 'Read-only fixture' : undefined}
                onClick={() => setPersonalLab(v => !v)} />
            </Match>
          </Switch>
          <div class="onboarding-actions">
            <span data-onboarding-focus="review"><Button label={details().action} kind="primary" disabledReason={block()} onClick={review} /></span>
            <Show when={mode() === 'simulate'}><Button label="Use sample values" onClick={sample} /></Show>
            <Button label="Cancel" kind="quiet" onClick={() => p.onReturn('cancel')} />
          </div>
        </InlineForm>
      </Match>
    </Switch>
  </article>;
}
