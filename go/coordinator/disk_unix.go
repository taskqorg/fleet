//go:build !windows

package main

import "golang.org/x/sys/unix"

// diskFree: the bytes this process may still write on the volume of dir, and its size.
func diskFree(dir string) (free, total float64, err error) {
	var st unix.Statfs_t
	err = unix.Statfs(dir, &st)
	return float64(st.Bavail) * float64(st.Bsize), float64(st.Blocks) * float64(st.Bsize), err
}
