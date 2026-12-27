package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fleet/cidiagnostics"
	"fleet/contract"
)

const fleetActionsAPI = "https://api.github.com/repos/taskqorg/fleet/actions"

type deliveryCIArtifact struct {
	run, attempt, job int64
	kind              string
}

func deliveryCIArtifactRequest(provider, base string, raw []byte) (deliveryCIArtifact, bool) {
	var args struct {
		Run     string `json:"run_id"`
		Attempt string `json:"attempt"`
		Job     string `json:"job_id"`
		Kind    string `json:"kind"`
	}
	if provider != "github" || strings.TrimSuffix(base, "/") != "https://api.github.com" || json.Unmarshal(raw, &args) != nil {
		return deliveryCIArtifact{}, false
	}
	run, e1 := strconv.ParseInt(args.Run, 10, 64)
	attempt, e2 := strconv.ParseInt(args.Attempt, 10, 64)
	job, e3 := strconv.ParseInt(args.Job, 10, 64)
	return deliveryCIArtifact{run, attempt, job, args.Kind}, e1 == nil && e2 == nil && e3 == nil &&
		run > 0 && attempt > 0 && job > 0 && (args.Kind == "go-test" || args.Kind == "fleet-ui")
}

func (g *gateway) readDeliveryCIArtifact(ctx context.Context, source deliveryCIArtifact, token string) (*http.Response, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, g.config.requestTimeout)
	defer cancel()
	return fetchDeliveryCIArtifact(source, func(target string, authenticated bool) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "fleet-gateway")
		if authenticated {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept", "application/vnd.github+json")
		}
		return g.client.Do(req)
	})
}

func fetchDeliveryCIArtifact(source deliveryCIArtifact, get func(string, bool) (*http.Response, error)) (*http.Response, []byte, error) {
	reply := func(status int) (*http.Response, []byte, error) {
		return &http.Response{StatusCode: status}, nil, nil
	}
	read := func(target string, dst any) int {
		res, err := get(target, true)
		if err != nil {
			return http.StatusBadGateway
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return res.StatusCode
		}
		raw, err := io.ReadAll(io.LimitReader(res.Body, providerBytes+1))
		if err != nil || len(raw) > providerBytes || json.Unmarshal(raw, dst) != nil {
			return http.StatusUnprocessableEntity
		}
		return http.StatusOK
	}
	runURL := fmt.Sprintf("%s/runs/%d", fleetActionsAPI, source.run)
	var run struct {
		ID      int64
		Attempt int64 `json:"run_attempt"`
		Path    string
		Status  string
		Event   string
		Head    string `json:"head_sha"`
	}
	if status := read(fmt.Sprintf("%s/attempts/%d", runURL, source.attempt), &run); status != http.StatusOK {
		return reply(status)
	}
	if run.ID != source.run || run.Attempt != source.attempt || strings.SplitN(run.Path, "@", 2)[0] != ".github/workflows/ci.yml" ||
		run.Status != "completed" || !contract.ValidPublishingSHA(run.Head) {
		return reply(http.StatusUnprocessableEntity)
	}

	type attemptJob struct {
		ID        int64
		Run       int64  `json:"run_id"`
		Head      string `json:"head_sha"`
		Name      string
		Status    string
		Started   time.Time `json:"started_at"`
		Completed time.Time `json:"completed_at"`
		Steps     []struct {
			Name       string
			Conclusion string
		}
	}
	var jobs struct {
		Total int `json:"total_count"`
		Jobs  []attemptJob
	}
	if status := read(fmt.Sprintf("%s/attempts/%d/jobs?per_page=100", runURL, source.attempt), &jobs); status != http.StatusOK {
		return reply(status)
	}
	var job attemptJob
	for _, candidate := range jobs.Jobs {
		if candidate.ID == source.job {
			job = candidate
			break
		}
	}
	name, jobName := fmt.Sprintf("fleet-go-tests-%d", source.attempt), "go-test"
	// The existing UI archive is a transport probe. Its unversioned name is paired
	// with the job by the provider's creation time and is never read as telemetry.
	if source.kind == "fleet-ui" {
		name, jobName = "fleet-ui", "app"
		if run.Event == "pull_request" {
			return reply(http.StatusUnprocessableEntity)
		}
	}
	if job.ID != source.job || job.Run != run.ID || job.Head != run.Head ||
		job.Name != jobName || job.Status != "completed" || job.Started.IsZero() || job.Completed.Before(job.Started) {
		return reply(http.StatusUnprocessableEntity)
	}
	for _, step := range job.Steps {
		if step.Name == "Reuse pull request CI" && step.Conclusion == "success" {
			return reply(http.StatusNotFound)
		}
	}
	var list struct {
		Total     int `json:"total_count"`
		Artifacts []struct {
			ID      int64
			Name    string
			Expired bool
			Created time.Time `json:"created_at"`
		}
	}
	if status := read(runURL+"/artifacts?per_page=100&name="+url.QueryEscape(name), &list); status != http.StatusOK {
		return reply(status)
	}
	var id int64
	if list.Total != len(list.Artifacts) {
		return reply(http.StatusUnprocessableEntity)
	}
	for _, artifact := range list.Artifacts {
		if artifact.Name != name || artifact.Expired || artifact.ID <= 0 || artifact.Created.Before(job.Started) || artifact.Created.After(job.Completed) {
			continue
		}
		if id != 0 {
			return reply(http.StatusUnprocessableEntity)
		}
		id = artifact.ID
	}
	if id == 0 {
		return &http.Response{StatusCode: http.StatusOK}, []byte(`{"state":"missing"}`), nil
	}

	res, err := get(fmt.Sprintf("%s/artifacts/%d/zip", fleetActionsAPI, id), true)
	if err != nil {
		return reply(http.StatusBadGateway)
	}
	location, err := url.Parse(res.Header.Get("Location"))
	res.Body.Close()
	if res.StatusCode != http.StatusFound {
		if res.StatusCode >= 400 {
			return reply(res.StatusCode)
		}
		return reply(http.StatusUnprocessableEntity)
	}
	if err != nil || !cidiagnostics.SignedDownloadAllowed(location, "github.com") {
		return reply(http.StatusUnprocessableEntity)
	}
	res, err = get(location.String(), false)
	if err != nil {
		return reply(http.StatusBadGateway)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return reply(res.StatusCode)
	}
	// Keep base64 inside the ordinary JSON reply boundary. The UI probe returns
	// only download evidence, so it can read the larger bundled application.
	limit := int64(providerBytes / 2)
	if source.kind == "fleet-ui" {
		limit = 32 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return reply(http.StatusRequestEntityTooLarge)
	}
	archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil || len(archive.File) == 0 {
		return reply(http.StatusUnprocessableEntity)
	}
	result := map[string]any{"artifact": id, "name": name, "run": run.ID, "attempt": run.Attempt,
		"job": job.ID, "head": run.Head, "event": run.Event, "bytes": len(raw), "sha256": fmt.Sprintf("%x", sha256.Sum256(raw))}
	if source.kind == "go-test" {
		result["zip"] = raw
	}
	data, err := json.Marshal(result)
	return &http.Response{StatusCode: http.StatusOK}, data, err
}
