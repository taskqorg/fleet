package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var replanDesignPath = regexp.MustCompile(`docs/[A-Za-z0-9_-]+(?:/[A-Za-z0-9_-]+)*\.md`)

func replanDesignPaths(text string) []string {
	var paths []string
	for _, bounds := range replanDesignPath.FindAllStringIndex(text, -1) {
		start, end := bounds[0], bounds[1]
		// A slash can introduce a path in a forge link. A letter, number,
		// dash or underscore continues the surrounding filename.
		if start > 0 && replanPathWord(text[start-1]) || end < len(text) && replanPathWord(text[end]) {
			continue
		}
		path := text[start:end]
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths
}

func replanPathWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

type replanDiffFile struct {
	Filename         string `json:"filename"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Patch            string `json:"patch"`
	PreviousFilename string `json:"previous_filename"`
}

type replanComparison struct {
	Base, MergeBase string
	Files           []replanDiffFile
	Complete        bool
}

type replanForgeInputs struct {
	Head, Brief, Diffstat, Designs string
	Complete                       bool
}

func reviewReplanForgeEvidence(ctx context.Context, app *App, ref reviewConvergenceRefusal, brief string) replanForgeInputs {
	out := replanForgeInputs{Head: ref.PRHead, Brief: brief, Diffstat: "unknown (no exact-head PR comparison)"}
	if ref.PRNumber == 0 || !forgeSHAPattern.MatchString(ref.PRHead) {
		return out
	}
	owner, repo, ok := strings.Cut(ref.PRRepo, "/")
	if !ok {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var cmp replanComparison
	var document func(string, string) ([]byte, error)
	switch ref.PRProvider {
	case "github":
		read := func(tool string, params map[string]string) ([]byte, error) {
			params["owner"], params["repo"] = owner, repo
			return githubReadKeyed(ctx, app, ref.ProjectID, tool, params)
		}
		cmp = replanGitHubComparison(read, ref)
		document = func(path, base string) ([]byte, error) {
			return read("review_replan_document", map[string]string{"path": path, "ref": base})
		}
	case "gitlab":
		read := func(tool string, params map[string]string) ([]byte, error) {
			params["project_id"] = url.PathEscape(ref.PRRepo)
			return readGitlab(ctx, app, ref.ProjectID, ref.PRHost, owner, "", tool, params, 0)
		}
		cmp = replanGitLabComparison(read, ref)
		document = func(path, base string) ([]byte, error) {
			return read("review_replan_document", map[string]string{"path": url.PathEscape(path), "ref": base})
		}
	default:
		return out
	}

	diffstat := "unknown (merge-base comparison unavailable)"
	if cmp.Files != nil {
		var b strings.Builder
		fmt.Fprintf(&b, "Merge base %s, candidate %s\n", cmp.MergeBase, ref.PRHead)
		for _, item := range cmp.Files {
			fmt.Fprintf(&b, "%s +%d -%d\n", item.Filename, item.Additions, item.Deletions)
		}
		b.WriteString("\nCandidate diff:\n")
		for _, item := range cmp.Files {
			fmt.Fprintf(&b, "\n%s", item.Filename)
			if item.PreviousFilename != "" {
				fmt.Fprintf(&b, " (from %s)", item.PreviousFilename)
			}
			fmt.Fprintf(&b, "\n%s\n", item.Patch)
			cmp.Complete = cmp.Complete && completeReplanPatch(item)
		}
		if !cmp.Complete {
			b.WriteString("Incomplete comparison. Keeping the head needs the complete diff.\n")
		}
		diffstat = b.String()
	}
	var designs strings.Builder
	for _, path := range replanDesignPaths(brief + "\n" + ref.Theme) {
		if cmp.Base == "" {
			fmt.Fprintf(&designs, "\n## %s\n\nOriginal unavailable because the base commit is unknown.\n", path)
			continue
		}
		doc, err := document(path, cmp.Base)
		fmt.Fprintf(&designs, "\n## %s at %s\n\n", path, cmp.Base)
		if err != nil {
			designs.WriteString("Original unavailable.\n")
		} else {
			designs.Write(doc)
			designs.WriteByte('\n')
		}
	}
	out.Diffstat, out.Designs, out.Complete = diffstat, designs.String(), cmp.Complete
	return out
}

type replanLiveHead struct {
	Binding reviewConvergenceData
	Matches bool
}

func reviewReplanObserveHead(ctx context.Context, app *App, project string, binding reviewConvergenceData) replanLiveHead {
	result := replanLiveHead{Binding: binding}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	owner, repo, ok := strings.Cut(binding.PRRepo, "/")
	if !ok {
		return result
	}
	number := strconv.FormatInt(binding.PRNumber, 10)
	switch binding.PRProvider {
	case "github":
		raw, err := readGitHubKeyed(ctx, app, project, "pull_get", map[string]string{"owner": owner, "repo": repo, "number": number}, 0)
		var pr ghPull
		if err == nil && json.Unmarshal(raw, &pr) == nil {
			result.Matches = pr.Number == binding.PRNumber && pr.State == "open" &&
				pr.Head.SHA == binding.PRHead && pr.Head.Ref == binding.PRBranch &&
				strings.EqualFold(pr.Head.Repo.FullName, binding.PRRepo) && pr.Base.Ref == binding.PRBaseBranch
		}
	case "gitlab":
		raw, err := readGitlab(ctx, app, project, binding.PRHost, owner, "", "delivery_mr",
			map[string]string{"project_id": url.PathEscape(binding.PRRepo), "mr_iid": number}, 0)
		var mr glMR
		if err == nil && json.Unmarshal(raw, &mr) == nil {
			result.Matches = mr.IID == binding.PRNumber && mr.State == "opened" &&
				mr.SourceProjectID > 0 && mr.SourceProjectID == mr.TargetProjectID &&
				mr.SHA == binding.PRHead && mr.SourceBranch == binding.PRBranch && mr.TargetBranch == binding.PRBaseBranch
		}
	}
	return result
}

func replanGitHubComparison(read func(string, map[string]string) ([]byte, error), ref reviewConvergenceRefusal) replanComparison {
	var out replanComparison
	raw, err := read("pull_get", map[string]string{"number": strconv.FormatInt(ref.PRNumber, 10)})
	var pr struct {
		Head         struct{ SHA, Ref string }
		Base         struct{ SHA, Ref string }
		ChangedFiles *int `json:"changed_files"`
	}
	if err != nil || json.Unmarshal(raw, &pr) != nil || pr.Head.SHA != ref.PRHead || pr.Head.Ref != ref.PRBranch || pr.Base.Ref == "" {
		return out
	}
	raw, err = read("delivery_required_branch", map[string]string{"ref": pr.Base.Ref})
	var base struct{ Commit struct{ SHA string } }
	if err != nil || json.Unmarshal(raw, &base) != nil || !forgeSHAPattern.MatchString(base.Commit.SHA) {
		return out
	}
	out.Base = base.Commit.SHA
	raw, err = read("compare_commits", map[string]string{"base": out.Base, "head": ref.PRHead})
	var cmp struct {
		MergeBase struct{ SHA string } `json:"merge_base_commit"`
		Files     []replanDiffFile
	}
	if err == nil && json.Unmarshal(raw, &cmp) == nil && forgeSHAPattern.MatchString(cmp.MergeBase.SHA) {
		out.MergeBase, out.Files = cmp.MergeBase.SHA, cmp.Files
		out.Complete = cmp.Files != nil && pr.ChangedFiles != nil && len(cmp.Files) == *pr.ChangedFiles
	}
	return out
}

func replanGitLabComparison(read func(string, map[string]string) ([]byte, error), ref reviewConvergenceRefusal) replanComparison {
	var out replanComparison
	raw, err := read("delivery_mr", map[string]string{"mr_iid": strconv.FormatInt(ref.PRNumber, 10)})
	var mr struct {
		glMR
		ChangesCount string `json:"changes_count"`
	}
	if err != nil || json.Unmarshal(raw, &mr) != nil || mr.SHA != ref.PRHead || mr.SourceBranch != ref.PRBranch ||
		mr.SourceProjectID <= 0 || mr.SourceProjectID != mr.TargetProjectID || mr.TargetBranch == "" {
		return out
	}
	raw, err = read("delivery_branch", map[string]string{"branch": mr.TargetBranch})
	var base struct{ Commit struct{ ID string } }
	if err != nil || json.Unmarshal(raw, &base) != nil || !forgeSHAPattern.MatchString(base.Commit.ID) {
		return out
	}
	out.Base = base.Commit.ID
	raw, err = read("delivery_merge_base", map[string]string{"merge": out.Base, "head": ref.PRHead})
	var ancestor struct{ ID string }
	if err != nil || json.Unmarshal(raw, &ancestor) != nil || !forgeSHAPattern.MatchString(ancestor.ID) {
		return out
	}
	raw, err = read("review_replan_compare", map[string]string{"base": ancestor.ID, "head": ref.PRHead})
	var cmp struct {
		Commit  struct{ ID string }
		Timeout bool `json:"compare_timeout"`
		Diffs   []struct {
			Patch     string `json:"diff"`
			Old       string `json:"old_path"`
			New       string `json:"new_path"`
			Collapsed bool
			TooLarge  bool `json:"too_large"`
		}
	}
	if err != nil || json.Unmarshal(raw, &cmp) != nil || cmp.Commit.ID != ref.PRHead || cmp.Diffs == nil {
		return out
	}
	expected, countErr := strconv.Atoi(mr.ChangesCount)
	out.MergeBase = ancestor.ID
	out.Complete = !cmp.Timeout && countErr == nil && expected == len(cmp.Diffs)
	out.Files = make([]replanDiffFile, 0, len(cmp.Diffs))
	for _, diff := range cmp.Diffs {
		additions, deletions := replanPatchLines(diff.Patch)
		item := replanDiffFile{Filename: diff.New, Patch: diff.Patch, Additions: additions, Deletions: deletions}
		if diff.Old != diff.New {
			item.PreviousFilename = diff.Old
		}
		out.Files = append(out.Files, item)
		out.Complete = out.Complete && !diff.Collapsed && !diff.TooLarge && diff.Patch != ""
	}
	return out
}

func completeReplanPatch(file replanDiffFile) bool {
	additions, deletions := replanPatchLines(file.Patch)
	return additions == file.Additions && deletions == file.Deletions &&
		(file.Patch != "" || file.PreviousFilename != "")
}

func replanPatchLines(patch string) (additions, deletions int) {
	for line := range strings.SplitSeq(patch, "\n") {
		switch {
		case strings.HasPrefix(line, "+"):
			additions++
		case strings.HasPrefix(line, "-"):
			deletions++
		}
	}
	return additions, deletions
}
