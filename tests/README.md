# tests

What a change must pass is [checks per change](../docs/designs/fleet-delivery-pipeline.md#checks-per-change): `scripts/check.sh` (`pnpm run check`), the same in CI and locally. A worker adds a test only when its task asks for one.

* `trial/run.ts`: the smoke. `node tests/trial/run.ts` runs the real coordinator, executor and gateway (build them into `go/bin` first, and the app with `pnpm run app:bundle`) on a fresh database of the machine's test PostgreSQL (`harness.ts`). The harness and the forge are stubs (`trial/stub/`): the smoke itself plays each turn, and GitHub is a local bare repository. `trial/world.ts` starts and stops all of it, `trial/reads.ts` builds one request per read operation of the contracts, `trial/grant.ts` runs the gateway. The `go` job of CI runs it on every change. The steps run in this order, share their data, and wait only for events:
  * S1 start: health answers while coordinator work waits on a database lock during startup, a stop takes at most 10 s, and the coordinator starts again on the same database.
  * S4 main chain: Fleet starts a queued task by itself, the executor runs it, the run returns a file, the task is accepted, and the live stream reports it; then a pipeline's script step runs on the host.
  * S5 repeat: the same start, event batch, receipt and answer sent again, also at once, and a finished command handed out again, leave one run and one copy.
  * S7 publish: the first receipt is lost; there is one push, one pull request and one receipt, whose head is the remote head.
  * S2 read sweep: every read operation of the contracts is called on the data of the run, and none answers 500. A new operation needs no change here.
  * S3 separation: requests without credentials, another host, and a person without the project see and change nothing of it, in every read operation and on the stream; a PostgreSQL read grant refuses a write by a role that may write.
  * Subscription: a conversation whose subscription is paused goes on under another one, but never under one the project excludes.
  * S8 contention: more writers than connections wait on one lock while health and a host poll answer; health also answers while every write connection is taken; then all finish without a deadlock.
  * S9 page: Home and Tasks open in Chromium with data and without a page error.
  * S6 kill: coordinator and executor are killed during a run; the run ends once, a run that ended meanwhile is known, and the queued message starts.
* `harness.ts`: starts the coordinator on a fresh database with the PDS18 roles; `s3-fake.ts` is a fake object store.
* `fixtures/projects/`: the projects `hello-world` and `hello-world-alt` the coordinator under test serves. No deployment ships them: `harness.ts` (`testConfig`) and the Go tests (`testConfigDir`) add them to a fresh copy of `config/`.
* `ui/*.test.ts`: write retries, access fences, drafts, keys, links, live updates and the app shell build, with no browser and no coordinator; the `app` job runs them.
* `ui/app.check.ts` (with `seed.ts`): one browser smoke of the built app on the real coordinator. The app opens, keeps typed text and focus through a live update, starts from its service worker and takes a new release from the network. The required `go` job runs it.
* `browser/questions-native-return.mjs` and `ui/atlas-f4.ts` run only from two fixed manual scenarios in the [managed browser workflow](../docs/contracts/managed-browser.md#browser-runtime). They use synthetic data on disposable Linux CI and retain evidence for the exact candidate commit.
* `ui/hscroll.ts`: the sideways scroll scan that `scripts/hscroll.ts` runs on the deployed site.
* `journeys/walk.ts`: read-only walk of journeys J1–J5 ([journeys](../docs/designs/fleet-ia-and-journeys.md#3-core-user-journeys-j1j5)) on the deployed app as `site-agents`. Prints a Markdown report and always exits 0; it stops before every write. `scripts/watch-landings.sh` runs it after a landing reaches hosts or the site; `node tests/journeys/walk.ts` runs it alone.
* [`performance/`](performance/README.md): synthetic interface fixtures and an isolated coordinator, PostgreSQL and Chromium workload driver for capacity measurements by hand. Not in CI.
* `trial/rescue.ts`: the [full-host recovery drill](../docs/contracts/fleet-operations.md#emergency-delivery) on the smoke's world, run by hand. Not in CI.
* `trial/arms/`, `trial/measure.ts`: the stack trial's measurement tools ([stack trial](../docs/designs/fleet-stack-trial.md)). Not in CI.
* `admission/`: the PR-only Linux admission fixture for mixed PostgreSQL/Go and local Chromium contention, one available place, and the disabled negative control. It compiles coordinator and executor fixture overlays and runs them on a GitHub-hosted Ubuntu guest with loopback-only networking. The workflow retains the generated observations and cleanup results. See [heavy command admission](../docs/contracts/execution-and-dispatch.md#heavy-command-admission) for the deployed behavior and its separate activation requirements.
