# Fleet watch

`fleet-watch` reads the existing [machine PM change feed](../../docs/designs/fleet-project-access.md#machine-service-access) for callers such as Hermes/Tight. Build the standalone executable from `go/` with the repository's Go version:

```sh
CGO_ENABLED=0 go build -mod=readonly -trimpath -o bin/fleet-watch ./watch
```

The caller supplies `CF_ACCESS_CLIENT_ID` and `CF_ACCESS_CLIENT_SECRET` through its machine secret store. The command defaults to `https://fleet.ufobe.com`. `--origin` selects another trusted Fleet HTTPS origin and sends the supplied credentials only to that origin. The command makes one `POST /api/ops/changes_since` request and returns one JSON page on stdout. A refusal, transport error or invalid page exits nonzero with a diagnostic on stderr.

1. Run `fleet-watch` without a cursor to read the current head. If starting from a snapshot, read the head before gathering the snapshot so subsequent polls catch concurrent changes.
2. Run `fleet-watch --cursor <saved-cursor>` for subsequent reads. Use Fleet's returned cursor as an opaque integer, preserving all digits. Process `changes` before persisting `cursor` for the same identity and origin. Retry from the saved cursor after a failure. A successful empty page needs no PM turn.
3. When a page fills, poll again from its acknowledged cursor. `--limit` controls the page size and defaults to the API's default when omitted. When `held` is true, poll again on the caller's normal schedule even if the page is empty.
4. When `resync` is true, reread the current tasks, conversations, results and questions that the PM follows before saving the replacement cursor. An empty resync page signals a gap in the feed.

The binary uses Go's standard library at runtime and delegates scope to Fleet. It starts no model turn and writes no Fleet work or cursor state.
