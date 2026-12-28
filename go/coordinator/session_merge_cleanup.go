package main

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"time"
)

var sessionMergeBranch = regexp.MustCompile(`/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:-[0-9a-f]{64})?$`)
var sessionMergeHead = regexp.MustCompile(`^[0-9a-f]{40}$`)

type sessionMergeEvidence struct {
	Project string    `json:"project"`
	Session string    `json:"session"`
	Branch  string    `json:"branch"`
	Head    string    `json:"head"`
	At      time.Time `json:"at"`
}

func appendSessionMerge(merges []sessionMergeEvidence, project, branch, head, at string, owned bool) []sessionMergeEvidence {
	if !owned || !sessionMergeHead.MatchString(head) {
		return merges
	}
	match := sessionMergeBranch.FindStringSubmatch(branch)
	mergedAt, err := time.Parse(time.RFC3339, at)
	if err != nil || match == nil {
		return merges
	}
	return append(merges, sessionMergeEvidence{project, match[1], branch, head, mergedAt})
}

func deduplicateSessionMerges(merges []sessionMergeEvidence) []byte {
	if len(merges) == 0 {
		return nil
	}
	bySession := map[[3]string]sessionMergeEvidence{}
	for _, merge := range merges {
		key := [3]string{merge.Project, merge.Session, merge.Branch}
		if merge.At.After(bySession[key].At) {
			bySession[key] = merge
		}
	}
	return jsonBytes(slices.Collect(maps.Values(bySession)))
}

func recordSessionMerges(q *Request, merges []sessionMergeEvidence) error {
	payload := deduplicateSessionMerges(merges)
	if len(payload) == 0 {
		return nil
	}
	return q.db().RecordSessionMerges(q.ctx(), payload)
}

func recordSessionMergesSplit(ctx context.Context, a *App, payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	var pending bool
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		pending, err = q.db().SessionMergesPending(q.ctx(), payload)
		return err
	}); err != nil || !pending {
		return err
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return q.db().RecordSessionMerges(q.ctx(), payload)
	})
}
