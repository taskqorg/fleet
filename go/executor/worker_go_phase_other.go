//go:build !linux

package main

import (
	"errors"
	"os"
	"syscall"
	"time"

	"fleet/phaseadmission"
)

func workSliceReading() (capacitySnapshot, error) {
	return capacitySnapshot{}, errors.New("no Fleet work slice on this system")
}

func (e *executor) heavyCommandSample(map[phaseadmission.Ticket]string) (phaseadmission.Sample, error) {
	return phaseadmission.Sample{}, errors.New("heavy command admission requires Linux work group measurements")
}

// runGoPhase: the Go tool lock is prepared on Linux only; elsewhere the tool is exec'd.
func runGoPhase(args []string, _ int, _ uint64, _ string, _ func() (capacitySnapshot, error), _ time.Duration) error {
	return syscall.Exec(args[0], args, os.Environ())
}
