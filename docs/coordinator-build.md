# Coordinator build and operation

The coordinator is one Go binary, `fleet-coordinator`, built from `go/coordinator`. It serves the HTTP API, the SSE stream and the built app, and stores everything in Postgres.

## Build

- `pnpm run go:build` writes `go/bin/fleet-coordinator`, `fleet-executor`, `fleet-gateway` and `fleet-update`. Generated Go types (`go/contract`) and `go/coordinator/schema.sql` are committed; after a change to `contracts/*.schema.json` run `cd go && go generate ./...` and commit the result (CI fails on drift).
- `pnpm run app:build` type-checks and bundles the app into `dist/app`, which the coordinator serves; `pnpm run build` runs both.
- `deploy/build-release.sh` builds the release tarball with all three binaries; [deploy/README.md](../deploy/README.md) owns release and install.

## Run

`pnpm start` runs `go/bin/fleet-coordinator`. It applies the embedded schema with the migration role, opens the store, loads the people file, starts its background loops and listens on `127.0.0.1:$PORT`. Open http://127.0.0.1:8787. Every browser request carries `Authorization: Bearer <FLEET_BROWSER_SECRET>` and `X-Fleet-Person: <email>` of a listed person; host requests carry only their own host secret (hosts register their secrets, [configuration.md](configuration.md) Hosts). The machine credential never reaches the browser.

| Variable | Default | Meaning |
|---|---|---|
| `FLEET_DATABASE_URL` | required | Postgres URL of the application role `fleet_app`. |
| `FLEET_DB_ACQUIRE_TIMEOUT_MS` | `5000` | Maximum checkout wait for either coordinator pool. A shorter caller deadline still applies. |
| `FLEET_DB_STATEMENT_TIMEOUT_MS` | `120000` | PostgreSQL statement timeout for coordinator pool sessions. |
| `FLEET_DB_IDLE_TX_TIMEOUT_MS` | `30000` | PostgreSQL idle-in-transaction timeout for coordinator pool sessions. |
| `FLEET_MIGRATION_DATABASE_URL` | `FLEET_DATABASE_URL` | Owner role that applies the schema on start. |
| `FLEET_PEOPLE_FILE` | required | `people.json`, outside Git; exactly one owner. Read once at start. |
| `FLEET_BROWSER_SECRET` | empty: every browser request is 401 | Browser bearer. |
| `FLEET_HOST_ID` | `owner-mac` | Default executor host. |
| `PORT` | `8787` | Loopback port (PDS18 uses 9470). |
| `FLEET_APP_DIR` | `dist/app` | Built app. |
| `FLEET_PROJECT_CONFIG_DIRECTORY` | `config` | Project settings. |
| `FLEET_PROFILES_DIRECTORY` | `config/agents` | Agent profiles. |
| `FLEET_LAB_DIRECTORY` | `config/lab` | Lab configuration. |
| `FLEET_LAB_MIN_EXAMPLES` | `2` | Lab statistics: below this many paired examples a comparison says "too few examples" and draws no interval; values under 2 are ignored. |
| `FLEET_DEFAULT_ACCOUNT_BINDING` | empty | Account binding used for Codex when a request names none. |
| `FLEET_DEFAULT_ARTIFACT_LOCATIONS` | `pds18` | Artifact locations when a project names none. |
| `FLEET_STORE_SECRETS` | `var/stores` | Artifact store credentials. |
| `FLEET_STORE_ENDPOINT_HOSTS` | empty | Store endpoint hosts (exact, or a `.suffix`) reached through the Access tunnel with the service token. |
| `FLEET_ARTIFACT_RETRY_WINDOW_MS` | `86400000` | Upper bound of the backoff between attempts of a failed artifact copy. |
| `FLEET_S3_IDLE_TIMEOUT_MS` | `60000` | Idle timeout of one store request. |
| `FLEET_SECRET_DIR` | empty | Connection key values, `connections/<connection>/<fingerprint>`, mode 0600. |
| `FLEET_GATEWAY_DIR` | empty | Where the gateway snapshot (`snapshot.json`, no key values) is published. |
| `FLEET_GATEWAY_URL` | empty | Gateway base URL. |
| `FLEET_CF_ACCESS_FILE` | `~/.config/fleet/cf-access-machine.env` | Cloudflare Access service token for machine calls. |
| `FLEET_CONNECTION_TICK_MS`, `FLEET_PIPELINE_TICK_MS`, `FLEET_TRIGGER_TICK_MS`, `FLEET_RECONCILE_MS`, `FLEET_STREAM_PING_MS` | 3000, 5000, 15000, 600000, 25000 | Loop periods; test seams. `FLEET_CONNECTION_TICK_MS=0` turns the connection loop off. `FLEET_PIPELINE_TICK_MS` is how often a waiting pipeline step (a job poll, an agent's uploads) and a running experiment look again on the work kit; `0` leaves them to their wakes. |
| `FLEET_CLICKHOUSE_URL` | `http://127.0.0.1:9480` when the env file below exists, else empty | ClickHouse HTTP interface of the span store ([telemetry](designs/fleet-telemetry.md)); `off` turns telemetry off. Without a store, spans are dropped and `telemetry_summary` answers `enabled: false`. |
| `FLEET_CLICKHOUSE_ENV` | `~/.config/fleet/clickhouse.env` | The ClickHouse Quadlet's env file; the coordinator reads `CLICKHOUSE_DB`, `CLICKHOUSE_USER`, `CLICKHOUSE_PASSWORD` from it. |

## HTTP and storage

The application pools use the defaults when a timeout is unset or invalid. Schema migrations use their own connection.

Routes are registered in `go/coordinator/registry.go` (the one router) from the domain files; `main.go` holds the credential check. `GET /api/health` is public and shows `commit`, `built` and `database`. Once started, it probes PostgreSQL independently of the transaction pools and reports `database: unreachable` with HTTP 503 when the probe fails. Its diagnostic `writes` object reports `waiters` queued for GLOBAL in this process across local admission and the advisory-lock wait queue, `oldestWaitMs` (zero when both queues are empty) and `poolInUse` write connections checked out. The updater uses `database` for health. `GET /api/stream` is the SSE change stream. A request runs in one transaction: a read snapshot for GET, a write otherwise, scoped to the person's projects by row-level security (a write outside scope answers 403).

The schema is `go/coordinator/schema.sql` (embedded in the binary); [fleet-data-foundation.md](designs/fleet-data-foundation.md) is its specification.

## Tests

`scripts/check.sh` runs every check of a change ([checks per change](designs/fleet-delivery-pipeline.md#checks-per-change)). The smoke `node tests/trial/run.ts` builds nothing; build the coordinator, the executor and the gateway into `go/bin` and the app (`pnpm run app:bundle`) first, then it runs them on a fresh local Postgres database ([tests](../tests/README.md)). Go unit tests: `cd go && go test ./...`.

### Migration checks

The [timestamped migrations](../go/coordinator/migrations/README.md) run as multi-statement SQL inside transactions. `TestMigrationLint` parses each file without a database. Leave transaction control to the runner. Keep concurrent index operations, `VACUUM` and opaque `DO` blocks out of startup SQL. Every `UPDATE` and `DELETE` needs its own `WHERE` clause, including in a writable CTE. Explain an intentional whole-table change beside its explicit predicate. Use `DELETE` with an explicit predicate in place of `TRUNCATE`. Released exceptions are recorded per statement.

`TestMigrationScale` upgrades a disposable Postgres database from the numbered schema. It seeds 20,000 linked rows each in task, session, execution and event, plus 1,000 activity rows with a mix of direct and session-derived task links. The 30-second gate covers the timestamped upgrade and current schema installation through the startup runner. Database setup and seeding happen before the timer. Production lock contention, table sizes and data distributions require separate evidence.

## Deployment

[deploy/README.md](../deploy/README.md) owns units, environment files and Caddy. The Access origin guard (`fleet-gateway guard`, port 9471) validates Access and adds the browser bearer; the coordinator does not duplicate it and trusts no identity header without that bearer.
