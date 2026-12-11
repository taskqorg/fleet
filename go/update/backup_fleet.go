package main

import (
	_ "embed"
	"fmt"
	"log"
	"os"
	"syscall"
)

//go:embed fleet-backup.sh
var fleetBackupBody string

var fleetBackupScript = "#!/bin/bash\n" + backupReceiptScript + fleetBackupBody

// Refresh the script for the existing fleet user unit without changing its timer.
func installFleetBackup(homePath string) error {
	home, err := os.OpenRoot(homePath)
	if err != nil {
		return err
	}
	defer home.Close()
	runtime, err := home.OpenRoot("runtime")
	if err != nil {
		return err
	}
	defer runtime.Close()
	info, err := runtime.Stat(".")
	if err != nil {
		return err
	}
	if info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("fleet backup runtime directory must be root-owned and protected")
	}
	const script = "fleet-backup.sh"
	info, err = runtime.Lstat(script)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("installed fleet backup script must be a regular file")
	}
	installed, err := runtime.ReadFile(script)
	if err != nil {
		return err
	}
	if string(installed) == fleetBackupScript && info.Mode().Perm() == 0o755 {
		return nil
	}
	temp := fmt.Sprintf(".%s.%d", script, os.Getpid())
	file, err := runtime.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	defer runtime.Remove(temp)
	_, err = file.WriteString(fleetBackupScript)
	if err == nil {
		err = file.Chmod(0o755)
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := runtime.Rename(temp, script); err != nil {
		return err
	}
	log.Printf("fleet-backup script installed by updater %s", version)
	return nil
}
