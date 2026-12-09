package main

import (
	"strings"
	"testing"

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
	got := hostProjectPublishingMissingReason(nil, settings, "windows", false)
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
	if got := hostProjectPublishingMissingReason(caps, settings, "windows", false); got != "" {
		t.Fatalf("expected empty reason when capability present, got %q", got)
	}
}
