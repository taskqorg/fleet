import { createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import {
  Button, Choice, DataTable, day, DetailSection, ErrorBanner, Icon, InlineForm, moment, ProjectPick,
  QuestionCard, TableName, TableRow, TextField,
} from '../../../packages/ui/src/index.ts';
import { op, type Ops } from '../api.ts';
import { useOp } from '../store.ts';

type Grant = NonNullable<Ops['access_status']['reply']['machineGrants']>[number];
type Role = 'viewer' | 'operator';
type Flow = { kind: 'enroll' } | { kind: 'renew' | 'revoke' | 'restore' | 'take'; grant: Grant };

const allScope = 'All projects, including Fleet and future projects';
const roleLabel = (role: string) => role === 'operator' ? 'Operator' : 'Viewer';
const status: Record<string, string> = {
  awaiting_approval: 'Waiting for the Fleet owner',
  awaiting_operator_enrollment: 'Waiting for the trusted installer',
  provisioning: 'Cloudflare enrollment pending',
  provisioning_failed: 'Enrollment needs attention',
  reconciling: 'Verifying enrollment',
  declined: 'Enrollment closed',
  revoking: 'Revoked · cleanup pending',
  revoked: 'Revoked',
};

export function MachineAccess(p: { grants: Grant[]; onChange: () => void }) {
  const projectList = useOp('project_list', {});
  const projects = createMemo(() => (projectList.data?.projects ?? []).flatMap(project =>
    typeof project.id === 'string' ? [{ id: project.id, name: typeof project.name === 'string' ? project.name : project.id }] : []));
  const projectName = (id: string) => projects().find(project => project.id === id)?.name ?? id;
  const scope = (g: Grant) => g.allProjects ? allScope : (g.projectIds ?? [g.projectId]).map(projectName).join(', ');
  const [flow, setFlow] = createSignal<Flow | null>(null);
  const [name, setName] = createSignal('');
  const [role, setRole] = createSignal<Role>('viewer');
  const [all, setAll] = createSignal(false);
  const [selected, setSelected] = createSignal<string[]>([]);
  const [notice, setNotice] = createSignal('');
  const [problem, setProblem] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [pendingCopy, setPendingCopy] = createSignal(false);
  const actionLocked = () => busy() ? 'Request in progress' : pendingCopy() ? 'Copy the pending credentials first' : undefined;
  let opener: HTMLElement | undefined;
  let heading: HTMLHeadingElement | undefined;
  let section: HTMLHeadingElement | undefined;
  let restoreFocusToSection = false;
  let requestId = '';
  let credential: Ops['service_grant_take']['reply'] | undefined;
  let disposed = false;
  onCleanup(() => { disposed = true; credential = undefined; });

  function open(next: Flow, event: MouseEvent, previous?: Grant) {
    if (actionLocked()) return;
    opener = event.currentTarget as HTMLElement;
    restoreFocusToSection = previous !== undefined || next.kind === 'restore' || next.kind === 'revoke' || next.kind === 'take';
    requestId = crypto.randomUUID();
    setName(previous?.name ?? '');
    setRole(previous?.role === 'operator' ? 'operator' : 'viewer');
    setAll(previous?.allProjects === true);
    setSelected(previous?.projectIds ?? []);
    setProblem('');
    setNotice('');
    setFlow(next);
    onSettled(() => heading?.focus());
  }

  function close(message = '') {
    const target = message && restoreFocusToSection ? section : opener;
    credential = undefined;
    setPendingCopy(false);
    setFlow(null);
    setProblem('');
    setNotice(message);
    onSettled(() => (target?.isConnected ? target : section)?.focus({ preventScroll: true }));
  }

  async function act(run: () => Promise<string>) {
    if (busy()) return;
    setBusy(true);
    setProblem('');
    try {
      const message = await run();
      if (!disposed) close(message);
    } catch (error) {
      if (!disposed) setProblem(error instanceof Error ? error.message : String(error));
    } finally {
      if (!disposed) {
        setBusy(false);
        p.onChange();
      }
    }
  }

  const validName = () => /^fleet-machine-[a-z0-9][a-z0-9-]{0,47}$/.test(name().trim());
  const enroll = () => {
    if (!validName() || !all() && !selected().length) return;
    void act(async () => {
      await op('service_grant_ask', { projectId: 'fleet', name: name().trim(), role: role(), requestId,
        reason: 'Requested in System › Access.', ...(all() ? { allProjects: true } : { projectIds: selected() }) });
      return 'Enrollment is waiting for the Fleet owner’s approval.';
    });
  };

  function confirm(f: Exclude<Flow, { kind: 'enroll' }>) {
    void act(async () => {
      if (f.kind === 'renew') {
        await op('service_grant_maintain', { projectId: f.grant.projectId, name: f.grant.name, action: 'renew', requestId });
        return 'Renewal requested. Cloudflare must confirm the new expiry.';
      }
      if (f.kind === 'revoke') {
        await op('service_grant_revoke', { name: f.grant.name });
        return 'Fleet access revoked. Cloudflare cleanup pending.';
      }
      if (f.kind === 'restore') {
        await op('service_grant_maintain', { projectId: f.grant.projectId, name: f.grant.name, action: 'restore',
          previousQuestionId: f.grant.questionId, requestId });
        return 'Restoration approved. Cloudflare enrollment pending.';
      }
      if (!navigator.clipboard?.writeText) throw new Error('Clipboard access is unavailable. The credential remains in Fleet.');
      const value = credential ?? await op('service_grant_take', { name: f.grant.name });
      if (disposed) return '';
      credential = value;
      setPendingCopy(true);
      // Keep a failed clipboard transfer retryable in this view, without a second disclosure or persistent storage.
      try {
        await navigator.clipboard.writeText(JSON.stringify({ clientId: value.clientId, clientSecret: value.clientSecret }));
      } catch {
        throw new Error('Clipboard access was refused. Allow clipboard access and retry here before closing.');
      }
      return 'Credentials copied. Transfer them into the designated machine secret store.';
    });
  }

  const rowActions = (g: Grant) => <div style={{ display: 'flex', 'flex-wrap': 'wrap', gap: 'var(--space-1)' }}>
    <Show when={g.enrollment === 'adopted'}>
      <Button label="Renew" name={`Renew ${g.name}`} kind="quiet" disabledReason={actionLocked() ?? (g.providerReadiness === 'expired' ? 'Credential expired' : g.paused ? 'Renewal paused' : undefined)} onClick={e => open({ kind: 'renew', grant: g }, e)} />
    </Show>
    <Show when={g.credentialsAvailable}>
      <Button label="Take credentials" name={`Take credentials for ${g.name}`} kind="quiet" disabledReason={actionLocked()} onClick={e => open({ kind: 'take', grant: g }, e)} />
    </Show>
    <Show when={g.allProjects !== undefined && ['adopted', 'provisioning', 'provisioning_failed'].includes(g.enrollment)}>
      <Button label="Revoke" name={`Revoke ${g.name}`} kind="quiet" disabledReason={actionLocked()} onClick={e => open({ kind: 'revoke', grant: g }, e)} />
    </Show>
    <Show when={g.allProjects !== undefined && g.enrollment === 'revoked' && g.questionId}>
      <Button label="Restore" name={`Restore ${g.name}`} kind="quiet" disabledReason={actionLocked()}
        onClick={e => open({ kind: 'restore', grant: g }, e)} />
    </Show>
    <Show when={g.allProjects !== undefined && g.enrollment === 'declined'}>
      <Button label="Request again" name={`Enroll ${g.name} again`} kind="quiet"
        disabledReason={actionLocked()} onClick={e => open({ kind: 'enroll' }, e, g)} />
    </Show>
    <Show when={status[g.enrollment]}><span class="muted">{status[g.enrollment]}</span></Show>
  </div>;

  return <section aria-label="Machine access">
    <h2 ref={section} tabindex={-1}>Machine access</h2>
    <p class="muted">Fleet manages one-year enrollment and renewal in Cloudflare.</p>
    <Show when={notice()}><p role="status">{notice()}</p></Show>
    <Show when={problem()}><ErrorBanner text={problem()} /></Show>
    <Show when={flow()?.kind === 'enroll'}>
      <InlineForm onSubmit={e => { e.preventDefault(); enroll(); }}>
        <h3 ref={heading} tabindex={-1}>Enroll a machine</h3>
        <TextField label="Machine name" value={name()} onChange={setName} help="Start with fleet-machine-." />
        <p>Role</p>
        <Choice label="Role" value={role()} onChange={v => setRole(v as Role)}
          options={[{ id: 'viewer', label: 'Viewer' }, { id: 'operator', label: 'Operator' }]} />
        <p>Project scope</p>
        <Choice label="Project scope" value={all() ? 'all' : 'named'} onChange={value => setAll(value === 'all')}
          options={[{ id: 'named', label: 'Named projects' }, { id: 'all', label: 'All projects' }]} />
        <Show when={!all()} fallback={<p>{allScope}</p>}>
          <ProjectPick label="Add a project" projects={projects().filter(project => !selected().includes(project.id))}
            value={null} onChange={id => { if (id) setSelected(ids => [...ids, id]); }} />
          <For each={selected()}>{id => <Button label={projectName(id)} name={`Remove ${projectName(id)}`} icon="x"
            kind="quiet" onClick={() => setSelected(ids => ids.filter(other => id !== other))} />}</For>
        </Show>
        <div class="qcard-choices">
          <Button label="Request approval" kind="primary" busy={busy()} onClick={enroll}
            disabledReason={!validName() ? 'Enter a fleet-machine- name' : !all() && !selected().length ? 'Select projects' : undefined} />
          <Button label="Cancel" kind="quiet" disabledReason={actionLocked()} onClick={() => close()} />
        </div>
      </InlineForm>
    </Show>
    <Show when={(() => { const f = flow(); return f && f.kind !== 'enroll' ? f : undefined; })()} keyed>{f =>
      <section>
        <h3 ref={heading} tabindex={-1}>{f.kind === 'renew' ? `Renew ${f.grant.name}?` : f.kind === 'revoke' ?
          'Revoke machine access' : f.kind === 'restore' ? 'Restore machine access' : 'Take machine credentials'}</h3>
        <Show when={f.kind === 'revoke'} fallback={<>
          <p>{f.grant.name} · {roleLabel(f.grant.role)} · {scope(f.grant)}</p>
          <p>{f.kind === 'renew' ? 'Fleet confirms the new expiry with Cloudflare.' : f.kind === 'restore' ?
            'Approve the same role and scope for a new one-year credential. The old credential stays revoked.' :
            'Fleet releases these credentials once. Copy them only when the designated machine secret store is ready.'}</p>
          <div class="qcard-choices">
            <Button label={f.kind === 'renew' ? 'Renew for one year' : f.kind === 'restore' ? 'Approve restoration' : 'Take and copy credentials'}
              kind="primary" busy={busy()} onClick={() => confirm(f)} />
            <Button label="Cancel" kind="quiet" disabledReason={actionLocked()} onClick={() => close()} />
          </div>
        </>}>
          <QuestionCard question={`Revoke access for ${f.grant.name}?`} tone="danger"
            context={<><p>{roleLabel(f.grant.role)} · {scope(f.grant)}</p>
              <p>Fleet blocks this machine immediately. Cloudflare cleanup follows. Restoring access requires a new enrollment approval.</p></>}
            choices={[{ label: 'Revoke access', primary: true }, { label: 'Cancel' }]}
            answering={busy() ? 'Revoke access' : undefined}
            onAnswer={answer => answer === 'Cancel' ? close() : confirm(f)} />
        </Show>
      </section>}
    </Show>
    <DetailSection title="Machine grants" action={<Button label="Enroll machine" icon="plus" kind="primary" disabledReason={actionLocked()} onClick={e => open({ kind: 'enroll' }, e)} />}>
      <Show when={p.grants.length}>
        <DataTable label="Machine grants" cls="machine-grants" head={<tr><th scope="col">Machine</th><th scope="col">Role</th>
          <th scope="col">Project scope</th><th scope="col">Actions</th><th scope="col">Expires</th><th scope="col">Last use</th></tr>}>
          <For each={p.grants} keyed={g => g.name}>{item => {
            const g = () => item();
            const issue = () => g().reconcileError ?? g().providerProblem ?? g().bindingProblem;
            return <TableRow>
              <TableName label={g().name} lead={<Icon name="terminal" />} />
              <td data-label="Role">{roleLabel(g().role)}</td><td data-label="Project scope">{scope(g())}</td>
              <td data-label="Actions">{rowActions(g())}<Show when={issue()}><span class="muted">{issue()}</span></Show></td>
              <td data-label="Expires" class="num">{g().lastConfirmedExpiry ? day(g().lastConfirmedExpiry!) : 'Unknown'}</td>
              <td data-label="Last use" class="num">{g().providerLastSeenAt ? moment(g().providerLastSeenAt!) : 'Unknown'}</td>
            </TableRow>;
          }}</For>
        </DataTable>
      </Show>
    </DetailSection>
  </section>;
}
