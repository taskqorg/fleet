package main

import (
	"os"
	"syscall"
	"time"
)

func triggerDropArchiveChangeTime(info os.FileInfo) time.Time {
	stamp := info.Sys().(*syscall.Stat_t).Ctim
	return time.Unix(int64(stamp.Sec), int64(stamp.Nsec)).UTC()
}
