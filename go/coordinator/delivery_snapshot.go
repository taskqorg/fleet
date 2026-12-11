package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The delivery pass's last state survives a restart (migration delivery_snapshot): the pass stores it every time,
// and a coordinator that starts takes it as deliveryLast before it serves, so publishing_status, delivery_status, Home
// and Changes answer the last known pull requests (with their age, refreshedAt) instead of none until its first pass.

type deliverySnapshot struct {
	RefreshedAt *string                     `json:"refreshedAt"`
	Source      contract.DeliverySource     `json:"source"`
	Repos       map[string]deliverySnapRepo `json:"repos"`
	Samples     []contract.DeliverySample   `json:"samples"`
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
	out := deliverySnapshot{RefreshedAt: s.refreshedAt, Source: s.source, Repos: map[string]deliverySnapRepo{}, Samples: s.samples}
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
	out := deliveryState{refreshedAt: s.RefreshedAt, source: s.Source, repos: map[string]*deliveryRepo{}, samples: s.Samples}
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
	var raw []byte
	err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		raw, err = q.db().DeliverySnapshotGet(q.ctx())
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		log.Printf("delivery snapshot: %v", err)
		return
	}
	var s deliverySnapshot
	if err := json.Unmarshal(raw, &s); err != nil || s.Source == "" {
		log.Printf("delivery snapshot: unreadable: %v", err)
		return
	}
	deliveryMu.Lock()
	if deliveryLast.source == contract.DeliverySourceNone {
		deliveryLast = s.state()
	}
	deliveryMu.Unlock()
}

// deliverySave: the pass stores its state after every pass.
func deliverySave(q *Request, s deliveryState) error {
	var before deliverySnapshot
	raw, err := q.db().DeliverySnapshotGet(q.ctx())
	if err == nil {
		err = json.Unmarshal(raw, &before)
		if err != nil {
			// The next valid snapshot repairs an unreadable baseline. Its prior stages are unknown.
			log.Printf("delivery snapshot: cannot compare stages: %v", err)
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil || errors.Is(err, pgx.ErrNoRows) {
		if err := recordDeliveryStageChanges(q, before, s); err != nil {
			return err
		}
	}
	if err := q.db().DeliverySnapshotPut(q.ctx(), jsonBytes(snapshotOf(s))); err != nil {
		return err
	}
	if err := recordReviewChangeObservations(q, s); err != nil {
		return err
	}
	var merges []sessionMergeEvidence
	var closedPRs []string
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
	if err := releaseBotSubjects(q, "pr", closedPRs); err != nil {
		return err
	}
	if err := recordSessionMerges(q, merges); err != nil {
		return err
	}
	return observeTaskDeliveries(q, s.repos)
}

// Keep the last confirmed state of known managed changes after a bounded
// delivery snapshot drops them. Absence from a list carries no state.
func recordReviewChangeObservations(q *Request, s deliveryState) error {
	for key, repo := range s.repos {
		if repo.problem != "" || repo.ci.ReadAt.IsZero() {
			continue
		}
		ref := contract.RepoRef{Provider: "github", Host: "github.com", Slug: key}
		if gitlab, ok := strings.CutPrefix(key, "gitlab:"); ok {
			ref.Provider = "gitlab"
			ref.Host, ref.Slug, _ = strings.Cut(gitlab, "/")
		}
		for number, change := range repo.ci.Changes {
			if number <= 0 || !validForgeBranch(change.Branch) || !forgeSHAPattern.MatchString(change.Head) {
				continue
			}
			state, at := reviewChangeObservation(repo.ci, change)
			if at.IsZero() {
				continue
			}
			for _, project := range repo.projects {
				prior, err := q.db().TaskReviewChangeState(q.ctx(), db.TaskReviewChangeStateParams{
					ProjectID: project, Provider: ref.Provider, ForgeHost: ref.Host, Repo: ref.Slug,
					Number: number, Branch: change.Branch,
				})
				if errors.Is(err, pgx.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				if !at.After(prior.ObservedAt.Time) || strings.EqualFold(prior.State, state) && prior.Head == change.Head {
					continue
				}
				record := contract.PublishingHostRecord{
					Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, Number: number,
					Branch: change.Branch, HeadSha: change.Head, State: state,
					Result: jsonBytes(struct {
						ObservedAt time.Time `json:"observedAt"`
					}{at}),
				}
				if err := audit(q, "publishing:"+ref.Slug, "review-change-observed", nil, record, auditExtra{ProjectID: &project}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func reviewChangeObservation(evidence deliveryEvidence, change deliveryRevision) (string, time.Time) {
	state, fallback := "OPEN", evidence.OpenListReadAt
	if change.Closed {
		state, fallback = "CLOSED", evidence.ReadAt
	}
	if !change.ObservedAt.IsZero() {
		return state, change.ObservedAt
	}
	return state, fallback
}

// restoreMissedTaskDeliveries uses the durable snapshot when the independent audit finds unowned work.
func restoreMissedTaskDeliveries(q *Request) error {
	raw, err := q.db().DeliverySnapshotGet(q.ctx())
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var snapshot deliverySnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return err
	}
	return observeTaskDeliveries(q, snapshot.state().repos)
}
