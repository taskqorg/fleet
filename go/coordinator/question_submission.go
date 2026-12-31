package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
)

type questionSubmission struct {
	Version     *string
	ReworkNote  *string
	ArtifactIDs []string
}

type storedQuestionReceipt struct {
	SourceQuestionID string   `json:"sourceQuestionId,omitempty"`
	Version          string   `json:"version"`
	Choice           string   `json:"choice"`
	ArtifactIDs      []string `json:"artifactIds"`
	Channel          string   `json:"channel"`
	OnBehalfOf       string   `json:"onBehalfOf,omitempty"`
}

func questionVersion(id string, updatedAt time.Time) string {
	return id + "@" + timeText(updatedAt)
}

// questionVersionTime recovers the timestamp using the same question ID and separator as questionVersion.
func questionVersionTime(id, version string) time.Time {
	stamp, found := strings.CutPrefix(version, id+"@")
	if !found {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339Nano, stamp)
	return at
}

func questionReceiptOf(data []byte) (storedQuestionReceipt, bool) {
	return jsonAs[storedQuestionReceipt](recOf(data)["answerReceipt"])
}

func submitQuestionAnswer(q *Request, id, answer string, submission questionSubmission) (json.RawMessage, error) {
	if !idOK(id) {
		return nil, fail(400, "Expected questionId")
	}
	if answer == "" || utf8.RuneCountInString(answer) > 4000 {
		return nil, fail(400, "Expected answer")
	}
	var artifacts []any
	if submission.ArtifactIDs != nil {
		artifacts = make([]any, 0, len(submission.ArtifactIDs))
		for _, artifact := range submission.ArtifactIDs {
			artifacts = append(artifacts, artifact)
		}
	}
	return applyQuestionAnswer(q, id, answer, actor(q, "operator"), artifacts, &submission)
}

func (s questionSubmission) check(q *Request, row db.Question, sourceID, answer string) ([]byte, error) {
	stored, recorded := questionReceiptOf(row.Data)
	version := questionVersion(row.ID, row.UpdatedAt)
	if recorded {
		version = stored.Version
	}
	if s.Version != nil && *s.Version != version {
		return nil, fail(409, "Question changed. Read the current question before answering")
	}
	if row.Kind == db.QuestionKindAgentQuestion {
		// The session reply adapter also required access to the asking session's project.
		project, err := q.db().TaskAgentQuestionProject(q.ctx(), row.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if p := q.person; p != nil && !fullAccess(p) && !mayAccessProjectID(p, project) {
			return nil, errNotFound
		}
	}
	data := recOf(row.Data)
	if s.ReworkNote != nil {
		var choice telegramDecisionData
		if err := lenientDecode(row.Data, &choice); err != nil {
			return nil, err
		}
		note := *s.ReworkNote
		if answer != designRework || strings.TrimSpace(note) == "" || utf8.RuneCountInString(note) > 4000 ||
			choice.ProductChoice == nil && choice.DesignOffer == nil && (choice.Approval == nil || choice.Approval.Action != serviceGrantApproval) {
			return nil, fail(400, "A reworkNote must accompany a supported Request changes choice and contain up to 4000 characters")
		}
	}
	if row.State == db.QuestionStateAnswered {
		if s.ReworkNote != nil && *s.ReworkNote != rawText(data["reworkNote"]) {
			return nil, fail(409, "Question already answered with a different rework note")
		}
		if (recorded && !sameAnswerArtifacts(stored.ArtifactIDs, s.ArtifactIDs)) || (!recorded && s.ArtifactIDs != nil) {
			return nil, fail(409, "Question already answered with different or unverified evidence")
		}
		if recorded && stored.Choice != answer {
			return nil, fail(409, "Question already answered differently")
		}
		return nil, nil
	}
	channel := "web"
	switch {
	case q.telegramQuestionAnswer:
		channel = "telegram"
	case q.hubFleet != nil:
		channel = "hub"
	case q.agent != "":
		channel = "agent"
	case !answersInPerson(q):
		channel = "unknown"
	}
	receipt := storedQuestionReceipt{Version: version, Choice: answer, ArtifactIDs: s.ArtifactIDs, Channel: channel}
	if sourceID != row.ID {
		receipt.SourceQuestionID = sourceID
	}
	receipt.OnBehalfOf = questionReceiptDirector(q)
	fields := map[string]any{"answerReceipt": receipt}
	if s.ReworkNote != nil {
		fields["reworkNote"] = *s.ReworkNote
	}
	return jsonBytes(fields), nil
}

func sameAnswerArtifacts(a, b []string) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return slices.Equal(slices.Compact(slices.Sorted(slices.Values(a))), slices.Compact(slices.Sorted(slices.Values(b))))
}
