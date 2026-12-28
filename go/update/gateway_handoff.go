package main

// The gateway's update without a cut call (docs/designs/fleet-self-update.md §3.3): a second unit takes the same socket
// and serves new calls while the primary finishes its accepted ones and restarts on the new release.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"fleet/obs"
)

const (
	gatewayUnit     = "fleet-gateway.service"
	gatewayNextUnit = "fleet-gateway-next.service"
)

type gatewayHandoff struct {
	home      string   // the fleet user's home: holds releases/current and .config/systemd/user
	systemctl []string // the command that reaches that user's manager
}

func pds18Gateway() gatewayHandoff {
	return gatewayHandoff{home: "/home/fleet", systemctl: []string{"systemctl", "--user", "-M", "fleet@"}}
}

func (g gatewayHandoff) run(args ...string) (string, error) {
	argv := append(append([]string{}, g.systemctl[1:]...), args...)
	out, err := obs.Command(g.systemctl[0], argv...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("systemctl %s: %v %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

type unitState struct {
	active  string
	pending bool // systemd has a job queued or running for the unit
	current bool // its process runs releases/current
}

func (g gatewayHandoff) state(unit string, current os.FileInfo) (unitState, error) {
	out, err := g.run("show", "--property=ActiveState", "--property=Job", "--property=MainPID", unit)
	var s unitState
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "ActiveState":
			s.active = value
		case "Job":
			s.pending = value != "" && value != "0"
		case "MainPID":
			if running, err := os.Stat("/proc/" + value + "/exe"); err == nil {
				s.current = os.SameFile(current, running)
			}
		}
	}
	return s, err
}

// reconcile moves the gateway to releases/current once that release is healthy. Each updater run takes the next step and
// waits for no accepted call, so a retry or a rollback of the coordinator is never held by the gateway. A candidate that
// does not become ready leaves the running gateway untouched.
func (g gatewayHandoff) reconcile() error {
	root, err := os.OpenRoot(g.home) // fleet owns this tree: no symlink leads root out of it
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := root.Stat("releases/current/healthy"); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	current, err := root.Stat("releases/current/fleet-gateway")
	if err != nil {
		return err
	}
	primary, err := g.state(gatewayUnit, current)
	if err != nil || primary.pending { // still draining or starting: a later run goes on
		return err
	}
	next, err := g.state(gatewayNextUnit, current)
	if err != nil {
		return err
	}
	serving := primary.active == "active"
	switch {
	case next.active == "activating" || next.active == "deactivating":
		return nil
	case next.active == "active" && serving && (primary.current || !next.current):
		// The handoff is over, or the next unit is left from an earlier release.
		_, err := g.run("stop", "--no-block", gatewayNextUnit)
		return err
	case serving && primary.current:
		return nil
	}
	const shipped = "releases/current/deploy/infrastructure/"
	unit, err := root.ReadFile(shipped + gatewayNextUnit)
	if errors.Is(err, fs.ErrNotExist) { // a release from before the handoff: restarted in place
		_, err = g.run("restart", "--no-block", gatewayUnit)
		return err
	}
	if err != nil {
		return err
	}
	if next.active != "active" {
		dropIn, err := root.ReadFile(shipped + "fleet-gateway-handoff.conf")
		if err != nil {
			return err
		}
		const units = ".config/systemd/user/"
		for name, body := range map[string][]byte{gatewayNextUnit: unit, gatewayUnit + ".d/50-handoff.conf": dropIn} {
			file := units + name
			if err := root.MkdirAll(path.Dir(file), 0o755); err != nil {
				return err
			}
			if err := root.WriteFile(file+".tmp", body, 0o644); err != nil {
				return err
			}
			if err := root.Rename(file+".tmp", file); err != nil {
				return err
			}
		}
		if _, err := g.run("daemon-reload"); err != nil {
			return err
		}
		// Waits until the candidate is ready, at most the unit's TimeoutStartSec.
		if _, err := g.run("start", gatewayNextUnit); err != nil {
			g.run("stop", "--no-block", gatewayNextUnit)
			return fmt.Errorf("the candidate did not become ready, the running gateway stays: %w", err)
		}
	}
	// Not waited for: the old process drains for as long as its accepted calls run, and the next unit serves meanwhile.
	_, err = g.run("restart", "--no-block", gatewayUnit)
	return err
}
