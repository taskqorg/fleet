// Fixed credential-free guest entry. This file is bundled with the signed release.
import { readFileSync } from 'node:fs';
import { isolatedVMJob } from './parity.mjs';
import { workerReadiness } from './worker/readiness.mjs';
import { DesignBlocked } from './provider.mjs';

try {
  const operation = Number(process.argv[2]);
  if (process.argv.length !== 3 || ![1, 2, 3, 4, 6].includes(operation))
    throw new Error('Unsupported fixed job');
  const payload = readFileSync(0);
  if (operation === 6) {
    if (payload.length !== 0) throw new Error('Unexpected qualification worker input');
    process.stdout.write(workerReadiness());
  } else {
    process.stdout.write(await isolatedVMJob(operation, payload));
  }
} catch (error) {
  process.exitCode = error instanceof DesignBlocked ? 42 : 1;
}
