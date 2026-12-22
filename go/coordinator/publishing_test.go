package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestHostProjectPublishingMissingReason(t *testing.T) {
	settings := runSettings{
		Repos: []projectRepo{{
			ID:     "cs",
			Remote: "git@gitlab.ufobe.com:gradus/cs.git",
			Forge:  "gitlab",
			Host:   "gitlab.ufobe.com",
		}},
	}
	code, got, _ := hostProjectPublishingRefusal(nil, settings, "windows", false, "")
	if code != RefusalHostForge {
		t.Fatalf("got %q, want host_forge", code)
	}
	if !strings.HasPrefix(got, "project forge connection unavailable on windows: ") {
		t.Fatalf("unexpected prefix: %q", got)
	}
	if !strings.Contains(got, "FLEET_FORGE_CONFIG_DIR/glab/config.yml") {
		t.Fatalf("expected glab config path in %q", got)
	}
	if !strings.Contains(got, "gitlab.ufobe.com/gradus/cs") {
		t.Fatalf("expected repo slug in %q", got)
	}

	caps := []string{contract.PublishingHostCapability("gitlab", "gitlab.ufobe.com", "gradus/cs")}
	if code, got, _ := hostProjectPublishingRefusal(caps, settings, "windows", false, ""); code != "" || got != "" {
		t.Fatalf("expected empty reason when capability present, got %q", got)
	}
}

// Requirement: a receipt delivered late never replaces a newer observation of the change.
func TestPublishingReceiptOvertaken(t *testing.T) {
	since := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	record := func(state, observedAt string) contract.PublishingHostRecord {
		return contract.PublishingHostRecord{State: state, Result: json.RawMessage(`{"observedAt":"` + observedAt + `"}`)}
	}
	for _, c := range []struct {
		name           string
		later          contract.PublishingHostRecord
		draft, merging bool
	}{
		{"earlier observation", record("OPEN", "2026-12-21T08:59:59Z"), false, false},
		{"later open observation", record("OPEN", "2026-12-21T09:00:01Z"), false, true},
		{"later merge", record("MERGED", "2026-12-21T09:00:01Z"), true, true},
		{"merge without a source time", contract.PublishingHostRecord{State: "MERGED"}, false, false},
	} {
		later := []contract.PublishingHostRecord{c.later}
		if got := publishingReceiptOvertaken("publish_draft", since, later); got != c.draft {
			t.Errorf("%s: publish_draft %t, want %t", c.name, got, c.draft)
		}
		if got := publishingReceiptOvertaken("request_merge", since, later); got != c.merging {
			t.Errorf("%s: request_merge %t, want %t", c.name, got, c.merging)
		}
	}
}
