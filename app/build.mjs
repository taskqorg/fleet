// Builds the operator app into dist/app (docs/designs/fleet-operator-app.md §7): hashed ESM chunks per view, CSS from tokens,
// index.html, a service worker with the precache list, one manifest and icon per installable view, and a size report.
import { build } from 'esbuild';
import { createHash } from 'node:crypto';
import { mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { basename } from 'node:path';
import { gzipSync } from 'node:zlib';
import { uiCss, tokens } from '../packages/ui/scripts/tokens.mjs';
import { solidEsbuildPlugin } from '../packages/ui/scripts/solid-esbuild.mjs';
import './public-limits/build.mjs';

const root = new URL('..', import.meta.url), out = new URL('../dist/app/', import.meta.url);
const shellCacheEnabled = process.env.FLEET_APP_SHELL_CACHE !== '0';
const updateQuery = '_fleet_update';
// Source maps go to dist/app/sourcemaps, which the coordinator never serves (it serves assets/ and named entry files);
// the host that installs a release uploads them to Bugsink (docs/designs/fleet-error-tracking.md, Source maps).
const maps = new URL('sourcemaps/', out);
rmSync(out, { recursive: true, force: true });
mkdirSync(maps, { recursive: true });
mkdirSync(new URL('assets/', out), { recursive: true }); mkdirSync(new URL('manifests/', out), { recursive: true }); mkdirSync(new URL('icons/', out), { recursive: true });

const res = await build({
  entryPoints: [new URL('app/src/main.tsx', root).pathname], bundle: true, splitting: true, format: 'esm', minify: true, target: 'es2022',
  outdir: new URL('assets/', out).pathname, entryNames: 'main-[hash]', chunkNames: 'chunk-[hash]',
  conditions: ['solid'], plugins: [solidEsbuildPlugin({ sourceMap: true })],
  define: { __FLEET_SHELL_CACHE__: JSON.stringify(shellCacheEnabled), __FLEET_UPDATE_QUERY__: JSON.stringify(updateQuery) },
  loader: { '.json': 'json' }, legalComments: 'none', metafile: true, write: false, sourcemap: 'external', sourcesContent: true,
});
// Each script gets a debug ID (the form `sentry-cli sourcemaps inject` writes): a stack frame of the script names its
// source map in Bugsink without guessing by release or path. The ID is derived from the script, so a rebuild of the same
// commit gives the same IDs. The snippet is appended, so the map's lines stay valid.
const debugId = text => { const h = createHash('sha256').update(text).digest('hex'); return `${h.slice(0, 8)}-${h.slice(8, 12)}-4${h.slice(13, 16)}-${(8 | parseInt(h[16], 16) & 3).toString(16)}${h.slice(17, 20)}-${h.slice(20, 32)}`; };
const ids = {};
for (const f of res.outputFiles) if (f.path.endsWith('.js')) {
  const id = ids[f.path] = debugId(f.text);
  const js = f.text + `!function(){try{var e="undefined"!=typeof window?window:"undefined"!=typeof globalThis?globalThis:"undefined"!=typeof self?self:{},n=(new e.Error).stack;n&&(e._sentryDebugIds=e._sentryDebugIds||{},e._sentryDebugIds[n]="${id}",e._sentryDebugIdIdentifier="sentry-dbid-${id}")}catch(e){}}();\n//# debugId=${id}\n`;
  writeFileSync(f.path, js);
}
for (const f of res.outputFiles) if (f.path.endsWith('.js.map')) {
  const id = ids[f.path.slice(0, -4)], map = JSON.parse(f.text);
  writeFileSync(new URL(basename(f.path), maps), JSON.stringify({ ...map, debug_id: id, debugId: id }));
}
for (const p of Object.keys(res.metafile.outputs)) if (p.endsWith('.map')) delete res.metafile.outputs[p];
const toRel = p => p.split('/dist/app/')[1] ?? p.replace(/^.*dist\/app\//, '');
const files = Object.keys(res.metafile.outputs).map(toRel);
const main = files.find(f => /assets\/main-.*\.js$/.test(f));
const mainOut = Object.entries(res.metafile.outputs).find(([p]) => toRel(p) === main)?.[1];
const preloads = (mainOut?.imports ?? [])
  .filter(i => i.kind === 'import-statement')
  .map(i => toRel(i.path))
  .filter(f => f.startsWith('assets/') && f.endsWith('.js'))
  .map(f => `<link rel="modulepreload" href="/${f}">`)
  .join('');

const css = uiCss('html,body,#app{height:100%}') + readFileSync(new URL('app/src/views/atlas/atlas.css', root), 'utf8');
const cssName = `assets/app-${createHash('sha256').update(css).digest('hex').slice(0, 10)}.css`;
writeFileSync(new URL(cssName, out), css);

// Reuse the navigation's Fleet mark for browser tabs and every installed workspace.
const brand = {};
for (const name of ['fleet.svg', 'fleet-180.png', 'fleet-192.png', 'fleet-512.png']) {
  const bytes = readFileSync(new URL(`packages/ui/brand/${name}`, root));
  const dot = name.lastIndexOf('.');
  const path = `assets/${name.slice(0, dot)}-${createHash('sha256').update(bytes).digest('hex').slice(0, 10)}${name.slice(dot)}`;
  writeFileSync(new URL(path, out), bytes);
  brand[name] = '/' + path;
  files.push(path);
}
// The installable views are the registry's seven rail sections (packages/ui/src/registry.ts, nav: true), read through esbuild:
// the address bar shows their target routes (app/src/routes.ts), whose first segment names the section.
const reg = await build({ entryPoints: [new URL('packages/ui/src/registry.ts', root).pathname], bundle: true, format: 'esm', write: false, loader: { '.json': 'json' } });
const { workspaces } = await import('data:text/javascript;base64,' + Buffer.from(reg.outputFiles[0].text).toString('base64'));
const VIEWS = Object.fromEntries(workspaces.filter(w => w.nav).map(w => [w.id, ['Fleet ' + w.label, w.icon]]));
// The sections with a manifest. The coordinator serves index.html for every path outside /api/ and the static files, so
// earlier routes and unknown paths reach the app's redirect and not-found page (go/coordinator/artifact_routes.go appRoutes).
writeFileSync(new URL('screens.json', out), JSON.stringify(Object.keys(VIEWS)));
const accent = tokens.color.light.accent;
for (const [view, [name]] of Object.entries(VIEWS)) {
  const manifest = JSON.stringify({ id: `/${view}`, name, short_name: name.replace('Fleet ', ''), start_url: `/${view}`, scope: '/', display: 'standalone', background_color: tokens.color.light.bg, theme_color: accent, icons: [
    { src: brand['fleet.svg'], sizes: 'any', type: 'image/svg+xml', purpose: 'any' },
    ...[192, 512].map(size => ({ src: brand[`fleet-${size}.png`], sizes: `${size}x${size}`, type: 'image/png', purpose: 'any' })),
  ] }, null, 1);
  writeFileSync(new URL(`manifests/${view}.webmanifest`, out), manifest);
  if (view === 'live') writeFileSync(new URL('manifests/home.webmanifest', out), JSON.stringify({ ...JSON.parse(manifest), id: '/home' }, null, 1));
}

const html = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="color-scheme" content="light dark">
<title>Fleet</title><meta name="theme-color" content="${accent}">
<link rel="stylesheet" href="/${cssName}">
<link rel="icon" type="image/svg+xml" href="${brand['fleet.svg']}">
<link rel="apple-touch-icon" sizes="180x180" href="${brand['fleet-180.png']}">
<script>
(() => {
  const workspaces = ${JSON.stringify(Object.keys(VIEWS))};
  const manifest = document.createElement('link');
  manifest.rel = 'manifest';
  manifest.crossOrigin = 'use-credentials';
  function updateManifest() {
    const view = location.pathname.split('/')[1];
    const href = '/manifests/' + (workspaces.includes(view) ? view : 'live') + '.webmanifest';
    if (manifest.getAttribute('href') !== href) manifest.href = href;
  }
  updateManifest();
  document.head.appendChild(manifest);
  navigation.addEventListener('currententrychange', updateManifest);
})();
</script>
${preloads}<script type="module" src="/${main}"></script>
</head><body><div id="app"></div><noscript>Fleet needs JavaScript.</noscript></body></html>
`;
writeFileSync(new URL('index.html', out), html);

const worker = new URL('sw.js', out);
if (shellCacheEnabled) {
  const assets = [...files.filter(path => path.startsWith('assets/')), cssName];
  const integrity = bytes => 'sha256-' + createHash('sha256').update(bytes).digest('base64');
  const precache = [['/live', integrity(html)], ...assets.sort().map(path => ['/' + path, integrity(readFileSync(new URL(path, out)))])];
  const cacheName = 'fleet-shell-' + createHash('sha256').update(JSON.stringify(precache)).digest('hex');
  writeFileSync(worker, `const SHELL_CACHE = ${JSON.stringify(cacheName)};
const PRECACHE = ${JSON.stringify(precache)};
const WORKSPACES = ${JSON.stringify(Object.keys(VIEWS))};
const UPDATE_QUERY = ${JSON.stringify(updateQuery)};
${readFileSync(new URL('sw.js', import.meta.url), 'utf8')}`);
} else {
  writeFileSync(worker, readFileSync(new URL('sw-disabled.js', import.meta.url)));
}

let total = 0, totalGz = 0;
for (const f of files.filter(f => f.endsWith('.js'))) { const b = readFileSync(new URL(f, out)); total += b.length; totalGz += gzipSync(b).length; }
const mainB = readFileSync(new URL(main, out));
console.log(`app: dist/app, main ${(mainB.length / 1024).toFixed(0)} KB raw / ${(gzipSync(mainB).length / 1024).toFixed(0)} KB gzip; all JS ${(total / 1024).toFixed(0)} KB raw / ${(totalGz / 1024).toFixed(0)} KB gzip (target first-load <= 200 KB raw)`);
