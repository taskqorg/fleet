//go:build !linux

package main

import (
	"context"
	"errors"
	"os/exec"

	"fleet/phaseadmission"
)

var errHeavyCommandScope = errors.New("heavy command scope requires Linux")

func (c heavyCommandClient) start(context.Context, phaseadmission.Ticket, *exec.Cmd) error {
	return errHeavyCommandScope
}

func (c heavyCommandClient) clean(context.Context, phaseadmission.Ticket, string) (bool, error) {
	return false, errHeavyCommandScope
}

func runHeavyCommand([]string) error { return errHeavyCommandScope }
