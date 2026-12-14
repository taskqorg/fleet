package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const publishingGCQueue = "publishing-gc"
const publishingGCRequestPrefix = "publishing-gc-"

var errPublishingGCRequestMissing = errors.New("publishing GC request no longer exists")

func init() {
	kitRegister(&kitQueue{
		Name: publishingGCQueue, Period: time.Minute, Limit: 16, Workers: 3,
		Due: publishingGCDue, Step: publishingGCStep,
		Retry: kitRetry{
			Table: "publishing_gc_work", Key: "id",
			Guard:  "publishing_gc_work.created_at=$5 AND publishing_gc_work.attempts=$6",
			Class:  func(err error) string { return err.Error() },
			OnFail: publishingGCProblem,
		},
	})
}

func publishingGCKey(project string, ref contract.RepoRef, number int64) string {
	return sha256hex(jsonBytes([]string{project, ref.Provider, ref.Host, strings.ToLower(ref.Slug), strconv.FormatInt(number, 10)}))
}

func publishingGCRequestID(row db.PublishingGcWork) string {
	return publishingGCRequestPrefix + sha256hex(jsonBytes([]string{row.ID, row.HeadSha, row.CreatedAt.UTC().Format(time.RFC3339Nano)}))
}

func publishingGCRef(row db.PublishingGcWork) contract.RepoRef {
	return contract.RepoRef{Provider: row.Provider, Host: row.Host, Slug: row.Repo}
}

func publishingGCURL(ref contract.RepoRef, number int64) string {
	path := "/pull/"
	if ref.Provider == "gitlab" {
		path = "/-/merge_requests/"
	}
	return "https://" + ref.Host + "/" + ref.Slug + path + strconv.FormatInt(number, 10)
}

func publishingGCDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rows, err := q.db().PublishingGCDue(q.ctx(), db.PublishingGCDueParams{DueAt: now, Lim: int32(limit)})
	claims := make([]*kitClaim, 0, len(rows))
	for _, row := range rows {
		claims = append(claims, &kitClaim{Key: row.ID, Attempts: int(row.Attempts), Guard: []any{row.CreatedAt, row.Attempts},
			DueAt: row.NextAttemptAt, WaitLock: kitOverdueWait(now, row.NextAttemptAt)})
	}
	return claims, err
}

func publishingGCStep(q *Request, now time.Time, claim *kitClaim) error {
	if err := kitLockClaim(q, claim, GLOBAL); err != nil {
		return err
	}
	row, err := q.db().PublishingGCGet(q.ctx(), claim.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !row.CreatedAt.Equal(claim.Guard[0].(time.Time)) || int(row.Attempts) != claim.Attempts || row.NextAttemptAt.After(now) {
		return errKitSkip
	}
	if result, called := claim.Result.(publishingGCResult); called {
		if result.err != nil {
			// Closure may have committed even if branch deletion, the optional comment or the host receipt failed.
			retired, err := q.db().ForgeRetirementGet(q.ctx(), retirementID(row.ProjectID, publishingGCRequestID(row)))
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if retired.ClosedAt == nil {
				return result.err
			}
		}
		return finishPublishingGC(q, row.ID)
	}

	ref := publishingGCRef(row)
	settings, prefix, err := loadPublishingSettings(q, row.ProjectID)
	if publishingGCRefused(err) {
		return finishPublishingGC(q, row.ID)
	}
	if err != nil {
		return err
	}
	repo, granted := publishingGCRepo(settings, ref)
	base := firstString(repo.DefaultBranch, "main")
	if !granted || settings.Execution == nil || !settings.Execution.Forge ||
		!projectpublisher.ManagedCloseBranch(row.Branch, prefix, base) {
		return finishPublishingGC(q, row.ID)
	}
	task, wanted, err := publishingGCDesired(q, row, prefix)
	if publishingGCRefused(err) || err == nil && !wanted {
		return finishPublishingGC(q, row.ID)
	}
	if err != nil {
		return err
	}
	operator := q.peopleSnapshot().person(ownerEmailOf(q.app))
	if operator == nil || !fullAccess(operator) || !mayAccessProjectID(operator, row.ProjectID) {
		return fail(403, "Publishing GC has no Fleet owner with current project access")
	}
	comment := "Closed automatically by Fleet: " + row.Reason
	if task.code != "" {
		comment += " (" + task.code + ")"
	}
	a := q.app
	claim.Call = func(ctx context.Context) any {
		return publishingGCResult{err: callPublishingGC(ctx, a, operator, row, repo, base, comment)}
	}
	return nil
}

type publishingGCResult struct{ err error }

func publishingGCDesired(q *Request, row db.PublishingGcWork, prefix string) (publishingGCTask, bool, error) {
	ref := publishingGCRef(row)
	owners, err := publishingGCOwnership(q, row.ProjectID, prefix, row.Branch, ref)
	t := owners.task
	if err != nil || t.id != row.TaskID {
		return t, false, err
	}
	if row.Reason == gcStaleDraft && t.id == "" && strings.HasPrefix(row.Branch, "fleet/") {
		active, err := q.db().PublishingGCSessionActive(q.ctx(), owners.session.ID)
		return t, !active && err == nil, err
	}
	return t, t.reason(publishingGCURL(ref, row.Number)) == row.Reason, nil
}

func callPublishingGC(ctx context.Context, a *App, operator *Person, row db.PublishingGcWork, repo projectRepo, base, comment string) error {
	ref := publishingGCRef(row)
	live, err := publishingGCRequest(ctx, a, row.ProjectID, repo.Connection, ref, row.Number, publishingGCRead)
	if errors.Is(err, errPublishingGCRequestMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	expected := publishingGCObservation{
		ref: ref, number: row.Number, branch: row.Branch, head: row.HeadSha, base: base, url: publishingGCURL(ref, row.Number),
	}
	if live.number != row.Number || live.url != expected.url ||
		(!live.open && live.state != "closed" && live.state != "merged") {
		return errors.New("Publishing GC request readback is incomplete")
	}
	if live.open && (!contract.ValidPublishingSHA(live.head) || live.branch == "" || live.base == "") {
		return errors.New("Open publishing GC request has no verified head or base")
	}
	if !expected.sameRequest(live) || row.Reason == gcStaleDraft && !live.staleDraft(time.Now()) {
		return nil // Confirmed drift. The next Delivery pass can enqueue the latest eligible head.
	}
	// A superseded request keeps its source ref: the replacement's merge proof can be lost or disputed later.
	_, err = runPublishingClosePRKeep(scopedRequest(ctx, a, operator), &contract.PublishingClosePrRequest{
		RequestId: publishingGCRequestID(row), ProjectId: row.ProjectID, RepoId: &repo.ID,
		Repo: &row.Repo, Branch: row.Branch, ExpectedHeadSha: row.HeadSha, Number: row.Number, Comment: &comment,
	}, row.Reason == gcSuperseded)
	return err
}

func verifyPublishingGCBegin(q *Request, p contract.PublishingCommandPayload) error {
	ref := retirementRef(p)
	row, err := q.db().PublishingGCGet(q.ctx(), publishingGCKey(p.ProjectId, ref, valueOr(p.Number)))
	if errors.Is(err, pgx.ErrNoRows) {
		return fail(409, "Publishing GC request is no longer pending")
	}
	if err != nil {
		return err
	}
	if row.Branch != deref(p.Branch) || row.HeadSha != deref(p.ExpectedHeadSha) || publishingGCRequestID(row) != p.RequestId {
		return fail(409, "Publishing GC target changed before retirement")
	}
	_, wanted, err := publishingGCDesired(q, row, deref(p.Prefix))
	if err == nil && !wanted {
		return fail(409, "Publishing GC target is no longer abandoned")
	}
	return err
}

func publishingGCCause(id string) string { return "problem:publishing-gc:" + id }

func finishPublishingGC(q *Request, id string) error {
	if err := q.db().PublishingGCDelete(q.ctx(), id); err != nil {
		return err
	}
	return problemClose(q, publishingGCCause(id))
}

func publishingGCProblem(q *Request, claim *kitClaim, cause error) error {
	if claim.Attempts+1 < kitFailingAttempts() {
		return nil
	}
	row, err := q.db().PublishingGCGet(q.ctx(), claim.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !row.CreatedAt.Equal(claim.Guard[0].(time.Time)) || int(row.Attempts) != claim.Attempts+1 {
		return nil
	}
	target := publishingGCURL(publishingGCRef(row), row.Number)
	return problemRaise(q, publishingGCQueue, Problem{
		Cause: publishingGCCause(row.ID), ProjectID: row.ProjectID, RefreshText: true,
		Text: fmt.Sprintf("Fleet could not retire %s after %d attempts: %s", target, row.Attempts, cause),
	})
}

func auditPublishingGCClosure(q *Request, row db.ForgeRetirement) error {
	ref := contract.RepoRef{Provider: row.Provider, Host: row.ForgeHost, Slug: row.Repo}
	return audit(q, publishingGCURL(ref, row.RequestNumber), "publishing_gc_closed", "OPEN", struct {
		State    string `json:"state"`
		Branch   string `json:"branch"`
		HeadSHA  string `json:"headSha"`
		ClosedAt string `json:"closedAt"`
		ClosedBy string `json:"closedBy"`
	}{"CLOSED", row.SourceRef, row.ExpectedHeadSha, deref(row.ClosedAt), deref(row.ClosedBy)},
		auditExtra{ProjectID: &row.ProjectID, Reason: deref(row.ClosingComment)})
}
