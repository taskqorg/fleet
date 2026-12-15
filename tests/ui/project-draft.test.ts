import { test } from 'node:test';
import assert from 'node:assert/strict';
import { parseProjectDraft } from '../../app/src/views/project-draft.ts';

const bundle = { settings: { name: 'x' }, contextFiles: [] };
const draft = (repoSha: string | null) => JSON.stringify({ bundle, base: { content: bundle, revision: 3, contentSha: 'c', repoSha }, requestId: 'r' });

// Requirement (fleet-definition-editors.md, One home per kind): an unsent project draft restored with a repoSha from before
// projects stopped being compared with the repository gets no false conflict. Risk: Save disabled for every such draft.
test('a restored draft base loses its stale repoSha', () => {
  assert.equal(parseProjectDraft(draft('abc'))?.base.repoSha, null);
  assert.equal(parseProjectDraft(draft('abc'))?.base.revision, 3);
});
test('an invalid draft is not restored', () => {
  assert.equal(parseProjectDraft('{"base":{}}'), null);
  assert.equal(parseProjectDraft('not json'), null);
});
