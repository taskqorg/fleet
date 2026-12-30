//go:build !linux

package main

import (
	"context"
	"errors"
	"os/exec"

	"fleet/executor/supervise"
	"fleet/phaseadmission"
)

var errHeavyCommandScope = errors.New("heavy command scope requires Linux")

func (c heavyCommandClient) start(context.Context, phaseadmission.Ticket, *exec.Cmd) (*supervise.Proc, error) {
	return nil, errHeavyCommandScope
}

func (c heavyCommandClient) scopeCommand(context.Context, phaseadmission.Ticket, *exec.Cmd) (string, error) {
	return "", errHeavyCommandScope
}

func insideHeavyCommand() bool { return false }

func (c heavyCommandClient) clean(context.Context, phaseadmission.Ticket, string) (bool, error) {
	return false, errHeavyCommandScope
}

func runHeavyCommand([]string) error { return errHeavyCommandScope }
