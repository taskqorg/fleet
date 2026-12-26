import { build } from 'esbuild';
import { createHash } from 'node:crypto';
import { mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { solidEsbuildPlugin } from '../../packages/ui/scripts/solid-esbuild.mjs';
import { tokens, uiCss } from '../../packages/ui/scripts/tokens.mjs';

const output = new URL('../../dist/public-limits/', import.meta.url);
const brand = new URL('../../packages/ui/brand/', import.meta.url);
const hash = content => createHash('sha256').update(content).digest('hex').slice(0, 12);
const write = (name, content) => writeFileSync(new URL(name, output), content);

const { outputFiles: [bundle] } = await build({
  entryPoints: [new URL('../src/public-limits.tsx', import.meta.url).pathname],
  bundle: true, write: false, format: 'esm', minify: true, target: 'es2022',
  conditions: ['solid'], plugins: [solidEsbuildPlugin()], legalComments: 'none',
});
const css = uiCss('html,body,#app{min-height:100%}');
const assets = {
  [`limits-${hash(bundle.contents)}.js`]: bundle.contents,
  [`limits-${hash(css)}.css`]: css,
  ...Object.fromEntries(['fleet.svg', 'fleet-180.png', 'fleet-192.png', 'fleet-512.png']
    .map(name => [name, readFileSync(new URL(name, brand))])),
};
const [js, stylesheet] = Object.keys(assets);
const manifest = JSON.stringify({
  id: '/', name: 'Fleet Subscription Limits', short_name: 'Fleet Limits', start_url: '/', scope: '/',
  display: 'standalone', background_color: tokens.color.light.bg, theme_color: tokens.color.light.bg,
  icons: [192, 512].map(size => ({ src: `/fleet-${size}.png`, sizes: `${size}x${size}`, type: 'image/png' })),
});
const html = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <meta name="color-scheme" content="light dark">
  <title>Subscription limits · Fleet</title>
  <link rel="manifest" href="/limits.webmanifest">
  <link rel="icon" href="/fleet.svg" type="image/svg+xml">
  <link rel="apple-touch-icon" href="/fleet-180.png">
  <link rel="stylesheet" href="/${stylesheet}">
  <script type="module" src="/${js}"></script>
</head>
<body>
  <div id="app"></div>
  <noscript>Subscription limits requires JavaScript.</noscript>
</body>
</html>
`;
const shell = ['/', '/limits.webmanifest', ...Object.keys(assets).map(name => `/${name}`)];
const worker = readFileSync(new URL('sw.js', import.meta.url), 'utf8');
const revision = hash(JSON.stringify([html, manifest, worker, ...Object.values(assets).map(hash)]));

rmSync(output, { recursive: true, force: true });
mkdirSync(output, { recursive: true });
for (const [name, bytes] of Object.entries(assets)) write(name, bytes);
write('index.html', html);
write('limits.webmanifest', manifest);
write('sw.js', `const CACHE = 'fleet-public-limits-${revision}';\nconst SHELL = ${JSON.stringify(shell)};\n${worker}`);
console.log('public limits: dist/public-limits');
