package main

// A GitLab project's own merge queue (contract.GitLabMergeQueueLabel) rebases a reviewed head itself, so no run of
// Fleet ever pushes the new head. The review record of the old head stands for the new one while the patch is the same.

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// queueHead is the head a queue-labelled merge request has now.
type queueHead struct {
	project string
	ref     contract.RepoRef
	branch  string
	number  int64
	head    string
}

// carryQueueReview records the branch's newest passing review for h.head when Fleet did not push h.head and GitLab's
// versions of the merge request at the reviewed head and at h.head have the same stable patch id. A changed patch
// records nothing, so it needs a review.
func (a *App) carryQueueReview(ctx context.Context, h queueHead, read gitLabDeliveryRead) error {
	var review forgeAuditEntry
	newest := func(q *Request) error {
		raw, err := q.db().DeliveryNewestReview(q.ctx(), db.DeliveryNewestReviewParams{
			ProjectID: h.project, Repo: h.ref.Slug, Branch: h.branch, Host: h.ref.Host, Provider: h.ref.Provider,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, &review)
	}
	var pushed bool
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		if pushed, err = q.db().DeliveryHeadPushed(q.ctx(), db.DeliveryHeadPushedParams{ProjectID: h.project, Repo: h.ref.Slug, Head: h.head}); err != nil {
			return err
		}
		return newest(q)
	}); err != nil {
		return err
	}
	from := review.HeadSha
	if pushed || !validCommitSHA(from) || !validCommitSHA(h.head) || strings.EqualFold(from, h.head) {
		return nil
	}
	// Not the cached comparison: GitLab may still be collecting the new head's version, so a later read asks again.
	same, _, err := gitLabRebasedPatch(ctx, read, h.number, from, h.head, true)
	if err != nil || !same {
		return err
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := newest(q); err != nil || review.HeadSha != from {
			return err // another pass recorded it, or a newer review stands
		}
		review.HeadSha = h.head
		return audit(q, "forge:"+review.Repo+":"+h.head, "code-review", nil, review, auditExtra{
			ProjectID: &h.project, Note: "carried from " + from + ": the queue rebased it with the same patch",
		})
	})
}

// carryWorkerQueueReview runs carryQueueReview before worker_done takes its lock, for the reporting run's own open
// queue-labelled merge request. A failure is only logged: the locked review gate then decides as before.
func (a *App) carryWorkerQueueReview(q *Request, name string, b json.RawMessage) {
	var r contract.WorkerDoneRequest
	var outcome string
	if json.Unmarshal(b, &r) != nil || json.Unmarshal(r.Outcome, &outcome) != nil || outcome != "succeeded" || q.agent != "execution:"+r.ExecutionId {
		return
	}
	var h queueHead
	pq := *q
	pq.tx, pq.accessTx = nil, nil
	err := a.store.Read(withDBPoolOperation(q.ctx(), name), &pq, func(sub *Request) error {
		if err := authorizeOp(sub, name); err != nil {
			return err
		}
		row, err := sub.db().DeliveryCompletionReceipt(sub.ctx(), r.ExecutionId)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var record contract.PublishingHostRecord
		if err := json.Unmarshal(row.Value, &record); err != nil {
			return err
		}
		if record.Provider == "gitlab" && publishingFacts(record).MergeQueued && !record.IsDraft {
			h = queueHead{deref(record.ProjectId), contract.RepoRef{Provider: record.Provider, Host: record.Host, Slug: record.Repo},
				record.Branch, record.Number, record.HeadSha}
		}
		return nil
	})
	if err == nil && h.number > 0 {
		err = a.carryQueueReview(q.ctx(), h, func(ctx context.Context, tool string, args map[string]string) ([]byte, error) {
			owner, _, _ := strings.Cut(h.ref.Slug, "/")
			args["project_id"] = url.PathEscape(h.ref.Slug)
			return queueReviewRead(ctx, a, h.project, h.ref.Host, owner, "", tool, args, 0)
		})
	}
	if err != nil {
		log.Printf("queue review of run %s (merge request %s): %v", r.ExecutionId, strconv.FormatInt(h.number, 10), err)
	}
}

// queueReviewRead reads GitLab through the project's connection. A local check replaces it.
var queueReviewRead = readGitlab
