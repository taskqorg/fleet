package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Scope each requested number to a configured repository before any provider call.
func taskExactChanges(q *Request, t db.Task) ([]forgeChange, error) {
	project := deref(t.ProjectID)
	// Legacy acceptance requirements do not prevent looking up a configured
	// change. The ordinary acceptance path still decides result eligibility.
	var req taskCompletionReq
	if len(t.CompletionRequirements) > 0 {
		if err := json.Unmarshal(t.CompletionRequirements, &req); err != nil {
			req = taskCompletionReq{}
		}
	}
	pull, _ := req.PullRequest.(string)
	texts := []string{deref(t.ResultDestination), req.PrURL, pull}
	refs := map[forgeChange]bool{}
	add := func(ref contract.RepoRef, number int64) {
		if number > 0 {
			ref.Host, ref.Slug = strings.ToLower(ref.Host), strings.ToLower(ref.Slug)
			refs[forgeChange{project, ref, number}] = true
		}
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if proof.TaskID != "" && deref(proof.ProjectID) == project {
		pr, err := retainedDelivery(proof)
		if err != nil {
			return nil, err
		}
		texts = append(texts, pr.URL)
	}
	pub, err := q.db().TaskLatestPublishedPR(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	repos := projectRepoSpecs(q, project)
	for _, spec := range repos {
		ref, ok := contract.ParseRepoRemote(spec.Remote, spec.Forge, spec.Host)
		if !ok {
			continue
		}
		if strings.EqualFold(ref.Host, pub.Host) && strings.EqualFold(ref.Slug, pub.Repo) {
			add(ref, pub.Number)
		}
		if len(repos) == 1 {
			if req.PrNumber != nil {
				add(ref, *req.PrNumber)
			}
			if n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(pull), "#"), 10, 64); err == nil {
				add(ref, n)
			}
			if n, ok := req.PullRequest.(float64); ok && n == float64(int64(n)) {
				add(ref, int64(n))
			}
		}
		for _, text := range texts {
			if ref.Provider == "github" {
				for _, link := range explicitPRRefs(text) {
					if strings.EqualFold(link.repo, ref.Slug) {
						add(ref, link.number)
					}
				}
			} else if ref.Provider == "gitlab" {
				prefix := "https://" + strings.ToLower(ref.Host+"/"+ref.Slug) + "/-/merge_requests/"
				_, rest, ok := strings.Cut(strings.ToLower(text), prefix)
				if ok {
					digits := strings.TrimLeft(rest, "0123456789")
					n, _ := strconv.ParseInt(rest[:len(rest)-len(digits)], 10, 64)
					add(ref, n)
				}
			}
		}
	}
	out := make([]forgeChange, 0, len(refs))
	for ref := range refs {
		out = append(out, ref)
	}
	return out, nil
}

// deliveryConnectionAvailable applies the same local scope check for polling
// and for the no-forge-call anomaly preview.
func deliveryConnectionAvailable(q *Request, project string, ref contract.RepoRef, repoConnection string) (keyed, available bool, err error) {
	owner, _, _ := strings.Cut(ref.Slug, "/")
	var conn *apiConnection
	switch ref.Provider {
	case "github":
		_, conn, keyed, err = githubConnectionOf(q, owner)
	case "gitlab":
		_, conn, keyed, err = gitlabConnectionOf(q, ref.Host, owner, repoConnection)
	default:
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !keyed {
		return false, ref.Provider == "github" && strings.EqualFold(ref.Slug, githubPublicRepo), nil
	}
	grant, ok := connGrantOf(conn)
	return true, ok && connAllowedFor(grant, mintRun{ProjectID: &project}), nil
}

func exactChangeReadAvailable(q *Request, change forgeChange) (bool, error) {
	for _, spec := range projectRepoSpecs(q, change.project) {
		ref, ok := contract.ParseRepoRemote(spec.Remote, spec.Forge, spec.Host)
		if ok && ref.Provider == change.ref.Provider && strings.EqualFold(ref.Host, change.ref.Host) && strings.EqualFold(ref.Slug, change.ref.Slug) {
			_, available, err := deliveryConnectionAvailable(q, change.project, ref, spec.Connection)
			return available, err
		}
	}
	return false, nil
}

// A recent-list miss is a lookup hint, never a closure. Keep the existing stage
// reducer and merge matcher as the owners of classification and task linkage.
func supplementGitHubPulls(ctx context.Context, a *App, g *ghRepo, changes []forgeChange, owner, repo string) {
	for _, change := range changes {
		number := change.number
		seen := func(p ghPull) bool { return p.Number == number }
		if slices.ContainsFunc(g.open, seen) || slices.ContainsFunc(g.closed, seen) {
			continue
		}
		var pull ghPull
		read := func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
			args["owner"], args["repo"] = owner, repo
			raw, _, err := githubRead(ctx, a, change.project, tool, args)
			return raw, err
		}
		if err := readGitLabDelivery(ctx, read, "pull_get", map[string]string{"number": strconv.FormatInt(number, 10)}, &pull); err != nil {
			log.Printf("delivery %s/%s exact PR %d: %v", owner, repo, number, err)
			continue
		}
		if pull.Number != number || !strings.EqualFold(pull.URL, fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, repo, number)) ||
			!validCommitSHA(pull.Head.SHA) {
			continue
		}
		switch {
		case pull.State == "open" && pull.MergedAt == nil:
			g.open = append(g.open, pull)
		case pull.State == "closed" && (pull.MergedAt == nil || deliveryTimestamp(*pull.MergedAt) != "" && validCommitSHA(pull.MergeSHA)):
			g.closed = append(g.closed, pull)
		}
	}
}

// A recent release list may omit the commit that a host runs or the PR whose
// merge produced that release. Verify the coordinator's exact target first,
// then verify each executor by its release ancestry or the rollout floor.
func fleetInstallationFromVersions(ctx context.Context, a *App, project string, pr *deliveryMergedPR, rollout taskDeliveryRollout, releases []ghRelease) error {
	merged, err := time.Parse(time.RFC3339, pr.MergedAt)
	if err != nil || !validCommitSHA(pr.MergeSHA) || rollout.unknown || !rollout.hasHostObservation ||
		!rollout.coordinatorHealthy || uiOnlyRelease(pr.Release) {
		return nil
	}
	hosts := append([]taskDeliveryHostProof{{Target: "coordinator", Version: rollout.coordinator}}, rollout.hosts...)
	executorRequired := executorRolloutFloor(rollout.coordinator, rollout.coordinator, rollout.coordinatorHealthy, rollout.release)
	byVersion := map[string]ghRelease{}
	var first ghRelease
	for i, host := range hosts {
		if i > 0 && executorRequired != rollout.coordinator &&
			!olderVersion(host.Version, executorRequired) && !olderVersion(rollout.coordinator, host.Version) {
			hosts[i].RequiredVersion = executorRequired
			if host.Version != rollout.coordinator {
				continue // The coordinator's proven release already covers this executor.
			}
		}
		r, checked := byVersion[host.Version]
		if !checked {
			i := slices.IndexFunc(releases, func(r ghRelease) bool {
				return !r.Draft && r.Tag == "v"+host.Version && validCommitSHA(r.Target)
			})
			if i < 0 {
				return nil
			}
			r = releases[i]
			published, err := time.Parse(time.RFC3339, r.Published)
			if err != nil || published.Before(merged) {
				return nil
			}
			covered, err := fleetReleaseContains(ctx, a, project, pr.MergeSHA, r.Target)
			if err != nil || !covered {
				return err
			}
			byVersion[host.Version] = r
		}
		hosts[i].SHA = r.Target
		if first.Tag == "" || versionLess(host.Version, releaseVersionOf(first.Tag)) {
			first = r
		}
	}
	pr.Release, pr.ReleaseTarget, pr.DeliveredAt = first.Tag, first.Target, deliveryTimestamp(first.Published)
	pr.Stage = string(contract.DeliveryStageInstalled)
	pr.Delivered, pr.ReleaseCovered, pr.InstalledOn = true, true, hosts
	return nil
}

// The PR file endpoint returns at most 100 paths. A short or truncated
// response leaves file scope unknown. Recheck the merged change's identity
// and count after reading the file list.
func installedGitHubFiles(ctx context.Context, read gitLabDeliveryRead, pr deliveryMergedPR) ([]installedChangedFile, error) {
	args := map[string]string{"number": strconv.FormatInt(pr.Number, 10)}
	var files []installedChangedFile
	if err := readGitLabDelivery(ctx, read, "pull_files", args, &files); err != nil {
		return nil, err
	}
	var pull ghPull
	if err := readGitLabDelivery(ctx, read, "pull_get", args, &pull); err != nil {
		return nil, err
	}
	if pull.URL != pr.URL || pull.Head.SHA != pr.HeadSHA || pull.MergeSHA != pr.MergeSHA ||
		pull.MergedAt == nil || pull.ChangedFiles == nil || *pull.ChangedFiles != len(files) {
		return nil, nil
	}
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if file.Path == "" || seen[file.Path] {
			return nil, nil
		}
		seen[file.Path] = true
	}
	return files, nil
}

func observeMinorUIInstalledFiles(ctx context.Context, a *App, prs []deliveryMergedPR) error {
	projects := map[string]string{}
	retained := map[string][]installedChangedFile{}
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		matches, err := findTaskDeliveryMatches(q, prs)
		if err != nil {
			return err
		}
		for _, match := range matches {
			if match.projectID != "fleet" || !taskDeliveryInstalled(match.pr) {
				continue
			}
			t, err := taskLoad(q, match.taskID)
			if err != nil {
				return err
			}
			if !minorUITask(t) {
				continue
			}
			projects[match.pr.URL] = match.projectID
			_, old, _, err := retainedTaskInstallation(q, t, nil)
			if err != nil {
				return err
			}
			if old.URL == match.pr.URL && old.HeadSHA == match.pr.HeadSHA && old.MergeSHA == match.pr.MergeSHA {
				retained[old.URL] = old.ChangedFiles
			}
		}
		return nil
	}); err != nil {
		return err
	}
	var failures error
	for i := range prs {
		pr := &prs[i]
		project := projects[pr.URL]
		if project == "" {
			continue
		}
		if files := retained[pr.URL]; len(files) > 0 {
			pr.ChangedFiles = files
			continue
		}
		owner, repo, _ := strings.Cut(pr.Repo, "/")
		files, err := installedGitHubFiles(ctx, func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
			args["owner"], args["repo"] = owner, repo
			raw, _, err := githubRead(ctx, a, project, tool, args)
			return raw, err
		}, *pr)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("PR %d: %w", pr.Number, err))
			continue
		}
		pr.ChangedFiles = files
	}
	return failures
}
