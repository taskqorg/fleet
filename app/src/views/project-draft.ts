/** Projects live in the store and are not compared with the repository (fleet-definition-editors.md, One home per kind):
 * a draft saved before that carries a repoSha in its base, which would read as a conflict against the now-null one. */
export function dropStaleRepoSha<T>(saved: T): T {
  const base = (saved as { base?: unknown } | null)?.base;
  if (base && typeof base === 'object' && !Array.isArray(base)) (base as { repoSha: string | null }).repoSha = null;
  return saved;
}
