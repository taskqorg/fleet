import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { test } from 'node:test';

for (const [name, script] of [
  ['protected VM transport protocol', 'vm-transport.test.py'],
  ['designer capture authorization, VM transport and teardown', 'design-capture-vm.test.py'],
  ['host capture service: permit, ledger and refusals', 'host-capture.test.py'],
]) {
  test(name, () => {
    const result = spawnSync('python3', ['-B', fileURLToPath(new URL('./' + script, import.meta.url))],
      { encoding: 'utf8', timeout: 15_000 });
    assert.equal(result.status, 0, result.stderr || result.error?.message);
  });
}

// The re-pin's broker drain (deploy/design-verifier/repin.sh) as its own CI result, named in the log.
test('broker honours the re-pin drain and marks its running job', () => {
  const result = spawnSync('python3', ['-B', fileURLToPath(new URL('./design-capture-vm.test.py', import.meta.url)), '-v',
    '-k', 'test_repin_drain_refuses_new_jobs_and_marks_the_running_one'], { encoding: 'utf8', timeout: 15_000 });
  assert.equal(result.status, 0, result.stderr || result.error?.message);
  assert.match(result.stderr, /test_repin_drain_refuses_new_jobs_and_marks_the_running_one .* ok/);
  assert.match(result.stderr, /Ran 1 test/);
});
