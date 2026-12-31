package main

import (
	"os"
	"syscall"
	"time"
)

func triggerDropArchiveChangeTime(info os.FileInfo) time.Time {
	stamp := info.Sys().(*syscall.Stat_t).Ctimespec
	return time.Unix(stamp.Sec, stamp.Nsec).UTC()
}
