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

type replanDesignReference struct {
	Path, Host, Repository, Revision string
	Linked                           bool
}

func replanDesignPaths(text string) []replanDesignReference {
	var refs []replanDesignReference
	for _, bounds := range replanDesignPath.FindAllStringIndex(text, -1) {
		start, end := bounds[0], bounds[1]
		if start > 0 && replanPathWord(text[start-1]) || end < len(text) && replanPathWord(text[end]) {
			continue
		}
		ref := replanDesignReference{Path: text[start:end]}
		token := strings.LastIndexAny(text[:start], " \t\r\n([<{\"'") + 1
		prefix := text[token:start]
		if strings.Contains(prefix, "://") || strings.HasPrefix(prefix, "/") {
			ref.Linked = true
			if u, err := url.Parse(prefix); err == nil && (u.Scheme == "https" || u.Scheme == "") && u.User == nil {
				path := strings.Trim(u.Path, "/")
				repo, revision, found := strings.Cut(path, "/-/blob/")
				if !found {
					repo, revision, found = strings.Cut(path, "/blob/")
				}
				if found {
					ref.Host, ref.Repository, ref.Revision = u.Host, repo, revision
				}
			}
		}
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs
}

func (d replanDesignReference) boundTo(ref reviewConvergenceRefusal) bool {
	return !d.Linked || strings.EqualFold(d.Host, ref.PRHost) &&
		strings.EqualFold(d.Repository, ref.PRRepo) && d.Revision != ""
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

func replanUnavailableDesigns(brief string) string {
	var b strings.Builder
	for _, design := range replanDesignPaths(brief) {
		fmt.Fprintf(&b, "\n## %s\n\nOriginal unavailable because the repository or revision was not verified.\n", design.Path)
	}
	return b.String()
}

func reviewReplanForgeEvidence(ctx context.Context, app *App, ref reviewConvergenceRefusal, brief string) replanForgeInputs {
	out := replanForgeInputs{Head: ref.PRHead, Brief: brief, Diffstat: "unknown (no exact-head PR comparison)",
		Designs: replanUnavailableDesigns(brief + "\n" + ref.Theme)}
	comparedHead := ref.PRNumber != 0 && forgeSHAPattern.MatchString(ref.PRHead)
	owner, repo, ok := strings.Cut(ref.PRRepo, "/")
	if !ok {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var cmp replanComparison
	var document func(string, string) ([]byte, error)
	var resolveRevision func(string) string
	switch ref.PRProvider {
	case "github":
		read := func(tool string, params map[string]string) ([]byte, error) {
			params["owner"], params["repo"] = owner, repo
			return githubReadKeyed(ctx, app, ref.ProjectID, tool, params)
		}
		if comparedHead {
			cmp = replanGitHubComparison(read, ref)
		}
		resolveRevision = func(revision string) string {
			raw, err := read("delivery_required_branch", map[string]string{"ref": revision})
			var branch struct{ Commit struct{ SHA string } }
			if err != nil || json.Unmarshal(raw, &branch) != nil {
				return ""
			}
			return branch.Commit.SHA
		}
		document = func(path, base string) ([]byte, error) {
			return read("review_replan_document", map[string]string{"path": path, "ref": base})
		}
	case "gitlab":
		read := func(tool string, params map[string]string) ([]byte, error) {
			params["project_id"] = url.PathEscape(ref.PRRepo)
			return readGitlab(ctx, app, ref.ProjectID, ref.PRHost, owner, "", tool, params, 0)
		}
		if comparedHead {
			cmp = replanGitLabComparison(read, ref)
		}
		resolveRevision = func(revision string) string {
			raw, err := read("delivery_branch", map[string]string{"branch": revision})
			var branch struct{ Commit struct{ ID string } }
			if err != nil || json.Unmarshal(raw, &branch) != nil {
				return ""
			}
			return branch.Commit.ID
		}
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
	for _, design := range replanDesignPaths(brief + "\n" + ref.Theme) {
		if !design.boundTo(ref) {
			fmt.Fprintf(&designs, "\n## %s\n\nOriginal unavailable for linked repository %s/%s at %s.\n",
				design.Path, design.Host, design.Repository, design.Revision)
			continue
		}
		revision := cmp.Base
		if revision == "" && !design.Linked && ref.PRBaseBranch != "" {
			revision = resolveRevision(ref.PRBaseBranch)
		}
		if design.Linked {
			revision = design.Revision
			if !forgeSHAPattern.MatchString(revision) {
				revision = resolveRevision(revision)
			}
		}
		if !forgeSHAPattern.MatchString(revision) {
			fmt.Fprintf(&designs, "\n## %s\n\nOriginal unavailable because the linked revision could not be resolved.\n", design.Path)
			continue
		}
		doc, err := document(design.Path, revision)
		fmt.Fprintf(&designs, "\n## %s at %s\n\n", design.Path, revision)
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

type replanHeadBinding struct {
	Provider, Host, Repo, Branch, Base, Head string
	Number                                   int64
}

func replanHeadBindingOf(rc reviewConvergenceData) replanHeadBinding {
	return replanHeadBinding{rc.PRProvider, rc.PRHost, rc.PRRepo, rc.PRBranch, rc.PRBaseBranch, rc.PRHead, rc.PRNumber}
}

type replanLiveHead struct {
	Binding  replanHeadBinding
	Observed bool
	Matches  bool
}

func reviewReplanObserveHead(ctx context.Context, app *App, project string, binding reviewConvergenceData) replanLiveHead {
	result := replanLiveHead{Binding: replanHeadBindingOf(binding)}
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
			result.Observed = pr.Number == binding.PRNumber && strings.EqualFold(pr.Base.Repo.FullName, binding.PRRepo)
			result.Matches = result.Observed && pr.State == "open" &&
				pr.Head.SHA == binding.PRHead && pr.Head.Ref == binding.PRBranch &&
				strings.EqualFold(pr.Head.Repo.FullName, binding.PRRepo) && pr.Base.Ref == binding.PRBaseBranch
		}
		if result.Matches {
			raw, err = readGitHubKeyed(ctx, app, project, "delivery_required_branch",
				map[string]string{"owner": owner, "repo": repo, "ref": binding.PRBranch}, 0)
			var branch struct {
				Name   string
				Commit struct{ SHA string }
			}
			result.Observed = err == nil && json.Unmarshal(raw, &branch) == nil &&
				branch.Name == binding.PRBranch && forgeSHAPattern.MatchString(branch.Commit.SHA)
			result.Matches = result.Observed && branch.Commit.SHA == binding.PRHead
		}
	case "gitlab":
		raw, err := readGitlab(ctx, app, project, binding.PRHost, owner, "", "delivery_mr",
			map[string]string{"project_id": url.PathEscape(binding.PRRepo), "mr_iid": number}, 0)
		var mr glMR
		if err == nil && json.Unmarshal(raw, &mr) == nil {
			result.Observed = mr.IID == binding.PRNumber && mr.TargetProjectID > 0
			result.Matches = result.Observed && mr.State == "opened" &&
				mr.SourceProjectID > 0 && mr.SourceProjectID == mr.TargetProjectID &&
				mr.SHA == binding.PRHead && mr.SourceBranch == binding.PRBranch && mr.TargetBranch == binding.PRBaseBranch
		}
		if result.Matches {
			raw, err = readGitlab(ctx, app, project, binding.PRHost, owner, "", "delivery_branch",
				map[string]string{"project_id": url.PathEscape(binding.PRRepo), "branch": binding.PRBranch}, 0)
			var branch struct {
				Name   string
				Commit struct{ ID string }
			}
			result.Observed = err == nil && json.Unmarshal(raw, &branch) == nil &&
				branch.Name == binding.PRBranch && forgeSHAPattern.MatchString(branch.Commit.ID)
			result.Matches = result.Observed && branch.Commit.ID == binding.PRHead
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
