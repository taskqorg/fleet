package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The project cache is a writable root of the sandbox: a link in its place would let a run write to the link's target.
func TestGoCacheRefusesSymlink(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	noErr(t, err)
	profile, err := goCacheLaunchProfile(newCmd("/bin/echo", dir), dir, "fixture-project", M{}, nil)
	noErr(t, err)
	cache := jStrings(profile["writableRoots"])[0]
	noErr(t, os.RemoveAll(cache))
	noErr(t, os.Symlink(t.TempDir(), cache))
	if _, err := goCacheLaunchProfile(newCmd("/bin/echo", dir), dir, "fixture-project", M{}, nil); err == nil {
		t.Fatal("accepted a cache symlink as a writable root")
	}
}
