import { test } from 'node:test';
import assert from 'node:assert/strict';
import { dropStaleRepoSha } from '../../app/src/views/project-draft.ts';

// Requirement (fleet-definition-editors.md, One home per kind): an unsent project draft restored with a repoSha from before
// projects stopped being compared with the repository gets no false conflict. Risk: Save disabled for every such draft.
test('a restored draft base loses its stale repoSha', () => {
  const saved = dropStaleRepoSha({ base: { revision: 3, contentSha: 'c', repoSha: 'abc' }, requestId: 'r' });
  assert.equal(saved.base.repoSha, null);
  assert.equal(saved.base.revision, 3);
  assert.deepEqual(dropStaleRepoSha({ requestId: 'r' }), { requestId: 'r' });
});
