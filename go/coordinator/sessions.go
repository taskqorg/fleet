// Sessions (docs/designs/fleet-operator-app.md §6): create, profile, read with its queue, questions, handoffs and
// delegations, archive, message submit, the Conversations list and list membership.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

// sessionListDBRow: a sessions_list and list_membership row (sqlSessionListCols) with its group and sort keys.
type sessionListDBRow struct {
	ID            string   `db:"id"`
	Code          *string  `db:"code"`
	Title         *string  `db:"title"`
	FirstMessage  *string  `db:"first_message"`
	State         string   `db:"state"`
	Harness       *string  `db:"harness"`
	AgentHarness  *string  `db:"agent_harness"`
	ProfileID     *string  `db:"profile_id"`
	ProjectID     *string  `db:"project_id"`
	BotID         *string  `db:"bot_id"`
	Origin        string   `db:"origin"`
	Subject       *string  `db:"subject"`
	Listed        bool     `db:"listed"`
	CreatedAt     *float64 `db:"created_ms"`
	ArchivedAt    *float64 `db:"archived_ms"`
	ActivityAt    *string  `db:"activity_at"`
	Executions    int64    `db:"executions"`
	OpenQuestions int64    `db:"open_questions"`
	NowText       *string  `db:"now_text"`
	TaskTitle     *string  `db:"task_title"`
	WaitingSince  *string  `db:"waiting_since"`
	RunStartedAt  *string  `db:"run_started_at"`
	LastStartedAt *string  `db:"last_started_at"`
	FailedStarts  int64    `db:"failed_starts"`
	G             string   `db:"g"`
	Sk            float64  `db:"sk"`
}

func (x sessionListDBRow) row() contract.SessionRow {
	// The stored title (session_rename, or the generated one: session_titles.go); until it exists, the first message with
	// its links named, never raw (plainTitle).
	var title *string
	if t := []rune(firstString(plainTitle(deref(x.Title)), plainTitle(clip(deref(x.FirstMessage), 400)))); len(t) > 0 {
		title = ptr(string(t[:min(200, len(t))]))
	}
	harness := x.Harness
	if harness == nil {
		harness = x.AgentHarness
	}
	return contract.SessionRow{Id: x.ID, Code: x.Code, Title: title, State: x.State, Harness: harness, ProfileId: x.ProfileID, ProjectId: x.ProjectID, BotId: x.BotID,
		Origin: ptr(contract.SessionOrigin(x.Origin)), Listed: &x.Listed, Subject: x.Subject,
		CreatedAt: x.CreatedAt, ActivityAt: x.ActivityAt, Now: nowLine(deref(x.NowText), deref(x.TaskTitle)), Executions: x.Executions, OpenQuestions: x.OpenQuestions, ArchivedAt: x.ArchivedAt,
		WaitingSince: x.WaitingSince, RunStartedAt: x.RunStartedAt, LastStartedAt: x.LastStartedAt, FailedStarts: &x.FailedStarts,
		SortKey: sortKey(x.G, x.Sk, x.ID)}
}

// nowLineRunes: the longest now line; a longer sentence is cut at a word and ends with an ellipsis.
const nowLineRunes = 160

var (
	nowLink    = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	nowMarker  = regexp.MustCompile(`^(>\s*|[-*+]\s+|\d+[.)]\s+)+`)
	nowHeading = regexp.MustCompile(`^#{1,6}(\s|$)`)
	nowEnd     = regexp.MustCompile(`[.!?…](\s|$)`)
)

// nowLine: what a session does now, in one line (docs/design-system/pages/home.md "Session card"): the first sentence
// of the latest agent message, else the attached task's title; nil when there is neither. The agent's own words come
// first because every session has them (bots and PMs have no task) and they move with the work; a task title is set
// once. Markdown is reduced to its text: the first line outside a code fence that is no heading, without list or quote markers,
// emphasis, code ticks or link targets.
func nowLine(markdown, taskTitle string) *string {
	if l := firstSentence(markdown); l != "" {
		return &l
	}
	if l := clipRunes(strings.Join(strings.Fields(taskTitle), " "), nowLineRunes); l != "" {
		return &l
	}
	return nil
}

func firstSentence(markdown string) string {
	fence := false
	for _, line := range strings.Split(markdown, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = !fence
			continue
		}
		if fence || t == "" || nowHeading.MatchString(t) || strings.Trim(t, "-*_=|: ") == "" { // headings, rules and table separators say no sentence
			continue
		}
		t = nowMarker.ReplaceAllString(t, "")
		t = nowLink.ReplaceAllString(t, "$1")
		t = strings.NewReplacer("**", "", "__", "", "`", "").Replace(t)
		t = strings.Join(strings.Fields(t), " ")
		if loc := nowEnd.FindStringIndex(t); loc != nil {
			t = strings.TrimSpace(t[:loc[1]])
		}
		if t != "" {
			return clipRunes(t, nowLineRunes)
		}
	}
	return ""
}

// clipRunes: s cut to at most n runes, at the last space when there is one, ending with an ellipsis.
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	cut := string(r[:n-1])
	if i := strings.LastIndex(cut, " "); i > len(cut)/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,;:") + "…"
}

// sortKey: a list row's position, [group key, sort key, id].
func sortKey(g string, sk float64, id string) []contract.SortKeyPart {
	return []contract.SortKeyPart{jsonBytes(g), jsonBytes(sk), jsonBytes(id)}
}

// sessionFilter: a sessions list's filter as sent (rowFilterOf).
func sessionFilter(raw json.RawMessage) (rowFilter, error) {
	return rowFilterOf(raw, "projectId", "excludeProjectId", "state", "search", "archived", "botId", "subject", "room", "origin", "listed", "pmProject")
}

// sessionListRows: the session rows of an assembled list statement.
func sessionListRows(q *Request, sql string, p []any, err error) ([]contract.SessionRow, error) {
	if err != nil {
		return nil, err
	}
	rs, err := typedRows[sessionListDBRow](q, sql, p)
	out := make([]contract.SessionRow, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.row())
	}
	return out, err
}

// sessionFailureFacts reads the stored failing run of each failed row in the page.
func sessionFailureFacts(q *Request, rows []contract.SessionRow) error {
	var failed []string
	for _, row := range rows {
		if row.State == "failed" {
			failed = append(failed, row.Id)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	failures, err := q.db().HomeFailedSessions(q.ctx(), failed)
	if err != nil {
		return err
	}
	text := make(map[string]string, len(failures))
	for _, failure := range failures {
		if cause := contract.PlainCause(failure.Problem, ""); cause != nil {
			text[failure.SessionID] = cause.Text
		}
	}
	for i := range rows {
		rows[i].FailureText = nonEmptyPtr(text[rows[i].Id])
	}
	return nil
}

// sessionSummary: counts per state (without the state filter, for the quick filter) and the groups of the filtered list,
// in one pass over the sessions: rows match the filter without states, and the groups count those that also match the states.
func sessionSummary(q *Request, f rowFilter, o sessionOrder) (map[string]int64, []contract.ListGroup, error) {
	sql, p, err := sqlSessionSummary(f, o)
	if err != nil {
		return nil, nil, err
	}
	type summaryRow struct {
		State string  `db:"state"`
		G     string  `db:"g"`
		Label *string `db:"label"`
		N     int64   `db:"n"`
		Ng    int64   `db:"ng"`
	}
	rs, err := typedRows[summaryRow](q, sql, p)
	if err != nil {
		return nil, nil, err
	}
	counts, groups := zeroCounts(sessionStates), []contract.ListGroup{}
	for _, r := range rs {
		counts[r.State] += r.N
		if o.name == "none" || r.Ng == 0 {
			continue
		}
		// Rows come ordered by group key, so a group's rows (one per state) are adjacent.
		if n := len(groups); n > 0 && groups[n-1].Key == r.G {
			groups[n-1].Count += r.Ng
			if groups[n-1].Label == nil {
				groups[n-1].Label = r.Label
			}
			continue
		}
		groups = append(groups, contract.ListGroup{Key: r.G, Label: r.Label, Count: r.Ng})
	}
	return counts, groups, nil
}

// listAfter: a page request's after, the sort key of the last row it has: [group key, sort key, id].
func listAfter(after []json.RawMessage) ([]any, error) {
	if after == nil {
		return nil, nil
	}
	var a []any
	if json.Unmarshal(jsonBytes(after), &a) != nil || len(a) != 3 {
		return nil, fail(400, "Invalid after")
	}
	return a, nil
}

func sessionsPage(q *Request, r *contract.SessionsListRequest) (contract.SessionsListReply, error) {
	// Read as sent: a null projectId item means sessions outside projects, which the typed list cannot hold.
	var raw struct {
		Filter json.RawMessage `json:"filter"`
	}
	json.Unmarshal(q.body, &raw)
	return sessionsPageOf(q, r, raw.Filter)
}

// sessionsPageOf: sessions_list with the filter's text given (a view composing it passes its own).
func sessionsPageOf(q *Request, r *contract.SessionsListRequest, filter json.RawMessage) (contract.SessionsListReply, error) {
	var out contract.SessionsListReply
	f, err := sessionFilter(filter)
	if err != nil {
		return out, err
	}
	o, err := sessionOrderOf(r.Group, r.Sort)
	if err != nil {
		return out, err
	}
	f.FoldQuiet = o.name == "attention" && len(f.BotIDs) == 1
	limit := 100
	if r.Limit != nil {
		limit = pageLimit(float64(*r.Limit), 100)
	}
	after, err := listAfter(r.After)
	if err != nil {
		return out, err
	}
	sql, p, err := sqlSessionPage(f, o, after, limit+1)
	rs, err := sessionListRows(q, sql, p, err)
	if err != nil {
		return out, err
	}
	if out.Counts, out.Groups, err = sessionSummary(q, f, o); err != nil {
		return out, err
	}
	out.Sessions = rs[:min(limit, len(rs))]
	if err = sessionFailureFacts(q, out.Sessions); err != nil {
		return out, err
	}
	if len(rs) > limit {
		out.NextAfter = jsonBytes(out.Sessions[len(out.Sessions)-1].SortKey)
	}
	out.Total = total(out.Counts)
	if after == nil { // the first page carries the Started by and Steps counts
		if out.Origins, out.HiddenCount, err = sessionOriginCounts(q, f); err != nil {
			return out, err
		}
	}
	return out, nil
}

// sessionOriginCounts: the conversations of the filter by origin (the origin filter left out) and the hidden ones.
func sessionOriginCounts(q *Request, f rowFilter) (map[string]int64, *int64, error) {
	sql, p, err := sqlSessionOrigins(f)
	if err != nil {
		return nil, nil, err
	}
	type row struct {
		Origin string `db:"origin"`
		N      int64  `db:"n"`
	}
	rs, err := typedRows[row](q, sql, p)
	if err != nil {
		return nil, nil, err
	}
	out, hidden := map[string]int64{}, int64(0)
	for _, r := range rs {
		if r.Origin == "" {
			hidden = r.N
		} else {
			out[r.Origin] = r.N
		}
	}
	return out, &hidden, nil
}

// related: a delegation record with the states of its parent, child and continuation runs.
func related(q *Request, d rawObject) (rawObject, error) {
	out := rawObject{}
	maps.Copy(out, d)
	for _, r := range []struct{ key, field string }{{"parentState", "parentExecutionId"}, {"childState", "childExecutionId"}, {"continuationState", "continuationExecutionId"}} {
		e, err := executionMaybe(q, d.text(r.field))
		if err != nil {
			return nil, err
		}
		out[r.key] = json.RawMessage("null")
		if e != nil {
			if e.State != "" {
				out[r.key] = jsonBytes(e.State)
			}
		} else if r.key != "continuationState" && d.has(r.field) {
			return nil, errNotFound
		}
	}
	return out, nil
}

// delegationsOf: the delegations read (SessionDelegations, ExecutionDelegations), each with the states of its runs.
func delegationsOf(q *Request, ds [][]byte, err error) ([]rawObject, error) {
	if err != nil {
		return nil, err
	}
	out := []rawObject{}
	for _, raw := range ds {
		var d rawObject
		if json.Unmarshal(raw, &d) != nil {
			continue
		}
		r, err := related(q, d)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

type sessionPayload struct {
	ReviewChoice         string                 `json:"reviewChoice,omitempty"`
	ReviewRequestHash    string                 `json:"reviewRequestHash,omitempty"`
	ReviewBriefHash      string                 `json:"reviewBriefHash,omitempty"`
	StartAliases         []string               `json:"startAliases,omitempty"`
	ReviewPending        bool                   `json:"reviewPending,omitempty"`
	DeliveryID           string                 `json:"deliveryId,omitempty"`
	AgentConfig          json.RawMessage        `json:"agentConfig,omitempty"`
	Effort               string                 `json:"effort,omitempty"`
	StartEffort          string                 `json:"startEffort,omitempty"`
	StartEffortOnce      bool                   `json:"startEffortOnce,omitempty"`
	StartRequest         string                 `json:"startRequest,omitempty"`
	Role                 string                 `json:"role,omitempty"`
	SiteTargetID         string                 `json:"siteTargetId,omitempty"`
	Preset               string                 `json:"preset,omitempty"`
	Starter              string                 `json:"starter,omitempty"`
	Account              string                 `json:"account,omitempty"`
	Access               string                 `json:"access,omitempty"`
	Branch               *bool                  `json:"branch,omitempty"`
	Setup                string                 `json:"setup,omitempty"`
	WorkingDirectory     string                 `json:"workingDirectory,omitempty"`
	WorkspaceKey         string                 `json:"workspaceKey,omitempty"`
	NativeSessionID      string                 `json:"nativeSessionId,omitempty"`
	NativeSessions       map[string]agentNative `json:"nativeSessions,omitempty"`
	ForkNativeSessionID  string                 `json:"forkNativeSessionId,omitempty"`
	ForkOf               *agentForkOf           `json:"forkOf,omitempty"`
	PendingHandoffID     string                 `json:"pendingHandoffId,omitempty"`
	PendingTransition    *agentTransitionArgs   `json:"pendingTransition,omitempty"`
	TransitionCleanup    json.RawMessage        `json:"transitionCleanup,omitempty"`
	Focus                *agentFocus            `json:"focus,omitempty"`
	ReadinessOfSessionID string                 `json:"readinessOfSessionId,omitempty"`
	ReviewTaskID         string                 `json:"reviewTaskId,omitempty"`
	ReviewHead           string                 `json:"reviewHead,omitempty"`
	ReviewRecovery       *reviewRecoveryBinding `json:"reviewRecovery,omitempty"`
	StartBaseBranch      string                 `json:"startBaseBranch,omitempty"`
	StartRepo            string                 `json:"startRepo,omitempty"`

	ModelBinding *modelClassBinding `json:"modelBinding,omitempty"`
	RoleProfile  string             `json:"roleProfile,omitempty"`
}

func sessionOf(r db.Session) (agentSession, error) {
	var s agentSession
	if len(r.Payload) > 0 {
		if err := restDecode(r.Payload, &s, &s.rest); err != nil {
			return s, err
		}
	}
	s.ID = r.ID
	s.ProjectID = deref(r.ProjectID)
	s.TaskID = deref(r.TaskID)
	s.HostID = deref(r.HostID)
	s.Actor = deref(r.Actor)
	s.DirectedBy = deref(r.DirectedBy)
	s.DirectorAccessRevokedAt = r.DirectorAccessRevokedAt
	s.ParentExecutionID = deref(r.ParentExecutionID)
	s.CreatedByExecutionID = deref(r.CreatedByExecutionID)
	s.CreatedBySessionID = deref(r.CreatedBySessionID)
	s.SourceSessionID = deref(r.SourceSessionID)
	s.PipelineRunID = deref(r.PipelineRunID)
	s.BotID = deref(r.BotID)
	s.CreatedAt = int64Ms(r.CreatedAt)
	s.ArchivedAt = int64MsPtr(r.ArchivedAt)
	return s, nil
}

func sessionByID(q *Request, id string) (agentSession, error) {
	if id == "" {
		return agentSession{}, errNotFound
	}
	r, err := q.db().SessionByID(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return agentSession{}, errNotFound
	}
	if err != nil {
		return agentSession{}, err
	}
	return sessionOf(r)
}

func sessionLocked(q *Request, id string) (agentSession, error) {
	if id == "" {
		return agentSession{}, errNotFound
	}
	r, err := q.db().SessionByIDLocked(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return agentSession{}, errNotFound
	}
	if err != nil {
		return agentSession{}, err
	}
	return sessionOf(r)
}

func sessionMaybe(q *Request, id string) (*agentSession, error) {
	s, err := sessionByID(q, id)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func sessionsByStartRequest(q *Request, key string) ([]agentSession, error) {
	rs, err := q.db().SessionsByStartRequest(q.ctx(), key)
	if err != nil {
		return nil, err
	}
	out := make([]agentSession, 0, len(rs))
	for _, r := range rs {
		s, err := sessionOf(r)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func sessionRecordOf(r db.Session) (rawObject, error) {
	out, err := recordRaw(r.Payload)
	if err != nil {
		return nil, err
	}
	out["id"] = jsonBytes(r.ID)
	for k, v := range map[string]*string{
		"projectId":            r.ProjectID,
		"taskId":               r.TaskID,
		"hostId":               r.HostID,
		"actor":                r.Actor,
		"directedBy":           r.DirectedBy,
		"parentExecutionId":    r.ParentExecutionID,
		"createdByExecutionId": r.CreatedByExecutionID,
		"createdBySessionId":   r.CreatedBySessionID,
		"sourceSessionId":      r.SourceSessionID,
		"pipelineRunId":        r.PipelineRunID,
		"botId":                r.BotID,
		"title":                r.Title,
		"titleBy":              r.TitleBy,
		"titleCall":            r.TitleCall,
		"titleUnknownCall":     r.TitleUnknownCall,
	} {
		if v != nil {
			out[k] = jsonBytes(*v)
		}
	}
	for k, v := range map[string]*time.Time{
		"directorAccessRevokedAt": r.DirectorAccessRevokedAt,
		"createdAt":               r.CreatedAt,
		"archivedAt":              r.ArchivedAt,
		"titleAttemptAt":          r.TitleAttemptAt,
	} {
		if v != nil {
			out[k] = jsonBytes(int64Ms(v))
		}
	}
	if r.TitleAttempts != 0 {
		out["titleAttempts"] = jsonBytes(r.TitleAttempts)
	}
	return out, nil
}

func sessionRecordByID(q *Request, id string) (rawObject, error) {
	if id == "" {
		return nil, errNotFound
	}
	r, err := q.db().SessionByID(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	return sessionRecordOf(r)
}

func sessionPutRow(q *Request, row db.Session, payload []byte) error {
	if row.ID == "" {
		return fmt.Errorf("session record without an id")
	}
	return q.db().SessionPut(q.ctx(), db.SessionPutParams{
		ID:                      row.ID,
		ProjectID:               row.ProjectID,
		TaskID:                  row.TaskID,
		HostID:                  row.HostID,
		Actor:                   row.Actor,
		DirectedBy:              row.DirectedBy,
		DirectorAccessRevokedAt: row.DirectorAccessRevokedAt,
		ParentExecutionID:       row.ParentExecutionID,
		CreatedByExecutionID:    row.CreatedByExecutionID,
		CreatedBySessionID:      row.CreatedBySessionID,
		SourceSessionID:         row.SourceSessionID,
		PipelineRunID:           row.PipelineRunID,
		BotID:                   row.BotID,
		CreatedAt:               row.CreatedAt,
		ArchivedAt:              row.ArchivedAt,
		Title:                   row.Title,
		TitleBy:                 row.TitleBy,
		TitleCall:               row.TitleCall,
		TitleAttemptAt:          row.TitleAttemptAt,
		TitleAttempts:           row.TitleAttempts,
		TitleUnknownCall:        row.TitleUnknownCall,
		Payload:                 payload,
	})
}

func sessionPut(q *Request, s *agentSession) error {
	p := sessionPayload{
		ReviewChoice:         s.ReviewChoice,
		ReviewRequestHash:    s.ReviewRequestHash,
		ReviewBriefHash:      s.ReviewBriefHash,
		StartAliases:         s.StartAliases,
		ReviewPending:        s.ReviewPending,
		DeliveryID:           s.DeliveryID,
		AgentConfig:          s.AgentConfig,
		ModelBinding:         s.ModelBinding,
		StartRequest:         s.StartRequest,
		Effort:               s.Effort,
		StartEffort:          s.StartEffort,
		StartEffortOnce:      s.StartEffortOnce,
		Role:                 s.Role,
		SiteTargetID:         s.SiteTargetID,
		Preset:               s.Preset,
		Starter:              s.Starter,
		Account:              s.Account,
		Access:               s.Access,
		Branch:               s.Branch,
		Setup:                s.Setup,
		WorkingDirectory:     s.WorkingDirectory,
		WorkspaceKey:         s.WorkspaceKey,
		NativeSessionID:      s.NativeSessionID,
		NativeSessions:       s.NativeSessions,
		ForkNativeSessionID:  s.ForkNativeSessionID,
		ForkOf:               s.ForkOf,
		PendingHandoffID:     s.PendingHandoffID,
		PendingTransition:    s.PendingTransition,
		TransitionCleanup:    s.TransitionCleanup,
		Focus:                s.Focus,
		ReadinessOfSessionID: s.ReadinessOfSessionID,
		ReviewHead:           s.ReviewHead,
		ReviewTaskID:         s.ReviewTaskID,
		ReviewRecovery:       s.ReviewRecovery,
		StartBaseBranch:      s.StartBaseBranch,
		StartRepo:            s.StartRepo,
		RoleProfile:          s.RoleProfile,
	}
	payload, err := restEncode(p, s.rest)
	if err != nil {
		return err
	}
	return sessionPutRow(q, db.Session{
		ID:                      s.ID,
		ProjectID:               strPtr(s.ProjectID),
		TaskID:                  strPtr(s.TaskID),
		HostID:                  strPtr(s.HostID),
		Actor:                   strPtr(s.Actor),
		DirectedBy:              strPtr(s.DirectedBy),
		DirectorAccessRevokedAt: s.DirectorAccessRevokedAt,
		ParentExecutionID:       strPtr(s.ParentExecutionID),
		CreatedByExecutionID:    strPtr(s.CreatedByExecutionID),
		CreatedBySessionID:      strPtr(s.CreatedBySessionID),
		SourceSessionID:         strPtr(s.SourceSessionID),
		PipelineRunID:           strPtr(s.PipelineRunID),
		BotID:                   strPtr(s.BotID),
		CreatedAt:               intMsPtr(s.CreatedAt),
		ArchivedAt:              optMsPtr(s.ArchivedAt),
	}, payload)
}

type messagePayload struct {
	TurnEffort        string          `json:"turnEffort,omitempty"`
	TurnProfileID     string          `json:"turnProfileId,omitempty"`
	TriggerID         string          `json:"triggerId,omitempty"`
	Attachments       json.RawMessage `json:"attachments,omitempty"`
	AttachmentRequest []string        `json:"attachmentRequest,omitempty"`
	Automatic         *bool           `json:"automatic,omitempty"`

	BotWake *botWakeProvenance `json:"botWake,omitempty"`
}

func messageOf(r db.Message) (agentMessage, error) {
	var m agentMessage
	if len(r.Payload) > 0 {
		if err := restDecode(r.Payload, &m, &m.rest); err != nil {
			return m, err
		}
	}
	m.ID = r.ID
	m.SessionID = r.SessionID
	m.ExecutionID = deref(r.ExecutionID)
	m.ProjectID = deref(r.ProjectID)
	m.RequestID = deref(r.RequestID)
	m.Text = deref(r.Text)
	m.SentBy = deref(r.SentBy)
	m.Source = deref(r.Source)
	return m, nil
}

func messagesBySession(q *Request, sid string, reqID *string) ([]agentMessage, error) {
	rs, err := q.db().Messages(q.ctx(), db.MessagesParams{SessionID: sid, RequestID: reqID})
	if err != nil {
		return nil, err
	}
	out := make([]agentMessage, 0, len(rs))
	for _, r := range rs {
		m, err := messageOf(r)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func messageRecordsOf(q *Request, sid string) ([]rawObject, error) {
	rs, err := q.db().Messages(q.ctx(), db.MessagesParams{SessionID: sid})
	if err != nil {
		return nil, err
	}
	out := make([]rawObject, 0, len(rs))
	for _, r := range rs {
		m, err := recordRaw(r.Payload)
		if err != nil {
			return nil, err
		}
		m["id"], m["sessionId"] = jsonBytes(r.ID), jsonBytes(r.SessionID)
		for k, v := range map[string]*string{
			"executionId": r.ExecutionID,
			"projectId":   r.ProjectID,
			"requestId":   r.RequestID,
			"text":        r.Text,
			"sentBy":      r.SentBy,
			"source":      r.Source,
		} {
			if v != nil {
				m[k] = jsonBytes(*v)
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func messagePut(q *Request, m *agentMessage) error {
	if m.ID == "" {
		return fmt.Errorf("message record without an id")
	}
	payload, err := restEncode(messagePayload{
		TurnEffort: m.TurnEffort, TurnProfileID: m.TurnProfileID,
		TriggerID: m.TriggerID, BotWake: m.BotWake, Attachments: m.Attachments, AttachmentRequest: m.AttachmentRequest,
		Automatic: m.Automatic,
	}, m.rest)
	if err != nil {
		return err
	}
	return q.db().MessagePut(q.ctx(), db.MessagePutParams{
		ID:          m.ID,
		SessionID:   m.SessionID,
		ExecutionID: strPtr(m.ExecutionID),
		ProjectID:   strPtr(m.ProjectID),
		RequestID:   strPtr(m.RequestID),
		Text:        &m.Text,
		SentBy:      strPtr(m.SentBy),
		Source:      strPtr(m.Source),
		Payload:     payload,
	})
}

func sessionGet(q *Request, sid string) (rawObject, error) {
	s, err := sessionRecordByID(q, sid)
	if err != nil {
		return nil, err
	}
	if q.person != nil && !fullAccess(q.person) {
		if raw, ok := s["nativeSessions"]; ok {
			s["nativeSessions"] = filterNativeSessionsByAccess(q, raw)
		}
		if raw, ok := s["workspaceSnapshots"]; ok {
			var ws map[string]json.RawMessage
			if json.Unmarshal(raw, &ws) == nil && len(ws) > 0 {
				filtered := map[string]json.RawMessage{}
				for k, v := range ws {
					parts := strings.SplitN(k, ":", 3)
					if len(parts) >= 2 && parts[1] != "" && !mayAccessProjectID(q.person, parts[1]) {
						continue
					}
					filtered[k] = v
				}
				s["workspaceSnapshots"] = jsonBytes(filtered)
			}
		}
	}
	v, err := sessionView(q, sid)
	if err != nil {
		return nil, err
	}
	add, err := asT[rawObject](v)
	if err != nil {
		return nil, err
	}
	maps.Copy(s, add)
	s["sessionId"] = jsonBytes(sid)
	status, err := q.db().SessionCodeAndState(q.ctx(), sid)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	s["code"] = jsonBytes(status.Code)
	s["state"] = jsonBytes(status.State)
	ds, err := q.db().SessionDelegations(q.ctx(), sid)
	delegations, err := delegationsOf(q, ds, err)
	if err != nil {
		return nil, err
	}
	s["delegations"] = jsonBytes(delegations)
	messages, err := messageRecordsOf(q, sid)
	if err != nil {
		return nil, err
	}
	s["messages"] = jsonBytes(messages)
	executions, err := executionsRawBySession(q, sid)
	if err != nil {
		return nil, err
	}
	if scopeOf(q.person) != nil {
		for _, e := range executions {
			if detail := rawText(e["waitDetail"]); detail != "" {
				short, err := viewerRunWait(q, rawText(e["id"]), detail)
				if err != nil {
					return nil, err
				}
				e["waitDetail"] = jsonBytes(short)
			}
			// Dispatch's own notes repeat the detail and each host's refusal.
			for _, k := range []string{"dispatchHostRefusals", "dispatchPlacementWait", "dispatchQuotaWait"} {
				delete(e, k)
			}
		}
	}
	s["executions"] = jsonBytes(executions)
	res, err := sessionResourceRollup(q, sid)
	if err != nil {
		return nil, err
	}
	s["cost"], s["resources"] = jsonBytes(res.Total.Cost), jsonBytes(res)
	return s, nil
}

func sessionProfile(q *Request, r *contract.SessionProfileRequest) (contract.SessionProfileReply, error) {
	var none contract.SessionProfileReply
	sid := r.SessionId
	s, err := sessionByID(q, sid)
	if err != nil {
		return none, err
	}
	if err := sessionRunSettingsAccess(q, s); err != nil {
		return none, err
	}
	pid := r.ProfileId
	if a, err := agentActive(q, sid); err != nil || a != nil {
		if err == nil {
			err = fail(409, "Execution active")
		}
		return none, err
	}
	if r.Account != nil && !accountPattern.MatchString(*r.Account) {
		return none, fail(400, "Invalid named host account")
	}
	if w := r.WorkingDirectory; w != nil {
		if !strings.HasPrefix(*w, "/") || strings.Contains(*w, "..") {
			return none, fail(400, "Invalid working directory")
		}
	}
	if s.NativeSessionID != "" {
		args := agentTransitionArgs{SessionID: sid, ProfileID: pid, WorkingDirectory: r.WorkingDirectory}
		if r.Account != nil {
			args.Account = jsonBytes(*r.Account)
		}
		t, err := agentTransition(q, args)
		if err != nil {
			return none, err
		}
		return asT[contract.SessionProfileReply](t)
	}
	if w := r.WorkingDirectory; w != nil {
		s.WorkingDirectory = *w
	}
	p, err := readTrustedProfile(q, pid)
	if err != nil {
		return none, err
	}
	if bodyKeys(q)["account"] {
		s.Account = deref(r.Account)
		delete(s.rest, "account")
	}
	s.AgentConfig = jsonBytes(p)
	if err := sessionPut(q, &s); err != nil {
		return none, err
	}
	profileID := p.text("id")
	return contract.SessionProfileReply{SessionId: sid, ProfileId: profileID, Account: agentOpt(s.Account)}, nil
}

// The native tool binding already validates the session grant before a run can
// reach these operations. Direct requests use the private configuration grant.
func sessionRunSettingsAccess(q *Request, s agentSession) error {
	if q.agent != "" || fullAccess(q.person) || s.DirectedBy == q.person.Email {
		return nil
	}
	return fail(403, "Changing the run configuration requires the conversation's private configuration grant")
}

// teardownPending: a session's teardown commands no host has fetched yet.
func teardownPending(q *Request, sid string) ([]agentCommand, error) {
	return commandsList(q, db.CommandsParams{SessionID: &sid, Kind: ptr("teardown"), Status: ptr("pending")})
}

// lastOnHost: the last of a session's executions that ran on a host, nil when none did.
func lastOnHost(es []agentExecution) *agentExecution {
	var last *agentExecution
	for i := range es {
		if deref(es[i].HostID) != "" {
			last = &es[i]
		}
	}
	return last
}

// sessionArchived: session_archive's answer when no execution ran on a host.
type sessionArchived struct {
	SessionID  string    `json:"sessionId"`
	ArchivedAt int64     `json:"archivedAt"`
	Teardown   *struct{} `json:"teardown"`
}

// sessionArchive: one teardown command on the last execution's host.
func sessionArchive(q *Request, sid string) (any, error) {
	if err := acquireTxLock(q, "session:"+sid); err != nil {
		return nil, err
	}
	s, err := sessionByID(q, sid)
	if err != nil {
		return nil, err
	}
	es, err := agentExecutions(q, sid)
	if err != nil {
		return nil, err
	}
	for i := range es {
		if !es[i].terminal() {
			return nil, fail(409, "Execution active")
		}
	}
	if err := markSessionArchived(q, &s); err != nil {
		return nil, err
	}
	last := lastOnHost(es)
	// A teardown still on its way is the answer; a finished one (kept, or sent on delivery) does not stop a new one.
	if old, err := teardownPending(q, sid); err != nil || len(old) > 0 {
		if err != nil {
			return nil, err
		}
		return old[0], nil
	}
	at := *s.ArchivedAt
	if last == nil {
		return sessionArchived{SessionID: sid, ArchivedAt: at}, nil
	}
	rows, err := q.db().InventorySessions(q.ctx(), []string{sid})
	if err != nil {
		return nil, err
	}
	r := rows[0]
	if r.Busy || r.Asking || r.Uploading {
		return sessionArchived{SessionID: sid, ArchivedAt: at}, nil
	}
	return teardownCommandWith(q, s, *last, teardownFlags{preserveSource: true, release: true, outputsStored: r.OutputsStored != nil && *r.OutputsStored})
}

func markSessionArchived(q *Request, s *agentSession) error {
	if s.ArchivedAt != nil {
		return nil
	}
	at := nowMs()
	s.ArchivedAt = &at
	if err := sessionPut(q, s); err != nil {
		return err
	}
	return audit(q, "session:"+s.ID, "archivedAt", nil, at, auditExtra{})
}

// sessionDeleteArchive: a deleted session is archived (object_delete, cleanup.go tombstone) and its worktree torn down
// on the host of its last execution, unless it is archived already or a teardown is on its way; torn: one was queued.
func sessionDeleteArchive(q *Request, sid string) (bool, error) {
	s, err := sessionByID(q, sid)
	if err != nil {
		return false, err
	}
	if s.ArchivedAt != nil {
		return false, nil
	}
	if pending, err := teardownPending(q, sid); err != nil || len(pending) > 0 {
		return false, err
	}
	es, err := agentExecutions(q, sid)
	if err != nil {
		return false, err
	}
	last := lastOnHost(es)
	at := nowMs()
	s.ArchivedAt = &at
	if err := sessionPut(q, &s); err != nil {
		return false, err
	}
	if last == nil {
		return false, nil
	}
	// Queued after the stop: the executor keeps a worktree with uncommitted or unpushed work (cleanup.keepWhen).
	t, err := teardownCommand(q, s, *last, false)
	_, torn := t.(agentCommand)
	return err == nil && torn, err
}

// teardownSkipped: no teardown was queued (cleanup skipped or unknown) and why.
type teardownSkipped struct {
	SessionID string `json:"sessionId"`
	Cleanup   string `json:"cleanup"`
	Reason    string `json:"reason"`
}

// teardownPayload: a teardown command's payload: the worktree to remove and how.
type teardownPayload struct {
	WorkspaceKey      json.RawMessage           `json:"workspaceKey,omitempty"`
	DeleteBranch      bool                      `json:"deleteBranch,omitempty"`
	OutputsStored     bool                      `json:"outputsStored,omitempty"`
	OutputProof       []contract.TeardownOutput `json:"outputProof,omitempty"`
	RetentionTeardown bool                      `json:"retentionTeardown"`
	ReleaseWorkspace  bool                      `json:"releaseWorkspace,omitempty"`
	Dehydrate         bool                      `json:"dehydrate,omitempty"`
	KeepBranch        bool                      `json:"keepBranch,omitempty"`
	DiscardSource     bool                      `json:"discardSource,omitempty"`
	PreserveSource    bool                      `json:"preserveSource,omitempty"`
	BotConversation   bool                      `json:"botConversation,omitempty"`
	MergedHead        string                    `json:"mergedHead,omitempty"`
	Step              bool                      `json:"step,omitempty"`
	ProjectID         string                    `json:"projectId,omitempty"`
	Project           json.RawMessage           `json:"project,omitempty"`
	WorkingDirectory  string                    `json:"workingDirectory,omitempty"`
	Branch            *bool                     `json:"branch,omitempty"`
}

// teardownCommand: the teardown of a session's worktree on the host of its last execution (an agentCommand), or why
// none was queued (teardownSkipped). deleteBranch: the work was delivered (its task accepted), so the local branch goes
// even when squash-merged (git branch -D); the executor still keeps the worktree for any cleanup.keepWhen reason
// (uncommitted, unpushed, teardown-failed).
func teardownCommand(q *Request, s agentSession, last agentExecution, deleteBranch bool) (any, error) {
	return teardownCommandWith(q, s, last, teardownFlags{deleteBranch: deleteBranch})
}

// teardownFlags: how the host treats the worktree (docs/designs/fleet-host-cleanup.md#10-worktree-lifecycle-for-every-run-kind):
// outputsStored lets worktree/output go before keepWhen; step marks a pipeline step session.
type teardownFlags struct {
	deleteBranch, outputsStored, step, preserveSource bool
	merges                                            map[string]sessionMergeEvidence
	release, keepBranch, discardSource, keepBot       bool
	priorKeep                                         db.KeptTeardownWorkspacesRow
	outputAbsent, dehydrate                           bool
	branchScan                                        *contract.InventoryBranchScan
}

// legacyTeardownWorkspace recovers the launch settings for a project run that predates dispatch snapshots.
func legacyTeardownWorkspace(q *Request, last agentExecution, payload *teardownPayload) (bool, error) {
	starts, err := commandsList(q, db.CommandsParams{ExecutionID: &last.ID, Kind: ptr("start")})
	if err != nil {
		return false, err
	}
	if len(starts) != 1 || starts[0].SessionID != last.SessionID || starts[0].HostID != deref(last.HostID) {
		return false, nil
	}
	var start struct {
		ProjectID        string          `json:"projectId"`
		Project          json.RawMessage `json:"project"`
		WorkspaceKey     *string         `json:"workspaceKey"`
		WorkingDirectory string          `json:"workingDirectory"`
		Branch           *bool           `json:"branch"`
	}
	if json.Unmarshal(starts[0].Payload, &start) != nil || start.ProjectID != last.ProjectID || !jsonIsObject(start.Project) {
		return false, nil
	}
	payload.ProjectID, payload.Project = start.ProjectID, start.Project
	if start.WorkspaceKey != nil {
		payload.WorkspaceKey = jsonBytes(*start.WorkspaceKey)
	}
	payload.WorkingDirectory, payload.Branch = start.WorkingDirectory, start.Branch
	return true, nil
}

func teardownCommandWith(q *Request, s agentSession, last agentExecution, f teardownFlags) (any, error) {
	deleteBranch := f.deleteBranch
	sid, host := s.ID, deref(last.HostID)
	inventoryHold, checksStarted := inventoryCommandHold(q), time.Now() // timing only (host_inventory_timing.go)
	// A removed host never fetches it: its worktrees went with it, and a pending command would keep purge waiting.
	live, err := knownHost(q, host)
	if (err != nil || !live || !f.release) && inventoryHold != nil {
		inventoryHold.row.hostChecks.record(time.Since(checksStarted))
	}
	if err != nil || !live {
		return teardownSkipped{SessionID: sid, Cleanup: "skipped", Reason: "host-gone"}, err
	}
	if f.release {
		ready, err := capable(q, host, string(contract.CapabilityWorkspaceReleaseV1))
		if inventoryHold != nil {
			inventoryHold.row.hostChecks.record(time.Since(checksStarted))
		}
		if err != nil || !ready {
			return teardownSkipped{SessionID: sid, Cleanup: "deferred", Reason: "host-release-capability-unavailable"}, err
		}
	}
	payload := teardownPayload{RetentionTeardown: true, BotConversation: f.keepBot || !f.release && s.BotID != "", PreserveSource: f.preserveSource,
		ReleaseWorkspace: f.release, KeepBranch: f.keepBranch, DiscardSource: f.discardSource, Dehydrate: f.dehydrate}
	missingWorkspace := teardownSkipped{SessionID: sid, Cleanup: "unknown", Reason: "cleanup_context_unknown: original workspace settings unavailable"}
	if last.Dispatch == nil && last.ProjectID != "" {
		if found, err := legacyTeardownWorkspace(q, last, &payload); err != nil || !found {
			return missingWorkspace, err
		}
	}
	d := rawObject{}
	if last.Dispatch != nil {
		json.Unmarshal(jsonBytes(last.Dispatch), &d)
	}
	if d.has("workspaceKey") {
		payload.WorkspaceKey = d["workspaceKey"]
	}
	workingDirectory := d.val("workingDirectory")
	payload.DeleteBranch, payload.Step = deleteBranch, f.step
	if p := d.text("projectId"); p != "" {
		workspace := rawObject(last.rest).object("workspaceSnapshot")
		snapshots := rawObject(s.rest).object("workspaceSnapshots")
		if workspace == nil {
			workspace = snapshots.object(host + ":" + p + ":" + d.text("workspaceKey"))
		}
		if workspace == nil {
			workspace = snapshots.object(host)
		}
		if workspace == nil || (workspace.has("projectId") && workspace.val("projectId") != any(p)) {
			return missingWorkspace, nil
		}
		payload.ProjectID, payload.Project = p, json.RawMessage("null")
		if workspace.has("project") {
			payload.Project = workspace["project"]
		}
		workingDirectory = workspace.val("workingDirectory")
	}
	if w, _ := workingDirectory.(string); w != "" {
		payload.WorkingDirectory = w
	}
	if last.Dispatch != nil {
		payload.Branch = last.Dispatch.Branch
	}
	if payload.Branch == nil && s.Branch != nil && !*s.Branch { // a session started without a branch (presets.go): its worktree was detached
		payload.Branch = s.Branch
	}
	// A refused ownership proof (for example an unreadable worktree .git link) is the same host-local fact: a retry
	// waits for a newer host scan that reads the session branch from this workspace again (P-2721).
	if f.priorKeep.Reason == "worktree-branch-mismatch" || f.priorKeep.Reason == "worktree-ownership-unknown" {
		kept := teardownSkipped{SessionID: sid, Cleanup: "kept", Reason: f.priorKeep.Reason}
		if f.branchScan == nil || f.priorKeep.At == nil || f.branchScan.StartedAt <= f.priorKeep.At.UnixMilli() {
			return kept, nil
		}
		var project contract.ProjectContext
		var workspace string
		_ = json.Unmarshal(payload.WorkspaceKey, &workspace)
		_ = json.Unmarshal(payload.Project, &project)
		ref := "refs/heads/" + contract.SessionBranch(project, contract.WorkspaceSession(sid, workspace))
		expected := contract.InventoryBranchRef{Workspace: contract.WorkspaceDirectory(workspace), Sha256: sha256hex([]byte(ref))}
		i := slices.IndexFunc(f.branchScan.Refs, func(r contract.InventoryBranchRef) bool {
			return r.Workspace == expected.Workspace && r.Sha256 == expected.Sha256
		})
		if i < 0 {
			return kept, nil
		}
		// The branch was readable when ownership was refused: only changed Git registration files are new evidence (P-4175).
		// A scan without their digest (an older executor) says nothing about them.
		digest := deref(f.branchScan.Refs[i].Evidence)
		if f.priorKeep.Reason == "worktree-ownership-unknown" && (digest == "" || digest == f.priorKeep.Evidence) {
			return kept, nil
		}
	}
	outputsStarted := time.Now()
	rows, err := q.db().SessionTeardownOutputs(q.ctx(), &sid)
	if inventoryHold != nil {
		inventoryHold.row.outputs.record(time.Since(outputsStarted))
	}
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		payload.OutputProof = append(payload.OutputProof, contract.TeardownOutput{Name: row.Name, Size: row.Size, Sha256: row.ContentHash})
	}
	payload.OutputsStored = (f.outputsStored || f.release) && len(payload.OutputProof) > 0
	if f.priorKeep.Reason == "output-unverified" && !f.outputAbsent && len(f.priorKeep.PriorOutputProof) > 0 {
		var prior, effective []contract.TeardownOutput
		if payload.OutputsStored {
			effective = payload.OutputProof
		}
		if json.Unmarshal(f.priorKeep.PriorOutputProof, &prior) == nil && slices.Equal(prior, effective) {
			return teardownSkipped{SessionID: sid, Cleanup: "kept", Reason: "output-unverified"}, nil
		}
	}
	if len(f.merges) > 0 && (payload.Branch == nil || *payload.Branch) {
		var project contract.ProjectContext
		if json.Unmarshal(payload.Project, &project) == nil {
			var workspace string
			_ = json.Unmarshal(payload.WorkspaceKey, &workspace)
			payload.MergedHead = f.merges[contract.SessionBranch(project, contract.WorkspaceSession(sid, workspace))].Head
		}
	}
	if f.priorKeep.Reason == "unpushed" && !payload.DeleteBranch && !payload.ReleaseWorkspace && payload.MergedHead == f.priorKeep.MergedHead {
		return teardownSkipped{SessionID: sid, Cleanup: "kept", Reason: "unpushed"}, nil
	}

	c := agentCommand{ID: newID(), ExecutionID: last.ID, SessionID: sid, HostID: host, ProjectID: firstString(last.ProjectID, s.ProjectID), Kind: "teardown", Payload: jsonBytes(payload), Status: "pending"}
	err = commandPut(q, &c)
	return c, err
}

// deliveredTeardown queues release for a closed task's settled conversations.
func deliveredTeardown(q *Request, taskID string) error {
	sids, err := q.db().TaskSessionIDs(q.ctx(), &taskID)
	if err != nil {
		return err
	}
	return releaseSettledSessions(q, sids)
}

func releaseBotSubjects(q *Request, kind string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	subjects := make([]string, 0, len(ids))
	for _, id := range ids {
		subjects = append(subjects, kind+":"+id)
	}
	sids, err := q.db().BotSubjectSessionIDs(q.ctx(), subjects)
	if err != nil {
		return err
	}
	return releaseSettledSessions(q, sids)
}

func releaseBotSubjectsSplit(ctx context.Context, a *App, kind string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	subjects := make([]string, 0, len(ids))
	for _, id := range ids {
		subjects = append(subjects, kind+":"+id)
	}
	var sids []string
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		sids, err = q.db().BotSubjectSessionIDs(q.ctx(), subjects)
		return err
	}); err != nil || len(sids) == 0 {
		return err
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return releaseSettledSessions(q, sids)
	})
}

func releaseSettledSessions(q *Request, sids []string) error {
	if len(sids) == 0 {
		return nil
	}
	rows, err := q.db().InventorySessions(q.ctx(), sids)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := inventoryTeardownOf(q, "", r, nil, false, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// errSessionCreateKeys: session_create takes an empty object.
var errSessionCreateKeys = fail(400, "session_create takes no identity or linkage fields")

func sessionCreate(q *Request) (contract.SessionCreateReply, error) {
	s := agentSession{ID: newID(), CreatedAt: nowMs(), DirectedBy: director(q)}
	if readOnlyCallerSession(q) != nil {
		s.Access, s.Branch = "read", ptr(false)
	}
	if err := sessionPut(q, &s); err != nil {
		return contract.SessionCreateReply{}, err
	}
	out, err := asT[contract.SessionCreateReply](s)
	out.SessionId = s.ID
	return out, err
}

// sessionArg: a required sessionId, not empty.
func sessionArg(sid string) (string, error) {
	if sid == "" {
		return "", fail(400, "Expected sessionId")
	}
	return sid, nil
}

func init() {
	route("GET /api/executions/{id}/delegations", func(q *Request) (any, error) {
		id := q.r.PathValue("id")
		if _, err := getExecution(q, id); err != nil {
			return nil, err
		}
		raw, err := q.db().ExecutionDelegations(q.ctx(), id)
		ds, err := delegationsOf(q, raw, err)
		return struct {
			Delegations []rawObject `json:"delegations"`
		}{ds}, err
	})
	op("session_create", func(q *Request, r *contract.SessionCreateRequest) (contract.SessionCreateReply, error) {
		if len(*r) > 0 {
			return contract.SessionCreateReply{}, errSessionCreateKeys
		}
		return sessionCreate(q)
	})
	op("session_get", func(q *Request, r *contract.SessionGetRequest) (contract.SessionGetReply, error) {
		sid, err := sessionArg(r.SessionId)
		if err != nil {
			return contract.SessionGetReply{}, err
		}
		return replyAs[contract.SessionGetReply](sessionGet(q, sid))
	})
	op("session_profile", func(q *Request, r *contract.SessionProfileRequest) (contract.SessionProfileReply, error) {
		sid, err := sessionArg(r.SessionId)
		if err != nil {
			return contract.SessionProfileReply{}, err
		}
		r.SessionId = sid
		return sessionProfile(q, r)
	})
	op("session_archive", func(q *Request, r *contract.SessionArchiveRequest) (contract.SessionArchiveReply, error) {
		sid, err := sessionArg(r.SessionId)
		if err != nil {
			return contract.SessionArchiveReply{}, err
		}
		return replyAs[contract.SessionArchiveReply](sessionArchive(q, sid))
	})
	op("session_unarchive", sessionUnarchive)
	op("sessions_list", func(q *Request, r *contract.SessionsListRequest) (contract.SessionsListReply, error) {
		return sessionsPage(q, r)
	})
	op("list_membership", func(q *Request, b *contract.ListMembershipRequest) (contract.ListMembershipReply, error) {
		return listMembership(q, b)
	})
	// /api/tools: the operation table as MCP tools, each call in its own transaction.
	longRoute("POST /api/tools", func(q *Request) (any, error) { return q.app.mcp(q, "fleet", operations) })
}

// membershipPhase: a child span of the list_membership request for one phase of one list ("rows": the membership
// rows with their derived facts; "summary": counts and groups), so a slow call is split without logs. Fixed names and
// counts only: no ids, filters or values. The returned func ends it with the phase's error and size.
func membershipPhase(q *Request, name, list string) func(error, int) {
	_, span := obs.Start(q.baseCtx(), "list_membership."+name, obs.KindInternal)
	span.Set("fleet.list", list)
	return func(err error, n int) {
		if err != nil { // no size was collected: unknown, never zero
			span.Set("missing.list_membership_size", "check_failed")
		} else {
			span.Set("fleet.list_membership.size", strconv.Itoa(n))
		}
		span.End(err)
	}
}

// listMembership: which of ids each named list (tasks, sessions) holds, with the list's counts and groups.
func listMembership(q *Request, b *contract.ListMembershipRequest) (contract.ListMembershipReply, error) {
	out := contract.ListMembershipReply{Lists: []contract.MembershipAnswer{}}
	if len(b.Ids) > 1000 {
		return out, fail(400, "Expected at most 1000 ids")
	}
	if len(b.Lists) < 1 || len(b.Lists) > 2 {
		return out, fail(400, "Expected one or two lists")
	}
	// Each filter read as sent: a null projectId item means rows outside projects, which the typed list cannot hold.
	var raw struct {
		Lists []struct {
			Filter json.RawMessage `json:"filter"`
		} `json:"lists"`
	}
	json.Unmarshal(q.body, &raw)
	for i, l := range b.Lists {
		var filter json.RawMessage
		if i < len(raw.Lists) {
			filter = raw.Lists[i].Filter
		}
		a := contract.MembershipAnswer{Name: l.Name, Rows: []contract.ListRow{}}
		switch l.Name {
		case "tasks":
			f, err := taskFilter(q, filter)
			if err != nil {
				return out, err
			}
			end := membershipPhase(q, "rows", l.Name)
			rs, err := taskMembership(q, f, l.Group, l.Sort, b.Ids)
			end(err, len(rs))
			if err != nil {
				return out, err
			}
			for _, r := range rs {
				a.Rows = append(a.Rows, jsonBytes(r))
			}
			end = membershipPhase(q, "summary", l.Name)
			a.Counts, a.Groups, err = taskSummary(q, f, l.Group, false)
			end(err, len(a.Groups))
			if err != nil {
				return out, err
			}
		case "sessions":
			f, err := sessionFilter(filter)
			if err != nil {
				return out, err
			}
			o, err := sessionOrderOf(l.Group, l.Sort)
			if err != nil {
				return out, err
			}
			end := membershipPhase(q, "rows", l.Name)
			sql, p, err := sqlSessionRows(f, o, b.Ids)
			rs, err := sessionListRows(q, sql, p, err)
			end(err, len(rs))
			if err != nil {
				return out, err
			}
			if err = sessionFailureFacts(q, rs); err != nil {
				return out, err
			}
			for _, r := range rs {
				a.Rows = append(a.Rows, jsonBytes(r))
			}
			end = membershipPhase(q, "summary", l.Name)
			a.Counts, a.Groups, err = sessionSummary(q, f, o)
			end(err, len(a.Groups))
			if err != nil {
				return out, err
			}
		default:
			return out, fail(400, "Unknown list")
		}
		out.Lists = append(out.Lists, a)
	}
	return out, nil
}

// sessionUnarchive: undo session_archive (owner or full access). The teardown already sent is not undone: a removed
// worktree is prepared again at the next start.
func sessionUnarchive(q *Request, r *contract.SessionUnarchiveRequest) (contract.SessionUnarchiveReply, error) {
	var none contract.SessionUnarchiveReply
	sid, reason := r.SessionId, strings.TrimSpace(r.Reason)
	if reason == "" {
		return none, fail(400, "Expected reason")
	}
	s, err := sessionByID(q, sid)
	if err != nil {
		return none, err
	}
	if s.ArchivedAt == nil {
		return none, fail(409, "Session is not archived")
	}
	at := *s.ArchivedAt
	s.ArchivedAt, s.ID = nil, sid
	if err := sessionPut(q, &s); err != nil {
		return none, err
	}
	// A teardown no host has fetched yet would remove the worktree of a live session again.
	pending, err := teardownPending(q, sid)
	if err != nil {
		return none, err
	}
	for _, x := range pending {
		x.Status = "stopped"
		if err := commandPut(q, &x); err != nil {
			return none, err
		}
	}
	if err := audit(q, "session:"+sid, "archivedAt", at, nil, auditExtra{Reason: reason}); err != nil {
		return none, err
	}
	return contract.SessionUnarchiveReply{SessionId: sid, TeardownsWithdrawn: int64(len(pending))}, nil
}
