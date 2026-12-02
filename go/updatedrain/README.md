# Native update drain

`Listen` serves the coordinator or executor's private Unix socket. `Begin` waits for the running service's fence and drain outcome. Hold the returned lease while switching releases and requesting the restart.

`Gate` fences new work as soon as the updater connects. Follow-up operations can enter until the service reaches quiescence. The service resumes admission when the connection closes or its lease expires. See [self-update](../../docs/designs/fleet-self-update.md#33-restarts).
