package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// Retain the relevant facts from the existing bounded delivery reads. A
// missing target is stale only after a complete open-list read.
type linkedClosure struct {
	StartedAt time.Time `json:"startedAt,omitzero"`
	ReadAt    time.Time `json:"readAt"`
	Project   string    `json:"project"`
}
type linkedHead struct {
	StartedAt time.Time `json:"startedAt,omitzero"`
	Head      string    `json:"head"`
	State     string    `json:"state"`
	MergedAt  string    `json:"mergedAt,omitempty"`
	ReadAt    time.Time `json:"readAt"`
}
type deliveryEvidence struct {
	LinkedHeads       map[string]linkedHead      `json:"linkedHeads,omitempty"`
	LinkedClosed      map[string]linkedClosure   `json:"linkedClosed,omitempty"`
	Changes           map[int64]deliveryRevision `json:"changes,omitempty"`
	ReadAt            time.Time                  `json:"readAt,omitzero"`
	OpenListReadAt    time.Time                  `json:"openListReadAt,omitzero"`
	ClosedListReadAt  time.Time                  `json:"closedListReadAt,omitzero"`
	ReadProject       string                     `json:"readProject,omitempty"`    // the project the lists were read for
	OpenHeads         map[int64]string           `json:"openHeads,omitempty"`      // request number to head, from the open list
	MergedTimes       map[int64]string           `json:"mergedTimes,omitempty"`    // provider merge times from the same closed list
	MergedHeads       map[int64]string           `json:"mergedHeads,omitempty"`    // the same, merged requests from the closed list
	ClosedUnmerged    map[int64]string           `json:"closedUnmerged,omitempty"` // closed without merge, from the closed list
	OpenListStartedAt time.Time                  `json:"openListStartedAt,omitzero"`
	OpenListComplete  bool                       `json:"openListComplete,omitempty"`
	QueuedGroups      []int64                    `json:"queuedGroups,omitempty"`
	Runs              []ghRun                    `json:"runs,omitempty"`

	ClosedListStartedAt time.Time `json:"closedListStartedAt,omitzero"`
}

type deliveryRevision struct {
	Branch   string        `json:"branch"`
	Base     string        `json:"base,omitempty"`
	Head     string        `json:"head"`
	Closed   bool          `json:"closed,omitempty"`
	Pipeline *glMRPipeline `json:"pipeline,omitempty"`
}

// openListFormedAt is the earliest time at which the forge can have formed the open list. The answer can show the state
// before a publication that was recorded while the read was in flight.
func (o deliveryEvidence) openListFormedAt() time.Time {
	if o.OpenListStartedAt.IsZero() {
		return o.OpenListReadAt
	}
	return o.OpenListStartedAt
}

// formedAt is the same for all lists together: evidence about a report must come from reads that started after it.
func (o deliveryEvidence) formedAt() time.Time {
	at := o.ReadAt
	for _, started := range []time.Time{o.OpenListStartedAt, o.ClosedListStartedAt} {
		if !started.IsZero() && started.Before(at) {
			at = started
		}
	}
	return at
}

func githubDeliveryFacts(g ghRepo, openList []ghPull, readAt time.Time) deliveryEvidence {
	e := deliveryEvidence{ReadAt: readAt, Changes: make(map[int64]deliveryRevision, len(g.open)+len(g.closed))}
	for _, p := range g.closed {
		if p.MergedAt != nil && *p.MergedAt != "" {
			if e.MergedHeads == nil {
				e.MergedHeads = map[int64]string{}
				e.MergedTimes = map[int64]string{}
			}
			e.MergedHeads[p.Number] = p.Head.SHA
			e.MergedTimes[p.Number] = deliveryTimestamp(*p.MergedAt)
		} else {
			if e.ClosedUnmerged == nil {
				e.ClosedUnmerged = map[int64]string{}
			}
			e.ClosedUnmerged[p.Number] = p.Head.SHA
		}
		e.Changes[p.Number] = deliveryRevision{Branch: p.Head.Ref, Base: p.Base.Ref, Head: p.Head.SHA, Closed: true}
	}
	e.OpenHeads = make(map[int64]string, len(openList))
	for _, p := range openList {
		e.OpenHeads[p.Number] = p.Head.SHA
	}
	for _, p := range g.open {
		e.Changes[p.Number] = deliveryRevision{Branch: p.Head.Ref, Base: p.Base.Ref, Head: p.Head.SHA}
	}
	for _, r := range g.runs {
		if m := queueBranch.FindStringSubmatch(r.Branch); r.Event == "merge_group" && r.Status != "in_progress" && m != nil {
			n, err := strconv.ParseInt(m[1], 10, 64)
			if err == nil && !slices.Contains(e.QueuedGroups, n) {
				e.QueuedGroups = append(e.QueuedGroups, n)
			}
		}
	}
	for _, list := range [][]ghRun{g.runs, g.finished} {
		for _, r := range list {
			if r.Event == "pull_request" && r.ID != 0 {
				e.Runs = append(e.Runs, r)
			}
		}
	}
	return e
}

func gitLabDeliveryFacts(g glRepo, readAt time.Time) deliveryEvidence {
	// The configured mrs_open read returns up to 30 entries; a full page is incomplete.
	e := deliveryEvidence{ReadAt: readAt, OpenListReadAt: g.openReadAt, ClosedListReadAt: g.mergedReadAt, OpenListComplete: g.open != nil && len(g.open) < 30,
		Changes: make(map[int64]deliveryRevision, len(g.open)+len(g.merged))}
	e.OpenHeads = make(map[int64]string, len(g.open))
	e.MergedHeads = make(map[int64]string, len(g.merged))
	e.MergedTimes = make(map[int64]string, len(g.merged))
	for _, m := range g.merged {
		e.MergedHeads[m.IID] = m.SHA
		e.MergedTimes[m.IID] = deliveryTimestamp(deref(m.MergedAt))
		e.Changes[m.IID] = deliveryRevision{Branch: m.SourceBranch, Head: m.SHA, Closed: true}
	}
	for _, m := range g.open {
		e.OpenHeads[m.IID] = m.SHA
		e.Changes[m.IID] = deliveryRevision{Branch: m.SourceBranch, Head: m.SHA, Pipeline: m.HeadPipeline}
	}
	return e
}

func (d deliveryBlocker) repositoryKey() string {
	if d.Provider == "gitlab" {
		return "gitlab:" + strings.ToLower(d.Host+"/"+d.Repo)
	}
	if d.Provider == "github" && d.Host == "github.com" {
		return strings.ToLower(d.Repo)
	}
	return ""
}

func (o deliveryEvidence) conflicts(d deliveryBlocker) bool {
	if d.isFleetRelease() {
		return false // PR-head CI evidence cannot settle a post-merge release.
	}
	if revision, ok := o.Changes[d.Number]; ok {
		if revision.Closed || revision.Branch != "" && revision.Branch != d.Branch ||
			revision.Head != "" && d.Head != "" && revision.Head != d.Head {
			return true
		}
		if p := revision.Pipeline; p != nil && d.Run > 0 && p.SHA == d.Head &&
			(p.ID > d.Run || p.ID == d.Run && p.Status == "success" && d.isCI()) {
			return true
		}
	} else if d.Number > 0 && o.OpenListComplete {
		return true
	}
	if d.Number == 0 && d.Head != "" {
		for _, revision := range o.Changes {
			if !revision.Closed && revision.Branch == d.Branch && revision.Head != "" && revision.Head != d.Head {
				return true
			}
		}
	}
	if d.Run == 0 {
		return false
	}
	var original ghRun
	for _, r := range o.Runs {
		if r.ID != d.Run {
			continue
		}
		if r.Branch != "" && r.Branch != d.Branch || r.HeadSHA != "" && r.HeadSHA != d.Head ||
			r.Attempt > d.Attempt || r.Attempt == d.Attempt && r.Conclusion == "success" && d.isCI() {
			return true
		}
		original = r
	}
	if original.Workflow != 0 {
		for _, r := range o.Runs {
			if r.Workflow == original.Workflow && r.HeadSHA == d.Head && r.Branch == d.Branch &&
				r.ID > original.ID && r.CreatedAt >= original.CreatedAt {
				return true
			}
		}
	}
	return false
}

func (d deliveryBlocker) isCI() bool {
	return d.Operation == "ci_logs" || d.Operation == "rerun_failed"
}

func (d deliveryBlocker) isFleetRelease() bool {
	return d.Operation == "release" && d.repositoryKey() == githubPublicRepo
}

// Observe release Problems independently of task activity and the first
// display release, which may be UI-only. Provider reads run outside write locks.
func observeFleetReleaseCoverage(ctx context.Context, a *App, projects []string, g ghRepo) map[string]string {
	var problems []db.Problem
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		problems, err = q.db().OpenDeliveryProblems(q.ctx(), db.OpenDeliveryProblemsParams{
			Host: ptr("github.com"), Repo: ptr(githubPublicRepo),
		})
		return err
	}); err != nil {
		log.Printf("delivery: read Fleet release Problems: %v", err)
		return nil
	}
	covered := map[string]string{}
	for _, p := range problems {
		project := deref(p.ProjectID)
		var data publishingBlockerData
		if !slices.Contains(projects, project) || json.Unmarshal(p.Data, &data) != nil || !data.Delivery.isFleetRelease() {
			continue
		}
		d := data.Delivery
		if d.Number <= 0 || !validCommitSHA(d.Head) {
			continue
		}
		pr, err := fleetReleaseBlockerPull(ctx, a, project, d.Number, g.closed)
		if err != nil {
			log.Printf("delivery: read Fleet release blocker PR %d: %v", d.Number, err)
			continue
		}
		tag, err := coveringNativeRelease(d, pr, g.releases, func(merge, target string) (bool, error) {
			return fleetReleaseContains(ctx, a, project, merge, target)
		})
		if err != nil {
			log.Printf("delivery: read native release ancestry for PR %d: %v", d.Number, err)
		}
		if tag != "" {
			covered[p.ID] = tag
		}
	}
	return covered
}

func fleetReleaseBlockerPull(ctx context.Context, a *App, project string, number int64, closed []ghPull) (ghPull, error) {
	for _, pr := range closed {
		if pr.Number == number {
			return pr, nil
		}
	}
	owner, repo, _ := strings.Cut(githubPublicRepo, "/")
	raw, _, err := githubRead(ctx, a, project, "pull_get", map[string]string{
		"owner": owner, "repo": repo, "number": strconv.FormatInt(number, 10),
	})
	var pr ghPull
	if err == nil {
		err = json.Unmarshal(raw, &pr)
	}
	return pr, err
}

func coveringNativeRelease(d deliveryBlocker, pr ghPull, releases []ghRelease, contains func(string, string) (bool, error)) (string, error) {
	merged, err := time.Parse(time.RFC3339, deref(pr.MergedAt))
	if err != nil || pr.Number != d.Number || pr.Head.Ref != d.Branch || pr.Head.SHA != d.Head ||
		!strings.EqualFold(pr.Head.Repo.FullName, d.Repo) || !validCommitSHA(pr.MergeSHA) {
		return "", nil
	}
	var readErr error
	for _, release := range releases {
		published, err := time.Parse(time.RFC3339, release.Published)
		if err != nil || published.Before(merged) || release.Draft || !strings.HasPrefix(release.Tag, "v") ||
			!releaseVersionRe.MatchString(releaseVersionOf(release.Tag)) || !validCommitSHA(release.Target) {
			continue
		}
		ok, err := contains(pr.MergeSHA, release.Target)
		readErr = errors.Join(readErr, err)
		if err == nil && ok {
			return release.Tag, nil
		}
	}
	return "", readErr
}

func observeDeliveryProblems(q *Request, s deliveryState) error {
	rows, err := q.db().OpenDeliveryProblems(q.ctx(), db.OpenDeliveryProblemsParams{})
	if err != nil {
		return err
	}
	for _, p := range rows {
		var data publishingBlockerData
		if err := json.Unmarshal(p.Data, &data); err != nil {
			return err
		}
		if data.Delivery.mergePermission() {
			continue
		}
		d := data.Delivery
		repo := s.repos[d.repositoryKey()]
		if repo == nil || !slices.Contains(repo.projects, deref(p.ProjectID)) || repo.ci.formedAt().Before(p.SeenAt) {
			continue
		}
		reason := ""
		if d.isFleetRelease() {
			if tag := repo.releaseCovered[p.ID]; tag != "" {
				reason = "Published native release " + tag + " covers the merged change"
			}
		} else if repo.ci.conflicts(d) {
			reason = "The delivery head or CI run changed"
		}
		if reason != "" {
			if err := closeDeliveryBlocker(q, p, "cleared", reason); err != nil {
				return err
			}
		}
	}
	return nil
}

func publishingObservationTime(result json.RawMessage) time.Time {
	var evidence struct {
		ObservedAt time.Time `json:"observedAt"`
	}
	if json.Unmarshal(result, &evidence) != nil {
		return time.Time{}
	}
	return evidence.ObservedAt
}

// The publishing mediator already journals status and publication receipts.
// Consume confirmed observations without issuing any extra provider calls.
func observePublishingBlockers(q *Request, b *contract.PublishingHostRecord) error {
	if deref(b.ProjectId) == "" || b.Number <= 0 || b.Branch == "" || b.Host == "" || b.Repo == "" ||
		deref(b.Error) != "" {
		return nil
	}
	observedAt := publishingObservationTime(b.Result)
	if observedAt.IsZero() {
		return nil // Older host receipts can arrive late. Use the delivery pass for those.
	}
	if err := observePublishingTaskBlockers(q, b, observedAt); err != nil {
		return err
	}
	ps, err := q.db().OpenDeliveryProblems(q.ctx(), db.OpenDeliveryProblemsParams{Host: &b.Host, Repo: &b.Repo, ProjectID: b.ProjectId})
	if err != nil {
		return err
	}
	for _, p := range ps {
		if observedAt.Before(p.SeenAt) {
			continue
		}
		var data publishingBlockerData
		if err := json.Unmarshal(p.Data, &data); err != nil {
			return err
		}
		if reason := publishingBlockerResolution(data.Delivery, b); reason != "" {
			if err := closeDeliveryBlocker(q, p, "cleared", reason); err != nil {
				return err
			}
		}
	}
	return nil
}

func publishingBlockerResolution(d deliveryBlocker, b *contract.PublishingHostRecord) string {
	if d.mergePermission() {
		return "" // Problems duty verifies the publishing identity after the owner restores access.
	}
	if d.isFleetRelease() {
		return ""
	}
	if d.Provider != b.Provider || d.Branch != b.Branch || d.Number != 0 && d.Number != b.Number {
		return ""
	}
	state := strings.ToLower(b.State)
	if state == "closed" || state == "merged" || state == "locked" {
		return "The delivery closed"
	}
	if d.Head != "" && d.Head != b.HeadSha {
		if contract.ValidPublishingSHA(b.HeadSha) {
			return "The delivery head changed"
		}
		return ""
	}
	// A successful repeat of the same publishing operation is direct evidence
	// that its operational blocker cleared.
	if !d.isCI() && d.Operation == deref(b.Action) && (d.Head == "" || d.Head == b.HeadSha) {
		return "Publishing operation succeeded"
	}
	if d.Provider != "gitlab" || d.Run == 0 || deref(b.Action) != "status" || b.HeadSha != d.Head {
		return ""
	}
	var result struct {
		HeadPipeline *struct {
			ID     int64  `json:"id"`
			SHA    string `json:"sha"`
			Status string `json:"status"`
		} `json:"headPipeline"`
	}
	if json.Unmarshal(b.Result, &result) == nil && result.HeadPipeline != nil {
		run := result.HeadPipeline
		if run.ID > 0 && run.SHA == d.Head && (run.ID > d.Run || (run.ID == d.Run && d.isCI() && run.Status == "success")) {
			return "The delivery pipeline was replaced or passed"
		}
	}
	return ""
}

func savedDeliverySnapshot(q *Request) (deliverySnapshot, error) {
	var snap deliverySnapshot
	raw, err := q.db().DeliverySnapshotGet(q.ctx())
	if errors.Is(err, pgx.ErrNoRows) {
		return snap, nil
	}
	if err != nil {
		return snap, err
	}
	return snap, json.Unmarshal(raw, &snap)
}

func observeCIRecoveryBlockers(q *Request, row db.PublishingCiRecovery, p ciRecoveryPayload, o contract.PublishingCIObservation) error {
	staleRun := o.Reason == "newer_run_exists" || o.Reason == "run_is_not_current_failed_attempt"
	if o.Attempt == nil && o.State != contract.PublishingCIStatePassed && o.Reason != "stale_head" && !staleRun {
		return nil
	}
	ps, err := q.db().OpenDeliveryProblems(q.ctx(), db.OpenDeliveryProblemsParams{Host: &p.Target.Host, Repo: &row.Repo, ProjectID: &row.ProjectID})
	if err != nil {
		return err
	}
	for _, problem := range ps {
		var data publishingBlockerData
		if err := json.Unmarshal(problem.Data, &data); err != nil {
			return err
		}
		d := data.Delivery
		if d.mergePermission() || d.isFleetRelease() || d.Branch != deref(p.Target.Branch) || d.Number != row.Number || d.Head != row.HeadSha {
			continue
		}
		sameRun := d.Run == row.RunNumber
		attempt := d.Attempt
		if problem.ID == p.OwnerProblem && d.isCI() && d.Task == p.Task && d.Session == p.Session {
			sameRun, attempt = true, row.OriginalAttempt
		}
		if o.Reason == "stale_head" || sameRun &&
			(staleRun || valueOr(o.Attempt) > attempt || valueOr(o.RunId) > 0 && valueOr(o.RunId) != row.RunNumber) ||
			o.State == contract.PublishingCIStatePassed && d.isCI() && sameRun {
			if err := closeDeliveryBlocker(q, problem, "cleared", "The CI recovery run changed or passed"); err != nil {
				return err
			}
		}
	}
	return nil
}
