import { createSignal, For, onSettled, Show } from 'solid-js';
import { Button, Choice, DataTable, DetailSection, Icon, QuestionCard, TableName, TableRow, TextField } from '../../../../../src/index.ts';
import { allProjects, machines, namedProject, type Machine } from './fixture.ts';

type Action = 'enroll' | 'renew' | 'revoke';
const previewState = (path: string): Action | null => {
  if (path.endsWith('-enroll')) return 'enroll';
  if (path.endsWith('-renew')) return 'renew';
  if (path.endsWith('-revoke')) return 'revoke';
  return null;
};

export default function Scene(props: { path: string }) {
  const initial = previewState(props.path);
  const [action, setAction] = createSignal<Action | null>(initial);
  const [active, setActive] = createSignal<Machine>(machines[1]!);
  const [revoked, setRevoked] = createSignal(props.path.endsWith('-revoked') ? [machines[1]!.name] : []);
  const [renewed, setRenewed] = createSignal<Record<string, string>>(
    props.path.endsWith('-renewed') ? { 'workflow-runner': '2 Dec 2028' } : {},
  );
  const [notice, setNotice] = createSignal(
    props.path.endsWith('-revoked') ? 'Fleet access revoked. Cloudflare cleanup pending.'
      : props.path.endsWith('-renewed') ? 'Cloudflare enrollment renewed for workflow-runner.'
      : props.path.endsWith('-requested') ? `Owner approval requested for workflow-intake · Operator · ${allProjects}.`
      : '',
  );
  const [name, setName] = createSignal('workflow-intake');
  const [role, setRole] = createSignal('Operator');
  const [scope, setScope] = createSignal('all');
  const [enrolled, setEnrolled] = createSignal(props.path.endsWith('-requested') ? 'workflow-intake' : '');
  let trigger: HTMLElement | undefined;
  let heading: HTMLHeadingElement | undefined;

  function open(next: Action, event: MouseEvent, machine?: Machine) {
    trigger = event.currentTarget as HTMLElement;
    if (machine) setActive(machine);
    setAction(next);
    onSettled(() => heading?.focus({ preventScroll: false }));
  }

  function close(message?: string) {
    if (message) setNotice(message);
    setAction(null);
    onSettled(() => {
      if (trigger?.isConnected) trigger.focus({ preventScroll: true });
      else document.querySelector<HTMLHeadingElement>('[aria-label="System Access draft"] h1')?.focus({ preventScroll: true });
    });
  }

  const rowActions = (machine: Machine) => (
    <div style={{ display: 'flex', 'flex-wrap': 'wrap', gap: 'var(--space-1)' }}>
      <Show when={!revoked().includes(machine.name)} fallback={<span class="muted">Revoked · cleanup pending</span>}>
        <Button label="Renew" name={`Renew ${machine.name}`} kind="quiet" onClick={event => open('renew', event, machine)} />
        <Button label="Revoke" name={`Revoke ${machine.name}`} kind="quiet" onClick={event => open('revoke', event, machine)} />
      </Show>
    </div>
  );

  return (
    <section aria-label="System Access draft" style={{ margin: '0 auto', 'inline-size': 'min(100%, 68rem)', padding: 'var(--space-5)' }}>
      <p class="muted">System › Access · Standalone draft</p>
      <h1 tabindex={-1}>Machine access</h1>
      <p class="muted">Fleet manages one-year enrollment and renewal in Cloudflare.</p>
      <Show when={notice()}><p role="status" data-machine-result>{notice()}</p></Show>
      <Show when={action() === 'enroll'}>
        <section aria-label="Enroll a machine" style={{ 'margin-block': 'var(--space-4)' }}>
          <h2 ref={heading} tabindex={-1}>Enroll a machine</h2>
          <TextField label="Machine name" value={name()} onChange={setName} />
          <p>Role</p>
          <Choice label="Role" options={[{ id: 'Viewer', label: 'Viewer' }, { id: 'Operator', label: 'Operator' }]} value={role()} onChange={setRole} />
          <p>Project scope</p>
          <Choice label="Scope type" options={[{ id: 'named', label: 'Named projects' }, { id: 'all', label: 'All projects' }]} value={scope()} onChange={setScope} />
          <p class="muted">{scope() === 'all' ? allProjects : namedProject}</p>
          <p class="muted">Fleet enrolls the machine in Cloudflare for one year after owner approval.</p>
          <div style={{ display: 'flex', 'flex-wrap': 'wrap', gap: 'var(--space-2)' }}>
            <Button label="Request approval" kind="primary" disabledReason={name().trim() ? undefined : 'Enter a machine name'} onClick={() => {
              setEnrolled(name().trim());
              close(`Owner approval requested for ${name().trim()} · ${role()} · ${scope() === 'all' ? allProjects : namedProject}.`);
            }} />
            <Button label="Cancel" kind="quiet" onClick={() => close()} />
          </div>
        </section>
      </Show>
      <Show when={action() === 'renew'}>
        <section aria-label="Renew machine access" style={{ 'margin-block': 'var(--space-4)' }}>
          <h2 ref={heading} tabindex={-1}>Renew {active().name}?</h2>
          <p>{active().role} · {active().scope}</p>
          <p>Fleet renews the Cloudflare enrollment for one year and confirms the new expiry.</p>
          <div style={{ display: 'flex', 'flex-wrap': 'wrap', gap: 'var(--space-2)' }}>
            <Button label="Renew for one year" kind="primary" onClick={() => {
              const machine = active();
              setRenewed(previous => ({ ...previous, [machine.name]: machine.expiry.replace('2027', '2028') }));
              close(`Cloudflare enrollment renewed for ${machine.name}.`);
            }} />
            <Button label="Cancel" kind="quiet" onClick={() => close()} />
          </div>
        </section>
      </Show>
      <Show when={action() === 'revoke'}>
        <section aria-label="Revoke machine access" style={{ 'margin-block': 'var(--space-4)', 'max-inline-size': '44rem' }}>
          <h2 ref={heading} tabindex={-1}>Revoke machine access</h2>
          <QuestionCard
            question={`Revoke access for ${active().name}?`}
            tone="danger"
            context={<div>
              <p>{active().role} · {active().scope}</p>
              <p>Fleet blocks this machine immediately. Cloudflare cleanup follows. Restoring access requires new enrollment and owner approval.</p>
            </div>}
            choices={[{ label: 'Revoke access', value: 'revoke', primary: true }, { label: 'Cancel', value: 'cancel' }]}
            onAnswer={answer => {
              if (answer === 'cancel') return close();
              setRevoked(previous => [...previous, active().name]);
              close('Fleet access revoked. Cloudflare cleanup pending.');
            }}
          />
        </section>
      </Show>
      <DetailSection title="Machine grants" action={<Button label="Enroll machine" icon="plus" kind="primary" onClick={event => open('enroll', event)} />}>
        <DataTable label="Machine grants" head={<tr><th scope="col">Machine</th><th scope="col">Role</th><th scope="col">Project scope</th><th scope="col">Actions</th><th scope="col">Expires</th><th scope="col">Last use</th></tr>}>
          <For each={machines}>{machine => (
            <TableRow>
              <TableName label={machine.name} lead={<Icon name="terminal" />} />
              <td data-label="Role">{machine.role}</td>
              <td data-label="Project scope">{machine.scope}</td>
              <td data-label="Actions">{rowActions(machine)}</td>
              <td data-label="Expires" class="num">{renewed()[machine.name] ?? machine.expiry}</td>
              <td data-label="Last use" class="num">{machine.lastUse}</td>
            </TableRow>
          )}</For>
        </DataTable>
        <Show when={enrolled()}><p class="muted">Waiting for the Fleet owner · {enrolled()}</p></Show>
      </DetailSection>
    </section>
  );
}
