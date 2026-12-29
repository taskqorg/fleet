package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

// catalogueRules: a capability always has one default, so a call that names only the capability runs: one recommended
// shared method, or one in each project when no shared method has it. A deprecated method names the one that replaces it.
func catalogueRules(methods []contract.CatalogueMethod) error {
	type group struct{ capability, scope string }
	defaults, marked, current := map[group]int{}, map[string]bool{}, map[string]bool{}
	for _, m := range methods {
		current[deref(m.Capability)+"/"+m.Id] = valueOr(m.Status) != contract.CatalogueMethodStatusDeprecated
	}
	for _, m := range methods {
		g, deprecated := group{deref(m.Capability), m.Scope}, valueOr(m.Status) == contract.CatalogueMethodStatusDeprecated
		if strings.TrimSpace(g.capability) == "" {
			continue
		}
		n := defaults[g]
		if valueOr(m.Status) == contract.CatalogueMethodStatusRecommended {
			n++
		}
		defaults[g] = n
		if by := deref(m.ReplacedBy); deprecated != (by != "") || deprecated && !current[g.capability+"/"+by] {
			return fmt.Errorf("method %s: a deprecated method, and no other, names in replacedBy a current method of its capability", m.Id)
		}
		for _, mark := range m.Marks {
			key := fmt.Sprint(g, mark)
			if marked[key] || deprecated {
				return fmt.Errorf("method %s: the mark %s belongs to one method of %s that is not deprecated", m.Id, mark, g.capability)
			}
			marked[key] = true
		}
	}
	for g, n := range defaults {
		if _, shared := defaults[group{g.capability, "shared"}]; n > 1 || n == 0 && (g.scope == "shared" || !shared) {
			return fmt.Errorf("capability %s in scope %s has %d recommended methods; it needs one, its default", g.capability, g.scope, n)
		}
	}
	return nil
}

// chooseMethod: the method a call runs out of c, a project's catalogue, and how it was chosen: the one it names, the one
// that carries the asked mark, or the recommendation. A named method is never replaced by another.
func chooseMethod(c rawObject, methodID, capability, mark string) (json.RawMessage, string, error) {
	if methodID == "" && mark == "" {
		source, _ := jsonString(c["recommendationSource"])
		if isNull(c["recommendedEntry"]) {
			if capability != "" {
				return nil, "", fail(400, "No unique recommendation for capability. Choose methodId from catalogue."+methodsNow(c))
			}
			return nil, "", fail(400, "Selected method unavailable for project."+methodsNow(c))
		}
		return c["recommendedEntry"], source, nil
	}
	if mark != "" && (methodID != "" || capability == "") {
		return nil, "", fail(400, "mark needs a capability and no methodId")
	}
	var shared, own []json.RawMessage
	for _, raw := range agentView[labCatalogueView](c).Methods {
		m := agentView[labMethod](raw)
		if mark == "" && m.ID != methodID || mark != "" && !slices.Contains(m.Marks, mark) {
			continue
		}
		if m.Scope == "shared" {
			shared = append(shared, raw)
		} else {
			own = append(own, raw)
		}
	}
	switch {
	case mark != "" && len(own) == 1: // the project's own method goes before the shared one, as its recommendation does
		return own[0], "mark:" + mark, nil
	case mark != "" && len(shared) == 1:
		return shared[0], "mark:" + mark, nil
	case mark != "":
		return nil, "", fail(400, "No method of "+capability+" carries the mark "+mark+". Leave it out for the default, or choose methodId from catalogue."+methodsNow(c))
	case len(own)+len(shared) > 1:
		return nil, "", fail(400, "Selected method is ambiguous for project."+methodsNow(c))
	case len(own)+len(shared) == 0:
		return nil, "", fail(400, "Selected method unavailable for project."+methodsNow(c))
	}
	return append(own, shared...)[0], "explicit", nil
}

// methodReason: how a method was chosen (selectionSource), in words.
func methodReason(source string) string {
	if mark, ok := strings.CutPrefix(source, "mark:"); ok {
		return "it carries the mark " + mark
	}
	return map[string]string{"explicit": "the call named it", "project-selected": "the project chose it", "project": "the project recommends it",
		"shared": "it is the default of its capability"}[source]
}

// methodsNow: the current methods of c in one sentence, for a refused call, so the caller can choose again at once.
func methodsNow(c rawObject) string {
	chosen, _ := jsonString(c["recommendedMethod"])
	names := []string{}
	for _, raw := range agentView[labCatalogueView](c).Methods {
		m := agentView[labMethod](raw)
		switch {
		case m.ID == chosen:
			names = append(names, m.ID+" (default)")
		case m.ReplacedBy != "":
			names = append(names, m.ID+" (deprecated, use "+m.ReplacedBy+")")
		default:
			names = append(names, m.ID)
		}
	}
	if len(names) == 0 {
		return " This project has no method here."
	}
	return " Methods now: " + strings.Join(names, ", ") + "."
}

// droppedMethod: a method of the catalogue text old that text new no longer has, "" when it keeps them all.
func droppedMethod(old, text string) string {
	kept := map[[2]string]bool{}
	for _, raw := range agentView[labCatalogueView](json.RawMessage(text)).Methods {
		m := agentView[labMethod](raw)
		kept[[2]string{m.Scope, m.ID}] = true
	}
	for _, raw := range agentView[labCatalogueView](json.RawMessage(old)).Methods {
		if m := agentView[labMethod](raw); !kept[[2]string{m.Scope, m.ID}] {
			return m.ID
		}
	}
	return ""
}

// methodGap: what a method lacks to run, "" when nothing: its pipeline, or a step's connection, tool, profile or pinned
// host does not exist. With a project, also that the project's placement excludes the pinned host: such a step would
// wait for ever. It looks past the caller's row scope, as the authority check of a step does.
func methodGap(q *Request, project string, m labMethod) (string, error) {
	return unscoped(q, func() (string, error) {
		if m.Pipeline == "" { // a task-bound method
			return "", nil
		}
		def, err := loadPipelineDef(q, m.Pipeline)
		var he *HTTPError
		if errors.As(err, &he) { // an unknown or invalid pipeline
			return he.Msg, nil
		} else if err != nil {
			return "", err
		}
		overrides := agentView[pipelineOverrides](m.Overrides)
		only, err := (&dispatchContext{}).projectOnly(q, project)
		if err != nil {
			return "", err
		}
		for _, s := range def.Steps {
			switch s.Kind {
			case "api":
				if c, err := apiConnectionMaybe(q, "connection:"+s.Connection); err != nil {
					return "", err
				} else if c == nil {
					return "no connection " + s.Connection + " (step " + s.ID + ")", nil
				} else if !slices.Contains(c.Tools, s.Tool) {
					return "connection " + s.Connection + " has no tool " + s.Tool + " (step " + s.ID + ")", nil
				}
			case "agent":
				profile := firstString(overrides.Profile, s.Profile)
				if _, err := q.db().PipelineProfileLive(q.ctx(), profile); errors.Is(err, pgx.ErrNoRows) {
					return "no agent profile " + profile + " (step " + s.ID + ")", nil
				} else if err != nil {
					return "", err
				}
			case "script":
				host := firstString(overrides.host(), s.Host)
				if host == "" {
					continue
				}
				if h, err := liveHost(q, host); err != nil {
					return "", err
				} else if h == nil {
					return "no host " + host + " (step " + s.ID + ")", nil
				}
				if !placementHostAllowed(only, host) {
					return "step " + s.ID + " runs only on " + host + ", which this project's placement excludes", nil
				}
			}
		}
		return "", nil
	})
}

type catalogueRecommendation struct {
	method, source, sharedDefault string
	entry                         json.RawMessage
	methods                       []json.RawMessage
}

// resolveCatalogue is the recommendation rule for one project and capability.
// The input contains only methods visible to that project.
func resolveCatalogue(c rawObject, capability string) (catalogueRecommendation, error) {
	result := catalogueRecommendation{methods: []json.RawMessage{}}
	if strings.TrimSpace(capability) == "" {
		return result, nil
	}
	var selections map[string]string
	_ = json.Unmarshal(c["selectedByCapability"], &selections)
	configured, _ := jsonString(c["configuredMethod"])
	shared, _ := jsonString(c["sharedDefault"])
	var selected, preferred, local, defaults, declaredDefault []json.RawMessage
	for _, raw := range agentView[labCatalogueView](c).Methods {
		var m labMethod
		if err := json.Unmarshal(raw, &m); err != nil {
			return result, err
		}
		if m.Capability != capability || m.ID == "" {
			continue
		}
		result.methods = append(result.methods, raw)
		if m.ID == selections[capability] {
			selected = append(selected, raw)
		}
		if m.ID == configured {
			preferred = append(preferred, raw)
		}
		if m.Scope == "shared" {
			if m.ID == shared {
				declaredDefault = append(declaredDefault, raw)
			}
			if m.Status == "recommended" {
				defaults = append(defaults, raw)
			}
		} else if m.Status == "recommended" {
			local = append(local, raw)
		}
	}
	if len(declaredDefault) != 0 {
		defaults = declaredDefault
	}
	if len(defaults) == 1 {
		result.sharedDefault = catalogueEntryID(defaults[0])
	}
	switch {
	case len(selected) == 1:
		result.entry, result.source = selected[0], "project-selected"
	case len(preferred) == 1:
		result.entry, result.source = preferred[0], "project"
	case len(local) == 1:
		result.entry, result.source = local[0], "project"
	case len(local) == 0 && len(defaults) == 1:
		result.entry, result.source = defaults[0], "shared"
	}
	result.method = catalogueEntryID(result.entry)
	return result, nil
}

func catalogueEntryID(entry json.RawMessage) string {
	return agentView[struct{ ID string }](entry).ID
}

func (r catalogueRecommendation) apply(c rawObject) {
	c["recommendedEntry"] = r.entry
	c["recommendedMethod"], c["recommendationSource"] = jsonBytes(strPtr(r.method)), jsonBytes(strPtr(r.source))
}

// scopeCatalogue narrows a fresh project-visible catalogue before lookup.
func scopeCatalogue(c rawObject, capability string) error {
	if strings.TrimSpace(capability) == "" {
		return fail(400, "Expected capability")
	}
	r, err := resolveCatalogue(c, capability)
	if err != nil {
		return err
	}
	r.apply(c)
	c["capability"], c["methods"] = jsonBytes(capability), jsonBytes(r.methods)
	c["sharedDefault"] = jsonBytes(strPtr(r.sharedDefault))
	return nil
}
