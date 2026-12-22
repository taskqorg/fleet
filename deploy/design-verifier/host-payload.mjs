// Writes host-payload.json, the release manifest of the pinned tool payload (T-FLT-1217), on stdout.
// Run by the release producer on a tool store filled from the verified, pinned archives:
//   node host-payload.mjs <config/tool-pins.json> <tool store> <deploy/design-verifier/worker> > host-payload.json
// The verifier (host-backend.mjs verifyPayload) compares the host against this file byte by byte before every job.
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { hashTree, pinnedNodeDir } from './host-backend.mjs';

const [pinsFile, tools, scripts] = process.argv.slice(2);
const pins = JSON.parse(readFileSync(pinsFile, 'utf8'));
const t = pins.targets['linux-amd64'];
console.log(JSON.stringify({ version: 1, pins: { node: t.node.sha256, chromium: t.chromium.sha256, playwright: t.playwright.sha512 }, trees: {
  node: hashTree(pinnedNodeDir(pins, tools)), chromium: hashTree(join(tools, 'chromium', t.chromium.sha256)),
  playwright: hashTree(join(tools, 'playwright', t.playwright.sha512)), scripts: hashTree(scripts) } }, null, 1));
