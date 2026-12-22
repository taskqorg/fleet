// Font inventory of what the sandbox itself sees: run inside the host bwrap (`node /trusted/fonts.mjs`) so the
// hash covers the mounts Chromium gets, not the host tree. Imported by tests for the same pure function.
import { createHash } from 'node:crypto';
import { readFileSync, readdirSync, statSync, lstatSync } from 'node:fs';
import { join } from 'node:path';

// Every place fontconfig reads fonts or configuration from.
export const fontRoots = ['/usr/share/fonts', '/usr/local/share/fonts', '/usr/share/fontconfig', '/etc/fonts'];
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');

// Symlinks are followed as the sandbox resolves them: a file is hashed by content, a directory is walked, a link that
// does not resolve is a `broken` line. A missing root contributes nothing; a root that is a link follows the same rule.
function entries(path, out, depth) {
  let info;
  try { info = statSync(path); }
  catch (error) {
    if (error.code === 'ENOENT' && depth === 0) { try { lstatSync(path); out.push([path, 'broken']); } catch { /* absent */ } return; }
    if (error.code === 'ENOENT') { out.push([path, 'broken']); return; }
    throw error;
  }
  if (info.isDirectory()) {
    if (depth > 12) throw new Error('font tree too deep: ' + path);
    for (const name of readdirSync(path)) entries(join(path, name), out, depth + 1);
  } else if (info.isFile()) out.push([path, 'file']);
}

// sha256 over "<sha256>  <path>\n" (file) or "broken  <path>\n" lines, sorted by path bytes.
export function fontInventory(roots = fontRoots, read = readFileSync) {
  const list = [];
  for (const root of roots) entries(root, list, 0);
  return sha256(list.sort(([a], [b]) => Buffer.compare(Buffer.from(a), Buffer.from(b)))
    .map(([path, kind]) => (kind === 'file' ? sha256(read(path)) : 'broken') + '  ' + path + '\n').join(''));
}

// Only the explicit flag prints, so a bundle that imports this module never does.
if (process.argv[2] === '--print-font-inventory') process.stdout.write(fontInventory());
