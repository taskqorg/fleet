const isRec = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v);
const validBundle = (value: unknown): boolean =>
  isRec(value) && isRec(value.settings) && Array.isArray(value.contextFiles)
  && value.contextFiles.every(file => isRec(file) && typeof file.path === 'string' && typeof file.text === 'string');

/** An unsent project edit read back from the browser, or null when it is not a valid one. Projects live in the store and
 * are not compared with the repository (fleet-definition-editors.md, One home per kind): a draft saved before that carries
 * a repoSha in its base, which would read as a conflict, so it is dropped here. */
export function parseProjectDraft(text: string): Record<string, unknown> | null {
  try {
    const saved: unknown = JSON.parse(text);
    if (!isRec(saved)) return null;
    const base = saved.base, pending = saved.pendingSave;
    if (isRec(base)) base.repoSha = null;
    const pendingOk = !pending || (isRec(pending) && (pending.name === 'project_create' || pending.name === 'project_update')
      && isRec(pending.body) && typeof pending.body.requestId === 'string' && validBundle(pending.body.content));
    return validBundle(saved.bundle) && isRec(base) && validBundle(base.content) && Number.isSafeInteger(base.revision)
      && typeof base.contentSha === 'string' && typeof saved.requestId === 'string' && pendingOk ? saved : null;
  } catch { return null; }
}
