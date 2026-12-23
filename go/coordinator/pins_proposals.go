package main

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Component pin proposals (.github/workflows/pins-kind.yml, docs/designs/fleet-host-updates.md): the pull requests
// automation/<kind>-pins. A failed offline qualification leaves the proposal open with a marker and a summary in its
// body. This keeps one line per proposal that waits on the coordinator's list (pins:<kind>:<pull request number>), with
// the reason of its current head, until the proposal merges, closes or goes on. Read from the delivery pass's open pull
// requests of the public repository.
const (
	pinsBranchPrefix = "automation/"
	pinsBranchSuffix = "-pins"
	pinsFailed       = "<!-- fleet-pins-qualification:failed -->"
	pinsSummary      = "<!-- fleet-pins-qualification-summary -->"
	pinsSummaryEnd   = "<!-- /fleet-pins-qualification-summary -->"
	pinsNoRunnerDays = 3 // daily runs in a row without a runner before the wait is a line: one or two are usual
)

// pinsNoRunner: how many daily runs in a row GitHub gave the offline qualification no runner (pins-kind.yml, job decide).
var pinsNoRunner = regexp.MustCompile(`<!-- fleet-pins-qualification:no-runner (\d+) ([A-Za-z ]+) -->`)

var (
	pinsMu   sync.Mutex
	pinsLast *string // the lines last written; nil before the first pass, so a restart reconciles once
)

// pinsKind: the kind a proposal branch names ("cli" for automation/cli-pins), "" for any other branch.
func pinsKind(ref string) string {
	kind, ok := strings.CutPrefix(ref, pinsBranchPrefix)
	if kind, ok2 := strings.CutSuffix(kind, pinsBranchSuffix); ok && ok2 && kind != "" && !strings.Contains(kind, "/") {
		return kind
	}
	return ""
}

// pinsProblems: one line per open proposal that does not go on: its offline qualification failed or got no runner for
// pinsNoRunnerDays, or waits says why the hosts hold its head. A normal Problem without a bot is on the coordinator's
// list and never asks the owner.
func pinsProblems(open []ghPull, waits map[string]string) []Problem {
	out := []Problem{}
	for _, pr := range open {
		kind := pinsKind(pr.Head.Ref)
		if kind == "" || !strings.EqualFold(pr.Head.Repo.FullName, githubPublicRepo) {
			continue
		}
		why := waits[pr.Head.SHA]
		if m := pinsNoRunner.FindStringSubmatch(pr.Body); m != nil {
			if days, err := strconv.Atoi(m[1]); err == nil && days >= pinsNoRunnerDays {
				why = fmt.Sprintf("its offline qualification is not checked: GitHub gave no %s runner in %d daily runs in a row", m[2], days)
			}
		}
		if strings.Contains(pr.Body, pinsFailed) {
			why = "its offline qualification failed: " + pinsList(pinsBodyFailures(pr.Body))
		}
		if why == "" {
			continue
		}
		name, since := map[string]string{"cli": "CLI", "tool": "Tool"}[kind]+" update", pr.CreatedAt
		if at, err := time.Parse(time.RFC3339, pr.CreatedAt); err == nil {
			since = at.UTC().Format("2 January 2006")
		}
		out = append(out, Problem{Cause: fmt.Sprintf("pins:%s:%d", kind, pr.Number), Unowned: true, RefreshText: true, Count: 1,
			Text: name + " waits since " + since + ", because " + why + " (" + pr.URL + ")."})
	}
	return out
}

// pinsBodyFailures: the failure lines of a proposal body's qualification summary ("- <failure>").
func pinsBodyFailures(body string) []string {
	summary := body
	if i := strings.Index(summary, pinsSummary); i >= 0 {
		summary = summary[i+len(pinsSummary):]
	}
	if i := strings.Index(summary, pinsSummaryEnd); i >= 0 {
		summary = summary[:i]
	}
	var failures []string
	for _, line := range strings.Split(summary, "\n") {
		if f, ok := strings.CutPrefix(strings.TrimSpace(line), "- "); ok && strings.TrimSpace(f) != "" {
			failures = append(failures, strings.TrimSpace(f))
		}
	}
	return failures
}

// pinsPass ends the qualifications of old heads, moves the current one and writes the lines when they changed since the
// last pass.
func pinsPass(ctx context.Context, a *App, open []ghPull) error {
	if err := pinsEndStale(ctx, a, open); err != nil {
		return err
	}
	current := pinsProblems(open, pinsHostPass(ctx, a, open))
	key := ""
	for _, p := range current {
		key += p.Cause + " " + p.Text + "\n"
	}
	pinsMu.Lock()
	defer pinsMu.Unlock()
	if pinsLast != nil && *pinsLast == key {
		return nil
	}
	if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := problemsSet(q, "pins", "^pins:[a-z]+:[0-9a-f]+$", current); err != nil {
			return err
		}
		for _, p := range current { // an open line keeps its place and takes the new reason
			if err := problemRaise(q, "pins", p); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	pinsLast = &key
	return nil
}
