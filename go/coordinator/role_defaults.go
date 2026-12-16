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
// roleNone blocks the role in that project. This file is the one place that decides which profile plays a role:
// projectSettingsOf returns the settings with roles already resolved, so dispatch, presets and session_start share it.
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

// withResolvedRoles: settings with roles resolved (see resolveRoles) and blockedRoles added; nil stays nil.
func withResolvedRoles(q *Request, settings rawObject) rawObject {
	if settings == nil {
		return nil
	}
	roles, blocked := resolveRoles(defaultRoles(q), presetSettingsOf(settings).Roles)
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
