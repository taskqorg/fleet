package main

import (
	"context"
	"time"
)

// The VM re-pin and its repin-blocked check are retired (T-FLT-1207). A Problem it opened before the upgrade has no
// observer left; syncing the source with no current Problems closes it. ponytail: delete this file once no
// deployment can still hold such a Problem.
func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "design-vm-problems-retired", time.Hour, func(ctx context.Context) error {
			return a.store.Write(ctx, nil, []string{"problems:design-repin-blocked"}, func(q *Request) error {
				return problemsSync(q, "design-repin-blocked", nil)
			})
		})
	})
}
