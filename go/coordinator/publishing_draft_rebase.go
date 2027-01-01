package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"
)

// publishingDraftRebaseRecord checks the legacy writer's task before the forge mutation and
// attributes only the observed conversion event to Fleet afterward. It is not a publication receipt.
func publishingDraftRebaseRecord(q *Request, b *contract.PublishingHostRecord) (reply contract.PublishingHostRecordReply, err error) {
	ref := contract.RepoRef{Provider: b.Provider, Host: b.Host, Slug: b.Repo}
	converted := deref(b.Action) == contract.ForgeDraftRebaseConverted
	if projectpublisher.Required(ref) || !strings.HasPrefix(b.Branch, "fleet/") ||
		!validForgeBranch(b.Branch) || b.Number <= 0 || !contract.ValidPublishingSHA(b.HeadSha) ||
		deref(b.CommandId) == "" || deref(b.RequestId) == "" || b.State != "OPEN" ||
		deref(b.Error) != "" || isTrue(b.AutoMergeEnabled) {
		return reply, fail(403, "Draft rebase is outside the managed publishing scope")
	}
	var facts struct {
		Actor    string   `json:"actor"`
		EventIDs []string `json:"eventIds"`
	}
	if converted && (deref(b.AgentToolKey) == "" || json.Unmarshal(b.Result, &facts) != nil || facts.Actor == "" || facts.EventIDs == nil) {
		return reply, fail(403, "Draft conversion has no forge actor or prior timeline")
	}
	project, source := deref(b.ProjectId), deref(b.ExecutionId)
	change := forgeChange{project, ref, b.Number}
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(wq *Request) error {
		reply = contract.PublishingHostRecordReply{}
		if project == "" || !hostHolderAllowsProject(wq, wq.host.Holder, project) || deref(b.SourceExecutionId) != source {
			return fail(403, "Draft rebase project or source rejected")
		}
		cmd, err := commandOf(wq, b.HostId, source, deref(b.CommandId), "Draft rebase command rejected")
		if err != nil {
			return err
		}
		var start contract.StartPayload
		if (cmd.Kind != string(contract.CommandKindStart) && cmd.Kind != string(contract.CommandKindInput)) ||
			json.Unmarshal(cmd.Payload, &start) != nil || isTrue(start.ReadOnly) || (start.Branch != nil && !*start.Branch) {
			return fail(403, "Draft rebase requires the task's writable execution")
		}
		var launch contract.ProjectExecution
		if json.Unmarshal(start.Project["execution"], &launch) != nil || !isTrue(launch.Forge) {
			return fail(403, "Execution start does not grant publishing")
		}
		e, err := getExecution(wq, source)
		if err != nil {
			return err
		}
		session, err := sessionByID(wq, e.SessionID)
		if err != nil {
			return err
		}
		task := publishingTask(e, session)
		settings, prefix, err := forgeProjectSettings(wq, e, project)
		if err != nil {
			return err
		}
		bound, ok := forgeSelectedRepoRef(settings, b.HostId)
		repo := forgeSelectedRepo(settings, b.HostId)
		branch := prefix + "/" + contract.WorkspaceSession(cmd.SessionID, deref(start.WorkspaceKey))
		if task == "" || cmd.SessionID == "" || cmd.SessionID != e.SessionID ||
			firstString(e.dispatchProject(), e.ProjectID) != project || session.Access == "read" ||
			(session.Branch != nil && !*session.Branch) || b.Branch != branch ||
			settings.Execution == nil || !settings.Execution.Forge || !ok || repo == nil ||
			bound.Provider != ref.Provider || bound.Host != ref.Host || !strings.EqualFold(bound.Slug, ref.Slug) ||
			deref(b.BaseBranch) != firstString(repo.DefaultBranch, "main") || b.Branch == deref(b.BaseBranch) {
			return fail(403, "Draft rebase does not match the task's managed repository and branch")
		}
		if err := wq.db().TaskLifecycleLock(wq.ctx(), task); err != nil {
			return err
		}
		published, err := wq.db().TaskReviewPublishedChanges(wq.ctx(), task)
		if err != nil {
			return err
		}
		publication := slices.IndexFunc(published, func(p db.TaskReviewPublishedChangesRow) bool {
			return p.Number == b.Number && p.Provider == ref.Provider && p.Host == ref.Host &&
				strings.EqualFold(p.Repo, ref.Slug) && p.Branch == b.Branch &&
				p.BaseBranch == deref(b.BaseBranch) && p.HeadSha == b.HeadSha
		})
		if publication == -1 {
			return fail(409, "Draft rebase requires the exact head of this task's published PR/MR")
		}
		events, read := wq.forgeStops[change]
		if !read {
			return &forgeStopsNeeded{change}
		}
		if events == nil {
			if converted {
				return fail(http.StatusBadGateway, "Forge stop history is unavailable for the draft conversion receipt")
			}
			return fail(409, "Forge stop history is unavailable for draft rebase")
		}

		eventIDs := make([]string, 0, len(events))
		otherAction := false
		if converted {
			target := "publishing:" + b.Repo
			receiptKey := deref(b.AgentToolKey)
			recorded, err := wq.db().RecordedDraftRebaseEvent(wq.ctx(), db.RecordedDraftRebaseEventParams{
				ProjectID: project, Target: target, Number: strconv.FormatInt(b.Number, 10), ReceiptKey: receiptKey,
			})
			if err != nil {
				return err
			}
			draftID := recorded
			for _, event := range events {
				if (recorded != "" && event.ID == recorded) || slices.Contains(facts.EventIDs, event.ID) {
					continue
				}
				if event.Kind != forgeDraft {
					otherAction = true
					continue
				}
				if draftID != "" || event.Actor != facts.Actor || event.ID == "" {
					return fail(409, "Fleet could not distinguish its draft conversion from another forge action")
				}
				draftID = event.ID
			}
			if draftID == "" {
				return fail(http.StatusBadGateway, "Fleet's draft conversion is not visible in the forge timeline yet")
			}
			// Record this even if a later action prevents the push.
			if recorded == "" {
				if err := audit(wq, target, contract.ForgeDraftRebaseConverted, nil, struct {
					Number            int64  `json:"number"`
					Provider          string `json:"provider"`
					Host              string `json:"host"`
					Branch            string `json:"branch"`
					HeadSHA           string `json:"headSha"`
					DraftEventID      string `json:"draftEventId"`
					RequestID         string `json:"requestId"`
					ReceiptKey        string `json:"receiptKey"`
					SourceExecutionID string `json:"sourceExecutionId"`
					Actor             string `json:"actor"`
				}{
					Number: b.Number, Provider: b.Provider, Host: b.Host, Branch: b.Branch, HeadSHA: b.HeadSha,
					DraftEventID: draftID, RequestID: deref(b.RequestId), ReceiptKey: receiptKey, SourceExecutionID: source, Actor: facts.Actor,
				}, auditExtra{ProjectID: &project, Holder: wq.host.Holder}); err != nil {
					return err
				}
			}
		}
		t, err := taskLoad(wq, task)
		if err != nil {
			return err
		}
		if taskStopped(t) || taskEnded(t) || e.State != "running" || e.unconfirmed() ||
			isTrue(e.StopRequested) || isTrue(e.TaskStopRequested) {
			return &committedRefusal{reason: "The publishing task or execution has stopped. Read task and PR/MR status before retrying"}
		}
		if err := checkCurrentPublishingSession(wq, project, task, session.ID); err != nil {
			return &committedRefusal{reason: err.Error()}
		}
		vetoed, err := publishingVetoed(wq, project, ref.Slug, strconv.FormatInt(b.Number, 10), b.Branch)
		if err != nil {
			return err
		}
		if vetoed {
			return &committedRefusal{reason: "Delivery is on hold after a merge veto. Ask the orchestrator to resume delivery"}
		}
		if err := checkHumanStop(wq, project, ref, b.Number, b.Branch, task); err != nil {
			return err
		}
		mergePending, err := draftRebaseMergePending(wq, b, task, published[publication].PublishedAt)
		if err != nil {
			return err
		}
		if mergePending {
			return &committedRefusal{reason: "Fleet already admitted a merge of this PR/MR. Read its exact-head status before retrying"}
		}
		if otherAction {
			return &committedRefusal{reason: "Another forge action was recorded during draft conversion"}
		}
		for _, event := range events {
			eventIDs = append(eventIDs, event.ID)
		}
		reply = contract.PublishingHostRecordReply{Ok: true, DraftRebaseChecked: ptr(true), DraftRebaseEventIds: eventIDs}
		return nil
	})
	var unread *forgeStopsUnread
	if converted && errors.As(err, &unread) {
		// The mutation may already have happened. Keep its receipt in the host outbox
		// until the timeline can settle attribution, with retry scoped to this receipt.
		return reply, fail(http.StatusBadGateway, "Forge stop history could not be read for the draft conversion receipt")
	}
	return reply, err
}

func draftRebaseMergePending(q *Request, b *contract.PublishingHostRecord, task string, publishedAt time.Time) (bool, error) {
	project, number := deref(b.ProjectId), strconv.FormatInt(b.Number, 10)
	history, err := q.db().DraftRebaseMergeHistory(q.ctx(), db.DraftRebaseMergeHistoryParams{
		ProjectID: project, PublishedAt: tsOf(&publishedAt), ChangeScope: mergeChangeScope(b),
		TaskID: task, ChangeKey: b.Repo + "#" + number, PublishingTarget: "publishing:" + b.Repo, Number: number,
	})
	if err != nil {
		return false, err
	}
	settled := make(map[string]int64)
	for _, row := range history {
		if row.Field == "merge_admitted" {
			continue
		}
		var receipt contract.PublishingHostRecord
		if err := json.Unmarshal(row.Value, &receipt); err != nil {
			return false, err
		}
		binding := mergeReceiptBinding(project, deref(receipt.CommandId), &receipt)
		settled[binding] = max(settled[binding], row.Seq)
	}
	return slices.ContainsFunc(history, func(row db.DraftRebaseMergeHistoryRow) bool {
		return row.Field == "merge_admitted" && row.Seq > settled[row.Target]
	}), nil
}
