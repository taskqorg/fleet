package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func taskPlacementOf(raw []byte) *contract.TaskPlacement {
	var p *contract.TaskPlacement
	_ = json.Unmarshal(raw, &p)
	return p
}

func mergeTaskPlacement(current, edit *contract.TaskPlacement) *contract.TaskPlacement {
	var p contract.TaskPlacement
	if current != nil {
		p = *current
	}
	if edit != nil {
		for _, field := range []struct {
			old **string
			new *string
		}{
			{&p.HostId, edit.HostId}, {&p.Harness, edit.Harness}, {&p.Model, edit.Model},
		} {
			if field.new != nil {
				*field.old = strPtr(strings.TrimSpace(*field.new))
			}
		}
	}
	if p.HostId == nil && p.Harness == nil && p.Model == nil {
		return nil
	}
	return &p
}

func taskPlacementBytes(p *contract.TaskPlacement) []byte {
	if p == nil {
		return nil
	}
	return jsonBytes(p)
}

func taskModelMatches(p *contract.TaskPlacement, harness, model string) bool {
	return p == nil || (p.Harness == nil || *p.Harness == harness) && (p.Model == nil || *p.Model == model)
}

// A named remainder carrier must already preserve every selector of its source task.
func includesTaskPlacement(have, want *contract.TaskPlacement) bool {
	return want == nil || have != nil && taskModelMatches(want, deref(have.Harness), deref(have.Model)) &&
		(want.HostId == nil || sameText(have.HostId, want.HostId))
}

func taskPlacementLabel(p *contract.TaskPlacement) string {
	var fields []string
	for _, f := range []struct {
		name  string
		value *string
	}{
		{"host", p.HostId}, {"harness", p.Harness}, {"model", p.Model},
	} {
		if f.value != nil {
			fields = append(fields, fmt.Sprintf("%s %q", f.name, *f.value))
		}
	}
	return strings.Join(fields, ", ")
}

func taskPlacementRoles(project string, requirements []byte, designPending bool) []string {
	if impact := designImpactOf(requirements); designPending && project == "fleet" && (impact == "visual" || impact == "unknown") {
		return []string{"worker", "designer"}
	}
	return []string{"worker"}
}

// A configured role defines the model choices a task can select. Live availability is checked by dispatch.
func validateTaskPlacement(q *Request, project string, requirements []byte, p *contract.TaskPlacement, designPending bool) error {
	if p == nil {
		return nil
	}
	if p.Harness != nil && !contract.ProfileHarness(*p.Harness).Valid() {
		return fail(400, fmt.Sprintf("Unknown task placement harness %q", *p.Harness))
	}
	var host *hostRecord
	if p.HostId != nil {
		var err error
		host, err = unscoped(q, func() (*hostRecord, error) { return liveHost(q, *p.HostId) })
		if err != nil {
			return err
		}
		allowed := host != nil && host.executes() && (deref(host.ProjectID) == "" || *host.ProjectID == project)
		if allowed && host.holder() != "" {
			allowed, err = holderMayRun(q, host.holder(), project, director(q))
			if err != nil {
				return err
			}
		}
		if !allowed {
			return fail(400, fmt.Sprintf("Unknown or incompatible execution host %q for this project", *p.HostId))
		}
	}
	settings := projectSettingsOf(q, project)
	if host != nil && !placementHostAllowed(balanceOnly(settings), host.ID) {
		return fail(400, fmt.Sprintf("Project placement excludes host %q", host.ID))
	}
	var hv dispatchHost
	if host != nil {
		if err := lenientDecode(host.Harnesses, &hv.Harnesses); err != nil && jsonGiven(host.Harnesses) {
			return err
		}
	}
	hostAllows := func(harness string) bool {
		allowed := hv.Harnesses[harness].Allowed
		return allowed == nil || *allowed
	}
	if p.Harness != nil && !hostAllows(*p.Harness) {
		return fail(400, fmt.Sprintf("Host %q disallows harness %q", host.ID, *p.Harness))
	}
	roles := taskPlacementRoles(project, requirements, designPending)
	if slices.Contains(roles, "designer") && host != nil {
		platform, err := taskPlacementHostPlatform(q, host)
		if err != nil {
			return err
		}
		if contract.Platform(platform).Valid() && !fleetDesignPlatformAllowed(platform) {
			return fail(400, fmt.Sprintf("The designer role requires Linux, but host %q is %s", host.ID, platform))
		}
	}
	mappings := presetSettingsOf(settings).Roles
	for _, role := range roles {
		id := mappings[role]
		if id == "" {
			if p.Harness == nil && p.Model == nil {
				continue // a host can wait for the project to map its role
			}
			return fail(400, "Task placement needs a mapped "+role+" role to validate its harness or model")
		}
		cfg, err := readTrustedProfile(q, id)
		if err != nil {
			return err
		}
		raw := jsonBytes(cfg)
		profile, _ := profileOf(raw)
		compatible := func(harness, model string) bool {
			return taskModelMatches(p, harness, model) && hostAllows(harness)
		}
		var matches bool
		if profile.ModelClass == "" {
			harness := harnessOfProfile(raw)
			matches = compatible(harness, firstString(profile.Model, contract.HarnessDefaultModel(harness)))
		} else {
			class, _, err := readModelClass(q, profile.ModelClass, 0)
			if err != nil {
				return err
			}
			frozen, err := contract.ParseProfile(raw)
			if err != nil {
				return err
			}
			matches = slices.ContainsFunc(modelClassCandidates(class), func(c contract.ModelClassCandidate) bool {
				if !compatible(string(c.Harness), c.Model) {
					return false
				}
				_, err := frozen.ProfileForCandidate(c)
				return err == nil
			})
		}
		if !matches {
			return fail(400, fmt.Sprintf("Task placement requires %s, incompatible with the %s role profile %q or its routes on the requested host",
				taskPlacementLabel(p), role, id))
		}
	}
	return nil
}

// Prefer the same platform observation that dispatch uses. Registration can supply it before a host's first poll.
func taskPlacementHostPlatform(q *Request, host *hostRecord) (string, error) {
	return unscoped(q, func() (string, error) {
		r, err := q.db().HostObservationOf(q.ctx(), host.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return deref(host.Platform), nil
		}
		if err != nil {
			return "", err
		}
		var seen hostSeen
		if err := lenientDecode(r.Payload, &seen); err != nil {
			return "", err
		}
		return firstString(seen.Platform, deref(host.Platform)), nil
	})
}

func editTaskPlacement(q *Request, t db.Task, edit *contract.TaskPlacement, set *db.TaskUpdateFieldsParams) error {
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return err
	}
	t, err := taskLoad(q, t.ID)
	if err != nil {
		return err
	}
	if t.State != db.TaskStatePaused {
		return fail(409, "Hold the task before changing its placement")
	}
	p := mergeTaskPlacement(taskPlacementOf(t.Placement), edit)
	if sameJSON(t.Placement, taskPlacementBytes(p)) {
		return nil
	}
	assigned, err := q.db().TaskHasAssignedPlacement(q.ctx(), &t.ID)
	if err != nil {
		return err
	}
	if assigned {
		return fail(409, "Let the task's assigned work settle or stop its run before changing placement")
	}
	choice, err := designSelection(q, t)
	if err != nil {
		return err
	}
	if err := validateTaskPlacement(q, deref(t.ProjectID), t.CompletionRequirements, p, !hasDesignSelection(choice)); err != nil {
		return err
	}
	set.SetPlacement, set.Placement = true, taskPlacementBytes(p)
	return nil
}

const taskPlacementCause = "placement:task:constraint"

func taskPlacementWait(p *contract.TaskPlacement, detail string) []*candidate {
	c := &candidate{}
	skipCandidate(c, RefusalTaskPlacement, taskPlacementCause,
		"Task placement requires "+taskPlacementLabel(p)+". "+detail)
	return []*candidate{c}
}

// Detached reviewers keep their existing independent placement. The role and review binding come from the session.
func applyTaskPlacement(q *Request, e *dispatchExecution, raw []byte) error {
	p := taskPlacementOf(raw)
	if p == nil || e.SessionID == "" {
		return nil
	}
	s, err := dispatchSessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	if deref(s.Role) != "reviewer" && s.ReviewChoice == "" && s.ReviewHead == "" && s.ReviewRecovery == nil {
		e.taskPlacement = p
	}
	return nil
}
