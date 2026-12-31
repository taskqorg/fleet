package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func openQuestionsZoomCredential() (*os.File, error) {
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if filepath.Clean(dir) != dir || !strings.HasPrefix(dir, "/run/credentials/") {
		return nil, errors.New("protected service credential unavailable")
	}
	name := filepath.Join(dir, "questions-zoom-signing-seed")
	fd, err := unix.Open(name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil || fs.Flags&unix.ST_RDONLY == 0 {
		_ = unix.Close(fd)
		return nil, errors.New("protected service credential is not on a read-only mount")
	}
	return os.NewFile(uintptr(fd), name), nil
}
