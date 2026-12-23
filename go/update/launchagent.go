package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const executorAgent = "com.ufobe.fleet-executor"

// syncExecutorAgent brings the installed LaunchAgent up to the current healthy release's one. Installing a release
// does not: the executor replaces itself in place or is kickstarted, and both keep the job launchd loaded. Only a
// bootout and bootstrap read the file again, so they run under the restart lease, which the executor refuses while any
// run is active; a later tick tries again. A job that is not loaded only gets the file.
func syncExecutorAgent(p *part, home string, launchctl func(args ...string) error, wait time.Duration) error {
	if _, err := p.r.Stat("current/healthy"); err != nil {
		return nil
	}
	want, err := p.r.ReadFile("current/deploy/hosts/macos/fleet-executor.plist")
	if err != nil {
		return nil // a release without the file
	}
	want = []byte(strings.ReplaceAll(string(want), "FLEET_HOME", home))
	file := filepath.Join(home, "Library", "LaunchAgents", executorAgent+".plist")
	have, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) || err == nil && bytes.Equal(have, want) {
		return nil
	}
	if err != nil {
		return err
	}
	release, err := p.beginDrain(false)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
	}
	domain := "gui/" + strconv.Itoa(os.Getuid())
	install := func(content []byte) error {
		if err := os.WriteFile(file+".new", content, 0o644); err != nil {
			return err
		}
		return os.Rename(file+".new", file)
	}
	if launchctl("print", domain+"/"+executorAgent) != nil {
		return install(want)
	}
	// bootstrap fails while launchd still removes the old job.
	bootstrap := func() (err error) {
		for end := time.Now().Add(wait); ; time.Sleep(wait / 30) {
			if err = launchctl("bootstrap", domain, file); err == nil || time.Now().After(end) {
				return err
			}
		}
	}
	if err := launchctl("bootout", domain+"/"+executorAgent); err != nil {
		return err
	}
	if err = install(want); err == nil {
		err = bootstrap()
	}
	if err != nil { // the executor must not stay down: put the old job back, and try again later
		return errors.Join(err, install(have), bootstrap())
	}
	log.Print("executor: reloaded the LaunchAgent from the current release")
	return nil
}
