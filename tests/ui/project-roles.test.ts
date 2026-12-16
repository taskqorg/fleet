// Project roles editor state (T-FLT-1125, packages/ui/src/patterns/project-roles-state.ts): the mode is explicit state.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  editRoleProfile, editorRoles, pickRoleMode, roleDraftProblem, roleModeOf,
} from '../../packages/ui/src/patterns/project-roles-state.ts';

const defaults = { pm: 'pm', worker: 'coding-worker', reviewer: 'codex-reviewer', designer: 'codex-designer' };

test('clearing a saved override keeps Set profile and its field; Save waits for a profile', () => {
  const cleared = editRoleProfile({ worker: 'claude-worker' }, {}, 'worker', '');
  assert.equal(roleModeOf(cleared.own, cleared.modes, 'worker'), 'project', 'an empty profile is still Set profile');
  assert.ok(editorRoles(defaults, cleared.own, cleared.modes).includes('worker'));
  assert.equal(roleDraftProblem(cleared.own, cleared.modes), 'Enter a profile for each project assignment');
  const typed = editRoleProfile(cleared.own, cleared.modes, 'worker', 'claude-worker-2');
  assert.equal(roleDraftProblem(typed.own, typed.modes), undefined);
});

test('a saved override edited to "none" without a mode pick stays in Set profile', () => {
  let state = { own: { worker: 'claude-worker' } as Record<string, string>, modes: {} };
  for (const typed of ['', 'n', 'no', 'non', 'none']) {
    state = editRoleProfile(state.own, state.modes, 'worker', typed);
    assert.equal(roleModeOf(state.own, state.modes, 'worker'), 'project', 'after typing ' + JSON.stringify(typed));
  }
  assert.match(roleDraftProblem(state.own, state.modes) ?? '', /choose Block role/);
});

test('typing "none" inside a longer profile id never switches to Block role', () => {
  let state = pickRoleMode({}, {}, 'worker', 'project');
  for (const typed of ['n', 'no', 'non', 'none', 'none-', 'none-worker']) {
    state = editRoleProfile(state.own, state.modes, 'worker', typed);
    assert.equal(roleModeOf(state.own, state.modes, 'worker'), 'project', 'after typing ' + typed);
  }
  assert.equal(state.own.worker, 'none-worker');
  const none = editRoleProfile(state.own, state.modes, 'worker', 'none');
  assert.match(roleDraftProblem(none.own, none.modes) ?? '', /choose Block role/);
});

test('mode picks write the draft: default removes, block writes none, Set profile opens empty or keeps typed text', () => {
  let state = pickRoleMode({ worker: 'claude-worker' }, {}, 'worker', 'blocked');
  assert.deepEqual(state.own, { worker: 'none' });
  state = pickRoleMode(state.own, state.modes, 'worker', 'project');
  assert.deepEqual(state.own, { worker: '' });
  const typed = editRoleProfile(state.own, state.modes, 'worker', 'typed');
  state = pickRoleMode(typed.own, typed.modes, 'worker', 'project');
  assert.deepEqual(state.own, { worker: 'typed' }, 'picking Set profile again keeps the typed text');
  state = pickRoleMode(state.own, state.modes, 'worker', 'default');
  assert.deepEqual(state.own, {});
  assert.equal(roleModeOf(state.own, state.modes, 'worker'), 'default');
});

test('a custom role without a default can be set and stays listed after Use default', () => {
  let state = pickRoleMode({ investigator: 'claude-worker' }, {}, 'investigator', 'default');
  assert.ok(editorRoles(defaults, state.own, state.modes).includes('investigator'));
  state = pickRoleMode(state.own, state.modes, 'investigator', 'project');
  assert.equal(roleModeOf(state.own, state.modes, 'investigator'), 'project');
  assert.deepEqual(editRoleProfile(state.own, state.modes, 'investigator', 'codex-worker').own, { investigator: 'codex-worker' });
});
