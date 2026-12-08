package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
)

type gitlabHealthJob struct {
	ID            int64      `json:"id"`
	Name          string     `json:"name"`
	Status        string     `json:"status"`
	FailureReason string     `json:"failure_reason"`
	StartedAt     *time.Time `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	Pipeline      struct {
		ID  int64  `json:"id"`
		SHA string `json:"sha"`
	} `json:"pipeline"`
	RunnerManager struct {
		SystemID string `json:"system_id"`
	} `json:"runner_manager"`
}

func (j gitlabHealthJob) detail(observed time.Time) contract.GitlabCiJob {
	item := contract.GitlabCiJob{Id: j.ID, Name: j.Name, Status: j.Status, FailureReason: optStr(j.FailureReason)}
	if !observed.IsZero() {
		item.ObservedAt = ptr(observed.UnixMilli())
	}
	if j.StartedAt != nil {
		item.StartedAt = ptr(j.StartedAt.UnixMilli())
	}
	if j.FinishedAt != nil {
		item.EndedAt = ptr(j.FinishedAt.UnixMilli())
	}
	return item
}

func projectGitlabRead(q *Request, ctx context.Context, project, host, slug, tool string, args map[string]string) ([]byte, error) {
	if project == "" || host == "" || slug == "" {
		return nil, fail(400, "Specify the GitLab project, repository and host")
	}
	origin, err := url.Parse(gatewayProviders["gitlab"].BaseUrl)
	if err != nil || origin.Scheme != "https" || !strings.EqualFold(host, origin.Host) {
		return nil, errNotFound
	}
	var connection string
	if err := q.app.store.Read(q.ctx(), q, func(tx *Request) error {
		if _, err := projectContext(tx, project); err != nil {
			return err
		}
		for _, repo := range projectRepoSpecs(tx, project) {
			ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
			if ok && ref.Provider == "gitlab" && ref.Host == host && ref.Slug == slug {
				connection = repo.Connection
				return nil
			}
		}
		return errNotFound
	}); err != nil {
		return nil, err
	}
	owner, _, _ := strings.Cut(slug, "/")
	args["project_id"] = url.PathEscape(slug)
	raw, err := gitlabRead(ctx, q.app, project, host, owner, connection, tool, args)
	if err != nil {
		return nil, gitlabJobReadError(err)
	}
	return raw, nil
}

func gitlabJobReadError(err error) error {
	var provider *HTTPError
	var deferred *providerPollDeferred
	switch {
	case errors.Is(err, errConnUnavailable), errors.Is(err, errNotGranted):
		return errNotFound
	case errors.As(err, &provider) && gitlabJobAccessLost(provider.Code):
		return errNotFound
	case errors.As(err, &deferred) && gitlabJobAccessLost(int(deferred.status)):
		return errNotFound
	default:
		return fail(503, "GitLab job observations unavailable")
	}
}

func gitlabJobAccessLost(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound
}

func gitlabCIPipeline(q *Request, r *contract.GitlabCiPipelineRequest) (contract.GitlabCiPipelineReply, error) {
	var out contract.GitlabCiPipelineReply
	if r.Number <= 0 || !contract.ValidPublishingSHA(r.HeadSha) {
		return out, fail(400, "Specify a positive merge request number with the exact headSha")
	}
	raw, err := projectGitlabRead(q, q.ctx(), r.ProjectId, r.Host, r.Repo, "delivery_mr",
		map[string]string{"mr_iid": strconv.FormatInt(r.Number, 10)})
	if err != nil {
		return out, err
	}
	var mr glMR
	if json.Unmarshal(raw, &mr) != nil || mr.IID != r.Number || mr.SHA == "" {
		return out, fail(503, "GitLab merge request observation unavailable")
	}
	if mr.SHA != r.HeadSha {
		return out, fail(409, "GitLab merge request head changed")
	}
	pipeline := mr.HeadPipeline
	if pipeline != nil && pipeline.ID > 0 && pipeline.SHA == r.HeadSha &&
		mr.TargetProjectID > 0 && pipeline.ProjectID == mr.TargetProjectID {
		out.PipelineId = &pipeline.ID
	}
	return out, nil
}

func gitlabCIJobs(q *Request, r *contract.GitlabCiJobsRequest) (contract.GitlabCiJobsReply, error) {
	out := contract.GitlabCiJobsReply{Jobs: []contract.GitlabCiJob{}}
	page := int64(1)
	if r.Page != nil {
		page = *r.Page
	}
	if r.PipelineId <= 0 || page <= 0 || !contract.ValidPublishingSHA(r.HeadSha) {
		return out, fail(400, "Specify a positive pipelineId and page with the exact headSha")
	}
	var observed time.Time
	ctx := context.WithValue(q.ctx(), forgeReadAtKey{}, &observed)
	raw, err := projectGitlabRead(q, ctx, r.ProjectId, r.Host, r.Repo, "host_pressure_pipeline_jobs",
		map[string]string{"pipeline_id": strconv.FormatInt(r.PipelineId, 10), "page": strconv.FormatInt(page, 10)})
	if err != nil {
		return out, err
	}
	var jobs []gitlabHealthJob
	if json.Unmarshal(raw, &jobs) != nil {
		return out, fail(503, "GitLab job observations unavailable")
	}
	if len(jobs) == 100 {
		out.NextPage = ptr(page + 1)
	}
	for _, j := range jobs {
		if j.Pipeline.ID != r.PipelineId || j.Pipeline.SHA != r.HeadSha || j.ID <= 0 || j.Name == "" {
			continue
		}
		out.Jobs = append(out.Jobs, j.detail(observed))
	}
	return out, nil
}

func gitlabJobHostPressure(q *Request, r *contract.CiJobHostPressureRequest) (contract.CiJobHostPressureReply, error) {
	out := contract.CiJobHostPressureReply{Pressure: []contract.HostPressureWindow{}}
	host, slug := deref(r.Host), deref(r.Repo)
	var observed time.Time
	ctx := context.WithValue(q.ctx(), forgeReadAtKey{}, &observed)
	raw, err := projectGitlabRead(q, ctx, deref(r.ProjectId), host, slug, "host_pressure_job",
		map[string]string{"job_id": strconv.FormatInt(r.JobId, 10)})
	if err != nil {
		return out, err
	}
	var j gitlabHealthJob
	if json.Unmarshal(raw, &j) != nil || j.ID != r.JobId || j.Status == "" {
		return out, fail(503, "GitLab job observations unavailable")
	}
	out.GitlabJob = ptr(j.detail(observed))
	if j.RunnerManager.SystemID == "" {
		out.Unavailable = ptr("CI runner host is unmapped")
		return out, nil
	}
	if j.Status == "running" && j.FinishedAt == nil && !observed.IsZero() {
		j.FinishedAt = &observed
	}
	observedPressure := attributedCiPressure(q.ctx(), host+"/"+slug, "manager:"+j.RunnerManager.SystemID, j.StartedAt, j.FinishedAt)
	observedPressure.GitlabJob = out.GitlabJob
	return observedPressure, nil
}

func init() {
	op("gitlab_ci_jobs", gitlabCIJobs)
	op("gitlab_ci_pipeline", gitlabCIPipeline)
}
