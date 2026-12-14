import { readFileSync } from 'node:fs';
import { runInNewContext } from 'node:vm';
import assert from 'node:assert/strict';
import test from 'node:test';

const handlerSource = readFileSync(new URL('../../go/coordinator/youtrack_outside_app/comments.js', import.meta.url), 'utf8');

test('the YouTrack handler checks the current issue project and visibility before posting', () => {
  const posted = [];
  const issue = {
    isReported: true,
    project: { key: 'ADX' },
    isVisibleTo: user => user === 'invented-connector-user',
    addComment(text, user) {
      posted.push({ text, user });
      return { id: '4-1', text, created: 1 };
    },
  };
  const api = { Issue: { findById: ref => ref === 'ADX-4' ? issue : null } };
  const exported = {};
  runInNewContext(handlerSource, { exports: exported, require: () => api });
  const add = exported.httpHandler.endpoints.find(endpoint => endpoint.method === 'POST');
  assert.equal(add.scope, 'project');
  assert.equal(add.permissions.join(','), 'CREATE_COMMENT');

  const post = (user, issueKey = 'ADX-4') => {
    const response = { code: 200, json(body) { this.payload = body; } };
    add.handle({
      project: { key: 'ADX' },
      currentUser: user,
      request: { json: () => ({ issue: issueKey, text: 'fixture comment' }) },
      response,
    });
    return response;
  };
  assert.equal(post('invented-connector-user').payload.id, '4-1');
  assert.equal(post('invented-no-issue-visibility').code, 404);
  assert.equal(post('invented-connector-user', 'ADX-5').code, 404);
  // A readable alias can still resolve after a move, but the handler must use
  // the issue's project in its own transaction instead of the caller's lookup.
  issue.project = { key: 'OTHER' };
  assert.equal(post('invented-connector-user').code, 404);
  assert.deepEqual(posted, [{ text: 'fixture comment', user: 'invented-connector-user' }]);
});
