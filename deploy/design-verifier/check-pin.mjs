// Refuse to switch `current` while the protected VM config pins another release commit.
// Usage: check-pin.mjs <release.json> [vm-backend.json]; exit 0 = switch allowed (no VM config, or same commit).
import { readFileSync } from 'node:fs';

export function pinProblem(release, config) {
  if (config === undefined) return;
  if (config?.releaseCommit !== release?.commit)
    return `vm-backend.json pins ${String(config?.releaseCommit).slice(0, 7)} but this release is ${String(release?.commit).slice(0, 7)}: re-qualify the golden guest and write the broker manifest and vm-backend.json for this commit first`;
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const [releasePath, configPath = '/etc/fleet-design-verifier/vm-backend.json'] = process.argv.slice(2);
  let config;
  try { config = JSON.parse(readFileSync(configPath, 'utf8')); }
  catch (error) { if (error.code !== 'ENOENT') { console.error(`Unreadable ${configPath}: ${error.message}`); process.exit(1); } }
  const problem = pinProblem(JSON.parse(readFileSync(releasePath, 'utf8')), config);
  if (problem) { console.error(problem); process.exit(1); }
}
