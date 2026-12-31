package main

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type waitingReviewChangeKey struct {
	ProjectID string `json:"project_id"`
	Provider  string `json:"provider"`
	ForgeHost string `json:"forge_host"`
	Repo      string `json:"repo"`
	Number    int64  `json:"number"`
	Branch    string `json:"branch"`
}

type waitingPubHistoryKey struct {
	project, provider, host, repo, number string
}

// waitingRecoveryBatch holds set-based read-only snapshots of per-task recovery eligibility data
// for a single problems_list.waiting phase. Mutations and single-problem reads leave q.waitingBatch nil.
type waitingRecoveryBatch struct {
	tasksLoaded             map[string]bool
	tasks                   map[string]db.Task
	eligibleTasks           map[string]bool
	latest                  map[string]db.TaskAcceptanceExecutionRow
	earlier                 map[string]db.TaskAcceptanceExecutionRow
	linkedExecution         map[string]bool
	proofs                  map[string]db.TaskDeliveryResult
	receiptTasks            map[string]bool
	receipts                map[[2]string][]db.TaskPublishingStatusReceiptsRow
	forgeRefs               map[string][]db.TaskDeliveryForgeRefsRow
	pubHistoryLoaded        map[waitingPubHistoryKey]bool
	pubHistory              map[waitingPubHistoryKey][]db.RetainedPublishingDisplayHistoryRow
	originals               map[string][]db.TaskOriginalArtifactsRow
	taskOnlyOriginals       map[string][]db.TaskStoredArtifactNamesRow
	unscopedFlags           map[string]db.WaitingTaskUnscopedFlagsRow
	livenessWakes           map[string]db.WaitingTaskLivenessWakesRow
	recoveryProblems        map[string][]db.WaitingTaskRecoveryProblemsRow
	openAcceptances         map[string][]db.TaskOpenAcceptancesRow
	botAcceptances          map[string]db.TaskBotAcceptanceRow
	latestPublishedPR       map[string]db.TaskLatestPublishedPRRow
	reviewChangeKeys        map[waitingReviewChangeKey]bool
	reviewChangeStates      map[waitingReviewChangeKey]db.TaskReviewChangeStateRow
	stallSchedulesLoaded    bool
	stallSchedules          []db.WaitingTaskStallObservationSchedulesRow
	stallExternalDecisions  map[string][]db.Question
	executionsLoaded        map[string]bool
	executions              map[string]db.Execution
	sessionsLoaded          map[string]bool
	sessions                map[string]db.Session
	activeExecBySession     map[string]db.Execution
	queuedMessagesBySession map[string][]db.QueuedMessage
	replyFlags              map[[2]string]db.WaitingTaskReplyFlagsRow
	openProblemCausesLoaded map[string]bool
	openProblemCauses       map[string]bool
	taskRecoveries          map[string]db.TaskRecovery
	deliveryRejections      map[string][]db.TaskDeliveryRejectionsRow
}

func preloadWaitingRecoveryBatch(q *Request, rows []db.ProblemsListRow) (*waitingRecoveryBatch, error) {
	if txWrites(q.tx) || len(rows) == 0 {
		return nil, nil
	}
	bot, _ := problemCaller(q)
	if bot == "" && (q.person == nil || isViewer(q.person)) {
		return nil, nil
	}
	seenTask := map[string]bool{}
	var taskIDs []string
	type probTask struct {
		p      db.Problem
		taskID string
	}
	var candidates []probTask
	for _, listed := range rows {
		p := listed.Problem
		if p.Source != "task-recovery" || p.State != "open" || p.ProjectID == nil || !mayAccessProjectID(q.person, *p.ProjectID) {
			continue
		}
		var evidence struct {
			TaskID string `json:"taskId"`
		}
		if json.Unmarshal(p.Data, &evidence) != nil || evidence.TaskID == "" {
			continue
		}
		candidates = append(candidates, probTask{p: p, taskID: evidence.TaskID})
		if !seenTask[evidence.TaskID] {
			seenTask[evidence.TaskID] = true
			taskIDs = append(taskIDs, evidence.TaskID)
		}
	}
	if len(taskIDs) == 0 {
		return nil, nil
	}

	b := &waitingRecoveryBatch{
		tasksLoaded:             seenTask,
		tasks:                   make(map[string]db.Task, len(taskIDs)),
		eligibleTasks:           make(map[string]bool, len(taskIDs)),
		latest:                  make(map[string]db.TaskAcceptanceExecutionRow, len(taskIDs)),
		earlier:                 make(map[string]db.TaskAcceptanceExecutionRow, len(taskIDs)),
		linkedExecution:         make(map[string]bool, len(taskIDs)),
		proofs:                  make(map[string]db.TaskDeliveryResult, len(taskIDs)),
		receiptTasks:            make(map[string]bool, len(taskIDs)),
		receipts:                make(map[[2]string][]db.TaskPublishingStatusReceiptsRow),
		forgeRefs:               make(map[string][]db.TaskDeliveryForgeRefsRow),
		pubHistoryLoaded:        make(map[waitingPubHistoryKey]bool),
		pubHistory:              make(map[waitingPubHistoryKey][]db.RetainedPublishingDisplayHistoryRow),
		originals:               make(map[string][]db.TaskOriginalArtifactsRow),
		taskOnlyOriginals:       make(map[string][]db.TaskStoredArtifactNamesRow),
		unscopedFlags:           make(map[string]db.WaitingTaskUnscopedFlagsRow, len(taskIDs)),
		livenessWakes:           make(map[string]db.WaitingTaskLivenessWakesRow, len(taskIDs)),
		recoveryProblems:        make(map[string][]db.WaitingTaskRecoveryProblemsRow),
		openAcceptances:         make(map[string][]db.TaskOpenAcceptancesRow),
		botAcceptances:          make(map[string]db.TaskBotAcceptanceRow),
		latestPublishedPR:       make(map[string]db.TaskLatestPublishedPRRow),
		reviewChangeKeys:        make(map[waitingReviewChangeKey]bool),
		reviewChangeStates:      make(map[waitingReviewChangeKey]db.TaskReviewChangeStateRow),
		stallExternalDecisions:  make(map[string][]db.Question),
		executionsLoaded:        make(map[string]bool),
		executions:              make(map[string]db.Execution),
		sessionsLoaded:          make(map[string]bool),
		sessions:                make(map[string]db.Session),
		activeExecBySession:     make(map[string]db.Execution),
		queuedMessagesBySession: make(map[string][]db.QueuedMessage),
		replyFlags:              make(map[[2]string]db.WaitingTaskReplyFlagsRow),
		openProblemCausesLoaded: make(map[string]bool),
		openProblemCauses:       make(map[string]bool),
		taskRecoveries:          make(map[string]db.TaskRecovery),
		deliveryRejections:      make(map[string][]db.TaskDeliveryRejectionsRow),
	}

	taskRows, err := q.db().WaitingTasksByIDs(q.ctx(), taskIDs)
	if err != nil {
		return nil, err
	}
	for _, t := range taskRows {
		b.tasks[t.ID] = t
	}

	var eligibleIDs, projectIDs []string
	seenProj := map[string]bool{}
	for _, c := range candidates {
		t, ok := b.tasks[c.taskID]
		if !ok || deref(t.ProjectID) != deref(c.p.ProjectID) ||
			!strings.HasPrefix(c.p.Cause, taskRecoveryCause(t.ID, "")) ||
			(!openTask[string(t.State)] && t.State != db.TaskStateFailed) ||
			t.State == db.TaskStatePaused || t.HeldBy != nil {
			continue
		}
		if !b.eligibleTasks[t.ID] {
			b.eligibleTasks[t.ID] = true
			eligibleIDs = append(eligibleIDs, t.ID)
			if pid := deref(t.ProjectID); pid != "" && !seenProj[pid] {
				seenProj[pid] = true
				projectIDs = append(projectIDs, pid)
			}
		}
	}
	if len(eligibleIDs) == 0 {
		return b, nil
	}

	latestRows, err := q.db().WaitingTaskAcceptanceExecutions(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range latestRows {
		b.latest[r.TaskID] = db.TaskAcceptanceExecutionRow{
			ID: r.ID, Kind: r.Kind, State: r.State, Observation: r.Observation, Problem: r.Problem,
			SessionID: r.SessionID, StartedAt: r.StartedAt, EndedAt: r.EndedAt,
			DirectedBy: r.DirectedBy, ProjectID: r.ProjectID, ProfileID: r.ProfileID,
			AutomaticStop: r.AutomaticStop, Outcome: r.Outcome, NeverStarted: r.NeverStarted,
		}
	}

	linked, err := q.db().TasksWithLinkedExecution(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, id := range linked {
		b.linkedExecution[id] = true
	}

	earlierRows, err := q.db().WaitingTaskEarlierExecutions(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range earlierRows {
		b.earlier[r.TaskID] = db.TaskAcceptanceExecutionRow{
			ID: r.ID, Kind: r.Kind, State: r.State, Observation: r.Observation, Problem: r.Problem,
			SessionID: r.SessionID, StartedAt: r.StartedAt, EndedAt: r.EndedAt,
			DirectedBy: r.DirectedBy, ProjectID: r.ProjectID, ProfileID: r.ProfileID,
			AutomaticStop: r.AutomaticStop, Outcome: r.Outcome, NeverStarted: r.NeverStarted,
		}
	}

	proofRows, err := q.db().WaitingTaskDeliveryProofs(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range proofRows {
		b.proofs[r.TaskID] = r
	}

	origRows, err := q.db().WaitingTaskOriginalArtifacts(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range origRows {
		b.originals[r.TaskID] = append(b.originals[r.TaskID], db.TaskOriginalArtifactsRow{ID: r.ID, Name: r.Name})
		if r.TaskOnly {
			b.taskOnlyOriginals[r.TaskID] = append(b.taskOnlyOriginals[r.TaskID], db.TaskStoredArtifactNamesRow{ID: r.ID, Name: r.Name})
		}
	}

	refRows, err := q.db().TaskDeliveryForgeRefs(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range refRows {
		b.forgeRefs[r.TaskID] = append(b.forgeRefs[r.TaskID], r)
	}

	unscopedRows, err := unscoped(q, func() ([]db.WaitingTaskUnscopedFlagsRow, error) {
		return q.db().WaitingTaskUnscopedFlags(q.ctx(), eligibleIDs)
	})
	if err != nil {
		return nil, err
	}
	for _, r := range unscopedRows {
		b.unscopedFlags[r.TaskID] = r
	}

	livenessRows, err := q.db().WaitingTaskLivenessWakes(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range livenessRows {
		b.livenessWakes[r.TaskID] = r
	}

	recProbRows, err := q.db().WaitingTaskRecoveryProblems(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range recProbRows {
		b.recoveryProblems[r.TaskID] = append(b.recoveryProblems[r.TaskID], r)
	}

	openAccRows, err := q.db().WaitingTaskOpenAcceptances(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range openAccRows {
		b.openAcceptances[r.TaskID] = append(b.openAcceptances[r.TaskID], db.TaskOpenAcceptancesRow{
			ID: r.ID, ExecutionID: r.ExecutionID, AskedBy: r.AskedBy, Data: r.Data,
		})
	}

	botAccRows, err := q.db().WaitingTaskBotAcceptances(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range botAccRows {
		b.botAcceptances[r.TaskID] = db.TaskBotAcceptanceRow{
			ID: r.ID, ProjectID: r.ProjectID, ExecutionID: r.ExecutionID,
			Data: r.Data, AskedBy: r.AskedBy, AddressedTo: r.AddressedTo,
		}
	}

	latestPRRows, err := q.db().WaitingTaskLatestPublishedPRs(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	var reviewKeys []waitingReviewChangeKey
	for _, r := range latestPRRows {
		b.latestPublishedPR[r.TaskID] = db.TaskLatestPublishedPRRow{
			Provider: r.Provider, Host: r.Host, Repo: r.Repo, Number: r.Number,
			Branch: r.Branch, BaseBranch: r.BaseBranch, HeadSha: r.HeadSha, Url: r.Url,
			State: r.State, SourceExecutionID: r.SourceExecutionID, PublishedAt: r.PublishedAt,
		}
		if r.Number > 0 {
			if pid := deref(b.tasks[r.TaskID].ProjectID); pid != "" {
				k := waitingReviewChangeKey{
					ProjectID: pid, Provider: r.Provider, ForgeHost: r.Host,
					Repo: r.Repo, Number: r.Number, Branch: r.Branch,
				}
				if !b.reviewChangeKeys[k] {
					b.reviewChangeKeys[k] = true
					reviewKeys = append(reviewKeys, k)
				}
			}
		}
	}
	if len(reviewKeys) > 0 {
		stateRows, err := q.db().WaitingTaskReviewChangeStates(q.ctx(), jsonBytes(reviewKeys))
		if err != nil {
			return nil, err
		}
		for _, r := range stateRows {
			if idx := int(r.Candidate) - 1; idx >= 0 && idx < len(reviewKeys) {
				b.reviewChangeStates[reviewKeys[idx]] = db.TaskReviewChangeStateRow{
					State: r.State, Head: r.Head, ObservedAt: r.ObservedAt,
				}
			}
		}
	}

	if len(projectIDs) > 0 {
		schedRows, err := q.db().WaitingTaskStallObservationSchedules(q.ctx(), db.WaitingTaskStallObservationSchedulesParams{
			ProjectIds: projectIDs, TaskIds: eligibleIDs,
		})
		if err != nil {
			return nil, err
		}
		b.stallSchedules = schedRows
		b.stallSchedulesLoaded = true

		// Load publishing status receipts once for all eligible tasks that may inspect taskOwnChange.
		for _, id := range eligibleIDs {
			b.receiptTasks[id] = true
		}
		recRows, err := q.db().WaitingTaskPublishingStatusReceipts(q.ctx(), db.WaitingTaskPublishingStatusReceiptsParams{
			TaskIds: eligibleIDs, ProjectIds: projectIDs,
		})
		if err != nil {
			return nil, err
		}
		var historyKeys []retainedPublishingHistoryKey
		var historyLookup []waitingPubHistoryKey
		addHistoryKey := func(project, provider, host, repo string, number int64) {
			if project == "" || number <= 0 {
				return
			}
			numStr := strconv.FormatInt(number, 10)
			lk := waitingPubHistoryKey{project: project, provider: provider, host: host, repo: repo, number: numStr}
			if !b.pubHistoryLoaded[lk] {
				b.pubHistoryLoaded[lk] = true
				historyLookup = append(historyLookup, lk)
				historyKeys = append(historyKeys, retainedPublishingHistoryKey{
					ProjectID: project, Provider: provider, Host: host, Repo: repo, Number: numStr,
				})
			}
		}
		for _, r := range recRows {
			k := [2]string{r.TaskID, r.ProjectID}
			b.receipts[k] = append(b.receipts[k], db.TaskPublishingStatusReceiptsRow{
				At: r.At, Value: r.Value, Field: r.Field, TimeUnknown: r.TimeUnknown, Superseded: r.Superseded,
			})
			if entry, ok := decodeRetainedPublishingEntry(r.Value, r.Field, r.At, r.TimeUnknown, r.Superseded); ok {
				addHistoryKey(r.ProjectID, string(entry.Provider), entry.Host, entry.Repo, entry.Number)
			}
		}
		for _, proof := range b.proofs {
			if pr, err := retainedDelivery(proof); err == nil && !pr.Delivered && pr.MergedAt == "" {
				c := proofChange(pr)
				addHistoryKey(deref(proof.ProjectID), c.provider, c.host, c.repo, c.number)
			}
		}
		// Include in-memory publishing records and delivery snapshot items/changes (mirroring taskOwnChange)
		// so snapshot-only changes with missing or unresolved receipts still share one history read.
		var memRecords []cachedPublishingRecord
		var branches, sources []string
		pubMu.Lock()
		for _, r := range pubRecords {
			if seenProj[r.ProjectId] {
				memRecords = append(memRecords, r)
				branches = append(branches, deref(r.Branch))
				if src := deref(r.SourceExecutionId); src != "" {
					sources = append(sources, src)
				}
			}
		}
		pubMu.Unlock()
		deliveryMu.Lock()
		last := deliveryLast
		deliveryMu.Unlock()
		for _, repo := range last.repos {
			for _, it := range repo.items {
				branches = append(branches, deref(it.Branch))
			}
		}
		byBranch, err := branchTasks(q, branches)
		if err != nil {
			return nil, err
		}
		bySource, err := sourceTasks(q, sources)
		if err != nil {
			return nil, err
		}
		for _, r := range memRecords {
			if tid := firstString(byBranch[branchSession(deref(r.Branch))], bySource[deref(r.SourceExecutionId)][1]); b.eligibleTasks[tid] && deref(b.tasks[tid].ProjectID) == r.ProjectId {
				addHistoryKey(r.ProjectId, string(r.Provider), r.Host, r.Repo, r.Number)
			}
		}
		for _, repo := range last.repos {
			for _, it := range repo.items {
				if tid := byBranch[branchSession(deref(it.Branch))]; b.eligibleTasks[tid] {
					addHistoryKey(deref(b.tasks[tid].ProjectID), deref(it.Provider), firstString(deref(it.Host), urlHost(it.Url)), it.Repo, it.Number)
				}
			}
		}
		for _, tid := range eligibleIDs {
			project := deref(b.tasks[tid].ProjectID)
			for _, ref := range b.forgeRefs[tid] {
				link := ""
				if ref.Host != "" {
					link = "https://" + ref.Host + "/"
				}
				for key, repo := range last.repos {
					if !changeForgeKey(key, ref.Repo, link, last.repos) {
						continue
					}
					provider, host := string(contract.PublishingProviderGithub), "github.com"
					if path, gitlab := strings.CutPrefix(key, "gitlab:"); gitlab {
						provider = string(contract.PublishingProviderGitlab)
						host, _, _ = strings.Cut(path, "/")
					}
					for number, revision := range repo.ci.Changes {
						if ref.Branch != "" && revision.Branch == ref.Branch {
							addHistoryKey(project, provider, host, ref.Repo, number)
						}
					}
				}
			}
		}
		if len(historyKeys) > 0 {
			histRows, err := q.db().RetainedPublishingDisplayHistory(q.ctx(), jsonBytes(historyKeys))
			if err != nil {
				return nil, err
			}
			for _, r := range histRows {
				if idx := int(r.Candidate) - 1; idx >= 0 && idx < len(historyLookup) {
					lk := historyLookup[idx]
					b.pubHistory[lk] = append(b.pubHistory[lk], r)
				}
			}
		}
	}

	extRows, err := q.db().WaitingTaskStallExternalDecisions(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range extRows {
		if tid := deref(r.TaskID); tid != "" {
			b.stallExternalDecisions[tid] = append(b.stallExternalDecisions[tid], r)
		}
	}

	recovRows, err := q.db().WaitingTaskRecoveries(q.ctx(), eligibleIDs)
	if err != nil {
		return nil, err
	}
	for _, r := range recovRows {
		b.taskRecoveries[r.TaskID] = db.TaskRecovery(r)
	}

	targets := make([]string, len(eligibleIDs))
	for i, id := range eligibleIDs {
		targets[i] = "task:" + id
	}
	rejRows, err := q.db().WaitingTaskDeliveryRejections(q.ctx(), db.WaitingTaskDeliveryRejectionsParams{
		TaskIds: eligibleIDs, Targets: targets,
	})
	if err != nil {
		return nil, err
	}
	for _, r := range rejRows {
		b.deliveryRejections[r.TaskID] = append(b.deliveryRejections[r.TaskID], db.TaskDeliveryRejectionsRow{
			ExecutionID: r.ExecutionID, Data: r.Data, AnsweredAt: r.AnsweredAt,
		})
	}

	var execIDs, sessIDs []string
	type replyPair struct {
		TaskID    string `json:"task_id"`
		SessionID string `json:"session_id"`
	}
	var pairs []replyPair
	seenPair := map[[2]string]bool{}
	addPair := func(tid, sid string) {
		k := [2]string{tid, sid}
		if !seenPair[k] {
			seenPair[k] = true
			pairs = append(pairs, replyPair{TaskID: tid, SessionID: sid})
		}
	}
	var causes []string
	for _, id := range eligibleIDs {
		addPair(id, "")
		if l, ok := b.latest[id]; ok {
			if l.ID != "" && !b.executionsLoaded[l.ID] {
				b.executionsLoaded[l.ID] = true
				execIDs = append(execIDs, l.ID)
			}
			if sid := deref(l.SessionID); sid != "" {
				addPair(id, sid)
				if !b.sessionsLoaded[sid] {
					b.sessionsLoaded[sid] = true
					sessIDs = append(sessIDs, sid)
				}
			}
		}
		if e, ok := b.earlier[id]; ok && e.ID != "" && !b.executionsLoaded[e.ID] {
			b.executionsLoaded[e.ID] = true
			execIDs = append(execIDs, e.ID)
		}
		for _, kind := range []string{"reply", "wake_failed", recoveryContinuationBlocked} {
			cause := taskRecoveryCause(id, kind)
			if !b.openProblemCausesLoaded[cause] {
				b.openProblemCausesLoaded[cause] = true
				causes = append(causes, cause)
			}
		}
	}

	if len(execIDs) > 0 {
		execRows, err := q.db().ExecutionsByID(q.ctx(), execIDs)
		if err != nil {
			return nil, err
		}
		for _, r := range execRows {
			b.executions[r.ID] = r
		}
	}

	if len(sessIDs) > 0 {
		sessRows, err := q.db().WaitingSessionsByIDs(q.ctx(), sessIDs)
		if err != nil {
			return nil, err
		}
		for _, r := range sessRows {
			b.sessions[r.ID] = r
		}

		activeRows, err := q.db().WaitingExecutionActiveOfSessions(q.ctx(), sessIDs)
		if err != nil {
			return nil, err
		}
		for _, r := range activeRows {
			if sid := deref(r.SessionID); sid != "" {
				b.activeExecBySession[sid] = r
			}
		}

		qmRows, err := q.db().WaitingQueuedActiveMessagesBySessions(q.ctx(), sessIDs)
		if err != nil {
			return nil, err
		}
		for _, r := range qmRows {
			b.queuedMessagesBySession[r.SessionID] = append(b.queuedMessagesBySession[r.SessionID], r)
		}
	}

	if len(pairs) > 0 {
		flagRows, err := q.db().WaitingTaskReplyFlags(q.ctx(), jsonBytes(pairs))
		if err != nil {
			return nil, err
		}
		for _, r := range flagRows {
			b.replyFlags[[2]string{r.TaskID, r.SessionID}] = r
		}
	}

	if len(causes) > 0 {
		openCauses, err := q.db().WaitingProblemsOpenByCauses(q.ctx(), causes)
		if err != nil {
			return nil, err
		}
		for _, c := range openCauses {
			b.openProblemCauses[c] = true
		}
	}

	return b, nil
}

func (b *waitingRecoveryBatch) task(id string) (db.Task, bool, bool) {
	if b == nil || !b.tasksLoaded[id] {
		return db.Task{}, false, false
	}
	t, ok := b.tasks[id]
	return t, ok, true
}

func (b *waitingRecoveryBatch) latestExec(taskID string) (db.TaskAcceptanceExecutionRow, error, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return db.TaskAcceptanceExecutionRow{}, nil, false
	}
	r, ok := b.latest[taskID]
	if !ok {
		return r, pgx.ErrNoRows, true
	}
	return r, nil, true
}

func (b *waitingRecoveryBatch) earlierExec(taskID string) (db.TaskAcceptanceExecutionRow, error, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return db.TaskAcceptanceExecutionRow{}, nil, false
	}
	r, ok := b.earlier[taskID]
	if !ok {
		return r, pgx.ErrNoRows, true
	}
	return r, nil, true
}

func (b *waitingRecoveryBatch) proof(taskID string) (db.TaskDeliveryResult, error, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return db.TaskDeliveryResult{}, nil, false
	}
	r, ok := b.proofs[taskID]
	if !ok {
		return r, pgx.ErrNoRows, true
	}
	return r, nil, true
}

func (b *waitingRecoveryBatch) taskReceipts(taskID, projectID string) ([]db.TaskPublishingStatusReceiptsRow, bool) {
	if b == nil || !b.receiptTasks[taskID] {
		return nil, false
	}
	return b.receipts[[2]string{taskID, projectID}], true
}

func (b *waitingRecoveryBatch) taskForgeRefs(taskID string) ([]db.TaskDeliveryForgeRefsRow, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return nil, false
	}
	return b.forgeRefs[taskID], true
}

func (b *waitingRecoveryBatch) taskPubHistory(history []retainedPublishingHistoryKey) ([]db.RetainedPublishingDisplayHistoryRow, bool) {
	if b == nil {
		return nil, false
	}
	var out []db.RetainedPublishingDisplayHistoryRow
	for i, k := range history {
		lk := waitingPubHistoryKey{project: k.ProjectID, provider: k.Provider, host: k.Host, repo: k.Repo, number: k.Number}
		if !b.pubHistoryLoaded[lk] {
			return nil, false
		}
		for _, r := range b.pubHistory[lk] {
			r.Candidate = int32(i + 1)
			out = append(out, r)
		}
	}
	return out, true
}

func (b *waitingRecoveryBatch) taskOriginals(taskID string) ([]db.TaskOriginalArtifactsRow, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return nil, false
	}
	return b.originals[taskID], true
}

func (b *waitingRecoveryBatch) unscoped(taskID string) (db.WaitingTaskUnscopedFlagsRow, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return db.WaitingTaskUnscopedFlagsRow{}, false
	}
	return b.unscopedFlags[taskID], true
}

func (b *waitingRecoveryBatch) liveness(taskID string, offering bool) (bool, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return false, false
	}
	r := b.livenessWakes[taskID]
	if offering {
		return r.LivenessWakePendingOffering, true
	}
	return r.LivenessWakePending, true
}

func (b *waitingRecoveryBatch) taskRecoveryProbs(taskID string) ([]db.WaitingTaskRecoveryProblemsRow, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return nil, false
	}
	return b.recoveryProblems[taskID], true
}

func (b *waitingRecoveryBatch) taskOpenAcceptances(taskID string) ([]db.TaskOpenAcceptancesRow, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return nil, false
	}
	return b.openAcceptances[taskID], true
}

func (b *waitingRecoveryBatch) taskBotAcceptance(taskID string) (db.TaskBotAcceptanceRow, error, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return db.TaskBotAcceptanceRow{}, nil, false
	}
	r, ok := b.botAcceptances[taskID]
	if !ok {
		return r, pgx.ErrNoRows, true
	}
	return r, nil, true
}

func (b *waitingRecoveryBatch) taskLatestPublishedPR(taskID string) (db.TaskLatestPublishedPRRow, error, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return db.TaskLatestPublishedPRRow{}, nil, false
	}
	r, ok := b.latestPublishedPR[taskID]
	if !ok {
		return r, pgx.ErrNoRows, true
	}
	return r, nil, true
}

func (b *waitingRecoveryBatch) taskReviewChangeState(k waitingReviewChangeKey) (db.TaskReviewChangeStateRow, error, bool) {
	if b == nil || !b.reviewChangeKeys[k] {
		return db.TaskReviewChangeStateRow{}, nil, false
	}
	r, ok := b.reviewChangeStates[k]
	if !ok {
		return r, pgx.ErrNoRows, true
	}
	return r, nil, true
}

func (b *waitingRecoveryBatch) taskStallExternalDecisions(taskID, projectID string) ([]db.Question, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return nil, false
	}
	all := b.stallExternalDecisions[taskID]
	if len(all) == 0 {
		return nil, true
	}
	out := make([]db.Question, 0, len(all))
	for _, r := range all {
		if deref(r.ProjectID) == projectID {
			out = append(out, r)
		}
	}
	return out, true
}

func (b *waitingRecoveryBatch) execution(id string) (db.Execution, bool, bool) {
	if b == nil || !b.executionsLoaded[id] {
		return db.Execution{}, false, false
	}
	r, ok := b.executions[id]
	return r, ok, true
}

func (b *waitingRecoveryBatch) session(id string) (db.Session, bool, bool) {
	if b == nil || !b.sessionsLoaded[id] {
		return db.Session{}, false, false
	}
	r, ok := b.sessions[id]
	return r, ok, true
}

func (b *waitingRecoveryBatch) activeExec(sid string) (db.Execution, error, bool) {
	if b == nil || !b.sessionsLoaded[sid] {
		return db.Execution{}, nil, false
	}
	r, ok := b.activeExecBySession[sid]
	if !ok {
		return r, pgx.ErrNoRows, true
	}
	return r, nil, true
}

func (b *waitingRecoveryBatch) queuedMsgs(sid, state string) ([]db.QueuedMessage, bool) {
	if b == nil || !b.sessionsLoaded[sid] {
		return nil, false
	}
	var out []db.QueuedMessage
	for _, r := range b.queuedMessagesBySession[sid] {
		if deref(r.State) == state {
			out = append(out, r)
		}
	}
	return out, true
}

func (b *waitingRecoveryBatch) wakePendingReply(taskID string, sessionID *string) (bool, bool) {
	if b == nil {
		return false, false
	}
	r, ok := b.replyFlags[[2]string{taskID, deref(sessionID)}]
	return r.WakePendingReply, ok
}

func (b *waitingRecoveryBatch) replyRecoveryBlocked(taskID string, sessionID *string) (bool, bool) {
	if b == nil {
		return false, false
	}
	r, ok := b.replyFlags[[2]string{taskID, deref(sessionID)}]
	return r.ReplyRecoveryBlocked, ok
}

func (b *waitingRecoveryBatch) problemIsOpen(cause string) (bool, bool) {
	if b == nil || !b.openProblemCausesLoaded[cause] {
		return false, false
	}
	return b.openProblemCauses[cause], true
}

func (b *waitingRecoveryBatch) taskRecovery(taskID string) (db.TaskRecovery, error, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return db.TaskRecovery{}, nil, false
	}
	r, ok := b.taskRecoveries[taskID]
	if !ok {
		return r, pgx.ErrNoRows, true
	}
	return r, nil, true
}

func (b *waitingRecoveryBatch) taskDeliveryRejections(taskID string) ([]db.TaskDeliveryRejectionsRow, bool) {
	if b == nil || !b.eligibleTasks[taskID] {
		return nil, false
	}
	return slices.Clone(b.deliveryRejections[taskID]), true
}

func taskDeliveryProof(q *Request, taskID string) (db.TaskDeliveryResult, error) {
	if row, err, ok := q.waitingBatch.proof(taskID); ok {
		return row, err
	}
	return q.db().TaskDeliveryProof(q.ctx(), taskID)
}

func taskDeliveryForgeRefs(q *Request, taskID string) ([]db.TaskDeliveryForgeRefsRow, error) {
	if rows, ok := q.waitingBatch.taskForgeRefs(taskID); ok {
		return rows, nil
	}
	return q.db().TaskDeliveryForgeRefs(q.ctx(), []string{taskID})
}
