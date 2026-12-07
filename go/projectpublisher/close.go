package projectpublisher

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"fleet/contract"
)

const ClosePR = "close_pr"

// ForgeAPI uses the credential and fixed provider origin of the selected publishing route.
type ForgeAPI func(method, path string, payload, out any) error

func ManagedCloseBranch(branch, prefix, base string) bool {
	suffix, ok := strings.CutPrefix(branch, prefix+"/")
	return prefix != "" && ok && suffix != "" && branch != base &&
		!strings.Contains(branch, "..") && !strings.Contains(branch, "//") &&
		!strings.HasSuffix(branch, "/") && !strings.ContainsAny(branch, " ~^:?*[\\") &&
		strings.IndexFunc(branch, func(r rune) bool { return r < 32 || r == 127 }) == -1
}

type retirementRepository struct {
	ID      int64  `json:"id"`
	Default string `json:"default_branch"`
}

type retirementPull struct {
	Number int64  `json:"number"`
	URL    string `json:"html_url"`
	State  string `json:"state"`
	Merged *bool  `json:"merged"`
	Head   struct {
		Ref  string               `json:"ref"`
		SHA  string               `json:"sha"`
		Repo retirementRepository `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string               `json:"ref"`
		Repo retirementRepository `json:"repo"`
	} `json:"base"`
}

type retirementMR struct {
	Number        int64  `json:"iid"`
	URL           string `json:"web_url"`
	State         string `json:"state"`
	SourceProject int64  `json:"source_project_id"`
	TargetProject int64  `json:"target_project_id"`
	Source        string `json:"source_branch"`
	Target        string `json:"target_branch"`
	SHA           string `json:"sha"`
}

type retirementBranch struct {
	Name      string `json:"name"`
	Protected *bool  `json:"protected"`
	Default   bool   `json:"default"`
	Commit    struct {
		SHA string `json:"sha"`
		ID  string `json:"id"`
	} `json:"commit"`
}

// CloseManagedPR closes the exact open request before removing its head under a Git lease.
// A request observed closed at entry grants no authority for a new mutation.
func CloseManagedPR(ref contract.RepoRef, op Operation, api ForgeAPI, deleteBranch func(branch, head string) error) (map[string]any, error) {
	if (ref.Provider != "github" && ref.Provider != "gitlab") || op.Number <= 0 || op.Base == "" || !validSHA(op.Head) || !ManagedCloseBranch(op.Branch, op.Prefix, op.Base) {
		return nil, errors.New("close_pr requires a request number and exact head on a managed branch")
	}
	number := strconv.FormatInt(op.Number, 10)
	repoEndpoint := "/repos/" + ref.Slug
	if ref.Provider == "gitlab" {
		repoEndpoint = "/projects/" + url.PathEscape(ref.Slug)
	}
	var repo retirementRepository
	if err := api(http.MethodGet, repoEndpoint, nil, &repo); err != nil {
		return nil, err
	}
	if repo.ID <= 0 || repo.Default == "" || op.Branch == repo.Default {
		return nil, errors.New("close_pr cannot verify a non-default head branch")
	}

	readRequest := func(method string) (state, requestURL string, err error) {
		switch ref.Provider {
		case "github":
			var body any
			if method == http.MethodPatch {
				body = map[string]string{"state": "closed"}
			}
			var pr retirementPull
			if err := api(method, repoEndpoint+"/pulls/"+number, body, &pr); err != nil {
				return "", "", err
			}
			if pr.Number != op.Number || pr.Head.Repo.ID != repo.ID || pr.Base.Repo.ID != repo.ID ||
				pr.Head.Ref != op.Branch || pr.Base.Ref != op.Base || pr.Head.SHA != op.Head || pr.Merged == nil ||
				pr.URL != "https://"+ref.Host+"/"+ref.Slug+"/pull/"+number {
				return "", "", errors.New("close_pr pull request binding changed or is unverified")
			}
			if *pr.Merged {
				return "merged", pr.URL, nil
			}
			return pr.State, pr.URL, nil
		case "gitlab":
			var body any
			if method == http.MethodPatch {
				method = http.MethodPut
				body = map[string]string{"state_event": "close"}
			}
			var mr retirementMR
			if err := api(method, repoEndpoint+"/merge_requests/"+number, body, &mr); err != nil {
				return "", "", err
			}
			if mr.Number != op.Number || mr.SourceProject != repo.ID || mr.TargetProject != repo.ID ||
				mr.Source != op.Branch || mr.Target != op.Base || mr.SHA != op.Head ||
				mr.URL != "https://"+ref.Host+"/"+ref.Slug+"/-/merge_requests/"+number {
				return "", "", errors.New("close_pr merge request binding changed or is unverified")
			}
			if mr.State == "opened" {
				mr.State = "open"
			}
			return mr.State, mr.URL, nil
		default:
			return "", "", errors.New("close_pr provider unsupported")
		}
	}

	state, requestURL, err := readRequest(http.MethodGet)
	if err != nil {
		return nil, err
	}
	if state != "open" && state != "closed" {
		return nil, errors.New("close_pr requires an open or already closed unmerged request")
	}
	branchEndpoint := repoEndpoint + "/branches/" + url.PathEscape(op.Branch)
	kind, commentEndpoint := "pull_request", repoEndpoint+"/issues/"+number+"/comments"
	if ref.Provider == "gitlab" {
		branchEndpoint = repoEndpoint + "/repository/branches/" + url.PathEscape(op.Branch)
		kind, commentEndpoint = "merge_request", repoEndpoint+"/merge_requests/"+number+"/notes"
	}
	branchAbsent := func(fenceHead bool) (bool, error) {
		var branch retirementBranch
		if err := api(http.MethodGet, branchEndpoint, nil, &branch); err != nil {
			if err.Error() == "publisher-provider-http-404" {
				return true, nil
			}
			return false, err
		}
		if branch.Name != op.Branch || branch.Protected == nil || *branch.Protected || branch.Default {
			return false, errors.New("close_pr branch protection or identity check refused")
		}
		if ref.Provider == "gitlab" {
			branch.Commit.SHA = branch.Commit.ID
		}
		if fenceHead && branch.Commit.SHA != op.Head {
			return false, errors.New("close_pr branch head changed")
		}
		return false, nil
	}

	alreadyClosed := state == "closed"
	absent, err := branchAbsent(!alreadyClosed)
	if err != nil {
		return nil, err
	}
	if !alreadyClosed {
		// Recheck the live request after the branch preflight, before any write.
		state, _, err = readRequest(http.MethodGet)
		if err != nil {
			return nil, err
		}
		if state == "closed" {
			alreadyClosed = true
			absent, err = branchAbsent(false)
			if err != nil {
				return nil, err
			}
		} else if state != "open" {
			return nil, errors.New("close_pr request changed before close")
		}
	}
	if !alreadyClosed {
		state, _, err = readRequest(http.MethodPatch)
		if err != nil || state != "closed" {
			return nil, fmt.Errorf("close_pr outcome unconfirmed: state %q: %v", state, err)
		}
		absent, err = branchAbsent(true)
		if err == nil && !absent {
			state, _, err = readRequest(http.MethodGet)
			if err != nil || state != "closed" {
				return nil, errors.New("close_pr request changed after close; branch was left in place")
			}
			// Read back even if the push failed: the ref may already have disappeared.
			deleteErr := deleteBranch(op.Branch, op.Head)
			absent, err = branchAbsent(true)
			if err == nil && !absent {
				err = fmt.Errorf("head branch still exists: %v", deleteErr)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("close_pr closed the request, but branch removal is unconfirmed: %w", err)
		}
		if strings.TrimSpace(op.Body) != "" {
			if err := api(http.MethodPost, commentEndpoint, map[string]string{"body": op.Body}, nil); err != nil {
				return nil, fmt.Errorf("close_pr closed the request and removed the branch, but the comment is unconfirmed: %w", err)
			}
		}
	}
	return map[string]any{
		"action": ClosePR, "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug,
		"kind": kind, "number": op.Number, "url": requestURL, "branch": op.Branch,
		"headSha": op.Head, "state": "CLOSED", "alreadyClosed": alreadyClosed, "branchAbsent": absent,
	}, nil
}

// DeleteBranchArgs leases deletion against the exact head from the provider observation.
func DeleteBranchArgs(branch, head, remote string) []string {
	ref := "refs/heads/" + branch
	return []string{"push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease=" + ref + ":" + head, "--", remote, ":" + ref}
}
