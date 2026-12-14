package main

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

// deliveryClosure is one forge closure of a managed request: the request, its branch, the forge head and the
// forge closure time. Every part must be present (docs/contracts/task-lifecycle.md, superseded by a linked task).
type deliveryClosure struct {
	provider, host, repo string
	number               int64
	branch, head         string
	closedAt             time.Time
}

func (c deliveryClosure) named() bool {
	return c.provider != "" && c.host != "" && c.repo != "" && c.number > 0 && c.branch != "" && c.head != ""
}

func (c deliveryClosure) complete() bool { return c.named() && !c.closedAt.IsZero() }

// closureSupersededBy is the one predicate behind the poll, the answer guard and the lifecycle audit. It answers the
// linked live task that took the closed request's slice, or "" when the closure is not proven to be superseded.
func closureSupersededBy(q *Request, project, taskID string, c deliveryClosure) (string, error) {
	if project == "" || taskID == "" || !c.complete() {
		return "", nil
	}
	return q.db().DeliveryClosureSupersededBy(q.ctx(), db.DeliveryClosureSupersededByParams{
		ProjectID: project, TaskID: taskID, Host: c.host, Provider: c.provider, Repo: c.repo,
		Number: c.number, Branch: c.branch, Head: c.head, ClosedAt: c.closedAt,
	})
}

// A closed-change card names the closure it asked about. The retained delivery record of the very same request
// (provider, host, repository, number, branch, head and project) is the latest observation and takes precedence over the
// closure time on the card, which a card raised before this rule does not have.
func cardClosure(q *Request, row db.Question, cc *closedChangeDecision) (deliveryClosure, error) {
	c := deliveryClosure{
		provider: cc.Provider, host: cc.Host, repo: cc.Repo, number: workerNumber(cc.Number),
		branch: cc.Branch, head: cc.Head,
	}
	c.closedAt, _ = time.Parse(time.RFC3339Nano, cc.ClosedAt)
	if !c.named() {
		return c, nil
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), deref(row.TaskID))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	pr, err := retainedDelivery(proof)
	if err != nil || deref(proof.ProjectID) != deref(row.ProjectID) || pr.Stage != "closed" ||
		!strings.EqualFold(pr.Repo, c.repo) || pr.Number != c.number || pr.Branch != c.branch || pr.HeadSHA != c.head {
		return c, nil
	}
	u, uerr := url.Parse(pr.URL)
	path := "/" + c.repo + "/pull/" + strconv.FormatInt(c.number, 10)
	if c.provider == "gitlab" {
		path = "/" + c.repo + "/-/merge_requests/" + strconv.FormatInt(c.number, 10)
	}
	if uerr != nil || !strings.EqualFold(u.Hostname(), c.host) || !strings.EqualFold(u.Path, path) {
		return c, nil
	}
	// A reclosure is later than the closure the card asked about; the later observed time is the one to prove.
	if at, perr := time.Parse(time.RFC3339Nano, pr.ClosedAt); perr == nil && at.After(c.closedAt) {
		c.closedAt = at
	}
	return c, nil
}
