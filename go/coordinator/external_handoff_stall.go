package main

import (
	"errors"
	"strings"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// externalHandoffCoversStall does not change the task or its questions. It fails closed whenever the
// operator, execution, publication or short-lived provider observation no longer matches.
func externalHandoffCoversStall(q *Request, t db.Task, executionID string, now time.Time) (bool, error) {
	if q.handoffRefreshFailed[t.ID] {
		return false, nil
	}
	return externalHandoffValid(q, t, executionID, now, true)
}

func externalHandoffValid(q *Request, t db.Task, executionID string, now time.Time, requireFresh bool) (bool, error) {
	project := deref(t.ProjectID)
	if project == "" || executionID == "" || !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
		return false, nil
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return false, err
	}
	current, err := taskLoad(q, t.ID)
	if err != nil {
		return false, err
	}
	if deref(current.ProjectID) != project || !openTask[string(current.State)] || current.State == db.TaskStatePaused || current.HeldBy != nil {
		return false, nil
	}
	h, err := q.db().ExternalHandoffGet(q.ctx(), db.ExternalHandoffGetParams{ProjectID: project, TaskID: t.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !h.Active || h.ExecutionID != executionID || h.Provider != "github" || h.Host != "github.com" ||
		h.ObservedAt.After(now) || (requireFresh && (h.RefreshInvalid || now.Sub(h.ObservedAt) > time.Minute)) {
		return false, nil
	}
	receipt, err := q.db().ExternalHandoffGenerationReceipt(q.ctx(), db.ExternalHandoffGenerationReceiptParams{
		ProjectID: project, TaskID: t.ID, Generation: h.Generation,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Revalidate the recorded actor and its original person. An execution actor
	// cannot confer its director's personal authority to this background decision.
	if strings.HasPrefix(receipt.Actor, "execution:") {
		if !externalHandoffExecutionPrincipal(q, receipt, project) {
			return false, nil
		}
	} else {
		person := q.app.peopleSnapshot().person(receipt.Actor)
		if person == nil || (!person.Owner && !fullAccess(person)) || !mayWriteProject(person) || !mayAccessProjectID(person, project) {
			return false, nil
		}
		definition, err := q.db().DefPerson(q.ctx(), receipt.Actor)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if definition.Owner != person.Owner {
			return false, nil
		}
		grants, err := q.db().DefGrants(q.ctx(), receipt.Actor)
		if err != nil {
			return false, err
		}
		full := definition.Owner
		for _, grant := range grants {
			if grant.ObjectKind == "*" {
				full = true
			}
		}
		if !full {
			return false, nil
		}
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if latest.ID != executionID {
		return false, nil
	}
	pub, err := q.db().TaskLatestPublishedPR(q.ctx(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pub.Provider != h.Provider || pub.Host != h.Host || !strings.EqualFold(pub.Repo, h.Repository) ||
		pub.Number != h.PullNumber || pub.Branch != h.Branch || pub.SourceExecutionID == "" ||
		pub.PublishedAt.After(h.ObservedAt) && pub.HeadSha != h.HeadSha {
		return false, nil
	}
	source, err := executionMaybe(q, pub.SourceExecutionID)
	if err != nil {
		return false, err
	}
	if source == nil || source.ProjectID != project || source.TaskID != t.ID || source.SessionID == "" ||
		latest.SessionID == nil || source.SessionID != *latest.SessionID {
		return false, nil
	}
	known, err := q.db().TaskReviewChangeState(q.ctx(), db.TaskReviewChangeStateParams{
		ProjectID: project, Repo: h.Repository, Provider: h.Provider, ForgeHost: h.Host, Branch: h.Branch, Number: h.PullNumber,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if known.ObservedAt.Valid && known.ObservedAt.Time.After(h.ObservedAt) &&
		(!strings.EqualFold(known.State, "open") && !strings.EqualFold(known.State, "opened") || known.Head != h.HeadSha) {
		return false, nil
	}
	return true, nil
}

// Retain the original execution actor and separately revalidate the person whose
// current permissions authorized the handoff. Legacy execution receipts have
// no such binding; an explicit refresh supplies one.
func externalHandoffExecutionPrincipal(q *Request, receipt db.ExternalHandoffRequest, project string) bool {
	if receipt.Principal == nil || *receipt.Principal == "" {
		return false
	}
	id := strings.TrimPrefix(receipt.Actor, "execution:")
	run, err := getExecution(q, id)
	if err != nil || run.SessionID == "" {
		return false
	}
	session, err := sessionByID(q, run.SessionID)
	if err != nil {
		return false
	}
	if session.BotID != "" {
		bot, err := readBotFull(q, session.BotID)
		if err != nil || botAuthorityCheck(q, &bot) != nil {
			return false
		}
	}
	director := firstString(run.TakenFrom, run.DirectedBy, session.DirectedBy)
	if director == "" && run.HostID != nil {
		host, err := liveHost(q, *run.HostID)
		if err != nil || host == nil {
			return false
		}
		director = host.holder()
	}
	if director != *receipt.Principal {
		return false
	}
	snapshot := q.app.peopleSnapshot().person(*receipt.Principal)
	if snapshot == nil || (!snapshot.Owner && !fullAccess(snapshot)) {
		return false
	}
	person, err := resolveAccessTx(q.ctx(), q.tx, *receipt.Principal)
	if err != nil || person == nil || (!person.Owner && !fullAccess(person)) {
		return false
	}
	check := *q
	check.person, check.agent = person, receipt.Actor
	return taskRetryAuthority(&check, project) == nil
}
