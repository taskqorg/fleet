// Package delivery owns the identity of the change a Fleet task delivers: the one place that names a
// managed branch or reads a session back from one (docs/designs/fleet-delivery-pipeline.md). Slice S1 of
// the delivery-flow brief (2026-12-12) moves today's own-branch rule here unchanged; ratchet_test.go keeps
// the branch formulas out of every other package.
package delivery

import (
	"strings"

	"fleet/contract"
)

// Change is the change a step acts on. Its fields are unexported: only this package builds its branch.
type Change struct {
	prefix, session, workspaceKey string
}

// Own is the change a session publishes from its workspace: the branch prefix, the session and the
// workspace key ("" for the session's own workspace).
func Own(prefix, session, workspaceKey string) Change {
	return Change{prefix: prefix, session: session, workspaceKey: workspaceKey}
}

// Branch is the managed branch, <prefix>/<session>[-<workspace directory>]. An empty prefix gives
// /<session>[-<workspace directory>], the workspace a publishing pack names.
func (c Change) Branch() string {
	return c.prefix + "/" + contract.WorkspaceSession(c.session, c.workspaceKey)
}

// Is reports whether branch is exactly this change's managed branch.
func (c Change) Is(branch string) bool { return branch == c.Branch() }

// Session is the session that owns the change.
func (c Change) Session() string { return c.session }

// SessionOf reads the session back from a managed branch under prefix, dropping a keyed workspace's
// suffix. It answers false when branch is not one segment under prefix.
func SessionOf(prefix, branch string) (string, bool) {
	sid, ok := strings.CutPrefix(branch, prefix+"/")
	if !ok || sid == "" || strings.Contains(sid, "/") {
		return "", false
	}
	if i := strings.LastIndexByte(sid, '-'); i >= 0 && len(sid)-i == 65 {
		sid = sid[:i]
	}
	return sid, true
}
