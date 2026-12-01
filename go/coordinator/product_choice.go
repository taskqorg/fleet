package main

import (
	"encoding/json"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

type productChoiceData struct {
	Choice *contract.ProductChoice `json:"productChoice"`
}

func checkQuestionRecommendation(rec *contract.QuestionRecommendation, options []string) error {
	if rec != nil && (!slices.Contains(options, rec.Option) || strings.TrimSpace(rec.Reason) == "") {
		return fail(400, "Recommend an offered option and give the reason")
	}
	return nil
}

func configureProductChoice(q *Request, r *contract.QuestionAskRequest, ask *questionAsk) (string, error) {
	choice := r.Choice
	if choice == nil {
		if r.AddressedTo != nil || r.TaskId != nil {
			return "", fail(400, "A task or addressee requires a product choice")
		}
		return "", nil
	}
	if r.TaskId != nil {
		if ask.TaskID != "" && ask.TaskID != *r.TaskId {
			return "", fail(400, "The choice must use the asking execution's task")
		}
		ask.TaskID = *r.TaskId
	}
	var task db.Task
	if ask.TaskID != "" {
		var err error
		task, err = taskLoad(q, ask.TaskID)
		if err != nil {
			return "", err
		}
		if deref(task.ProjectID) != ask.ProjectID || !openTask[string(task.State)] {
			return "", fail(409, "The task must be open in the choice's project")
		}
	}
	if len(choice.Options) == 0 || len(unique(choice.Options)) != len(choice.Options) ||
		slices.ContainsFunc(choice.Options, func(o string) bool { return strings.TrimSpace(o) == "" || o == designRework }) {
		return "", fail(400, "Offer distinct, nonempty choices")
	}
	if err := checkQuestionRecommendation(choice.Recommendation, choice.Options); err != nil {
		return "", err
	}
	holder := firstString(strings.ToLower(deref(r.AddressedTo)), deref(task.DirectedBy), ownerEmail(q))
	if len(choice.UnsealedArtifacts) > 0 {
		if r.AddressedTo == nil {
			holder = ownerEmail(q)
		}
		if ask.ProjectID != "fleet" || !needsDesignSelection(task) || len(choice.UnsealedArtifacts) != len(choice.Options) {
			return "", fail(400, "An unsealed offer needs a visual Fleet task and draft evidence for every option")
		}
		for _, option := range choice.Options {
			ids := choice.UnsealedArtifacts[option]
			_, ok, err := unsealedDesignArtifacts(q, ask.ProjectID, ask.TaskID, ids)
			if err != nil {
				return "", err
			}
			if !ok || len(ids) == 0 || len(ids) != len(unique(ids)) {
				return "", fail(409, "Each unsealed option needs distinct stored draft artifacts from this task")
			}
		}
	}
	person := q.peopleSnapshot().person(holder)
	if person == nil || person.machine() || !mayAccessProjectID(person, ask.ProjectID) ||
		len(choice.UnsealedArtifacts) > 0 && !person.Owner {
		return "", fail(400, "Choose a Fleet person authorized for this decision")
	}
	ask.Options = jsonBytes(append(slices.Clone(choice.Options), designRework))
	ask.Data = jsonBytes(productChoiceData{Choice: choice})
	ask.DirectToOwner = true
	return holder, nil
}

func productChoiceMayAnswer(q *Request, question db.Question, answer string) error {
	var data productChoiceData
	if json.Unmarshal(question.Data, &data) != nil || data.Choice == nil {
		return nil
	}
	if q.agent != "" || q.caller != nil || q.person == nil || q.person.machine() || q.person.Email != deref(question.AddressedTo) ||
		!mayAccessProjectID(q.person, deref(question.ProjectID)) {
		return fail(403, "Only the addressed Fleet person can answer this choice")
	}
	if answer != designRework && !slices.Contains(data.Choice.Options, answer) {
		return fail(400, "Choose an offered option or request rework")
	}
	if answer == designRework || len(data.Choice.UnsealedArtifacts) == 0 || question.State != db.QuestionStateOpen {
		return nil
	}
	_, err := selectUnsealedDesign(q, &contract.DesignUnsealedSelectRequest{
		TaskId: deref(question.TaskID), ArtifactIds: data.Choice.UnsealedArtifacts[answer],
	})
	return err
}

func questionAnswerWithReworkNote(row db.Question) string {
	var data struct {
		Note string `json:"reworkNote"`
	}
	answer := deref(row.Answer)
	if answer == designRework && json.Unmarshal(row.Data, &data) == nil && data.Note != "" {
		return answer + "\n" + data.Note
	}
	return answer
}
