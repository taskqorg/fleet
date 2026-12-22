// Regenerates the route cases of the protected parity policy (/etc/fleet-design-verifier/parity-v2.json) from the
// maintained fixtures of app-originals-fixture.ts, which CI renders against the current app
// (tests/ui/design-fixtures.check.mjs). The operator installs the output: scripts/README.md, Parity policy.
//   node scripts/parity-policy.mjs <policy.json>          print the policy with current cases
//   node scripts/parity-policy.mjs --check <policy.json>  list each case, exit 1 when one differs from its fixture
// Only cases the policy already has are replaced. Impact paths, images, and cases without a fixture stay as reviewed.
import { readFileSync } from 'node:fs';
import { isDeepStrictEqual } from 'node:util';
import { loadPolicy } from '../deploy/design-verifier/parity.mjs';
import { appOriginalsFixture, historyFixture, liveFixture, projectSetupFixture, systemAccessFixture } from './app-originals-fixture.ts';

const args = process.argv.slice(2);
const check = args[0] === '--check';
if (check) args.shift();
if (args.length !== 1) {
  console.error('usage: parity-policy.mjs [--check] <policy.json>');
  process.exit(2);
}
const policy = JSON.parse(readFileSync(args[0], 'utf8'));
const placeholder = '0'.repeat(64);
const fixtures = new Map([appOriginalsFixture, projectSetupFixture, liveFixture, systemAccessFixture, historyFixture]
  .flatMap(fixture => fixture.cases.map(({ scopeKey, scenario }) => [scopeKey, scenario])));
let stale = 0;
for (const [key, current] of Object.entries(policy.cases)) {
  const fixture = fixtures.get(key);
  if (!fixture) {
    console.error('no fixture ' + key);
    continue;
  }
  const { recipe, sourceSha256, clock } = current;
  const next = JSON.parse(JSON.stringify({ recipe, sourceSha256, ...(clock !== undefined && { clock }), ...fixture }));
  const same = isDeepStrictEqual(current, next);
  console.error((same ? 'current    ' : 'stale      ') + key);
  if (same) continue;
  // A sealed original was rendered with the old replies: it needs a new capture, not only new replies.
  if (recipe !== placeholder || sourceSha256 !== placeholder) throw new Error(key + ' is pinned to a sealed original; capture it again first');
  stale++;
  policy.cases[key] = next;
}
const output = JSON.stringify(policy, null, 2) + '\n';
loadPolicy(() => output);
if (check) process.exitCode = stale ? 1 : 0;
else process.stdout.write(output);
