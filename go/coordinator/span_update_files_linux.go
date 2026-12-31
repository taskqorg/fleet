package main

import (
	"io"
	"os"
	"strings"

	"fleet/obs"

	"golang.org/x/sys/unix"
)

// A batch is published by rename. Pin each protected path component, read one regular file and
// confirm that its name still resolves to the same file with the same metadata.
func readUpdaterBatch(root, relative, name string, owner uint32) (data []byte, untrusted bool) {
	if !updaterBatchName.MatchString(name) {
		return nil, false
	}
	dir, err := os.Open(root)
	if err != nil {
		return nil, false
	}
	defer func() { dir.Close() }()
	components := strings.Split(relative, "/")
	for i := 0; ; i++ {
		var st unix.Stat_t
		if unix.Fstat(int(dir.Fd()), &st) != nil {
			return nil, false
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Uid != owner || st.Mode&0o022 != 0 {
			return nil, true
		}
		if i == len(components) {
			break
		}
		fd, err := unix.Openat(int(dir.Fd()), components[i], unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, false
		}
		dir.Close()
		dir = os.NewFile(uintptr(fd), components[i])
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err == unix.ELOOP
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var before, after unix.Stat_t
	if unix.Fstat(fd, &before) != nil {
		return nil, false
	}
	if before.Uid != owner || before.Mode&unix.S_IFMT != unix.S_IFREG ||
		before.Mode&0o022 != 0 || before.Nlink != 1 || before.Size > obs.SpoolBytes {
		return nil, true
	}
	data, err = io.ReadAll(io.LimitReader(f, before.Size+1))
	if err != nil || int64(len(data)) != before.Size ||
		unix.Fstatat(int(dir.Fd()), name, &after, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return nil, false
	}
	if after.Dev != before.Dev || after.Ino != before.Ino || after.Ctim != before.Ctim || after.Mtim != before.Mtim ||
		after.Size != before.Size || after.Mode != before.Mode || after.Uid != before.Uid || after.Nlink != before.Nlink {
		return nil, true
	}
	return data, false
}
