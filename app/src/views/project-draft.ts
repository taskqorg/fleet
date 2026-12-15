const isRec = (v: unknown): v is Record<string, any> => !!v && typeof v === 'object' && !Array.isArray(v);
const validBundle = (value: unknown): boolean =>
  isRec(value) && isRec(value.settings) && Array.isArray(value.contextFiles)
  && value.contextFiles.every(file => isRec(file) && typeof file.path === 'string' && typeof file.text === 'string');

/** An unsent project edit read back from the browser, or null when it is not a valid one. Projects live in the store and
 * are not compared with the repository (fleet-definition-editors.md, One home per kind): a draft saved before that carries
 * a repoSha in its base, which would read as a conflict, so it is dropped here. */
export function parseProjectDraft(text: string): Record<string, any> | null {
  try {
    const saved = JSON.parse(text);
    if (!isRec(saved)) return null;
    if (isRec(saved.base)) saved.base.repoSha = null;
    return validBundle(saved.bundle) && validBundle(saved.base?.content) && Number.isSafeInteger(saved.base.revision) && typeof saved.base.contentSha === 'string' && typeof saved.requestId === 'string' && (!saved.pendingSave || (['project_create', 'project_update'].includes(saved.pendingSave.name) && typeof saved.pendingSave.body?.requestId === 'string' && validBundle(saved.pendingSave.body.content)))
      ? saved : null;
  } catch { return null; }
}
