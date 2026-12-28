package main

// The gateway's update without a cut call (docs/designs/fleet-self-update.md §3.3): a second unit takes the same socket
// and serves new calls while the primary finishes its accepted ones and restarts on the new release.

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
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

// restart moves the gateway to releases/current. A release without the next unit (a rollback past this design) is
// restarted in place. A candidate that does not become ready leaves the running gateway untouched.
func (g gatewayHandoff) restart() error {
	root, err := os.OpenRoot(g.home) // fleet owns this tree: no symlink leads root out of it
	if err != nil {
		return err
	}
	defer root.Close()
	const shipped = "releases/current/deploy/infrastructure/"
	next, err := root.ReadFile(shipped + gatewayNextUnit)
	if errors.Is(err, fs.ErrNotExist) {
		g.run("stop", "--no-block", gatewayNextUnit) // fails when the unit was never installed
		_, err = g.run("restart", gatewayUnit)
		return err
	}
	if err != nil {
		return err
	}
	dropIn, err := root.ReadFile(shipped + "fleet-gateway-handoff.conf")
	if err != nil {
		return err
	}
	const units = ".config/systemd/user/"
	for name, body := range map[string][]byte{gatewayNextUnit: next, gatewayUnit + ".d/50-handoff.conf": dropIn} {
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
	// Waits for an earlier handoff's restart that is still draining: the next unit is then the only one serving.
	if _, err := g.run("start", gatewayUnit); err != nil {
		log.Print("gateway: ", err) // a broken primary is what the restart below repairs
	}
	if _, err := g.run("restart", gatewayNextUnit); err != nil {
		g.run("stop", "--no-block", gatewayNextUnit)
		return fmt.Errorf("the candidate did not become ready, the running gateway stays: %w", err)
	}
	// Not waited for: the old process drains for as long as its accepted calls run, and the next unit serves meanwhile.
	_, err = g.run("restart", "--no-block", gatewayUnit)
	return err
}

// retireNext stops the next unit once the primary serves again with no job pending; its accepted calls finish first.
func (g gatewayHandoff) retireNext() error {
	state := func(unit string) (active, job string, err error) {
		out, err := g.run("show", "--property=ActiveState", "--property=Job", unit)
		for line := range strings.Lines(out) {
			key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch key {
			case "ActiveState":
				active = value
			case "Job":
				job = value
			}
		}
		return active, job, err
	}
	next, _, err := state(gatewayNextUnit)
	if err != nil || next != "active" {
		return err
	}
	primary, job, err := state(gatewayUnit)
	if err != nil || primary != "active" || job != "" && job != "0" {
		return err
	}
	_, err = g.run("stop", "--no-block", gatewayNextUnit)
	return err
}
