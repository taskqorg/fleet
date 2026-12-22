package main

import (
	"context"
	"time"
)

// The VM renderer's pin-drift and repin-blocked checks are retired (T-FLT-1207). A Problem they opened before the
// upgrade has no observer left; syncing each source with no current Problems closes it. ponytail: delete this file
// once no deployment can still hold such a Problem.
func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "design-vm-problems-retired", time.Hour, func(ctx context.Context) error {
			for _, source := range []string{"design-pin-drift", "design-repin-blocked"} {
				if err := a.store.Write(ctx, nil, []string{"problems:" + source}, func(q *Request) error {
					return problemsSync(q, source, nil)
				}); err != nil {
					return err
				}
			}
			return nil
		})
	})
}
