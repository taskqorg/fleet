import { posix } from 'node:path';
import { renderedApp } from './design-impact.mjs';

const source = /\.(?:[cm]?[jt]sx?)$/;
const specifier = /(?:\bfrom\s*|\bimport\s*\(\s*|\bimport\s+|\brequire\s*\(\s*)(["'])(\.{1,2}\/[^"'\n]*)\1/g;
const suffixes = ['', '.ts', '.tsx', '.mjs', '.js', '.jsx', '.json', '/index.ts', '/index.tsx', '/index.mjs', '/index.js'];

// Static import graph of the rendered app at one commit. `files` lists every path of the tree; `read(path)` answers its text.
// Every source file inside the rendered-app prefixes is a root. The result lists files OUTSIDE the prefixes that a root
// reaches through relative imports, so a helper the app imports counts as rendered even when it lives elsewhere.
// ponytail: bare and aliased specifiers are not followed (workspace packages sit inside the prefixes); the bundler graph is the upgrade path.
export function appImports(files, read) {
  const present = new Set(files);
  const seen = new Set(), reached = new Set();
  const queue = files.filter(path => renderedApp(path) && source.test(path));
  for (const path of queue) seen.add(path);
  while (queue.length) {
    const from = queue.pop();
    const text = read(from);
    if (typeof text !== 'string') continue;
    for (const [, , spec] of text.matchAll(specifier)) {
      const base = posix.normalize(posix.join(posix.dirname(from), spec.replace(/[?#].*$/, '')));
      const target = suffixes.map(suffix => base + suffix).find(path => present.has(path));
      if (!target || seen.has(target)) continue;
      seen.add(target);
      if (!renderedApp(target)) reached.add(target);
      if (source.test(target)) queue.push(target);
    }
  }
  return reached;
}
