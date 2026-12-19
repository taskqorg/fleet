package main

import (
	"encoding/json"
	"strings"
)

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
