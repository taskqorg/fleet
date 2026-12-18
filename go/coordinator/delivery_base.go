package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type baseStateClass = contract.BaseStateClass
type baseStateObservation = contract.BaseStateObservation

const (
	baseStateCurrent  = contract.BaseStateCurrent
	baseStateBehind   = contract.BaseStateBehind
	baseStateConflict = contract.BaseStateConflict
	baseStateUnknown  = contract.BaseStateUnknown
)

func forgeBaseState(provider, mergeable, mergeState string, hasConflicts bool, head string, readAt time.Time) baseStateObservation {
	return contract.ForgeBaseState(provider, mergeable, mergeState, hasConflicts, head, readAt)
}

func formatBaseAdvice(obs baseStateObservation, baseBranch string, upToDateRequired bool) string {
	return contract.FormatBaseAdvice(obs, baseBranch, upToDateRequired)
}

func formatBaseUnknown(head string) string {
	return contract.FormatBaseUnknown(head)
}

func publishingHasBaseFields(b contract.PublishingHostRecord, facts publishingStatusFacts) bool {
	return strings.TrimSpace(deref(b.Mergeable)) != "" ||
		strings.TrimSpace(facts.Mergeable) != "" ||
		strings.TrimSpace(facts.MergeStateStatus) != "" ||
		facts.HasConflicts
}

func baseStateFromPublishingRecord(b contract.PublishingHostRecord, facts publishingStatusFacts, readAt time.Time) baseStateObservation {
	mergeable := firstString(deref(b.Mergeable), facts.Mergeable)
	return forgeBaseState(b.Provider, mergeable, facts.MergeStateStatus, facts.HasConflicts, b.HeadSha, readAt)
}

func publishingRecordReadAt(b contract.PublishingHostRecord, fallback time.Time) time.Time {
	if observed := publishingObservationTime(b.Result); !observed.IsZero() {
		return observed
	}
	return fallback
}

// forgeRequiresUpToDate reports whether the forge observation itself proves an up-to-date branch
// is required (GitLab's need_rebase is only emitted when fast-forward or semi-linear history is required).
func forgeRequiresUpToDate(obs baseStateObservation) bool {
	return obs.Class == baseStateBehind && strings.EqualFold(strings.TrimSpace(obs.Raw), "need_rebase")
}

// In-memory cache of the latest base-state observation from forge reads Fleet already performs
// (delivery recovery polls, GitLab delivery passes, and publishing receipts), keyed by
// project|provider|host|repo#number.
var (
	deliveryBaseMu  sync.Mutex
	deliveryBaseObs = map[string]cachedBaseObservation{}
)

type cachedBaseObservation struct {
	obs        baseStateObservation
	baseBranch string
	branch     string
	number     int64
}

func deliveryBaseKey(projectID, provider, host, repo string, number int64) string {
	return projectID + "|" + strings.ToLower(provider) + "|" + strings.ToLower(host) + "|" +
		strings.ToLower(repo) + "#" + strconv.FormatInt(number, 10)
}

func recordDeliveryBaseObservation(projectID, provider, host, repo string, number int64, branch, baseBranch string, obs baseStateObservation) {
	if projectID == "" || repo == "" || number <= 0 || obs.Head == "" {
		return
	}
	key := deliveryBaseKey(projectID, provider, host, repo, number)
	deliveryBaseMu.Lock()
	defer deliveryBaseMu.Unlock()
	prev, ok := deliveryBaseObs[key]
	if ok && !prev.obs.ReadAt.IsZero() && !obs.ReadAt.IsZero() && obs.ReadAt.Before(prev.obs.ReadAt) {
		return
	}
	deliveryBaseObs[key] = cachedBaseObservation{obs: obs, baseBranch: baseBranch, branch: branch, number: number}
}

// A replay without an observation time cannot establish that it is newer.
func restoreDeliveryBaseIfAbsent(projectID, provider, host, repo string, number int64, branch, baseBranch string, obs baseStateObservation) {
	if projectID == "" || repo == "" || number <= 0 || obs.Head == "" {
		return
	}
	key := deliveryBaseKey(projectID, provider, host, repo, number)
	deliveryBaseMu.Lock()
	defer deliveryBaseMu.Unlock()
	if _, exists := deliveryBaseObs[key]; !exists {
		deliveryBaseObs[key] = cachedBaseObservation{obs: obs, baseBranch: baseBranch, branch: branch, number: number}
	}
}

func lookupDeliveryBaseObservation(projectID, provider, host, repo string, number int64, head string) (cachedBaseObservation, bool) {
	if projectID == "" || repo == "" || number <= 0 {
		return cachedBaseObservation{}, false
	}
	key := deliveryBaseKey(projectID, provider, host, repo, number)
	deliveryBaseMu.Lock()
	cached, ok := deliveryBaseObs[key]
	deliveryBaseMu.Unlock()
	if !ok {
		return cachedBaseObservation{}, false
	}
	if head != "" && cached.obs.Head != "" && cached.obs.Head != head {
		return cachedBaseObservation{}, false
	}
	return cached, true
}

func lookupDeliveryBaseByHead(projectID, provider, host, repo, branch, head string) (cachedBaseObservation, bool, bool) {
	if projectID == "" || repo == "" || head == "" {
		return cachedBaseObservation{}, false, false
	}
	prefix := projectID + "|" + strings.ToLower(provider) + "|" + strings.ToLower(host) + "|" + strings.ToLower(repo) + "#"
	deliveryBaseMu.Lock()
	defer deliveryBaseMu.Unlock()
	var best cachedBaseObservation
	found := false
	matchedKeys := 0
	for k, v := range deliveryBaseObs {
		if !strings.HasPrefix(k, prefix) || v.obs.Head != head {
			continue
		}
		if branch != "" && v.branch != "" && v.branch != branch {
			continue
		}
		matchedKeys++
		if !found || v.obs.ReadAt.After(best.obs.ReadAt) {
			best = v
			found = true
		}
	}
	if matchedKeys > 1 {
		return cachedBaseObservation{}, false, true
	}
	return best, found, false
}

// headBaseAdvice reads the latest existing publishing or delivery observation for one PR/MR head
// without performing any forge read. When includeBehind is false (exact-head review), only conflict
// produces rebase advice; unknown/missing returns the unknown line and current returns "".
func headBaseAdvice(q *Request, projectID, provider, host, repo, branch, prNumber, headSha string, includeBehind bool) (string, error) {
	row, err := q.db().PublishingHeadRecord(q.ctx(), db.PublishingHeadRecordParams{
		Repo:      repo,
		ProjectID: projectID,
		HeadSha:   headSha,
		Provider:  provider,
		Host:      host,
		Branch:    branch,
		PrNumber:  prNumber,
	})
	var best baseStateObservation
	bestBranch := "main"
	hasBest := false
	var sqlNumber int64
	if err == nil {
		if prNumber == "" && row.DistinctNumbers > 1 {
			return formatBaseUnknown(headSha), nil
		}
		if n, perr := strconv.ParseInt(row.OnlyNumber, 10, 64); perr == nil && n > 0 {
			sqlNumber = n
		}
		if len(row.Value) > 0 {
			var record contract.PublishingHostRecord
			if json.Unmarshal(row.Value, &record) == nil {
				facts := publishingFacts(record)
				var fallbackAt time.Time
				if row.At != nil {
					fallbackAt = *row.At
				}
				best = baseStateFromPublishingRecord(record, facts, publishingRecordReadAt(record, fallbackAt))
				bestBranch = firstString(deref(record.BaseBranch), "main")
				hasBest = true
				if record.Number > 0 {
					sqlNumber = record.Number
				}
			}
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if prNumber != "" {
		if n, perr := strconv.ParseInt(prNumber, 10, 64); perr == nil && n > 0 {
			if cached, ok := lookupDeliveryBaseObservation(projectID, provider, host, repo, n, headSha); ok {
				if !hasBest || cached.obs.ReadAt.After(best.ReadAt) {
					best = cached.obs
					bestBranch = firstString(cached.baseBranch, bestBranch)
					hasBest = true
				}
			}
		}
	} else {
		cached, ok, ambiguous := lookupDeliveryBaseByHead(projectID, provider, host, repo, branch, headSha)
		if ambiguous || (sqlNumber > 0 && ok && cached.number > 0 && sqlNumber != cached.number) {
			return formatBaseUnknown(headSha), nil
		}
		if ok && (!hasBest || cached.obs.ReadAt.After(best.ReadAt)) {
			best = cached.obs
			bestBranch = firstString(cached.baseBranch, bestBranch)
			hasBest = true
		}
	}
	if !hasBest {
		return formatBaseUnknown(headSha), nil
	}
	switch best.Class {
	case baseStateConflict:
		return formatBaseAdvice(best, bestBranch, false), nil
	case baseStateBehind:
		if includeBehind {
			return formatBaseAdvice(best, bestBranch, forgeRequiresUpToDate(best)), nil
		}
		return "", nil
	case baseStateCurrent:
		return "", nil
	default:
		return formatBaseUnknown(headSha), nil
	}
}

func publishingOpenStage(stage contract.DeliveryStage, state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "MERGED", "CLOSED":
		return false
	}
	switch stage {
	case contract.DeliveryStageMerged, contract.DeliveryStageReleasing,
		contract.DeliveryStageInstalling, contract.DeliveryStageInstalled:
		return false
	}
	return true
}

func publishingStatusAdvice(q *Request, r *contract.PublishingStatusRequest, items []contract.DeliveryItem, recs []contract.PublishingRecord) (string, error) {
	scoped := deref(r.Branch) != "" || deref(r.TaskId) != "" || deref(r.ExecutionId) != "" || deref(r.SessionId) != ""
	seen := map[string]bool{}
	shown := map[string]contract.DeliveryItem{}
	for _, it := range items {
		shown[pubItemKey(it.ProjectId, deref(it.Provider), deref(it.Host), it.Repo, it.Number)] = it
	}
	var conflicts, behinds []string
	var unknownHead string
	addLine := func(line string) {
		if line == "" {
			return
		}
		if strings.HasPrefix(line, "base: conflicts ") {
			if !slices.Contains(conflicts, line) {
				conflicts = append(conflicts, line)
			}
			return
		}
		if strings.HasPrefix(line, "base: behind ") {
			if !slices.Contains(behinds, line) {
				behinds = append(behinds, line)
			}
		}
	}
	resolve := func(projectID, provider, host, repo string, number int64, branch, head, baseBranch string, pubBase *baseStateObservation) (string, bool, error) {
		var obs baseStateObservation
		hasObs := false
		if pubBase != nil && pubBase.Class != "" && (head == "" || pubBase.Head == "" || pubBase.Head == head) {
			obs = *pubBase
			hasObs = true
		}
		if cached, ok := lookupDeliveryBaseObservation(projectID, provider, host, repo, number, head); ok {
			if !hasObs || cached.obs.ReadAt.After(obs.ReadAt) {
				obs = cached.obs
				baseBranch = firstString(cached.baseBranch, baseBranch)
				hasObs = true
			}
		}
		if hasObs {
			switch obs.Class {
			case baseStateConflict:
				return formatBaseAdvice(obs, firstString(baseBranch, "main"), false), false, nil
			case baseStateBehind:
				return formatBaseAdvice(obs, firstString(baseBranch, "main"), forgeRequiresUpToDate(obs)), false, nil
			case baseStateCurrent:
				return "", false, nil
			default:
				return "", true, nil
			}
		}
		if head != "" {
			line, err := headBaseAdvice(q, projectID, provider, host, repo, branch, strconv.FormatInt(number, 10), head, true)
			if err != nil {
				return "", false, err
			}
			if strings.HasPrefix(line, "base: unknown") {
				return "", true, nil
			}
			return line, false, nil
		}
		return "", true, nil
	}

	pubMu.Lock()
	cachedBases := make(map[string]baseStateObservation, len(recs))
	for _, rec := range recs {
		k := publishingRecordKey(rec.ProjectId, rec)
		if c, ok := pubRecords[k]; ok && c.base.Class != "" {
			cachedBases[k] = c.base
		}
	}
	pubMu.Unlock()

	for i := range recs {
		rec := &recs[i]
		recKey := pubItemKey(rec.ProjectId, string(rec.Provider), rec.Host, rec.Repo, rec.Number)
		recOpen := publishingOpenStage(contract.DeliveryStage(rec.Stage), deref(rec.State))
		if it, ok := shown[recKey]; ok && (deref(it.HeadSha) != deref(rec.HeadSha) || publishingOpenStage(it.Stage, "") != recOpen) {
			continue // Resolve advice from the projected head and stage below.
		}
		seen[recKey] = true
		if !recOpen {
			continue
		}
		var pb *baseStateObservation
		if c, ok := cachedBases[publishingRecordKey(rec.ProjectId, *rec)]; ok {
			pb = &c
		}
		line, isUnknown, err := resolve(rec.ProjectId, string(rec.Provider), rec.Host, rec.Repo, rec.Number, deref(rec.Branch), deref(rec.HeadSha), deref(rec.BaseBranch), pb)
		if err != nil {
			return "", err
		}
		if line != "" {
			rec.Advice = ptr(line)
			addLine(line)
		} else if isUnknown && unknownHead == "" && deref(rec.HeadSha) != "" {
			unknownHead = *rec.HeadSha
		}
	}
	for _, it := range items {
		prov, host := firstString(deref(it.Provider), "github"), firstString(deref(it.Host), "github.com")
		if seen[deliveryBaseKey(it.ProjectId, prov, host, it.Repo, it.Number)] {
			continue
		}
		if !publishingOpenStage(it.Stage, "") {
			continue
		}
		line, isUnknown, err := resolve(it.ProjectId, prov, host, it.Repo, it.Number, deref(it.Branch), deref(it.HeadSha), deref(it.BaseBranch), nil)
		if err != nil {
			return "", err
		}
		if line != "" {
			addLine(line)
		} else if isUnknown && unknownHead == "" && deref(it.HeadSha) != "" {
			unknownHead = *it.HeadSha
		}
	}
	if len(conflicts) > 0 {
		return strings.Join(conflicts, "\n"), nil
	}
	if len(behinds) > 0 {
		return strings.Join(behinds, "\n"), nil
	}
	if scoped && unknownHead != "" {
		return formatBaseUnknown(unknownHead), nil
	}
	return "", nil
}
