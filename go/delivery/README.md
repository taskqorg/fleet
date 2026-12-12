# Delivery identity

`Change` is the change a Fleet task delivers. Only this package builds a managed branch (`Own(prefix, session, workspaceKey).Branch()`: `<prefix>/<session>[-<workspace directory>]`) or reads the session back from one (`SessionOf`). The Fleet service resolves a caller's change through `resolveDelivery` in [coordinator/delivery_resolve.go](../coordinator/delivery_resolve.go); call sites compare with `Change.Is` instead of building a branch name.

The package applies today's own-branch rule unchanged (slice S1 of the delivery-flow design, owner decision 2026-12-12). [ratchet_test.go](ratchet_test.go) lists every remaining branch formula outside this package (`publicationExecutionBranch`, `WorkspaceSession`, `SessionBranch`, `appBranchExecution`, `branchSession` and `prefix + "/"`) and fails on a new use or a stale entry; later slices remove entries until each formula has one owner here.

## Verification

`go test ./delivery` (the ratchet) and `go test ./coordinator -run 'TestResolveDelivery|TestReportedDeliveryBranchResolves|TestAppPublicationSourceMustOwnBranch'`.
