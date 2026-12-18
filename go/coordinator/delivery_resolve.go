package main

import "fleet/delivery"

// resolveDelivery: the change caller's execution delivers under the project's branch prefix. Slice S1 of
// the delivery-flow brief (2026-12-12) applies today's own-branch rule unchanged; every step that checks
// "my change" asks here, and only go/delivery builds the branch (go/delivery/ratchet_test.go).
func resolveDelivery(caller agentExecution, prefix string) delivery.Change {
	var key string
	if caller.Dispatch != nil {
		key = deref(caller.Dispatch.WorkspaceKey)
	}
	return resolveWorkspaceDelivery(prefix, caller.SessionID, key)
}

// resolveWorkspaceDelivery: the change of a session's workspace when only its start payload is at hand.
func resolveWorkspaceDelivery(prefix, session, workspaceKey string) delivery.Change {
	return delivery.Own(prefix, session, workspaceKey)
}
