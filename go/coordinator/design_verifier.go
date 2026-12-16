package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
	"github.com/jackc/pgx/v5"
)

const designVerifierIdentity = "fleet-design-verifier"
const designVerifierAudit = "design-verifier:taskqorg/fleet"
const designVerifierObservationMaxAge = 2 * time.Minute

// designVerifierParityStallAfter: an isolated renderer unavailable this long is a Fleet problem (Live status pill).
const designVerifierParityStallAfter = 30 * time.Minute
const designVerifierParityCause = "problem:design-verifier:visual-parity"

func designVerifierPerson(p *Person) bool {
	return isViewer(p) && p.Email == designVerifierIdentity &&
		len(p.Grants) == 1 && p.Grants[0] == (personGrant{"project", "fleet"})
}

func designVerifierCaller(q *Request) bool {
	if !designVerifierPerson(q.person) || q.r == nil {
		return false
	}
	configured := q.peopleSnapshot().person(designVerifierIdentity)
	return configured != nil && configured.AccessCommonName != "" &&
		strings.EqualFold(configured.AccessCommonName, q.r.Header.Get("X-Fleet-Person"))
}

// The evidence reader and observation writer use a dedicated Cloudflare machine identity.
func designVerifierRequest(p *Person, r *http.Request) bool {
	if !designVerifierPerson(p) || r.Method != http.MethodPost {
		return false
	}
	switch r.URL.Path {
	case "/api/ops/me", "/api/ops/design_verifier_evidence", "/api/ops/design_verifier_status", "/api/ops/design_verifier_observe":
		return true
	}
	return false
}

func designVerifierObservationField(o contract.DesignVerifierObservation, now int64) string {
	if !forgeSHAPattern.MatchString(o.Revision) {
		return ""
	}
	hasToken := o.KeyFingerprint != nil || o.AuthenticatedAt != nil || o.ExpiresAt != nil
	hasCheck := o.Head != nil || o.ExternalId != nil || o.CheckRunId != nil
	hasParity := o.ParitySince != nil || o.ParityReason != nil
	if hasParity && (o.Kind != "provider" || deref64(o.ParitySince) <= 0 || deref64(o.ParitySince) > now+designVerifierObservationMaxAge.Milliseconds() ||
		strings.TrimSpace(deref(o.ParityReason)) == "" || len(deref(o.ParityReason)) > 1000) {
		return ""
	}
	switch o.Kind {
	case "provider":
		fingerprint, prefixed := strings.CutPrefix(deref(o.KeyFingerprint), "SHA256:")
		publicHash, err := base64.StdEncoding.DecodeString(fingerprint)
		if !hasCheck && o.State == "ready" && prefixed && err == nil && len(publicHash) == 32 &&
			deref64(o.AuthenticatedAt) > 0 && deref64(o.AuthenticatedAt) < deref64(o.ExpiresAt) && deref64(o.ExpiresAt) > now {
			return "provider-ready"
		}
		if !hasCheck && !hasToken && o.State == "unknown" {
			return "provider-unknown"
		}
	case "pull_request", "merge_group":
		if !hasToken && forgeSHAPattern.MatchString(deref(o.Head)) && validDesignHash(deref(o.ExternalId)) && deref64(o.CheckRunId) > 0 &&
			(o.State == "success" || o.State == "failure" || o.State == "action_required" || o.State == "pending") {
			return o.Kind
		}
	}
	return ""
}

func observeDesignVerifier(q *Request, r *contract.DesignVerifierObserveRequest) (contract.OkReply, error) {
	if !designVerifierCaller(q) {
		return contract.OkReply{}, fail(403, "The protected Fleet verifier identity is required")
	}
	field := designVerifierObservationField(*r, nowMs())
	if field == "" {
		return contract.OkReply{}, fail(400, "Invalid verifier observation")
	}
	// The operation holds project:fleet across the read, upsert and audit so concurrent
	// observations compare against the last committed provider state.
	emit := true
	if r.Kind == "provider" {
		rows, err := q.db().DesignVerifierLatest(q.ctx())
		if err != nil {
			return contract.OkReply{}, err
		}
		if last := latestDesignVerifierProvider(rows); last != nil {
			var previous contract.DesignVerifierObservation
			if err := json.Unmarshal(last.Value, &previous); err != nil {
				return contract.OkReply{}, err
			}
			emit = previous.State != r.State || previous.Revision != r.Revision ||
				deref(previous.KeyFingerprint) != deref(r.KeyFingerprint)
		}
	}
	value, err := json.Marshal(r)
	if err != nil {
		return contract.OkReply{}, err
	}
	if err := q.db().DesignVerifierUpsert(q.ctx(), db.DesignVerifierUpsertParams{Field: field, Value: value}); err != nil {
		return contract.OkReply{}, err
	}
	if r.Kind == "provider" {
		if err := problemsSync(q, "design-verifier", designVerifierParityProblems(*r, nowMs())); err != nil {
			return contract.OkReply{}, err
		}
	}
	if emit {
		if err := audit(q, designVerifierAudit, field, nil, r, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return contract.OkReply{}, err
		}
	}
	return contract.OkReply{Ok: true}, nil
}

// designVerifierParityProblems: the renderer stall the verifier's provider heartbeat reports, once the isolated
// renderer has been unavailable for 30 minutes. A heartbeat without paritySince clears it.
func designVerifierParityProblems(o contract.DesignVerifierObservation, now int64) []Problem {
	since := deref64(o.ParitySince)
	if since <= 0 || now-since < designVerifierParityStallAfter.Milliseconds() {
		return nil
	}
	reason := cutRunes(strings.Join(strings.Fields(deref(o.ParityReason)), " "), 400)
	return []Problem{{Cause: designVerifierParityCause, ProjectID: "fleet", RefreshText: true,
		Text: fmt.Sprintf("Design verifier: visual parity unavailable since %s, so visual PR checks conclude action_required. Reason: %s",
			time.UnixMilli(since).UTC().Format("2006-01-02 15:04 UTC"), reason),
		Data: struct {
			Since  int64  `json:"since"`
			Reason string `json:"reason"`
		}{since, reason}}}
}

// DesignVerifierLatest orders observations newest first.
func latestDesignVerifierProvider(rows []db.DesignVerifierState) *db.DesignVerifierState {
	for i := range rows {
		if rows[i].Field == "provider-ready" || rows[i].Field == "provider-unknown" {
			return &rows[i]
		}
	}
	return nil
}

func getDesignVerifierStatus(q *Request, _ *contract.DesignVerifierStatusRequest) (contract.DesignVerifierStatusReply, error) {
	var out contract.DesignVerifierStatusReply
	if !mayAccessProjectID(q.person, "fleet") {
		return out, errNotFound
	}
	configured := q.peopleSnapshot().person(designVerifierIdentity)
	out = contract.DesignVerifierStatusReply{Service: designVerifierIdentity, Repository: fleetDesignRepository,
		RepositoryId: 1450484391, AppId: 5962560, InstallationId: 186718702,
		Permissions:             []string{"checks:write", "contents:read", "pull_requests:read", "metadata:read"},
		FleetIdentityConfigured: designVerifierPerson(configured) && configured.AccessCommonName != "", Provider: "unknown"}
	rows, err := q.db().DesignVerifierLatest(q.ctx())
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		record := &contract.DesignVerifierObservationRecord{At: row.ObservedAt.UnixMilli()}
		if err := json.Unmarshal(row.Value, &record.Observation); err != nil {
			return out, err
		}
		switch row.Field {
		case "provider-ready", "provider-unknown":
			if out.LatestProvider == nil {
				out.LatestProvider = record
			}
			if row.Field == "provider-ready" {
				out.LastReady = record
			}
		case "pull_request":
			out.LatestPR = record
		case "merge_group":
			out.LatestMergeGroup = record
		}
	}
	setDesignVerifierReadiness(&out, nowMs())
	return out, nil
}

func setDesignVerifierReadiness(out *contract.DesignVerifierStatusReply, now int64) {
	switch o := out.LatestProvider; {
	case !out.FleetIdentityConfigured:
		out.ProviderReason = ptr("Fleet verifier access is unconfigured")
	case o == nil:
		out.ProviderReason = ptr("No authenticated provider observation")
	case o.At < now-designVerifierObservationMaxAge.Milliseconds():
		out.ProviderReason = ptr("The verifier heartbeat is stale")
	case o.Observation.State != "ready":
		out.ProviderReason = ptr("The verifier reported that the provider is unavailable")
	case deref64(o.Observation.ExpiresAt) <= now:
		out.ProviderReason = ptr("The observed installation token expired")
	default:
		out.Provider = "ready"
	}
}

func designVerifierEvidenceAbsent(r *contract.DesignVerifierEvidenceRequest) error {
	if r.Original != nil {
		return errNotFound
	}
	// The deployed verifier expects a 404. Mark only confirmed initial absences as non-errors.
	return &HTTPError{Code: http.StatusNotFound, Msg: errNotFound.Error(), Refused: true}
}

func getDesignVerifierEvidence(q *Request, r *contract.DesignVerifierEvidenceRequest) (contract.DesignVerifierEvidenceReply, error) {
	var out contract.DesignVerifierEvidenceReply
	if !designVerifierCaller(q) && (q.person == nil || !q.person.Owner) {
		return out, fail(403, "Design evidence requires the Fleet verifier grant or Fleet owner authority")
	}
	if r.Number < 1 || !forgeSHAPattern.MatchString(r.Head) || !validForgeBranch(r.Branch) {
		return out, fail(400, "Provide an exact PR number, head and branch")
	}
	lookup := "initial"
	if f := r.Original; f != nil {
		if !designVerifierCaller(q) {
			return out, fail(403, "The protected Fleet verifier identity is required for original bytes")
		}
		if !validDesignHash(f.Decision) || !validDesignHash(f.Sha256) || f.ArtifactId == "" {
			return out, fail(400, "Provide the decision, artifact and original hash")
		}
		lookup = "selected_original"
	}
	obs.From(q.ctx()).Set("fleet.design_verifier.lookup", lookup)
	rows, err := q.db().DesignVerifierPublishingSources(q.ctx(), db.DesignVerifierPublishingSourcesParams{
		Number: strconv.FormatInt(r.Number, 10), Head: r.Head, Branch: r.Branch,
	})
	if err != nil {
		return out, err
	}
	if !slices.ContainsFunc(rows, func(row db.DesignVerifierPublishingSourcesRow) bool { return row.Task != "" }) {
		return out, designVerifierEvidenceAbsent(r)
	}
	if rows[0].Task == "" {
		return out, errNotFound
	}
	task := rows[0].Task
	for _, row := range rows {
		if row.Task != task {
			return out, fail(409, "The PR head maps to more than one Fleet task")
		}
	}
	return verifyDesignWriter(q, r, task, rows)
}

func verifyDesignWriter(q *Request, r *contract.DesignVerifierEvidenceRequest, task string, sources []db.DesignVerifierPublishingSourcesRow) (contract.DesignVerifierEvidenceReply, error) {
	var out contract.DesignVerifierEvidenceReply
	t, err := taskLoad(q, task)
	if err != nil {
		return out, err
	}
	if deref(t.ProjectID) != "fleet" {
		return out, errNotFound
	}
	if !needsDesignSelection(t) {
		return out, designVerifierEvidenceAbsent(r)
	}
	if t.State == db.TaskStatePaused || t.State == db.TaskStateCancelled ||
		t.State == db.TaskStateFailed || t.State == db.TaskStateCompleted {
		return out, fail(409, "No active design admission for this Fleet task")
	}
	// The owner's newest selection governs, sealed or unsealed; an unsealed record in force outranks older sealed offers.
	if unsealed, inForce, err := unsealedDesignInForce(q, task); err != nil {
		return out, err
	} else if inForce {
		return verifyUnsealedWriter(q, r, task, sources, unsealed)
	}
	row, err := q.db().LatestDesignOffer(q.ctx(), &task)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, designVerifierEvidenceAbsent(r)
	}
	if err != nil {
		return out, err
	}
	seal, err := designRecord(row)
	if err != nil {
		return out, err
	}
	if seal == nil || deref(row.ProjectID) != "fleet" || deref(row.TaskID) != task ||
		seal.Request.Repository != fleetDesignRepository || row.State != db.QuestionStateAnswered ||
		deref(row.AnsweredBy) == "" || deref(row.Answer) == designRework {
		return out, fail(409, "This PR has no current design selection")
	}
	if ok, err := designChosenWithAuthority(q, deref(row.AnsweredBy)); err != nil {
		return out, err
	} else if !ok {
		return out, fail(409, "The current design selection was not made with Fleet owner authority")
	}
	writer, err := designWriter(row)
	if err != nil {
		return out, err
	}
	matched := false
	for _, source := range sources {
		matched = matched || source.Execution == writer
	}
	if !matched {
		return out, fail(409, "The exact PR head was not observed for the admitted Fleet writer")
	}
	option := slices.IndexFunc(seal.Request.Options, func(o contract.DesignReviewOption) bool { return o.Key == deref(row.Answer) })
	if option < 0 {
		return out, fail(409, "The selected option is absent")
	}
	selected := seal.Request.Options[option]
	reader := designArtifactReader{sourceID: selected.SourceArtifactId}
	if f := r.Original; f != nil {
		if f.Decision != seal.Digest || !slices.ContainsFunc(selected.Cases, func(c contract.DesignReviewCase) bool {
			return slices.ContainsFunc(c.Frames, func(frame contract.DesignReviewFrame) bool {
				return frame.ArtifactId == f.ArtifactId && frame.Sha256 == f.Sha256
			})
		}) {
			return out, fail(409, "The requested original is outside the current selected decision")
		}
		reader.sourceID = ""
		reader.pngID = f.ArtifactId
	}
	selectedRecipes := make(map[string]string)
	for _, c := range selected.Cases {
		selectedRecipes[c.RecipeArtifactId] = c.ScopeKey
	}
	recipes := []contract.DesignVerifierRecipe{}
	reader.read = func(id, kind, hash string, bytes []byte) error {
		switch kind {
		case "source":
			out.SourceSha256 = ptr(hash)
		case "png":
			out.Original = &contract.DesignVerifierOriginal{ArtifactId: id, Sha256: hash, Base64: base64.StdEncoding.EncodeToString(bytes)}
		case "recipe":
			key := selectedRecipes[id]
			if key == "" {
				return nil
			}
			var recipe designRecipe
			if err := json.Unmarshal(bytes, &recipe); err != nil {
				return err
			}
			r := contract.DesignVerifierRecipe{ScopeKey: key}
			if err := json.Unmarshal(bytes, &r); err != nil {
				return err
			}
			r.Sha256, r.Clock, r.TimeZone, r.Locale = ptr(hash), ptr(recipe.Clock), ptr(recipe.TimeZone), ptr(recipe.Locale)
			recipes = append(recipes, r)
			delete(selectedRecipes, id)
		}
		return nil
	}
	digest, err := readDesignDigest(q, &seal.Request, "fleet", task, deref(row.ExecutionID), false, true, &reader)
	if err != nil {
		return out, err
	}
	if digest != seal.Digest || r.Original == nil && len(recipes) != len(selected.Cases) ||
		r.Original != nil && out.Original == nil {
		return out, fail(409, "The original design evidence has changed")
	}
	// Recheck the question after reads from artifact storage. A replacement,
	// withdrawal or writer update during those reads cannot authorize a reply.
	latest, err := q.db().LatestDesignOffer(q.ctx(), &task)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, fail(409, "The Fleet owner selection changed during verification")
	}
	if err != nil {
		return out, err
	}
	if latest.ID != row.ID || latest.State != row.State || deref(latest.Answer) != deref(row.Answer) ||
		deref(latest.AnsweredBy) != deref(row.AnsweredBy) || !bytes.Equal(latest.Data, row.Data) {
		return out, fail(409, "The Fleet owner selection changed during verification")
	}
	out.Number, out.Head, out.Branch, out.Writer, out.Review, out.Recipes = r.Number, r.Head, r.Branch, writer, seal.reply(row), recipes
	out.Selection = &contract.DesignVerifierSelection{Kind: "sealed", Sha256: seal.Digest, QuestionId: row.ID}
	return out, nil
}

func init() {
	op("design_verifier_status", getDesignVerifierStatus)
	op("design_verifier_observe", observeDesignVerifier)
	op("design_verifier_evidence", getDesignVerifierEvidence)
}
