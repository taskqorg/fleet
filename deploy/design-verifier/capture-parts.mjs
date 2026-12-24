// Writes capture-parts.json, the release's digest per part of design capture, on stdout. Run by the release producer in the
// source tree. The coordinator compares the pinned release's file with its own (design_pin_drift.go): equal files mean
// the host needs nothing from a new release. Digests are of sources, so what only travels inside a bundle, like the base
// app, asks for no re-pin; of the contract schemas only the definitions the designer validates replies against count.
import { createHash } from 'node:crypto';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { setupReplyContract } from './designer-setup-replies.mjs';

const dir = 'deploy/design-verifier';
const digest = paths => {
  const hash = createHash('sha256');
  for (const path of paths) hash.update(path + '\0' + createHash('sha256').update(readFileSync(path)).digest('hex') + '\n');
  return hash.digest('hex');
};
const files = readdirSync(dir, { recursive: true, withFileTypes: true }).filter(entry => entry.isFile())
  .map(entry => join(entry.parentPath, entry.name)).sort()
  .filter(path => !/\.md$|\.cases\.json$|\/host-fonts\.json$/.test(path));
const designer = path => /\/(designer[^/]*|capture-runtime|git)\.mjs$/.test(path);
const tools = JSON.parse(readFileSync('config/tool-pins.json', 'utf8')).targets['linux-amd64'];
console.log(JSON.stringify({
  renderer: digest(files.filter(path => !designer(path))),
  'designer scripts': digest([...files.filter(designer), 'scripts/app-originals-fixture.ts', 'packages/ui/scripts/capture-scene.mjs']) +
    createHash('sha256').update(JSON.stringify(setupReplyContract())).digest('hex'),
  Chromium: tools.chromium.sha256,
  Playwright: tools.playwright.sha512,
  Node: tools.node.sha256,
  fonts: digest([dir + '/host-fonts.json']),
}));
