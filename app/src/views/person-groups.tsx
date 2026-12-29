import { createMemo, createSignal, For, Show } from 'solid-js';
import {
  AgeChip, Button, Choice, DetailSection, Empty, ErrorBanner, InlineForm, KvRow, PickMenu, Skeleton, TextField,
} from '../../../packages/ui/src/index.ts';
import type { AccessScope, GrantAccessSource, PersonGroupChangeRequest, PersonGroupSummary } from '../../../contracts/generated/ops.ts';
import { op } from '../api.ts';
import { useLocation, useSearch } from '../router.ts';
import { useOp } from '../store.ts';

/** The YouTrack projects a grant covers: its bound one, or every one it names. */
export const youtrackScope = (s: AccessScope): string | undefined => s.youtrackProjects?.join(', ') ?? s.youtrackProject;

export const resourceKind = (kind: string) => ({ postgres: 'PostgreSQL', mysql: 'MySQL', files: 'Files', youtrack: 'YouTrack', server: 'Server', site: 'Site' })[kind] ?? kind;
export const accessLevelLabel = (level: 'read' | 'comment' | 'write') => ({ read: 'Read', comment: 'Comment', write: 'Write' })[level];
export const accessSourceLabel = (source: GrantAccessSource) => [
  ...(source.direct ? ['Direct'] : []),
  ...source.groups.map(group => 'Via ' + group.name),
  ...(source.project ? ['Project roster'] : []),
].join(' · ');

const choiceOptions = (groups: PersonGroupSummary[]) => groups.map(g => ({ id: g.id, label: g.name }));

export function GroupChoices(props: { groups: PersonGroupSummary[]; value: string[]; onChange: (ids: string[]) => void }) {
  return <Choice wrapLabels label="Groups" options={choiceOptions(props.groups)} value={props.value} onChange={id =>
    props.onChange(props.value.includes(id) ? props.value.filter(g => g !== id) : [...props.value, id])} />;
}

export function PersonGroups() {
  const me = useOp('me', {});
  /** An agent login reads groups and changes none; the coordinator refuses it too. */
  const changes = () => me.data?.changesGroups === true;
  const read = useOp('person_groups', {});
  const [, go] = useLocation();
  const search = useSearch();
  const groups = () => read.data?.groups ?? [];
  const selected = createMemo(() => groups().find(g => g.id === new URLSearchParams(search()).get('group')) ?? groups()[0]);
  const [editor, setEditor] = createSignal<'create' | 'rename' | 'member' | 'delete' | 'remove'>();
  const [value, setValue] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [notice, setNotice] = createSignal('');
  let opener: HTMLElement | undefined;
  const open = (action: NonNullable<ReturnType<typeof editor>>, event: MouseEvent, initial = '') => {
    opener = event.currentTarget as HTMLElement;
    setValue(initial);
    setError('');
    setNotice('');
    setEditor(action);
  };
  const close = () => {
    setEditor(undefined);
    queueMicrotask(() => opener?.focus({ preventScroll: true }));
  };
  const select = (id: string) => {
    setError('');
    setNotice('');
    setEditor(undefined);
    go('/humans?tab=groups&group=' + encodeURIComponent(id));
  };
  const change = async (body: PersonGroupChangeRequest, message: string) => {
    setError('');
    setBusy(true);
    try {
      const result = await op('person_group_change', body);
      close();
      if (body.action === 'create') select(result.id);
      if (body.action === 'removeMember') queueMicrotask(() =>
        document.querySelector<HTMLElement>('[data-return-key=group-add-member]')?.focus({ preventScroll: true }));
      if (body.action === 'delete') {
        go('/humans?tab=groups', { replace: true });
        queueMicrotask(() => document.querySelector<HTMLElement>('[data-return-key=new-person-group]')?.focus({ preventScroll: true }));
      }
      read.reload();
      setNotice(message);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  const saveName = () => {
    const action = editor();
    if ((action === 'create' || action === 'rename') && value().trim() && !busy()) {
      void change({ action, group: action === 'rename' ? selected()?.id : undefined, name: value().trim() },
        action === 'create' ? 'Group created' : 'Group renamed');
    }
  };
  return <div class="stack" data-ui="person-groups">
    <DetailSection title="Person groups" action={changes() ? <Button label="New group" icon="plus" kind="primary" returnKey="new-person-group"
      disabledReason={busy() ? 'Working' : undefined} onClick={e => open('create', e)} /> : undefined}>
      <Show when={groups().length}>
        <Choice wrapLabels label="Person groups" options={choiceOptions(groups())} value={selected()?.id ?? ''}
          onChange={id => { if (!busy()) select(id); }} />
      </Show>
    </DetailSection>
    <Show when={read.error || error()}>{err => <ErrorBanner text={err()} />}</Show>
    <div role="status"><Show when={notice()}>{notice()}</Show></div>
    <Show when={editor() === 'create' || editor() === 'rename'}>
      <InlineForm cls="res-bar" label={editor() === 'create' ? 'Create group' : 'Rename group'} onSubmit={e => { e.preventDefault(); saveName(); }}>
        <TextField label="Group name" value={value()} onChange={setValue} focus />
        <Button label={editor() === 'create' ? 'Create group' : 'Save name'} type="submit" busy={busy()}
          disabledReason={value().trim() ? undefined : 'Enter a group name'} />
        <Button label="Cancel" kind="quiet" disabledReason={busy() ? 'Working' : undefined} onClick={close} />
      </InlineForm>
    </Show>
    <Show when={selected()} fallback={<Show when={read.data} fallback={<Show when={!read.error}><Skeleton rows={3} /></Show>}>
      <Empty text="No person groups yet." />
    </Show>}>{group => {
      const used = () => group().projects.length + group().grants.length + group().connectors.length > 0;
      const available = () => (read.data?.people ?? []).filter(p => !group().members.some(m => m.email === p.email));
      const working = () => busy() ? 'Working' : undefined;
      return <>
        <div class="dsec-h">
          <h2 class="detail-title grow">{group().name}</h2>
          <Show when={changes()}><Button label="Rename group" icon="pencil" iconOnly disabledReason={working()} onClick={e => open('rename', e, group().name)} /></Show>
        </div>
        <DetailSection title="Members" count={group().members.length} action={changes() ? <Button label="Add member" icon="plus" returnKey="group-add-member"
          disabledReason={working() ?? (!available().length ? 'All roster people are members' : undefined)} onClick={e => open('member', e)} /> : undefined}>
          <Show when={editor() === 'member'}>
            <div class="res-bar">
              <PickMenu label="Choose a person" icon="shield" value={value()} onChange={setValue}
                options={[['', 'Select a person'], ...available().map(p => [p.email, p.name + ' · ' + p.email] as const)]} />
              <Button label="Add to group" busy={busy()} disabledReason={value() ? undefined : 'Choose a person'}
                onClick={() => void change({ action: 'addMember', group: group().id, email: value() }, 'Member added')} />
              <Button label="Cancel" kind="quiet" disabledReason={working()} onClick={close} />
            </div>
          </Show>
          <For each={group().members}>{member =>
            <KvRow label={member.name} meta={member.email} value={<Show when={changes()}><Button icon="x" iconOnly kind="quiet"
              label={'Remove ' + member.name} disabledReason={working()} onClick={e => open('remove', e, member.email)} /></Show>} />
          }</For>
          <Show when={editor() === 'remove'}>
            <div class="res-bar">
              <span>Remove {group().members.find(m => m.email === value())?.name ?? value()} from {group().name}?</span>
              <Button label="Remove member" kind="danger" busy={busy()}
                onClick={() => void change({ action: 'removeMember', group: group().id, email: value() }, 'Member removed')} />
              <Button label="Cancel" kind="quiet" disabledReason={working()} onClick={close} />
            </div>
          </Show>
        </DetailSection>
        <Show when={used()} fallback={
          <Show when={editor() === 'delete'} fallback={<Show when={changes()}><Button label="Delete group" kind="danger" disabledReason={working()} onClick={e => open('delete', e)} /></Show>}>
            <div class="res-bar">
              <span>Delete {group().name}?</span>
              <Button label="Delete group" kind="danger" busy={busy()}
                onClick={() => void change({ action: 'delete', group: group().id }, 'Group deleted')} />
              <Button label="Cancel" kind="quiet" disabledReason={working()} onClick={close} />
            </div>
          </Show>
        }>
          <DetailSection title="Used by">
            <Show when={group().projects.length}><KvRow label="Projects" value={<span>{group().projects.join(', ')}</span>} /></Show>
            <Show when={group().grants.length}><KvRow label="Resource grants" value={<span>{group().grants.map(g =>
              g.projectId.toUpperCase() + ' · ' + resourceKind(g.kind) + ' ' + g.level).join(', ')}</span>} /></Show>
            <Show when={group().connectors.length}><KvRow label="Connectors" value={<span>{group().connectors.join(', ')}</span>} /></Show>
            <Show when={changes()}><p class="muted">Remove these assignments before deleting the group.</p></Show>
          </DetailSection>
        </Show>
        <Show when={group().id} keyed>{id => <GroupHistory id={id} />}</Show>
      </>;
    }}</Show>
  </div>;
}

function GroupHistory(props: { id: string }) {
  const [open, setOpen] = createSignal(false);
  const read = useOp('setting_changes', () => open() ? { target: 'person-group:' + props.id } : null);
  const label = (change: Record<string, unknown>) => {
    const field = String(change.field);
    if (field.startsWith('member:')) return (change.value ? 'Added ' : 'Removed ') + field.slice(7);
    if (field.startsWith('project:')) return (change.value ? 'Assigned to ' : 'Removed from ') + field.slice(8);
    return field === 'deleted' ? 'Deleted group' : (change.previous ? 'Renamed to ' : 'Created ') + String(change.value);
  };
  return <div>
    <Button label="Group history" icon="history" kind="quiet" expanded={open()} onClick={() => setOpen(!open())} />
    <Show when={open()}>
      <Show when={read.error}>{err => <ErrorBanner text={err()} onRetry={read.reload} />}</Show>
      <For each={read.data?.changes}>{change =>
        <KvRow label={label(change)} meta={String(change.by)} value={<AgeChip t={Number(change.at)} />} />
      }</For>
    </Show>
  </div>;
}

export function ProjectGroupMembership(props: { projectId: string }) {
  const me = useOp('me', {});
  const read = useOp('project_person_groups', () => me.data?.owner ? { projectId: props.projectId } : null);
  const [edit, setEdit] = createSignal(false);
  const [draft, setDraft] = createSignal<string[]>([]);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const all = useOp('person_groups', () => edit() ? {} : null);
  const selected = () => read.data?.groups ?? [];
  let opener: HTMLElement | undefined;
  let original: string[] = [];
  const close = () => {
    setEdit(false);
    queueMicrotask(() => opener?.focus({ preventScroll: true }));
  };
  const save = async () => {
    setBusy(true);
    setError('');
    try {
      await op('project_person_groups_change', { projectId: props.projectId,
        add: draft().filter(id => !original.includes(id)), remove: original.filter(id => !draft().includes(id)) });
      read.reload();
      close();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return <Show when={me.data?.owner}>
    <DetailSection title="Project membership · Operator" action={<Button label="Edit project membership" icon="pencil" iconOnly
      expanded={edit()} disabledReason={read.data ? undefined : 'Project membership is loading'} onClick={e => {
        opener = e.currentTarget as HTMLElement;
        original = selected().map(g => g.id);
        setDraft(original); setError(''); setEdit(true);
      }} />}>
      <Show when={read.error || all.error || error()}>{err => <ErrorBanner text={err()} />}</Show>
      <Show when={read.data}><KvRow label="Groups" value={<span>{selected().map(g => g.name).join(', ') || 'No group assignments'}</span>} /></Show>
      <Show when={edit()}>
        <Show when={all.data} fallback={<Show when={!all.error}><Skeleton rows={1} /></Show>}>
          {data => <GroupChoices groups={data().groups} value={draft()} onChange={setDraft} />}
        </Show>
        <div class="res-bar">
          <Button label="Save membership" kind="primary" busy={busy()} disabledReason={all.data ? undefined : 'Groups are loading'} onClick={() => void save()} />
          <Button label="Cancel" kind="quiet" disabledReason={busy() ? 'Working' : undefined} onClick={close} />
        </div>
      </Show>
    </DetailSection>
  </Show>;
}

export function ProjectMyAccess(props: { projectId: string }) {
  const read = useOp('my_access', () => ({ projectId: props.projectId }));
  const project = () => read.data?.projects[0];
  return <div class="detail">
    <Show when={read.error}>{err => <ErrorBanner text={err()} onRetry={read.reload} />}</Show>
    <Show when={project()} fallback={<Show when={!read.error}><Skeleton rows={3} /></Show>}>
      {p => <DetailSection title={(read.data?.person.name ?? 'My') + '’s access'}>
        <KvRow label="Project membership" value={<span>{p().membership.groups.length ? 'Operator · ' : ''}{accessSourceLabel(p().membership)}</span>} />
        <For each={p().grants}>{grant => <KvRow label={resourceKind(grant.kind) + ((youtrackScope(grant.scope) ?? grant.scope.database) ? ' · ' + (youtrackScope(grant.scope) ?? grant.scope.database) : '')}
          meta={accessLevelLabel(grant.level)} value={<span>{accessSourceLabel(grant.source)}</span>} />}</For>
      </DetailSection>}
    </Show>
    <Show when={read.data?.connectors?.length}>
      <DetailSection title="Connectors for Fleet runs">
        <For each={read.data?.connectors}>{connector =>
          <KvRow label={connector.name} value={<span>{accessSourceLabel(connector.source)}</span>} />
        }</For>
      </DetailSection>
    </Show>
  </div>;
}
