package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

// The delivery pass's last state survives a restart (migration delivery_snapshot): the pass stores it every time,
// and a coordinator that starts takes it as deliveryLast before it serves, so publishing_status, delivery_status, Home
// and Changes answer the last known pull requests (with their age, refreshedAt) instead of none until its first pass.

type deliverySnapshot struct {
	RefreshedAt          *string                     `json:"refreshedAt"`
	Source               contract.DeliverySource     `json:"source"`
	Repos                map[string]deliverySnapRepo `json:"repos"`
	Samples              []contract.DeliverySample   `json:"samples,omitempty"`
	SamplesSince         *time.Time                  `json:"samplesSince,omitempty"`
	NotificationBaseline *deliverySnapshot           `json:"notificationBaseline,omitempty"`
	NotificationProjects map[string]bool             `json:"notificationProjects,omitempty"`
}

type deliverySnapRepo struct {
	Projects       []string                                  `json:"projects"`
	Items          []contract.DeliveryItem                   `json:"items"`
	CI             deliveryEvidence                          `json:"ci,omitzero"`
	CheckedAt      time.Time                                 `json:"checkedAt,omitzero"`
	Landing        int64                                     `json:"landing"`
	Problem        string                                    `json:"problem"`
	Delivered      []deliverySnapPR                          `json:"delivered"`
	GitLabInstalls map[string]map[string]*gitLabInstallation `json:"gitLabInstalls,omitempty"`
}

// deliverySnapPR: a merged pull request with the fields deliveryMergedPR leaves out of its JSON.
type deliverySnapPR struct {
	deliveryMergedPR
	SnapBody         string `json:"body"`
	SnapObservedAt   string `json:"observationAt,omitempty"`
	SnapDelivered    bool   `json:"delivered"`
	SnapGitLabOpened string `json:"gitLabOpenedAt,omitempty"`
	SnapGitLabTarget string `json:"gitLabTarget,omitempty"`
	SnapOwnedHead    bool   `json:"ownedHead,omitempty"`
	SnapGitLabSource int64  `json:"gitLabSource,omitempty"`
}

func (p deliverySnapPR) deliveryMerge() deliveryMergedPR {
	pr := p.deliveryMergedPR
	pr.OpenedAt = deliveryTimestamp(firstString(pr.OpenedAt, p.SnapGitLabOpened))
	pr.MergedAt = deliveryTimestamp(pr.MergedAt)
	return pr
}

func snapshotOf(s deliveryState) deliverySnapshot {
	// Samples commit atomically with the snapshot in delivery_sample and are restored from SamplesSince on startup.
	out := deliverySnapshot{RefreshedAt: s.refreshedAt, Source: s.source, Repos: map[string]deliverySnapRepo{}, SamplesSince: s.samplesSince}
	for key, r := range s.repos {
		prs := []deliverySnapPR{}
		for _, pr := range r.delivered {
			p := deliverySnapPR{deliveryMergedPR: pr, SnapBody: pr.Body, SnapDelivered: pr.Delivered,
				SnapGitLabTarget: pr.gitLabTarget, SnapGitLabSource: pr.gitLabSource, SnapOwnedHead: pr.ownedHead}
			if pr.gitLabSource > 0 {
				p.SnapGitLabOpened = pr.OpenedAt // Coordinators from before openedAt still read the GitLab snapshot.
			}
			prs = append(prs, p)
		}
		out.Repos[key] = deliverySnapRepo{Projects: r.projects, Items: r.items, CI: r.ci, CheckedAt: r.checkedAt, Landing: r.landing, Problem: r.problem, Delivered: prs, GitLabInstalls: r.gitLabInstalls}
	}
	return out
}

func (s deliverySnapshot) state() deliveryState {
	out := deliveryState{refreshedAt: s.RefreshedAt, source: s.Source, repos: map[string]*deliveryRepo{}, samples: s.Samples, samplesSince: s.SamplesSince}
	for key, r := range s.Repos {
		prs := []deliveryMergedPR{}
		for _, p := range r.Delivered {
			pr := p.deliveryMerge()
			pr.Body, pr.Delivered, pr.ownedHead = p.SnapBody, p.SnapDelivered, p.SnapOwnedHead
			pr.gitLabTarget, pr.gitLabSource = p.SnapGitLabTarget, p.SnapGitLabSource
			prs = append(prs, pr)
		}
		out.repos[key] = &deliveryRepo{projects: r.Projects, items: r.Items, ci: r.CI, checkedAt: r.CheckedAt, landing: r.Landing, problem: r.Problem, delivered: prs, gitLabInstalls: r.GitLabInstalls}
	}
	return out
}

// deliveryRestore: the stored state becomes deliveryLast when no pass has run in this process yet.
func deliveryRestore(ctx context.Context, a *App) {
	var s deliverySnapshot
	var decodeErr error
	err := a.store.Read(ctx, nil, func(q *Request) error {
		raw, err := q.db().DeliverySnapshotGet(q.ctx())
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &s); err != nil || s.Source == "" {
			decodeErr = err
			return nil
		}
		if len(s.Samples) == 0 && s.SamplesSince != nil {
			samples, err := loadDeliverySamples(q, *s.SamplesSince)
			if err != nil {
				return err
			}
			s.Samples = samples
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		log.Printf("delivery snapshot: %v", err)
		return
	}
	if decodeErr != nil || s.Source == "" {
		log.Printf("delivery snapshot: unreadable: %v", decodeErr)
		return
	}
	deliveryMu.Lock()
	if deliveryLast.source == contract.DeliverySourceNone {
		deliveryLast = s.state()
		for _, repo := range deliveryLast.repos {
			repo.restored = true
		}
		deliveryPendingNotification = nil
		if s.NotificationBaseline != nil {
			deliveryPendingNotification = &deliveryNotificationRetry{
				baseline: s.NotificationBaseline.state(), projects: s.NotificationProjects,
			}
		}
	}
	deliveryMu.Unlock()
}

func readDeliverySnapshotRepos(ctx context.Context, a *App) (map[string]deliverySnapRepo, bool, error) {
	var raw []byte
	err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		raw, err = q.db().DeliverySnapshotRepos(q.ctx())
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, true, nil
	}
	var repos map[string]deliverySnapRepo
	if err := json.Unmarshal(raw, &repos); err != nil {
		// The next valid snapshot repairs an unreadable baseline. Its prior stages are unknown.
		log.Printf("delivery snapshot: cannot compare stages: %v", err)
		return nil, false, nil
	}
	return repos, true, nil
}

func deliverySnapshotBytes(s deliveryState, pending *deliveryNotificationRetry) []byte {
	next := snapshotOf(s)
	if pending != nil {
		baseline := snapshotOf(pending.baseline)
		baseline.Samples, baseline.SamplesSince = nil, nil
		for key, repo := range baseline.Repos {
			repo.Delivered, repo.GitLabInstalls = nil, nil
			baseline.Repos[key] = repo
		}
		next.NotificationBaseline = &baseline
		next.NotificationProjects = pending.projects
	}
	return jsonBytes(next)
}

func deliverySnapshotClosedAndMerges(s deliveryState) (closedPRs []string, merges []sessionMergeEvidence) {
	for key, repo := range s.repos {
		for _, pr := range repo.delivered {
			if pr.ClosedAt != "" || pr.MergedAt != "" {
				closedPRs = append(closedPRs, key+"#"+strconv.FormatInt(pr.Number, 10))
			}
			for _, project := range repo.projects {
				merges = appendSessionMerge(merges, project, pr.Branch, pr.HeadSHA, pr.MergedAt, pr.ownedHead)
			}
		}
	}
	return closedPRs, merges
}

// restoreMissedTaskDeliveries uses the durable snapshot when the independent audit finds unowned work.
func restoreMissedTaskDeliveries(q *Request) error {
	raw, err := q.db().DeliverySnapshotRepos(q.ctx())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var repos map[string]deliverySnapRepo
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, &repos); err != nil {
		return err
	}
	return observeTaskDeliveries(q, deliverySnapshot{Repos: repos}.state().repos)
}
