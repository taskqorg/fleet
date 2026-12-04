package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"
)

var reviewRequestedHead = regexp.MustCompile(`\bhead_sha:[ \t]*([0-9a-f]{40})\b`)

type detachedVerdict struct {
	report string
	passed bool
}

const (
	detachedReviewPrefix = "review-reply-"
	detachedReviewName   = "review.md"
	reviewEvidenceLimit  = 1 << 20
)

func init() {
	op("artifact_retain_review", retainDetachedReview)
}

func retainDetachedReview(q *Request, req *contract.ArtifactRetainReviewRequest) (contract.ArtifactRetainReviewReply, error) {
	var out contract.ArtifactRetainReviewReply
	if !artifactIDPattern.MatchString(req.ExecutionId) || req.TaskId == "" || !forgeSHAPattern.MatchString(req.ExpectedHeadSha) {
		return out, fail(400, "Expected reviewer executionId, writer taskId and full lowercase expectedHeadSha")
	}
	reviewer, err := getExecution(q, req.ExecutionId)
	if err != nil {
		return out, err
	}
	if !mayAccessProjectID(q.person, reviewer.ProjectID) {
		return out, fail(404, "Unknown review execution")
	}
	director := q.person.Email
	if reviewer.DirectedBy != director {
		return out, fail(403, "Only the review's director can retain its reply")
	}
	if err := acquireTxLock(q, "execution:"+reviewer.ID); err != nil {
		return out, err
	}
	if callerID, agent := strings.CutPrefix(q.agent, "execution:"); agent {
		caller, err := getExecution(q, callerID)
		if err != nil {
			return out, err
		}
		if caller.State != "running" || caller.ProjectID != reviewer.ProjectID || caller.DirectedBy != director {
			return out, fail(403, "Review retention requires an active agent of this project and director")
		}
		if _, err := detachedReviewWriterSession(q, caller); err != nil {
			return out, err
		}
	}
	verdict, err := detachedReviewReply(q, reviewer, req.TaskId, req.ExpectedHeadSha)
	if err != nil {
		return out, err
	}
	id := detachedReviewPrefix + reviewer.ID
	art, err := artifactRow(q.ctx(), q.app, id)
	var missing *HTTPError
	if errors.As(err, &missing) && missing.Code == 404 {
		project := reviewer.ProjectID
		purged, purgeErr := q.db().ArtPurged(q.ctx(), db.ArtPurgedParams{ProjectID: project, Scope: "prod", ContentHash: sha256hex([]byte(verdict.report))})
		if purgeErr != nil {
			return out, purgeErr
		}
		if purged {
			return out, fail(409, "Review evidence was purged")
		}
		_, _, err = saveTaskObjectAs(q.ctx(), q.app, id, &project, &req.TaskId, "prod", reviewer.ID, detachedReviewName, []byte(verdict.report), "text/markdown; charset=utf-8")
		if err != nil {
			if pgCode(err) == "23505" {
				return out, fail(409, "The original review artifact is no longer available")
			}
			return out, err
		}
		art, err = artifactRow(q.ctx(), q.app, id)
	}
	if err != nil {
		return out, err
	}
	content, err := artifactBytes(q.ctx(), q.app, id, reviewEvidenceLimit)
	if err != nil {
		return out, err
	}
	if err := checkDetachedReviewArtifact(art, reviewer, req.TaskId, verdict.report, content); err != nil {
		return out, err
	}
	return contract.ArtifactRetainReviewReply{Artifact: art.row(), HeadSha: req.ExpectedHeadSha, PublishingEligible: verdict.passed}, nil
}

// detachedReviewReply resolves lineage and the exact-head verdict exclusively from retained Fleet records.
func detachedReviewReply(q *Request, reviewer agentExecution, taskID, head string) (detachedVerdict, error) {
	row, err := q.db().ExecutionByID(q.ctx(), reviewer.ID)
	if err != nil {
		return detachedVerdict{}, err
	}
	session, err := sessionByID(q, reviewer.SessionID)
	if err != nil {
		return detachedVerdict{}, err
	}
	provider := standardReviewChoice(deref(row.ProfileID))
	if row.Kind != db.ExecutionKindAgentRun || provider == "" || provider != deref(row.Harness) ||
		(session.ReviewChoice != provider && session.ReviewChoice != reviewAuto) ||
		session.Role != "reviewer" || session.Access != "read" || session.Branch == nil || *session.Branch ||
		session.ReviewRequestHash == "" || session.SiteTargetID != "" || session.DirectorAccessRevokedAt != nil ||
		reviewer.ProjectID == "" || session.ProjectID != reviewer.ProjectID || reviewer.DirectedBy == "" || session.DirectedBy != reviewer.DirectedBy {
		return detachedVerdict{}, fail(403, "Execution is not an authorized detached Fleet reviewer")
	}
	if reviewer.State != "succeeded" || reviewer.Observation != "confirmed" {
		return detachedVerdict{}, fail(409, "Review execution has no confirmed successful completion")
	}
	if session.CreatedByExecutionID == "" || deref(row.ParentExecutionID) != session.CreatedByExecutionID ||
		session.CreatedBySessionID == "" || session.CreatedBySessionID == session.ID {
		return detachedVerdict{}, fail(403, "Review has no independent initiating writer")
	}
	writer, err := getExecution(q, session.CreatedByExecutionID)
	if err != nil {
		return detachedVerdict{}, err
	}
	if writer.SessionID != session.CreatedBySessionID || writer.ProjectID != reviewer.ProjectID ||
		writer.DirectedBy != reviewer.DirectedBy || writer.TaskID != taskID || taskID == "" ||
		(reviewer.TaskID != "" && reviewer.TaskID != taskID) || (session.TaskID != "" && session.TaskID != taskID) {
		return detachedVerdict{}, fail(403, "Review belongs to another project, director or task")
	}
	writerSession, err := detachedReviewWriterSession(q, writer)
	if err != nil {
		return detachedVerdict{}, err
	}
	task, err := taskLoad(q, taskID)
	if err != nil {
		return detachedVerdict{}, err
	}
	if (writerSession.TaskID != "" && writerSession.TaskID != taskID) ||
		deref(task.ProjectID) != reviewer.ProjectID || deref(task.DirectedBy) != reviewer.DirectedBy {
		return detachedVerdict{}, fail(403, "The initiating writer no longer has matching task authority")
	}

	request, ok := strings.CutPrefix(session.StartRequest, session.ProjectID+":")
	if !ok || request == "" {
		return detachedVerdict{}, fail(403, "Review has no retained launch request")
	}
	messages, err := q.db().Messages(q.ctx(), db.MessagesParams{SessionID: session.ID, RequestID: ptr("start:" + request)})
	if err != nil {
		return detachedVerdict{}, err
	}
	if len(messages) != 1 || deref(messages[0].ExecutionID) != reviewer.ID ||
		deref(messages[0].ProjectID) != reviewer.ProjectID || deref(messages[0].SentBy) != reviewer.DirectedBy ||
		!reviewRequestMatches(deref(messages[0].Text), head) {
		return detachedVerdict{}, fail(409, "The original review request does not bind this execution to the expected head")
	}
	commands, err := q.db().CommandsOfExecution(q.ctx(), &reviewer.ID)
	if err != nil {
		return detachedVerdict{}, err
	}
	for _, command := range commands {
		if command.Kind == string(contract.CommandKindSteer) {
			return detachedVerdict{}, fail(409, "The review received steering after its launch")
		}
	}
	text, err := nativeReviewReply(q, reviewer, provider)
	if err != nil {
		return detachedVerdict{}, err
	}
	return detachedReviewReport(text, head)
}

// Use native final-response metadata. The transcript projection also includes interim commentary.
func nativeReviewReply(q *Request, reviewer agentExecution, provider string) (string, error) {
	events, err := q.db().EventsReviewReply(q.ctx(), db.EventsReviewReplyParams{
		ExecutionID: &reviewer.ID, SessionID: &reviewer.SessionID, ProjectID: &reviewer.ProjectID, Harness: provider,
	})
	if err != nil {
		return "", err
	}
	reader := eventPayloadReader{q: q}
	for _, event := range events {
		payload, err := reader.read(event)
		if err != nil {
			return "", err
		}
		var reply struct {
			Data struct {
				Item struct {
					Phase string `json:"phase"`
					Text  string `json:"text"`
				} `json:"item"`
				Subtype string `json:"subtype"`
				IsError *bool  `json:"is_error"`
				Result  string `json:"result"`
			} `json:"data"`
		}
		if err := json.Unmarshal(payload, &reply); err != nil {
			return "", err
		}
		if provider == reviewClaude {
			if reply.Data.Subtype == "success" && reply.Data.IsError != nil && !*reply.Data.IsError {
				return reply.Data.Result, nil
			}
			break
		}
		if reply.Data.Item.Phase == "final_answer" {
			return reply.Data.Item.Text, nil
		}
	}
	return "", fail(409, "Reviewer execution has no retained native final reply")
}

func reviewRequestMatches(text, head string) bool {
	heads := reviewRequestedHead.FindAllStringSubmatch(text, -1)
	if len(heads) == 0 {
		return false
	}
	for _, match := range heads {
		if match[1] != head {
			return false
		}
	}
	return true
}

func detachedReviewWriterSession(q *Request, execution agentExecution) (agentSession, error) {
	session, err := sessionByID(q, execution.SessionID)
	if err != nil {
		return session, err
	}
	if session.Access != "write" || session.Branch == nil || !*session.Branch ||
		session.ProjectID != execution.ProjectID || session.DirectedBy != execution.DirectedBy || session.DirectorAccessRevokedAt != nil {
		return session, fail(403, "Review retention requires a matching managed writer session")
	}
	return session, nil
}

func detachedReviewReport(text, head string) (detachedVerdict, error) {
	report, structured := text, ""
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
		review, valid := parseReviewReply(text)
		if !valid {
			return detachedVerdict{}, fail(409, "Structured review reply requires a verdict, findings and report")
		}
		report = review.Report
		structured = strings.ToLower(strings.TrimSpace(review.Verdict))
	}
	if len(report) > reviewEvidenceLimit || !utf8.ValidString(report) || strings.ContainsRune(report, 0) {
		return detachedVerdict{}, fail(409, "Reviewer reply must be UTF-8 within the publishing evidence size limit")
	}
	verdict := detachedReviewHeader(report, head)
	if verdict == "" || (structured != "" && structured != verdict) {
		return detachedVerdict{}, fail(409, "Reviewer reply has no consistent verdict bound to the exact head")
	}
	return detachedVerdict{report: report, passed: verdict == "pass"}, nil
}

func detachedReviewHeader(report, head string) string {
	found, verdict := false, false
	for line := range strings.Lines(report) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if verdict {
			line = strings.ToLower(line)
			for _, word := range []string{"pass", "fail"} {
				if line == word || line == word+"." || strings.HasPrefix(line, word+". ") {
					return word
				}
			}
			return ""
		}
		if strings.HasPrefix(line, "## ") {
			if !found || line != "## Verdict" {
				return ""
			}
			verdict = true
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			return ""
		}
		if sha, ok := strings.CutPrefix(line, "head_sha:"); ok {
			if found || strings.TrimSpace(sha) != head {
				return ""
			}
			found = true
		}
	}
	return ""
}

func checkDetachedReviewArtifact(art *Artifact, reviewer agentExecution, taskID, report string, content []byte) error {
	if art.ID != detachedReviewPrefix+reviewer.ID || art.Role != "original" || art.State != "stored" ||
		art.Name != detachedReviewName || deref(art.ExecutionID) != reviewer.ID ||
		deref(art.ProjectID) != reviewer.ProjectID || deref(art.TaskID) != taskID {
		return fail(403, "Review artifact does not belong to the original reviewer execution and task")
	}
	if !bytes.Equal(content, []byte(report)) || sha256hex(content) != art.ContentHash || int64(len(content)) != art.Size {
		return fail(409, "Review artifact differs from the original retained reply")
	}
	return nil
}
