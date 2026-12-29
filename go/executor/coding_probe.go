package main

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"time"

	"fleet/executor/supervise"
)

// boundedOutput runs an external readiness/forge call in its own group for at most wait; what it leaves in its group
// is killed when it exits.
func boundedOutput(c *exec.Cmd, wait time.Duration) ([]byte, error) {
	return boundedOutputContext(context.Background(), c, wait)
}

func boundedOutputContext(ctx context.Context, c *exec.Cmd, wait time.Duration) ([]byte, error) {
	var out bytes.Buffer
	c.Stdout = &out
	err := boundedRunContext(ctx, c, wait)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	return out.Bytes(), err
}

func boundedRunContext(ctx context.Context, c *exec.Cmd, wait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := supervise.Spawn(supervise.Spec{Cmd: c, Deadline: wait, KillLeftovers: true})
	if err != nil {
		return err
	}
	select {
	case <-p.Done():
	case <-ctx.Done():
		p.End(ctx.Err())
	}
	err = p.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if p.TimedOut() {
		return context.DeadlineExceeded
	}
	return err
}
