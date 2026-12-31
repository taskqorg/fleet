package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"fleet/contract"
)

func healthchecksPath(tool, path string, args map[string]json.RawMessage) (string, *answer) {
	switch tool {
	case "check_create":
		var name string
		if json.Unmarshal(args["name"], &name) != nil || strings.TrimSpace(name) == "" {
			return "", refusal(400, "error", "bad-request", "a nonempty name is required for Healthchecks deduplication")
		}
	case "checks_list":
		query := url.Values{}
		for _, field := range []string{"tag", "slug"} {
			raw, supplied := args[field]
			if !supplied {
				continue
			}
			var value *string
			if json.Unmarshal(raw, &value) != nil || value == nil {
				return "", refusal(400, "error", "bad-request", field+" must be a string")
			}
			query.Set(field, *value)
		}
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
	}
	return path, nil
}

func healthchecksForbidden(t tool) *answer {
	const status = http.StatusForbidden
	switch {
	case t.Method == http.MethodPost && t.Path == "/checks/":
		return refusal(status, "error", contract.HealthchecksPlanLimit, "Healthchecks.io reports that the account has reached its check limit")
	case t.PathPatterns["uuid"] != "":
		// The provider authenticates first, then answers 403 for a UUID in another project.
		return refusal(status, "error", "not-granted", "Healthchecks.io refused access to the check")
	default:
		return nil
	}
}

func healthchecksListReply(a *answer, usage bool, limits *contract.GatewayLimits) *answer {
	var list struct {
		Checks []*struct{} `json:"checks"`
	}
	if json.Unmarshal(a.body, &list) != nil || list.Checks == nil {
		return healthchecksListUnknown(a.key)
	}
	for _, check := range list.Checks {
		if check == nil {
			return healthchecksListUnknown(a.key)
		}
	}
	if !usage {
		return a
	}

	limit := int64(20)
	if limits != nil && limits.CheckLimit != nil {
		limit = *limits.CheckLimit
	}
	used := int64(len(list.Checks))
	a.body, _ = json.Marshal(struct {
		Used    int64  `json:"used"`
		Limit   int64  `json:"limit"`
		Warning bool   `json:"warning"`
		Scope   string `json:"scope"`
	}{Used: used, Limit: limit, Warning: used >= limit-limit/5, Scope: "healthchecks-project"})
	return a
}

func healthchecksListUnknown(key string) *answer {
	a := refusal(http.StatusBadGateway, "unknown", "provider-body", "Healthchecks.io did not return a usable checks array")
	a.key = key
	return a
}
