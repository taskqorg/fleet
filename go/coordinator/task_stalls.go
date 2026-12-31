package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

const (
	workStallsOperation    = "work_stalls_view"
	recoveryExhaustedStall = "recovery_exhausted"
	systemWorkStallCause   = "problem:work-stall:system"
	automaticStallRetry    = "stall-retry-automatic"
	ownerStallRetry        = "stall-retry-owner"
)

// OwnerOnlyReason records why an action needs the owner's authority.
type OwnerOnlyReason string

const (
	ownerOnlyNone OwnerOnlyReason = ""

	ownerOnlyAccess          OwnerOnlyReason = "access"
	ownerOnlyConnectionGrant OwnerOnlyReason = "connection_grant"
)

type workStallEvidence struct {
	deliveryRecoveryTelemetry
	RootReason string `json:"rootReason"`
	Since      int64  `json:"since"`

	TaskID            string          `json:"taskId,omitempty"`
	TaskCode          string          `json:"taskCode,omitempty"`
	ExecutionID       string          `json:"executionId,omitempty"`
	QuestionID        string          `json:"sourceQuestionId,omitempty"`
	RecoveryKind      string          `json:"-"`
	OwnerOnlyReason   OwnerOnlyReason `json:"ownerOnlyReason,omitempty"`
	Kind              string          `json:"stallKind"`
	Reason            string          `json:"reason"`
	Blocker           string          `json:"blocker,omitempty"`
	Key               *workStallKey   `json:"stallKey,omitempty"`
	CardFault         string          `json:"cardFault,omitempty"`
	BlockedTaskCodes  []string        `json:"blockedTaskCodes,omitempty"`
	RecoveryWait      *taskStallWait  `json:"recoveryWait,omitempty"`
	BlockedConnection string          `json:"blockedConnection,omitempty"`

	connectionProfileOmission bool
}

// The key records the source of the stall, independent of the Problem row,
// its duty pass and the prose used to describe the stall.
type workStallKey struct {
	TaskID, ExecutionID, QuestionID, Kind, Blocker, State, WaitReason string
	IdleSince                                                         int64
	SystemIncident                                                    string
	SystemEpisode                                                     int32
}

type workStallDecision struct {
	ProblemID          string                   `json:"problemId"`
	CoverageSignInPath string                   `json:"coverageSignInPath,omitempty"`
	CoverageResetAt    int64                    `json:"coverageResetAt,omitempty"`
	Problem            string                   `json:"problem,omitempty"`
	Escalation         string                   `json:"escalation"`
	Need               string                   `json:"need,omitempty"` // what only the owner can give (problem_escalate)
	StallEscalation    bool                     `json:"stallEscalation,omitempty"`
	TaskCode           string                   `json:"stallTaskCode,omitempty"`
	Key                *workStallKey            `json:"stallKey,omitempty"`
	Actions            []string                 `json:"stallActions,omitempty"`
	CardEvidence       []string                 `json:"stallCardEvidence,omitempty"`
	OwnerDeadline      bool                     `json:"ownerDeadline,omitempty"` // Fleet's own card about a critical Problem (askProblemOwnerDeadline)
	ClosedChange       *deliveryQuestionPremise `json:"closedChange,omitempty"`
	DeliveryPremise    *deliveryQuestionPremise `json:"deliveryPremise,omitempty"`
}

func (e workStallEvidence) stallKey(t db.Task, since time.Time) workStallKey {
	k := workStallKey{TaskID: e.TaskID, ExecutionID: e.ExecutionID, QuestionID: e.QuestionID,
		Kind: e.Kind, Blocker: e.Blocker, State: string(t.State), WaitReason: deref(t.WaitReason)}
	if e.Kind == "question" {
		k.ExecutionID, k.Blocker = "", ""
	}
	if e.Kind == "idle" || e.Kind == recoveryExhaustedStall {
		k.IdleSince = since.UnixMicro()
	}
	return k
}

// stallEpisodeOwnsProblem: the stall audit raised this Problem, so the end of the episode closes it. A task's
// delivery Problem only lends the episode its row, and delivery code closes it. A row without a stall type has no
// episode.
func stallEpisodeOwnsProblem(p db.Problem, taskID, kind string) bool {
	return kind != "" && p.Cause != taskRecoveryCause(taskID, "delivery")
}

// endWorkStall ends a stall episode: it closes the Problem the episode owns and only leaves any other. A pending
// decision keeps the Problem as it is.
func endWorkStall(q *Request, p db.Problem, taskID, kind string) error {
	if stallEpisodeOwnsProblem(p, taskID, kind) {
		return problemsCloseIDs(q, []string{p.ID}, "cleared")
	}
	if pending, err := stallDecisionPending(q, p); err != nil || pending {
		return err
	}
	return q.db().WorkStallDetach(q.ctx(), p.ID)
}

func stallDecisionPending(q *Request, p db.Problem) (bool, error) {
	if p.QuestionID == nil {
		return false, nil
	}
	return q.db().ProblemQuestionOpen(q.ctx(), *p.QuestionID)
}

// continuesDelivery: a delivery proof wait and the delivery Problem it uses have one cause. Another wait reason is a new
// fact of the same episode.
func (e workStallEvidence) continuesDelivery(p db.Problem, old workStallEvidence) bool {
	return e.Kind == deliveryProofStall && (old.Kind == deliveryProofStall || old.Kind == "") &&
		p.Cause == taskRecoveryCause(e.TaskID, "delivery")
}

func (e workStallEvidence) matches(old workStallEvidence) bool {
	if old.Key != nil {
		return e.Key == nil || sameStallKey(old.Key, e.Key)
	}
	return old.Kind == e.Kind && old.QuestionID == e.QuestionID && old.ExecutionID == e.ExecutionID
}

func init() {
	op("work_stalls_view", workStallsView)
}

func workStallRead(name string, args []byte) bool {
	if name != "db_explain" {
		return name == workStallsOperation
	}
	var request contract.DbExplainRequest
	return json.Unmarshal(args, &request) == nil && request.View == workStallsOperation
}

func (a *App) wakeTaskStalls() {
	a.ensureRuntime()
	select {
	case a.taskStallWake <- struct{}{}:
	default:
	}
}

type workStallsKey struct {
	scope                 Scope
	person, grants, agent string
	include, exclude      string
	authGeneration        uint64
	showDeleted           bool
}

type workStallsObservation struct {
	key       workStallsKey
	reply     contract.WorkStallsViewReply
	completed time.Time
}

type workStallsRead struct {
	authGeneration uint64
	previous       map[workStallsKey]*workStallsObservation
	observed       *workStallsObservation
}

func workStallsFilter(ids []string) string {
	ids = append([]string{}, ids...)
	slices.Sort(ids)
	return string(jsonBytes(slices.Compact(ids)))
}

func workStallsView(q *Request, r *contract.WorkStallsViewRequest) (contract.WorkStallsViewReply, error) {
	out := contract.WorkStallsViewReply{Stalls: []contract.WorkStallRow{}}
	if err := excludeCheck(r.ExcludeProjectIds); err != nil {
		return out, err
	}
	if slices.Contains(r.ProjectIds, "") {
		return out, fail(400, "Use '-' for work outside projects")
	}
	_, diagnostic := q.tx.(*recordingTx)
	if read := q.stallsRead; read != nil && !diagnostic {
		// Overlapping reads can share a settled observation after their own
		// authorization. A sequential poll always takes a fresh observation.
		key := workStallsKey{
			agent: q.agent, include: workStallsFilter(r.ProjectIds), exclude: workStallsFilter(r.ExcludeProjectIds),
			authGeneration: read.authGeneration,
		}
		if scope := requestDatabaseScope(q); scope != nil {
			key.scope = *scope
		}
		if q.person != nil {
			key.person, key.grants = q.person.Email, grantsVersion(q.person)
		}
		key.showDeleted, _ = q.ctx().Value(showDeletedKey{}).(bool)
		if last := read.previous[key]; last != nil {
			return last.reply, nil
		}
		out, err := readWorkStallsView(q, r)
		if err == nil {
			read.observed = &workStallsObservation{key: key, reply: out}
		}
		return out, err
	}
	return readWorkStallsView(q, r)
}

func readWorkStallsView(q *Request, r *contract.WorkStallsViewRequest) (contract.WorkStallsViewReply, error) {
	out := contract.WorkStallsViewReply{Stalls: []contract.WorkStallRow{}}
	ctx, query := obs.Start(q.ctx(), "work_stalls_view.query", obs.KindInternal)
	rows, err := q.db().WorkStallsView(ctx, db.WorkStallsViewParams{
		Include: append([]string{}, r.ProjectIds...), Exclude: append([]string{}, r.ExcludeProjectIds...),
		DispatchWaitSecs: executionDispatchWaitLimit.Seconds(), WaitingSecs: executionSilentLimit.Seconds(),
		HostOfflineSecs: hostOfflineRunLimit.Seconds(),
	})
	query.End(err)
	if err != nil {
		return out, err
	}
	now := nowMs()
	if len(rows) != 0 && rows[0].NextPreparingAt > 0 {
		out.NextPreparingAt = ptr(rows[0].NextPreparingAt + 1)
	}
	var placed []string
	for _, row := range rows {
		if row.HostID != "" && row.PreparingAt.Valid && row.PreparingAt.Time.UnixMilli() < now {
			placed = append(placed, row.ExecutionID)
		}
	}
	starts, err := executionUnhandedStarts(q, placed)
	if err != nil {
		return out, err
	}
	unhanded := make(map[string]db.ExecutionUnhandedStartsRow, len(starts))
	for _, start := range starts {
		unhanded[start.ExecutionID] = start
	}
	for _, row := range rows {
		if row.PreparingAt.Valid && row.PreparingAt.Time.UnixMilli() >= now {
			continue
		}
		reason := row.Reason
		switch row.Observation {
		case "": // an open Problem
			reason = viewerStallReason(q, row.Kind, row.Reason)
		case "preparing":
			reason = preparingStallReason(row, unhanded[row.ExecutionID], now, scopeOf(q.person) == nil)
		case "waiting":
			reason = "The run waits: " + firstString(row.Reason, "no reason recorded")
		case "host_offline":
			var seen *time.Time
			if row.HostLastSeen.Valid {
				seen = &row.HostLastSeen.Time
			}
			reason = "Host offline · " + hostOfflineText(firstString(row.HostName, row.HostID), seen)
		}
		out.Stalls = append(out.Stalls, contract.WorkStallRow{
			TaskId: row.ID, Code: row.Code, Title: row.Title, Reason: reason, Since: row.StallSince.UnixMilli(), Kind: row.Kind,
			Cause: workStallCause(row.Kind, row.Observation, row.HostID, row.Reason,
				row.HostRefused || row.PlacementCode != "" || len(row.QuotaWait) > 0 || strings.Contains(row.WaitDetail, hostRefusalSeparator),
				row.HostRefused, capacityWait(row.PlacementCode, row.QuotaWait), row.PlacementDefect,
				RefusalCode(row.PlacementCode) == RefusalHostBrowserGrant),
		})
	}
	_, recovery := obs.Start(q.ctx(), "work_stalls_view.recovery", obs.KindInternal)
	out.Recovery, err = workStallRecovery(q, r.ProjectIds, r.ExcludeProjectIds)
	recovery.End(err)
	return out, err
}

// workStallCause: the typed cause Live groups stalls by. A preparing run has a host while the start hand-out is pending.
// Without a host it waits either before placement (a gate: permission to start, or access such as the director's
// subscriptions and logins), named for what it waits on, or after placement ran and the eligible hosts refused it.
// After placement ran, a start is refused only when hosts refused it for a fault (hostRefused: dispatchHostRefusals,
// which leaves capacity out); a start held for capacity (full or busy hosts, spent quota or budget, a share, a pause,
// an update drain) waits on a healthy fleet at its limit: start_capacity, never start_refused (OR-56).
// A placement defect (placementDefect: every route refused for a defect, or no route at all) is a fault that needs a
// fix, also when no host is named: start_refused, never a prerequisite or capacity wait (T-FLT-1233 review 3).
// A start that waits for a project's browser grant (needsGrant) while another host is only full or excluded waits for a
// person: start_permission, never start_capacity, because time adds no grant.
// Other stalls keep their recorded kind. Kinds Live does not know are "other".
func workStallCause(kind, observation, hostID, waitKind string, placementRan, hostRefused, capacity, defect, needsGrant bool) string {
	if observation == "preparing" {
		switch {
		case hostID != "":
			return "start_handout"
		case waitKind == "permission": // a holder's grant, a take rule or a raised budget: a person decides
			return "start_permission"
		case waitKind == "auth": // no subscription of the director, or a login to complete
			return "start_access"
		case defect:
			return "start_refused"
		case needsGrant:
			return "start_permission"
		case !placementRan:
			return "start_pending" // gated before host candidates exist, not refused by hosts
		case capacity || !hostRefused:
			return "start_capacity"
		}
		return "start_refused"
	}
	switch kind {
	case "waiting":
		return "run_waiting"
	case "host_offline", "blocked", "idle", "question", recoveryExhaustedStall, deliveryProofStall, handoffStall, silentStall, "system":
		return kind
	}
	return "other"
}

// capacityWait: the recorded placement wait is for capacity (capacityCode: full hosts, spent quota or budget, a share,
// a pause, an update drain), or the run waits for account quota (dispatchQuotaWait). Not a refusal: the start goes out
// when the capacity frees.
func capacityWait(placementCode string, quotaWait []byte) bool {
	return capacityCode(RefusalCode(placementCode)) || len(quotaWait) > 0
}

// Keep the classified cause tied to the recorded detail. Early dispatch exits
// may replace the detail without running the ranked placement pass.
type placementWait struct {
	Code   RefusalCode `json:"code"`
	Detail string      `json:"detail"`
}

// memoryShortWords stand between the two figures of a memory refusal (admissionNumbers.memory).
const memoryShortWords = " GB free, a start needs "

// placementStallLabel: the cause without the hosts, accounts and figures that detail names.
func placementStallLabel(code RefusalCode, detail string) string {
	switch code {
	case RefusalTaskPlacement:
		// The lead comes from taskPlacementWait and contains only the task's own request and routing conflict.
		head, _, _ := strings.Cut(detail, hostRefusalSeparator)
		return head
	case RefusalHostConcurrency:
		return "Eligible hosts are full"
	case RefusalHostOverloaded:
		if head, _, _ := strings.Cut(detail, hostRefusalSeparator); strings.Contains(head, memoryShortWords) {
			return "Eligible hosts lack free memory for a start"
		}
		return "Eligible hosts are overloaded"
	case RefusalHostOffline:
		return "Eligible hosts are offline"
	case RefusalHostUpdating:
		return "Eligible hosts are updating"
	case RefusalHostPaused:
		return "Eligible hosts are paused"
	case RefusalHostPreparation:
		return "Eligible hosts failed preparing this work"
	case RefusalRouteDown:
		return "Eligible routes are down"
	case RefusalSubscriptionPaused:
		return "Eligible accounts are paused"
	case RefusalSubscriptionLimit:
		return "Waiting for quota availability"
	}
	return ""
}

func preparingStallReason(row db.WorkStallsViewRow, start db.ExecutionUnhandedStartsRow, now int64, showDetail bool) string {
	if row.HostID != "" {
		if start.Status != "" {
			detail := "Waiting for start hand-out"
			switch {
			case start.Status == "stopped":
				detail = "Start hand-out was refused"
				if showDetail {
					// The current refusals (T-FLT-1141) read better than the original stop reason.
					detail = firstString(row.WaitDetail, deref(start.StopDetail), detail)
				}
			case showDetail && row.WaitDetail != "":
				detail = row.WaitDetail
			case strings.HasPrefix(row.WaitDetail, handoutAccountWaitPrefix):
				detail = "Waiting for the account row lock"
			case row.Reason == "permission":
				detail = "Waiting for permission to start"
			}
			return row.HostID + " · " + detail
		}
		return row.HostID + " · Preparing"
	}
	detail := row.WaitDetail
	if detail == publishingRefusal {
		return "No host assigned · " + detail
	}
	_, refusals, hasRefusals := strings.Cut(detail, hostRefusalSeparator)
	if len(row.QuotaWait) > 0 {
		var quota dispatchQuotaWait
		if json.Unmarshal(row.QuotaWait, &quota) == nil && quota.Harness != "" && detail == quota.Detail {
			if showDetail && hasRefusals {
				return quota.message(now) + hostRefusalSeparator + refusals
			}
			return quota.message(now)
		}
	}
	if showDetail && hasRefusals {
		return "No host assigned · " + detail
	}
	if label := placementStallLabel(RefusalCode(row.PlacementCode), detail); label != "" {
		return "No host assigned · " + label
	}
	if showDetail && detail != "" {
		return "No host assigned · " + detail
	}
	switch row.Reason {
	case "permission":
		return "No host assigned · Waiting for permission"
	case "auth":
		return "No host assigned · Waiting for an eligible login"
	case "placement":
		return "No host assigned · Waiting for an eligible host"
	default:
		return "No host assigned · Waiting for placement"
	}
}

// viewerWait: a recorded wait detail as this reader may see it. The detail can name hosts, host paths and accounts of
// others, so a reader with a project scope gets the text of the task page (preparingStallReason) without them.
func viewerWait(q *Request, detail string, row db.WorkStallsViewRow, start db.ExecutionUnhandedStartsRow) string {
	return viewerWaitDetail(detail, row, start, scopeOf(q.person) != nil)
}

func viewerWaitDetail(detail string, row db.WorkStallsViewRow, start db.ExecutionUnhandedStartsRow, scoped bool) string {
	if detail == "" || !scoped {
		return detail
	}
	short := preparingStallReason(row, start, nowMs(), false)
	if _, wait, prefixed := strings.Cut(short, " · "); prefixed { // "No host assigned", or the host of a placed run
		return wait
	}
	return short
}

// viewerStallReason: a stall's recorded reason as this reader may see it. The reason of a hand-out stall quotes the
// run's recorded wait, so a reader with a project scope gets it as short as that wait (viewerWait); the stored one stays.
func viewerStallReason(q *Request, kind, reason string) string {
	if kind != handoffStall || reason == "" || scopeOf(q.person) == nil {
		return reason
	}
	return viewerWait(q, reason, db.WorkStallsViewRow{HostID: "placed", WaitDetail: reason}, db.ExecutionUnhandedStartsRow{Status: "pending"}) + "."
}

// visibleHandoffStall: a Problem's text and data with the reason of viewerStallReason.
func visibleHandoffStall(q *Request, p db.Problem) (string, json.RawMessage) {
	if p.Source != "task-recovery" || scopeOf(q.person) == nil || jsonPathString(p.Data, "stallKind") != handoffStall {
		return p.Text, p.Data
	}
	reason := jsonPathString(p.Data, "reason")
	data, err := openObject(p.Data)
	if err != nil || reason == "" {
		return p.Text, p.Data
	}
	short := viewerStallReason(q, handoffStall, reason)
	data["reason"], data["rootReason"] = jsonBytes(short), jsonBytes(short)
	return strings.ReplaceAll(p.Text, reason, short), jsonBytes(data)
}

// viewerRunWait: viewerWait for the detail that run id records.
func viewerRunWait(q *Request, id, detail string) (string, error) {
	if detail == "" || scopeOf(q.person) == nil {
		return detail, nil
	}
	e, err := executionGetAs[dispatchExecution](q, id)
	if err != nil {
		return "", err
	}
	return viewerExecutionWait(q, e, detail), nil
}

func viewerExecutionWait(q *Request, e dispatchExecution, detail string) string {
	row := db.WorkStallsViewRow{HostID: deref(e.HostID), Reason: deref(e.WaitReason), WaitDetail: detail}
	if e.QuotaWait != nil {
		row.QuotaWait = jsonBytes(e.QuotaWait)
	}
	if e.PlacementWait != nil && e.PlacementWait.Detail == detail {
		row.PlacementCode = string(e.PlacementWait.Code)
	}
	return viewerWait(q, detail, row, db.ExecutionUnhandedStartsRow{Status: "pending"})
}

func recordWorkStall(q *Request, now, since time.Time, project, title string, evidence workStallEvidence) error {
	cause, source := systemWorkStallCause, "work-stall"
	if evidence.TaskID != "" {
		cause, source = taskRecoveryCause(evidence.TaskID, firstString(evidence.RecoveryKind, "stalled")), "task-recovery"
	}
	// The stage owner goes to a new or unowned Problem, so a paused duty bot is skipped (newProblemOwner).
	bot, err := newProblemOwner(q, "")
	if err != nil {
		return err
	}
	stage := "system"
	if evidence.TaskID != "" {
		manager, err := q.db().TaskManagingBot(q.ctx(), evidence.TaskID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if manager != "" {
			// A paused managing bot cannot run the manager stage.
			if ok, err := botUnpaused(q, manager); err != nil {
				return err
			} else if !ok {
				manager = ""
			}
		}
		if manager == "" && bot == nil {
			projectDuty, err := newProblemOwner(q, project)
			if err != nil {
				return err
			}
			manager = deref(projectDuty)
		}
		if manager != "" && manager != deref(bot) {
			stage, bot = "manager", &manager
		}
	}
	if evidence.OwnerOnlyReason != ownerOnlyNone {
		stage, bot = "owner", nil
	}
	var (
		taskRow        db.Task
		deadEndActions []contract.ProblemRecoveryAction
	)
	if evidence.TaskID != "" {
		t, err := taskLoad(q, evidence.TaskID)
		if err != nil {
			return err
		}
		if !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
			return nil
		}
		taskRow = t
		evidence.Key = new(evidence.stallKey(t, since))
		evidence.BlockedTaskCodes, err = q.db().TaskStallBlockedTaskCodes(q.ctx(), t.ID)
		if err != nil {
			return err
		}
	}
	evidence.Since = since.UnixMilli()
	if evidence.Kind != deliveryProofStall {
		evidence.RootReason = evidence.Reason
	}
	text := evidence.Reason
	if title != "" {
		text = title + " · " + text
	}
	if len(evidence.BlockedTaskCodes) != 0 {
		text = say("en", "stall_blocked_tasks", strings.Join(evidence.BlockedTaskCodes, ", ")) + " " + text
	}
	if source == "task-recovery" && taskRow.ID != "" {
		if kind, ok := strings.CutPrefix(cause, taskRecoveryCause(taskRow.ID, "")); ok {
			summary, deadEnd, serr := taskRecoveryProblemSummary(q, taskRow, cause, evidence.ExecutionID, kind, evidence)
			if serr != nil {
				return serr
			}
			text += summary
			deadEndActions = deadEnd
		}
	}
	p := Problem{Cause: cause, Text: text, ProjectID: project, Data: evidence, Owner: deref(bot), Unowned: bot == nil}
	var open db.Problem
	if evidence.TaskID == "" {
		open, err = q.db().ProblemOpenGet(q.ctx(), cause)
	} else {
		open, err = q.db().TaskWorkStallProblem(q.ctx(), evidence.TaskID)
	}
	if err == nil && open.StallStage != nil {
		var old workStallEvidence
		if err := lenientDecode(open.Data, &old); err != nil {
			return err
		}
		if taskRow.NotBefore != nil && open.QuestionID != nil {
			// Scheduled start (task-lifecycle.md): the time arriving never replaces a pending owner decision; the
			// card stays open until the owner answers and the task keeps waiting.
			if pending, err := q.db().ProblemQuestionOpen(q.ctx(), *open.QuestionID); err != nil || pending {
				return err
			}
		}
		if evidence.OwnerOnlyReason == ownerOnlyNone && prerequisiteWorkStall(evidence.Kind) {
			if held, err := retainTaskStallWait(q, open, old, taskRow, now); err != nil || held {
				return err
			}
		}
		if !evidence.matches(old) && !evidence.continuesDelivery(open, old) {
			if err := endWorkStall(q, open, evidence.TaskID, old.Kind); err != nil {
				return err
			}
			if !stallEpisodeOwnsProblem(open, evidence.TaskID, old.Kind) {
				// A pending decision keeps the delivery Problem's episode: no second one starts beside it.
				if pending, err := stallDecisionPending(q, open); err != nil || pending {
					return err
				}
			}
		} else {
			reroute := *open.StallStage == "owner" && old.OwnerOnlyReason == ownerOnlyConnectionGrant &&
				evidence.connectionProfileOmission
			if reroute && open.Phase == "snoozed" {
				return nil
			}
			evidence.CardFault = old.CardFault
			p.Data = evidence
			data, err := problemData(source, p)
			if err != nil {
				return err
			}
			if open.Text != text || !open.StallSince.Equal(since) || !sameStallKey(old.Key, evidence.Key) ||
				old.RootReason != evidence.RootReason || old.Since != evidence.Since || old.Reason != evidence.Reason ||
				old.deliveryRecoveryTelemetry != evidence.deliveryRecoveryTelemetry ||
				old.OwnerOnlyReason != evidence.OwnerOnlyReason || old.BlockedConnection != evidence.BlockedConnection || old.RecoveryWait != nil ||
				!slices.Equal(old.BlockedTaskCodes, evidence.BlockedTaskCodes) {
				if err := q.db().WorkStallRefresh(q.ctx(), db.WorkStallRefreshParams{ID: open.ID, Since: tsOf(&since), Text: text, Data: data}); err != nil {
					return err
				}
				open.Data, open.StallSince, open.Text = data, &since, text
			}
			if len(deadEndActions) > 0 {
				recordRecoveryDeadEnd(q, "problem_raise", project, taskRow.ID, evidence.ExecutionID, open.ID, cause, "", deadEndActions)
			}
			if open.Phase == "snoozed" || open.HeldAt != nil { // the coordinator holds it: no stage moves it
				return nil
			}
			if reroute {
				ok, err := withdrawConnectionProfileStallCard(q, open, evidence.Key, "The existing connection grant allows the session. The profile prerequisite goes through technical task recovery.")
				if err != nil || !ok {
					return err
				}
				return workStallStage(q, open.ID, project, bot, stage, since, now)
			}
			if evidence.OwnerOnlyReason == ownerOnlyConnectionGrant && open.QuestionID != nil {
				// A card asked before the pending grant existed duplicates its approval.
				covered, err := pendingGrantProvisions(q, taskRow.ID, evidence.BlockedConnection)
				if err != nil || covered {
					if err != nil {
						return err
					}
					if ok, err := withdrawConnectionProfileStallCard(q, open, evidence.Key, "A pending grant request for this task already asks the owner to approve this connection."); err != nil || !ok {
						return err
					}
					return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: open.ID, ClearQuestion: true})
				}
			}
			if open.QuestionID != nil {
				return repairLegacyStallCard(q, open)
			}
			if stage == "owner" && *open.StallStage != "owner" {
				return workStallStage(q, open.ID, project, nil, "owner", since, now)
			}
			return nil
		}
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	legacy, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if evidence.TaskID != "" && evidence.RecoveryKind == deliveryProofStall {
		rows, lookupErr := q.db().OpenDeliveryVerificationBlockers(q.ctx(), evidence.TaskID)
		if lookupErr != nil {
			return lookupErr
		}
		if blocker, ok := taskDeliveryRecoveryBlocker(rows); ok {
			if blocker.QuestionID != nil {
				if pending, err := q.db().ProblemQuestionOpen(q.ctx(), *blocker.QuestionID); err != nil || pending {
					return err
				}
			}
			legacy, err = blocker, nil
			p.Cause = legacy.Cause
			if err := retireDeliveryGapBlockers(q, evidence.TaskID); err != nil {
				return err
			}
		}
	}
	if err == nil {
		data, err := problemData(source, p)
		if err != nil {
			return err
		}
		if err := q.db().WorkStallRefresh(q.ctx(), db.WorkStallRefreshParams{ID: legacy.ID, Since: tsOf(&since), Text: text, Data: data}); err != nil {
			return err
		}
		if len(deadEndActions) > 0 {
			recordRecoveryDeadEnd(q, "problem_raise", project, taskRow.ID, evidence.ExecutionID, legacy.ID, cause, "", deadEndActions)
		}
		if legacy.Phase == "snoozed" || legacy.HeldAt != nil {
			return nil
		}
		if bot == nil && stage != "owner" && legacy.OwnerBotID != nil {
			// An owner that is live and still holds a Problem duty keeps the Problem; otherwise
			// it stays unowned and reaches the Home line.
			if held, err := holdsProblemDuty(q, *legacy.OwnerBotID); err != nil {
				return err
			} else if held {
				bot = legacy.OwnerBotID
			}
		}
		return workStallStage(q, legacy.ID, project, bot, stage, since, now)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	id, err := problemRaiseID(q, source, p)
	if err != nil || id == "" {
		return err
	}
	if len(deadEndActions) > 0 {
		recordRecoveryDeadEnd(q, "problem_raise", project, taskRow.ID, evidence.ExecutionID, id, cause, "", deadEndActions)
	}
	return workStallStage(q, id, project, bot, stage, since, now)
}

func withdrawConnectionProfileStallCard(q *Request, p db.Problem, key *workStallKey, reason string) (bool, error) {
	if p.QuestionID == nil {
		// A cleared link can mean an owner already admitted a diagnosis.
		_, _, _, decisionID, err := stallDecisionContext(q, p, "", true)
		return decisionID == "", err
	}
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var d workStallDecision
	if err := lenientDecode(row.Data, &d); err != nil {
		return false, err
	}
	if deref(row.AskedBy) != "fleet" || !d.StallEscalation || (d.Escalation != "work-stall" && d.Escalation != "only-you") ||
		d.ProblemID != p.ID || !sameStallKey(d.Key, key) {
		return false, nil
	}
	moved, err := questionTransition(q, row.ID, questionEvent{
		To: "withdrawn", Withdrawal: jsonBytes(map[string]string{"kind": "connection_profile_recovery", "reason": reason}),
	})
	if err != nil || !moved {
		return moved, err
	}
	return true, audit(q, "question:"+row.ID, "state", "open", "withdrawn",
		auditExtra{ProjectID: p.ProjectID, Reason: reason})
}

func workStallStage(q *Request, id, project string, bot *string, stage string, since, now time.Time) error {
	// A diagnosis nobody can be admitted to is skipped: without a bot the last
	// stage comes at once instead of waiting out a window no one works in.
	if bot == nil && stage == "diagnosis" {
		stage = "owner"
	}
	var deadline *time.Time
	if stage == "manager" || stage == "system" || stage == "diagnosis" {
		deadline = new(now.Add(workStallPassWindow))
	}
	if err := q.db().WorkStallStage(q.ctx(), db.WorkStallStageParams{
		ID: id, Since: tsOf(&since), Stage: stage, Deadline: tsOf(deadline), OwnerBotID: bot,
	}); err != nil {
		return err
	}
	if err := audit(q, "problem:"+id, "stall-stage", nil, stage, auditExtra{ProjectID: optStr(project)}); err != nil {
		return err
	}
	if stage != "owner" {
		if q.app != nil {
			afterCommit(q, q.app.wakeTaskStalls)
			afterCommit(q, q.app.wakeBots)
		}
		return nil
	}
	p, err := q.db().ProblemGet(q.ctx(), id)
	if err != nil {
		return err
	}
	_, err = askWorkStallDecision(q, p, "")
	return err
}

func sameStallKey(a, b *workStallKey) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	if x.Kind == "blocked" && y.Kind == "blocked" {
		// Delivery and recovery projections can change the task's wait reason
		// while the same failed execution is still the source of the stall.
		x.State, x.WaitReason = "", ""
		y.State, y.WaitReason = "", ""
	}
	return x == y
}

func stallCardHasFailedCopy(text string, t db.Task) bool {
	name := stallTaskName(t)
	for _, lang := range []string{"en", "ru"} {
		if prefix := say(lang, "stall_failed", name); prefix != "" && strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func repairLegacyStallCardNeedsWrite(q *Request, p db.Problem) (bool, error) {
	if p.QuestionID == nil {
		return false, nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var d workStallDecision
	if err := lenientDecode(row.Data, &d); err != nil {
		return false, err
	}
	passive := len(d.Actions) > 0 && d.Actions[0] == "wait"
	if !d.StallEscalation || deref(row.AskedBy) != "fleet" {
		return false, nil
	}
	if d.Key != nil && !passive {
		if row.State != db.QuestionStateOpen || (d.Escalation != "work-stall" && d.Escalation != "only-you") {
			return false, nil
		}
		if current, err := blockedStallCurrent(q, p, d); err != nil || !current {
			return !current, err
		}
		staleFailedCopy := strings.TrimSpace(row.Text) == ""
		if d.Key.Kind == recoveryExhaustedStall && d.Key.TaskID != "" {
			if t, err := taskLoad(q, d.Key.TaskID); err == nil {
				staleFailedCopy = staleFailedCopy || stallCardHasFailedCopy(row.Text, t)
			} else if !errors.Is(err, errNotFound) {
				return false, err
			}
		}
		if d.Escalation == "only-you" && !staleFailedCopy {
			return false, nil
		}
		if d.Escalation == "work-stall" {
			recipient := *q
			recipient.person = q.peopleSnapshot().person(deref(row.AddressedTo))
			_, eligible, err := eligibleWorkStallActions(&recipient, p, d, workStallCardCandidates(d.Actions))
			if err != nil || (!staleFailedCopy && slices.Equal(eligible, d.Actions)) {
				return false, err
			}
			if len(eligible) == 0 {
				return true, nil
			}
			if !staleFailedCopy && !stallCardLostChoice(d.Actions, eligible) && time.Since(row.AskedAt) < stallCardMinAge {
				return false, nil
			}
		}
		return true, nil
	}
	switch row.State {
	case db.QuestionStateOpen:
		return true, nil
	case db.QuestionStateWithdrawn:
		return passive, nil
	default:
		return false, nil
	}
}

func repairLegacyStallCard(q *Request, p db.Problem) error {
	if p.QuestionID == nil {
		return nil
	}
	row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var d workStallDecision
	if err := lenientDecode(row.Data, &d); err != nil {
		return err
	}
	passive := len(d.Actions) > 0 && d.Actions[0] == "wait"
	if !d.StallEscalation || deref(row.AskedBy) != "fleet" {
		return nil
	}
	if d.Key != nil && !passive {
		if row.State != db.QuestionStateOpen || (d.Escalation != "work-stall" && d.Escalation != "only-you") {
			return nil
		}
		if current, err := blockedStallCurrent(q, p, d); err != nil {
			return err
		} else if !current {
			if err := questionsWithdraw(q, []string{row.ID}); err != nil {
				return err
			}
			return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true})
		}
		// A card stored without text (Q-CBZ-528) is regenerated like a stale-copy card.
		staleFailedCopy := strings.TrimSpace(row.Text) == ""
		if d.Key.Kind == recoveryExhaustedStall && d.Key.TaskID != "" {
			if t, err := taskLoad(q, d.Key.TaskID); err == nil {
				staleFailedCopy = staleFailedCopy || stallCardHasFailedCopy(row.Text, t)
			} else if !errors.Is(err, errNotFound) {
				return err
			}
		}
		if d.Escalation == "only-you" && !staleFailedCopy {
			return nil
		}
		if d.Escalation == "work-stall" {
			recipient := *q
			recipient.person = q.peopleSnapshot().person(deref(row.AddressedTo))
			_, eligible, err := eligibleWorkStallActions(&recipient, p, d, workStallCardCandidates(d.Actions))
			if err != nil || (!staleFailedCopy && slices.Equal(eligible, d.Actions)) {
				return err
			}
			if len(eligible) == 0 {
				return recoveryCardFault(q, p, row.ID)
			}
			if !staleFailedCopy && !stallCardLostChoice(d.Actions, eligible) && time.Since(row.AskedAt) < stallCardMinAge {
				return nil // only a new choice appeared: a young card waits, so a flapping bot does not re-ask it each audit
			}
		}
		// Withdraw before recomputing the choices so older messages retain their
		// original choices and cannot submit them against different terms.
	}
	switch row.State {
	case db.QuestionStateOpen:
		if err := questionsWithdraw(q, []string{row.ID}); err != nil {
			return err
		}
	case db.QuestionStateWithdrawn:
		if !passive {
			return nil
		}
	default:
		return nil
	}
	if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, ClearQuestion: true}); err != nil {
		return err
	}
	_, err = askWorkStallDecision(q, p, row.ID)
	return err
}

// stallCardMinAge: a work-stall card younger than this keeps its choices when a choice only became available (a duty
// bot resumed). A stored choice that no longer acts regenerates the card at once (T-FLT-1224).
const stallCardMinAge = 10 * time.Minute

// stallCardLostChoice: a stored choice the owner can no longer use. Master investigates is still answerable while
// Diagnose took its place on the card, so that swap alone is not a loss.
func stallCardLostChoice(stored, eligible []string) bool {
	return slices.ContainsFunc(stored, func(a string) bool {
		return !slices.Contains(eligible, a) && !(a == "master" && slices.Contains(eligible, "diagnose"))
	})
}

// workStallCardCandidates: the stored card's choices plus the bot choices, which follow who would take the turn now:
// Diagnose when a duty bot resumes, Master investigates when it pauses (T-FLT-1224). Order is the card's.
func workStallCardCandidates(stored []string) []string {
	out := []string{}
	for _, action := range []string{"retry", "diagnose", "master", "cancel"} {
		if action == "diagnose" || action == "master" || slices.Contains(stored, action) {
			out = append(out, action)
		}
	}
	for _, action := range stored {
		if !slices.Contains(out, action) {
			out = append(out, action)
		}
	}
	return out
}

// The liveness audit advances the stall stages. Wake admission records the exact
// bot turn in the same transaction, including wakes admitted by a Problems trigger.
func auditWorkStalls(ctx context.Context, a *App, now time.Time) error {
	var signals []db.TaskStallSignalsRow
	var open []db.OpenWorkStallsRow
	var system bool
	systemStalled := func(q *Request) (bool, error) {
		return q.db().SystemWorkStall(q.ctx(), tsOf(new(now.Add(-time.Hour))))
	}
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		signals, err = q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(now, nil))
		if err != nil {
			return err
		}
		open, err = q.db().OpenWorkStalls(q.ctx())
		if err != nil {
			return err
		}
		system, err = systemStalled(q)
		return err
	}); err != nil {
		return err
	}

	var failed error
	lock := []string{GLOBAL, DISPATCH}
	signalCtx := withWorkStallBranch(ctx, workStallSignalBranch)
	advanceCtx := withWorkStallBranch(ctx, workStallAdvanceBranch)
	active := make(map[string]string, len(signals))
	openByTask := make(map[string]string, len(open))
	hasSystemOpen := false
	for _, p := range open {
		if p.Cause == systemWorkStallCause {
			hasSystemOpen = true
		}
		if p.TaskID != "" && openByTask[p.TaskID] == "" {
			openByTask[p.TaskID] = p.ID
		}
	}
	ageBudget := limitPassCap
	for _, s := range signals {
		if !s.Since.Valid {
			continue
		}
		active[s.TaskID] = s.StallKind
		if s.StallKind == recoveryExhaustedStall {
			continue
		}
		var needsWrite bool
		readErr := a.store.Read(ctx, nil, func(q *Request) (err error) {
			needsWrite, err = workStallSignalNeedsWrite(q, s, openByTask[s.TaskID], now, ageBudget > 0)
			return err
		})
		if readErr != nil {
			failed = errors.Join(failed, readErr)
			continue
		}
		if !needsWrite {
			continue
		}
		failed = errors.Join(failed, a.store.Write(signalCtx, nil, lock, func(q *Request) error {
			q.limitBudget = &ageBudget
			return recordTaskStallSignal(q, s.TaskID, now, true)
		}))
	}
	if system && !hasSystemOpen {
		failed = errors.Join(failed, a.store.Write(withWorkStallBranch(ctx, workStallSystemBranch), nil, lock, func(q *Request) error {
			if stalled, err := systemStalled(q); err != nil || !stalled {
				return err
			}
			return recordSystemWorkStall(q, now, open)
		}))
	}
	budget := limitPassCap
	for _, p := range open {
		kind := active[p.TaskID]
		var needsWrite bool
		readErr := a.store.Read(ctx, nil, func(q *Request) (err error) {
			sys := false
			if p.StallKind == "system" {
				sys, err = systemStalled(q)
				if err != nil {
					return err
				}
			}
			needsWrite, err = advanceWorkStallNeedsWrite(q, now, p, kind != "" && kind == p.StallKind, sys, budget > 0)
			return err
		})
		if readErr != nil {
			failed = errors.Join(failed, readErr)
			continue
		}
		if !needsWrite {
			continue
		}
		failed = errors.Join(failed, a.store.Write(advanceCtx, nil, lock, func(q *Request) error {
			q.limitBudget = &budget
			var sys bool
			if p.StallKind == "system" {
				var err error
				sys, err = systemStalled(q)
				if err != nil {
					return err
				}
			}
			return advanceWorkStall(q, now, p, kind != "" && kind == p.StallKind, sys)
		}))
	}
	return failed
}

// workStallSignalNeedsWrite evaluates in a read transaction whether recordTaskStallSignal
// would mutate state, so unchanged stalls do not acquire GLOBAL and DISPATCH.
func workStallSignalNeedsWrite(q *Request, s db.TaskStallSignalsRow, openProblemID string, now time.Time, hasAgeBudget bool) (bool, error) {
	if s.StallKind == recoveryExhaustedStall {
		return false, nil
	}
	title := firstString(deref(s.Code), "Task") + " " + s.Title
	evidence := workStallEvidence{
		TaskID: s.TaskID, TaskCode: deref(s.Code), ExecutionID: s.ExecutionID,
		QuestionID:   s.QuestionID,
		RecoveryKind: s.RecoveryKind, Kind: s.StallKind, Reason: strings.Join(strings.Fields(s.Reason), " "), Blocker: s.Blocker,
	}
	if s.Blocker == missingCapabilityBlocker {
		evidence.OwnerOnlyReason = ownerOnlyAccess
	}
	if s.StallKind != deliveryProofStall {
		evidence.Reason = cutRunes(evidence.Reason, 240)
	} else {
		evidence.RecoveryKind = deliveryProofStall
		evidence.RootReason = s.RootReason
		evidence.deliveryRecoveryTelemetry = deliveryRecoveryTelemetry{ReasonCode: s.ReasonCode, GapRefusalReason: s.GapRefusalReason}
	}
	if s.StallKind == handoffStall || s.StallKind == silentStall {
		current, err := existingExecutionAgeStall(q, evidence, s.Since.Time)
		if err != nil {
			return false, err
		}
		if !current && !hasAgeBudget {
			return false, nil
		}
	}
	if s.StallKind == handoffStall {
		run, err := executionMaybe(q, s.ExecutionID)
		if err != nil {
			return false, err
		}
		if run == nil || run.State != "cancelled" {
			return true, nil
		}
		if run.WaitDetail != "" {
			evidence.Reason = cutRunes(strings.Join(strings.Fields(run.WaitDetail), " "), 240)
		}
	}
	if s.StallKind == "blocked" {
		if pending, err := taskGitLabInstallationPending(q, s.TaskID); err != nil || pending {
			return false, err
		}
		if installed, err := installedDeliverySupersedesStall(q, s.TaskID, s.ExecutionID); err != nil || installed {
			return false, err
		}
		run, err := executionMaybe(q, s.ExecutionID)
		if err != nil {
			return false, err
		}
		if problem, err := executionMergePermissionBlock(q, run); err != nil || problem != "" {
			return false, err
		}
		if block, err := taskRecoveryConnectionBlock(q, s.TaskID, run, nil); err != nil {
			return false, err
		} else if block.reason != "" {
			evidence.Reason = block.reason
			evidence.connectionProfileOmission = block.profileOmission
			if block.missing && run != nil && run.Report != nil && run.Report.BlockedConnection != nil {
				evidence.BlockedConnection = run.Report.BlockedConnection.Connection
			}
			if !block.profileOmission {
				evidence.OwnerOnlyReason = ownerOnlyConnectionGrant
			}
			return recordWorkStallNeedsWrite(q, now, s.Since.Time, title, evidence, openProblemID)
		}
		if s.Blocker != missingCapabilityBlocker {
			if refused, err := taskRetryRefused(q, evidence.TaskID, evidence.ExecutionID); err != nil {
				return false, err
			} else if !refused {
				t, err := taskLoad(q, evidence.TaskID)
				if err != nil {
					if errors.Is(err, errNotFound) {
						return false, nil
					}
					return false, err
				}
				key := evidence.stallKey(t, s.Since.Time)
				e, err := executionMaybe(q, key.ExecutionID)
				if err != nil {
					return false, err
				}
				if e != nil && e.SessionID != "" {
					if _, err := observeWorkStall(q, key, false); err != nil {
						if stallRetryRefusal(err) == "" {
							return true, nil
						}
					} else if _, _, err := stallRetryLatest(q, t, key, automaticStallRetry, ""); err == nil {
						return true, nil
					} else if refusal := stallRetryRefusal(err); refusal != "" {
						evidence.Reason = cutRunes(strings.TrimSpace(evidence.Reason+" Automatic retry refused: "+refusal), 480)
					} else {
						return true, nil
					}
				}
			}
		}
	}
	return recordWorkStallNeedsWrite(q, now, s.Since.Time, title, evidence, openProblemID)
}

func recordWorkStallNeedsWrite(q *Request, now, since time.Time, title string, evidence workStallEvidence, openProblemID string) (bool, error) {
	if openProblemID == "" {
		return true, nil
	}
	open, err := q.db().ProblemGet(q.ctx(), openProblemID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if open.State != "open" || open.StallStage == nil {
		return true, nil
	}
	t, err := taskLoad(q, evidence.TaskID)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !openTask[string(t.State)] || t.State == db.TaskStatePaused || t.HeldBy != nil {
		return false, nil
	}
	cause := taskRecoveryCause(evidence.TaskID, firstString(evidence.RecoveryKind, "stalled"))
	evidence.Key = new(evidence.stallKey(t, since))
	evidence.BlockedTaskCodes, err = q.db().TaskStallBlockedTaskCodes(q.ctx(), t.ID)
	if err != nil {
		return false, err
	}
	evidence.Since = since.UnixMilli()
	if evidence.Kind != deliveryProofStall {
		evidence.RootReason = evidence.Reason
	}
	text := evidence.Reason
	if title != "" {
		text = title + " · " + text
	}
	if len(evidence.BlockedTaskCodes) != 0 {
		text = say("en", "stall_blocked_tasks", strings.Join(evidence.BlockedTaskCodes, ", ")) + " " + text
	}
	if kind, ok := strings.CutPrefix(cause, taskRecoveryCause(t.ID, "")); ok {
		summary, _, serr := taskRecoveryProblemSummary(q, t, cause, evidence.ExecutionID, kind, evidence)
		if serr != nil {
			return false, serr
		}
		text += summary
	}
	var old workStallEvidence
	if err := lenientDecode(open.Data, &old); err != nil {
		return false, err
	}
	if t.NotBefore != nil && open.QuestionID != nil {
		if pending, err := q.db().ProblemQuestionOpen(q.ctx(), *open.QuestionID); err != nil || pending {
			return false, err
		}
	}
	if evidence.OwnerOnlyReason == ownerOnlyNone && prerequisiteWorkStall(evidence.Kind) {
		wait, err := taskStallPrerequisite(q, t, now)
		if err != nil {
			return false, err
		}
		if wait.Reason != "" || old.RecoveryWait != nil {
			return true, nil
		}
	}
	if !evidence.matches(old) && !evidence.continuesDelivery(open, old) {
		if stallEpisodeOwnsProblem(open, evidence.TaskID, old.Kind) {
			return true, nil
		}
		pending, err := stallDecisionPending(q, open)
		return !pending, err
	}
	reroute := *open.StallStage == "owner" && old.OwnerOnlyReason == ownerOnlyConnectionGrant &&
		evidence.connectionProfileOmission
	if reroute && open.Phase == "snoozed" {
		return false, nil
	}
	if open.Text != text || !open.StallSince.Equal(since) || !sameStallKey(old.Key, evidence.Key) ||
		old.RootReason != evidence.RootReason || old.Since != evidence.Since || old.Reason != evidence.Reason ||
		old.deliveryRecoveryTelemetry != evidence.deliveryRecoveryTelemetry ||
		old.OwnerOnlyReason != evidence.OwnerOnlyReason || old.BlockedConnection != evidence.BlockedConnection || old.RecoveryWait != nil ||
		!slices.Equal(old.BlockedTaskCodes, evidence.BlockedTaskCodes) {
		return true, nil
	}
	if open.Phase == "snoozed" || open.HeldAt != nil {
		return false, nil
	}
	if reroute {
		return true, nil
	}
	if evidence.OwnerOnlyReason == ownerOnlyConnectionGrant && open.QuestionID != nil {
		if covered, err := pendingGrantProvisions(q, t.ID, evidence.BlockedConnection); err != nil || covered {
			return covered, err
		}
	}
	if open.QuestionID != nil {
		return repairLegacyStallCardNeedsWrite(q, open)
	}
	if evidence.OwnerOnlyReason != ownerOnlyNone && *open.StallStage != "owner" {
		return true, nil
	}
	return false, nil
}

// advanceWorkStallNeedsWrite evaluates in a read transaction whether advanceWorkStall
// would mutate state, so steady-state open stalls do not acquire GLOBAL and DISPATCH.
func advanceWorkStallNeedsWrite(q *Request, now time.Time, previous db.OpenWorkStallsRow, signal, system, hasBudget bool) (bool, error) {
	p, err := q.db().ProblemGet(q.ctx(), previous.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || p.State != "open" || deref(p.StallStage) != deref(previous.StallStage) || p.Reopened != previous.Reopened {
		return false, err
	}
	if p.Cause == taskRecoveryCause(previous.TaskID, legacyRecoveryDeadline) {
		return true, nil
	}
	if p.StallStage == nil || p.Cause != previous.Cause || jsonPathString(p.Data, "stallKind") != previous.StallKind {
		return false, nil
	}
	if previous.StallKind == "" {
		pending, err := stallDecisionPending(q, p)
		return !pending, err
	}
	if !signal && previous.TaskID != "" && p.QuestionID != nil {
		if held, err := scheduledDecisionHeld(q, previous.TaskID, *p.QuestionID, now); err != nil || held {
			return false, err
		}
	}
	if signal && (previous.StallKind == handoffStall || previous.StallKind == silentStall) {
		current, err := q.db().TaskStallSignals(q.ctx(), taskStallSignalParams(now, &previous.TaskID))
		if err != nil {
			return false, err
		}
		signal = len(current) > 0 && current[0].StallKind == previous.StallKind &&
			current[0].ExecutionID == jsonPathString(p.Data, "executionId")
	}
	if previous.TaskID != "" && prerequisiteWorkStall(previous.StallKind) {
		var evidence workStallEvidence
		if err := lenientDecode(p.Data, &evidence); err != nil {
			return false, err
		}
		t, err := taskLoad(q, evidence.TaskID)
		if err != nil && !errors.Is(err, errNotFound) {
			return false, err
		}
		if evidence.OwnerOnlyReason == ownerOnlyNone && t.ID != "" {
			wait, err := taskStallPrerequisite(q, t, now)
			if err != nil {
				return false, err
			}
			if wait.Reason != "" || evidence.RecoveryWait != nil {
				return true, nil
			}
		}
	}
	if previous.StallKind == "idle" || previous.StallKind == "blocked" || previous.StallKind == recoveryExhaustedStall {
		if pending, err := taskGitLabInstallationPending(q, previous.TaskID); err != nil || pending {
			return pending, err
		}
		executionID := jsonPathString(p.Data, "executionId")
		if previous.StallKind == recoveryExhaustedStall {
			executionID = ""
			task, err := taskLoad(q, previous.TaskID)
			if errors.Is(err, errNotFound) {
				return true, nil
			}
			if err != nil {
				return false, err
			}
			if active, err := deliverySupersedesExpiredLease(q, task, now); err != nil || active {
				if err != nil {
					return false, err
				}
				return recoveryQuestionReplaceable(q, p.QuestionID)
			}
		}
		if installed, err := installedDeliverySupersedesStall(q, previous.TaskID, executionID); err != nil || installed {
			if err != nil {
				return false, err
			}
			return recoveryQuestionReplaceable(q, p.QuestionID)
		}
	}
	if previous.StallKind == "system" && !system {
		return true, nil
	}
	if previous.StallKind != "system" && previous.StallKind != "idle" && !signal {
		if stallEpisodeOwnsProblem(p, previous.TaskID, previous.StallKind) {
			return true, nil
		}
		pending, err := stallDecisionPending(q, p)
		return !pending, err
	}
	if previous.StallKind == "idle" && !signal {
		return true, nil
	}
	if p.Phase == "snoozed" || p.HeldAt != nil {
		return false, nil
	}
	if p.QuestionID != nil {
		return repairLegacyStallCardNeedsWrite(q, p)
	}
	if *p.StallStage == "owner" {
		return true, nil
	}
	passEnded := previous.PassObservation == "confirmed" && previous.PassState == "succeeded"
	passFailed := previous.PassState == "failed" || previous.PassState == "cancelled"
	deadlineElapsed := p.StallDeadline != nil && !p.StallDeadline.After(now)
	if *p.StallStage == "diagnosis" {
		if p.StallDeadline == nil && p.Phase == "stuck" {
			return !limitClockStart(p.PhaseAt).Add(workStallPassWindow).After(now) && hasBudget, nil
		}
		if passEnded || deadlineElapsed || p.StallDeadline == nil && !p.PhaseAt.Add(workStallPassWindow).After(now) {
			return true, nil
		}
		if p.StallPassID != nil && !passFailed || p.OwnerBotID == nil {
			return false, nil
		}
		return true, nil
	}
	watching := p.Source == "work-stall" && *p.StallStage == "system" && p.Phase == "watching"
	if deadlineElapsed || (passEnded && !watching) {
		if *p.StallStage != "manager" && previous.StallKind == "question" {
			return false, nil
		}
		return true, nil
	}
	if p.StallPassID != nil {
		return passFailed && !previous.PassRepeated, nil
	}
	return p.OwnerBotID != nil, nil
}

func recordTaskStallSignal(q *Request, taskID string, now time.Time, attemptRecovery bool) error {
	current, err := workStallSignals(q, taskID, now)
	if err != nil || len(current) == 0 {
		return err
	}
	s := current[0]
	if s.StallKind == recoveryExhaustedStall {
		// The lifecycle reducer records the episode after attempting settlement.
		return nil
	}
	title := firstString(deref(s.Code), "Task") + " " + s.Title
	evidence := workStallEvidence{
		TaskID: s.TaskID, TaskCode: deref(s.Code), ExecutionID: s.ExecutionID,
		QuestionID:   s.QuestionID,
		RecoveryKind: s.RecoveryKind, Kind: s.StallKind, Reason: strings.Join(strings.Fields(s.Reason), " "), Blocker: s.Blocker,
	}
	if s.Blocker == missingCapabilityBlocker {
		// Another turn, a bot's included, cannot add a tool the placement lacks: the project owner fixes the setting.
		evidence.OwnerOnlyReason = ownerOnlyAccess
	}
	if s.StallKind != deliveryProofStall {
		evidence.Reason = cutRunes(evidence.Reason, 240)
	} else {
		// The reason quotes the delivery Problem in full: the person who handles it needs the exact refusal.
		// Its own Problem cause: recovery cleanup of stalled/pre-install Problems must not close it while proof is missing.
		evidence.RecoveryKind = deliveryProofStall
		evidence.RootReason = s.RootReason
		evidence.deliveryRecoveryTelemetry = deliveryRecoveryTelemetry{ReasonCode: s.ReasonCode, GapRefusalReason: s.GapRefusalReason}
	}
	if q.limitBudget != nil && (s.StallKind == handoffStall || s.StallKind == silentStall) {
		current, err := existingExecutionAgeStall(q, evidence, s.Since.Time)
		if err != nil || !current && !takeLimitBudget(q) {
			return err
		}
	}
	if s.StallKind == handoffStall && attemptRecovery {
		retried, refusal, err := settleHandoffExpiry(q, s, now)
		if errors.Is(err, errHandoffPlacementChanged) {
			return nil
		}
		if err != nil || retried {
			return err
		}
		// A poll may have stored its blocker while expiry waited for the
		// execution lock. Use the signal that is current after settlement.
		run, err := executionMaybe(q, s.ExecutionID)
		if err != nil {
			return err
		}
		if run != nil && run.WaitDetail != "" {
			evidence.Reason = cutRunes(strings.Join(strings.Fields(run.WaitDetail), " "), 240)
		}
		if refusal != "" {
			evidence.Reason = cutRunes(evidence.Reason+" Automatic retry refused: "+refusal, 480)
		}
	}
	if s.StallKind == "blocked" {
		if pending, err := taskGitLabInstallationPending(q, taskID); err != nil || pending {
			return err
		}
		if installed, err := installedDeliverySupersedesStall(q, taskID, s.ExecutionID); err != nil || installed {
			return err
		}
		run, err := executionMaybe(q, s.ExecutionID)
		if err != nil {
			return err
		}
		if problem, err := executionMergePermissionBlock(q, run); err != nil || problem != "" {
			return err
		}
		if block, err := taskRecoveryConnectionBlock(q, s.TaskID, run, nil); err != nil {
			return err
		} else if block.reason != "" {
			evidence.Reason = block.reason
			evidence.connectionProfileOmission = block.profileOmission
			if block.missing && run != nil && run.Report != nil && run.Report.BlockedConnection != nil {
				evidence.BlockedConnection = run.Report.BlockedConnection.Connection
			}
			if !block.profileOmission {
				evidence.OwnerOnlyReason = ownerOnlyConnectionGrant
			}
			return recordWorkStall(q, now, s.Since.Time, deref(s.ProjectID), title, evidence)
		}
	}
	// Compatibility settlement may already hold execution locks. The audit
	// owns automatic admission and takes the session lock first.
	if attemptRecovery && s.StallKind == "blocked" {
		var retried bool
		var refusal string
		// A missing capability is not cured by another turn on the same placement: no recovery turn is spent.
		if s.Blocker != missingCapabilityBlocker {
			var err error
			retried, refusal, err = tryWorkStallRecovery(q, evidence, s.Since.Time)
			if err != nil || retried {
				return err
			}
		}
		if refusal != "" {
			// A refused automatic retry hands the stall to the next actor with the
			// refusal as its evidence instead of ending silently.
			evidence.Reason = cutRunes(strings.TrimSpace(evidence.Reason+" Automatic retry refused: "+refusal), 480)
		}
	}
	return recordWorkStall(q, now, s.Since.Time, deref(s.ProjectID), title, evidence)
}

func existingExecutionAgeStall(q *Request, evidence workStallEvidence, since time.Time) (bool, error) {
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(evidence.TaskID, "stalled"))
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || p.StallStage == nil {
		return false, err
	}
	var old workStallEvidence
	if err := lenientDecode(p.Data, &old); err != nil {
		return false, err
	}
	t, err := taskLoad(q, evidence.TaskID)
	if err != nil {
		return false, err
	}
	evidence.Key = new(evidence.stallKey(t, since))
	return evidence.matches(old), nil
}

func installedDeliverySupersedesStall(q *Request, taskID, executionID string) (bool, error) {
	proof, err := q.db().TaskDeliveryProof(q.ctx(), taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return false, err
	}
	return deliverySupersedesRecovery(q, taskID, executionID, pr)
}

func tryWorkStallRecovery(q *Request, evidence workStallEvidence, since time.Time) (bool, string, error) {
	if refused, err := taskRetryRefused(q, evidence.TaskID, evidence.ExecutionID); err != nil || refused {
		return false, "", err
	}
	t, err := taskLoad(q, evidence.TaskID)
	if err != nil {
		return false, "", err
	}
	key := evidence.stallKey(t, since)
	e, err := executionMaybe(q, key.ExecutionID)
	if err != nil {
		return false, "", err
	}
	if e == nil || e.SessionID == "" {
		return false, "", nil
	}
	if err := kitLock(q, "session:"+e.SessionID); err != nil {
		return false, "", err
	}
	t, err = currentWorkStall(q, key)
	if err != nil {
		return false, "", stallRetryError(err)
	}
	latest, signature, err := stallRetryLatest(q, t, key, automaticStallRetry, "")
	if err != nil {
		return false, stallRetryRefusal(err), stallRetryError(err)
	}
	_, err = retryTaskRecovery(q, t, latest, evidence.RecoveryKind, "", "")
	if err != nil {
		return false, stallRetryRefusal(err), stallRetryError(err)
	}
	if err := recordStallRetry(q, t, automaticStallRetry, signature); err != nil {
		return false, "", err
	}
	return true, "", clearSupersededTaskRecovery(q, t.ID)
}

func stallRequiresDiagnosis(key workStallKey, run *agentExecution) bool {
	return key.Blocker == "incomplete" && run != nil && run.Report != nil && run.Report.BlockedConnection == nil
}

func stallRetrySignature(q *Request, t db.Task, key workStallKey, latest db.TaskAcceptanceExecutionRow, mode string) (string, error) {
	if key.Kind != "blocked" {
		return "", nil
	}
	run, err := executionMaybe(q, key.ExecutionID)
	if err != nil {
		return "", err
	}
	if run == nil || stallRequiresDiagnosis(key, run) {
		return "", fail(409, "Diagnose the incomplete work before continuing it")
	}
	if placementMisfire(run) {
		return "", nil // placement put the run on a host outside the project's environments: not the task's blocker (T-FLT-1155)
	}
	target := "task:" + t.ID
	if mode == ownerStallRetry && q.ownerStallRetryPreview {
		if _, registered := txLockStates.Load(q.tx); registered && !txWrites(q.tx) {
			// This projection discards the signature. Without a visible receipt, no signature can match.
			recorded, err := q.db().WorkStallRetryRecorded(q.ctx(), db.WorkStallRetryRecordedParams{
				Target: target, Field: mode,
			})
			if err != nil || !recorded {
				return "", err
			}
		}
	}
	progress, err := q.db().TaskRecoveryProgress(q.ctx(), &t.ID)
	if err != nil {
		return "", err
	}
	slices.Sort(progress)
	evidence := struct {
		Class, Problem string
		Connection     *contract.WorkerBlockedConnection
		Progress       []string
		NotBefore      string `json:",omitempty"` // a new schedule is new progress: the blocker may be retried once
	}{Class: key.Blocker, Problem: deref(latest.Problem), Progress: progress}
	if t.NotBefore != nil {
		evidence.NotBefore = t.NotBefore.UTC().Format(time.RFC3339)
	}
	if run.Report != nil {
		evidence.Connection = run.Report.BlockedConnection
	}
	signature := fmt.Sprintf("%x", sha256.Sum256(jsonBytes(evidence)))
	seen, err := q.db().WorkStallRetrySeen(q.ctx(), db.WorkStallRetrySeenParams{
		Target: target, Field: mode, Signature: jsonBytes(signature),
	})
	if err == nil && seen {
		err = fail(409, "The same blocker was already retried without new verified progress")
	}
	return signature, err
}

func recordStallRetry(q *Request, t db.Task, mode, signature string) error {
	if signature == "" {
		return nil
	}
	return audit(q, "task:"+t.ID, mode, nil, signature, auditExtra{ProjectID: t.ProjectID})
}

// stallRetryRefusal: the message of a 409 refusal, which the stall carries to its next actor.
func stallRetryRefusal(err error) string {
	var refusal *HTTPError
	if errors.As(err, &refusal) && refusal.Code == 409 {
		return refusal.Msg
	}
	return ""
}

// stallRetryError: err unless it is a 409 refusal.
func stallRetryError(err error) error {
	if stallRetryRefusal(err) != "" {
		return nil
	}
	return err
}

func recordSystemWorkStall(q *Request, now time.Time, open []db.OpenWorkStallsRow) error {
	for _, s := range open {
		if s.Cause == systemWorkStallCause {
			return nil
		}
	}
	return recordWorkStall(q, now, now.Add(-time.Hour), "", "", workStallEvidence{
		Kind: "system", Reason: "No open task moved for an hour while work was eligible",
	})
}

func advanceWorkStall(q *Request, now time.Time, previous db.OpenWorkStallsRow, signal, system bool) error {
	p, err := q.db().ProblemGet(q.ctx(), previous.ID)
	if err != nil || p.State != "open" || deref(p.StallStage) != deref(previous.StallStage) || p.Reopened != previous.Reopened {
		return err
	}
	if p.Cause == taskRecoveryCause(previous.TaskID, legacyRecoveryDeadline) {
		if err := problemsCloseIDs(q, []string{p.ID}, "cleared"); err != nil {
			return err
		}
		return wakeTask(q, previous.TaskID)
	}
	// The row was listed before this lock. A replaced cause or stall type is another episode: the next pass reads it.
	if p.StallStage == nil || p.Cause != previous.Cause || jsonPathString(p.Data, "stallKind") != previous.StallKind {
		return nil
	}
	if previous.StallKind == "" {
		return endWorkStall(q, p, previous.TaskID, "")
	}
	if !signal && previous.TaskID != "" && p.QuestionID != nil {
		// Scheduled start (task-lifecycle.md): a task scheduled ahead has no stall signal, yet a pending owner
		// decision on its Problem stays open with its card; notBefore only delays the task.
		if held, err := scheduledDecisionHeld(q, previous.TaskID, *p.QuestionID, now); err != nil || held {
			return err
		}
	}
	// A missing signal is read again under the lock: it may have come back since the pass listed it.
	ageStall := previous.StallKind == handoffStall || previous.StallKind == silentStall
	if previous.TaskID != "" && (signal && ageStall || !signal && previous.StallKind != "idle" && previous.StallKind != "system") {
		current, err := workStallSignals(q, previous.TaskID, now)
		if err != nil {
			return err
		}
		// A budget-deferred replacement can have the same kind as this
		// Problem. Only advance the execution that still owns the signal.
		signal = len(current) > 0 && current[0].StallKind == previous.StallKind &&
			(!ageStall || current[0].ExecutionID == jsonPathString(p.Data, "executionId"))
	}
	if previous.TaskID != "" && prerequisiteWorkStall(previous.StallKind) {
		var evidence workStallEvidence
		if err := lenientDecode(p.Data, &evidence); err != nil {
			return err
		}
		t, err := taskLoad(q, evidence.TaskID)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		if held, err := retainTaskStallWait(q, p, evidence, t, now); err != nil || held {
			return err
		}
	}
	if previous.StallKind == "idle" || previous.StallKind == "blocked" || previous.StallKind == recoveryExhaustedStall {
		if pending, err := taskGitLabInstallationPending(q, previous.TaskID); err != nil {
			return err
		} else if pending {
			return problemsCloseIDs(q, []string{p.ID}, "cleared")
		}
		executionID := jsonPathString(p.Data, "executionId")
		if previous.StallKind == recoveryExhaustedStall {
			// Any exact installation supersedes expiry of a recovery lease.
			executionID = ""
			task, err := taskLoad(q, previous.TaskID)
			if errors.Is(err, errNotFound) {
				return problemsCloseIDs(q, []string{p.ID}, "cleared")
			}
			if err != nil {
				return err
			}
			if active, err := deliverySupersedesExpiredLease(q, task, now); err != nil {
				return err
			} else if active {
				if replaceable, err := recoveryQuestionReplaceable(q, p.QuestionID); err != nil || !replaceable {
					return err
				}
				return problemsCloseIDs(q, []string{p.ID}, "cleared")
			}
		}
		if installed, err := installedDeliverySupersedesStall(q, previous.TaskID, executionID); err != nil {
			return err
		} else if installed {
			if replaceable, err := recoveryQuestionReplaceable(q, p.QuestionID); err != nil || !replaceable {
				return err
			}
			return problemsCloseIDs(q, []string{p.ID}, "cleared")
		}
	}
	if previous.StallKind == "system" && !system {
		return problemsCloseIDs(q, []string{p.ID}, "cleared")
	}
	if previous.StallKind != "system" && previous.StallKind != "idle" && !signal {
		return endWorkStall(q, p, previous.TaskID, previous.StallKind)
	}
	if previous.StallKind == "idle" && !signal {
		idleBefore := now.Add(-taskIdleInterval())
		ids, err := q.db().TaskLivenessDue(q.ctx(), db.TaskLivenessDueParams{
			IdleBefore: tsOf(&idleBefore), TaskID: &previous.TaskID, IncludeOpenStall: true,
		})
		if err != nil {
			return err
		}
		stages, err := taskDeliveryActivity(q, []string{previous.TaskID})
		if err != nil {
			return err
		}
		if deliveryInFlight(stages[previous.TaskID]) {
			return problemsCloseIDs(q, []string{p.ID}, "cleared")
		}
		var e workStallEvidence
		if err := lenientDecode(p.Data, &e); err != nil {
			return err
		}
		t, err := taskLoad(q, previous.TaskID)
		if errors.Is(err, errNotFound) {
			return problemsCloseIDs(q, []string{p.ID}, "cleared")
		}
		if err != nil {
			return err
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if e.ExecutionID != latest.ID || !p.StallSince.Equal(idleStallSince(t, latest, taskIdleInterval())) ||
			e.Key != nil && !sameStallKey(e.Key, new(e.stallKey(t, *p.StallSince))) {
			return problemsCloseIDs(q, []string{p.ID}, "cleared")
		}
		if len(ids) == 0 {
			// A queued reducer pass has custody temporarily. If it leaves
			// the underlying stall unchanged, keep its existing duty pass.
			if wake, err := q.db().TaskWakeForAction(q.ctx(), &t.ID); err == nil && wake.Kind == "task" {
				return nil
			} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			return problemsCloseIDs(q, []string{p.ID}, "cleared")
		}
	}
	if p.Phase == "snoozed" || p.HeldAt != nil {
		return nil
	}
	if p.QuestionID != nil {
		return repairLegacyStallCard(q, p)
	}
	if *p.StallStage == "owner" {
		_, err := askWorkStallDecision(q, p, "")
		return err
	}
	// Only a pass that ended well looked at the stall. After a failed one the same stage is asked once more; the
	// window, not the failure, moves the stall on.
	passEnded := previous.PassObservation == "confirmed" && previous.PassState == "succeeded"
	passFailed := previous.PassState == "failed" || previous.PassState == "cancelled"
	deadlineElapsed := p.StallDeadline != nil && !p.StallDeadline.After(now)
	if *p.StallStage == "diagnosis" {
		if p.StallDeadline == nil && p.Phase == "stuck" {
			// Stuck is not an end: after one more window the last stage comes.
			// The window starts no earlier than this coordinator, and a pass moves
			// at most limitPassCap stalls, so a deploy brings no burst of cards.
			if limitClockStart(p.PhaseAt).Add(workStallPassWindow).After(now) || !takeLimitBudget(q) {
				return nil
			}
			return workStallStage(q, p.ID, deref(p.ProjectID), nil, "owner", *p.StallSince, now)
		}
		// Older diagnosis rows have no recorded window. Use the last phase
		// date to bound the remaining wait without re-admitting their pass.
		if passEnded || deadlineElapsed || p.StallDeadline == nil && !p.PhaseAt.Add(workStallPassWindow).After(now) {
			note := "The diagnosis window expired without resolving the work stall."
			if passEnded {
				note = "The diagnosis pass ended without resolving the work stall."
			}
			updated, err := q.db().WorkStallDiagnosisStuck(q.ctx(), db.WorkStallDiagnosisStuckParams{ID: p.ID, FallbackNote: note})
			if err != nil || updated == 0 {
				return err
			}
			return audit(q, "problem:"+p.ID, "phase", p.Phase, "stuck", auditExtra{ProjectID: p.ProjectID, Reason: note})
		}
		return admitWorkStallDiagnosis(q, p, passFailed)
	}
	watching := p.Source == "work-stall" && *p.StallStage == "system" && p.Phase == "watching"
	if deadlineElapsed || (passEnded && !watching) {
		if *p.StallStage == "manager" {
			// The system stage takes a new owner: never a paused bot. Without an unpaused
			// system duty the current owner stays when unpaused; otherwise none.
			bot, err := newProblemOwner(q, "")
			if err != nil {
				return err
			}
			if bot == nil && p.OwnerBotID != nil {
				if ok, err := botUnpaused(q, *p.OwnerBotID); err != nil {
					return err
				} else if ok {
					bot = p.OwnerBotID
				}
			}
			if err := workStallStage(q, p.ID, deref(p.ProjectID), bot, "system", *p.StallSince, now); err != nil {
				return err
			}
			return admitWorkStallPass(q, bot, p.ID, p.Reopened, "system")
		}
		if previous.StallKind == "question" {
			return nil
		}
		if p.OwnerBotID == nil {
			p.OwnerBotID, err = newProblemOwner(q, deref(p.ProjectID))
			if err != nil {
				return err
			}
		}
		if err := workStallStage(q, p.ID, deref(p.ProjectID), p.OwnerBotID, "diagnosis", *p.StallSince, now); err != nil {
			return err
		}
		p.StallPassID = nil
		return admitWorkStallDiagnosis(q, p, false)
	}
	stage := *p.StallStage
	if p.StallPassID != nil {
		if !passFailed || previous.PassRepeated {
			return nil
		}
		if err := q.db().WorkStallPassFailed(q.ctx(), p.ID); err != nil {
			return err
		}
		stage += stallPassAgain
	}
	return admitWorkStallPass(q, p.OwnerBotID, p.ID, p.Reopened, stage)
}

// stallPassAgain marks the request of a stage's second pass: a stage has at most one.
const stallPassAgain = ":again"

func admitWorkStallPass(q *Request, owner *string, id string, reopened int32, stage string) error {
	if owner == nil {
		return nil
	}
	bot, err := readStallDutyBot(q, *owner)
	if err != nil || bot == nil {
		return err
	}
	_, _, _, err = admitBotWake(q, bot, botWakeReq{
		Cause: "work-stall", DedupKey: fmt.Sprintf("stall:%s:%d:%s", id, reopened, stage),
		SentBy: "fleet", Source: "trigger", Thread: problemsSubject,
	})
	return err
}

func admitWorkStallDiagnosis(q *Request, p db.Problem, again bool) error {
	if p.StallPassID != nil && !again || p.OwnerBotID == nil {
		return nil
	}
	bot, err := readStallDutyBot(q, *p.OwnerBotID)
	if err != nil || bot == nil {
		return err
	}
	if err := verifyPersonProjectAccess(q, bot.Director, deref(p.ProjectID),
		"Bot director is no longer a person of this Fleet", "Bot director no longer has access to the Problem project",
	); err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code == 403 {
			return nil
		}
		return err
	}
	stage := "diagnosis"
	if again {
		stage += stallPassAgain
	}
	_, _, _, err = admitBotWake(q, bot, botWakeReq{
		Cause: "work-stall", DedupKey: fmt.Sprintf("stall:%s:%d:%s", p.ID, p.Reopened, stage),
		Text:   fmt.Sprintf("Diagnose and repair the unresolved work stall in %s. %s", problemCode(p.Seq), stallDiagnosisInstructions),
		SentBy: "fleet", Source: "problem", Thread: problemSubject(p.ID), FocusedProblem: p.ID,
	})
	return err
}

// scheduledDecisionHeld: the task is scheduled ahead and the Problem's owner card is still open.
func scheduledDecisionHeld(q *Request, taskID, questionID string, now time.Time) (bool, error) {
	t, err := taskLoad(q, taskID)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	if err != nil || !scheduledAhead(t, now) {
		return false, err
	}
	return q.db().ProblemQuestionOpen(q.ctx(), questionID)
}

// placementMisfire: the run failed project-forge-unready on a host that its own frozen project settings list no
// environment for.
func placementMisfire(run *agentExecution) bool {
	if run == nil || deref(run.HostID) == "" || !strings.Contains(run.Error, "project-forge-unready") {
		return false
	}
	settings := agentView[projectSnapshot](run.ProjectSnapshot).Settings
	return jsonIsObject(settings) && hostLacksEnvironment(agentView[preparationSettings](settings).Environments, *run.HostID)
}

// A subsequent audit must not clear an expired lease on the same stale
// pending receipt that caused the lifecycle pass to report it.
func deliverySupersedesExpiredLease(q *Request, task db.Task, now time.Time) (bool, error) {
	proof, err := q.db().TaskDeliveryProof(q.ctx(), task.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	var pr deliveryMergedPR
	if err == nil && deref(proof.ProjectID) == deref(task.ProjectID) {
		pr, err = scopedRetainedDelivery(q, proof)
		if err != nil {
			return false, err
		}
	}
	change, err := taskRecoveryDeliveryChange(q, task, proof, pr)
	if err != nil || !deliveryHeadInFlight(change.stage) {
		return deliveryInFlight(change.stage), err
	}
	if pr.Stage == "" {
		return change.sourceObserved && deliveryObservationFresh(now, change.observedAt), nil
	}
	if pr.URL != change.url || pr.Number != change.number || pr.Branch != change.branch ||
		pr.HeadSHA != change.head || pr.Stage != string(change.stage) {
		return false, err
	}
	return currentHeadObservationFresh(q, task, proof, pr, now)
}
