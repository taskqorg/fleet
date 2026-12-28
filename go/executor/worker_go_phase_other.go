//go:build !linux

package main

import (
	"errors"
	"os"
	"syscall"
	"time"
)

func workSliceReading() (capacitySnapshot, error) {
	return capacitySnapshot{}, errors.New("no Fleet work slice on this system")
}

// runGoPhase: the Go tool lock is prepared on Linux only; elsewhere the tool is exec'd.
func runGoPhase(args []string, _ int, _ uint64, _ string, _ func() (capacitySnapshot, error), _ time.Duration) error {
	return syscall.Exec(args[0], args, os.Environ())
}
