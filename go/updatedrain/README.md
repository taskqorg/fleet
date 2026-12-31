# Native update drain

`Listen` serves the coordinator or executor's private Unix socket. `Begin` waits for the running service's fence and drain outcome. Hold the returned lease while switching releases and requesting the restart.

`Gate` fences new work as soon as the updater connects. Follow-up operations can enter until the service reaches quiescence. The service resumes admission when the connection closes or its lease expires. See [self-update](../../docs/designs/fleet-self-update.md#33-restarts).

The executor's activation socket permits in-place replacement after sealing. Its existing socket provides the restart and rollback lease. Both sockets share the admission fence. Each socket has its own readiness check: activation is ready while runs continue in their detached workers; restart and rollback wait until no run is left.

The [guarded trigger migration](../../docs/designs/fleet-self-update.md#32-one-run) has a separate one-shot startup approval over an abstract Linux Unix socket. It validates peer identity and carries an expiry only. The restart attempt owns the listener, which closes when the attempt finishes or the updater exits. The ordinary drain lease does not authorize migration SQL.
