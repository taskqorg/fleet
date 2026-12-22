package main

import (
	"testing"
	"time"
)

func TestReplanFreshRetryClassifiesRefusals(t *testing.T) {
	for _, tc := range []struct {
		code  int
		msg   string
		wait  time.Duration
		retry bool
	}{
		{409, "run budget reached (15 runs)", reviewReplanBudgetRetry, true},
		{409, "Conversation c1 is open about T-1: message it, or archive it first", 60 * time.Second, true},
		{409, "The task has no project", 0, false},
		{409, "The project has no configured worker role and no previous session profile", 0, false},
		{409, "The previous task session is unavailable", 0, false},
		{403, "No eligible director with project write access can start a fresh worker turn", 0, false},
		{404, "Not found", 0, false},
		{500, "internal", 0, false},
	} {
		wait, retry := replanFreshRetry(&HTTPError{Code: tc.code, Msg: tc.msg}, 2)
		if wait != tc.wait || retry != tc.retry {
			t.Errorf("%d %q: got %s %v, want %s %v", tc.code, tc.msg, wait, retry, tc.wait, tc.retry)
		}
	}
}

func TestReplanHostTransportCloseFailureShape(t *testing.T) {
	const app = "no HTTP response from the coordinator's /api/hosts/publishing/app (host transport failure)"
	for reason, want := range map[string]string{
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`: app,
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app": dial tcp 127.0.0.1:9470: connect: connection refused` + "\n":                app,
		`Post "https://fleet.example/base/api/hosts/publishing/app": read tcp 10.0.0.2:5555->10.0.0.1:443: read: connection reset by peer`:  app,
		`Post "https://fleet.example/api/hosts/publishing/retirement": EOF`:                                                                 "no HTTP response from the coordinator's /api/hosts/publishing/retirement (host transport failure)",
		// An HTTP answer, a forge call, another route, or a joined error is not this class.
		`504 {"statusCode":504,"message":"Gateway Timeout"}`:                                                  "",
		`Post "https://api.github.com/repos/taskqorg/fleet/pulls/2221": context deadline exceeded`:            "",
		`Post "http://127.0.0.1:9470/api/hosts/publishing/record": context deadline exceeded`:                 "",
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app?x=1": context deadline exceeded`:                "",
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app": `:                                             "",
		`Post "http://127.0.0.1:9470/api/hosts/publishing/app": timeout` + "\nGitHub closed the pull request": "",
		`gh: Post "http://127.0.0.1:9470/api/hosts/publishing/app": context deadline exceeded`:                "",
	} {
		got, ok := replanHostTransportCloseFailure(reason)
		if got != want || ok != (want != "") {
			t.Errorf("%q: got %q %v, want %q", reason, got, ok, want)
		}
		if got, ok := replanRetryableCloseFailure(reason); got != want || ok != (want != "") {
			t.Errorf("retryable %q: got %q %v, want %q", reason, got, ok, want)
		}
	}
}

func TestReplanPreForgeCloseRefusalShape(t *testing.T) {
	for reason, want := range map[string]string{
		`409 {"statusCode":409,"error":"Conflict","message":"Publisher command is inactive"}` + "\n":                  "Publisher command is inactive (refusal 409)",
		`409 {"statusCode":409,"error":"Conflict","message":"Publishing retirement command is inactive"}` + "\n":      "Publishing retirement command is inactive (refusal 409)",
		`403 {"statusCode":403,"error":"Forbidden","message":"Publishing retirement operator or host grant expired"}`: "",
		`409 {"statusCode":409,"error":"Conflict","message":"Pull request head moved"}`:                               "",
		`403 {"statusCode":403,"error":"Forbidden","message":"Publisher command is inactive"}`:                        "",
		"Publisher command is inactive": "",
		"publisher-provider-http-409":   "",
	} {
		got, ok := replanPreForgeCloseRefusal(reason)
		if got != want || ok != (want != "") {
			t.Errorf("%q: got %q %v, want %q", reason, got, ok, want)
		}
	}
}
