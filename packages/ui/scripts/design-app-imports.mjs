import { existsSync } from 'node:fs';
import { posix } from 'node:path';
import { fileURLToPath } from 'node:url';
import { renderedApp } from './design-impact.mjs';

const source = /\.(?:[cm]?[jt]sx?)$/;
const relative = /^\.{1,2}\//;
const loaders = { js: 'js', mjs: 'js', cjs: 'js', jsx: 'jsx', ts: 'ts', mts: 'ts', cts: 'ts', tsx: 'tsx' };
// esbuild resolves extensionless imports in this order, then a directory's index with the same order.
const extensions = ['.tsx', '.ts', '.jsx', '.js', '.css', '.json'];
// A TypeScript source may import its own output name: `./a.js` finds `a.ts`.
const rewrites = { '.js': ['.ts', '.tsx'], '.jsx': ['.ts', '.tsx'], '.mjs': ['.mts'], '.cjs': ['.cts'] };
export function candidates(base) {
  const ext = posix.extname(base);
  return [base, ...(rewrites[ext] ?? []).map(to => base.slice(0, -ext.length) + to),
    ...extensions.map(suffix => base + suffix), ...extensions.map(suffix => base + '/index' + suffix)];
}
// The release bundle ships the esbuild binary beside the verifier files; the module cannot find it by itself there.
const shipped = fileURLToPath(new URL('./esbuild', import.meta.url));
if (!process.env.ESBUILD_BINARY_PATH && existsSync(shipped)) process.env.ESBUILD_BINARY_PATH = shipped;

// esbuild parses the file (comments, templates, regex literals) and reports its output import records; no bundling happens.
// verbatimModuleSyntax keeps unused and type-only imports: an unused import still counts as a dependency (conservative).
// Specifiers it cannot resolve statically (computed dynamic imports) are not reported.
// A syntax error yields no imports (the app build rejects the file anyway); a parser that cannot start throws, so
// the walk fails and the check stays pending rather than reading as nonvisual.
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
    for (const spec of await specifiers(build, from, text).catch(error => { if (error?.errors) return []; throw error; })) {
      if (!relative.test(spec)) continue;
      const base = posix.normalize(posix.join(posix.dirname(from), spec.replace(/[?#].*$/, '')));
      const target = candidates(base).find(path => present.has(path));
      if (!target || seen.has(target)) continue;
      seen.add(target);
      if (!renderedApp(target)) reached.add(target);
      if (source.test(target)) queue.push(target);
    }
  }
  return reached;
}
