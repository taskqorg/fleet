import childProcess from 'node:child_process';
import { existsSync } from 'node:fs';
import { posix } from 'node:path';
import { fileURLToPath } from 'node:url';
import { renderedApp } from './design-impact.mjs';

const source = /\.(?:[cm]?[jt]sx?)$/;
const relative = /^\.{1,2}\//;
const loaders = { js: 'js', mjs: 'js', cjs: 'js', jsx: 'jsx', ts: 'ts', mts: 'ts', cts: 'ts', tsx: 'tsx' };
// esbuild resolves extensionless imports in this order, then a directory's index with the same order.
const extensions = ['.tsx', '.ts', '.jsx', '.js', '.css', '.json'];
// A TypeScript source may import its own output name: `./a.js` finds `a.ts` when no `a.js.*` file exists. A trailing slash names a directory.
const rewrites = { '.js': ['.ts', '.tsx'], '.jsx': ['.ts', '.tsx'], '.mjs': ['.mts'], '.cjs': ['.cts'] };
export function candidates(specifier) {
  const directory = specifier.endsWith('/'), base = posix.normalize(specifier).replace(/\/$/, '');
  const ext = posix.extname(base);
  const files = directory ? [] : [base, ...extensions.map(suffix => base + suffix),
    ...(rewrites[ext] ?? []).map(to => base.slice(0, -ext.length) + to)];
  return [...files, ...extensions.map(suffix => base + '/index' + suffix)];
}
// The release bundle ships the esbuild binary beside the verifier files; the module cannot find it by itself there.
const shipped = fileURLToPath(new URL('./esbuild', import.meta.url));
if (!process.env.ESBUILD_BINARY_PATH && existsSync(shipped)) process.env.ESBUILD_BINARY_PATH = shipped;

// esbuild parses the file (comments, templates, regex literals) and reports its output import records; no bundling happens.
// verbatimModuleSyntax keeps unused and type-only imports: an unused import still counts as a dependency (conservative).
// Specifiers it cannot resolve statically (computed dynamic imports) are not reported.
// A syntax error hides the file's imports, so the walk fails closed: it collects the file and throws UnparsedSource
// (named paths) instead of counting the file as having no imports. A parser that cannot start throws, so the check
// stays pending rather than reading as nonvisual.
export class UnparsedSource extends Error {
  // The published reason is cut at 400 characters (verifier.mjs). Whole paths are listed while they fit with the `(+N more)`
  // suffix; a first path too long for the limit keeps its tail (the file name) behind an ellipsis.
  constructor(paths) {
    const head = 'Design review needed: import graph cannot be read, unparsable source: ', limit = 400;
    const more = n => n ? ` (+${n} more)` : '';
    let text = head, shown = 0;
    for (const path of paths) {
      const rest = paths.length - shown - 1, room = limit - text.length - (shown ? 2 : 0) - more(rest).length;
      const item = path.length <= room ? path : shown ? null : '…' + path.slice(path.length - room + 1);
      if (item === null) break;
      text += (shown ? ', ' : '') + item; shown++;
    }
    super(text + more(paths.length - shown));
    this.paths = paths;
  }
}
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
  // Only a missing module is the fallback; a module that fails to initialise throws (the check stays pending).
  const esbuild = await import('esbuild').catch(error => {
    if (error?.code === 'ERR_MODULE_NOT_FOUND') return null;
    throw error;
  });
  const build = esbuild?.build;
  if (!build) return new Set();
  // The Git worker fails closed when a descendant outlives it (git-isolated.mjs). esbuild's API runs its binary as a
  // long-lived service child and stop() only signals it, so the walk records the children esbuild starts and waits
  // for each to exit before it returns.
  const { spawn } = childProcess, children = [];
  childProcess.spawn = (...args) => { const child = spawn(...args); children.push(child); return child; };
  try { return await walk(build, files, read); }
  finally {
    childProcess.spawn = spawn;
    await esbuild.stop();
    await Promise.all(children.map(child => child.exitCode !== null || child.signalCode !== null ? null
      : new Promise(done => { child.once('exit', done); child.ref(); })));
  }
}

async function walk(build, files, read) {
  const present = new Set(files);
  const seen = new Set(), reached = new Set(), unparsed = [];
  const queue = files.filter(path => renderedApp(path) && source.test(path));
  for (const path of queue) seen.add(path);
  while (queue.length) {
    const from = queue.pop();
    const text = read(from);
    if (typeof text !== 'string') continue;
    for (const spec of await specifiers(build, from, text).catch(error => { if (error?.errors) { unparsed.push(from); return []; } throw error; })) {
      if (!relative.test(spec)) continue;
      const base = posix.join(posix.dirname(from), spec.replace(/[?#].*$/, ''));
      const target = candidates(base).find(path => present.has(path));
      if (!target || seen.has(target)) continue;
      seen.add(target);
      if (!renderedApp(target)) reached.add(target);
      if (source.test(target)) queue.push(target);
    }
  }
  if (unparsed.length) throw new UnparsedSource(unparsed.sort());
  return reached;
}
