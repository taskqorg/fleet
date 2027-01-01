package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
	"fleet/projectpublisher"
)

// forgeRepo preserves the strict GitHub HTTPS remote parser used by legacy callers and boundary tests.
func forgeRepo(remote string) string {
	ref, ok := contract.ParseRepoRemote(remote, "github", "github.com")
	if !ok {
		return ""
	}
	return ref.Slug
}

// forgeContext is the project-publishing / project-forge server context built by the executor at launch.
type forgeContext struct {
	Repositories        string `json:"repositories"`
	CredentialHome      string `json:"credentialHome"`
	Provider            string `json:"provider,omitempty"`
	Host                string `json:"host,omitempty"`
	Repo                string `json:"repo"`
	Remote              string `json:"remote,omitempty"`
	Connection          string `json:"connection,omitempty"`
	ConnectionsDir      string `json:"connectionsDir,omitempty"`
	Base                string `json:"base"`
	Branch              string `json:"branch"`
	SessionBranch       string `json:"sessionBranch,omitempty"`
	Prefix              string `json:"prefix"`
	Number              int64  `json:"number,omitempty"`
	AutoMerge           bool   `json:"autoMerge"`
	MergeMethod         string `json:"mergeMethod"`
	StaleBaseDays       *int64 `json:"staleBaseDays,omitempty"`
	BranchUpdateMethod  string `json:"branchUpdateMethod,omitempty"`
	AuthorName          string `json:"authorName,omitempty"`
	AuthorEmail         string `json:"authorEmail,omitempty"`
	Workdir             string `json:"workdir"`
	Home                string `json:"home"`
	Store               string `json:"store"`
	GlabStore           string `json:"glabStore,omitempty"`
	HostId              string `json:"hostId,omitempty"`
	CommandId           string `json:"commandId,omitempty"`
	ExecutionId         string `json:"executionId,omitempty"`
	ProjectId           string `json:"projectId,omitempty"`
	RepoId              string `json:"repoId,omitempty"`
	Journal             string `json:"journal,omitempty"`
	ReadOnly            bool   `json:"readOnly,omitempty"`
	SkipWorktreeHead    bool   `json:"skipWorktreeHead,omitempty"`
	KeepBranch          bool   `json:"keepBranch,omitempty"`
	HygieneStep         string
	HygieneRequestState string
	HygieneRepositoryID int64
	ReportPublishing    bool `json:"reportPublishing,omitempty"`

	requestAppPublishing func(contract.PublishingAppRequest) (contract.PublishingAppReply, error)
	checkpointRetirement func(contract.PublishingRetirementRequest) (contract.PublishingRetirementReply, error)
	openPublishingPack   func() (io.ReadCloser, error)
	checkPublishingScope func(contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error)
	draftRebaseRead      bool
	// pushSource: the exact commit publish_draft read and records; the push sends this object, not HEAD resolved again.
	pushSource         string
	dryRun             bool // the readiness check: the push asks the forge and changes nothing
	mergeProbeDeadline time.Time
	privateWorkdir     string
	privateHead        string
	// prepare bounds the repository probe retry. An explicit readiness observation
	// also owns cancellation during each read-only subprocess, including auth.
	prepare     context.Context
	observation context.Context
}

func (ctx forgeContext) observationContext() context.Context {
	if ctx.observation != nil {
		return ctx.observation
	}
	return context.Background()
}

func resolveGlabStore(store string) string {
	if store == "" || !filepath.IsAbs(store) {
		return ""
	}
	if isFile(filepath.Join(store, "glab", "config.yml")) {
		return filepath.Join(store, "glab")
	}
	if isFile(filepath.Join(store, "config.yml")) {
		return store
	}
	return ""
}

func glabConfiguredHosts(store string) []string {
	dir := resolveGlabStore(store)
	if dir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.yml"))
	if err != nil {
		return nil
	}
	var hosts []string
	inHosts := false
	hostsIndent := -1
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if !inHosts {
			if trimmed == "hosts:" {
				inHosts = true
				hostsIndent = indent
			}
			continue
		}
		if indent <= hostsIndent {
			break
		}
		if strings.HasSuffix(trimmed, ":") && !strings.Contains(trimmed, " ") {
			h := strings.ToLower(strings.TrimSuffix(trimmed, ":"))
			if h != "" && !strings.ContainsAny(h, "/@\\") {
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}

func (ctx forgeContext) resolvedRef() (contract.RepoRef, bool) {
	provider := strings.ToLower(strings.TrimSpace(ctx.Provider))
	host := strings.ToLower(strings.TrimSpace(ctx.Host))
	if provider == "" {
		provider = "github"
	}
	if host == "" {
		if provider == "github" {
			host = "github.com"
		} else if provider == "gitlab" {
			host = "gitlab.com"
		}
	}
	if ctx.Remote != "" {
		return contract.ParseRepoRemote(ctx.Remote, provider, host)
	}
	if provider == "github" {
		if host == "github.com" {
			if ctx.Repo == "" || forgeRepo("https://github.com/"+ctx.Repo) != ctx.Repo {
				return contract.RepoRef{}, false
			}
			return contract.RepoRef{Provider: "github", Host: "github.com", Slug: ctx.Repo}, true
		}
		return contract.ParseRepoRemote("https://"+host+"/"+ctx.Repo+".git", "github", host)
	}
	return contract.ParseRepoRemote("https://"+host+"/"+ctx.Repo+".git", "gitlab", host)
}

func (ctx forgeContext) hasCredentialStore(provider string) bool {
	if !filepath.IsAbs(ctx.Store) {
		return false
	}
	if provider == "gitlab" {
		return ctx.GlabStore != "" && isFile(filepath.Join(ctx.GlabStore, "config.yml")) || resolveGlabStore(ctx.Store) != ""
	}
	return isFile(filepath.Join(ctx.Store, "hosts.yml"))
}

// forgeCommand reads only the explicitly connected host credential store; native HOME stays isolated.
func forgeCommand(ctx forgeContext, name string, args ...string) *exec.Cmd {
	c := obs.Command(name, args...).Cmd
	c.Dir = ctx.Workdir
	if c.Dir == "" {
		c.Dir = os.TempDir()
	}
	provider := strings.ToLower(strings.TrimSpace(ctx.Provider))
	if provider == "" {
		provider = "github"
	}
	host := strings.ToLower(strings.TrimSpace(ctx.Host))
	if provider == "gitlab" {
		if host == "" {
			host = "gitlab.com"
		}
		glabDir := ctx.GlabStore
		if glabDir == "" {
			glabDir = resolveGlabStore(ctx.Store)
		}
		c.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + ctx.Home,
			"GLAB_CONFIG_DIR=" + glabDir,
			"GITLAB_HOST=https://" + host,
			"GLAB_NO_PROMPT=1",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		}
		if token := forgeCredential(ctx, provider, host); token != "" {
			c.Env = append(c.Env, "GITLAB_TOKEN="+token)
		}
		return c
	}

	if host == "" {
		host = "github.com"
	}
	c.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + ctx.Home,
		"GH_CONFIG_DIR=" + ctx.Store,
		"GH_PROMPT_DISABLED=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	}
	if host != "github.com" {
		c.Env = append(c.Env, "GH_HOST="+host)
	}
	if token := forgeCredential(ctx, provider, host); token != "" {
		c.Env = append(c.Env, "GH_TOKEN="+token)
	}
	return c
}

func forgeCredential(ctx forgeContext, provider, host string) string {
	var credential *exec.Cmd
	if provider == "gitlab" {
		glabDir := ctx.GlabStore
		if glabDir == "" {
			glabDir = resolveGlabStore(ctx.Store)
		}
		// --host, not -h: glab 1.112 reads -h as --help and prints the usage on stdout with exit 0, which became a token
		// that the GitLab API refused (2026-11-26: no host reported GitLab publishing, a DAM turn waited unplaced).
		credential = obs.Command("glab", "config", "get", "token", "--host", host).Cmd
		credential.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + ctx.CredentialHome,
			"GLAB_CONFIG_DIR=" + glabDir,
			"GITLAB_HOST=https://" + host,
			"GLAB_NO_PROMPT=1",
		}
	} else {
		credential = obs.Command("gh", "auth", "token", "--hostname", host).Cmd
		credential.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + ctx.CredentialHome, "GH_CONFIG_DIR=" + ctx.Store, "GH_PROMPT_DISABLED=1"}
	}
	wait := ctx.forgeProbeWait()
	if wait <= 0 {
		return ""
	}
	token, err := boundedOutputContext(ctx.observationContext(), credential, wait)
	if err != nil {
		return ""
	}
	t := strings.TrimSpace(string(token))
	if strings.ContainsAny(t, " \t\r\n") {
		return "" // not a token (a usage text or a warning): the CLI falls back to its own config
	}
	return t
}

var ciLogsTool = M{
	"name":        "ci_logs",
	"description": "Read failed-job metadata, credential-redacted error windows, and the tail for a CI job on the granted execution branch's live head. The reply reports scan completeness and omitted evidence.",
	"inputSchema": M{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"expectedHeadSha", "jobId"},
		"properties": M{
			"expectedHeadSha": M{"type": "string", "pattern": "^[0-9a-f]{40}$"},
			"jobId":           M{"type": "integer", "minimum": 1},
		},
	},
	"annotations": M{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
}

var forgeTools = []any{
	ciLogsTool,
	M{
		"name":        "publish_draft",
		"description": "Push this execution branch to its granted project repository and open or reuse a draft pull request or merge request. Accepts a remote-head lease for supported legacy routes. Use project-publishing for rebasing an existing Fleet PR. Never merges.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []any{"title", "body"},
			"properties": M{
				"title":            M{"type": "string"},
				"body":             M{"type": "string"},
				"force_with_lease": M{"type": "string", "pattern": "^[0-9a-f]{40}$", "description": "Expected current remote branch commit (40 lowercase hex characters). Omit for a regular push."},
			},
		},
	},
	M{
		"name":        "delivery",
		"description": "Read this branch PR/MR checks/head/status, post exact-SHA code-review status with verified Fleet review evidence (head_sha, artifact_id, description), mark it ready, or enable project-authorized auto-merge through required checks. Use action=fetch to refresh origin/<branch> of this repository in your checkout when git fetch has no login. Independent review remains required.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []any{"action"},
			"properties": M{
				"action":      M{"type": "string", "enum": []any{"status", "code_review", "ready", "auto_merge", "fetch"}},
				"branch":      M{"type": "string", "description": "Branch of this repository for action=fetch, for example main."},
				"head_sha":    M{"type": "string", "description": "Full 40-character lowercase commit SHA for action=code_review."},
				"artifact_id": M{"type": "string", "description": "Stored Fleet review artifact ID referencing head_sha for action=code_review."},
				"description": M{"type": "string", "description": "Single-line review summary (<=140 chars) for action=code_review."},
			},
		},
	},
}

var ciRerunTool = M{
	"name":        "rerun_failed",
	"description": "Request one policy-granted retry for a verified transient PR-head CI failure. Keep the source execution active through dispatch and use ci_recovery to follow the durable record.",
	"inputSchema": M{"type": "object", "additionalProperties": false,
		"required": []string{"requestId", "number", "expectedHeadSha", "runId", "attempt", "reason"},
		"properties": M{"requestId": M{"type": "string"}, "number": M{"type": "integer"}, "expectedHeadSha": M{"type": "string"},
			"runId": M{"type": "integer"}, "attempt": M{"type": "integer"}, "reason": M{"type": "string"}}},
	"annotations": M{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true},
}

var ciRecoveryTool = M{
	"name":        "ci_recovery",
	"description": "Read this project's durable PR-head rerun ledger and worker handoff evidence. Does not dispatch CI.",
	"inputSchema": M{"type": "object", "additionalProperties": false, "properties": M{"expectedHeadSha": M{"type": "string"}}},
	"annotations": M{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
}

func hygienePublishingTool(name, description string) M {
	return M{
		"name": name, "description": description,
		"inputSchema": M{
			"type": "object", "additionalProperties": false,
			"required": []string{"requestId", "preview", "number", "branch", "expectedHeadSha"},
			"properties": M{
				"requestId": M{"type": "string"}, "preview": M{"type": "boolean"},
				"number": M{"type": "integer", "minimum": 1}, "branch": M{"type": "string"},
				"expectedHeadSha": M{"type": "string", "pattern": "^[0-9a-f]{40}$"},
			},
		},
	}
}

var publishingTools = []any{
	hygienePublishingTool("close_pr", "Preview and confirm closing an exact-head GitHub pull request. Closing keeps its branch."),
	hygienePublishingTool("close_mr", "Preview and confirm closing an exact-head GitLab merge request. Closing keeps its branch."),
	hygienePublishingTool("fleet_branches_cleanup", "Preview and confirm CAS removal of one published fleet/* branch after its request ends."),
	ciLogsTool, ciRerunTool, ciRecoveryTool,
	M{
		"name":        "capabilities",
		"description": "Read the bound repository publishing capabilities: provider (github or gitlab), host, repo, branch, baseBranch, mergeMethod, autoMerge, readOnly, and supported actions.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"properties":           M{},
		},
		"annotations": M{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
	},
	M{
		"name":        "publish_draft",
		"description": "Push this execution branch to its granted project repository and open or reuse a draft pull request (GitHub) or draft merge request (GitLab). For remote Fleet drafts, read status after a pending pack and resume the same request and exact head with packArtifactId. For rebase recovery, supply number and expectedRemoteHeadSha. In other repositories omit artifactId: Fleet can rebase your open draft or first convert your ready PR/MR with a confirmed conflict to draft, then you request review. For a ready PR in Fleet's own repository supply the stored passing review artifactId. To correct the description of your open request, supply replaces: nothing is pushed.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []any{"title", "body"},
			"properties": M{
				"requestId":             M{"type": "string"},
				"title":                 M{"type": "string"},
				"body":                  M{"type": "string"},
				"replaces":              M{"type": "string", "description": "One exact passage of the open request's live description. body then holds only the text to put in its place; the title and the rest stay. Refused when the passage is not there exactly once or a merge is requested."},
				"expectedHeadSha":       M{"type": "string"},
				"expectedRemoteHeadSha": M{"type": "string", "pattern": "^[0-9a-f]{40}$"},
				"number":                M{"type": "integer", "minimum": 1},
				"artifactId":            M{"type": "string"},
				"packArtifactId":        M{"type": "string", "description": "Existing pack for the same remote Fleet request, owning workspace and exact head. Publication requires a stored pack."},
				"sourceExecutionId":     M{"type": "string"},
			},
		},
	},
	M{
		"name":        "status",
		"description": "Read live PR/MR status, head SHA, checks/pipeline rollup, mergeability, auto-merge state and merge queue entry for this execution branch.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"properties": M{
				"expectedHeadSha": M{"type": "string"},
			},
		},
		"annotations": M{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
	},
	M{
		"name":        "record_code_review",
		"description": "Verify stored Fleet review evidence referencing exact expectedHeadSha, record audit provenance, and post and read back the code-review commit status on GitHub or GitLab.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []any{"expectedHeadSha", "artifactId", "description"},
			"properties": M{
				"requestId":         M{"type": "string"},
				"expectedHeadSha":   M{"type": "string"},
				"artifactId":        M{"type": "string"},
				"description":       M{"type": "string"},
				"sourceExecutionId": M{"type": "string"},
			},
		},
	},
	M{
		"name":        "mark_ready",
		"description": "Mark the draft PR/MR ready for review idempotently, fenced by optional expectedHeadSha.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"properties": M{
				"requestId":         M{"type": "string"},
				"expectedHeadSha":   M{"type": "string"},
				"releaseNow":        M{"type": "string", "pattern": "^P-[1-9][0-9]{0,11}$", "description": "Only Fleet's own repository: the number of the open Problem that this change repairs, as P-123. Puts the label release:now on the request, so its merge is released at once. The Problem must be older than the run that first published this change. If there is no Problem, or this work found it, leave the field out and say in your report that a person with full access must call publishing_release_start after the merge. Repeat the call to add the label to a request that is already ready."},
				"sourceExecutionId": M{"type": "string"},
			},
		},
	},
	M{
		"name":        "request_merge",
		"description": "Request project-authorized auto-merge / merge-when-pipeline-succeeds through required checks without admin bypass, fenced by optional expectedHeadSha.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"properties": M{
				"requestId":         M{"type": "string"},
				"expectedHeadSha":   M{"type": "string"},
				"mergeMethod":       M{"type": "string", "enum": []any{"squash", "merge", "rebase"}},
				"sourceExecutionId": M{"type": "string"},
			},
		},
	},
	M{
		"name":        "cancel_merge_request",
		"description": "Cancel an active auto-merge request, merge-when-pipeline-succeeds flag, or merge queue entry idempotently, fenced by optional expectedHeadSha.",
		"inputSchema": M{
			"type":                 "object",
			"additionalProperties": false,
			"properties": M{
				"requestId":         M{"type": "string"},
				"expectedHeadSha":   M{"type": "string"},
				"sourceExecutionId": M{"type": "string"},
			},
		},
	},
}

// forgeArgs are the arguments of legacy project-forge calls.
type forgeArgs struct {
	Title          *string `json:"title"`
	Body           *string `json:"body"`
	Action         string  `json:"action"`
	Branch         *string `json:"branch"`
	HeadSha        *string `json:"head_sha"`
	ArtifactId     *string `json:"artifact_id"`
	Description    *string `json:"description"`
	ForceWithLease *string `json:"force_with_lease"`
}

// publishingArgs are the unified arguments of project-publishing MCP tools.
type publishingArgs struct {
	RequestId             *string `json:"requestId"`
	Title                 *string `json:"title"`
	Body                  *string `json:"body"`
	Replaces              *string `json:"replaces"`
	ReleaseNow            *string `json:"releaseNow"`
	ExpectedHeadSha       *string `json:"expectedHeadSha"`
	ArtifactId            *string `json:"artifactId"`
	PackArtifactId        *string `json:"packArtifactId"`
	Description           *string `json:"description"`
	MergeMethod           *string `json:"mergeMethod"`
	SourceExecutionId     *string `json:"sourceExecutionId"`
	ExpectedRemoteHeadSha *string `json:"expectedRemoteHeadSha"`
	Number                *int64  `json:"number"`
	leaseSHA              string
}

// pubView normalizes a GitHub PR or GitLab MR for shared validation and replies.
type pubView struct {
	NodeID           string
	Number           int64
	URL              string
	Title            string
	IsDraft          bool
	State            string // "OPEN", "MERGED", "CLOSED"
	BaseRefName      string
	HeadRefOid       string
	HeadRefName      string
	Kind             string // "pull_request" or "merge_request"
	AutoMergeEnabled bool
	MergeQueued      bool
	Mergeable        string
	MergeStateStatus string
	ChecksState      string
	ReviewState      string
	GitHub           forgePRView
	QueueEnabled     *bool
	NoQueueAdmitted  bool
	Raw              any
}

type forgePR struct {
	HTMLURL jsonValue `json:"html_url"`
	Number  jsonValue `json:"number"`
}

type forgePRView struct {
	ID                string `json:"id"`
	Number            int64  `json:"number"`
	URL               string `json:"url"`
	Title             string `json:"title"`
	IsDraft           bool   `json:"isDraft"`
	State             string `json:"state"`
	BaseRefName       string `json:"baseRefName"`
	HeadRefOid        string `json:"headRefOid"`
	HeadRefName       string `json:"headRefName"`
	Mergeable         string `json:"mergeable"`
	MergeStateStatus  string `json:"mergeStateStatus"`
	AutoMergeRequest  any    `json:"autoMergeRequest"`
	IsCrossRepository *bool  `json:"isCrossRepository"`
	StatusCheckRollup []struct {
		Type         string `json:"__typename"`
		Name         string `json:"name"`
		Context      string `json:"context"`
		WorkflowName string `json:"workflowName"`
		Status       string `json:"status"`
		Conclusion   string `json:"conclusion"`
		State        string `json:"state"`
	} `json:"statusCheckRollup"`
}

type gitlabMRView struct {
	IID                       int64    `json:"iid"`
	WebURL                    string   `json:"web_url"`
	Title                     string   `json:"title"`
	Draft                     bool     `json:"draft"`
	WorkInProgress            bool     `json:"work_in_progress"`
	State                     string   `json:"state"`
	TargetBranch              string   `json:"target_branch"`
	SourceBranch              string   `json:"source_branch"`
	SHA                       string   `json:"sha"`
	SourceProjectID           int64    `json:"source_project_id"`
	TargetProjectID           int64    `json:"target_project_id"`
	MergeStatus               string   `json:"merge_status"`
	DetailedMergeStatus       string   `json:"detailed_merge_status"`
	HasConflicts              bool     `json:"has_conflicts"`
	Labels                    []string `json:"labels"`
	MergeWhenPipelineSucceeds bool     `json:"merge_when_pipeline_succeeds"`
	HeadPipeline              *struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
		WebURL string `json:"web_url"`
		SHA    string `json:"sha"`
	} `json:"head_pipeline"`
}

type forgeBranchRule struct {
	Type string `json:"type"`
}

type forgeGraphQLQueueReply struct {
	Errors []jsonValue `json:"errors"`
	Data   struct {
		Repository struct {
			PullRequest struct {
				ID                  string `json:"id"`
				HeadRefOid          string `json:"headRefOid"`
				BaseRefName         string `json:"baseRefName"`
				IsMergeQueueEnabled *bool  `json:"isMergeQueueEnabled"`
				AutoMergeRequest    *struct {
					EnabledAt string `json:"enabledAt"`
				} `json:"autoMergeRequest"`
				MergeQueueEntry *struct {
					ID       string `json:"id"`
					State    string `json:"state"`
					Position *int64 `json:"position"`
				} `json:"mergeQueueEntry"`
			} `json:"pullRequest"`
		} `json:"repository"`
	} `json:"data"`
}

type forgeCommitStatusView struct {
	SHA      string `json:"sha"`
	State    string `json:"state"`
	Statuses []struct {
		Context     string `json:"context"`
		State       string `json:"state"`
		Description string `json:"description"`
		TargetURL   string `json:"target_url"`
		UpdatedAt   string `json:"updated_at"`
		Creator     struct {
			Login string `json:"login"`
		} `json:"creator"`
	} `json:"statuses"`
}

type gitlabCommitStatus struct {
	Name        string `json:"name"`
	Context     string `json:"context"`
	Status      string `json:"status"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	UpdatedAt   string `json:"updated_at"`
	Author      struct {
		Username string `json:"username"`
	} `json:"author"`
}

func forgeRun(cmd *exec.Cmd) ([]byte, string, error) {
	return forgeRunFor(cmd, probeWait)
}

func forgeRunFor(cmd *exec.Cmd, wait time.Duration) ([]byte, string, error) {
	return forgeRunContext(context.Background(), cmd, wait)
}

func forgeRunContext(ctx context.Context, cmd *exec.Cmd, wait time.Duration) ([]byte, string, error) {
	if wait <= 0 {
		return nil, "", fmt.Errorf("forge observation deadline reached: %w", context.DeadlineExceeded)
	}
	var se bytes.Buffer
	cmd.Stderr = &se
	b, err := boundedOutputContext(ctx, cmd, wait)
	return b, se.String(), err
}

// forgeProbeRetryWait: the pause before the one retry of a failed repository probe.
const forgeProbeRetryWait = 2 * time.Second

// repositoryProbe reads the repository once more after a failure, so one provider or network blip does not fail
// run preparation. Each failure logs the exit code and the redacted end of stderr. Both attempts and the pause
// between them stay inside the preparation context: no attempt starts after it ends, each is cut at its deadline,
// and the retry is skipped when the deadline comes before it could start.
func repositoryProbe(ctx forgeContext, name string, args ...string) ([]byte, error) {
	prep := ctx.prepare
	if prep == nil {
		prep = context.Background()
	}
	for attempt := 1; ; attempt++ {
		if err := prep.Err(); err != nil {
			return nil, err
		}
		wait := ctx.forgeProbeWait()
		if d, ok := prep.Deadline(); ok {
			wait = min(wait, time.Until(d))
		}
		if wait <= 0 {
			return nil, context.DeadlineExceeded
		}
		var stderr tailBuf // capped: a noisy probe cannot grow the executor's memory
		cmd := forgeCommand(ctx, name, args...)
		cmd.Stderr = &stderr
		out, err := boundedOutputContext(ctx.observationContext(), cmd, wait)
		if ctx.observation != nil && ctx.observation.Err() != nil {
			return nil, ctx.observation.Err()
		}
		if err == nil {
			return out, nil
		}
		code := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		log.Printf("forge repository probe failed: %s attempt %d of 2, exit %d (%v), stderr: %s", name, attempt, code, err, probeStderrTail(stderr.String()))
		if attempt == 2 {
			return nil, err
		}
		if d, ok := prep.Deadline(); ok && time.Until(d) <= forgeProbeRetryWait {
			return nil, err
		}
		pause := time.NewTimer(forgeProbeRetryWait)
		select {
		case <-prep.Done():
			pause.Stop()
			return nil, err
		case <-pause.C:
		}
	}
}

// probeStderrTail: the last 300 bytes of a probe's stderr, whitespace collapsed and secrets redacted. Redaction runs
// before the cut, so a token cut in half no longer matches. A full buffer may have lost the start of its first line,
// and with it the prefix that marks a secret, so that line is dropped.
func probeStderrTail(stderr string) string {
	if len(stderr) >= tailBufSize {
		_, rest, _ := strings.Cut(stderr, "\n")
		stderr = rest
	}
	tail := strings.Join(strings.Fields(redactLine(stderr)), " ")
	if len(tail) > 300 {
		tail = tail[len(tail)-300:]
	}
	return tail
}

func forgeSanitizeErr(prefix, stderr string, err error) error {
	line, fallback := "", ""
	for _, raw := range strings.Split(stderr, "\n") {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		lower := strings.ToLower(t)
		if strings.Contains(lower, "ghp_") || strings.Contains(lower, "gho_") || strings.Contains(lower, "ghs_") ||
			strings.Contains(lower, "ghr_") || strings.Contains(lower, "ghu_") || strings.Contains(lower, "github_pat_") ||
			strings.Contains(lower, "glpat-") || strings.Contains(lower, "gloas-") || strings.Contains(lower, "glcbt-") ||
			strings.Contains(lower, "glrt-") || strings.Contains(lower, "gldt-") ||
			strings.Contains(lower, "private-token") || strings.Contains(lower, "job-token") ||
			strings.Contains(lower, "bearer ") {
			continue
		}
		if fallback == "" {
			fallback = t
		}
		if strings.HasPrefix(lower, "deprecation warning:") {
			continue
		}
		line = t
		break
	}
	if line == "" {
		line = fallback
	}
	if line == "" && err != nil {
		line = strings.TrimSpace(err.Error())
	}
	if len(line) > 200 {
		line = line[:200]
	}
	if line == "" {
		return errors.New(prefix + "; inspect status before retry")
	}
	return errors.New(prefix + ": " + line)
}

func validForgeHex40(s string) bool {
	return len(s) == 40 && onlyBytes(s, func(b byte) bool { return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') })
}

func validForgeArtifact(s string) bool {
	return s != "" && len(s) <= 200 && !strings.Contains(s, "..") && onlyBytes(s, func(b byte) bool { return alnum(b) || b == '-' || b == '_' || b == '.' })
}

func validForgeStatusDescription(s string) bool {
	if strings.TrimSpace(s) == "" || len(s) > 140 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func forgeVerifyBranchHead(ctx forgeContext, headSha string) error {
	if err := checkLivePrivatePublishingHead(ctx); err != nil {
		return err
	}
	current, err := boundedOutput(forgeCommand(ctx, "git", "symbolic-ref", "--short", "HEAD"), probeWait)
	if err != nil || strings.TrimSpace(string(current)) != ctx.Branch {
		return errors.New("execution branch changed")
	}
	if headSha != "" {
		rev, err := boundedOutput(forgeCommand(ctx, "git", "rev-parse", "HEAD"), probeWait)
		if err != nil || strings.TrimSpace(string(rev)) != headSha {
			return errors.New("local branch head does not match reviewed head_sha")
		}
	}
	return nil
}

// forgeLocalHead: the commit publish_draft pins as its push source, or "" when unreadable.
func forgeLocalHead(ctx forgeContext) string {
	out, err := boundedOutput(forgeCommand(ctx, "git", "rev-parse", "HEAD"), probeWait)
	if head := strings.TrimSpace(string(out)); err == nil && validForgeHex40(head) {
		return head
	}
	return ""
}

// withPushedHead: after a successful push the remote branch is at the pushed commit. A forge's pull/merge request
// view can still name the previous head for a while (GitLab refreshes an MR's sha asynchronously after a push), so
// the publish_draft receipt, which admits a reviewer for exactly that head, records the pushed commit.
func withPushedHead(pr pubView, pushed string) pubView {
	if pushed != "" {
		pr.HeadRefOid = pushed
	}
	return pr
}

// gitApart is ctx for a Git process with a login: it works in a Git folder of the executor (gitFolderApart), so no
// setting of the checkout takes part. done removes the folder.
func (ctx forgeContext) gitApart() (_ forgeContext, done func(), _ error) {
	folder, err := teardownGit(ctx.Workdir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return ctx, nil, errors.New("the Git folder of the checkout is unknown")
	}
	ctx.Workdir, err = publishingTempDir(ctx.Journal)
	if err != nil {
		return ctx, nil, err
	}
	done = func() { _ = removeTree(ctx.Workdir) }
	if err := gitFolderApart(ctx.Workdir, folder); err != nil {
		done()
		return ctx, nil, err
	}
	return ctx, done, nil
}

// pushArgs pushes the commit pushSource. A bare SHA could match a local ref of that name first; "^{commit}" is never a
// valid ref name, so git resolves it as the object.
func (ctx forgeContext) pushArgs(remote, leaseSHA string) []string {
	ref := "refs/heads/" + ctx.Branch
	args := []string{"-c", "push.pushOption=", "push", "--no-follow-tags", "--recurse-submodules=no"}
	if ctx.dryRun {
		args = append(args, "--dry-run")
	}
	if leaseSHA != "" {
		args = append(args, "--force-with-lease="+ref+":"+leaseSHA)
	}
	return append(args, "--", remote, ctx.pushSource+"^{commit}:"+ref)
}

// runPush runs a push command; a failed dry run answers why, as a reason code.
func (ctx forgeContext) runPush(c *exec.Cmd) ([]byte, error) {
	if !ctx.dryRun {
		return boundedOutput(c, probeWait)
	}
	var stderr tailBuf
	c.Stderr = &stderr
	err := boundedRunContext(ctx.observationContext(), c, probeWait)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil, nil
	case errors.As(err, &exit):
		return nil, errors.New(gitReason("push", exit.ExitCode(), stderr.String()))
	}
	return nil, errors.New("push-deadline")
}

// pushDryRun asks the forge for the write right the way publishing pushes, from the checkout. No answer is unknown,
// not a refusal.
func pushDryRun(parent context.Context, repo contract.ProjectRepo, ref contract.RepoRef, checkout string) contract.ReadinessCheck {
	store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
	ctx := forgeContext{Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, Remote: str0(repo.Remote),
		Connection: str0(repo.Connection), ConnectionsDir: connectionsDir(), Store: store, GlabStore: resolveGlabStore(store),
		CredentialHome: os.Getenv("HOME"), Home: os.TempDir(), Workdir: checkout, Branch: "fleet/readiness-check",
		observation: parent, dryRun: true}
	ctx.pushSource = forgeLocalHead(ctx)
	failed := "forge-credential-store-missing"
	if ctx.hasCredentialStore(ref.Provider) {
		failed = ""
		if err := adapterFor(ref).pushBranch(ctx, ref, ""); err != nil {
			failed = "push-check-failed"
			if strings.HasPrefix(err.Error(), "push-") {
				failed = err.Error()
			}
		}
	}
	return pushCheck(repo, failed)
}

// pushCheck: the check of one push dry run; failed is its reason code, "" when it was accepted.
func pushCheck(repo contract.ProjectRepo, failed string) contract.ReadinessCheck {
	out := check(contract.CheckPush, contract.ForgeMergeTarget(str0(repo.Remote), firstStr(str0(repo.DefaultBranch), "main")), failed)
	if anyIn(failed, "network-unreachable", "-deadline") {
		out.Status = contract.CheckStatusUnknown
	}
	return out
}

type publishingAdapter interface {
	kind() string
	verifyActorAndPush(ctx forgeContext) (string, error)
	mergePermission(ctx forgeContext, base string) contract.ForgeMergePermission
	pushBranch(ctx forgeContext, ref contract.RepoRef, leaseSHA string) error
	findOpen(ctx forgeContext) (pubView, bool, error)
	createDraft(ctx forgeContext, title, body string) (pubView, error)
	liveStatus(ctx forgeContext, allowUnpublished bool) (pubView, M, error)
	postCodeReview(ctx forgeContext, sha, desc, targetURL string) error
	readbackCodeReview(ctx forgeContext, sha, desc, targetURL string) (string, string, bool, error)
	markReady(ctx forgeContext, pr pubView) error
	markDraft(ctx forgeContext, pr pubView) error
	requestMerge(ctx forgeContext, pr *pubView, method string) error
	cancelMergeRequest(ctx forgeContext, pr pubView) (bool, bool, error)
	// bodyCall: the command that reads a request, the field of its description and the method that writes it.
	bodyCall(ctx forgeContext, number string) (cli []string, field, method string)
}

// editForgeBody replaces one passage of a live description and reads the result back.
func editForgeBody(ctx forgeContext, adapter publishingAdapter, number int64, old, text string) error {
	cli, field, method := adapter.bodyCall(ctx, strconv.FormatInt(number, 10))
	read := func() (string, error) {
		b, err := boundedOutput(forgeCommand(ctx, cli[0], cli[1:]...), probeWait)
		body, ok := typedRaw[map[string]any](b)[field].(string)
		if err != nil || !ok {
			return "", errors.New("the description could not be read")
		}
		return body, nil
	}
	live, err := read()
	if err != nil {
		return err
	}
	body, err := projectpublisher.ReplacePassage(live, old, text)
	if err != nil || body == live {
		return err
	}
	_, err = boundedOutput(forgeCommand(ctx, cli[0], append(cli[1:], "--method", method, "-f", field+"="+body)...), probeWait)
	if after, readErr := read(); readErr != nil || after != body {
		return errors.Join(errors.New("the changed description is unconfirmed; read the request before another change"), err, readErr)
	}
	return nil
}

func adapterFor(ref contract.RepoRef) publishingAdapter {
	if ref.Provider == "gitlab" {
		return gitlabAdapter{host: ref.Host}
	}
	return githubAdapter{host: ref.Host}
}

// ---------- GitHub PR Adapter ----------

type githubAdapter struct{ host string }

func (a githubAdapter) kind() string { return "pull_request" }

func (a githubAdapter) bodyCall(ctx forgeContext, number string) ([]string, string, string) {
	return []string{"gh", "api", "--hostname", a.ghHost(), "repos/" + ctx.Repo + "/pulls/" + number}, "body", "PATCH"
}

func (a githubAdapter) ghHost() string {
	if a.host == "" {
		return "github.com"
	}
	return a.host
}

func (a githubAdapter) repoArg(ctx forgeContext) string {
	if a.ghHost() == "github.com" {
		return ctx.Repo
	}
	return a.ghHost() + "/" + ctx.Repo
}

func (a githubAdapter) verifyActorAndPush(ctx forgeContext) (string, error) {
	userBytes, err := boundedOutputContext(ctx.observationContext(), forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "user"), ctx.forgeProbeWait())
	if err != nil {
		return "", errors.New("forge-actor-auth-unready")
	}
	ghUser := typedRaw[struct {
		Login string `json:"login"`
	}](userBytes)
	if strings.TrimSpace(ghUser.Login) == "" {
		return "", errors.New("forge-actor-auth-unready")
	}
	repoBytes, err := repositoryProbe(ctx, "gh", "api", "--hostname", a.ghHost(), "repos/"+ctx.Repo)
	if err != nil {
		return "", errors.New("forge-repository-auth-unready")
	}
	repoInfo := typedRaw[struct {
		Permissions struct {
			Push bool `json:"push"`
		} `json:"permissions"`
		FullName string `json:"full_name"`
	}](repoBytes)
	if !repoInfo.Permissions.Push || !strings.EqualFold(repoInfo.FullName, ctx.Repo) {
		return "", errors.New("forge-repository-push-unready")
	}
	return ghUser.Login, nil
}

func (a githubAdapter) pushBranch(ctx forgeContext, ref contract.RepoRef, leaseSHA string) error {
	ctx, done, err := ctx.gitApart()
	if err != nil {
		return err
	}
	defer done()
	args := ctx.pushArgs("https://"+a.ghHost()+"/"+ref.Slug+".git", leaseSHA)
	c := forgeCommand(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential"}, args...)...)
	limitGit(c)
	if _, err := ctx.runPush(c); err != nil {
		if ctx.dryRun {
			return err
		}
		return errors.New("project-push-failed; inspect remote branch before retry")
	}
	return nil
}

func (a githubAdapter) findOpen(ctx forgeContext) (pubView, bool, error) {
	owner := strings.Split(ctx.Repo, "/")[0]
	c := forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "repos/"+ctx.Repo+"/pulls?state=open&head="+url.QueryEscape(owner+":"+ctx.Branch))
	b, err := boundedOutput(c, probeWait)
	if err != nil {
		return pubView{}, false, errors.New("project-pr-read-failed; inspect before retry")
	}
	listed, err := dec(string(b))
	if err != nil {
		return pubView{}, false, errors.New("invalid forge response")
	}
	for _, raw := range typed[[]jsonValue](listed) {
		pr := typed[struct {
			HTMLURL string `json:"html_url"`
			Number  int64  `json:"number"`
			Title   string `json:"title"`
			Draft   bool   `json:"draft"`
			State   string `json:"state"`
			Head    struct {
				SHA string `json:"sha"`
				Ref string `json:"ref"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}](raw)
		return pubView{
			Number: pr.Number, URL: pr.HTMLURL, Title: pr.Title, IsDraft: pr.Draft,
			State: strings.ToUpper(pr.State), BaseRefName: pr.Base.Ref, HeadRefOid: pr.Head.SHA, HeadRefName: pr.Head.Ref,
			Kind: "pull_request", Raw: raw,
		}, true, nil
	}
	return pubView{}, false, nil
}

func (a githubAdapter) createDraft(ctx forgeContext, title, body string) (pubView, error) {
	c := forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "--method", "POST", "repos/"+ctx.Repo+"/pulls", "-f", "title="+title, "-f", "body="+body, "-f", "head="+ctx.Branch, "-f", "base="+ctx.Base, "-F", "draft=true")
	b, err := boundedOutput(c, probeWait)
	if err != nil {
		return pubView{}, errors.New("project-pr-create-unconfirmed; inspect existing pull request before retry")
	}
	created, err := dec(string(b))
	if err != nil {
		return pubView{}, errors.New("invalid forge response")
	}
	pr := typed[struct {
		HTMLURL string `json:"html_url"`
		Number  int64  `json:"number"`
		Title   string `json:"title"`
		Draft   bool   `json:"draft"`
		Head    struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}](created)
	return pubView{
		Number: pr.Number, URL: pr.HTMLURL, Title: pr.Title, IsDraft: pr.Draft || true,
		State: "OPEN", BaseRefName: ctx.Base, HeadRefOid: pr.Head.SHA, HeadRefName: ctx.Branch,
		Kind: "pull_request", Raw: created,
	}, nil
}

func (a githubAdapter) viewSelector(ctx forgeContext) string {
	if ctx.Branch != "" && !ctx.draftRebaseRead {
		return ctx.Branch
	}
	return strconv.FormatInt(ctx.Number, 10)
}

func (a githubAdapter) liveStatus(ctx forgeContext, allowUnpublished bool) (pubView, M, error) {
	fields := "id,number,url,isDraft,state,baseRefName,headRefOid,headRefName,mergeable,statusCheckRollup,mergeStateStatus,autoMergeRequest"
	if ctx.draftRebaseRead || a.declaresNoMergeQueue(ctx, ctx.Base) {
		fields += ",isCrossRepository"
	}
	b, stderr, err := forgeRun(forgeCommand(ctx, "gh", "pr", "view", a.viewSelector(ctx), "--repo", a.repoArg(ctx), "--json", fields))
	if err != nil {
		var exit *exec.ExitError
		// Keep gh's branch selection and check rollup. Confirm its no-PR diagnostic with a provider list.
		if allowUnpublished && ctx.Branch != "" && ctx.Number == 0 && errors.As(err, &exit) && exit.ExitCode() == 1 &&
			strings.TrimSpace(stderr) == "no pull requests found for branch "+strconv.Quote(ctx.Branch) {
			owner := strings.Split(ctx.Repo, "/")[0]
			endpoint := "repos/" + ctx.Repo + "/pulls?state=all&head=" + url.QueryEscape(owner+":"+ctx.Branch)
			list, listErr := publishingStatusList(forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), endpoint))
			if listErr != nil {
				return pubView{}, nil, listErr
			}
			if len(list) == 0 {
				return pubView{State: "UNPUBLISHED"}, nil, nil
			}
			return pubView{}, nil, errors.New("project-status-read-failed: pull request view and branch list disagree")
		}
		return pubView{}, nil, forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
	}
	v, err := dec(string(b))
	if err != nil {
		return pubView{}, nil, errors.New("invalid forge response")
	}
	pr := typedRaw[forgePRView](b)
	if allowUnpublished && (pr.Number <= 0 || pr.State == "" || pr.URL == "" || pr.HeadRefName == "" || !validForgeHex40(pr.HeadRefOid)) {
		return pubView{}, nil, errors.New("invalid forge response")
	}
	view := pubView{
		NodeID: pr.ID, Number: pr.Number, URL: pr.URL, Title: pr.Title, IsDraft: pr.IsDraft, State: pr.State,
		BaseRefName: pr.BaseRefName, HeadRefOid: pr.HeadRefOid, HeadRefName: pr.HeadRefName,
		Kind: "pull_request", AutoMergeEnabled: pr.AutoMergeRequest != nil,
		Mergeable: pr.Mergeable, MergeStateStatus: pr.MergeStateStatus, GitHub: pr,
	}
	m, _ := v.(M)
	if m == nil {
		m = M{}
	}
	if _, ok := m["isDraft"].(bool); ctx.draftRebaseRead && !ok {
		return pubView{}, nil, errors.New("draft rebase could not confirm the PR's draft state")
	}
	if pr.State == "OPEN" && pr.Number > 0 && (!pr.IsDraft || ctx.draftRebaseRead) {
		info, err := a.mergeQueueInfo(ctx, pr.Number)
		observed := info.Data.Repository.PullRequest
		if ctx.draftRebaseRead && (err != nil || len(info.Errors) != 0 || pr.ID == "" || observed.ID != pr.ID ||
			observed.HeadRefOid != pr.HeadRefOid || observed.BaseRefName != pr.BaseRefName ||
			pr.IsCrossRepository == nil || *pr.IsCrossRepository) {
			return pubView{}, nil, errors.New("draft rebase could not confirm the same-repository PR and its merge queue state")
		}
		if err == nil {
			if ctx.draftRebaseRead && observed.AutoMergeRequest != nil {
				view.AutoMergeEnabled = true
			}
			if mq := observed.MergeQueueEntry; mq != nil {
				entry := M{"state": mq.State}
				if mq.Position != nil {
					entry["position"] = *mq.Position
				}
				m["mergeQueueEntry"] = entry
				view.AutoMergeEnabled = true
			}
			if a.declaresNoMergeQueue(ctx, pr.BaseRefName) && observed.ID == pr.ID &&
				observed.HeadRefOid == pr.HeadRefOid && observed.BaseRefName == pr.BaseRefName {
				view.QueueEnabled = observed.IsMergeQueueEnabled
			}
		}
	}
	m["provider"] = "github"
	m["host"] = a.ghHost()
	m["repo"] = ctx.Repo
	m["kind"] = "pull_request"
	return view, m, nil
}

func (a githubAdapter) mergeQueueInfo(ctx forgeContext, number int64) (forgeGraphQLQueueReply, error) {
	var r forgeGraphQLQueueReply
	parts := strings.Split(ctx.Repo, "/")
	if len(parts) != 2 || number <= 0 {
		return r, errors.New("invalid pull request number")
	}
	fields := "id autoMergeRequest{enabledAt} mergeQueueEntry{id state position}"
	if ctx.draftRebaseRead || a.declaresNoMergeQueue(ctx, ctx.Base) {
		fields += " headRefOid baseRefName"
	}
	if a.declaresNoMergeQueue(ctx, ctx.Base) {
		fields += " isMergeQueueEnabled"
	}
	q := `query($owner:String!,$name:String!,$n:Int!){repository(owner:$owner,name:$name){pullRequest(number:$n){` + fields + `}}}`
	b, stderr, err := forgeRun(forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "graphql", "-f", "query="+q, "-f", "owner="+parts[0], "-f", "name="+parts[1], "-F", "n="+strconv.FormatInt(number, 10)))
	if err != nil {
		return r, forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
	}
	return typedRaw[forgeGraphQLQueueReply](b), nil
}

func (a githubAdapter) baseHasMergeQueue(ctx forgeContext, base string) (bool, error) {
	var rules []forgeBranchRule
	if err := forgeRead(ctx, "gh", a.ghHost(), "repos/"+ctx.Repo+"/rules/branches/"+url.PathEscape(base), &rules); err != nil || rules == nil {
		return false, errors.New("project merge queue policy unavailable")
	}
	for _, r := range rules {
		if r.Type == "merge_queue" {
			return true, nil
		}
	}
	return false, nil
}

func (a githubAdapter) declaresNoMergeQueue(ctx forgeContext, base string) bool {
	return contract.DeclaresNoMergeQueue(ctx.ProjectId, contract.RepoRef{Provider: "github", Host: a.ghHost(), Slug: ctx.Repo}, base)
}

// declaredNoQueueAdmission: GitHub enforces nothing on a repository declared without a merge queue, so the executor
// itself holds the checks, the review and the state of the expected head.
func declaredNoQueueAdmission(ctx forgeContext, ref contract.RepoRef, pr pubView, expectedSha string) error {
	if !strings.EqualFold(ctx.Repo, ref.Slug) || expectedSha == "" || pr.HeadRefName == "" ||
		pr.GitHub.IsCrossRepository == nil || *pr.GitHub.IsCrossRepository ||
		(ctx.Number != 0 && ctx.Number != pr.Number) {
		return errors.New("declared no-queue delivery requires a bound same-repository PR and exact expectedHeadSha")
	}
	var ci, review bool
	for _, check := range pr.GitHub.StatusCheckRollup {
		switch {
		case check.Type == "CheckRun" && check.WorkflowName == "CI" && check.Name == contract.DeclaredNoQueueCIJob:
			if check.Status != "COMPLETED" || check.Conclusion != "SUCCESS" {
				return errors.New("required CI / check did not pass on the expected head")
			}
			ci = true
		case check.Type == "StatusContext" && check.Context == "code-review":
			if check.State != "SUCCESS" {
				return errors.New("code-review did not pass on the expected head")
			}
			review = true
		}
	}
	if !ci {
		return errors.New("required CI / check is missing on the expected head")
	}
	if !review {
		return errors.New("code-review is missing on the expected head")
	}
	if pr.Mergeable != "MERGEABLE" || pr.MergeStateStatus != "CLEAN" {
		return errors.New("GitHub has not confirmed a clean, mergeable pull request")
	}
	if pr.QueueEnabled == nil || *pr.QueueEnabled {
		return errors.New("GitHub has not confirmed the declared no-queue policy on the expected head")
	}
	return nil
}

// coordinatorAdmission: a merge needs the coordinator's positive answer without an open problem, and its own statement
// that a declared repository has no merge queue.
func coordinatorAdmission(reply contract.PublishingHostRecordReply, cause string, declared bool) error {
	if cause == "" {
		cause = mergeScopeRefusal(reply)
	}
	if cause != "" {
		return errors.New("project-delivery-unconfirmed: Fleet merge permission preflight unavailable (" + cause + ")")
	}
	if code := str0(reply.ProblemCode); code != "" {
		return errors.New(contract.ForgePermissionDenied + ": merge is waiting for " + code)
	}
	if declared && str0(reply.MergeQueuePolicy) != "none" {
		return errors.New("project-delivery-unconfirmed: Fleet no-queue admission unavailable")
	}
	return nil
}

func (a githubAdapter) postCodeReview(ctx forgeContext, sha, desc, targetURL string) error {
	postArgs := []string{"api", "--hostname", a.ghHost(), "--method", "POST", "repos/" + ctx.Repo + "/statuses/" + sha,
		"-f", "state=success", "-f", "context=code-review", "-f", "description=" + desc}
	if targetURL != "" {
		postArgs = append(postArgs, "-f", "target_url="+targetURL)
	}
	if _, err := boundedOutput(forgeCommand(ctx, "gh", postArgs...), probeWait); err != nil {
		return errors.New("project-code-review-post-failed; inspect commit status before retry")
	}
	return nil
}

func (a githubAdapter) readbackCodeReview(ctx forgeContext, sha, desc, targetURL string) (string, string, bool, error) {
	readbackBytes, err := boundedOutput(forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "repos/"+ctx.Repo+"/commits/"+sha+"/status"), probeWait)
	if err != nil {
		return "", "", false, errors.New("project-code-review-readback-unconfirmed; inspect commit status before retry")
	}
	statusView := typedRaw[forgeCommitStatusView](readbackBytes)
	if statusView.SHA != sha {
		return "", "", false, errors.New("project-code-review-readback-unconfirmed; commit sha mismatch")
	}
	for _, st := range statusView.Statuses {
		if st.Context == "code-review" && st.State == "success" && st.Description == desc && (targetURL == "" || st.TargetURL == targetURL) {
			return st.Creator.Login, st.UpdatedAt, true, nil
		}
	}
	return "", "", false, nil
}

func (a githubAdapter) markReady(ctx forgeContext, pr pubView) error {
	sel := ctx.Branch
	if sel == "" {
		sel = strconv.FormatInt(pr.Number, 10)
	}
	if _, stderr, err := forgeRun(forgeCommand(ctx, "gh", "pr", "ready", sel, "--repo", a.repoArg(ctx))); err != nil {
		return forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
	}
	return nil
}

func (a githubAdapter) markDraft(ctx forgeContext, pr pubView) error {
	const query = `mutation($id:ID!){change:convertPullRequestToDraft(input:{pullRequestId:$id}){request:pullRequest{draft:isDraft}}}`
	return sendDraftConversion(forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "--include", "graphql", "-f", "query="+query, "-f", "id="+pr.NodeID))
}

func (a githubAdapter) requestMerge(ctx forgeContext, pr *pubView, method string) error {
	smena := contract.SmenaPublishingRepo(ctx.ProjectId, contract.RepoRef{Provider: "github", Host: a.ghHost(), Slug: ctx.Repo})
	if pr.AutoMergeEnabled {
		if smena {
			return errors.New("declared Smena no-queue delivery found an active merge request; read status before retry")
		}
		return nil
	}
	base := firstStr(pr.BaseRefName, ctx.Base)
	if pr.NodeID == "" || !validForgeHex40(pr.HeadRefOid) {
		return errors.New("project pull request merge identity unavailable")
	}
	var queue bool
	if smena {
		if !pr.NoQueueAdmitted || method != contract.SmenaNoQueueMergeMethod || pr.BaseRefName != "main" {
			return errors.New("declared Smena no-queue delivery requires admitted squash into main")
		}
		info, err := a.mergeQueueInfo(ctx, pr.Number)
		if err != nil {
			return err
		}
		current := info.Data.Repository.PullRequest
		if current.ID != pr.NodeID || current.BaseRefName != base || current.HeadRefOid != pr.HeadRefOid ||
			current.IsMergeQueueEnabled == nil || *current.IsMergeQueueEnabled || current.MergeQueueEntry != nil {
			return errors.New("project-delivery-unconfirmed: GitHub did not confirm the admitted pull request, base, head and queue policy")
		}
	} else if !pr.NoQueueAdmitted {
		var err error
		queue, err = a.baseHasMergeQueue(ctx, base)
		if err != nil {
			return err
		}
	}
	query, vars := projectpublisher.GitHubMergeMutation(pr.NodeID, pr.HeadRefOid, method, pr.MergeStateStatus, queue)
	args := []string{"api", "--hostname", a.ghHost(), "--include", "graphql", "-f", "query=" + query}
	for _, k := range []string{"id", "head", "method"} {
		if value, ok := vars[k].(string); ok {
			args = append(args, "-f", k+"="+value)
		}
	}
	raw, stderr, err := forgeRun(forgeCommand(ctx, "gh", args...))
	headers, body := forgeResponse(raw)
	if err != nil {
		status := forgeStatus(stderr)
		if status == 0 && bytes.HasPrefix(raw, []byte("HTTP/")) {
			line, _, _ := bytes.Cut(raw, []byte("\n"))
			status = forgeStatus(string(line))
		}
		if (status == 403 || status == 200 || status == 0) &&
			projectpublisher.GitHubRateLimited(headers.Get("X-RateLimit-Remaining"), headers.Get("Retry-After"), string(body)+" "+stderr) {
			return errors.New("project-forge-provider-rate-limited")
		}
		if status == 401 || status == 403 {
			return contract.MergePermissionError(status, base, a.mergePermission(ctx, base))
		}
		return forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
	}
	var result struct {
		Data   map[string]*json.RawMessage
		Errors []json.RawMessage
	}
	if json.Unmarshal(body, &result) == nil && len(result.Errors) != 0 &&
		projectpublisher.GitHubRateLimited(headers.Get("X-RateLimit-Remaining"), headers.Get("Retry-After"), string(body)) {
		return errors.New("project-forge-provider-rate-limited")
	}
	if json.Unmarshal(body, &result) != nil || len(result.Errors) != 0 || len(result.Data) != 1 {
		return errors.New("project-delivery-unconfirmed: GitHub merge mutation did not return a result")
	}
	for _, value := range result.Data {
		if value == nil {
			return errors.New("project-delivery-unconfirmed: GitHub merge mutation did not return a result")
		}
	}
	if pr.NoQueueAdmitted {
		raw := result.Data["mergePullRequest"]
		if raw == nil {
			return errors.New("project-delivery-unconfirmed: GitHub did not return an exact-head merge")
		}
		merged := typedRaw[struct {
			PullRequest struct {
				ID          string `json:"id"`
				State       string `json:"state"`
				HeadRefOid  string `json:"headRefOid"`
				BaseRefName string `json:"baseRefName"`
			} `json:"pullRequest"`
		}](*raw).PullRequest
		if smena && (merged.ID != pr.NodeID || merged.BaseRefName != base) {
			return errors.New("project-delivery-unconfirmed: GitHub did not confirm the expected pull request and head merged into main; read status before retry")
		}
		if merged.State != "MERGED" || merged.HeadRefOid != pr.HeadRefOid {
			return errors.New("project-delivery-unconfirmed: GitHub did not confirm the expected head merged")
		}
		pr.State = merged.State
	}
	return nil
}

func (a githubAdapter) cancelMergeRequest(ctx forgeContext, pr pubView) (bool, bool, error) {
	info, err := a.mergeQueueInfo(ctx, pr.Number)
	if err != nil {
		return false, false, err
	}
	prNode := info.Data.Repository.PullRequest
	if prNode.AutoMergeRequest == nil && prNode.MergeQueueEntry == nil {
		return false, true, nil
	}
	if prNode.MergeQueueEntry != nil && prNode.MergeQueueEntry.ID != "" {
		m := `mutation($id:ID!){dequeuePullRequest(input:{id:$id}){mergeQueueEntry{id}}}`
		if _, stderr, err := forgeRun(forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "graphql", "-f", "query="+m, "-f", "id="+prNode.MergeQueueEntry.ID)); err != nil {
			return false, false, forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
		}
	}
	if prNode.AutoMergeRequest != nil && prNode.ID != "" {
		m := `mutation($id:ID!){disablePullRequestAutoMerge(input:{pullRequestId:$id}){pullRequest{id}}}`
		if _, stderr, err := forgeRun(forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "graphql", "-f", "query="+m, "-f", "id="+prNode.ID)); err != nil {
			return false, false, forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
		}
	}
	return true, false, nil
}

// ---------- GitLab MR Adapter (gitlab.com and self-hosted GitLab) ----------

type gitlabAdapter struct{ host string }

func (a gitlabAdapter) kind() string { return "merge_request" }

func (a gitlabAdapter) bodyCall(ctx forgeContext, number string) ([]string, string, string) {
	return []string{"glab", "api", "--hostname", a.glHost(), "projects/" + a.projPath(ctx) + "/merge_requests/" + number}, "description", "PUT"
}

func (a gitlabAdapter) glHost() string {
	if a.host == "" {
		return "gitlab.com"
	}
	return a.host
}

func (a gitlabAdapter) projPath(ctx forgeContext) string {
	return url.PathEscape(ctx.Repo)
}

func (a gitlabAdapter) verifyActorAndPush(ctx forgeContext) (string, error) {
	userBytes, err := boundedOutputContext(ctx.observationContext(), forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "user"), ctx.forgeProbeWait())
	if err != nil {
		return "", errors.New("forge-actor-auth-unready")
	}
	glUser := typedRaw[struct {
		Username string `json:"username"`
	}](userBytes)
	if strings.TrimSpace(glUser.Username) == "" {
		return "", errors.New("forge-actor-auth-unready")
	}
	projBytes, err := repositoryProbe(ctx, "glab", "api", "--hostname", a.glHost(), "projects/"+a.projPath(ctx))
	if err != nil {
		return "", errors.New("forge-repository-auth-unready")
	}
	projInfo := typedRaw[struct {
		PathWithNamespace string `json:"path_with_namespace"`
		Permissions       struct {
			ProjectAccess *struct {
				AccessLevel int `json:"access_level"`
			} `json:"project_access"`
			GroupAccess *struct {
				AccessLevel int `json:"access_level"`
			} `json:"group_access"`
		} `json:"permissions"`
	}](projBytes)
	access := 0
	if projInfo.Permissions.ProjectAccess != nil && projInfo.Permissions.ProjectAccess.AccessLevel > access {
		access = projInfo.Permissions.ProjectAccess.AccessLevel
	}
	if projInfo.Permissions.GroupAccess != nil && projInfo.Permissions.GroupAccess.AccessLevel > access {
		access = projInfo.Permissions.GroupAccess.AccessLevel
	}
	if access < 30 || !strings.EqualFold(projInfo.PathWithNamespace, ctx.Repo) {
		return "", errors.New("forge-repository-push-unready")
	}
	return glUser.Username, nil
}

func gitlabPushError(out []byte, err error, leaseSHA string) error {
	if leaseSHA != "" {
		stderr := ""
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = string(ee.Stderr)
		}
		msg := strings.ToLower(string(out) + " " + stderr + " " + err.Error())
		if strings.Contains(msg, "protected branch") || strings.Contains(msg, "force push") || strings.Contains(msg, "pre-receive hook declined") {
			return errors.New("project-push-failed: GitLab rejected the force-with-lease push because the branch is protected or force push is disabled; enable 'Allowed to force push' on the protected branch in GitLab project Settings -> Repository -> Protected branches")
		}
		if strings.Contains(msg, "stale info") {
			return errors.New("project-push-failed: remote branch head changed before push (stale lease); read status before retry")
		}
	}
	return errors.New("project-push-failed; inspect remote branch before retry")
}

func (a gitlabAdapter) pushBranch(ctx forgeContext, ref contract.RepoRef, leaseSHA string) error {
	ctx, done, err := ctx.gitApart()
	if err != nil {
		return err
	}
	defer done()
	// If the repo binds an SSH remote and its Git connection key exists, push using the connection's SSH key.
	if (strings.HasPrefix(ctx.Remote, "git@") || strings.HasPrefix(ctx.Remote, "ssh://")) && ctx.Connection != "" && ctx.ConnectionsDir != "" {
		proj := contract.ProjectContext{}
		repo := contract.ProjectRepo{Remote: &ctx.Remote, Connection: &ctx.Connection}
		if vars, err := gitEnv(proj, &repo, ctx.ConnectionsDir); err == nil {
			c := forgeCommand(ctx, "git", ctx.pushArgs(ctx.Remote, leaseSHA)...)
			gitApply(c, vars)
			if out, err := ctx.runPush(c); err != nil {
				if ctx.dryRun {
					return err
				}
				return gitlabPushError(out, err, leaseSHA)
			}
			return nil
		}
	}
	args := ctx.pushArgs("https://"+a.glHost()+"/"+ref.Slug+".git", leaseSHA)
	c := forgeCommand(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "credential.helper=", "-c", "credential.helper=!glab auth git-credential"}, args...)...)
	limitGit(c)
	if out, err := ctx.runPush(c); err != nil {
		if ctx.dryRun {
			return err
		}
		return gitlabPushError(out, err, leaseSHA)
	}
	return nil
}

func gitlabMRState(state string) string {
	switch strings.ToLower(state) {
	case "opened":
		return "OPEN"
	case "merged":
		return "MERGED"
	case "closed":
		return "CLOSED"
	default:
		return strings.ToUpper(state)
	}
}

const gitlabMergeQueueLabel = contract.GitLabMergeQueueLabel

func gitlabToPubView(mr gitlabMRView, raw any) pubView {
	checks := ""
	if mr.HeadPipeline != nil {
		checks = mr.HeadPipeline.Status
	}
	return pubView{
		Number:           mr.IID,
		URL:              mr.WebURL,
		Title:            mr.Title,
		IsDraft:          mr.Draft || mr.WorkInProgress,
		State:            gitlabMRState(mr.State),
		BaseRefName:      mr.TargetBranch,
		HeadRefOid:       mr.SHA,
		HeadRefName:      mr.SourceBranch,
		Kind:             "merge_request",
		AutoMergeEnabled: mr.MergeWhenPipelineSucceeds,
		MergeQueued:      slices.Contains(mr.Labels, gitlabMergeQueueLabel),
		Mergeable:        mr.MergeStatus,
		MergeStateStatus: mr.DetailedMergeStatus,
		ChecksState:      checks,
		Raw:              raw,
	}
}

func (a gitlabAdapter) findOpen(ctx forgeContext) (pubView, bool, error) {
	c := forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "projects/"+a.projPath(ctx)+"/merge_requests?state=opened&source_branch="+url.QueryEscape(ctx.Branch))
	b, err := boundedOutput(c, probeWait)
	if err != nil {
		return pubView{}, false, errors.New("project-pr-read-failed; inspect before retry")
	}
	mrs := typedRaw[[]gitlabMRView](b)
	rawList, _ := dec(string(b))
	rawArr, _ := rawList.([]any)
	for i, mr := range mrs {
		if mr.SourceProjectID != mr.TargetProjectID {
			continue // a fork's branch of the same name is not the branch pushed here
		}
		var raw any
		if i < len(rawArr) {
			raw = rawArr[i]
		}
		return gitlabToPubView(mr, raw), true, nil
	}
	return pubView{}, false, nil
}

func (a gitlabAdapter) createDraft(ctx forgeContext, title, body string) (pubView, error) {
	draftTitle := strings.TrimSpace(title)
	if !strings.HasPrefix(strings.ToLower(draftTitle), "draft:") && !strings.HasPrefix(strings.ToLower(draftTitle), "wip:") {
		draftTitle = "Draft: " + draftTitle
	}
	c := forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "--method", "POST", "projects/"+a.projPath(ctx)+"/merge_requests",
		"-f", "source_branch="+ctx.Branch,
		"-f", "target_branch="+ctx.Base,
		"-f", "title="+draftTitle,
		"-f", "description="+body)
	b, err := boundedOutput(c, probeWait)
	if err != nil {
		return pubView{}, errors.New("project-pr-create-unconfirmed; inspect existing merge request before retry")
	}
	mr := typedRaw[gitlabMRView](b)
	raw, _ := dec(string(b))
	v := gitlabToPubView(mr, raw)
	v.IsDraft = true
	return v, nil
}

func (a gitlabAdapter) liveStatus(ctx forgeContext, allowUnpublished bool) (pubView, M, error) {
	var mr gitlabMRView
	if ctx.Number > 0 {
		b, stderr, err := forgeRun(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "projects/"+a.projPath(ctx)+"/merge_requests/"+strconv.FormatInt(ctx.Number, 10)))
		if err != nil {
			if !allowUnpublished {
				return pubView{}, nil, forgeSanitizeErr("project-pr-read-failed", stderr, err)
			}
			return pubView{}, nil, forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
		}
		mr = typedRaw[gitlabMRView](b)
		if ctx.draftRebaseRead {
			merge := typedRaw[struct {
				Enabled *bool `json:"merge_when_pipeline_succeeds"`
				Draft   *bool `json:"draft"`
				WIP     *bool `json:"work_in_progress"`
			}](b)
			if mr.SourceProjectID == 0 || mr.SourceProjectID != mr.TargetProjectID || mr.Labels == nil || merge.Enabled == nil {
				return pubView{}, nil, errors.New("draft rebase could not confirm the same-project MR and its merge queue state")
			}
			if merge.Draft == nil && merge.WIP == nil {
				return pubView{}, nil, errors.New("draft rebase could not confirm the MR's draft state")
			}
		}
	} else {
		endpoint := "projects/" + a.projPath(ctx) + "/merge_requests?state="
		source := "&source_branch=" + url.QueryEscape(ctx.Branch)
		cmd := forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), endpoint+"opened"+source)
		if allowUnpublished {
			list, err := publishingStatusList(cmd)
			if err != nil {
				return pubView{}, nil, err
			}
			if len(list) == 0 {
				list, err = publishingStatusList(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), endpoint+"all"+source))
				if err != nil {
					return pubView{}, nil, err
				}
				if len(list) == 0 {
					return pubView{State: "UNPUBLISHED"}, nil, nil
				}
			}
			mr = typed[gitlabMRView](list[0])
		} else {
			b, stderr, err := forgeRun(cmd)
			if err != nil {
				return pubView{}, nil, forgeSanitizeErr("project-pr-read-failed", stderr, err)
			}
			mrs := typedRaw[[]gitlabMRView](b)
			if len(mrs) == 0 {
				return pubView{}, nil, errors.New("merge request is not open for this execution branch")
			}
			mr = mrs[0]
		}
		if mr.IID > 0 {
			// GitLab's list names no head pipeline, and a merge asked for without knowing that it runs is refused.
			ctx.Number = mr.IID
			return a.liveStatus(ctx, allowUnpublished)
		}
	}
	if allowUnpublished && (mr.IID <= 0 || mr.State == "" || mr.WebURL == "" || mr.SourceBranch == "" || !validForgeHex40(mr.SHA)) {
		return pubView{}, nil, errors.New("invalid forge response")
	}
	view := gitlabToPubView(mr, nil)
	out := M{
		"provider":         "gitlab",
		"host":             a.glHost(),
		"repo":             ctx.Repo,
		"kind":             "merge_request",
		"number":           view.Number,
		"url":              view.URL,
		"title":            view.Title,
		"isDraft":          view.IsDraft,
		"state":            view.State,
		"baseRefName":      view.BaseRefName,
		"headRefOid":       view.HeadRefOid,
		"headRefName":      view.HeadRefName,
		"mergeable":        view.Mergeable,
		"mergeStateStatus": view.MergeStateStatus,
		"has_conflicts":    mr.HasConflicts,
	}
	if view.AutoMergeEnabled || view.MergeQueued {
		out["autoMergeRequest"] = M{"enabled": true}
	}
	if view.MergeQueued {
		out["mergeQueued"] = true
	}
	if mr.HeadPipeline != nil {
		out["headPipeline"] = M{"id": mr.HeadPipeline.ID, "status": mr.HeadPipeline.Status, "url": mr.HeadPipeline.WebURL, "sha": mr.HeadPipeline.SHA}
	}
	if view.HeadRefOid != "" {
		if sb, _, serr := forgeRun(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "projects/"+a.projPath(ctx)+"/repository/commits/"+view.HeadRefOid+"/statuses")); serr == nil {
			if parsed, perr := dec(string(sb)); perr == nil {
				out["statusCheckRollup"] = parsed
			}
		}
	}
	return view, out, nil
}

func (a gitlabAdapter) postCodeReview(ctx forgeContext, sha, desc, targetURL string) error {
	postArgs := []string{"api", "--hostname", a.glHost(), "--method", "POST", "projects/" + a.projPath(ctx) + "/statuses/" + sha,
		"-f", "state=success", "-f", "name=code-review", "-f", "context=code-review", "-f", "description=" + desc}
	if targetURL != "" {
		postArgs = append(postArgs, "-f", "target_url="+targetURL)
	}
	if _, err := boundedOutput(forgeCommand(ctx, "glab", postArgs...), probeWait); err != nil {
		return errors.New("project-code-review-post-failed; inspect commit status before retry")
	}
	return nil
}

func (a gitlabAdapter) readbackCodeReview(ctx forgeContext, sha, desc, targetURL string) (string, string, bool, error) {
	readbackBytes, err := boundedOutput(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "projects/"+a.projPath(ctx)+"/repository/commits/"+sha+"/statuses"), probeWait)
	if err != nil {
		return "", "", false, errors.New("project-code-review-readback-unconfirmed; inspect commit status before retry")
	}
	statuses := typedRaw[[]gitlabCommitStatus](readbackBytes)
	for _, st := range statuses {
		ctxName := st.Name
		if ctxName == "" {
			ctxName = st.Context
		}
		if ctxName == "code-review" && st.Status == "success" && st.Description == desc && (targetURL == "" || st.TargetURL == targetURL) {
			return st.Author.Username, st.UpdatedAt, true, nil
		}
	}
	return "", "", false, nil
}

func stripDraftPrefix(title string) string {
	t := strings.TrimSpace(title)
	for {
		lower := strings.ToLower(t)
		switch {
		case strings.HasPrefix(lower, "draft:"):
			t = strings.TrimSpace(t[len("draft:"):])
		case strings.HasPrefix(lower, "wip:"):
			t = strings.TrimSpace(t[len("wip:"):])
		case strings.HasPrefix(lower, "[draft]"):
			t = strings.TrimSpace(t[len("[draft]"):])
		case strings.HasPrefix(lower, "[wip]"):
			t = strings.TrimSpace(t[len("[wip]"):])
		default:
			return t
		}
	}
}

func (a gitlabAdapter) markReady(ctx forgeContext, pr pubView) error {
	readyTitle := stripDraftPrefix(pr.Title)
	if readyTitle == "" {
		readyTitle = "Ready for review"
	}
	if _, stderr, err := forgeRun(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "--method", "PUT", "projects/"+a.projPath(ctx)+"/merge_requests/"+strconv.FormatInt(pr.Number, 10), "-f", "title="+readyTitle)); err != nil {
		return forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
	}
	return nil
}

func (a gitlabAdapter) markDraft(ctx forgeContext, pr pubView) error {
	const query = `mutation($path:ID!,$iid:String!){change:mergeRequestSetDraft(input:{projectPath:$path,iid:$iid,draft:true}){request:mergeRequest{draft} errors}}`
	return sendDraftConversion(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "--include", "graphql", "-f", "query="+query,
		"-f", "path="+ctx.Repo, "-f", "iid="+strconv.FormatInt(pr.Number, 10)))
}

var errDraftConversionRefused = errors.New("forge refused draft conversion")

func sendDraftConversion(cmd *exec.Cmd) error {
	raw, stderr, err := forgeRun(cmd)
	_, body := forgeResponse(raw)
	status := forgeStatus(stderr)
	if bytes.HasPrefix(raw, []byte("HTTP/")) {
		line, _, _ := bytes.Cut(raw, []byte("\n"))
		status = forgeStatus(string(line))
	}
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return fmt.Errorf("%w (HTTP %d)", errDraftConversionRefused, status)
	case 0, http.StatusOK:
	default:
		return fmt.Errorf("project-draft-conversion-unconfirmed: HTTP %d", status)
	}
	type graphError struct {
		Type       string `json:"type"`
		Extensions struct {
			Code string `json:"code"`
		} `json:"extensions"`
	}
	reply := typedRaw[struct {
		Errors []graphError `json:"errors"`
		Data   struct {
			Change struct {
				Errors  []string `json:"errors"`
				Request struct {
					Draft bool `json:"draft"`
				} `json:"request"`
			} `json:"change"`
		} `json:"data"`
	}](body)
	refused := len(reply.Data.Change.Errors) != 0 || slices.ContainsFunc(reply.Errors, func(e graphError) bool {
		switch firstStr(e.Type, e.Extensions.Code) {
		case "FORBIDDEN", "UNAUTHORIZED", "INSUFFICIENT_SCOPES", "NOT_FOUND", "UNPROCESSABLE", "GRAPHQL_VALIDATION_FAILED", "undefinedField":
			return true
		}
		return false
	})
	if !reply.Data.Change.Request.Draft && refused {
		return fmt.Errorf("%w (GraphQL errors)", errDraftConversionRefused)
	}
	if err != nil {
		return forgeSanitizeErr("project-draft-conversion-unconfirmed", stderr, err)
	}
	if len(reply.Errors) != 0 || len(reply.Data.Change.Errors) != 0 || !reply.Data.Change.Request.Draft {
		return errors.New("project-draft-conversion-unconfirmed: forge did not confirm draft state")
	}
	return nil
}

func gitlabPipelineActive(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "created", "waiting_for_resource", "preparing", "pending", "running", "waiting_for_callback", "scheduled":
		return true
	default:
		return false
	}
}

func (a gitlabAdapter) hasExternalMergeQueue(ctx forgeContext) (bool, error) {
	endpoint := "projects/" + a.projPath(ctx) + "/labels?include_ancestor_groups=false&search=" + gitlabMergeQueueLabel
	raw, stderr, err := forgeRun(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "--paginate", endpoint))
	if err != nil {
		return false, forgeSanitizeErr("project-merge-queue-label-read-failed", stderr, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	found := false
	for pages := 0; ; pages++ {
		var labels []struct {
			Name string `json:"name"`
		}
		err := decoder.Decode(&labels)
		if err == io.EOF && pages > 0 {
			return found, nil
		}
		if err != nil || labels == nil {
			return false, errors.New("project-merge-queue-label-read-failed: invalid GitLab labels response")
		}
		for _, label := range labels {
			if label.Name == "" {
				return false, errors.New("project-merge-queue-label-read-failed: invalid GitLab label name")
			}
			found = found || label.Name == gitlabMergeQueueLabel
		}
	}
}

func (a gitlabAdapter) requestMerge(ctx forgeContext, pr *pubView, method string) error {
	queue, err := a.hasExternalMergeQueue(ctx)
	if err != nil {
		return err
	}
	endpoint := "projects/" + a.projPath(ctx) + "/merge_requests/" + strconv.FormatInt(pr.Number, 10)
	args := []string{"api", "--hostname", a.glHost(), "--method", "PUT", "--include"}
	if queue {
		// GitLab cannot fence label updates by SHA. Recheck after label discovery and merge admission.
		var live gitlabMRView
		if err := forgeRead(ctx, "glab", a.glHost(), endpoint, &live); err != nil {
			return fmt.Errorf("project-pr-read-failed: %w", err)
		}
		if live.IID != pr.Number || live.SourceBranch != pr.HeadRefName || live.TargetBranch != pr.BaseRefName ||
			gitlabMRState(live.State) != "OPEN" || live.Draft || live.WorkInProgress {
			return errors.New("merge request changed during queue admission; inspect status before retry")
		}
		if !validForgeHex40(live.SHA) || live.SHA != pr.HeadRefOid {
			return errors.New("pull request head changed; review the current head before continuing")
		}
		args = append(args, endpoint, "-f", "add_labels="+gitlabMergeQueueLabel)
	} else {
		args = append(args, endpoint+"/merge", "-F", "squash="+strconv.FormatBool(method == "squash"))
		if gitlabPipelineActive(pr.ChecksState) {
			args = append(args, "-F", "merge_when_pipeline_succeeds=true")
		}
		if pr.HeadRefOid != "" {
			args = append(args, "-f", "sha="+pr.HeadRefOid)
		}
	}
	response, stderr, err := forgeRun(forgeCommand(ctx, "glab", args...))
	// glab writes the HTTP response to stdout with --include. Its diagnostic text is not a receipt.
	reply, parseErr := http.ReadResponse(bufio.NewReader(bytes.NewReader(response)), nil)
	if parseErr == nil {
		defer reply.Body.Close()
	}
	if err != nil {
		if parseErr == nil {
			switch reply.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				base := firstStr(pr.BaseRefName, ctx.Base)
				return contract.MergePermissionError(reply.StatusCode, base, a.mergePermission(ctx, base))
			case http.StatusMethodNotAllowed, http.StatusConflict, http.StatusUnprocessableEntity:
				return fmt.Errorf("%s GitLab HTTP %d (merge state %s, pipeline %s). This call merged nothing and set nothing to merge. An earlier request may have done so: read status first. If the change is still open, wait until its head is mergeable, then request the merge again",
					contract.PublishingMergeRefused, reply.StatusCode, firstStr(pr.MergeStateStatus, "unknown"), firstStr(pr.ChecksState, "unknown"))
			}
		}
		return forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
	}
	pr.MergeQueued = queue
	if queue {
		return nil
	}
	if parseErr != nil {
		return errUnreadableMergeAnswer
	}
	pr.State, err = gitlabMergeAnswer(reply.Body, pr.Number)
	return err
}

var errUnreadableMergeAnswer = errors.New("project-delivery-unconfirmed: GitLab's answer to the merge request is unreadable. Inspect exact-head status before retry")

// gitlabMergeAnswer reads the state of the change from GitLab's 200 answer to a merge call. GitLab merges at once when
// the pipeline has passed. It also answers 200 when it could not set auto-merge.
func gitlabMergeAnswer(body io.Reader, number int64) (string, error) {
	var answer gitlabMRView
	if json.NewDecoder(body).Decode(&answer) != nil || answer.IID != number {
		return "", errUnreadableMergeAnswer
	}
	state := gitlabMRState(answer.State)
	if state != "MERGED" && !answer.MergeWhenPipelineSucceeds {
		return state, errors.New("project-delivery-unconfirmed: GitLab neither merged nor set auto-merge. Inspect exact-head status before retry")
	}
	return state, nil
}

func (a gitlabAdapter) cancelMergeRequest(ctx forgeContext, pr pubView) (bool, bool, error) {
	endpoint := "projects/" + a.projPath(ctx) + "/merge_requests/" + strconv.FormatInt(pr.Number, 10)
	if pr.MergeQueued {
		if _, stderr, err := forgeRun(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "--method", "PUT", endpoint, "-f", "remove_labels="+gitlabMergeQueueLabel)); err != nil {
			return false, false, forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
		}
	}
	if pr.AutoMergeEnabled {
		if _, stderr, err := forgeRun(forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "--method", "POST", endpoint+"/cancel_merge_when_pipeline_succeeds")); err != nil {
			return false, false, forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
		}
	}
	active := pr.AutoMergeEnabled || pr.MergeQueued
	return active, !active, nil
}

// ---------- Shared Publishing Logic ----------

func publishingStatusList(cmd *exec.Cmd) ([]any, error) {
	b, stderr, err := forgeRun(cmd)
	if err != nil {
		return nil, forgeSanitizeErr("project-delivery-unconfirmed", stderr, err)
	}
	v, err := dec(string(b))
	list, ok := v.([]any)
	if err != nil || !ok {
		return nil, errors.New("invalid forge response")
	}
	return list, nil
}

// errPublishingEnded comes with the closed or merged request itself.
var errPublishingEnded = errors.New("pull/merge request is not open for this execution branch")

func publishingLiveOpen(ctx forgeContext, adapter publishingAdapter, expectedHeadSha string) (pubView, error) {
	pr, _, err := adapter.liveStatus(ctx, false)
	if err != nil {
		return pubView{}, err
	}
	if pr.Number <= 0 || ctx.Branch != "" && pr.HeadRefName != "" && pr.HeadRefName != ctx.Branch {
		return pubView{}, errors.New("pull/merge request is not open for this execution branch")
	}
	if pr.State == "CLOSED" || pr.State == "MERGED" {
		return pr, errPublishingEnded
	}
	if pr.State != "OPEN" {
		return pubView{}, errors.New("pull/merge request is not open for this execution branch")
	}
	if expectedHeadSha != "" && pr.HeadRefOid != expectedHeadSha {
		return pubView{}, errors.New("pull request head changed; review the current head before continuing")
	}
	return pr, nil
}

func validatePublishingContext(ctx forgeContext) (contract.RepoRef, publishingAdapter, error) {
	ref, ok := ctx.resolvedRef()
	if !ok || !contract.ForgeRepoGranted(ctx.Repositories, ref) {
		return contract.RepoRef{}, nil, errors.New("publication authority unavailable")
	}
	if !ctx.SkipWorktreeHead {
		if ctx.Prefix == "" || !strings.HasPrefix(ctx.Branch, ctx.Prefix+"/") || strings.ContainsAny(ctx.Branch, " :~^?*[\\") {
			return contract.RepoRef{}, nil, errors.New("publication authority unavailable")
		}
	} else if ctx.Branch == "" && ctx.Number <= 0 {
		return contract.RepoRef{}, nil, errors.New("publication target unavailable")
	}
	if !ctx.hasCredentialStore(ref.Provider) {
		return contract.RepoRef{}, nil, errors.New("forge-credential-store-missing")
	}
	if !ctx.SkipWorktreeHead {
		if _, err := boundedOutput(forgeCommand(ctx, "git", "check-ref-format", "--branch", ctx.Branch), probeWait); err != nil {
			return contract.RepoRef{}, nil, errors.New("invalid execution branch")
		}
		if err := forgeVerifyBranchHead(ctx, ""); err != nil {
			return contract.RepoRef{}, nil, err
		}
	}
	return ref, adapterFor(ref), nil
}

func verifyCodeReviewEvidence(ctx forgeContext, ref contract.RepoRef, adapter publishingAdapter, headSha, artifactID, desc, reqID, sourceExecID string) (M, error) {
	if !validForgeHex40(headSha) {
		return nil, errors.New("invalid head_sha / expectedHeadSha: expected full 40-character lowercase commit sha")
	}
	if !validForgeArtifact(artifactID) {
		return nil, errors.New("invalid artifact_id")
	}
	if !validForgeStatusDescription(desc) {
		return nil, errors.New("invalid description: expected non-empty single-line summary <= 140 bytes")
	}
	if ctx.HostId == "" || ctx.CommandId == "" || ctx.ExecutionId == "" || !filepath.IsAbs(ctx.Journal) || !isFile(ctx.Journal) {
		return nil, errors.New("fleet review verification context unavailable")
	}
	if err := forgeVerifyBranchHead(ctx, headSha); err != nil {
		return nil, err
	}
	providerActor, err := adapter.verifyActorAndPush(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := publishingLiveOpen(ctx, adapter, headSha); err != nil {
		return nil, err
	}

	db, err := openJournal(ctx.Journal)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	key := ctx.CommandId + ":forge-review:" + newID()
	req := contract.ForgeReviewRequest{
		HostId:        ctx.HostId,
		CommandId:     ctx.CommandId,
		ExecutionId:   ctx.ExecutionId,
		AgentToolKey:  key,
		Repo:          ref.Slug,
		Branch:        ctx.Branch,
		HeadSha:       headSha,
		ArtifactId:    artifactID,
		Description:   desc,
		GithubActor:   providerActor,
		Provider:      &ref.Provider,
		Host:          &ref.Host,
		ProviderActor: &providerActor,
	}
	if reqID != "" {
		req.RequestId = &reqID
	}
	if sourceExecID != "" {
		req.SourceExecutionId = &sourceExecID
	}
	if err := journalOnce(db, key, enc(req), contract.RouteForgeReview.Path, ""); err != nil {
		return nil, err
	}
	r, err := wait(db, "delegation_requests", key, 20, false)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errors.New("project-code-review-unconfirmed; inspect status before retry")
	}
	if r.Keys.Error.Set {
		problem := typed[struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}](r.Value)
		msg := strings.TrimSpace(problem.Message)
		if msg == "" {
			msg = strings.TrimSpace(problem.Error)
		}
		if msg == "" {
			msg = "review evidence rejected"
		}
		return nil, errors.New(msg)
	}
	reply := typedRaw[contract.ForgeReviewReply]([]byte(enc(r.Value)))
	if !reply.Verified || reply.ArtifactId != artifactID {
		return nil, errors.New("review evidence verification failed")
	}

	// Re-verify branch head and open PR/MR head immediately before status write to fence concurrent head movement.
	if err := forgeVerifyBranchHead(ctx, headSha); err != nil {
		return nil, err
	}
	pr, err := publishingLiveOpen(ctx, adapter, headSha)
	if err != nil {
		return nil, err
	}
	targetURL := ""
	if reply.TargetUrl != nil && *reply.TargetUrl != "" {
		targetURL = *reply.TargetUrl
	}
	if err := adapter.postCodeReview(ctx, headSha, desc, targetURL); err != nil {
		return nil, err
	}
	statusCreator, updatedAt, matched, err := adapter.readbackCodeReview(ctx, headSha, desc, targetURL)
	if err != nil {
		return nil, err
	}
	if !matched {
		return nil, errors.New("project-code-review-readback-unconfirmed; code-review status absent on reviewed head")
	}

	out := M{
		"action":            "code_review",
		"provider":          ref.Provider,
		"host":              ref.Host,
		"repo":              ref.Slug,
		"branch":            ctx.Branch,
		"kind":              adapter.kind(),
		"prNumber":          pr.Number,
		"number":            pr.Number,
		"prUrl":             pr.URL,
		"url":               pr.URL,
		"headSha":           headSha,
		"context":           "code-review",
		"state":             "success",
		"description":       desc,
		"artifactId":        reply.ArtifactId,
		"artifactSha256":    reply.ArtifactSha256,
		"providerActor":     providerActor,
		"githubActor":       providerActor,
		"fleetActor":        reply.Actor,
		"independentReview": reply.Independent,
		"readbackVerified":  true,
	}
	if reqID != "" {
		out["requestId"] = reqID
	}
	if sourceExecID != "" {
		out["sourceExecutionId"] = sourceExecID
	}
	if reply.OnBehalfOf != nil && *reply.OnBehalfOf != "" {
		out["onBehalfOf"] = *reply.OnBehalfOf
	}
	if reply.ReviewExecutionId != nil && *reply.ReviewExecutionId != "" {
		out["reviewExecutionId"] = *reply.ReviewExecutionId
	}
	if statusCreator != "" {
		out["statusCreator"] = statusCreator
	}
	if updatedAt != "" {
		out["updatedAt"] = updatedAt
	}
	if targetURL != "" {
		out["targetUrl"] = targetURL
	}
	if reply.Advice != nil && *reply.Advice != "" {
		out["advice"] = *reply.Advice
	}
	if ctx.ReportPublishing && ctx.HostId != "" && ctx.Journal != "" {
		recPR := pr
		recPR.HeadRefOid = headSha
		recPR.HeadRefName = firstStr(pr.HeadRefName, ctx.Branch)
		if !journalPublishingRecord(ctx, ref, adapter, "record_code_review", recPR, reqID, out, nil).Ok {
			return nil, errors.New("forge confirmed code-review status; Fleet publication receipt is unconfirmed")
		}
	}
	return out, nil
}

func recordPublishingToJournal(ctx forgeContext, ref contract.RepoRef, adapter publishingAdapter, action string, pr pubView, reqID string, rawResult M) {
	journalPublishingRecord(ctx, ref, adapter, action, pr, reqID, rawResult, nil)
}

func journalPublishingRecord(ctx forgeContext, ref contract.RepoRef, adapter publishingAdapter, action string, pr pubView, reqID string, rawResult M, failure *string) contract.PublishingHostRecordReply {
	reply, _ := journalPublishingAck(ctx, ref, adapter, action, pr, reqID, rawResult, failure)
	return reply
}

// mergeScopeAckWaitSeconds bounds the wait for the coordinator's merge-permission acknowledgment.
const mergeScopeAckWaitSeconds = 35

// mergeScopeAckKey groups earlier admissions of the same command, request and exact head for removal.
func mergeScopeAckKey(ctx forgeContext, reqID string, pr pubView, base string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{reqID, pr.HeadRefOid, strconv.FormatInt(pr.Number, 10), pr.HeadRefName, base}, "\x00")))
	return "pub:" + ctx.CommandId + ":merge-scope:" + hex.EncodeToString(sum[:16])
}

// journalPublishingAck is journalPublishingRecord that also names why no acknowledgment came back.
func journalPublishingAck(ctx forgeContext, ref contract.RepoRef, adapter publishingAdapter, action string, pr pubView, reqID string, rawResult M, failure *string) (contract.PublishingHostRecordReply, string) {
	draftRebase := action == contract.ForgeDraftRebaseCheck || action == contract.ForgeDraftRebaseConverted
	if (!ctx.ReportPublishing && action != contract.ForgeMergeScopeCheck && !draftRebase) || ctx.HostId == "" || ctx.Journal == "" || (pr.Number <= 0 && action != "record_code_review") {
		return contract.PublishingHostRecordReply{}, ""
	}
	observedAt := time.Now().UTC().Format(time.RFC3339Nano)
	journalResult := make(M, len(rawResult)+1)
	maps.Copy(journalResult, rawResult)
	journalResult["observedAt"] = observedAt
	autoMergeEnabled := pr.AutoMergeEnabled || pr.MergeQueued
	branch := firstStr(pr.HeadRefName, ctx.Branch)
	if action == "status" {
		// The coordinator's republish ownership proof trusts a status record's branch (T-FLT-1211): only the head
		// ref the forge reported names it, never the branch the caller asked about.
		branch = pr.HeadRefName
	}
	rec := contract.PublishingHostRecord{
		HostId:            ctx.HostId,
		CommandId:         optStr(ctx.CommandId),
		ExecutionId:       optStr(ctx.ExecutionId),
		RequestId:         optStr(reqID),
		Action:            optStr(action),
		ProjectId:         optStr(ctx.ProjectId),
		RepoId:            optStr(ctx.RepoId),
		Provider:          ref.Provider,
		Host:              ref.Host,
		Repo:              ref.Slug,
		Kind:              adapter.kind(),
		Number:            pr.Number,
		Title:             pr.Title,
		Url:               pr.URL,
		Branch:            branch,
		BaseBranch:        optStr(firstStr(pr.BaseRefName, ctx.Base)),
		HeadSha:           pr.HeadRefOid,
		IsDraft:           pr.IsDraft,
		State:             pr.State,
		AutoMergeEnabled:  &autoMergeEnabled,
		MergeMethod:       optStr(ctx.MergeMethod),
		Mergeable:         optStr(pr.Mergeable),
		SourceExecutionId: optStr(ctx.ExecutionId),
		Result:            json.RawMessage(enc(journalResult)),
		Error:             failure,
	}
	if action == contract.ForgeMergeScopeCheck {
		rec.SourceExecutionId = nil // The coordinator binds the source from the owning command.
	}
	if action == contract.ForgeMergeScopeCheck || draftRebase {
		if ctx.checkPublishingScope != nil {
			reply, err := ctx.checkPublishingScope(rec)
			if err != nil {
				return contract.PublishingHostRecordReply{}, "coordinator request failed: " + err.Error()
			}
			return reply, ""
		}
	}
	db, err := openJournal(ctx.Journal)
	if err != nil {
		return contract.PublishingHostRecordReply{}, "open journal: " + err.Error()
	}
	defer db.Close()
	key := "pub:" + ctx.CommandId + ":" + newID()
	if action == contract.ForgeMergeScopeCheck {
		// One key per call: a reply to an earlier call never settles this one. Earlier rows of the same request and
		// head are dropped, so a retry neither queues behind them nor accepts a stale or pre-veto answer; a failed drop
		// refuses the call.
		prefix := mergeScopeAckKey(ctx, reqID, pr, str0(rec.BaseBranch))
		if err := dropMergeScopeAcks(db, prefix, rec); err != nil {
			return contract.PublishingHostRecordReply{}, "drop earlier merge-permission acknowledgments: " + err.Error()
		}
		key = prefix + ":" + newID()
	}
	awaitReply := action == contract.ForgeMergeScopeCheck || draftRebase || action == "record_code_review" || failure != nil ||
		(projectpublisher.PushAction(action) && rawResult["publicationReadback"] != nil) ||
		rawResult["draftRebase"] == true
	if awaitReply {
		rec.AgentToolKey = &key
	}
	if err := journalOnce(db, key, enc(rec), contract.RoutePublishingRecord.Path, ""); err != nil {
		return contract.PublishingHostRecordReply{}, "journal the request: " + err.Error()
	}
	if !awaitReply {
		return contract.PublishingHostRecordReply{}, ""
	}
	seconds := 35
	if action == contract.ForgeMergeScopeCheck {
		seconds = mergeScopeAckWaitSeconds
	}
	deadline := time.Now().Add(time.Duration(seconds) * replyWaitSecond)
	reply, err := wait(db, "delegation_requests", key, seconds, false)
	switch {
	case err != nil:
		return contract.PublishingHostRecordReply{}, "read the stored reply: " + err.Error()
	case reply == nil:
		return contract.PublishingHostRecordReply{}, fmt.Sprintf("no coordinator acknowledgment within %ds (the request stays journalled until the next attempt removes it)", seconds)
	case reply.Keys.Error.Set:
		return contract.PublishingHostRecordReply{}, "coordinator answered with an error: " + string(enc(reply.Value))
	}
	out := typed[contract.PublishingHostRecordReply](reply.Value)
	if action == contract.ForgeMergeScopeCheck {
		if !mergeScopeInTime(time.Now(), deadline) {
			return out, fmt.Sprintf("no coordinator acknowledgment within %ds (response arrived after deadline)", seconds)
		}
	}
	return out, ""
}

func mergeScopeInTime(now, deadline time.Time) bool { return now.Before(deadline) }

func mergeScopeRefusal(reply contract.PublishingHostRecordReply) string {
	if !reply.Ok {
		return "coordinator answered ok:false"
	}
	if reply.MergeScopeChecked == nil {
		return "coordinator omitted mergeScopeChecked"
	}
	if !*reply.MergeScopeChecked {
		return "coordinator answered mergeScopeChecked:false"
	}
	return ""
}

// dropMergeScopeAcks removes the earlier acknowledgement keys and their pending
// deliveries in one transaction. A new journalOnce can only enqueue on either side.
func dropMergeScopeAcks(db *sql.DB, prefix string, scope contract.PublishingHostRecord) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// ':' precedes ';' in the journal's binary id order. The ranges select the
	// current same-scope keys and the old command's keys. Old keys have only a
	// UUID suffix, so verify the stored preflight and its exact scope.
	commandPrefix := "pub:" + str0(scope.CommandId)
	rows, err := tx.Query(`DELETE FROM delegation_requests
		WHERE (id >= ? AND id < ?)
		   OR (id >= ? AND id < ? AND instr(substr(id,length(?) + 1), ':') = 0 AND response IS NULL
		       AND CASE WHEN json_valid(body) THEN (
		           json_extract(body,'$.agentToolKey'), json_extract(body,'$.action'),
		           json_extract(body,'$.commandId'), json_extract(body,'$.executionId'),
		           json_extract(body,'$.hostId'), json_extract(body,'$.projectId'),
		           json_extract(body,'$.requestId'), json_extract(body,'$.provider'),
		           json_extract(body,'$.host'), lower(json_extract(body,'$.repo')),
		           json_extract(body,'$.number'), json_extract(body,'$.branch'),
		           json_extract(body,'$.baseBranch'), json_extract(body,'$.headSha')
		       ) IS (id, ?, ?, ?, ?, ?, ?, ?, ?, lower(?), ?, ?, ?, ?) ELSE 0 END
		       AND EXISTS (SELECT 1 FROM outbox WHERE route=? AND body=delegation_requests.body))
		RETURNING body`,
		prefix+":", prefix+";", commandPrefix+":", commandPrefix+";", commandPrefix+":",
		contract.ForgeMergeScopeCheck, scope.CommandId, scope.ExecutionId, scope.HostId, scope.ProjectId,
		scope.RequestId, scope.Provider, scope.Host, scope.Repo, scope.Number, scope.Branch, scope.BaseBranch, scope.HeadSha,
		contract.RoutePublishingRecord.Path)
	if err != nil {
		return err
	}
	defer rows.Close()
	var bodies []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return err
		}
		bodies = append(bodies, body)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, body := range bodies {
		if _, err := tx.Exec("DELETE FROM outbox WHERE route=? AND body=?", contract.RoutePublishingRecord.Path, body); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func firstStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func publishingCapabilitiesReply(ctx forgeContext, ref contract.RepoRef, adapter publishingAdapter) M {
	actions := []string{"capabilities", "status", "ci_logs"}
	if !ctx.ReadOnly {
		actions = append(actions, "publish_draft", "record_code_review", "mark_ready")
		if ctx.ProjectId != "" && ctx.CommandId != "" {
			closeAction := "close_pr"
			if ref.Provider == "gitlab" {
				closeAction = "close_mr"
			}
			actions = append(actions, closeAction, "fleet_branches_cleanup")
		}
		if ctx.AutoMerge {
			actions = append(actions, "request_merge", "cancel_merge_request")
		} else {
			actions = append(actions, "cancel_merge_request")
		}
	}
	return M{
		"provider":           ref.Provider,
		"host":               ref.Host,
		"repo":               ref.Slug,
		"kind":               adapter.kind(),
		"branch":             ctx.Branch,
		"baseBranch":         ctx.Base,
		"mergeMethod":        ctx.MergeMethod,
		"autoMerge":          ctx.AutoMerge,
		"staleBaseDays":      staleBaseDays(ctx),
		"branchUpdateMethod": branchUpdateMethod(ctx),
		"readOnly":           ctx.ReadOnly,
		"actions":            actions,
	}
}

func checkExpectedHeadAndSource(ctx forgeContext, expectedHeadSha, sourceExecID *string) (string, string, error) {
	sha := ""
	if expectedHeadSha != nil && *expectedHeadSha != "" {
		sha = strings.TrimSpace(*expectedHeadSha)
		if !validForgeHex40(sha) {
			return "", "", errors.New("invalid head_sha / expectedHeadSha: expected full 40-character lowercase commit sha")
		}
	}
	src := ctx.ExecutionId
	if ctx.requestAppPublishing != nil {
		src = "" // a host command runs as its own execution; the coordinator checked the source it names
	}
	if sourceExecID != nil && *sourceExecID != "" {
		if src != "" && *sourceExecID != src {
			return "", "", errors.New("sourceExecutionId does not match current execution")
		}
		src = *sourceExecID
	}
	return sha, src, nil
}

func executeRepublishDraft(ctx forgeContext, args publishingArgs) (M, error) {
	ref, adapter, err := validatePublishingContext(ctx)
	if err != nil {
		return nil, err
	}
	if ctx.ReadOnly {
		return nil, errors.New("project-forge-read-only")
	}
	reqID := strings.TrimSpace(str0(args.RequestId))
	expectedSha, srcExec, err := checkExpectedHeadAndSource(ctx, args.ExpectedHeadSha, args.SourceExecutionId)
	if err != nil {
		return nil, err
	}
	if !validForgeHex40(expectedSha) || !validForgeHex40(args.leaseSHA) || expectedSha == args.leaseSHA ||
		args.Number == nil || *args.Number <= 0 || reqID == "" {
		return nil, errors.New("rebase recovery requires the existing PR/MR number, distinct exact local and remote heads and requestId; read status and use the owning branch")
	}
	if args.ArtifactId != nil {
		return nil, errors.New("omit artifactId for this rebase recovery route; request independent review after publication")
	}
	if ctx.SkipWorktreeHead || ctx.Branch == "main" || ctx.Branch == strings.TrimPrefix(ctx.Base, "refs/heads/") {
		return nil, errors.New("publication authority unavailable")
	}
	if !strings.HasPrefix(ctx.Branch, "fleet/") || ctx.Branch != ctx.SessionBranch {
		return nil, errors.New("force_with_lease requires the granted fleet/* branch")
	}
	if err := forgeVerifyBranchHead(ctx, expectedSha); err != nil {
		return nil, err
	}
	ctx.Number, ctx.draftRebaseRead = *args.Number, true
	existing, facts, err := readDraftRebaseRequest(ctx, adapter, args.leaseSHA)
	if err != nil {
		return nil, err
	}
	converted := !existing.IsDraft
	var actor string
	if converted {
		if err := requireDraftRebaseConflict(ref, existing, facts); err != nil {
			return nil, err
		}
		actor, err = adapter.verifyActorAndPush(ctx)
		if err != nil {
			return nil, err
		}
	}
	admission, err := checkDraftRebase(ctx, ref, adapter, contract.ForgeDraftRebaseCheck, existing, reqID, nil)
	if err != nil {
		return nil, err
	}
	existing, facts, err = readDraftRebaseRequest(ctx, adapter, args.leaseSHA)
	if err != nil {
		return nil, err
	}
	if existing.IsDraft != !converted {
		return nil, errors.New("draft state changed during rebase recovery; read PR/MR status before retrying")
	}
	if converted {
		if err := requireDraftRebaseConflict(ref, existing, facts); err != nil {
			return nil, err
		}
		conversionErr := adapter.markDraft(ctx, existing)
		if errors.Is(conversionErr, errDraftConversionRefused) {
			return nil, fmt.Errorf("draft conversion refused; read PR/MR status before retrying: %w", conversionErr)
		}
		existing.IsDraft = conversionErr == nil
		// A lost response can still leave a draft event. Give the coordinator the
		// same receipt so it can attribute that event before a retry sees it.
		_, err := checkDraftRebase(ctx, ref, adapter, contract.ForgeDraftRebaseConverted, existing, reqID, M{
			"actor": actor, "eventIds": append([]string{}, admission.DraftRebaseEventIds...),
		})
		if conversionErr != nil {
			if err == nil {
				return nil, fmt.Errorf("Fleet left PR/MR #%d in draft after the conversion response was lost. Read status before retrying publication", existing.Number)
			}
			return nil, fmt.Errorf("draft conversion unconfirmed; read PR/MR and task status before retrying: %w", errors.Join(conversionErr, err))
		}
		if err != nil {
			return nil, fmt.Errorf("Fleet converted PR/MR #%d to draft; publication stopped. Read PR/MR and task status before retrying: %w", existing.Number, err)
		}
		existing, _, err = readDraftRebaseRequest(ctx, adapter, args.leaseSHA)
		if err != nil {
			return nil, fmt.Errorf("Fleet converted PR/MR #%d to draft; publication stopped. Read status before retrying: %w", ctx.Number, err)
		}
		if !existing.IsDraft {
			return nil, fmt.Errorf("Fleet converted PR/MR #%d to draft, but the request is ready again. Read status before retrying", ctx.Number)
		}
	}
	ctx.pushSource = expectedSha
	if err := adapter.pushBranch(ctx, ref, args.leaseSHA); err != nil {
		if converted {
			return nil, fmt.Errorf("Fleet left PR/MR #%d in draft after the push failed. Read the live branch and PR/MR status before retrying: %w", existing.Number, err)
		}
		return nil, err
	}
	updated, _, err := adapter.liveStatus(ctx, false)
	// The accepted lease push moved the branch; the request may still name the leased head for a while.
	if err != nil || updated.State != "OPEN" || !updated.IsDraft || updated.AutoMergeEnabled || updated.MergeQueued ||
		updated.Number != existing.Number || updated.HeadRefName != ctx.Branch || updated.BaseRefName != ctx.Base ||
		updated.HeadRefOid != expectedSha && updated.HeadRefOid != args.leaseSHA {
		if converted {
			return nil, fmt.Errorf("Fleet converted PR/MR #%d to draft and pushed, but readback is unconfirmed. Read the PR/MR and branch status before retrying", ctx.Number)
		}
		return nil, errors.New("rebase recovery readback unconfirmed; read the existing PR/MR status before retrying")
	}
	updated = withPushedHead(updated, expectedSha)
	out := M{
		"provider": ref.Provider, "host": ref.Host, "repo": ref.Slug, "branch": ctx.Branch, "baseBranch": ctx.Base,
		"kind": adapter.kind(), "number": updated.Number, "url": updated.URL, "headSha": updated.HeadRefOid,
		"isDraft": updated.IsDraft, "existing": true, "requestId": reqID,
	}
	if srcExec != "" {
		out["sourceExecutionId"] = srcExec
	}
	recordPublishingToJournal(ctx, ref, adapter, projectpublisher.RepublishDraft, updated, reqID, out)
	return out, nil
}

func readDraftRebaseRequest(ctx forgeContext, adapter publishingAdapter, lease string) (pubView, M, error) {
	pr, facts, err := adapter.liveStatus(ctx, false)
	if err != nil {
		return pubView{}, nil, err
	}
	if pr.Number != ctx.Number || pr.HeadRefName != ctx.Branch || pr.BaseRefName != ctx.Base {
		return pubView{}, nil, errors.New("rebase recovery needs the open PR/MR for the granted branch and target; read status")
	}
	if pr.State != "OPEN" {
		return pubView{}, nil, fmt.Errorf("PR/MR #%d is not open (forge state %q); read status before retrying", pr.Number, pr.State)
	}
	if pr.HeadRefOid != lease {
		return pubView{}, nil, fmt.Errorf("stale remote lease: PR/MR #%d is on %s; read status and reconcile the branch before retrying", pr.Number, pr.HeadRefOid)
	}
	if pr.AutoMergeEnabled || pr.MergeQueued {
		return pubView{}, nil, errors.New("rebase recovery requires an open PR/MR with no active merge request; contact the orchestrator")
	}
	return pr, facts, nil
}

func requireDraftRebaseConflict(ref contract.RepoRef, pr pubView, facts M) error {
	hasConflicts, _ := facts["has_conflicts"].(bool)
	if contract.ForgeBaseState(ref.Provider, pr.Mergeable, pr.MergeStateStatus, hasConflicts, pr.HeadRefOid, time.Now()).Class != contract.BaseStateConflict {
		return fmt.Errorf("PR/MR #%d is ready for review; rebase here requires a confirmed target-branch conflict. Read status", pr.Number)
	}
	return nil
}

func checkDraftRebase(ctx forgeContext, ref contract.RepoRef, adapter publishingAdapter, action string, pr pubView, request string, facts M) (contract.PublishingHostRecordReply, error) {
	reply, cause := journalPublishingAck(ctx, ref, adapter, action, pr, request, facts, nil)
	if !reply.Ok || reply.DraftRebaseChecked == nil || !*reply.DraftRebaseChecked || cause != "" {
		return reply, fmt.Errorf("Fleet could not confirm draft rebase ownership and stops (%s); read task and PR/MR status before retrying",
			firstStr(cause, "coordinator acknowledgment missing"))
	}
	return reply, nil
}

func applyStaleBaseMetadata(out M, u staleBaseUpdate) M {
	if !u.Updated || out == nil {
		return out
	}
	out["branchUpdated"] = true
	out["previousHeadSha"] = u.PreviousHeadSha
	out["updateMethod"] = u.Method
	out["staleBaseAgeDays"] = u.AgeDays
	out["staleBaseThresholdDays"] = u.ThresholdDays
	return out
}

func executePublishingAction(ctx forgeContext, action string, args publishingArgs) (M, error) {
	ctx, cleanup, err := privatePublishingCheckout(ctx)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	var staleUpdate staleBaseUpdate
	if ref, ok := ctx.resolvedRef(); ok && projectpublisher.Required(ref) {
		if action == "publish_draft" && projectpublisher.Serves(ctx.ProjectId, ref) && ctx.HostId != "" &&
			contract.ForgeRepoGranted(ctx.Repositories, ref) {
			args, staleUpdate, err = ensureFreshBaseBeforePublish(ctx, args)
			if err != nil {
				return nil, err
			}
			if staleUpdate.Updated && staleUpdate.Method == "rebase" {
				statusOut, statusErr := appPublishing(ctx, ref, "status", publishingArgs{})
				if statusErr != nil {
					return nil, fmt.Errorf("stale base rebase updated head to %s, but live PR status could not be checked: %w", staleUpdate.HeadSha, statusErr)
				}
				pr := typed[forgePRView](statusOut)
				if strings.EqualFold(pr.State, "OPEN") {
					if !pr.IsDraft {
						return nil, fmt.Errorf("stale base rebase updated head to %s, but PR #%d is ready for review; use reviewed rebase recovery", staleUpdate.HeadSha, pr.Number)
					}
					if pr.Number <= 0 || !validForgeHex40(pr.HeadRefOid) {
						return nil, fmt.Errorf("stale base rebase updated head to %s, but live draft PR lease is unavailable", staleUpdate.HeadSha)
					}
					action = projectpublisher.RepublishDraft
					num := pr.Number
					args.Number = &num
					args.leaseSHA = pr.HeadRefOid
					args.ExpectedHeadSha = &staleUpdate.HeadSha
					args.ArtifactId = nil
					if args.RequestId == nil || strings.TrimSpace(*args.RequestId) == "" {
						id := newID()
						args.RequestId = &id
					}
				}
			}
		}
		out, err := appPublishing(ctx, ref, action, args)
		if err == nil && staleUpdate.Updated {
			syncUpdatedPrivateWorktree(ctx, staleUpdate.HeadSha)
		}
		return applyStaleBaseMetadata(out, staleUpdate), err
	}
	if args.PackArtifactId != nil {
		return nil, errors.New("publishing pack resume is only granted for the Fleet repository App")
	}
	if action == projectpublisher.RepublishDraft {
		return executeRepublishDraft(ctx, args)
	}
	ref, adapter, err := validatePublishingContext(ctx)
	if err != nil {
		return nil, err
	}
	if action == "capabilities" {
		return publishingCapabilitiesReply(ctx, ref, adapter), nil
	}
	if ctx.ReadOnly && action != "status" {
		return nil, errors.New("project-forge-read-only")
	}
	if action == "publish_draft" {
		args, staleUpdate, err = ensureFreshBaseBeforePublish(ctx, args)
		if err != nil {
			return nil, err
		}
	}
	reqID := ""
	if args.RequestId != nil {
		reqID = strings.TrimSpace(*args.RequestId)
	}
	expectedSha, srcExec, err := checkExpectedHeadAndSource(ctx, args.ExpectedHeadSha, args.SourceExecutionId)
	if err != nil {
		return nil, err
	}

	switch action {
	case "status":
		view, rawMap, err := adapter.liveStatus(ctx, true)
		if err != nil {
			return nil, err
		}
		if rawMap == nil {
			rawMap = M{"state": view.State, "published": false, "provider": ref.Provider, "host": ref.Host,
				"repo": ref.Slug, "kind": adapter.kind(), "branch": ctx.Branch}
		}
		if expectedSha != "" {
			rawMap["expectedHeadSha"] = expectedSha
			rawMap["headMatchesExpected"] = view.HeadRefOid == expectedSha
		}
		if contract.DeclaresNoMergeQueue(ctx.ProjectId, ref, ctx.Base) && view.BaseRefName == ctx.Base {
			rawMap["mergeQueuePolicy"] = "none"
			if view.QueueEnabled != nil {
				rawMap["isMergeQueueEnabled"] = *view.QueueEnabled
			}
		}
		if strings.EqualFold(view.State, "OPEN") || strings.EqualFold(view.State, "OPENED") {
			hasConflicts, _ := rawMap["has_conflicts"].(bool)
			obs := contract.ForgeBaseState(ref.Provider, view.Mergeable, view.MergeStateStatus, hasConflicts, view.HeadRefOid, time.Now().UTC())
			upToDateRequired := strings.EqualFold(strings.TrimSpace(obs.Raw), "need_rebase")
			if advice := contract.FormatBaseAdvice(obs, view.BaseRefName, upToDateRequired); advice != "" {
				rawMap["advice"] = advice
			}
		}
		recordPublishingToJournal(ctx, ref, adapter, action, view, reqID, rawMap)
		return rawMap, nil

	case "publish_draft":
		if args.Title == nil || args.Body == nil || strings.TrimSpace(*args.Title) == "" {
			return nil, errors.New("invalid publication request")
		}
		if ctx.SkipWorktreeHead || ctx.Branch == "main" || ctx.Branch == strings.TrimPrefix(ctx.Base, "refs/heads/") {
			return nil, errors.New("publication authority unavailable")
		}
		if args.leaseSHA != "" && (!strings.HasPrefix(ctx.Branch, "fleet/") || ctx.Branch != ctx.SessionBranch) {
			return nil, errors.New("force_with_lease requires the granted fleet/* branch")
		}
		if expectedSha != "" {
			if err := forgeVerifyBranchHead(ctx, expectedSha); err != nil {
				return nil, err
			}
		}
		if staleUpdate.Updated && staleUpdate.Method == "rebase" && args.leaseSHA == "" &&
			strings.HasPrefix(ctx.Branch, "fleet/") && ctx.Branch == ctx.SessionBranch {
			if existing, ok, err := adapter.findOpen(ctx); err == nil && ok && existing.IsDraft && validForgeHex40(existing.HeadRefOid) {
				args.leaseSHA = existing.HeadRefOid
			}
		}
		// Read the head once and push exactly that object, so the receipt and the push name the same commit
		// even if the branch moves meanwhile. Unreadable: refuse, since no commit can bind the receipt.
		pushed := forgeLocalHead(ctx)
		if pushed == "" {
			return nil, errors.New("publication head unreadable: refusing to push without a commit to bind the receipt to")
		}
		pushCtx := ctx
		pushCtx.pushSource = pushed
		if err := adapter.pushBranch(pushCtx, ref, args.leaseSHA); err != nil {
			return nil, err
		}
		if staleUpdate.Updated {
			syncUpdatedPrivateWorktree(ctx, staleUpdate.HeadSha)
		}
		if existing, ok, err := adapter.findOpen(ctx); err != nil {
			return nil, err
		} else if ok {
			existing = withPushedHead(existing, pushed)
			out := M{
				"provider": ref.Provider, "host": ref.Host, "repo": ref.Slug, "branch": ctx.Branch, "baseBranch": ctx.Base,
				"kind": adapter.kind(), "number": existing.Number, "url": existing.URL, "headSha": existing.HeadRefOid,
				"isDraft": existing.IsDraft, "existing": true,
			}
			applyStaleBaseMetadata(out, staleUpdate)
			if reqID != "" {
				out["requestId"] = reqID
			}
			if srcExec != "" {
				out["sourceExecutionId"] = srcExec
			}
			recordPublishingToJournal(ctx, ref, adapter, action, existing, reqID, out)
			return out, nil
		}
		created, err := adapter.createDraft(ctx, *args.Title, *args.Body)
		if err != nil {
			return nil, err
		}
		created = withPushedHead(created, pushed)
		out := M{
			"provider": ref.Provider, "host": ref.Host, "repo": ref.Slug, "branch": ctx.Branch, "baseBranch": ctx.Base,
			"kind": adapter.kind(), "number": created.Number, "url": created.URL, "headSha": created.HeadRefOid,
			"isDraft": true, "existing": false,
		}
		applyStaleBaseMetadata(out, staleUpdate)
		if reqID != "" {
			out["requestId"] = reqID
		}
		if srcExec != "" {
			out["sourceExecutionId"] = srcExec
		}
		recordPublishingToJournal(ctx, ref, adapter, action, created, reqID, out)
		return out, nil

	case "record_code_review":
		if args.ExpectedHeadSha == nil || args.ArtifactId == nil || args.Description == nil {
			return nil, errors.New("invalid publication request")
		}
		return verifyCodeReviewEvidence(ctx, ref, adapter, *args.ExpectedHeadSha, *args.ArtifactId, *args.Description, reqID, srcExec)

	case projectpublisher.EditBody:
		pr, err := publishingLiveOpen(ctx, adapter, expectedSha)
		if err != nil {
			return nil, err
		}
		if pr.AutoMergeEnabled || pr.MergeQueued {
			return nil, errors.New("the description cannot change after its merge is requested; nothing was changed")
		}
		if err := editForgeBody(ctx, adapter, pr.Number, *args.Replaces, *args.Body); err != nil {
			return nil, err
		}
		out := M{"action": action, "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug, "branch": ctx.Branch,
			"kind": adapter.kind(), "number": pr.Number, "url": pr.URL, "headSha": pr.HeadRefOid, "isDraft": pr.IsDraft}
		recordPublishingToJournal(ctx, ref, adapter, action, pr, reqID, out)
		return out, nil

	case "mark_ready":
		pr, err := publishingLiveOpen(ctx, adapter, expectedSha)
		if err != nil {
			return nil, err
		}
		if !pr.IsDraft {
			out := M{
				"action": "mark_ready", "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug,
				"branch": firstStr(pr.HeadRefName, ctx.Branch), "kind": adapter.kind(),
				"requested": true, "alreadyReady": true, "isDraft": false,
				"prNumber": pr.Number, "number": pr.Number, "prUrl": pr.URL, "url": pr.URL,
				"headSha": pr.HeadRefOid, "note": "Pull/merge request is already ready for review.",
			}
			if reqID != "" {
				out["requestId"] = reqID
			}
			recordPublishingToJournal(ctx, ref, adapter, action, pr, reqID, out)
			return out, nil
		}
		if err := adapter.markReady(ctx, pr); err != nil {
			return nil, err
		}
		pr.IsDraft = false
		out := M{
			"action": "mark_ready", "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug,
			"branch": firstStr(pr.HeadRefName, ctx.Branch), "kind": adapter.kind(),
			"requested": true, "alreadyReady": false, "isDraft": false,
			"prNumber": pr.Number, "number": pr.Number, "prUrl": pr.URL, "url": pr.URL,
			"headSha": pr.HeadRefOid, "note": "Read status to establish the resulting state; required checks and independent review still apply.",
		}
		if reqID != "" {
			out["requestId"] = reqID
		}
		recordPublishingToJournal(ctx, ref, adapter, action, pr, reqID, out)
		return out, nil

	case "request_merge":
		if !ctx.AutoMerge {
			return nil, errors.New("project auto-merge not granted")
		}
		method := ctx.MergeMethod
		if method != "squash" && method != "merge" && method != "rebase" {
			return nil, errors.New("project merge method unavailable")
		}
		if args.MergeMethod != nil && *args.MergeMethod != "" {
			if *args.MergeMethod != method {
				return nil, errors.New("merge method differs from project integration policy")
			}
		}
		pr, err := publishingLiveOpen(ctx, adapter, expectedSha)
		if err != nil {
			return nil, err
		}
		if pr.IsDraft {
			return nil, errors.New("pull/merge request is still a draft; mark ready before enabling auto-merge")
		}
		if pr.BaseRefName == "" || pr.BaseRefName != ctx.Base {
			return nil, errors.New("pull/merge request target branch differs from the project publishing base")
		}
		declared := contract.DeclaresNoMergeQueue(ctx.ProjectId, ref, pr.BaseRefName)
		if declared {
			if err := declaredNoQueueAdmission(ctx, ref, pr, expectedSha); err != nil {
				return nil, err
			}
			if _, err := adapter.verifyActorAndPush(ctx); err != nil {
				return nil, err
			}
		}
		if declared || ctx.ReportPublishing || ctx.CommandId != "" && ctx.HostId != "" {
			if reqID == "" {
				reqID = newID()
			}
			var preflight M
			if declared {
				preflight = M{"mergeQueuePolicy": "none"}
			}
			reply, cause := journalPublishingAck(ctx, ref, adapter, contract.ForgeMergeScopeCheck, pr, reqID, preflight, nil)
			if err := coordinatorAdmission(reply, cause, declared); err != nil {
				return nil, err
			}
			pr.NoQueueAdmitted = declared
		}
		if err := adapter.requestMerge(ctx, &pr, method); err != nil {
			if contract.IsMergeRefusal(err.Error()) {
				reply := journalPublishingRecord(ctx, ref, adapter, action, pr, reqID, nil, optStr(err.Error()))
				detail := contract.MergePermissionProblemDetail(err.Error(), str0(reply.ProblemCode))
				return M{"number": pr.Number, "headSha": pr.HeadRefOid, "branch": pr.HeadRefName, "baseBranch": firstStr(pr.BaseRefName, ctx.Base)}, errors.New(detail)
			}
			return nil, err
		}
		pr.AutoMergeEnabled = pr.State != "MERGED"
		out := M{
			"action": "request_merge", "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug,
			"branch": firstStr(pr.HeadRefName, ctx.Branch), "kind": adapter.kind(),
			"requested": true, "autoMergeEnabled": pr.AutoMergeEnabled, "mergeMethod": method,
			"prNumber": pr.Number, "number": pr.Number, "prUrl": pr.URL, "url": pr.URL,
			"headSha": pr.HeadRefOid, "note": "Read status to establish the resulting state; required checks and independent review still apply.",
		}
		if declared {
			out["mergeQueuePolicy"] = "none"
		}
		if declared || pr.State == "MERGED" {
			out["state"] = pr.State
		}
		if pr.State == "MERGED" {
			out["note"] = "The forge confirmed the expected head merged. Read status to verify the resulting state."
		}
		if pr.MergeQueued {
			out["mergeQueued"] = true
			out["note"] = "GitLab merge request queued via merge-queue. Read status to confirm queue membership."
		}
		if reqID != "" {
			out["requestId"] = reqID
		}
		recordPublishingToJournal(ctx, ref, adapter, action, pr, reqID, out)
		return out, nil

	case projectpublisher.ClosePR:
		if !ctx.SkipWorktreeHead || ctx.checkpointRetirement == nil {
			return nil, errors.New("close_pr requires a coordinator publishing command")
		}
		return closeForgeRequest(ctx, ref, expectedSha, reqID, str0(args.Body))

	case "cancel_merge_request":
		pr, err := publishingLiveOpen(ctx, adapter, expectedSha)
		cancelled, alreadyInactive := false, true // a closed or merged request has no merge left to cancel
		if !errors.Is(err, errPublishingEnded) {
			if err != nil {
				return nil, err
			}
			if cancelled, alreadyInactive, err = adapter.cancelMergeRequest(ctx, pr); err != nil {
				return nil, err
			}
		}
		pr.AutoMergeEnabled = false
		pr.MergeQueued = false
		out := M{
			"action": "cancel_merge_request", "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug,
			"branch": firstStr(pr.HeadRefName, ctx.Branch), "kind": adapter.kind(),
			"cancelled": cancelled, "alreadyInactive": alreadyInactive, "autoMergeEnabled": false,
			"prNumber": pr.Number, "number": pr.Number, "prUrl": pr.URL, "url": pr.URL,
			"headSha": pr.HeadRefOid, "state": pr.State,
		}
		if reqID != "" {
			out["requestId"] = reqID
		}
		recordPublishingToJournal(ctx, ref, adapter, action, pr, reqID, out)
		return out, nil
	}
	return nil, errors.New("invalid publication request")
}

// publishingCall answers one tools/call of the unified project-publishing MCP server.
func publishingCall(name string, arguments, context any) (any, error) {
	if name == "close_pr" || name == "close_mr" || name == "fleet_branches_cleanup" {
		return publishingHygieneCall(name, arguments, typed[forgeContext](context))
	}
	if name == "ci_logs" {
		return ciLogsCall(arguments, typed[forgeContext](context))
	}
	keys, ok := jClone(arguments).(M)
	if !ok {
		keys = M{}
	}
	allowed := map[string]map[string]bool{
		"capabilities":         {},
		"publish_draft":        {"requestId": true, "title": true, "body": true, "replaces": true, "expectedHeadSha": true, "sourceExecutionId": true, "expectedRemoteHeadSha": true, "number": true, "artifactId": true, "packArtifactId": true},
		"status":               {"expectedHeadSha": true},
		"record_code_review":   {"requestId": true, "expectedHeadSha": true, "artifactId": true, "description": true, "sourceExecutionId": true},
		"mark_ready":           {"requestId": true, "expectedHeadSha": true, "releaseNow": true, "sourceExecutionId": true},
		"request_merge":        {"requestId": true, "expectedHeadSha": true, "mergeMethod": true, "sourceExecutionId": true},
		"cancel_merge_request": {"requestId": true, "expectedHeadSha": true, "sourceExecutionId": true},
	}
	schemaKeys, known := allowed[name]
	if !known {
		return nil, errors.New("invalid publication request")
	}
	for k := range keys {
		if !schemaKeys[k] {
			return nil, errors.New("invalid publication request")
		}
	}
	a := typed[publishingArgs](keys)
	if name == "publish_draft" {
		_, lease := keys["expectedRemoteHeadSha"]
		_, number := keys["number"]
		_, artifact := keys["artifactId"]
		_, pack := keys["packArtifactId"]
		if artifact && a.ArtifactId == nil {
			return nil, errors.New("invalid review artifact ID")
		}
		if pack && a.PackArtifactId == nil {
			return nil, errors.New("invalid publishing pack artifact ID")
		}
		if a.Replaces != nil {
			if lease || number || artifact || pack || *a.Replaces == "" || a.Body == nil {
				return nil, errors.New("replaces takes the exact old passage and the new one in body, and no rebase or pack fields")
			}
			name = projectpublisher.EditBody
		} else if lease || number || artifact {
			name = projectpublisher.RepublishDraft
			a.leaseSHA = str0(a.ExpectedRemoteHeadSha)
		}
	}
	ctx := typed[forgeContext](context)
	if a.ReleaseNow != nil {
		if ref, ok := ctx.resolvedRef(); !ok || !projectpublisher.Own(ref) {
			return nil, errors.New("releaseNow works only in Fleet's own repository; nothing was changed. Call mark_ready without it")
		}
	}
	out, err := executePublishingAction(ctx, name, a)
	if err != nil {
		return nil, err
	}
	return mcpText(out, &no), nil
}

func publishingHygieneCall(name string, arguments any, ctx forgeContext) (any, error) {
	if ctx.ReadOnly || ctx.Journal == "" || ctx.ProjectId == "" || ctx.CommandId == "" {
		return nil, errors.New("Publishing hygiene requires a granted write execution")
	}
	args, ok := jClone(arguments).(M)
	if !ok {
		return nil, errors.New("Invalid publishing hygiene arguments")
	}
	for key := range args {
		switch key {
		case "requestId", "preview", "number", "branch", "expectedHeadSha":
		default:
			return nil, fmt.Errorf("Invalid publishing hygiene argument %s", key)
		}
	}
	if _, ok := args["preview"].(bool); !ok {
		return nil, errors.New("Expected preview: true for preview or preview: false for confirmation")
	}
	args["operation"] = name
	if ctx.RepoId != "" {
		args["repoId"] = ctx.RepoId
	}
	const operation = "publishing_forge_hygiene"
	db, err := openJournal(ctx.Journal)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return delegationCall(operation, args, &delegationContext{
		HostId: &ctx.HostId, CommandId: &ctx.CommandId, ProjectId: &ctx.ProjectId,
		ExecutionId: jsonValue{Set: true, V: ctx.ExecutionId}, Operations: []fleetOperation{{Name: operation}},
	}, db)
}

// forgeCall answers one tools/call of the legacy project-forge MCP server (additive compatibility alias).
func forgeCall(name string, arguments, context any) (any, error) {
	if name == "ci_logs" {
		return ciLogsCall(arguments, typed[forgeContext](context))
	}
	keys, _ := jClone(arguments).(M)
	a := typed[forgeArgs](keys)
	validDelivery := (a.Action == "status" || a.Action == "ready" || a.Action == "auto_merge") && len(keys) == 1 ||
		a.Action == "code_review" && len(keys) == 4 && a.HeadSha != nil && a.ArtifactId != nil && a.Description != nil ||
		a.Action == "fetch" && len(keys) == 2 && a.Branch != nil
	leaseSHA := ""
	publishKeys := 2
	if _, hasLease := keys["force_with_lease"]; name == "publish_draft" && hasLease {
		leaseSHA = str0(a.ForceWithLease)
		if !validForgeHex40(leaseSHA) {
			return nil, errors.New("invalid force_with_lease: expected full 40-character lowercase remote commit sha")
		}
		publishKeys++
	}
	if (name == "publish_draft" && (len(keys) != publishKeys || a.Title == nil || a.Body == nil || strings.TrimSpace(*a.Title) == "")) || (name == "delivery" && !validDelivery) || (name != "publish_draft" && name != "delivery") {
		return nil, errors.New("invalid publication request")
	}
	ctx := typed[forgeContext](context)
	if name == "publish_draft" {
		out, err := executePublishingAction(ctx, "publish_draft", publishingArgs{Title: a.Title, Body: a.Body, leaseSHA: leaseSHA})
		if err != nil {
			return nil, err
		}
		if out["packArtifactId"] != nil {
			return mcpText(out, &no), nil
		}
		return mcpText(M{"url": out["url"], "number": out["number"], "existing": out["existing"]}, &no), nil
	}
	if a.Action == "fetch" {
		if hardenedGit("check-ref-format", "refs/heads/"+*a.Branch).Run() != nil {
			return nil, errors.New("invalid branch: expected the name of one branch of this repository")
		}
		if privateGitPathExists(filepath.Dir(ctx.Workdir)) { // the turn's own, which host Git does not open (privatePublishingCheckout)
			return nil, errors.New("fetch-unsupported: this run has a private Git folder; publish_draft refreshes the base itself")
		}
		if err := fetchStaleBaseRef(ctx, *a.Branch); err != nil {
			return nil, err
		}
		head, err := teardownGit(ctx.Workdir, "rev-parse", "--verify", "refs/remotes/origin/"+*a.Branch)
		if err != nil {
			return nil, err
		}
		return mcpText(M{"ref": "origin/" + *a.Branch, "headSha": head}, &no), nil
	}
	mapped := a.Action
	switch a.Action {
	case "ready":
		mapped = "mark_ready"
	case "auto_merge":
		mapped = "request_merge"
	case "code_review":
		mapped = "record_code_review"
	}
	out, err := executePublishingAction(ctx, mapped, publishingArgs{
		ExpectedHeadSha: a.HeadSha,
		ArtifactId:      a.ArtifactId,
		Description:     a.Description,
	})
	if err != nil {
		return nil, err
	}
	if a.Action == "ready" || a.Action == "auto_merge" {
		out["action"] = a.Action
	}
	return mcpText(out, &no), nil
}

func forgeGranted(repo string) bool {
	if repo == "" {
		return false
	}
	ref, ok := contract.ParseRepoRemote("https://github.com/"+repo+".git", "github", "github.com")
	if !ok {
		return false
	}
	return contract.ForgeRepoGranted(os.Getenv("FLEET_FORGE_REPOSITORIES"), ref)
}

func forgeRepoGrantedRef(ref contract.RepoRef) bool {
	return contract.ForgeRepoGranted(os.Getenv("FLEET_FORGE_REPOSITORIES"), ref)
}

// publishingSourceWorktree recovers the workspace from the executor's own retained command journal.
// The launch's MCP directory is temporary and is not a parent of the managed workspace.
func (e *executor) publishingSourceWorktree(execution string) (string, error) {
	rows, err := e.db.Query(`SELECT body FROM commands
		WHERE json_valid(body) AND json_extract(body,'$.executionId')=?
		AND json_extract(body,'$.kind') IN ('start','input')`, execution)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var session, key string
	found := false
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return "", err
		}
		cmd := commandOf(body)
		if cmd.Start == nil && cmd.Input == nil {
			return "", errors.New("invalid source execution command")
		}
		sourceSession, err := idOf(cmd, "sessionId")
		if err != nil {
			return "", errors.New("invalid source execution session")
		}
		payload, err := startPayload(cmd)
		if err != nil {
			return "", errors.New("invalid source execution payload")
		}
		workspace := str0(payload.WorkspaceKey)
		if found && (session != sourceSession || key != workspace) {
			return "", errors.New("ambiguous source execution workspace")
		}
		session, key, found = sourceSession, workspace, true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if !found {
		return "", errors.New("source execution command unavailable")
	}
	dir := e.commandDir(session, key)
	worktree := filepath.Join(dir, "worktree")
	if !e.insideDirs(dir) || !e.insideDirs(worktree) || !exists(filepath.Join(worktree, ".git")) {
		return "", errors.New("source execution worktree unavailable on host")
	}
	return worktree, nil
}

// forgeReadiness checks readiness for a GitHub or GitLab repository binding.
func forgeReadiness(remote string) string {
	return publishingReadiness(context.Background(), remote, "", "")
}

func publishingReadiness(prepare context.Context, remote, forgeHint, hostHint string) string {
	return publishingReadinessContext(prepare, nil, remote, forgeHint, hostHint)
}

func publishingReadinessContext(prepare, observation context.Context, remote, forgeHint, hostHint string) string {
	ref, ok := contract.ParseRepoRemote(remote, forgeHint, hostHint)
	if !ok || !forgeRepoGrantedRef(ref) {
		return "forge-repository-not-granted"
	}
	if projectpublisher.Required(ref) {
		if os.Getenv("FLEET_HOST_ID") != projectpublisher.Executor {
			if _, err := exec.LookPath("git"); err != nil {
				return "repository-app-source-git-unavailable"
			}
			return ""
		}
		parent := observation
		if parent == nil {
			parent = context.Background()
		}
		if v := appProbeContext(parent, ref.Slug, 5*time.Second); !v.Ready {
			return firstStr(v.Reason, "repository-app-publisher-unready")
		}
		return ""
	}
	store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
	ctx := forgeContext{
		Provider:       ref.Provider,
		Host:           ref.Host,
		Repo:           ref.Slug,
		Remote:         remote,
		Store:          store,
		GlabStore:      resolveGlabStore(store),
		Home:           os.TempDir(),
		CredentialHome: os.Getenv("HOME"),
		Workdir:        os.TempDir(),
		prepare:        prepare,
		observation:    observation,
	}
	if !ctx.hasCredentialStore(ref.Provider) {
		return "forge-credential-store-missing"
	}
	if _, err := adapterFor(ref).verifyActorAndPush(ctx); err != nil {
		return err.Error()
	}
	return ""
}

func (e *executor) runPublishingCommand(cmd contract.Command, execution, cid string) error {
	if cmd.Publishing == nil || cmd.Publishing.Payload == nil {
		return e.finish(cmd, "failed", "")
	}
	p := cmd.Publishing.Payload
	if p.Action == "rerun_failed" && p.CiRecovery != nil {
		return e.runCIRerunCommand(cmd, execution, cid)
	}
	store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
	var num, hygieneRepoID int64
	if p.HygieneRepositoryId != nil {
		hygieneRepoID = *p.HygieneRepositoryId
	}
	if p.Number != nil {
		num = *p.Number
	}
	skipHead := (!projectpublisher.PushAction(p.Action) && p.Action != "record_code_review") || p.PackArtifactId != nil
	workdir := os.TempDir()
	var sourceErr error
	if !skipHead {
		sourceErr = errors.New("source execution worktree unavailable on host")
		if p.SourceExecutionId != nil && *p.SourceExecutionId != "" {
			workdir, sourceErr = e.publishingSourceWorktree(*p.SourceExecutionId)
		}
	}
	ctx := forgeContext{
		Repositories:       os.Getenv("FLEET_FORGE_REPOSITORIES"),
		CredentialHome:     os.Getenv("HOME"),
		Provider:           p.Provider,
		Host:               p.Host,
		Repo:               p.Repo,
		Remote:             str0(p.Remote),
		Base:               p.BaseBranch,
		Branch:             str0(p.Branch),
		Prefix:             str0(p.Prefix),
		Number:             num,
		AutoMerge:          p.AutoMerge,
		MergeMethod:        p.MergeMethod,
		StaleBaseDays:      p.StaleBaseDays,
		BranchUpdateMethod: str0(p.BranchUpdateMethod),
		Workdir:            workdir,
		Home:               firstStr(os.Getenv("HOME"), os.TempDir()),
		Store:              store,
		GlabStore:          resolveGlabStore(store),
		HostId:             e.host,
		CommandId:          cid,
		ExecutionId:        execution,
		ProjectId:          p.ProjectId,
		RepoId:             str0(p.RepoId),
		Journal:            filepath.Join(e.root, "journal.sqlite"),
		SkipWorktreeHead:   skipHead,
		KeepBranch:         p.KeepBranch != nil && *p.KeepBranch,
		HygieneStep:        str0(p.HygieneStep), HygieneRequestState: str0(p.HygieneRequestState),
		HygieneRepositoryID: hygieneRepoID,
		checkPublishingScope: func(r contract.PublishingHostRecord) (contract.PublishingHostRecordReply, error) {
			client := newTransferClient(e.url, e.token, e.host, accessToken(accessFile()))
			reply, failure := transferReply(client, contract.RoutePublishingRecord, r)
			if failure != nil {
				return reply, failure
			}
			return reply, nil
		},
		checkpointRetirement: func(r contract.PublishingRetirementRequest) (contract.PublishingRetirementReply, error) {
			r.HostId, r.ExecutionId, r.CommandId = e.host, execution, cid
			client := newTransferClient(e.url, e.token, e.host, accessToken(accessFile()))
			reply, failure := transferReply(client, contract.RoutePublishingRetirement, r)
			if failure != nil {
				return reply, failure
			}
			return reply, nil
		},
		requestAppPublishing: func(r contract.PublishingAppRequest) (contract.PublishingAppReply, error) {
			client := newTransferClient(e.url, e.token, e.host, accessToken(accessFile()))
			reply, f := transferReply(client, contract.RoutePublishingApp, r)
			if f != nil {
				return reply, f
			}
			return reply, nil
		},
	}
	if p.PackArtifactId != nil {
		ctx.openPublishingPack = func() (io.ReadCloser, error) {
			client := newTransferClient(e.url, e.token, e.host, accessToken(accessFile()))
			return client.publishingPack(cid, *p.PackArtifactId, str0(p.ExpectedHeadSha))
		}
	}
	var mergeMethod *string
	if p.MergeMethod != "" {
		mergeMethod = &p.MergeMethod
	}
	var res M
	var err error
	if sourceErr != nil {
		err = sourceErr
	} else {
		res, err = executePublishingAction(ctx, p.Action, publishingArgs{
			RequestId:         &p.RequestId,
			Title:             p.Title,
			Body:              p.Body,
			ExpectedHeadSha:   p.ExpectedHeadSha,
			ArtifactId:        p.ArtifactId,
			Description:       p.Description,
			MergeMethod:       mergeMethod,
			SourceExecutionId: p.SourceExecutionId,
			Number:            p.Number,
			leaseSHA:          str0(p.Lease),
		})
	}
	rec := contract.PublishingHostRecord{
		HostId:            e.host,
		CommandId:         &cid,
		ExecutionId:       &execution,
		RequestId:         &p.RequestId,
		Action:            &p.Action,
		ProjectId:         &p.ProjectId,
		RepoId:            p.RepoId,
		Provider:          p.Provider,
		Host:              p.Host,
		Repo:              p.Repo,
		Kind:              map[string]string{"github": "pull_request", "gitlab": "merge_request"}[p.Provider],
		Number:            num,
		Branch:            str0(p.Branch),
		BaseBranch:        &p.BaseBranch,
		SourceExecutionId: p.SourceExecutionId,
	}
	if err != nil {
		msg := err.Error()
		rec.Error = &msg
		rec.State = "FAILED"
		if contract.IsMergeRefusal(msg) {
			rec.Number = typed[forgePRView](res).Number
			rec.HeadSha, _ = res["headSha"].(string)
			if branch, _ := res["branch"].(string); branch != "" {
				rec.Branch = branch
			}
			if base, _ := res["baseBranch"].(string); base != "" {
				rec.BaseBranch = &base
			}
		}
	} else {
		if n := typed[forgePRView](res).Number; n > 0 {
			rec.Number = n
		}
		if u, ok := res["url"].(string); ok {
			rec.Url = u
		}
		if t, ok := res["title"].(string); ok {
			rec.Title = t
		}
		if b, ok := res["branch"].(string); ok && b != "" {
			rec.Branch = b
		}
		if h, ok := res["headSha"].(string); ok {
			rec.HeadSha = h
		}
		if d, ok := res["isDraft"].(bool); ok {
			rec.IsDraft = d
		}
		if am, ok := res["autoMergeEnabled"].(bool); ok {
			rec.AutoMergeEnabled = &am
		}
		if st, ok := res["state"].(string); ok && st != "" {
			rec.State = st
		} else {
			rec.State = "OPEN"
		}
		observed := make(M, len(res)+1)
		maps.Copy(observed, res)
		observed["observedAt"] = time.Now().UTC().Format(time.RFC3339Nano)
		rec.Result = json.RawMessage(enc(observed))
	}
	if qerr := queueTo(e.ex, contract.RoutePublishingRecord, rec); qerr != nil {
		return qerr
	}
	return e.finish(cmd, okStatus(err == nil), "")
}
