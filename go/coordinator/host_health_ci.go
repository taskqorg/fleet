package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
)

const hostPressureJobTool = "host_pressure_job"

var ciHealthHosts = sync.OnceValues(func() (map[string]map[string]string, error) {
	raw := os.Getenv("FLEET_HOST_HEALTH_RUNNERS")
	var sources map[string]map[string]string
	if raw == "" {
		return nil, nil
	}
	err := json.Unmarshal([]byte(raw), &sources)
	return sources, err
})

type ciPressureJob struct {
	ID            int64      `json:"id"`
	StartedAt     *time.Time `json:"started_at"`
	CompletedAt   *time.Time `json:"completed_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	Status        string     `json:"status"`
	Conclusion    string     `json:"conclusion"`
	FailureReason string     `json:"failure_reason"`
	RunnerID      int64      `json:"runner_id"`
	RunnerGroup   string     `json:"runner_group_name"`
	RunnerManager struct {
		SystemID string `json:"system_id"`
	} `json:"runner_manager"`
}

func (job ciPressureJob) runner(provider string) string {
	if provider == "gitlab" {
		if job.RunnerManager.SystemID != "" {
			return "manager:" + job.RunnerManager.SystemID
		}
	} else if job.RunnerID > 0 && job.RunnerGroup != "GitHub Actions" {
		return fmt.Sprintf("runner:%d", job.RunnerID)
	}
	return ""
}

func ciJobHostPressure(q *Request, r *contract.CiJobHostPressureRequest) (contract.CiJobHostPressureReply, error) {
	var out contract.CiJobHostPressureReply
	if r.ProjectId == "" || r.RepoId == "" || r.JobId <= 0 {
		return out, fail(400, "Specify projectId, repoId and a positive jobId")
	}
	var ref contract.RepoRef
	var connection string
	if err := q.app.store.Read(q.ctx(), q, func(tx *Request) error {
		if _, err := projectContext(tx, r.ProjectId); err != nil {
			return err
		}
		for _, repo := range projectRepoSpecs(tx, r.ProjectId) {
			if repo.ID == r.RepoId {
				if bound, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok {
					ref, connection = bound, repo.Connection
					return nil
				}
			}
		}
		return errNotFound
	}); err != nil {
		return out, err
	}

	ctx := forgePollContext(q.ctx(), ref.Host, ref.Slug)
	owner, repo, _ := strings.Cut(ref.Slug, "/")
	args := map[string]string{"job_id": strconv.FormatInt(r.JobId, 10)}
	var raw []byte
	var err error
	if ref.Provider == "gitlab" {
		args["project_id"] = url.PathEscape(ref.Slug)
		raw, err = gitlabRead(ctx, q.app, r.ProjectId, ref.Host, owner, connection, hostPressureJobTool, args)
	} else {
		args["owner"], args["repo"] = owner, repo
		if connection != "" {
			raw, err = readForgeGateway(ctx, q.app, ref.Provider, connection, r.ProjectId, hostPressureJobTool, args)
		} else {
			raw, err = githubReadKeyed(ctx, q.app, r.ProjectId, hostPressureJobTool, args)
		}
	}
	var job ciPressureJob
	if err != nil || json.Unmarshal(raw, &job) != nil || job.ID != r.JobId || job.Status == "" {
		return out, fail(503, "Verified CI job metadata unavailable")
	}
	runners, err := ciHealthHosts()
	if err != nil {
		return out, fail(503, "CI host mapping unavailable")
	}
	out.JobId, out.Status, out.FailureReason = job.ID, firstString(job.Conclusion, job.Status), optStr(job.FailureReason)
	identity := job.runner(ref.Provider)
	host := ""
	if identity != "" {
		host = runners[ref.Host+"/"+ref.Slug][identity]
	}
	if host == "" {
		out.HostPressure = contract.ExecutionHostPressureReply{Pressure: []contract.HostPressureWindow{},
			Unavailable: ptr("CI runner host is unmapped")}
		return out, nil
	}
	ended, terminal := job.CompletedAt, job.Status == "completed"
	if ref.Provider == "gitlab" {
		ended = job.FinishedAt
		terminal = job.Status == "failed" || job.Status == "success" || job.Status == "canceled"
	}
	failed := failedRequiredCI(job.Conclusion) || job.Status == "failed"
	out.HostPressure = workHostPressure(ctx, host, job.StartedAt, ended, terminal, failed)
	return out, nil
}
