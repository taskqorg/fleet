package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

type gitLabDeployment struct {
	Branch     string   `json:"branch,omitempty"`
	DeployJobs []string `json:"deployJobs"`
	HealthURL  string   `json:"healthUrl,omitempty"`
}

type gitLabInstallation struct {
	Policy    string           `json:"policy"`
	Branch    string           `json:"branch"`
	SHA       string           `json:"sha"`
	Pipeline  int64            `json:"pipeline"`
	Jobs      map[string]int64 `json:"jobs"`
	HealthSHA string           `json:"healthSha,omitempty"`
	At        string           `json:"at"`
	// Observations of one merge that is not installed; no Pipeline goes with them.
	FailedJob  string `json:"failedJob,omitempty"`
	RolledBack bool   `json:"rolledBack,omitempty"` // the health address names a commit without the merge
}

var gitLabDeployRef = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,200}$`)

func parseGitLabDeployment(raw json.RawMessage) (*gitLabDeployment, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var settings struct {
		GitLab *gitLabDeployment `json:"gitlab"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return nil, fail(400, "Invalid project setting delivery.gitlab")
	}
	d := settings.GitLab
	if d == nil {
		return nil, nil
	}
	if len(d.DeployJobs) == 0 || slices.ContainsFunc(d.DeployJobs, func(name string) bool {
		return name == "" || strings.TrimSpace(name) != name
	}) {
		return nil, fail(400, "delivery.gitlab.deployJobs must list the required deploy job names")
	}
	if d.Branch != "" && !gitLabDeployRef.MatchString(d.Branch) {
		return nil, fail(400, "Invalid deploy branch in delivery.gitlab.branch")
	}
	if d.HealthURL != "" {
		u, err := url.Parse(d.HealthURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
			(u.Port() != "" && u.Port() != "443") || u.RawQuery != "" {
			return nil, fail(400, "delivery.gitlab.healthUrl must be an HTTPS endpoint without credentials or query parameters")
		}
	}
	slices.Sort(d.DeployJobs)
	d.DeployJobs = slices.Compact(d.DeployJobs)
	return d, nil
}

func (d gitLabDeployment) policyKey() string {
	return sha256hex(jsonBytes(d))
}

type gitLabDeliveryRead func(context.Context, string, map[string]string) ([]byte, error)

func readGitLabDelivery(ctx context.Context, read gitLabDeliveryRead, tool string, args map[string]string, into any) error {
	raw, err := read(ctx, tool, args)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

// Read the pipeline once per project and repository. Compare immutable commits
// so a branch update during the pass cannot lend evidence to a different SHA.
func observeGitLabInstallation(ctx context.Context, read gitLabDeliveryRead, d gitLabDeployment,
	branch string, merges []deliveryMergedPR, health func(context.Context, string) (string, error),
) (map[string]*gitLabInstallation, error) {
	qualified := map[string]*gitLabInstallation{}
	if len(merges) == 0 {
		return qualified, nil
	}
	var head struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := readGitLabDelivery(ctx, read, "delivery_branch", map[string]string{"branch": branch}, &head); err != nil {
		return nil, err
	}
	sha := head.Commit.ID
	if head.Name != branch || !validCommitSHA(sha) {
		return nil, errors.New("GitLab returned no exact deploy branch head")
	}
	pipeline, failedJob, err := gitLabDeployPipeline(ctx, read, d.DeployJobs, branch, sha)
	if err != nil {
		return nil, err
	}
	var healthSHA string
	var readErr error
	if d.HealthURL != "" {
		healthSHA, readErr = health(ctx, d.HealthURL)
	}
	var finished time.Time
	if pipeline != nil && (d.HealthURL == "" || readErr == nil && healthSHA == sha) {
		pipeline.Policy, pipeline.HealthSHA = d.policyKey(), healthSHA
		finished, _ = time.Parse(time.RFC3339Nano, pipeline.At)
	}
	contains := func(merge, commit string) (bool, error) {
		if merge == commit {
			return true, nil
		}
		var base struct {
			ID string `json:"id"`
		}
		err := readGitLabDelivery(ctx, read, "delivery_merge_base", map[string]string{"merge": merge, "head": commit}, &base)
		if err == nil && !validCommitSHA(base.ID) {
			err = errors.New("GitLab returned no merge base")
		}
		return base.ID == merge, err
	}
	for _, mr := range merges {
		merged, err := time.Parse(time.RFC3339Nano, mr.MergedAt)
		if !mr.Delivered || !mr.gitLabExactMerge || !validCommitSHA(mr.MergeSHA) || err != nil || qualified[mr.MergeSHA] != nil {
			continue
		}
		seen, inHead := &gitLabInstallation{}, false
		installed := !finished.IsZero() && !finished.Before(merged)
		if installed || failedJob != "" {
			if inHead, err = contains(mr.MergeSHA, sha); err != nil {
				readErr = errors.Join(readErr, err)
				continue
			}
		}
		switch {
		case installed && inHead:
			seen = pipeline
		case inHead:
			seen.FailedJob = failedJob
		}
		// A missing or null commit is unknown, never a rollback.
		if seen != pipeline && validCommitSHA(healthSHA) {
			ok, err := contains(mr.MergeSHA, healthSHA)
			if err != nil {
				readErr = errors.Join(readErr, err)
				continue
			}
			seen.RolledBack = !ok
		}
		qualified[mr.MergeSHA] = seen
	}
	return qualified, readErr
}

// gitLabDeployPipeline returns the successful deployment of the branch head, else the link to the deploy job
// that failed in the newest pipeline holding a required job. A job nobody started is neither.
func gitLabDeployPipeline(ctx context.Context, read gitLabDeliveryRead, required []string, branch, sha string) (*gitLabInstallation, string, error) {
	var pipelines []glPipeline
	if err := readGitLabDelivery(ctx, read, "delivery_pipelines", map[string]string{"ref": branch, "sha": sha}, &pipelines); err != nil {
		return nil, "", err
	}
	slices.SortFunc(pipelines, func(a, b glPipeline) int { return strings.Compare(b.UpdatedAt, a.UpdatedAt) })
	decided, failedJob := false, ""
	for _, p := range pipelines {
		at := deliveryTimestamp(p.UpdatedAt)
		if decided && p.Status != "success" || p.Ref != branch || p.SHA != sha || p.ID <= 0 || at == "" {
			continue
		}
		var jobs []struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
			URL    string `json:"web_url"`
		}
		if err := readGitLabDelivery(ctx, read, "pipeline_jobs", map[string]string{"pipeline_id": strconv.FormatInt(p.ID, 10)}, &jobs); err != nil {
			return nil, "", err
		}
		observed := make(map[string]int64, len(required))
		unfinished := false
		newest := !decided
		for _, job := range jobs {
			if !slices.Contains(required, job.Name) {
				continue
			}
			decided = true
			if newest && job.Status == "failed" {
				failedJob = firstString(job.URL, job.Name)
			}
			if job.Status != "success" || job.ID <= 0 {
				unfinished = true
				continue
			}
			observed[job.Name] = job.ID
		}
		if p.Status == "success" && !unfinished && len(observed) == len(required) {
			return &gitLabInstallation{Branch: branch, SHA: sha, Pipeline: p.ID, Jobs: observed, At: at}, failedJob, nil
		}
	}
	return nil, failedJob, nil
}

// The probe gets no provider credential. Check each resolved address before
// dialing it and never follow redirects.
var gitLabHealthClient = obs.Client("gitlab", &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
			endpoint, err := netip.ParseAddrPort(address)
			if err != nil || !publicGitLabHealthAddr(endpoint.Addr().Unmap()) {
				return errors.New("GitLab deployment health endpoint has a non-public address")
			}
			return nil
		}}).DialContext,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
})

func gitLabHealthSHA(ctx context.Context, target string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", errors.New("invalid GitLab deployment health URL")
	}
	req.Header.Set("Cache-Control", "no-cache")
	res, err := gitLabHealthClient.Do(req)
	if err != nil {
		return "", errors.New("GitLab deployment health endpoint unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitLab deployment health endpoint returned HTTP %d", res.StatusCode)
	}
	var health struct {
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&health); err != nil {
		return "", errors.New("GitLab deployment health endpoint did not return the expected JSON")
	}
	return health.SHA, nil
}

var gitLabHealthSpecial = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
}
var gitLabHealthIPv6 = netip.MustParsePrefix("2000::/3")

func publicGitLabHealthAddr(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && (ip.Is4() || gitLabHealthIPv6.Contains(ip)) &&
		!slices.ContainsFunc(gitLabHealthSpecial, func(p netip.Prefix) bool { return p.Contains(ip) })
}

func gitLabMerge(pr deliveryMergedPR) bool {
	return pr.MergedAt != "" && strings.Contains(pr.URL, "/-/merge_requests/")
}

func applyGitLabInstallation(d *gitLabDeployment, pr deliveryMergedPR, installed *gitLabInstallation) deliveryMergedPR {
	if d == nil || pr.Stage == "ambiguous" || pr.Stage == "closed" || pr.RollbackConfirmed || !gitLabMerge(pr) {
		return pr
	}
	pr.Stage, pr.Delivered, pr.DeliveredAt, pr.GitLab = string(contract.DeliveryStageInstalling), false, "", nil
	if installed != nil {
		pr.gitLabSeen, pr.gitLabRolledBack, pr.GitLabFailedJob = true, installed.RolledBack, installed.FailedJob
	}
	if installed != nil && installed.Policy == d.policyKey() && installed.Pipeline > 0 &&
		validCommitSHA(installed.SHA) && installed.Branch != "" && (d.Branch == "" || d.Branch == installed.Branch) &&
		(d.HealthURL == "" || installed.HealthSHA == installed.SHA) &&
		!slices.ContainsFunc(d.DeployJobs, func(job string) bool { return installed.Jobs[job] <= 0 }) {
		at, atErr := time.Parse(time.RFC3339Nano, installed.At)
		merged, mergeErr := time.Parse(time.RFC3339Nano, pr.MergedAt)
		if atErr == nil && mergeErr == nil && !at.Before(merged) {
			pr.Stage, pr.Delivered, pr.DeliveredAt, pr.GitLab = string(contract.DeliveryStageInstalled), true, installed.At, installed
		}
	}
	return pr
}

func scopedRetainedDelivery(q *Request, row db.TaskDeliveryResult) (deliveryMergedPR, error) {
	pr, err := retainedDelivery(row)
	if err != nil {
		return pr, err
	}
	if read, ok := q.forgeReads[proofForgeChange(row, pr)]; ok && read.err == nil && read.pr.Stage == "closed" && openRecoveryDeliveryStage(contract.DeliveryStage(pr.Stage)) {
		return read.pr, nil // read just now for this write, which stores it (retainClosedProof)
	}
	if !gitLabMerge(pr) {
		return pr, nil
	}
	d, err := parseGitLabDeployment(projectSettingsOf(q, deref(row.ProjectID))["delivery"])
	if err != nil {
		return pr, err
	}
	return applyGitLabInstallation(d, pr, pr.GitLab), nil
}

// shownDelivery is scopedRetainedDelivery for a view of the task. The observer reads no accepted task again, so a deploy
// setting changed after the acceptance leaves the installation it was accepted on. An open task follows the setting.
func shownDelivery(q *Request, t db.Task, row db.TaskDeliveryResult) (deliveryMergedPR, error) {
	pr, err := scopedRetainedDelivery(q, row)
	if err != nil || pr.Delivered || t.AcceptedAt == nil || !gitLabMerge(pr) {
		return pr, err
	}
	recorded, err := retainedDelivery(row)
	if err == nil && taskDeliveryInstalled(recorded) {
		return recorded, nil
	}
	return pr, err
}

func readLinkedGitLabRequests(ctx context.Context, read gitLabDeliveryRead, host, repo string,
	linked, blockers []int64, merged []deliveryMergedPR, changes map[int64]deliveryRevision, observedHeads map[int64]linkedHead,
	needProjectStatus bool,
) []deliveryMergedPR {
	seen := map[int64]bool{}
	for _, mr := range merged {
		seen[mr.Number] = true
	}
	var found []glMR
	var closed, openRequests []deliveryMergedPR
	for _, id := range linked {
		revision, open := changes[id]
		known := seen[id] || open && (!slices.Contains(blockers, id) || revision.Closed || revision.Pipeline != nil)
		if known && !needProjectStatus {
			continue
		}
		var mr glMR
		var startedAt, readAt time.Time
		readCtx := context.WithValue(ctx, forgeStartedAtKey{}, &startedAt)
		readCtx = context.WithValue(readCtx, forgeReadAtKey{}, &readAt)
		if err := readGitLabDelivery(readCtx, read, "delivery_mr", map[string]string{"mr_iid": strconv.FormatInt(id, 10)}, &mr); err != nil {
			continue
		}
		if mr.IID != id || mr.WebURL != fmt.Sprintf("https://%s/%s/-/merge_requests/%d", host, repo, id) {
			continue
		}
		if observedHeads != nil && (mr.State == "merged" || mr.State == "opened" || mr.State == "closed") {
			observation := linkedHead{Head: mr.SHA, State: mr.State, StartedAt: startedAt, ReadAt: readAt}
			if mr.State == "merged" {
				observation.MergedAt = deliveryTimestamp(deref(mr.MergedAt))
			}
			observedHeads[id] = observation
		}
		// The repository lists or an earlier linked project can settle
		// repository-wide work without furnishing this project's status.
		// Preserve the scoped observation and leave reconciled work alone.
		if known {
			continue
		}
		switch mr.State {
		case "merged":
			found = append(found, mr)
		case "opened":
			if !open && validCommitSHA(mr.SHA) {
				openRequests = append(openRequests, deliveryMergedPR{Repo: repo, Number: id, URL: mr.WebURL,
					Branch: mr.SourceBranch, HeadSHA: mr.SHA, Stage: string(contract.DeliveryStagePrOpen),
					OpenedAt: deliveryTimestamp(mr.CreatedAt), linkedStartedAt: startedAt, linkedReadAt: readAt})
			}
			if open && revision.Head == mr.SHA && revision.Branch == mr.SourceBranch {
				revision.Pipeline = mr.HeadPipeline
				changes[id] = revision
			}
		case "closed":
			// Every linked request read here reports its closure, as the GitHub closed list does. Without it a
			// task keeps the stage last seen in the open list, such as pr_ci for a request a review replan closed.
			closed = append(closed, deliveryMergedPR{Repo: repo, Number: id, URL: mr.WebURL,
				Branch: mr.SourceBranch, HeadSHA: mr.SHA, Stage: "closed", ClosedAt: deliveryTimestamp(mr.ClosedAt), linkedStartedAt: startedAt, linkedReadAt: readAt})
		}
	}
	_, observed := gitlabDeliveryStages("", host, repo, glRepo{merged: found}, time.Now())
	return append(append(observed, closed...), openRequests...)
}

func gitLabInstallationCandidates(ctx context.Context, a *App, project string, candidates []deliveryMergedPR) ([]deliveryMergedPR, error) {
	var out []deliveryMergedPR
	if len(candidates) == 0 {
		return nil, nil
	}
	err := a.store.Read(ctx, nil, func(q *Request) error {
		matches, err := findTaskDeliveryMatches(q, candidates)
		if err != nil {
			return err
		}
		for _, match := range matches {
			if match.projectID == project && match.pr.Delivered {
				out = append(out, match.pr)
			}
		}
		fixes, err := linkedProblemLandings(q, []string{project}, candidates)
		if err != nil {
			return err
		}
		for _, pr := range candidates {
			if slices.ContainsFunc(fixes, func(fix db.TaskLandedProblemsRow) bool { return fix.Work == pr.URL }) {
				out = append(out, pr)
			}
		}
		return nil
	})
	return out, err
}

func gitLabNeedsRebase(status string) bool {
	return status == "need_rebase" || status == "conflict"
}

func taskGitLabInstallationPending(q *Request, taskID string) (bool, error) {
	row, err := q.db().TaskDeliveryProof(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	pr, err := scopedRetainedDelivery(q, row)
	return gitLabMerge(pr) && pr.Stage == string(contract.DeliveryStageInstalling), err
}

// gitLabPublication: the head and branch of a task's current managed publication of a merge request.
type gitLabPublication struct{ Head, Branch string }

type glMRVersion struct {
	ID            int64      `json:"id"`
	State         string     `json:"state"` // "collected" when GitLab holds the whole diff; overflow and others do not
	HeadCommitSHA string     `json:"head_commit_sha"`
	BaseCommitSHA string     `json:"base_commit_sha"`
	Diffs         []glMRDiff `json:"diffs"`
}

type glMRDiff struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	AMode       string `json:"a_mode"`
	BMode       string `json:"b_mode"`
	Diff        string `json:"diff"`
	NewFile     bool   `json:"new_file"`
	RenamedFile bool   `json:"renamed_file"`
	DeletedFile bool   `json:"deleted_file"`
	TooLarge    bool   `json:"too_large"`
	Collapsed   bool   `json:"collapsed"`
}

// gitLabPatchCache keeps settled comparisons: both versions are immutable once GitLab records them.
var gitLabPatchCache sync.Map // host/repo!number:published:merged -> gitLabPatchResult

type gitLabPatchResult struct {
	same   bool
	reason string
}

// markGitLabRebasedPatches compares each merge whose head moved from the task's current publication on the same
// branch with that publication. A rebase as GitLab merges (fast-forward with no merge commit) keeps the reviewed
// patch; any other change of content does not. A read failure leaves the merge undecided until the next pass.
func markGitLabRebasedPatches(ctx context.Context, read gitLabDeliveryRead, host, repo string,
	published map[int64]gitLabPublication, prs []deliveryMergedPR,
) error {
	var errs error
	for i := range prs {
		pr := &prs[i]
		pub, ok := published[pr.Number]
		if !ok || !gitLabMerge(*pr) || pr.Branch == "" || pr.Branch != pub.Branch || !validCommitSHA(pub.Head) ||
			!validCommitSHA(pr.HeadSHA) || strings.EqualFold(pr.HeadSHA, pub.Head) || pr.gitLabPatchFrom != "" {
			continue
		}
		key := fmt.Sprintf("%s/%s!%d:%s:%s", strings.ToLower(host), strings.ToLower(repo), pr.Number, pub.Head, pr.HeadSHA)
		cached, ok := gitLabPatchCache.Load(key)
		if !ok {
			same, reason, err := gitLabRebasedPatch(ctx, read, pr.Number, pub.Head, pr.HeadSHA)
			if err != nil {
				errs = errors.Join(errs, err)
				continue
			}
			cached = gitLabPatchResult{same, reason}
			gitLabPatchCache.Store(key, cached)
		}
		r := cached.(gitLabPatchResult)
		pr.gitLabPatchFrom, pr.gitLabPatchSame, pr.gitLabPatchReason = pub.Head, r.same, r.reason
	}
	return errs
}

// gitLabRebasedPatch reports whether the merge request versions at the two heads carry the same patch:
// each version's diff against its own base, ignoring only hunk positions and index lines.
func gitLabRebasedPatch(ctx context.Context, read gitLabDeliveryRead, number int64, published, merged string) (bool, string, error) {
	iid := strconv.FormatInt(number, 10)
	var versions []glMRVersion
	if err := readGitLabDelivery(ctx, read, "delivery_mr_versions", map[string]string{"mr_iid": iid}, &versions); err != nil {
		return false, "", err
	}
	ids := map[string]int64{}
	for _, v := range versions {
		head := strings.ToLower(v.HeadCommitSHA)
		if _, seen := ids[head]; !seen || v.ID > ids[head] {
			ids[head] = v.ID
		}
	}
	var patches [2]string
	for i, head := range []string{published, merged} {
		id, ok := ids[strings.ToLower(head)]
		if !ok {
			return false, "GitLab records no merge request version at " + head, nil
		}
		var v glMRVersion
		if err := readGitLabDelivery(ctx, read, "delivery_mr_version", map[string]string{"mr_iid": iid, "version_id": strconv.FormatInt(id, 10)}, &v); err != nil {
			return false, "", err
		}
		if v.ID != id || !strings.EqualFold(v.HeadCommitSHA, head) {
			return false, "", fmt.Errorf("GitLab returned another merge request version for %s", head)
		}
		patch, ok := gitLabPatchID(v)
		if !ok || v.State != "collected" {
			return false, "GitLab truncated the diff at " + head, nil
		}
		patches[i] = patch
	}
	if patches[0] != patches[1] {
		return false, "the merged patch differs from the published patch", nil
	}
	return true, "", nil
}

// gitLabPatchID normalizes a version's diff: files in path order, hunk positions and index lines dropped,
// every removed, added and context line kept verbatim. A truncated diff cannot be compared.
func gitLabPatchID(v glMRVersion) (string, bool) {
	diffs := slices.Clone(v.Diffs)
	slices.SortFunc(diffs, func(a, b glMRDiff) int {
		return strings.Compare(a.OldPath+"\x00"+a.NewPath, b.OldPath+"\x00"+b.NewPath)
	})
	var b strings.Builder
	for _, d := range diffs {
		if d.TooLarge || d.Collapsed {
			return "", false
		}
		fmt.Fprintf(&b, "file %q %q %s %s %t %t %t\n", d.OldPath, d.NewPath, d.AMode, d.BMode, d.NewFile, d.RenamedFile, d.DeletedFile)
		for _, line := range strings.Split(d.Diff, "\n") {
			if strings.HasPrefix(line, "@@") {
				b.WriteString("@@\n")
				continue
			}
			if strings.HasPrefix(line, "index ") {
				continue // Blob ids change with any rebase.
			}
			b.WriteString(line) // Content and whitespace count: a re-indent is a different patch.
			b.WriteByte('\n')
		}
	}
	return b.String(), true
}
