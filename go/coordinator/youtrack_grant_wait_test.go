package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// A setup 403 names every permission the connection user needs, Create Comment included.
func TestYoutrackAppError403NamesPermissions(t *testing.T) {
	err := youtrackAppError("attach the app", contract.CallLine{Status: 403}, "retry")
	for _, want := range []string{"Update Project", "Update App Content", "Create Comment"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("403 error %v lacks %q", err, want)
		}
	}
}
