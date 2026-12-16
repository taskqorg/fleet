import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { pinProblem } from '../../deploy/design-verifier/check-pin.mjs';

const a = 'a'.repeat(40), b = 'b'.repeat(40);

test('the verifier does not switch current while vm-backend.json pins another commit', () => {
  assert.equal(pinProblem({ commit: a }, undefined), undefined);
  assert.equal(pinProblem({ commit: a }, { releaseCommit: a }), undefined);
  assert.match(pinProblem({ commit: b }, { releaseCommit: a }), /pins aaaaaaa but this release is bbbbbbb/);
  const dir = mkdtempSync(join(tmpdir(), 'pin-'));
  writeFileSync(join(dir, 'release.json'), JSON.stringify({ commit: b }));
  writeFileSync(join(dir, 'vm.json'), JSON.stringify({ releaseCommit: a }));
  const script = new URL('../../deploy/design-verifier/check-pin.mjs', import.meta.url).pathname;
  assert.equal(spawnSync('node', [script, join(dir, 'release.json'), join(dir, 'vm.json')]).status, 1);
  assert.equal(spawnSync('node', [script, join(dir, 'release.json'), join(dir, 'none.json')]).status, 0);
});
