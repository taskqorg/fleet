package main

import "golang.org/x/sys/unix"

func installCheckout(source, target string) error {
	return unix.RenamexNp(source, target, unix.RENAME_EXCL)
}
