package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/unix"

	"fleet/contract"
)

type nativeSpawnError struct {
	reason string
	spawn  *contract.NativeSpawnEvidence
}

func (e *nativeSpawnError) Error() string { return e.reason }

// This receives the error directly from Spawn, before the worker handshake converts it to text.
func nativeSpawnEvidence(err error, generation *string) *contract.NativeSpawnEvidence {
	report := &contract.NativeSpawnEvidence{Stage: contract.NativeSpawnStageNativeProcessSpawn, Generation: generation}
	if err == nil {
		return report
	}
	if !errors.Is(err, unix.E2BIG) {
		return nil
	}
	errno := contract.NativeSpawnErrnoE2BIG
	report.Errno = &errno
	return report
}

// Native Linux exec size limits depend on the string sizes, pointer counts and current stack limit.
// Require a release-managed direct ELF entry. Other platforms, wrappers and unknown builds stay unknown.
// The digest contains only executable build identity, platform/boot generation and aggregate size information.
func nativeLaunchGeneration(cmd *exec.Cmd, harness string, release harnessRelease, executorVersion string) *string {
	if runtime.GOOS != "linux" || executorVersion == "dev" {
		return nil
	}
	asset, ok := release.assets[harness]
	if release.err != nil || !ok || cmd.Path != filepath.Join(release.root, asset.Executable(harness)) {
		return nil
	}
	exe, err := os.Open(cmd.Path)
	if err != nil {
		return nil
	}
	defer exe.Close()
	var magic [4]byte
	if _, err := exe.ReadAt(magic[:], 0); err != nil || string(magic[:]) != "\x7fELF" {
		return nil
	}
	var stack unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_STACK, &stack) != nil {
		return nil
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || len(boot) == 0 {
		return nil
	}
	env := cmd.Environ()
	argBytes, argMax := launchSizes(cmd.Args)
	envBytes, envMax := launchSizes(env)
	digest := sha256.New()
	fmt.Fprintln(digest, "native-linux-exec-v1", executorVersion, harness, asset.Digest(), runtime.GOARCH, os.Getpagesize(), stack.Cur, string(boot))
	fmt.Fprintln(digest, len(cmd.Path)+1, len(cmd.Args), argBytes, argMax, len(env), envBytes, envMax)
	out := fmt.Sprintf("%x", digest.Sum(nil))
	return &out
}

func launchSizes(values []string) (total, largest int) {
	for _, v := range values {
		size := len(v) + 1 // include the terminating NUL
		total += size
		largest = max(largest, size)
	}
	return total, largest
}
