package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const awaitingSiteProof = "awaiting browser-session proof (verified identity on the run's site target and every page the task requested loaded by the run's browser)"

// siteSessionProven: whether a run that needed a site check holds the proof automatic acceptance requires.
// The proof is the host's observation for that execution on each target the task requested pages of: reason
// "verified" (the whoami readback of the target's expected identity), the grant generation the grant holds now
// (a grant or target changed since the run no longer proves), and every requested page among the paths the run's
// browser loaded with a successful document response (verifiedPaths). The launch probe, the whoami call alone,
// an unrelated page or a 404/500 page is not a requested page. A task that names no page Fleet can read is never
// proven: a person accepts it. The target is the one the run resolved (the host reports it), never the session
// override alone. current returns a target's present grant generation, "" when it has none.
func siteSessionProven(observations []contract.BrowserTargetObservation, projectID, executionID string,
	targets []contract.AgentSiteTarget, current func(contract.AgentSiteTarget) string, requested map[string][]string) bool {
	if executionID == "" || len(requested) == 0 {
		return false
	}
	for targetID, paths := range requested {
		target := -1
		for i := range targets {
			if targets[i].Id == targetID {
				target = i
			}
		}
		if target < 0 || deref(targets[target].ExpectedIdentity) == "" || len(paths) == 0 {
			return false
		}
		generation := current(targets[target])
		proven := false
		for _, o := range observations {
			if o.ProjectId != projectID || deref(o.ExecutionId) != executionID || o.TargetId != targetID ||
				o.ReasonCode != "verified" || o.Generation == "" || o.Generation != generation {
				continue
			}
			loaded := map[string]bool{}
			for _, p := range o.VerifiedPaths {
				loaded[surfacePath(p)] = true
			}
			if !slices.ContainsFunc(paths, func(p string) bool { return !loaded[surfacePath(p)] }) {
				proven = true
				break
			}
		}
		if !proven {
			return false
		}
	}
	return true
}

// surfacePath: a page path in one comparable form: decoded, without a trailing slash except the root.
func surfacePath(p string) string {
	if u, err := url.Parse(p); err == nil {
		p = u.Path
	}
	if p == "" {
		return "/"
	}
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
		if p == "" {
			p = "/"
		}
	}
	return p
}

var (
	// briefPath: a root-relative page path in prose, after a space, quote, backtick or parenthesis.
	briefPath = regexp.MustCompile("(?:^|[\\s(\"'\x60])(/[A-Za-z0-9._~%!$&*+,;=:@/-]*)")
	// pathTail: punctuation that ends a sentence or a quote, not the path.
	pathTail = ".,;:!?)'\"\x60"
	// blankLine: a paragraph break; a named target carries only within its paragraph.
	blankLine = regexp.MustCompile(`\n[ \t]*\n`)
)

// taskRequestedSurfaces: the pages of each declared site target the task asks to check, by target id. A page is
// a URL on the target's origin in the live check or the brief, or a root-relative path in a sentence that names a
// target or follows one in the same paragraph ("On dev-next, open /admin/orders. Then check /billing." requests
// both). A path where several targets are named is requested on each of them, so every one needs its proof. A task
// that names no page returns none, and its automatic acceptance waits for a person.
func taskRequestedSurfaces(t db.Task, sites *contract.AgentSiteAccess) map[string][]string {
	if sites == nil || len(sites.Targets) == 0 {
		return nil
	}
	var r struct {
		LiveCheck any `json:"liveCheck"`
	}
	if cr, err := normalizeCompletionRequirements(t.CompletionRequirements); err == nil {
		_ = json.Unmarshal(cr, &r)
	}
	text := deref(t.ExpectedOutcome)
	if check, ok := r.LiveCheck.(string); ok {
		text = check + "\n\n" + text
	}
	requested := map[string][]string{}
	add := func(target, path string) {
		path = surfacePath(path)
		if !slices.Contains(requested[target], path) {
			requested[target] = append(requested[target], path)
		}
	}
	for _, paragraph := range blankLine.Split(text, -1) {
		// named: the targets the latest sentence naming any target named; they carry to later sentences.
		var named []string
		for _, line := range strings.Split(paragraph, "\n") {
			for _, sentence := range sentenceEnd.Split(line, -1) {
				for _, raw := range briefURL.FindAllString(sentence, -1) {
					raw = strings.TrimRight(raw, pathTail)
					if !strings.Contains(raw, "://") {
						raw = "https://" + raw
					}
					u, err := url.Parse(raw)
					if err != nil {
						continue
					}
					for _, target := range sites.Targets {
						if o, err := url.Parse(target.Origin); err == nil && strings.EqualFold(o.Host, u.Host) {
							add(target.Id, u.Path)
						}
					}
				}
				var here []string
				for _, target := range sites.Targets {
					if len(siteTargetRanges(sentence, &contract.AgentSiteAccess{Targets: []contract.AgentSiteTarget{target}})) != 0 {
						here = append(here, target.Id)
					}
				}
				if len(here) != 0 {
					named = here
				}
				// URLs are matched above; a path inside one is not a separate root-relative path.
				prose := briefURL.ReplaceAllString(sentence, " ")
				for _, m := range briefPath.FindAllStringSubmatch(prose, -1) {
					if path := strings.TrimRight(m[1], pathTail); len(path) > 1 {
						for _, target := range named {
							add(target, path)
						}
					}
				}
			}
		}
	}
	return requested
}

// taskNeedsSiteCheck: the task needs the browser and its live check or brief names a declared site target. A
// browser task that names no site target (a local preview or UI check) is not a site check and keeps its acceptance.
func taskNeedsSiteCheck(t db.Task, sites *contract.AgentSiteAccess) bool {
	if sites == nil || len(sites.Targets) == 0 || !taskBrowserNeed(t, sites) {
		return false
	}
	var r struct {
		LiveCheck any `json:"liveCheck"`
	}
	if cr, err := normalizeCompletionRequirements(t.CompletionRequirements); err == nil {
		_ = json.Unmarshal(cr, &r)
	}
	text := deref(t.ExpectedOutcome)
	if check, ok := r.LiveCheck.(string); ok {
		text = check + "\n" + text
	}
	return len(siteTargetRanges(text, sites)) != 0
}

// retainSiteProof keeps a run's verified browser-session observation that lists loaded pages on the run itself
// (execution.data.siteProof, by target), so acceptance after the host forgets it (a PR merge and deploy later than
// the site-access evidence age) still reads it. Only the host that runs the execution can write its proof.
func retainSiteProof(q *Request, hostID string, observations []contract.BrowserTargetObservation) error {
	for _, o := range observations {
		if deref(o.ExecutionId) == "" || o.ReasonCode != "verified" || len(o.VerifiedPaths) == 0 {
			continue
		}
		if err := q.db().ExecutionSiteProofRetain(q.ctx(), db.ExecutionSiteProofRetainParams{TargetID: o.TargetId,
			Observation: jsonBytes(o), Generation: o.Generation, ExecutionID: deref(o.ExecutionId), ProjectID: &o.ProjectId,
			HostID: &hostID}); err != nil {
			return err
		}
	}
	return nil
}

// retainedSiteProof: the observations retainSiteProof kept on the run.
func retainedSiteProof(q *Request, runID string) ([]contract.BrowserTargetObservation, error) {
	raw, err := q.db().ExecutionSiteProof(q.ctx(), runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var byTarget map[string]contract.BrowserTargetObservation
	if err := json.Unmarshal(raw, &byTarget); err != nil {
		return nil, nil
	}
	var out []contract.BrowserTargetObservation
	for _, o := range byTarget {
		out = append(out, o)
	}
	return out, nil
}

// taskSiteProofMissing: the task needs a site check and the run holds no browser-session proof.
// It reads the proof retained on the run (retainSiteProof) and the hosts' current observations.
func taskSiteProofMissing(q *Request, t db.Task, runID string) (bool, error) {
	projectID := deref(t.ProjectID)
	if projectID == "" {
		return false, nil
	}
	settings, err := projectSettingsByID(q, projectID)
	if err != nil {
		return false, err
	}
	sites, _ := jsonAs[*contract.AgentSiteAccess](settings["agentSiteAccess"])
	sites = ambientSiteAccess(projectID, sites)
	if !taskNeedsSiteCheck(t, sites) {
		return false, nil
	}
	targets := sites.Targets
	requested := taskRequestedSurfaces(t, sites)
	if len(requested) == 0 {
		return true, nil
	}
	roles, _ := jsonAs[rawObject](settings["roles"])
	now := nowMs()
	hosts, err := projectSetupHosts(q, now)
	if err != nil {
		return false, err
	}
	current := func(target contract.AgentSiteTarget) string {
		return siteAccessGrantOf(q, projectID, target, roles, now).generation
	}
	observations, err := retainedSiteProof(q, runID)
	if err != nil {
		return false, err
	}
	for _, h := range hosts {
		observations = append(observations, h.browser...)
	}
	return !siteSessionProven(observations, projectID, runID, targets, current, requested), nil
}
