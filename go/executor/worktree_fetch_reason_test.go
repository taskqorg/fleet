package main

import (
	"errors"
	"strings"
	"testing"
)

func TestGitFailureReasonRedacts(t *testing.T) {
	r := gitFailureReason(errors.New("exit status 128"), "x\nfatal: unable to access 'https://user:ghp_aaaaaaaaaaaaaaaa@github.com/a/b.git/': boom\n")
	if strings.Contains(r, "ghp_") || strings.Contains(r, "user:") || !strings.Contains(r, "boom") {
		t.Fatal(r)
	}
	if gitFailureReason(errors.New("exit status 1"), "") != "exit status 1" {
		t.Fatal("fallback")
	}
}
