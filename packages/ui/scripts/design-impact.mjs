import { sceneDirectory } from './scenes.ts';

// The rendered app is an explicit, reviewed allowlist of path prefixes. Everything outside it is nonvisual by rule,
// unless the app imports it (`appImports`, a static import walk of the PR head). Edit this list only with
// docs/designs/fleet-delivery-pipeline.md (Design approval).
const renderedPrefixes = /^(?:app\/|packages\/(?:ui|view-url)\/|docs\/design-system\/|contracts\/vocabulary\.json$|tsconfig\.json$|pnpm-lock\.yaml$|package\.json$)/;
// Root config, decided in T-FLT-1136. The root `tsconfig.json` needs review: esbuild discovers it when it bundles
// `packages/view-url/`, so it can change compilation and therefore the UI. `.gitattributes` is nonvisual: merge and diff
// attributes never reach a built file, and the verifier blocks any candidate whose attributes can change the bytes
// `git archive` exports (export, text and eol conversion, ident, filter, encoding; deploy/design-verifier/git.mjs).
const browserAssetServing = new Set(['go/coordinator/artifact_routes.go', 'go/update/ui.go']);
// Prose inside a prefix that no build or page reads.
// An exact policy line still overrides this: prose paths reach the protected policy lookup, where no line means nonvisual.
const prose = /^(?:app|packages\/(?:ui|view-url))\/(?:.*\/)?README\.md$/;
export const proseApp = path => prose.test(path);
export const renderedApp = path => renderedPrefixes.test(path) && !prose.test(path) || browserAssetServing.has(path);

export function designImpact(paths, scenes, imported = new Set()) {
  const unknown = new Set();
  const affected = new Set();
  const owners = new Map(scenes.map(scene => [scene.dir, scene]));
  const designSpecs = new Set(scenes.map(scene => scene.spec));
  const shared = /^(?:packages\/ui\/(?:src\/|scripts\/|book\/(?!scenes\/)|tokens\.json$|icons\.json$)|packages\/view-url\/|pnpm-lock\.yaml$|package\.json$|contracts\/vocabulary\.json$|docs\/design-system\/(?:owner-rules\.md$|principles\.md$|controls\/|patterns\/))/;
  for (const path of paths) {
    if (!renderedApp(path) && !proseApp(path) && !imported.has(path)) continue;
    if (proseApp(path)) unknown.add(path); // policy lookup only: prose never widens the scene scope
    else if (path.startsWith(sceneDirectory + '/')) {
      const dir = path.split('/').slice(0, sceneDirectory.split('/').length + 3).join('/');
      if (owners.has(dir)) affected.add(owners.get(dir));
      else unknown.add(path); // removed or unmapped scenes need an explicit decision
    } else if (designSpecs.has(path)) {
      for (const scene of scenes) if (scene.spec === path) affected.add(scene);
    } else if (shared.test(path)) {
      for (const scene of scenes) affected.add(scene);
      // Shared sources also affect production and as-yet unmapped scenes.
      unknown.add(path);
    } else unknown.add(path);
  }
  return { affected: scenes.filter(scene => affected.has(scene)), unknown: [...unknown].sort() };
}
