// Approval cards for radical actions (FLT-35, docs/designs/fleet-telegram.md#approvals-approvalsgo). An agent calls approval_ask
// before an action; Fleet rates it by the project's risk rules. A radical action becomes a card: an agent question
// with Approve / Not now whose data.approval holds the exact scope. Only an approver answers it (approvalMayAnswer,
// checked in agentReplyTo for every path: the web app, Telegram, the reply tool); the answer reaches the asking session
// as any reply does, and the agent reads the state with the same requestId.
package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("approval_ask", approvalAsk)
}

// approvalRiskDefault: the permissive defaults; a project's settings.risks rates any action differently.
var approvalRiskDefault = map[string]string{
	"read": "free", "analyze": "free", "mockup": "free", "task": "free", "dev-branch": "free",
	"dev-deploy": "reversible", "test-data": "reversible",
	"live-deploy": "radical", "delete-accounts": "radical", "ban-accounts": "radical", "user-messages": "radical",
	"keys": "radical", "access": "radical", "app": "radical", "money": "radical", "data-drop": "radical", "other-radical": "radical",
}

// approvalOwnerOnly: actions only the owner approves unless settings.approvals names others.
var approvalOwnerOnly = []string{"keys", "access", "app", "money"}

const approvalYes, approvalNo = "Approve", "Not now"

// approvalScope: what the card shows and what an answer approves; a different scope is a different card.
type approvalScope struct {
	RequestID string                  `json:"requestId"`
	Action    string                  `json:"action"`
	Risk      string                  `json:"risk"`
	What      string                  `json:"what"`
	Where     string                  `json:"where"`
	Version   string                  `json:"version,omitempty"`
	Rollback  string                  `json:"rollback,omitempty"`
	Harness   contract.ProfileHarness `json:"harness,omitempty"`
	Until     *int64                  `json:"until,omitempty"`
	Stop      string                  `json:"stop,omitempty"`      // an earlier stop on the forge that the owner's merge ends
	MergeOnly string                  `json:"mergeOnly,omitempty"` // the branch of an owner's merge with no deployment on record
	AskedBy   string                  `json:"askedBy,omitempty"`   // the signature, shown only: another asker is no other scope
}

func (a approvalScope) same(b approvalScope) bool {
	return a.Action == b.Action && a.What == b.What && a.Where == b.Where && a.Version == b.Version && a.Rollback == b.Rollback && a.Stop == b.Stop && a.MergeOnly == b.MergeOnly &&
		a.Harness == b.Harness && (a.Until == b.Until || a.Until != nil && b.Until != nil && *a.Until == *b.Until)
}

// approvalSettings: settings.risks {action: free|reversible|radical} and settings.approvals {action: [emails]}.
type approvalSettings struct {
	Risks     map[string]string   `json:"risks"`
	Approvals map[string][]string `json:"approvals"`
}

func approvalSettingsOf(q *Request, projectID string) approvalSettings {
	var s approvalSettings
	if projectID != "" {
		if raw := projectSettingsOf(q, projectID); raw != nil {
			lenientDecode(jsonBytes(raw), &s)
		}
	}
	return s
}

func approvalRisk(s approvalSettings, action string) string {
	if r := s.Risks[action]; r == "free" || r == "reversible" || r == "radical" {
		return r
	}
	if r, ok := approvalRiskDefault[action]; ok {
		return r
	}
	return "radical"
}

// approvers resolves the owner and the project's configured approval grant.
// When no list is set, a project operator may approve actions outside owner administration.
func approvers(q *Request, projectID, action string) []*Person {
	s := approvalSettingsOf(q, projectID)
	named, hasNamed := s.Approvals[action]
	out := []*Person{}
	for _, p := range q.app.peopleSnapshot().list() {
		switch {
		case p.Owner:
			out = append(out, p)
		case action == serviceGrantApproval || humanOnlyApproval(action):
		case hasNamed && slices.Contains(named, p.Email):
			out = append(out, p)
		case hasNamed || slices.Contains(approvalOwnerOnly, action):
		case mayAccessProjectID(p, projectID) && !isViewer(p):
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b *Person) int {
		if a.Owner != b.Owner {
			if a.Owner {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Email, b.Email)
	})
	return out
}

func personName(p *Person) string {
	if p.Name != "" {
		return p.Name
	}
	return p.Email
}

func approverNames(ps []*Person) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, personName(p))
	}
	return out
}

// approvalText: the card: the exact scope and who it waits for.
func approvalText(a approvalScope, waiting []string) string {
	var b strings.Builder
	b.WriteString("Approval needed: " + a.What + "\nWhere: " + a.Where)
	if a.Version != "" {
		b.WriteString("\nVersion: " + a.Version)
	}
	if a.Rollback != "" {
		b.WriteString("\nRollback: " + a.Rollback)
	}
	if a.Stop != "" {
		b.WriteString("\nThis ends an earlier stop: " + a.Stop)
	}
	if a.Action == ownerMergeApproval {
		b.WriteString("\n" + a.mergeYes() + ": " + a.mergeEffect("en"))
	}
	if a.AskedBy != "" {
		b.WriteString("\nAsked by: " + a.AskedBy)
	}
	b.WriteString("\nWaiting for: " + strings.Join(waiting, ", "))
	return b.String()
}

func approvalAsk(q *Request, r *contract.ApprovalAskRequest) (contract.ApprovalAskReply, error) {
	out := contract.ApprovalAskReply{WaitingFor: []string{}}
	if string(r.Action) == botSettingsApproval {
		return out, fail(400, "Use bot_settings_save to request this approval")
	}
	if string(r.Action) == botDirectiveApproval {
		return out, fail(400, "Use bot_directive_save to request this approval")
	}
	if string(r.Action) == agentPreferenceApproval {
		return out, fail(400, "Use balance_agent_preference_set to request this approval")
	}
	if r.RequestId == "" || strings.TrimSpace(r.What) == "" || strings.TrimSpace(r.Where) == "" {
		return out, fail(400, "Expected requestId, what and where")
	}
	e, err := getExecution(q, r.ExecutionId)
	if err != nil {
		return out, err
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return out, err
	}
	project := e.ProjectID
	if project == "" {
		project = s.ProjectID
	}
	scope := approvalScope{RequestID: r.RequestId, Action: string(r.Action), What: strings.TrimSpace(r.What), Where: strings.TrimSpace(r.Where),
		Version: strings.TrimSpace(deref(r.Version)), Rollback: strings.TrimSpace(deref(r.Rollback))}
	scope.Risk = approvalRisk(approvalSettingsOf(q, project), scope.Action)
	if err := bindOwnerMerge(q, project, e.TaskID, &scope); err != nil {
		return out, err
	}
	if p := agentView[dispatchAgentProfile](e.AgentConfig); p.ID != "" && !p.FleetOperations && scope.Action != ownerMergeApproval {
		return out, fail(403, "This run may only ask for the merge of its own change: action live-deploy, version = the full SHA of its ready, reviewed head")
	}
	out.Risk = contract.ApprovalRisk(scope.Risk)
	if scope.Risk != "radical" {
		out.State = contract.ApprovalStateNotNeeded
		return out, nil
	}
	return requestApproval(q, e, project, scope)
}

func requestApproval(q *Request, e agentExecution, project string, scope approvalScope) (contract.ApprovalAskReply, error) {
	out := contract.ApprovalAskReply{Risk: contract.ApprovalRisk(scope.Risk)}
	ps := approvers(q, project, scope.Action)
	out.WaitingFor = approverNames(ps)
	prev, err := q.db().ApprovalByRequest(q.ctx(), db.ApprovalByRequestParams{SessionID: &e.SessionID, TaskID: strPtr(e.TaskID), RequestID: scope.RequestID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if err == nil {
		var old approvalScope
		_ = json.Unmarshal(prev.Approval, &old)
		// An answered merge card stands for its commit in any words; a withdrawn one may be asked again.
		merge := scope.Action == ownerMergeApproval
		if old.same(scope) && !(merge && prev.State == "withdrawn") || merge && prev.State == "answered" {
			out.QuestionId = &prev.ID
			switch {
			case prev.State == "open":
				out.State = contract.ApprovalStateOpen
			case prev.State == "answered" && (prev.Answer == approvalYes || prev.Answer == old.mergeYes()):
				out.State = contract.ApprovalStateApproved
			case prev.State == "answered":
				out.State = contract.ApprovalStateDeclined
			default:
				out.State = contract.ApprovalStateWithdrawn
			}
			if prev.State == "answered" { // an agent's answer never reads as the person's own word
				by, err := answererOf(q, prev.ID, prev.AnsweredBy)
				out.AnsweredBy, out.RightsOf = &by, rightsOf(prev.AnsweredBy)
				return out, err
			}
			return out, nil
		}
		// A changed scope withdraws the old card: an approval covers exactly what it named.
		if prev.State == "open" {
			if err := questionsWithdraw(q, []string{prev.ID}); err != nil {
				return out, err
			}
		}
	}
	asked := "execution:" + e.ID
	id, err := openApproval(q, questionAsk{ProjectID: project,
		TaskID: e.TaskID, ExecutionID: &e.ID, SessionID: &e.SessionID, AskedBy: &asked,
	}, scope, out.WaitingFor)
	if err != nil {
		return out, err
	}
	out.QuestionId, out.State = &id, contract.ApprovalStateOpen
	return out, nil
}

type approvalQuestionData struct {
	Approval  approvalScope `json:"approval"`
	HumanOnly bool          `json:"humanOnly,omitempty"`
}

func humanOnlyApproval(action string) bool {
	return action == ownerMergeApproval || action == botSettingsApproval || action == botDirectiveApproval || action == agentPreferenceApproval
}

func openApproval(q *Request, ask questionAsk, scope approvalScope, waiting []string) (string, error) {
	var err error
	if scope.AskedBy, err = actingAs(q); err != nil {
		return "", err
	}
	display := scope
	if scope.Action == agentPreferenceApproval {
		display.Version = ""
	}
	ask.Kind, ask.Text = "agent_question", approvalText(display, waiting)
	ask.Options = jsonBytes([]string{approvalYes, approvalNo})
	if scope.Action == ownerMergeApproval {
		// Only the owner answers it, so it goes to the owner even when another person directs the task.
		ask.Options, ask.AddressedTo = jsonBytes([]string{scope.mergeYes(), approvalNo}), strPtr(ownerEmail(q))
	}
	ask.Data = jsonBytes(approvalQuestionData{Approval: scope, HumanOnly: humanOnlyApproval(scope.Action)})
	return askQuestionAs(q, ask)
}

// approvalMayAnswer checks the grant or setting for the underlying approval action.
func approvalMayAnswer(q *Request, questionID string) error {
	a, err := q.db().ApprovalOf(q.ctx(), questionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var scope approvalScope
	_ = json.Unmarshal(a.Approval, &scope)
	if scope.Action == ownerMergeApproval || scope.Action == botDirectiveApproval {
		if !personRequests(q) || !answersInPerson(q) || !q.person.Owner {
			return fail(403, "Only the Fleet owner in person answers this card, not an agent, a bot or a machine login")
		}
		return nil
	}
	if scope.Action == botSettingsApproval {
		if !personRequests(q) || byAgent(q) || !q.person.Owner {
			return fail(403, "Bot settings approval requires the Fleet owner in person")
		}
		return nil
	}
	if scope.Action == agentPreferenceApproval {
		if !personRequests(q) || !answersInPerson(q) || !q.person.Owner {
			return fail(403, "Agent-type preference approval requires the Fleet owner in person")
		}
		return nil
	}
	if scope.Action == serviceGrantApproval {
		return serviceGrantApprovalAuthority(q)
	}
	ps := approvers(q, a.ProjectID, scope.Action)
	if q.person != nil && !isViewer(q.person) && (a.ProjectID == "" || mayAccessProjectID(q.person, a.ProjectID)) &&
		slices.ContainsFunc(ps, func(p *Person) bool { return p.Email == q.person.Email }) {
		return requireIndependentJudge(q, q.agent, deref(a.ExecutionID), deref(a.SessionID))
	}
	return fail(403, "This approval waits for "+strings.Join(approverNames(ps), ", "))
}

func requireIndependentJudge(q *Request, judge, originExecution, originSession string) error {
	id, run := strings.CutPrefix(judge, "execution:")
	if !run || originExecution == "" && originSession == "" {
		return nil
	}
	if id == originExecution {
		return fail(403, "The submitting conversation cannot judge its own work")
	}
	judgingRun, err := getExecution(q, id)
	if err != nil {
		return err
	}
	if originSession == "" {
		origin, err := getExecution(q, originExecution)
		if err != nil {
			return err
		}
		originSession = origin.SessionID
	}
	if originSession != "" && judgingRun.SessionID == originSession {
		return fail(403, "The submitting conversation cannot judge its own work")
	}
	return nil
}
