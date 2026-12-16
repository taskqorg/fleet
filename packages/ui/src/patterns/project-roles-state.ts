// Project roles editor state (T-FLT-1125): the profiles a project sets and each role's mode, kept apart. The mode is
// explicit state that only pickRoleMode changes; editing the profile text never does, so clearing the field or typing
// "none" keeps the role in Set profile with its field mounted.

export type RoleAssignments = Record<string, string>;
export type RoleMode = 'default' | 'project' | 'blocked';
export type RoleModes = Record<string, RoleMode>;

export const roleName = (role: string) => role.length <= 3 ? role.toUpperCase() : role[0].toUpperCase() + role.slice(1);

/** The mode a saved value starts in: absent is the default, "none" a block, anything else the project's own profile. */
export const savedRoleMode = (profile: string | undefined): RoleMode =>
  profile === undefined ? 'default' : profile === 'none' ? 'blocked' : 'project';

/** A role's current mode: the one picked in this draft, else the one its saved value has. */
export const roleModeOf = (own: RoleAssignments, modes: RoleModes, role: string): RoleMode => modes[role] ?? savedRoleMode(own[role]);

/** The draft after a mode pick: Use default removes the project's value, Block role writes "none", Set profile opens an
 * empty profile (or keeps the one already typed). */
export function pickRoleMode(own: RoleAssignments, modes: RoleModes, role: string, mode: RoleMode): { own: RoleAssignments; modes: RoleModes } {
  const before = roleModeOf(own, modes, role);
  const { [role]: _, ...rest } = own;
  const next = mode === 'default' ? rest : mode === 'blocked' ? { ...rest, [role]: 'none' }
    : before === 'project' ? own : { ...rest, [role]: '' };
  return { own: next, modes: { ...modes, [role]: mode } };
}

/** The draft after typing a profile: the value changes, the mode does not (it is pinned to the mode the role had, so a
 * saved override edited to "none" stays in Set profile). */
export function editRoleProfile(own: RoleAssignments, modes: RoleModes, role: string, profile: string): { own: RoleAssignments; modes: RoleModes } {
  return { own: { ...own, [role]: profile }, modes: { ...modes, [role]: roleModeOf(own, modes, role) } };
}

/** Why the draft cannot be saved: a Set profile role with no profile, or with "none" typed as its profile. */
export function roleDraftProblem(own: RoleAssignments, modes: RoleModes): string | undefined {
  for (const [role, profile] of Object.entries(own)) {
    if (roleModeOf(own, modes, role) !== 'project') continue;
    if (profile.trim() === '') return 'Enter a profile for each project assignment';
    if (profile.trim() === 'none') return 'To block ' + roleName(role) + ', choose Block role';
  }
}

/** The roles the editor lists: the system's, the project's own, and any picked in this draft (a custom role set to Use
 * default stays listed). */
export const editorRoles = (defaults: RoleAssignments | undefined, own: RoleAssignments, modes: RoleModes) =>
  [...new Set([...Object.keys(defaults ?? {}), ...Object.keys(own), ...Object.keys(modes)])];
