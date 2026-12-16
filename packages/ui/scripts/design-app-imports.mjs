import { posix } from 'node:path';
import { renderedApp } from './design-impact.mjs';

const source = /\.(?:[cm]?[jt]sx?)$/;
const relative = /^\.{1,2}\//;
const loaders = { js: 'js', mjs: 'js', cjs: 'js', jsx: 'jsx', ts: 'ts', mts: 'ts', cts: 'ts', tsx: 'tsx' };
const suffixes = ['', '.ts', '.tsx', '.mjs', '.js', '.jsx', '.json', '/index.ts', '/index.tsx', '/index.mjs', '/index.js'];

// esbuild parses the file (comments, templates, regex literals) and reports its output import records; no bundling happens.
// verbatimModuleSyntax keeps unused and type-only imports: an unused import still counts as a dependency (conservative).
// Specifiers it cannot resolve statically (computed dynamic imports) are not reported.
async function specifiers(build, path, text) {
  const { metafile } = await build({ stdin: { contents: text, loader: loaders[path.split('.').at(-1)] }, bundle: false,
    write: false, metafile: true, logLevel: 'silent', outfile: 'out.js',
    tsconfigRaw: { compilerOptions: { verbatimModuleSyntax: true } } });
  return Object.values(metafile.outputs)[0].imports.map(item => item.path);
}

// Static import graph of the rendered app at one commit. `files` lists every path of the tree; `read(path)` answers its text.
// Every source file inside the rendered-app prefixes is a root. The result lists files OUTSIDE the prefixes that a root
// reaches through relative imports, so a helper the app imports counts as rendered even when it lives elsewhere.
// ponytail: bare and aliased specifiers are not followed (workspace packages sit inside the prefixes); the full bundler graph is the upgrade path.
// A file that fails to parse yields no imports here; the app build rejects it anyway.
export async function appImports(files, read) {
  // esbuild loads lazily: a host without it (no installed dependencies) falls back to the prefix list alone.
  const build = await import('esbuild').then(module => module.build, () => null);
  if (!build) return new Set();
  const present = new Set(files);
  const seen = new Set(), reached = new Set();
  const queue = files.filter(path => renderedApp(path) && source.test(path));
  for (const path of queue) seen.add(path);
  while (queue.length) {
    const from = queue.pop();
    const text = read(from);
    if (typeof text !== 'string') continue;
    for (const spec of await specifiers(build, from, text).catch(() => [])) {
      if (!relative.test(spec)) continue;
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
