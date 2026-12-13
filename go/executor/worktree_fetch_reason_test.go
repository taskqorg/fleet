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
	if r := gitFailureReason(errors.New("x"), "warning: redirecting to https://h.example/a/b.git?sig=SECRET123&x=1 https://h.example/p?label=O'Reilly&sig=INVENTED"); strings.Contains(r, "INVENTED") || strings.Contains(r, "SECRET123") {
		t.Fatal(r)
	}
	if gitFailureReason(errors.New("exit status 1"), "") != "exit status 1" {
		t.Fatal("fallback")
	}
}
