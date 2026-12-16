import { createSignal, Show } from 'solid-js';
import { ProjectRoleEditor, ProjectRoleSummary, editRoleProfile, pickRoleMode, type RoleAssignments, type RoleModes } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { defaults, own } from './fixture.ts';

// Project roles (T-FLT-1125, owner selection Q-FLT-1842): Setup's Who works and the roles editor with explicit modes.
export default function Scene(p: SceneProps) {
  const [roles, setRoles] = createSignal<RoleAssignments>(p.path.endsWith('-blocked') ? { ...own, worker: 'none' } : own);
  const [modes, setModes] = createSignal<RoleModes>({});
  return <article class="detail configuration-pane">
    <Show when={p.path.endsWith('-editor')} fallback={<ProjectRoleSummary defaults={defaults} own={roles()} />}>
      <ProjectRoleEditor defaults={defaults} own={roles()} modes={modes()}
        onProfile={(role, profile) => { const next = editRoleProfile(roles(), modes(), role, profile); setModes(next.modes); setRoles(next.own); }}
        onMode={(role, mode) => { const next = pickRoleMode(roles(), modes(), role, mode); setModes(next.modes); setRoles(next.own); }} />
    </Show>
  </article>;
}
