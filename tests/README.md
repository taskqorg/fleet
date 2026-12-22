# tests

What a change must pass is [checks per change](../docs/designs/fleet-delivery-pipeline.md#checks-per-change): `scripts/check.sh` (`pnpm run check`), the same in CI and locally. A worker adds a test only when its task asks for one.

* `trial/slice.test.ts`: the smoke. `node tests/trial/run.ts` starts the real coordinator (`go/bin/fleet-coordinator`, build first) on a fresh database of the machine's test PostgreSQL (`harness.ts`) and checks over HTTP and SSE: browser and host credentials, a session and its execution, the host poll, receipts, an answer, events, the stream with resume, row-level visibility, a subscription fallback and concurrent writes. `trial/startup-settlement.test.ts` checks that health answers during slow startup work. The `go` job of CI runs it on every change.
* `harness.ts`: starts the coordinator on a fresh database with the PDS18 roles; `s3-fake.ts` is a fake object store.
* `fixtures/projects/`: the projects `hello-world` and `hello-world-alt` the coordinator under test serves. No deployment ships them: `harness.ts` (`testConfig`) and the Go tests (`testConfigDir`) add them to a fresh copy of `config/`.
* `ui/*.test.ts`: write retries, access fences, drafts, keys, links, live updates and the app shell build, with no browser and no coordinator; the `app` job runs them.
* `ui/app.check.ts` (with `seed.ts`): one browser smoke of the built app on the real coordinator. The app opens, keeps typed text and focus through a live update, starts from its service worker and takes a new release from the network. The required `go` job runs it.
* `ui/hscroll.ts`: the sideways scroll scan that `scripts/hscroll.ts` runs on the deployed site.
* `journeys/walk.ts`: read-only walk of journeys J1–J5 ([journeys](../docs/designs/fleet-ia-and-journeys.md#3-core-user-journeys-j1j5)) on the deployed app as `site-agents`. Prints a Markdown report and always exits 0; it stops before every write. `scripts/watch-landings.sh` runs it after a landing reaches hosts or the site; `node tests/journeys/walk.ts` runs it alone.
* [`performance/`](performance/README.md): synthetic interface fixtures and an isolated coordinator, PostgreSQL and Chromium workload driver for capacity measurements by hand. Not in CI.
* `trial/arms/`, `trial/measure.ts`: the stack trial's measurement tools ([stack trial](../docs/designs/fleet-stack-trial.md)). Not in CI.
