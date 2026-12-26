package main

import (
	"context"
	"net/http"

	"fleet/contract"
)

func (a *App) updateIdle(ctx context.Context) (string, error) {
	var blocker string
	err := a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().DispRunningByHost(q.ctx())
		if len(rows) > 0 {
			blocker = "occupied host slots"
		}
		return err
	})
	return blocker, err
}

func (a *App) trackUpdateRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Shutdown already wakes these held connections. They must not keep
		// the service busy forever or prevent host receipts during the drain.
		if r.URL.Path == "/api/stream" ||
			(r.URL.Path == contract.RoutePoll.Path && parsePollWait(r) > 0) {
			next.ServeHTTP(w, r)
			return
		}
		if !a.updateDrain.Enter(false) {
			w.Header().Set("Retry-After", "1")
			writeError(w, fail(http.StatusServiceUnavailable, "Coordinator is draining for an update"))
			return
		}
		defer a.updateDrain.Leave()
		next.ServeHTTP(w, r)
	})
}
