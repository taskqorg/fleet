package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
)

const (
	fleetReviewProject  = "fleet"
	reviewAuto          = "auto"
	reviewClaude        = "claude"
	reviewCodex         = "codex"
	claudeReviewProfile = "claude-reviewer"
	codexReviewProfile  = "codex-reviewer"
)

func fleetReviewPreset(project string, p preset, role, profile string) bool {
	return project == fleetReviewProject && p.ID == "review" && p.Role == "reviewer" &&
		p.Access == "read" && !p.Branch && role == "reviewer" && profile == claudeReviewProfile
}

func reviewProfileID(choice string) string {
	switch choice {
	case reviewClaude:
		return claudeReviewProfile
	case reviewCodex:
		return codexReviewProfile
	}
	return ""
}

func reviewLabel(choice string) string {
	switch choice {
	case reviewClaude:
		return "Claude Sonnet"
	case reviewCodex:
		return "Codex GPT-6.2 Sol"
	default:
		return "a reviewer"
	}
}

func reviewProfile(q *Request, choice string) (rawObject, error) {
	profile, err := readTrustedProfile(q, reviewProfileID(choice))
	if err != nil {
		return nil, err
	}
	if profile.text("harness") != choice ||
		choice == reviewClaude && profile.text("model") != "sonnet" ||
		choice == reviewCodex && profile.text("model") != "gpt-6.2-sol" {
		return nil, fail(400, "The approved "+reviewLabel(choice)+" profile is unavailable")
	}
	return profile, nil
}

// reviewQuota keeps the scheduler's subscription thresholds and probe interval. A new window needs a new observation.
func reviewQuota(switchPct *float64, readings []Reading, now int64, interval time.Duration, model string) (string, time.Time) {
	threshold := 100.0
	if switchPct != nil {
		threshold = *switchPct
	}
	cutoff := now - interval.Milliseconds()
	probe := time.UnixMilli(cutoff)
	var blocked *Reading
	var expired, freshAt int64
	for i := range readings {
		r := &readings[i]
		if scoped, ok := strings.CutPrefix(r.Period, "weekly-"); ok && !modelOffered([]string{scoped}, model) {
			continue
		}
		status := deref(r.Status)
		atLimit := status == "rejected" || (r.Pct != nil && *r.Pct >= threshold)
		if r.ResetsAt != nil && *r.ResetsAt <= float64(now) {
			if atLimit {
				expired = max(expired, int64(*r.ResetsAt))
			}
			continue
		}
		if r.State != "known" {
			continue
		}
		if atLimit && (r.ResetsAt != nil || r.At > cutoff) &&
			(blocked == nil || blocked.ResetsAt != nil && (r.ResetsAt == nil || *r.ResetsAt > *blocked.ResetsAt)) {
			blocked = r
		}
		// Claude can confirm that the provider admits work without reporting a utilization percentage.
		// Status alone cannot establish capacity below a custom switch point.
		if r.At > cutoff && (r.Pct != nil || threshold == 100 && (status == "allowed" || status == "allowed_warning")) {
			freshAt = max(freshAt, r.At)
		}
	}
	if blocked != nil {
		label := "Subscription quota reached"
		switch blocked.Period {
		case "weekly":
			label = "Weekly quota reached"
		case "5h":
			label = "Five-hour quota reached"
		}
		if blocked.Pct != nil {
			label += fmt.Sprintf(" (%g%%)", *blocked.Pct)
		}
		if blocked.ResetsAt == nil {
			return label + ". Reset time unknown.", probe
		}
		label += ". Next reset " + time.UnixMilli(int64(*blocked.ResetsAt)).UTC().Format("2 Jan at 15:04 MST") + "."
		if blocked.At <= cutoff {
			return label, probe
		}
		return label, time.Time{}
	}
	if freshAt == 0 || expired >= freshAt {
		return "Quota availability unknown. Waiting for a fresh reading.", time.UnixMilli(max(cutoff, expired))
	}
	return "", time.Time{}
}

func pinnedAutoReviewer(q *Request, native string) (rawObject, error) {
	raw, err := q.db().PipelineExecutionPins(q.ctx(), native)
	if err != nil {
		return nil, err
	}
	var pins []contract.DefinitionRef
	if err := json.Unmarshal(raw, &pins); err != nil {
		return nil, err
	}
	for _, pin := range pins {
		if pin.Kind != contract.DefinitionKindAgent {
			continue
		}
		choice := ""
		switch pin.Id {
		case claudeReviewProfile:
			choice = reviewClaude
		case codexReviewProfile:
			choice = reviewCodex
		default:
			return nil, fail(409, "Pipeline review profile is not approved")
		}
		profile, err := reviewProfile(q, choice)
		if err != nil {
			return nil, err
		}
		current, err := definitionRef(q, "agent", pin.Id, profile)
		if err != nil {
			return nil, err
		}
		if current.ContentSha != pin.ContentSha {
			return nil, fail(409, "Pipeline pinned reviewer profile changed")
		}
		return profile, nil
	}
	return nil, fail(409, "Pipeline reviewer placement is missing")
}

func (a *App) executionCandidates(q *Request, e *dispatchExecution, k *dispatchContext) ([]*candidate, error) {
	if e.Dispatch == nil || e.Dispatch.Reviewer == "" {
		return a.rankCandidates(q, e, k)
	}
	choice := e.Dispatch.Reviewer
	choices := []string{choice}
	if choice == reviewAuto {
		choices = []string{reviewClaude, reviewCodex}
	}
	var pipeline *runRecord
	index := -1
	if e.PipelineRunID != nil {
		var err error
		pipeline, err = getRun(q, *e.PipelineRunID)
		if err != nil {
			var he *HTTPError
			if !asHTTP(err, &he) || he.Code != 404 && he.Code != 409 {
				return nil, err
			}
			pipeline = nil
		}
		if pipeline != nil {
			index = pipelineStepIndex(pipeline, deref(e.PipelineStepID))
		}
		if index < 0 || !autoReviewStep(pipeline, pipeline.def(index)) {
			return []*candidate{{Skipped: "Pipeline review placement no longer applies", Cause: "placement:review:authority", Stop: true}}, nil
		}
	}
	var candidates []*candidate
	for _, reviewer := range choices {
		profile := e.AgentConfig
		if choice == reviewAuto {
			cfg, err := reviewProfile(q, reviewer)
			if err != nil {
				var he *HTTPError
				if !asHTTP(err, &he) || he.Code >= 500 {
					return nil, err
				}
				candidates = append(candidates, &candidate{Reviewer: reviewer, Skipped: "Reviewer profile unavailable", Cause: "placement:review:profile"})
				continue
			}
			if pipeline != nil {
				if _, _, err := pipelineAuthorityForProfile(q, pipeline, index, "", "", "", cfg); err != nil {
					var he *HTTPError
					if !asHTTP(err, &he) || he.Code >= 500 {
						return nil, err
					}
					candidates = append(candidates, &candidate{Reviewer: reviewer, Skipped: "Pipeline reviewer authority is unavailable", Cause: "placement:review:authority"})
					continue
				}
			}
			profile = jsonBytes(cfg)
		}
		cfg, _ := profileOf(profile)
		trial, spec := *e, *e.Dispatch
		trial.Dispatch, trial.AgentConfig, trial.Model = &spec, profile, cfg.Model
		spec.selectHarness(cfg.Harness)
		ranked, err := a.rankCandidates(q, &trial, k)
		if err != nil {
			return nil, err
		}
		if len(ranked) == 0 {
			ranked = []*candidate{{Skipped: "No compatible host and subscription", Cause: "placement:review:binding"}}
		}
		for _, item := range ranked {
			item.Reviewer, item.reviewProfile = reviewer, profile
		}
		candidates = append(candidates, ranked...)
	}
	// Keep standby hosts behind all active hosts and pick the most useful explanation when no candidate can run.
	slices.SortStableFunc(candidates, func(a, b *candidate) int {
		return reviewPlacementRank(a, k) - reviewPlacementRank(b, k)
	})
	for _, item := range candidates {
		if item.Skipped == "" {
			continue
		}
		label := "Waiting for " + reviewLabel(choice) + ". "
		if isBackpressureCause(item.Cause) {
			item.Skipped = label + "Eligible hosts are busy."
		} else if choice == reviewAuto && strings.HasSuffix(item.Cause, ":limit") {
			item.Skipped = label + reviewLabel(item.Reviewer) + ": " + item.Skipped
		} else {
			item.Skipped = label + item.Skipped
		}
	}
	return candidates, nil
}

func autoCodexReviewNote(cs []*candidate) string {
	note := "Auto chose Codex GPT-6.2 Sol."
	for _, c := range cs {
		if c.Reviewer == reviewClaude && c.Skipped == "" {
			return note
		}
	}
	for _, c := range cs {
		if c.Reviewer == reviewClaude && strings.HasSuffix(c.Cause, ":limit") {
			return note + " " + strings.TrimPrefix(c.Skipped, "Waiting for a reviewer. ")
		}
	}
	return note
}

func reviewPlacementRank(c *candidate, k *dispatchContext) int {
	switch {
	case c.Skipped == "" && !k.spare(c.Host):
		return 0
	case c.Skipped == "":
		return 1
	case c.Stop || strings.HasPrefix(c.Cause, "budget:"):
		return 2
	case isBackpressureCause(c.Cause):
		return 3
	case strings.HasSuffix(c.Cause, ":limit"):
		return 4
	default:
		return 5
	}
}

// startCandidate freezes the selected profile and command in the same transaction and savepoint as the claim.
func (a *App) startCandidate(q *Request, e *dispatchExecution, selected *candidate) (dispatchStartCommand, error) {
	var none dispatchStartCommand
	if selected.Reviewer != "" {
		session, err := sessionByID(q, e.SessionID)
		if err != nil {
			return none, err
		}
		if !session.ReviewPending || session.ProjectID != fleetReviewProject || session.Access != "read" ||
			session.Branch == nil || *session.Branch || session.NativeSessionID != "" || len(session.NativeSessions) != 0 ||
			session.ReviewChoice != e.Dispatch.Reviewer {
			return none, fail(409, "Review routing changed before placement")
		}
		profile, _ := profileOf(selected.reviewProfile)
		ref, err := definitionRef(q, "agent", profile.ID, jsonValue(selected.reviewProfile))
		if err != nil {
			return none, err
		}
		skills, err := profileSkills(selected.reviewProfile)
		if err != nil {
			return none, err
		}
		var payload rawObject
		_ = json.Unmarshal(e.Dispatch.Payload, &payload)
		if payload == nil {
			payload = rawObject{}
		}
		payload["skills"] = jsonBytes(skills)
		spec := *e.Dispatch
		spec.selectHarness(profile.Harness)
		spec.Reviewer, spec.Payload = "", jsonBytes(payload)
		e.Dispatch = &spec
		e.AgentConfig, e.Model, e.Effort = selected.reviewProfile, profile.Model, profile.Effort
		if e.rest == nil {
			e.rest = recordRest{}
		}
		var refs []contract.DefinitionRef
		_ = json.Unmarshal(e.rest["definitions"], &refs)
		refs = slices.DeleteFunc(refs, func(r contract.DefinitionRef) bool { return r.Kind == contract.DefinitionKindAgent })
		e.rest["definitions"], e.rest["profileSha256"] = jsonBytes(append([]contract.DefinitionRef{ref}, refs...)), jsonBytes(frameHash(jsonValue(selected.reviewProfile)))
		session.ReviewPending, session.AgentConfig = false, selected.reviewProfile
		if err := sessionPut(q, &session); err != nil {
			return none, err
		}
	}
	if err := bindModelCandidate(q, e, selected); err != nil {
		return none, err
	}
	return a.startCommand(q, e, selected.Host, selected.binding)
}
