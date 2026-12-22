package main

import (
	"strings"
	"testing"

	"fleet/coordinator/db"
)

// Requirement: T-FLT-783 — deliverySuppliesResult accepts plain GitHub PR phrases (optionally naming pr.Repo)
// so a merged and installed PR settles the task without a separate work report, while free-text destinations
// asking for extra evidence still require a report.
// Risk: GitHub phrases like "Merged pull request in taskqorg/fleet." fail to clear requireReport and open the
// "finished without a successful work report" Problem, or an overly loose matcher drops report requirements.
func TestDeliverySuppliesResultGitHubPhrases(t *testing.T) {
	pr := deliveryMergedPR{
		Repo:   "taskqorg/fleet",
		Number: 783,
		URL:    "https://github.com/taskqorg/fleet/pull/783",
	}
	dottedPR := deliveryMergedPR{
		Repo:   "org/service.api",
		Number: 12,
		URL:    "https://github.com/org/service.api/pull/12",
	}
	gitlabPR := deliveryMergedPR{
		Repo:   "group/service",
		Number: 42,
		URL:    "https://gitlab.example/group/service/-/merge_requests/42",
		GitLab: &gitLabInstallation{},
	}
	gitlabMergeOnlyPR := deliveryMergedPR{
		Repo:             "group/service",
		Number:           43,
		URL:              "https://gitlab.example/group/service/-/merge_requests/43",
		Delivered:        true,
		gitLabExactMerge: true,
	}

	cases := []struct {
		name string
		dest string
		pr   deliveryMergedPR
		reqs []byte
		want bool
	}{
		{name: "empty", dest: "", pr: pr, want: true},
		{name: "exact URL", dest: pr.URL, pr: pr, want: true},
		{name: "explicit repo ref", dest: "taskqorg/fleet#783", pr: pr, want: true},
		{name: "explicit repo ref with period", dest: "taskqorg/fleet#783.", pr: pr, want: true},
		{name: "embedded repo ref with extra evidence", dest: "taskqorg/fleet#783 and retained verification evidence", pr: pr, want: false},
		{name: "embedded PR URL with extra evidence", dest: pr.URL + " and retained verification evidence", pr: pr, want: false},
		{name: "bare pull request", dest: "pull request", pr: pr, want: true},
		{name: "bare PR uppercase", dest: "PR", pr: pr, want: true},
		{name: "pull request with period", dest: "Pull Request.", pr: pr, want: true},
		{name: "article pull request", dest: "a pull request", pr: pr, want: true},
		{name: "the PR", dest: "the PR", pr: pr, want: true},
		{name: "merged pull request in repo", dest: "Merged pull request in taskqorg/fleet.", pr: pr, want: true},
		{name: "reviewed pull request in repo case-insensitive", dest: "Reviewed pull request in TASKQORG/FLEET", pr: pr, want: true},
		{name: "merged PR on repo", dest: "A merged PR on taskqorg/fleet.", pr: pr, want: true},
		{name: "reviewed and merged pull request in repo", dest: "Reviewed and merged pull request in taskqorg/fleet", pr: pr, want: true},
		{name: "backticked repo", dest: "Merged pull request in `taskqorg/fleet`.", pr: pr, want: true},
		{name: "repo name containing period", dest: "Merged pull request in org/service.api.", pr: dottedPR, want: true},
		{name: "wrong repo", dest: "Merged pull request in taskqorg/other.", pr: pr, want: false},
		{name: "empty pr repo with named repo", dest: "Merged pull request in taskqorg/fleet.", pr: deliveryMergedPR{Number: 1}, want: false},
		{name: "PR and retained evidence", dest: "PR and retained evidence", pr: pr, want: false},
		{name: "deployed and verified", dest: "deployed and verified", pr: pr, want: false},
		{name: "merged PR plus extra evidence", dest: "Merged pull request in taskqorg/fleet and retained verification evidence", pr: pr, want: false},
		{name: "reviewed Fleet PR with scoped evidence", dest: "A reviewed Fleet PR with scoped evidence", pr: pr, want: false},
		{name: "visual live check destination", dest: "Fleet task and merged PR on taskqorg/fleet, with exact installed-release live check retained on the task", pr: pr, want: false},
		{name: "unknown completion requirement", dest: "Merged pull request in taskqorg/fleet.", pr: pr, reqs: []byte(`{"customCheck":true}`), want: false},
		{name: "gitlab MR phrase still accepted", dest: "Reviewed merge request.", pr: gitlabPR, want: true},
		{name: "github phrase not matched on gitlab MR", dest: "Merged pull request in group/service.", pr: gitlabPR, want: false},
		{name: "gitlab merge-only MR accepts MR phrase", dest: "Reviewed merge request.", pr: gitlabMergeOnlyPR, want: true},
		{name: "github phrase not matched on gitlab merge-only MR", dest: "Merged pull request in group/service.", pr: gitlabMergeOnlyPR, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := tc.dest
			task := db.Task{
				ResultDestination:      &dest,
				CompletionRequirements: tc.reqs,
			}
			if got := deliverySuppliesResult(task, tc.pr); got != tc.want {
				t.Fatalf("deliverySuppliesResult(%q, repo=%q) = %v, want %v", tc.dest, tc.pr.Repo, got, tc.want)
			}
		})
	}
}

// A merge is a delivery's last stage only when the observer confirmed it as delivered. While a release, an
// installation or a deployment is still expected, or after a rollback, the merge accepts nothing.
func TestTaskDeliveryEndsAtMerge(t *testing.T) {
	base := deliveryMergedPR{Number: 7, Delivered: true, Stage: "merged", HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40),
		MergedAt: "2026-12-20T10:00:00Z", DeliveredAt: "2026-12-20T10:00:00Z"}
	for name, tc := range map[string]struct {
		change func(*deliveryMergedPR)
		want   bool
	}{
		"confirmed merge":        {func(*deliveryMergedPR) {}, true},
		"release still expected": {func(pr *deliveryMergedPR) { pr.Delivered = false }, false},
		"installing":             {func(pr *deliveryMergedPR) { pr.Stage = "installing" }, false},
		"installed":              {func(pr *deliveryMergedPR) { pr.Stage = "installed" }, false},
		"rolled back":            {func(pr *deliveryMergedPR) { pr.RollbackConfirmed = true }, false},
		"unknown merge commit":   {func(pr *deliveryMergedPR) { pr.MergeSHA = "" }, false},
		"delivered before merge": {func(pr *deliveryMergedPR) { pr.DeliveredAt = "2026-12-20T09:59:59Z" }, false},
		"unknown delivery time":  {func(pr *deliveryMergedPR) { pr.DeliveredAt = "" }, false},
	} {
		pr := base
		tc.change(&pr)
		if got := taskDeliveryEndsAtMerge(pr); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

// A required original that is not stored blocks another run's result, unless that run stored one of the same name.
// A save refused for its name is owed under a valid name, so that a later save can supply it.
func TestUnstoredOriginal(t *testing.T) {
	proof := func(state string, required bool) []db.Artifact {
		return []db.Artifact{{Name: "proof.txt", State: state, Required: required}}
	}
	for name, tc := range map[string]struct {
		owed, replacements []db.Artifact
		want               bool
	}{
		"stored":                    {proof("stored", true), nil, false},
		"pending":                   {proof("pending", true), nil, true},
		"failed":                    {proof("failed", true), nil, true},
		"failed, not required":      {proof("failed", false), nil, false},
		"failed, replaced":          {proof("failed", true), proof("stored", true), false},
		"failed, other file stored": {proof("failed", true), []db.Artifact{{Name: "other.txt", State: "stored"}}, true},
	} {
		if got := unstoredOriginal(tc.owed, tc.replacements); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
	for refused, owed := range map[string]string{
		"proof//original.txt":              "proof/original.txt",
		"../proof.txt":                     "proof.txt",
		"..":                               "file",
		strings.Repeat("d", 1000) + ".txt": strings.Repeat("d", 996) + ".txt",
	} {
		name, err := checkName(savableName(refused))
		if _, refusal := checkName(refused); refusal == nil || err != nil || name != owed {
			t.Errorf("%q: owed as %q (%v), refused %v, want %q", refused, name, err, refusal, owed)
		}
	}
}
