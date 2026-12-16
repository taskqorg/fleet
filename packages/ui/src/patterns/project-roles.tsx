import { createMemo, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { DiffRow, InheritedRows } from '../controls/diff-row.tsx';
import { Choice, TextField } from '../controls/forms.tsx';
import { DetailSection } from '../controls/primitives.tsx';
import { editorRoles, roleModeOf, roleName, type RoleAssignments, type RoleMode, type RoleModes } from './project-roles-state.ts';

// Project agent roles (T-FLT-1125, owner selection Q-FLT-1842): each role is the system default, the project's own profile,
// or blocked ("none"). Setup shows the project's own assignments first and folds the inherited defaults; the editor groups
// the three modes per role.

export * from './project-roles-state.ts';

const choices = [
  { id: 'default', label: 'Use default' },
  { id: 'project', label: 'Set profile' },
  { id: 'blocked', label: 'Block role' },
];

export function ProjectRoleSummary(p: { defaults?: RoleAssignments; own: RoleAssignments; action?: JSX.Element }) {
  const own = createMemo(() => Object.entries(p.own).filter(([, profile]) => profile !== ''));
  const inherited = createMemo(() => Object.entries(p.defaults ?? {}).filter(([role]) => !p.own[role]));
  return (
    <DetailSection title="Who works" action={p.action}>
      <div class="project-role-summary" data-role-surface="summary">
        <Show when={own().length > 0}><p class="project-role-note muted">Project assignments</p></Show>
        <For each={own()}>{([role, profile]) => (
          <Show when={profile !== 'none'} fallback={
            <div class="project-role-blocked">
              <DiffRow field={roleName(role)} value="Blocked" base={p.defaults?.[role] ?? 'No system profile'} />
              <p class="muted">Fleet refuses new tasks that require this role.</p>
            </div>
          }>
            <DiffRow field={roleName(role)} value={profile} base={p.defaults?.[role] ?? 'No system profile'} />
          </Show>
        )}</For>
        <Show when={p.defaults} fallback={<p class="project-role-note muted">System defaults are unavailable.</p>}>
          <Show when={inherited().length !== 0}>
            <InheritedRows count={inherited().length}>
              <For each={inherited()}>{([role, profile]) => (
                <div class="diff-row"><span class="dr-field mono">{roleName(role)}</span><span class="dr-value">{profile}</span></div>
              )}</For>
            </InheritedRows>
          </Show>
        </Show>
      </div>
    </DetailSection>
  );
}

/**
 * The role editor. The caller holds the draft (own, modes) and applies the pure transitions of project-roles-state.ts:
 * onMode for a mode pick, onProfile for typed text. Only a mode pick changes a mode, so clearing the profile or typing
 * "none" keeps the field mounted and focused. Roles are the system's, the project's own and those picked in this draft,
 * so a custom role without a default can be set.
 */
export function ProjectRoleEditor(p: {
  defaults?: RoleAssignments; own: RoleAssignments; modes: RoleModes;
  onMode: (role: string, mode: RoleMode) => void; onProfile: (role: string, profile: string) => void;
}) {
  const roles = createMemo(() => editorRoles(p.defaults, p.own, p.modes));
  const mode = (role: string) => roleModeOf(p.own, p.modes, role);
  return (
    <DetailSection title="Agent roles">
      <div class="project-role-editor" data-role-surface="editor">
        <Show when={!p.defaults}><p class="project-role-note muted">System defaults are unavailable.</p></Show>
        <For each={roles()} keyed={role => role}>{item => {
          const role = item();
          const name = roleName(role);
          return (
            <fieldset class="project-role-field" data-project-role={role}>
              <legend>{name}</legend>
              <div class="project-role-controls">
                <Choice label={name + ' assignment'} options={choices} value={mode(role)} wrapLabels
                  onChange={next => p.onMode(role, next as RoleMode)} />
                <div class="project-role-value">
                  <Show when={mode(role) === 'default'}>
                    <p class="muted">System default <span class="mono">{p.defaults?.[role] ?? 'None'}</span></p>
                  </Show>
                  <Show when={mode(role) === 'project'}>
                    <TextField label={name + ' profile'} value={p.own[role] ?? ''} onChange={value => p.onProfile(role, value)} />
                  </Show>
                  <Show when={mode(role) === 'blocked'}>
                    <p class="t-danger">Fleet refuses new tasks that require this role.</p>
                  </Show>
                </div>
              </div>
            </fieldset>
          );
        }}</For>
      </div>
    </DetailSection>
  );
}
