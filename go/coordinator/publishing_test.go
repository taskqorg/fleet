package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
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
	for observedAt, want := range map[string]bool{
		"2026-12-21T08:59:59Z": false, // earlier
		"2026-12-21T09:00:01Z": true,
		"":                     false, // no source time
		"2026-12-21T11:00:00Z": false, // later than its own commit
	} {
		row := db.AuditLaterPublishingRecordsRow{At: since.Add(time.Hour), Value: []byte(`{"result":{"observedAt":"` + observedAt + `"}}`)}
		if got := publishingReceiptOvertaken(since, []db.AuditLaterPublishingRecordsRow{row}); got != want {
			t.Errorf("record observed at %q: overtaken %t, want %t", observedAt, got, want)
		}
	}
}
