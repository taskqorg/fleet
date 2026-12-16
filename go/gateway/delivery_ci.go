package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"fleet/cidiagnostics"
	"fleet/contract"
)

type deliveryCILog struct {
	ref    contract.RepoRef
	branch string
	job    contract.PublishingCILogsRequest
}

// The connection chooses the forge origin. The repository and source branch
// come from the coordinator's verified pull request or merge request.
func deliveryCILogRequest(provider, base string, raw []byte) (deliveryCILog, bool) {
	var args struct {
		Owner, Repo, Host, Branch, Head string
		Project                         string `json:"project_id"`
		JobID                           string `json:"job_id"`
	}
	if json.Unmarshal(raw, &args) != nil {
		return deliveryCILog{}, false
	}
	origin, err := url.Parse(base)
	if err != nil || origin.Scheme != "https" || origin.User != nil {
		return deliveryCILog{}, false
	}
	var slug string
	if provider == "github" {
		if origin.Host != "api.github.com" || args.Host != "github.com" {
			return deliveryCILog{}, false
		}
		slug = args.Owner + "/" + args.Repo
	} else {
		if origin.Host != args.Host {
			return deliveryCILog{}, false
		}
		slug, err = url.PathUnescape(args.Project)
		if err != nil {
			return deliveryCILog{}, false
		}
	}
	ref, ok := contract.ParseRepoRemote("https://"+args.Host+"/"+slug+".git", provider, args.Host)
	id, err := strconv.ParseInt(args.JobID, 10, 64)
	if !ok || ref.Slug != slug || err != nil || id <= 0 || args.Branch == "" || !contract.ValidPublishingSHA(args.Head) {
		return deliveryCILog{}, false
	}
	return deliveryCILog{ref, args.Branch, contract.PublishingCILogsRequest{JobId: id, ExpectedHeadSha: args.Head}}, true
}

func (g *gateway) readDeliveryCILog(ctx context.Context, job deliveryCILog, token string) (*http.Response, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, g.config.requestTimeout)
	defer cancel()
	var blocked *http.Response
	result, err := cidiagnostics.Read(job.ref, job.branch, job.job, token, func(req *http.Request) (*http.Response, error) {
		response, err := g.client.Do(req.WithContext(ctx))
		if err == nil && (req.Header.Get("Authorization") != "" || req.Header.Get("Private-Token") != "") {
			switch response.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
				blocked = response
			}
		}
		return response, err
	})
	if blocked != nil && result.Excerpt == "" {
		// Preserve ordinary gateway credential and rate-limit handling.
		return blocked, nil, nil
	}
	if err != nil {
		return &http.Response{StatusCode: http.StatusUnprocessableEntity}, nil, nil
	}
	data, err := json.Marshal(result)
	return &http.Response{StatusCode: http.StatusOK}, data, err
}
