// Who may run a delivery check that needs Fleet telemetry or a Problem's history (docs/contracts/task-lifecycle.md, Verifier role).
package main

import (
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	deliveryCheckField = "deliveryCheck" // session payload; queries/task_lifecycle.sql reads its key
	deliveryNoVerifier = "no_verifier"
)

// deliveryReads: the Fleet reads a check run can get. A run gets only those its gap report named.
var (
	deliveryReads           = []string{"problem_get", "problem_history", "telemetry_query", "telemetry_summary", "telemetry_trace"}
	deliveryProblemReadName = regexp.MustCompile(`\bproblem_(?:get|history)\b`)
)

type deliveryCheckSession struct {
	Key    string   `json:"key"`
	Source string   `json:"source"` // the conversation that reported the gap
	Reads  []string `json:"reads"`
}

type deliveryVerifier struct {
	role, profileID string
	profile         rawObject
}

func deliveryCheckOf(rest recordRest) *deliveryCheckSession {
	var c deliveryCheckSession
	if json.Unmarshal(rest[deliveryCheckField], &c) != nil || c.Key == "" {
		return nil
	}
	return &c
}

// deliveryRoleSignature: one breaker per task and set of reads, the same on every platform.
func deliveryRoleSignature(reads []string) string {
	return sha256hex(jsonBytes([]string{"", "role:" + strings.Join(reads, " ")}))
}

// deliveryRoleReads: the reads a non-visual gap report names, nil unless every capability it names is such a read.
func deliveryRoleReads(t db.Task, summary string) []string {
	if designImpactOf(t.CompletionRequirements) != "nonvisual" || minorUITask(t) {
		return nil
	}
	var reads []string
	for _, line := range strings.Split(strings.ToLower(summary), "\n") {
		name, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || name != "missing capability" {
			continue
		}
		read := strings.TrimPrefix(strings.TrimSpace(value), "tool:")
		if !slices.Contains(deliveryReads, read) {
			return nil
		}
		reads = append(reads, read)
	}
	slices.Sort(reads)
	return slices.Compact(reads)
}

// deliveryRepairedReads: the Problem reads a gap report names in any wording, for a report written before its run could
// declare them. Only a designated, installed repair asks, so the check is not a replay of the reporting run.
func deliveryRepairedReads(t db.Task, summary string) []string {
	if designImpactOf(t.CompletionRequirements) != "nonvisual" || minorUITask(t) {
		return nil
	}
	summary = strings.ToLower(summary)
	reads := deliveryRoleReads(t, summary)
	if reads == nil {
		if strings.Contains(summary, "missing capability:") {
			return nil // a declared capability that no role read supplies
		}
		reads = deliveryProblemReadName.FindAllString(summary, -1)
		slices.Sort(reads)
		reads = slices.Compact(reads)
	}
	if slices.ContainsFunc(reads, func(read string) bool { return !deliveryProblemReadName.MatchString(read) }) {
		return nil
	}
	return reads
}

// deliveryCheckProblem keeps a check run's Problem reads inside its task's project, under the director's current grant.
func deliveryCheckProblem(q *Request, p db.Problem) error {
	if q.checkProject != "" && (deref(p.ProjectID) != q.checkProject || !mayAccessProjectID(q.person, q.checkProject)) {
		return errNotFound
	}
	return nil
}

// deliveryCheckTakeovers names what the run can read: problem_get and problem_history need a code, and it cannot list.
func deliveryCheckTakeovers(q *Request, t db.Task) (string, error) {
	s, err := liveCheckSubjectFor(q, t)
	if err != nil || s.installedAt.IsZero() {
		return "", err
	}
	targets, err := q.db().TaskDeliveryCheckTakeovers(q.ctx(), db.TaskDeliveryCheckTakeoversParams{
		ProjectID: s.projectID, Since: tsOf(&s.installedAt),
	})
	if err != nil || len(targets) == 0 {
		return "", err
	}
	for i := range targets {
		targets[i] = strings.TrimPrefix(targets[i], "problem:")
	}
	return "\nProblems of this project with a takeover acceptance recorded since the installation, latest first (at most 40): " + strings.Join(targets, ", ") + ".", nil
}

// deliveryCheckOperations: the reads as tools of this profile and director, or why the run gets none.
func deliveryCheckOperations(profile json.RawMessage, person *Person, reads []string) ([]agentOperation, string) {
	out := []agentOperation{}
	if person == nil || isViewer(person) {
		return out, "The task director has no right to run Fleet reads."
	}
	if !agentView[dispatchAgentProfile](profile).FleetOperations {
		return out, "The profile of this check has no Fleet operations."
	}
	reads = measuringReads(reads)
	for _, op := range fleetOperationsFor(person, false) {
		if slices.Contains(reads, op.Name) {
			out = append(out, op)
		}
	}
	if len(out) != len(reads) {
		return []agentOperation{}, "The task director may not call " + strings.Join(reads, ", ") + "."
	}
	return out, ""
}

func telemetryReadName(read string) bool { return strings.HasPrefix(read, "telemetry_") }

// measuringReads: the summary saves no measurement, so a check named only by it also gets the read that does.
func measuringReads(reads []string) []string {
	if !slices.Contains(reads, "telemetry_summary") || slices.Contains(reads, "telemetry_query") || slices.Contains(reads, "telemetry_trace") {
		return reads
	}
	return append(slices.Clone(reads), "telemetry_query")
}

// deliveryCheckVerifier picks the project role that runs the check: pm first, then by name, never the profile that
// reported the gap. A refusal says why nobody can and who is responsible.
func deliveryCheckVerifier(q *Request, t db.Task, gap *agentExecution, reads []string) (deliveryVerifier, string, error) {
	var none deliveryVerifier
	s, err := sessionMaybe(q, gap.SessionID)
	if err != nil {
		return none, "", err
	}
	director := deref(t.DirectedBy)
	if director == "" && s != nil {
		director = s.DirectedBy
	}
	refuse := func(why string) (deliveryVerifier, string, error) {
		return none, "No verifier can read " + strings.Join(reads, ", ") + ": " + why + " Responsible: the task director " + director + ".", nil
	}
	project := deref(t.ProjectID)
	person, err := resolvePersonLive(q, director)
	if err != nil {
		return none, "", err
	}
	if person == nil || isViewer(person) || !mayAccessProjectID(person, project) {
		return refuse("the director has no write access to the project.")
	}
	failed, _ := profileOf(gap.AgentConfig)
	roles := presetSettingsOf(projectSettingsOf(q, project)).Roles
	names := slices.Sorted(maps.Keys(roles))
	if i := slices.Index(names, "pm"); i > 0 {
		names = slices.Insert(slices.Delete(names, i, i+1), 0, "pm")
	}
	why := "no role of project " + project + " maps another profile with Fleet operations."
	for _, role := range names {
		id := roles[role]
		if id == failed.ID || fleetDesigner(project, id) {
			continue
		}
		profile := roleProfile(q, id)
		if profile == nil {
			continue
		}
		if _, refusal := deliveryCheckOperations(jsonBytes(profile), person, reads); refusal != "" {
			if agentView[dispatchAgentProfile](jsonBytes(profile)).FleetOperations {
				why = refusal
			}
			continue
		}
		return deliveryVerifier{role: role, profileID: id, profile: profile}, "", nil
	}
	return refuse(why)
}

// admitRoleDeliveryCheck starts the check in its own read session of the verifier's role. The author's conversation
// and originals stay as they are.
func admitRoleDeliveryCheck(q *Request, t db.Task, gap *agentExecution, requestID, input, key string, reads []string, v deliveryVerifier, placement deliveryCheckPlacement) (*agentExecution, error) {
	input += "\nThis run has these Fleet reads for the check: " + strings.Join(measuringReads(reads), ", ") + ". Do not change code or publish. A sample that is incomplete or not comparable is not a pass."
	if slices.ContainsFunc(reads, telemetryReadName) {
		input += " Fleet saves each telemetry_query and telemetry_trace reply; its measurement says complete or why not. Read a closed window that starts after the installation and ends before now." +
			" A passing summary names each measurement behind it on its own line, Measurement: <id>, at least one with a count above zero, and states the unit, the denominator and the comparison."
	}
	if slices.ContainsFunc(reads, deliveryProblemReadName.MatchString) {
		input += " Do not change a Problem. In the summary name each observed Problem code, the event numbers from its history and what is current now. A Problem whose work names another task still counts. An event from before the installation is not a pass."
		takeovers, err := deliveryCheckTakeovers(q, t)
		if err != nil {
			return nil, err
		}
		input += takeovers
	}
	return admitPlacedDeliveryCheck(q, placement, func() (*agentExecution, error) {
		return admitFreshDeliveryCheck(q, t, gap, requestID, input, func(s *agentSession) {
			s.Role, s.RoleProfile, s.AgentConfig = v.role, v.profileID, jsonBytes(v.profile)
			s.ModelBinding, s.Account, s.SiteTargetID = nil, "", ""
			s.rest = recordRest{deliveryCheckField: jsonBytes(deliveryCheckSession{Key: key, Source: gap.SessionID, Reads: reads})}
		})
	})
}

// deliveryCheckWriteRefusal reads the right again when the check's affirmative report is written.
func deliveryCheckWriteRefusal(q *Request, executionID, key, summary string) (string, error) {
	e, err := executionMaybe(q, executionID)
	if err != nil || e == nil {
		return "", err
	}
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil || s == nil {
		return "", err
	}
	check := deliveryCheckOf(s.rest)
	if check == nil {
		return "", nil
	}
	person, err := resolvePersonLive(q, s.DirectedBy)
	if err != nil {
		return "", err
	}
	if person != nil && !mayAccessProjectID(person, s.ProjectID) {
		person = nil
	}
	if _, refusal := deliveryCheckOperations(e.AgentConfig, person, check.Reads); refusal != "" {
		return refusal, nil
	}
	if !slices.ContainsFunc(check.Reads, telemetryReadName) {
		return "", nil // a Problem's history has no saved measurement
	}
	link, err := q.db().AgentExecutionLink(q.ctx(), executionID)
	if err != nil {
		return "", err
	}
	return measurementRefusal(q, executionID, deref(link.TaskID), key, summary)
}

var deliveryNamedRead = regexp.MustCompile(`\b(?:telemetry_(?:query|summary|trace)|problem_(?:get|history))\b`)

// deliveryAhead: who could run the installed check, said before publication. reads is nil when nothing is to be said.
type deliveryAhead struct {
	reads         []string
	role, message string
}

// deliveryVerifierAhead applies the check's own selection to the reads a non-visual live check names, while no delivery
// is retained. It stores and reserves nothing: the start and the report read the rights again.
func deliveryVerifierAhead(q *Request, t db.Task, author *agentExecution) (deliveryAhead, error) {
	var none deliveryAhead
	if designImpactOf(t.CompletionRequirements) != "nonvisual" || minorUITask(t) || t.AcceptedAt != nil || !openTask[string(t.State)] {
		return none, nil
	}
	// A criterion Fleet cannot read names no operation; the installed check says what is wrong with it.
	requirement, _ := taskLiveCheck(t)
	reads := deliveryNamedRead.FindAllString(requirement, -1)
	for _, name := range taskRequiredCapabilities(t) {
		if slices.Contains(deliveryReads, name) {
			reads = append(reads, name)
		}
	}
	if len(reads) == 0 {
		return none, nil
	}
	slices.Sort(reads)
	reads = slices.Compact(reads)
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if err == nil && proof.VerificationKey != "" {
		return none, nil
	}
	v, refusal, err := deliveryCheckVerifier(q, t, author, reads)
	if err != nil {
		return none, err
	}
	if refusal != "" {
		return deliveryAhead{reads: reads, message: refusal}, nil
	}
	return deliveryAhead{reads: reads, role: v.role, message: "Role " + v.role + " can now read " +
		strings.Join(measuringReads(reads), ", ") + " for the installed live check, save the result and report it for acceptance." +
		" Nothing is reserved: the rights are read again when the check starts and when its report is written."}, nil
}

// deliveryVerifierNotice is the same answer for the text of the run that will publish the change.
func deliveryVerifierNotice(q *Request, taskID, sessionID string) (string, error) {
	s, err := sessionMaybe(q, sessionID)
	if err != nil || s == nil || s.Role != "worker" || deliveryCheckOf(s.rest) != nil {
		return "", err
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return "", err
	}
	ahead, err := deliveryVerifierAhead(q, t, &agentExecution{SessionID: s.ID, AgentConfig: s.AgentConfig})
	if err != nil || ahead.reads == nil {
		return "", err
	}
	return "Live check verifier, before publication: " + ahead.message, nil
}

func taskRequiredCapabilities(t db.Task) []string {
	var req taskCompletionReq
	if cr, err := normalizeCompletionRequirements(t.CompletionRequirements); err == nil {
		_ = json.Unmarshal(cr, &req)
	}
	return req.RequiredCapabilities
}

const (
	hostToolCapability  = "tool:"
	taskCapabilityCause = ":capability" // ends the wait cause placement:task:<task>:capability
)

// checkRequiredCapabilities refuses a name that nothing can ever answer: a typing error would hold the task for good.
func checkRequiredCapabilities(names []string) error {
	for _, name := range names {
		tool, host := strings.CutPrefix(name, hostToolCapability)
		if name != "browser" && name != contract.PostgreSQLFixtureTool && !(host && idPattern.MatchString(tool)) && !contract.Operations[name].Read {
			return fail(400, "Unknown required capability "+name+": name browser, "+contract.PostgreSQLFixtureTool+", a Fleet read operation, or "+hostToolCapability+"<name> for a tool of a host")
		}
	}
	return nil
}

// taskCapabilityGap: the first capability the task declares that nobody can give its work or its live check, and who
// repairs it; "" when none or once a run has started. Nothing is stored, so a repair releases the task by itself.
// Placement judges browser and postgresql-fixture per host.
func taskCapabilityGap(q *Request, t db.Task) (string, error) {
	names := slices.DeleteFunc(taskRequiredCapabilities(t), func(name string) bool {
		return name == "browser" || name == contract.PostgreSQLFixtureTool
	})
	if len(names) == 0 || !openTask[string(t.State)] {
		return "", nil
	}
	if started, err := q.db().DispTaskStarted(q.ctx(), &t.ID); err != nil || started {
		return "", err
	}
	project, director := deref(t.ProjectID), deref(t.DirectedBy)
	profile := jsonBytes(roleProfile(q, presetSettingsOf(projectSettingsOf(q, project)).Roles["worker"]))
	person, err := resolvePersonLive(q, director)
	if err != nil {
		return "", err
	}
	for _, name := range names {
		if tool, ok := strings.CutPrefix(name, hostToolCapability); ok {
			hosts, err := q.db().HostObservations(q.ctx())
			if err != nil {
				return "", err
			}
			if !slices.ContainsFunc(hosts, func(h db.HostObservationsRow) bool {
				var seen hostSeen
				return lenientDecode(h.Payload, &seen) == nil && contract.HasCapability(seen.Capabilities, contract.ToolCapability(tool))
			}) {
				return "Missing capability " + name + ": no host has this tool. Problems duty installs it on a host or adds a host that has it.", nil
			}
			continue
		}
		if !contract.Operations[name].Read {
			continue // a task from before the names were checked
		}
		if person != nil && mayAccessProjectID(person, project) {
			if _, refusal := deliveryCheckOperations(profile, person, []string{name}); refusal == "" || slices.Contains(taskWorkerOperationNames(q, t.ID, person), name) {
				continue
			}
		}
		why := "The worker role of project " + project + " does not have it. Responsible: the task director " + director + "."
		if slices.Contains(deliveryReads, name) && designImpactOf(t.CompletionRequirements) == "nonvisual" && !minorUITask(t) {
			if _, why, err = deliveryCheckVerifier(q, t, &agentExecution{AgentConfig: profile}, []string{name}); err != nil {
				return "", err
			} else if why == "" {
				continue
			}
		}
		return "Missing capability " + name + ": " + why, nil
	}
	return "", nil
}
