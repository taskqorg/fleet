package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestHandoffGitHubObservationRequiresUncachedProjectRead(t *testing.T) {
	now := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
	head := "0123456789abcdef0123456789abcdef01234567"
	old := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	response := func(sha string) []byte {
		return []byte(fmt.Sprintf(`{"number":23,"state":"open","head":{"sha":"%s","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`, sha))
	}
	called := false
	read := func(_ context.Context, project, tool string, args map[string]string, ttl time.Duration) ([]byte, error) {
		called = true
		if project != "fleet" || tool != "pull_get" || args["number"] != "23" || args["owner"] != "org" || args["repo"] != "repo" {
			t.Fatal("wrong project connection or PR")
		}
		if ttl != 0 {
			return response(old), nil
		}
		return response(head), nil
	}
	obs, err := observeHandoffGitHubPRWith(context.Background(), read, func() time.Time { return now }, "fleet", "org", "repo", "fleet/branch", 23)
	if err != nil || !called || obs.Head != head || !obs.ObservedAt.Equal(now) {
		t.Fatalf("observation=%+v called=%v error=%v", obs, called, err)
	}
	readFail := func(context.Context, string, string, map[string]string, time.Duration) ([]byte, error) {
		return response(old), errors.New("provider unavailable")
	}
	obs, err = observeHandoffGitHubPRWith(context.Background(), readFail, func() time.Time { return now }, "fleet", "org", "repo", "fleet/branch", 23)
	if err == nil || !obs.ObservedAt.IsZero() || obs.Head != "" {
		t.Fatalf("failed provider read produced confirmation: %+v %v", obs, err)
	}
}

func TestHandoffGitHubObservationRejectsWrongOrIncompletePR(t *testing.T) {
	for _, body := range []string{
		`{}`,
		`{"number":23,"state":"closed","head":{"sha":"0123456789abcdef0123456789abcdef01234567","ref":"fleet/branch","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`,
		`{"number":23,"state":"open","head":{"sha":"0123456789abcdef0123456789abcdef01234567","ref":"other","repo":{"full_name":"org/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`,
		`{"number":23,"state":"open","head":{"sha":"0123456789abcdef0123456789abcdef01234567","ref":"fleet/branch","repo":{"full_name":"other/repo"}},"base":{"repo":{"full_name":"org/repo"}}}`,
	} {
		read := func(context.Context, string, string, map[string]string, time.Duration) ([]byte, error) {
			return []byte(body), nil
		}
		got, err := observeHandoffGitHubPRWith(context.Background(), read, time.Now, "fleet", "org", "repo", "fleet/branch", 23)
		if err == nil || !got.ObservedAt.IsZero() {
			t.Fatalf("invalid response confirmed: %+v %v", got, err)
		}
	}
}
