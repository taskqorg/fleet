package main

import (
	"context"
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/coordinator/db"
	"log"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
)

// System default roles (docs/designs/fleet-pm-agent.md §4a): system_setting 'default_roles' maps a role to the profile that
// plays it in every project. A project's settings.roles override it per role and inherit the rest; the profile id
// roleNone blocks the role in that project.
//
// Effective roles: this file is the one place that decides which profile plays a role. Every reader takes settings
// that passed withResolvedRoles; none reads the authored settings.roles, which only the project editor and its views
// show (as own or default). The resolved settings come from:
//   - projectSettingsOf / projectSettingsByID: dispatch, autostart, presets, session_start, task_create guards,
//     readiness, site grants, Talk to PM, design capture, agent_effective, role-profile listing;
//   - projectSnapshotOf: the project frozen with a queued run (agent turns, pipeline runs, dispatch of an old run) and
//     the current project an unstarted run adopts (start_project.go, T-FLT-1132);
//   - withResolvedRoles directly where a reader holds a head text (project list setup, site problems, Bugsink) or a
//     run's frozen snapshot (the site grant's run binding).
//
// Worker start: workerStart below, the one definition placement and connections use.
const (
	defaultRolesKey = "default_roles"
	roleNone        = "none"
)

// defaultRoles: the system default role set (empty when the setting is missing).
func defaultRoles(q *Request) map[string]string {
	out := map[string]string{}
	var raw []byte
	err := q.app.store.Read(q.ctx(), q, func(q *Request) error { // joins q's transaction; reads in its own snapshot outside one
		var err error
		raw, err = q.db().SystemSettingGet(q.ctx(), defaultRolesKey)
		return err
	})
	if err == nil {
		json.Unmarshal(raw, &out)
	}
	return out
}

// resolveRoles: the roles of a project as dispatch sees them: the default set, each role replaced by the project's own
// profile, and a role set to roleNone removed and listed as blocked.
func resolveRoles(defaults, own map[string]string) (roles map[string]string, blocked []string) {
	roles = maps.Clone(defaults)
	if roles == nil {
		roles = map[string]string{}
	}
	for role, id := range own {
		switch id {
		case "":
		case roleNone:
			delete(roles, role)
			blocked = append(blocked, role)
		default:
			roles[role] = id
		}
	}
	slices.Sort(blocked)
	return roles, blocked
}

// withResolvedRoles: settings with roles resolved (see resolveRoles) and blockedRoles added; nil stays nil. Settings that
// already carry blockedRoles are resolved and stay as they are.
func withResolvedRoles(q *Request, settings rawObject) rawObject {
	if settings == nil || jsonGiven(settings["blockedRoles"]) {
		return settings
	}
	return withRoles(defaultRoles(q), settings)
}

// withRoles is withResolvedRoles for a caller that read the default roles once for many projects.
func withRoles(defaults map[string]string, settings rawObject) rawObject {
	if settings == nil || jsonGiven(settings["blockedRoles"]) {
		return settings
	}
	roles, blocked := resolveRoles(defaults, presetSettingsOf(settings).Roles)
	out := maps.Clone(settings)
	out["roles"] = jsonBytes(roles)
	out["blockedRoles"] = jsonBytes(append([]string{}, blocked...))
	return out
}

// roleBlocked: the project's settings block this role (roles.<role> is "none").
func roleBlocked(settings rawObject, role string) bool {
	var blocked []string
	json.Unmarshal(settings["blockedRoles"], &blocked)
	return slices.Contains(blocked, role)
}

// projectSnapshotOf: the project context frozen with a queued run, its settings carrying the effective roles of that
// moment (a role changed after queueing never changes the run).
func projectSnapshotOf(q *Request, id string) (rawObject, error) {
	p, err := projectContext(q, id)
	if err != nil {
		return nil, err
	}
	out := maps.Clone(p)
	if settings := agentView[projectSettingsView](p).Settings; settings != nil {
		out["settings"] = jsonBytes(withResolvedRoles(q, settings))
	}
	return out, nil
}

// workerStart: the one definition of a worker start (T-FLT-1125). A start in the worker role, or a start that names no
// role and runs the profile the project's effective worker role maps, whatever its access (read-only included).
// settings are the effective settings the run starts under (its snapshot); session_start records a worker start by
// profile as the worker role, so a role changed before a host takes the run never changes what the run is.
func workerStart(role, profileID string, settings rawObject) bool {
	if role != "" {
		return role == "worker"
	}
	return profileID != "" && profileID == presetSettingsOf(settings).Roles["worker"]
}

const rolesMigratedKey = "roles_migrated_to_defaults"

// dropDefaultRoles: the project bundle JSON without roles equal to the default set; changed is false when none was.
func dropDefaultRoles(id string, content json.RawMessage, defaults map[string]string) (out string, changed bool, err error) {
	bundle := recOf(content)
	settings := recOf(bundle["settings"])
	var roles map[string]json.RawMessage
	json.Unmarshal(settings["roles"], &roles)
	for role, id := range roles {
		if d := defaults[role]; d != "" && rawText(id) == d {
			delete(roles, role)
			changed = true
		}
	}
	if !changed {
		return "", false, nil
	}
	if len(roles) == 0 {
		delete(settings, "roles")
	} else {
		settings["roles"] = jsonBytes(roles)
	}
	bundle["settings"] = jsonBytes(settings)
	checked, err := projectBundle(id, bundle)
	if err != nil {
		return "", false, err
	}
	out, err = canonicalText(checked)
	return out, true, err
}

// migrateDefaultRoles runs once: every project drops the roles that equal the system default and keeps only its real
// differences (T-FLT-1125 item 6).
func migrateDefaultRoles(q *Request) error {
	if _, err := q.db().SystemSettingGet(q.ctx(), rolesMigratedKey); err == nil {
		return nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	defaults := defaultRoles(q)
	if len(defaults) > 0 {
		heads, err := headTexts(q, "project")
		if err != nil {
			return err
		}
		for _, h := range heads {
			text, changed, err := dropDefaultRoles(h.id, h.text, defaults)
			if err != nil { // a project that does not validate without the duplicate keeps its roles
				log.Printf("default roles migration: %s kept as is: %v", h.id, err)
				continue
			}
			if !changed {
				continue
			}
			head, err := headOf(q, "project", h.id, true)
			if err != nil || head == nil || head.Retired != nil || head.state() == contract.DefinitionStateRepositoryChanged {
				if err != nil {
					return err
				}
				continue
			}
			if _, err := appendRevision(q, "project", h.id, head.Head, &text, head.RepoSha, "editor", "Remove roles equal to the system default"); err != nil {
				return err
			}
		}
	}
	return q.db().SystemSettingPut(q.ctx(), db.SystemSettingPutParams{Key: rolesMigratedKey, Value: []byte("true"), UpdatedBy: "fleet"})
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, migrateDefaultRoles); err != nil {
			log.Printf("default roles migration: %v", err)
		}
	})
}

// siteAccessRoles: the roles a site target may name: the project's own and the system roles it inherits. A saved project
// has no coordinator context here, so an inherited role counts as mapped; selection reads the resolved roles at run time.
func siteAccessRoles(own rawObject) rawObject {
	out := rawObject{}
	for _, role := range []string{"pm", "worker", "reviewer", "designer"} {
		out[role] = jsonBytes("inherited")
	}
	for role, v := range own {
		if rawText(v) != "" {
			out[role] = v
		}
	}
	return out
}
