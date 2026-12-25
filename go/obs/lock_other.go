//go:build !unix

package obs

import "os"

// LockSpool: only the unix programs keep span files.
func LockSpool(string) *os.File { return nil }
