# UI build and design-check scripts

## Overview

These Node ESM scripts derive token CSS, build the static design book, and report design-rule warnings.

## Interface

- `tokens.mjs` exports `tokens`, `tokensCss`, `PAIRS`, `UI_PAIRS`, and `contrastProblems`.
- `solid-esbuild.mjs` exports `solidEsbuildPlugin` to compile Solid 2 JSX/TSX modules via `@solidjs/compiler`.
- `build-book.mjs` bundles the book entries with esbuild + `solidEsbuildPlugin` and writes the generated book pages.
- `check-design.mjs` scans UI/app source, bundles the public UI entry, and prints the warning report used by `pnpm run check:design`.

- `scenes.ts` discovers and validates scene manifests with Node's standard library.
- `build-scene.mjs` writes one scene, its recipe and the [managed capture script](../book/README.md#capture). A build under `FLEET_SCENE_DIR` passes the bundle to the managed browser without binding a port. `scene-build.mjs` builds the scene and hashes its actual inputs.
- `design-sources.mjs` enforces hard source rules in both the local design report and the app candidate check.

## Invariants

- `tokensCss` derives CSS custom properties from `../tokens.json`; `contrastProblems` checks the declared pairs: text at 4.5:1, UI parts at 3:1 (UR-42).
- `check-design.mjs` is a warning report: its script text labels the design-check result separately from command execution failures. On Linux, `operator-app-postgres.mjs` keeps a working PostgreSQL PATH or puts one complete installation first for the local operator app check child. A stopped test cluster needs server tools that match its saved major version. With only working client tools, the harness reuses a ready shared cluster through its test socket and reports a stopped cluster before trying to start it. Missing tools and incompatible server-tool pairs remain visible in the report. Managed browser checks keep their existing path.

## Side Effects

- `build-book.mjs` writes generated book files. `check-design.mjs` creates or updates `design-report/report.txt`.

## Verification

- Run: `pnpm run book`
- Run: `pnpm run check:design`
