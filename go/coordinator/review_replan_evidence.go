package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var replanDesignPath = regexp.MustCompile(`(?:^|[^A-Za-z0-9_./-])(docs/[A-Za-z0-9_-]+(?:/[A-Za-z0-9_-]+)*\.md)(?:$|[^A-Za-z0-9_./-])`)

type replanDiffFile struct {
	Filename         string `json:"filename"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Patch            string `json:"patch"`
	PreviousFilename string `json:"previous_filename"`
}

func reviewReplanForgeEvidence(q *Request, ref reviewConvergenceRefusal, brief string) (diffstat string, designs string, complete bool) {
	if ref.PRNumber == 0 || ref.PRProvider != "github" || !forgeSHAPattern.MatchString(ref.PRHead) {
		return "unknown (no supported exact-head PR comparison)", "Design document originals unavailable from this PR binding.", false
	}
	owner, repo, ok := strings.Cut(ref.PRRepo, "/")
	if !ok {
		return "unknown (repository binding unavailable)", "Design document originals unavailable from this PR binding.", false
	}
	ctx, cancel := context.WithTimeout(q.ctx(), 15*time.Second)
	defer cancel()
	read := func(tool string, params map[string]string) ([]byte, error) {
		params["owner"], params["repo"] = owner, repo
		return githubReadKeyed(ctx, q.app, ref.ProjectID, tool, params)
	}
	raw, err := read("pull_get", map[string]string{"number": strconv.FormatInt(ref.PRNumber, 10)})
	var pr struct {
		Head         struct{ SHA, Ref string }
		Base         struct{ SHA, Ref string }
		ChangedFiles int `json:"changed_files"`
	}
	if err != nil || json.Unmarshal(raw, &pr) != nil || pr.Head.SHA != ref.PRHead || pr.Head.Ref != ref.PRBranch || pr.Base.Ref == "" {
		return "unknown (exact PR could not be read)", "Design document originals unavailable from this PR binding.", false
	}
	raw, err = read("delivery_required_branch", map[string]string{"ref": pr.Base.Ref})
	var base struct{ Commit struct{ SHA string } }
	if err != nil || json.Unmarshal(raw, &base) != nil || !forgeSHAPattern.MatchString(base.Commit.SHA) {
		return "unknown (base branch could not be resolved)", "Design document originals unavailable from this PR binding.", false
	}
	raw, err = read("compare_commits", map[string]string{"base": base.Commit.SHA, "head": ref.PRHead})
	var cmp struct {
		MergeBase struct{ SHA string } `json:"merge_base_commit"`
		Files     []replanDiffFile
	}
	diffstat = "unknown (merge-base comparison unavailable)"
	if err == nil && json.Unmarshal(raw, &cmp) == nil && forgeSHAPattern.MatchString(cmp.MergeBase.SHA) && cmp.Files != nil {
		var b strings.Builder
		fmt.Fprintf(&b, "Merge base %s, candidate %s\n", cmp.MergeBase.SHA, ref.PRHead)
		for _, item := range cmp.Files {
			fmt.Fprintf(&b, "%s +%d -%d\n", item.Filename, item.Additions, item.Deletions)
		}
		complete = len(cmp.Files) == pr.ChangedFiles
		b.WriteString("\nCandidate diff:\n")
		for _, item := range cmp.Files {
			fmt.Fprintf(&b, "\n%s", item.Filename)
			if item.PreviousFilename != "" {
				fmt.Fprintf(&b, " (from %s)", item.PreviousFilename)
			}
			fmt.Fprintf(&b, "\n%s\n", item.Patch)
			if !completeReplanPatch(item) {
				complete = false
			}
		}
		if !complete {
			b.WriteString("Incomplete comparison; keeping the head cannot be verified.\n")
		}
		diffstat = b.String()
	}
	if forgeSHAPattern.MatchString(ref.FirstReviewedHead) && ref.FirstReviewedHead != ref.PRHead && cmp.Files != nil {
		earlier, err := read("compare_commits", map[string]string{"base": base.Commit.SHA, "head": ref.FirstReviewedHead})
		var first struct{ Files []replanDiffFile }
		if err == nil && json.Unmarshal(earlier, &first) == nil && first.Files != nil {
			diffstat += fmt.Sprintf("\nChanged lines against the same base: %d on the first reviewed head and %d on the candidate.\n",
				replanChangedLines(first.Files), replanChangedLines(cmp.Files))
		} else {
			diffstat += "\nChange growth: unknown (first reviewed comparison unavailable).\n"
		}
	}

	var paths []string
	source := brief + "\n" + ref.Theme
	for _, match := range replanDesignPath.FindAllStringSubmatch(source, -1) {
		if !slices.Contains(paths, match[1]) {
			paths = append(paths, match[1])
		}
	}
	var b strings.Builder
	for _, path := range paths {
		doc, err := read("review_replan_document", map[string]string{"path": path, "ref": base.Commit.SHA})
		fmt.Fprintf(&b, "\n## %s at %s\n\n", path, base.Commit.SHA)
		if err != nil {
			b.WriteString("Original unavailable.\n")
		} else {
			b.Write(doc)
			b.WriteByte('\n')
		}
	}
	return diffstat, b.String(), complete
}

func completeReplanPatch(file replanDiffFile) bool {
	additions, deletions := 0, 0
	for line := range strings.SplitSeq(file.Patch, "\n") {
		switch {
		case strings.HasPrefix(line, "+"):
			additions++
		case strings.HasPrefix(line, "-"):
			deletions++
		}
	}
	return additions == file.Additions && deletions == file.Deletions &&
		(file.Patch != "" || file.PreviousFilename != "")
}

func replanChangedLines(files []replanDiffFile) int {
	total := 0
	for _, file := range files {
		total += file.Additions + file.Deletions
	}
	return total
}
