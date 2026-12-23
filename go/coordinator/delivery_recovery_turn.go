package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

func submitDeliveryRecovery(q *Request, s *agentSession, previous *agentExecution, rung deliveryRecoveryRung, request, input, reviewer, head, branch string) (*agentExecution, string, error) {
	next := *s
	if rung != deliverySameSession {
		route, err := deliveryAlternateRoute(q, &next, previous, rung)
		if err != nil {
			return nil, "", err
		}
		if route == nil {
			return nil, deliveryUnavailableRoute(rung), nil
		}
		next.HostID = route.Host
		if route.Host != deref(previous.HostID) {
			input += fmt.Sprintf("\nThis host may have a newly prepared worktree. Before editing, fetch the existing managed branch %s from origin, verify it equals %s, and fast-forward only if the worktree is clean and its history is an ancestor. Stop if the published head moved or the worktree contains different work.", branch, head)
		}
		if route.modelClassRef != nil {
			current, _ := s.profile()
			ref, err := definitionRef(q, "agent", current.ID, jsonValue(next.AgentConfig))
			if err != nil {
				return nil, "", err
			}
			next.AgentConfig = route.modelProfile
			next.ModelBinding = &modelClassBinding{Class: *route.modelClassRef, Profile: ref}
		}
	}

	from := fleetFor(q, fleetDelivery)
	if reviewer != "" {
		if !q.personDecision { // Fleet's own turn still follows whoever opened the conversation
			from = from.and(goesOnWith(s.CreatedByExecutionID, fleetDelivery))
		}
		from = from.and(goesOnWith(reviewer, fleetDelivery))
	}
	var run *agentExecution
	refusal := ""
	err := withSavepoint(q, func(sub *Request) error {

		if rung != deliverySameSession {
			if s.continuationKey() != next.continuationKey() {
				turns, err := transcriptRecent(sub, s.ID, s.ProjectID)
				if err != nil {
					return err
				}
				next.NativeSessionID = ""
				if _, err := makeHandoff(sub, &next, turns, "full_thread_summary", s.continuationKey()); err != nil {
					return err
				}
			}
			if err := sessionPut(sub, &next); err != nil {
				return err
			}
		}
		var err error
		run, err = submitTaskContinuation(sub, &next, request, input, from)
		if err != nil {
			return err
		}
		if run == nil {
			return fail(409, "The task conversation already owns a turn")
		}
		if next.HostID != s.HostID {
			// The execution carries the selected host. Future turns keep the
			// conversation's own explicit placement setting.
			fresh, err := sessionByID(sub, s.ID)
			if err != nil {
				return err
			}
			fresh.HostID = s.HostID
			return sessionPut(sub, &fresh)
		}
		return nil
	})
	var rejected *HTTPError
	if errors.As(err, &rejected) && rejected.Code < 500 {
		refusal, run, err = rejected.Msg, nil, nil
	}
	return run, refusal, err
}

func deliveryUnavailableRoute(rung deliveryRecoveryRung) string {
	switch rung {
	case deliveryOtherHost:
		return "No other eligible host can take the task's managed worktree"
	case deliveryStrongerClass:
		return "No stronger configured class is eligible for this worker"
	case deliveryOtherAgent:
		return "No configured worker in another harness can use the task's grants"
	default:
		return "The original worker conversation cannot continue"
	}
}

// technicalDeliveryRefusal: a refusal that names only the missing recovery route or a pending replan, nothing the owner must grant.
func technicalDeliveryRefusal(reason string) bool {
	switch reason {
	case deliveryUnavailableRoute(deliveryOtherHost), deliveryUnavailableRoute(deliveryStrongerClass),
		deliveryUnavailableRoute(deliveryOtherAgent), errTaskWaitingReviewReplan.Msg:
		return true
	}
	return false
}

func deliveryAlternateRoute(q *Request, s *agentSession, previous *agentExecution, rung deliveryRecoveryRung) (*candidate, error) {
	e, err := executionGetAs[dispatchExecution](q, previous.ID)
	if err != nil || e.Dispatch == nil {
		return nil, err
	}
	e.DirectedBy = optStr(s.DirectedBy)
	spec := *e.Dispatch
	e.Dispatch = &spec
	spec.Host, spec.Last, spec.LastBinding, spec.LastAccount, spec.Homes = optStr(s.HostID), nil, nil, nil, nil
	previousHarness := spec.Harness
	if rung == deliveryOtherHost && (s.WorkingDirectory != "" || s.WorkspaceKey != "" || s.HostID != "") {
		return nil, nil
	}
	if rung == deliveryStrongerClass || rung == deliveryOtherAgent {
		p, _ := s.profile()
		source, err := readTrustedProfile(q, p.ID)
		if err != nil {
			return nil, err
		}
		s.AgentConfig = jsonBytes(source)
		profile, _ := s.profile()
		if profile.ModelClass == "" {
			return nil, nil
		}
		class := profile.ModelClass
		if rung == deliveryStrongerClass {
			if class != "coding" {
				return nil, nil
			}
			if s.ModelBinding == nil || s.ModelBinding.Routine == nil {
				class = "coding-recovery"
			}
		}
		_, ref, err := readModelClass(q, class, 0)
		if err != nil {
			var refusal *HTTPError
			if errors.As(err, &refusal) && refusal.Code == 404 {
				return nil, nil
			}
			return nil, err
		}
		var profileConfig rawObject
		if err := json.Unmarshal(s.AgentConfig, &profileConfig); err != nil {
			return nil, err
		}
		profileConfig["modelClass"] = jsonBytes(class)

		e.AgentConfig, e.rest["definitions"] = jsonBytes(profileConfig), jsonBytes([]contract.DefinitionRef{ref})
	}
	return unscoped(q, func() (*candidate, error) {
		k, err := loadDispatchContext(q, q.ctx())
		if err != nil {
			return nil, err
		}
		routes, err := q.app.rankCandidates(q, &e, k)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(routes, func(c *candidate) bool {
			if c.Skipped != "" {
				return false
			}
			switch rung {
			case deliveryOtherHost:
				return c.Host != deref(previous.HostID) && c.Harness == previousHarness
			case deliveryStrongerClass:
				effort, _ := jsonText(e.Effort)
				return c.Harness == previousHarness && (c.Model != e.Model || effort != deref(c.Effort))
			case deliveryOtherAgent:
				return c.Harness != previousHarness
			}
			return false
		})
		if i < 0 {
			return nil, nil
		}
		return routes[i], nil
	})
}

func workerDeliveryCompletion(q *Request, eid string) (deliveryRecoveryWork, error) {
	row, err := q.db().DeliveryCompletionReceipt(q.ctx(), eid)
	if errors.Is(err, pgx.ErrNoRows) {
		return deliveryRecoveryWork{}, nil
	}
	if err != nil {
		return deliveryRecoveryWork{}, err
	}
	var record contract.PublishingHostRecord
	if err := json.Unmarshal(row.Value, &record); err != nil {
		return deliveryRecoveryWork{}, err
	}
	switch record.State {
	case "OPEN", "open", "opened":
	default:
		return deliveryRecoveryWork{}, nil
	}
	facts := publishingFacts(record)
	base := baseStateFromPublishingRecord(record, facts, publishingRecordReadAt(record, row.At))
	baseBranch := firstString(deref(record.BaseBranch), "main")
	if cached, ok := lookupDeliveryBaseObservation(deref(record.ProjectId), record.Provider, record.Host, record.Repo, record.Number, record.HeadSha); ok {
		if !publishingHasBaseFields(record, facts) || cached.obs.ReadAt.After(base.ReadAt) {
			base = cached.obs
			baseBranch = firstString(cached.baseBranch, baseBranch)
		}
	}
	checks, _ := publishingChecks(record, facts)
	if record.Provider == "github" && record.Repo == githubPublicRepo {
		checks = contract.ThreadDeliveryStageUnknown
		if rollupRequiredCIFailed(facts.StatusCheckRollup) {
			checks = contract.ThreadDeliveryStageChecksFailed
		}
	}
	if checks == contract.ThreadDeliveryStageChecksFailed {
		msg := "The published change has a failed required check or pipeline. Read its current publishing status and resolve the failing check."
		if base.Class == baseStateConflict {
			msg = formatBaseAdvice(base, baseBranch, false) + "\n" + msg
		}
		return deliveryRecoveryWork{code: deliveryCheckFailed, evidence: msg}, nil
	}
	ref := contract.RepoRef{Provider: record.Provider, Host: record.Host, Slug: record.Repo}
	managedDraft := record.IsDraft && projectpublisher.Required(ref) && baseBranch == "main"
	if base.Class == baseStateConflict || (managedDraft && base.Class == baseStateBehind) {
		return deliveryRecoveryWork{
			code:     deliveryRebase,
			evidence: formatBaseAdvice(base, baseBranch, managedDraft),
			advisory: true,
		}, nil
	}
	if record.IsDraft {
		msg := "The published change is still a draft. Record the independent review for the pushed head before marking it ready using project publishing."
		if advice := formatBaseAdvice(base, baseBranch, forgeRequiresUpToDate(base)); advice != "" {
			msg = advice + "\n" + msg
		}
		return deliveryRecoveryWork{code: deliveryDraft, evidence: msg}, nil
	}
	reviewed, err := deliveryRecoveryReviewed(q, deref(record.ProjectId), ref, record.Branch, record.HeadSha)
	if err != nil || reviewed {
		return deliveryRecoveryWork{}, err
	}
	requested, err := q.db().DeliveryReviewRequested(q.ctx(), db.DeliveryReviewRequestedParams{ExecutionID: eid, Head: record.HeadSha})
	if err != nil || requested {
		return deliveryRecoveryWork{}, err
	}
	return deliveryRecoveryWork{code: deliveryReview, evidence: "Request the project's review for the published change's current head before reporting success."}, nil
}
