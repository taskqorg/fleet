import { posix } from 'node:path';
import { renderedApp } from './design-impact.mjs';

const source = /\.(?:[cm]?[jt]sx?)$/;
const relative = /^\.{1,2}\//;
const specifier = /(?:\bfrom\s*|\bimport\s*\(?\s*|\brequire\s*\(\s*)\u0001(\d+)\u0001/g;
const suffixes = ['', '.ts', '.tsx', '.mjs', '.js', '.jsx', '.json', '/index.ts', '/index.tsx', '/index.mjs', '/index.js'];

// Comments are dropped and each string literal becomes a token, so import-like text inside a comment or string is no dependency.
// ponytail: regex literals holding quotes can confuse the scan; a real parser is the upgrade path.
function tokens(text) {
  const strings = [];
  let code = '';
  for (let i = 0; i < text.length;) {
    const c = text[i], next = text[i + 1];
    if (c === '/' && next === '/') { while (i < text.length && text[i] !== '\n') i++; continue; }
    if (c === '/' && next === '*') { const end = text.indexOf('*/', i + 2); i = end < 0 ? text.length : end + 2; code += ' '; continue; }
    if (c === '"' || c === "'" || c === '`') {
      let j = i + 1;
      while (j < text.length && text[j] !== c && (c === '`' || text[j] !== '\n')) j += text[j] === '\\' ? 2 : 1;
      const value = text.slice(i + 1, j);
      strings.push(c === '`' && value.includes('${') ? null : value);
      code += '\u0001' + (strings.length - 1) + '\u0001';
      i = j + 1;
      continue;
    }
    code += c;
    i++;
  }
  return { code, strings };
}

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
    const { code, strings } = tokens(text);
    for (const [, index] of code.matchAll(specifier)) {
      const spec = strings[index];
      if (typeof spec !== 'string' || !relative.test(spec)) continue;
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
