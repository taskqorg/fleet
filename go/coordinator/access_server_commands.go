// Server grants (docs/designs/fleet-project-access.md#server-commands): a project's agents read the state, logs and
// timers of named services on an access server. The gateway runs the commands with a login of their own (user fleetcmd,
// one key per server), never with the provisioner's root key. A person installs fleet-commands.py on the server once.
// Here: the grant's scope and recipe, and the check that the server answers and knows the services.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"fleet/contract"
)

const (
	serverCommandsUser     = "fleetcmd"
	serverCommandsProvider = "project-server"
)

// serverServiceName: SERVICE in fleet-commands.py.
var serverServiceName = regexp.MustCompile(`^([a-z_][a-z0-9_-]{0,31}/)?[A-Za-z0-9][A-Za-z0-9@_.-]{0,127}$`)

// serverCommandsKey: the command login's key of one server, under <FLEET_SECRET_DIR>/access. Its grants share it: the
// gateway checks each grant's services.
func serverCommandsKey(server string) string { return "server-commands/" + server }

// serverChangeTools: the commands a write grant adds. A bot's run (botRefusedTools), a read-only run, a review and a
// pipeline step are refused them.
var serverChangeTools = []string{"server_restart", "server_release"}

func serverChange(tool string) bool { return slices.Contains(serverChangeTools, tool) }

// runChangesNothing: a read-only run, a pipeline step (it can be a review and its token does not say so), or a review by its role or its profile: a review can start without a role.
func runChangesNothing(run mintRun, projectReviewer string) bool {
	return run.ReadOnly || run.Step || run.PipelineRunID != nil || run.SessionRole == "reviewer" || standardReviewChoice(run.SessionProfile) != "" ||
		run.SessionProfile != "" && run.SessionProfile == projectReviewer
}

// serverInstructions: which server and services a server connection serves, so that an agent with several of them can
// tell them apart. changes: the run is offered the change commands.
func serverInstructions(q *Request, connection string, base json.RawMessage, changes bool) (json.RawMessage, error) {
	g, err := accessGrantServing(q, connection)
	if err != nil || g == nil {
		return base, err
	}
	var text string
	if err := json.Unmarshal(base, &text); err != nil {
		return nil, err
	}
	what := "read"
	if g.Level == "write" && changes {
		what = "read, restart and release"
	}
	return jsonBytes(fmt.Sprintf("Server %s of project %s. This connection's grant: %s %s. If you hold other connections to this server and project, each of them reads the services of all. %s",
		g.ServerID, g.ProjectID, what, strings.Join(g.Scope.Services, ", "), text)), nil
}

func serverWholeHost(s contract.AccessScope) bool { return slices.Equal(s.Services, []string{"*"}) }

func serverScopeCheck(s *contract.AccessScope) error {
	if len(s.Services) == 0 || len(s.Services) > 100 || s.Database != nil || len(s.Tables)+len(s.Paths)+len(s.Exclude) > 0 || accessPGOnly(s) {
		return fail(400, `A server scope names 1 to 100 services, or ["*"] for the whole host`)
	}
	if serverWholeHost(*s) {
		return nil
	}
	seen := map[string]bool{}
	for _, name := range s.Services {
		if !serverServiceName.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, ".service") || seen[name] {
			return fail(400, "Bad or repeated service "+name+": expected caddy for a system unit or cyprusbz/cyprusbz-web for a unit of the user cyprusbz")
		}
		seen[name] = true
	}
	return nil
}

// serverRecipe: what a server grant allows, as the approval card and access_grants show it.
func serverRecipe(g accessGrant) []string {
	what := "Services: " + strings.Join(g.Scope.Services, ", ")
	if serverWholeHost(g.Scope) {
		what = "The whole host: every service and container, disk, memory and load"
	}
	commands := "Commands: state, log lines, timers and running release. Read only: nothing is restarted or changed, and no free command or path"
	if g.Level == "write" {
		commands = "Commands: state, log lines, timers and running release; also restart, rollback and activation of a release that is already on the server. " +
			"A release moves every service of the same user. No free command or path"
	}
	out := []string{
		what + ", on " + g.ServerID,
		commands,
		"Values that look like secrets are masked on the server. Log lines can still hold personal data",
		"The gateway logs in as " + serverCommandsUser + ", a user without root that may read the journal; its key can start only /usr/local/sbin/fleet-commands",
		"Each call is recorded with its person, service, time window and filter; the log lines are not",
	}
	if len(g.People) > 0 {
		out = append(out, "People: "+strings.Join(g.People, ", "))
	}
	if g.Level == "write" {
		return append(out, "Check: the server answers, and a person allowed Fleet to change every named service there")
	}
	return append(out, "Check: the server answers and knows every named service")
}

// serverCheck: the command login works and the server knows the grant's services. A missing installation answers the
// one step a person takes there.
func (p accessPlan) serverCheck(ctx context.Context) ([]string, string, error) {
	server := p.Grant.ServerID
	key, err := accessKey(serverCommandsKey(server))
	if err != nil {
		return nil, "", err
	}
	body, fingerprint := accessPublic(key)
	c, err := accessDial(ctx, p.Hops, serverCommandsUser, key, nil)
	if err != nil {
		if strings.Contains(err.Error(), "unable to authenticate") {
			err = fmt.Errorf("fleet-commands is not installed on %s for this key. A person installs go/coordinator/fleet-commands.py there as /usr/local/sbin/fleet-commands (root, 0755), "+
				"runs as root: fleet-commands install %s <address the gateway comes from>, and then access_grant_check repeats this check without a new approval", server, body)
		}
		return nil, fingerprint, err
	}
	defer c.Close()
	call := func(command string, into any) error {
		text, err := accessRun(c, []string{command}, string(jsonBytes(struct {
			Services []string `json:"services"`
			Actor    string   `json:"actor"`
		}{p.Grant.Scope.Services, "coordinator"})))
		if err != nil {
			return err
		}
		var refusal struct{ Error, Reason string }
		if err := json.Unmarshal([]byte(text), &refusal); err != nil {
			return fmt.Errorf("%s: unreadable answer", command)
		}
		if refusal.Error != "" {
			return fmt.Errorf("%s: %s", command, refusal.Reason)
		}
		return json.Unmarshal([]byte(text), into)
	}
	var installed struct {
		Version int
		Change  []string
	}
	if err := call("version", &installed); err != nil {
		return nil, fingerprint, err
	}
	steps := []string{fmt.Sprintf("%s: fleet-commands %d answers as %s", server, installed.Version, serverCommandsUser)}
	var state struct {
		Services []struct{ Service, State string }
	}
	if err := call("server_state", &state); err != nil {
		return steps, fingerprint, err
	}
	var unknown []string
	for _, s := range state.Services {
		if s.State == "unknown" {
			unknown = append(unknown, s.Service)
		}
	}
	if len(unknown) > 0 {
		return steps, fingerprint, fmt.Errorf("%s has no service %s: revoke this grant and ask again with the right names", server, strings.Join(unknown, ", "))
	}
	if p.Grant.Level == "write" {
		closed := slices.DeleteFunc(slices.Clone(p.Grant.Scope.Services), func(s string) bool { return slices.Contains(installed.Change, s) })
		if len(closed) > 0 {
			return steps, fingerprint, fmt.Errorf("%s does not let Fleet change %s. A person installs the current go/coordinator/fleet-commands.py there and runs as root: "+
				"fleet-commands install %s <address the gateway comes from> --change %s, and then access_grant_check repeats this check without a new approval",
				server, strings.Join(closed, ", "), body, strings.Join(slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(installed.Change), p.Grant.Scope.Services...)))), " "))
		}
	}
	return append(steps, fmt.Sprintf("%s: %d services seen", server, len(state.Services))), fingerprint, nil
}
