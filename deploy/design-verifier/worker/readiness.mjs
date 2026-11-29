import { execFileSync } from 'node:child_process';
import { constants, accessSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { assertAllocation, assertScratch } from '../designer-allocation.mjs';

const state = '/var/lib/fleet-design-capture-job/readiness';
const fixture = 'fleet-renderer-readiness\n';
const options = { stdio: 'ignore', timeout: 4000 };

function checked(check) {
  try { return check() !== false; }
  catch { return false; }
}

function stagingReady() {
  const input = join(state, 'input');
  const file = join(input, 'fixture');
  for (const target of [input, file]) {
    try {
      accessSync(target, constants.W_OK);
      return false;
    } catch (error) {
      if (error.code !== 'EACCES' && error.code !== 'EROFS') return false;
    }
  }
  const result = join(state, 'results/fixture');
  writeFileSync(result, readFileSync(file), { flag: 'wx' });
  try { return readFileSync(result, 'utf8') === fixture; }
  finally { rmSync(result); }
}

export function workerReadiness() {
  const allocation = checked(assertAllocation);
  const privateTmp = checked(assertScratch);
  const staging = checked(stagingReady);
  let git = false, tar = false;
  if (allocation && privateTmp) {
    const work = mkdtempSync('/tmp/fleet-renderer-readiness-');
    try {
      git = checked(() => {
        execFileSync('/usr/bin/git', ['init', '--bare', '--quiet', 'git'], { ...options, cwd: work });
        return readFileSync(join(work, 'git/HEAD'), 'utf8').startsWith('ref: refs/heads/');
      });
      tar = checked(() => {
        writeFileSync(join(work, 'fixture'), fixture, { flag: 'wx' });
        mkdirSync(join(work, 'unpacked'));
        execFileSync('/usr/bin/tar', ['-cf', 'fixture.tar', 'fixture'], { ...options, cwd: work });
        execFileSync('/usr/bin/tar', ['-xf', 'fixture.tar', '-C', 'unpacked'], { ...options, cwd: work });
        return readFileSync(join(work, 'unpacked/fixture'), 'utf8') === fixture;
      });
    } finally {
      rmSync(work, { recursive: true });
    }
  }
  const result = Buffer.alloc(9);
  result.writeUInt32BE(process.getuid(), 0);
  result.writeUInt32BE(process.getgid(), 4);
  for (const [bit, passed] of [git, tar, allocation, privateTmp, staging].entries())
    if (passed) result[8] |= 1 << bit;
  return result;
}
