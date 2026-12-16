// The verifier's original is the owner's selection, sealed or unsealed (owner decision D1, 2026-12-16). An unsealed
// selection is the designer's own pictures; the verifier takes them as the original and Fleet derives the per-task recipe.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

const unsealedOptionKey = "unsealed"
const unsealedRecipeVersion = "fleet:unsealed-recipe:v1\x00"

// An artifact is one frame of a normal-route case when it is named "<scope key>@<viewport>-<theme>.png".
var unsealedFrameName = regexp.MustCompile(`^([a-z0-9/-]+:[a-z0-9-]+)@(desktop|mobile)-(dark|light)\.png$`)

type unsealedFrame struct {
	art  contract.DesignUnsealedArtifact
	cell designCell
}

// unsealedSelectionDigest identifies the exact selected pictures: what the verifier records as the original it used.
func unsealedSelectionDigest(s *unsealedDesign) string {
	lines := make([]string, 0, len(s.Artifacts))
	for _, a := range s.Artifacts {
		lines = append(lines, a.ArtifactId+" "+a.Sha256)
	}
	slices.Sort(lines)
	return sha256hex([]byte("fleet:unsealed-selection:v1\x00" + strings.Join(lines, "\n")))
}

// unsealedCases groups the selected pictures into cases of the full capture matrix, in matrix order.
func unsealedCases(s *unsealedDesign) ([]contract.DesignReviewCase, map[string]unsealedFrame, error) {
	byScope := map[string][]unsealedFrame{}
	frames := map[string]unsealedFrame{}
	for _, a := range s.Artifacts {
		m := unsealedFrameName.FindStringSubmatch(a.Name)
		if m == nil {
			continue
		}
		i := slices.IndexFunc(designMatrix, func(c designCell) bool { return c.viewport == m[2] && c.theme == m[3] })
		f := unsealedFrame{a, designMatrix[i]}
		if slices.ContainsFunc(byScope[m[1]], func(o unsealedFrame) bool { return o.cell == f.cell }) {
			return nil, nil, fail(409, fmt.Sprintf("The selection names %s %s %s twice", m[1], m[2], m[3]))
		}
		byScope[m[1]] = append(byScope[m[1]], f)
		frames[a.ArtifactId] = f
	}
	keys := make([]string, 0, len(byScope))
	for k := range byScope {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	cases := []contract.DesignReviewCase{}
	for _, k := range keys {
		c := contract.DesignReviewCase{ScopeKey: k, Frames: []contract.DesignReviewFrame{}}
		hashes := []string{}
		for _, cell := range designMatrix {
			j := slices.IndexFunc(byScope[k], func(f unsealedFrame) bool { return f.cell == cell })
			if j < 0 {
				return nil, nil, fail(409, fmt.Sprintf("The selection lacks the %s %s picture of %s", cell.viewport, cell.theme, k))
			}
			a := byScope[k][j].art
			c.Frames = append(c.Frames, contract.DesignReviewFrame{ArtifactId: a.ArtifactId, Sha256: a.Sha256, Viewport: cell.viewport, Theme: cell.theme})
			hashes = append(hashes, a.Sha256)
		}
		// The recipe is derived from the selected pictures, not written by hand.
		c.Recipe = sha256hex([]byte(unsealedRecipeVersion + k + "\n" + strings.Join(hashes, "\n")))
		cases = append(cases, c)
	}
	if len(cases) == 0 {
		return nil, nil, fail(409, `The selection has no picture named "<scope key>@<viewport>-<theme>.png"`)
	}
	return cases, frames, nil
}

// unsealedChosenByOwner: a selection counts only when the Fleet owner made it. Anyone else's never does.
func unsealedChosenByOwner(q *Request, row db.Question) bool {
	if row.AnsweredBy == nil || row.AskedBy == nil || *row.AnsweredBy != *row.AskedBy {
		return false
	}
	p := q.peopleSnapshot().person(*row.AnsweredBy)
	return p != nil && p.Owner
}

func verifyUnsealedWriter(q *Request, r *contract.DesignVerifierEvidenceRequest, task string, sources []db.DesignVerifierPublishingSourcesRow, row db.Question) (contract.DesignVerifierEvidenceReply, error) {
	var out contract.DesignVerifierEvidenceReply
	s, err := unsealedDesignRecord(row)
	if err != nil {
		return out, err
	}
	if s == nil || !s.Unsealed || deref(row.ProjectID) != "fleet" || deref(row.TaskID) != task || s.Repository != fleetDesignRepository ||
		row.State != db.QuestionStateAnswered || deref(row.Answer) != designUnsealedAnswer {
		return out, fail(409, "This PR has no current design selection")
	}
	if !unsealedChosenByOwner(q, row) {
		return out, fail(409, "The current design selection was not made by the Fleet owner")
	}
	var claim struct {
		Writer string `json:"designBuildExecution"`
	}
	if err := json.Unmarshal(row.Data, &claim); err != nil {
		return out, err
	}
	if claim.Writer == "" || !slices.ContainsFunc(sources, func(src db.DesignVerifierPublishingSourcesRow) bool { return src.Execution == claim.Writer }) {
		return out, fail(409, "The exact PR head was not observed for the admitted Fleet writer")
	}
	ids := make([]string, 0, len(s.Artifacts))
	for _, a := range s.Artifacts {
		ids = append(ids, a.ArtifactId)
	}
	current, ok, err := readUnsealedDesignArtifacts(q, "fleet", task, ids, false)
	if err != nil {
		return out, err
	}
	if !ok || !slices.EqualFunc(current, s.Artifacts, sameUnsealedArtifact) {
		return out, fail(409, "The original design evidence has changed")
	}
	cases, frames, err := unsealedCases(s)
	if err != nil {
		return out, err
	}
	digest := unsealedSelectionDigest(s)
	option := contract.DesignReviewOption{Key: unsealedOptionKey, Cases: cases}
	if f := r.Original; f != nil {
		frame, found := frames[f.ArtifactId]
		if f.Decision != digest || !found || frame.art.Sha256 != f.Sha256 {
			return out, fail(409, "The requested original is outside the current selected decision")
		}
		buf, err := artifactBytes(q.ctx(), q.app, f.ArtifactId, 24<<20)
		if err != nil {
			return out, err
		}
		if sha256hex(buf) != f.Sha256 {
			return out, fail(409, "Stored design artifact hash does not match its bytes")
		}
		if err := checkDesignPNG(buf, frame.cell); err != nil {
			return out, err
		}
		out.Original = &contract.DesignVerifierOriginal{ArtifactId: f.ArtifactId, Sha256: f.Sha256, Base64: base64.StdEncoding.EncodeToString(buf)}
	} else {
		for _, c := range cases {
			for _, fr := range c.Frames {
				buf, err := artifactBytes(q.ctx(), q.app, fr.ArtifactId, 24<<20)
				if err != nil {
					return out, err
				}
				if sha256hex(buf) != fr.Sha256 {
					return out, fail(409, "Stored design artifact hash does not match its bytes")
				}
				if err := checkDesignPNG(buf, frames[fr.ArtifactId].cell); err != nil {
					return out, err
				}
			}
			out.Recipes = append(out.Recipes, contract.DesignVerifierRecipe{ScopeKey: c.ScopeKey, Inputs: []contract.DesignVerifierRecipeInput{},
				Sha256: ptr(c.Recipe), TimeZone: ptr("UTC"), Locale: ptr("en-US")})
		}
	}
	if out.Recipes == nil {
		out.Recipes = []contract.DesignVerifierRecipe{}
	}
	// Recheck after reading artifact bytes: a replacement during the reads cannot authorize a reply.
	latest, inForce, err := unsealedDesignInForce(q, task)
	if err != nil {
		return out, err
	}
	if !inForce || latest.ID != row.ID || deref(latest.AnsweredBy) != deref(row.AnsweredBy) {
		return out, fail(409, "The Fleet owner selection changed during verification")
	}
	out.Number, out.Head, out.Branch, out.Writer = r.Number, r.Head, r.Branch, claim.Writer
	out.SourceSha256 = ptr(digest)
	out.Selection = &contract.DesignVerifierSelection{Kind: "unsealed", Sha256: digest, QuestionId: row.ID}
	out.Review = contract.DesignOfferReply{QuestionId: row.ID, ProjectId: "fleet", TaskId: task, ExecutionId: claim.Writer, Repository: s.Repository,
		Options: []contract.DesignReviewOption{option}, Digest: digest, State: "selected", Owner: row.AnsweredBy, Selected: ptr(unsealedOptionKey)}
	return out, nil
}
