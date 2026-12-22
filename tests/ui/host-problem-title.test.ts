import assert from 'node:assert/strict';
import { test } from 'node:test';
import { build } from 'esbuild';
// @ts-expect-error ESM helper module
import { solidEsbuildPlugin } from '../../packages/ui/scripts/solid-esbuild.mjs';
import type { HostProblem } from '../../contracts/generated/ops.ts';

const bundle = await build({
  stdin: {
    contents: "export { hostProblemFacts, hostProblemTitle } from './app/src/views/system-idle.tsx';",
    resolveDir: process.cwd(),
    loader: 'ts',
  },
  bundle: true,
  write: false,
  platform: 'node',
  format: 'esm',
  conditions: ['solid', 'browser'],
  plugins: [solidEsbuildPlugin()],
});
const { hostProblemFacts, hostProblemTitle } = await import('data:text/javascript;base64,' + Buffer.from(bundle.outputFiles[0].text).toString('base64')) as typeof import('../../app/src/views/system-idle.tsx');

test('a host that refuses starts reads "Refuses starts" on System and Hosts, never as an edge answer (T-FLT-1233 review 4)', () => {
  const refused = { kind: 'refuses_starts', route: '', status: 0, detail: 'mac is overloaded (free disk 12.0 GB (0.6%))' } as HostProblem;
  assert.equal(hostProblemTitle(refused), 'Refuses starts');
  assert.equal(hostProblemFacts(refused), refused.detail);
  // A scoped viewer gets the state without the refusal text: the row still says what it means.
  assert.equal(hostProblemFacts({ ...refused, detail: '' }), 'Every waiting start lists this host among its refusals');
  const edge = { kind: 'edge', route: '/healthz', status: 502 } as HostProblem;
  assert.equal(hostProblemTitle(edge), 'Edge answers /healthz with 502');
  assert.equal(hostProblemFacts(edge), '');
});
