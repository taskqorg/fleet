package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	// This reserved settings key has no person in the roster.
	installationBalanceKey    = "__installation__"
	installationBalanceTarget = "installation:balancing"
)

type balancePreferenceTarget struct {
	target, field string
	extra         auditExtra
	previous      *contract.BalancePreferenceSetting
	put           func(*contract.BalancePreferenceSetting) error
	apply         func(*dispatchContext, *contract.BalancePreferenceSetting)
}

func balanceSet(q *Request, r *contract.BalanceSetRequest) (contract.BalanceSetReply, error) {
	out := contract.BalanceSetReply{Item: r.Item, Effective: contract.BalancePreferenceDefault, Preview: []contract.BalancePreview{}}
	if !isTrue(r.DryRun) {
		if err := acquireTxLock(q, DISPATCH); err != nil {
			return out, err
		}
	}
	if r.PreferenceScope != nil && (r.Field != "preference" || (r.Item.Kind != "harness" && r.Item.Kind != "model")) {
		return out, fail(400, "Preference scope applies only to harness and model preferences")
	}
	if r.Field != "preference" {
		return balanceResourceSet(q, r, out)
	}
	value, ok := jsonAs[contract.BalancePreference](r.Value)
	if !ok || !value.Valid() {
		return out, fail(400, "Expected a preference of prefer, default or avoid")
	}
	dryRun := r.DryRun != nil && *r.DryRun
	now := nowMs()
	visible, err := loadDispatchContext(q, context.Background())
	if err != nil {
		return out, err
	}
	item := r.Item
	if item.Kind == "subscription" {
		item.Id = quotaAccountID(item.Id, visible.quotaAliases)
	}
	target, err := loadBalancePreference(q, item, deref(r.PreferenceScope), !dryRun)
	if err != nil {
		return out, err
	}
	out.Item = item
	until, err := balanceUntil(r.Until, item, visible, now)
	if err != nil {
		return out, err
	}
	out.Setting = nextBalancePreference(target.previous, value, until, actor(q, "fleet"), now, r.Reason)
	if out.Setting != nil {
		out.Effective = value
	}
	if target.previous == nil && out.Setting == nil {
		return out, nil
	}
	out.Preview, err = balancePreview(q, visible, func(k *dispatchContext) { target.apply(k, out.Setting) })
	if err != nil || dryRun {
		return out, err
	}
	target.extra.Reason = deref(r.Reason)
	id, err := saveBalancePreference(q, target, out.Setting)
	if err == nil {
		out.ChangeId = &id
	}
	return out, err
}

func nextBalancePreference(previous *contract.BalancePreferenceSetting, value contract.BalancePreference, until *int64, setBy string, now int64, reason *string) *contract.BalancePreferenceSetting {
	if value == contract.BalancePreferenceDefault && until == nil {
		return nil
	}
	next := &contract.BalancePreferenceSetting{Value: value, Until: until, SetBy: setBy, SetAt: now, Reason: reason}
	if until != nil {
		prior := balancePreferenceValue(previous)
		// Restore the prior permanent value, including when replacing a temporary preference.
		at := now
		if prior.Until != nil {
			at = *prior.Until
		}
		next.Fallback = ptr(effectivePreference(prior, at))
	}
	return next
}

func balanceUntil(raw *contract.BalanceUntil, item contract.BalancePreferenceItem, k *dispatchContext, now int64) (*int64, error) {
	if raw == nil {
		return nil, nil
	}
	if string(*raw) == `"reset"` {
		if item.Kind != "subscription" {
			return nil, fail(400, "until reset requires a subscription")
		}
		var next *int64
		for _, r := range k.readings[quotaAccountID(item.Id, k.quotaAliases)] {
			if r.ResetsAt == nil || !(*r.ResetsAt > float64(now) && *r.ResetsAt < float64(math.MaxInt64)) {
				continue
			}
			reset := int64(*r.ResetsAt)
			if next == nil || reset < *next {
				next = &reset
			}
		}
		if next == nil {
			return nil, fail(409, "This subscription has no observed future reset")
		}
		return next, nil
	}
	until, ok := jsonAs[int64](*raw)
	if !ok || until <= now {
		return nil, fail(400, "until must be a future Unix timestamp in milliseconds or reset")
	}
	return &until, nil
}

func balancePreferenceValue(p *contract.BalancePreferenceSetting) contract.BalancePreferenceSetting {
	if p != nil {
		return *p
	}
	return contract.BalancePreferenceSetting{}
}

func loadBalancePreference(q *Request, item contract.BalancePreferenceItem, scope string, lock bool) (balancePreferenceTarget, error) {
	var out balancePreferenceTarget
	id := item.Id
	if id == "" || id[0] == '-' || strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return out, fail(400, "Invalid preference item id")
	}
	switch item.Kind {
	case "subscription":
		a, err := accountGet(q, id)
		if err != nil {
			return out, err
		}
		if q.person != nil && !fullAccess(q.person) && q.person.Email != a.Holder {
			return out, fail(403, "Only the holder or the owner changes this subscription")
		}
		return balancePreferenceTarget{
			target: "account:" + id, field: "preference", previous: a.Preference,
			extra: auditExtra{Holder: a.Holder, ProjectID: a.ProjectID},
			put: func(next *contract.BalancePreferenceSetting) error {
				return q.db().BalanceAccountPreferenceSet(q.ctx(), db.BalanceAccountPreferenceSetParams{ID: id, Preference: auditValue(next)})
			},
			apply: func(k *dispatchContext, next *contract.BalancePreferenceSetting) {
				k.accountPreferences[id] = balancePreferenceValue(next)
			},
		}, nil
	case "harness":
		if !contract.ProfileHarness(id).Valid() {
			return out, fail(400, "Unknown harness")
		}
	case "model":
	default:
		return out, fail(400, "Unknown preference item kind")
	}

	if scope != "director" {
		if q.person == nil || !fullAccess(q.person) {
			return out, fail(403, "Owner authority is required to change installation preferences")
		}
		return loadBalanceStoredPreference(q, installationBalanceKey, item, lock)
	}

	email, err := settingsEmail(q, nil)
	if err != nil {
		return out, err
	}
	return loadBalanceStoredPreference(q, email, item, lock)
}

func loadBalanceStoredPreference(q *Request, email string, item contract.BalancePreferenceItem, lock bool) (balancePreferenceTarget, error) {
	var out balancePreferenceTarget
	if email == "" {
		return out, fail(403, "A director is required")
	}
	id := item.Id
	if lock {
		if err := acquireTxLock(q, "person-setting:"+email); err != nil {
			return out, err
		}
	}
	field := "modelPreferences"
	if item.Kind == "harness" {
		field = "harnessPreferences"
	}
	person, err := balancePersonPayload(q, email)
	if err != nil {
		return out, err
	}
	settings := map[string]contract.BalancePreferenceSetting{}
	if raw := person[field]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return out, err
		}
	}
	if settings == nil {
		settings = map[string]contract.BalancePreferenceSetting{}
	}
	out.field = field + "." + id
	if email == installationBalanceKey {
		out.target = installationBalanceTarget
	} else {
		out.target, out.extra.Holder = "person:"+email, email
	}
	if previous, ok := settings[id]; ok {
		out.previous = &previous
	}
	out.put = func(next *contract.BalancePreferenceSetting) error {
		setBalancePreference(settings, id, next)
		if len(settings) == 0 {
			delete(person, field)
		} else {
			person[field] = jsonBytes(settings)
		}
		_, err := unscoped(q, func() (struct{}, error) {
			return struct{}{}, putPersonSettingPayload(q, email, jsonBytes(person))
		})
		return err
	}
	out.apply = func(k *dispatchContext, next *contract.BalancePreferenceSetting) {
		ps := k.settings[email]
		if item.Kind == "harness" {
			ps.HarnessPreferences = maps.Clone(ps.HarnessPreferences)
			if ps.HarnessPreferences == nil {
				ps.HarnessPreferences = map[string]contract.BalancePreferenceSetting{}
			}
			setBalancePreference(ps.HarnessPreferences, id, next)
		} else {
			ps.ModelPreferences = maps.Clone(ps.ModelPreferences)
			if ps.ModelPreferences == nil {
				ps.ModelPreferences = map[string]contract.BalancePreferenceSetting{}
			}
			setBalancePreference(ps.ModelPreferences, id, next)
		}
		k.settings[email] = ps
	}
	return out, nil
}

func balancePersonPayload(q *Request, email string) (rawObject, error) {
	payload, err := unscoped(q, func() ([]byte, error) {
		return q.db().PersonSettingPayload(q.ctx(), "person-setting:"+email)
	})
	person := rawObject{}
	if errors.Is(err, pgx.ErrNoRows) {
		return person, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(payload, &person); err != nil {
		return nil, err
	}
	if person == nil {
		return nil, errors.New("person settings payload must be an object")
	}
	return person, nil
}

func setBalancePreference(settings map[string]contract.BalancePreferenceSetting, id string, next *contract.BalancePreferenceSetting) {
	if next == nil {
		delete(settings, id)
	} else {
		settings[id] = *next
	}
}

func saveBalancePreference(q *Request, target balancePreferenceTarget, next *contract.BalancePreferenceSetting) (string, error) {
	if err := target.put(next); err != nil {
		return "", err
	}
	id, err := unscoped(q, func() (string, error) {
		return auditChange(q, target.target, target.field, target.previous, next, target.extra)
	})
	if err == nil {
		invalidateBalanceDispatch(q)
	}
	return id, err
}

func balanceUndo(q *Request, r *contract.BalanceUndoRequest) (contract.BalanceUndoReply, error) {
	var out contract.BalanceUndoReply
	if r.Change == "" {
		return out, fail(400, "Expected a change id")
	}
	if err := acquireTxLock(q, DISPATCH); err != nil {
		return out, err
	}
	change, err := q.db().BalanceAuditChange(q.ctx(), r.Change)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, fail(404, "Unknown balance change")
	}
	if err != nil {
		return out, err
	}
	if balanceResourceField(change.Field) {
		return balanceResourceUndo(q, change)
	}
	target, err := balanceJournalPreference(q, change)
	if err != nil {
		return out, err
	}
	if err := balanceCheckCurrent(q, change, auditValue(target.previous)); err != nil {
		return out, err
	}
	var previous *contract.BalancePreferenceSetting
	if len(change.Previous) > 0 {
		if err := json.Unmarshal(change.Previous, &previous); err != nil {
			return out, err
		}
	}
	target.extra.Reason = "Undo balance change"
	out.ChangeId, err = saveBalancePreference(q, target, previous)
	return out, err
}

func balanceJournalPreference(q *Request, change db.BalanceAuditChangeRow) (balancePreferenceTarget, error) {
	entity, id, _ := strings.Cut(change.Target, ":")
	switch {
	case change.Target == installationBalanceTarget:
		if !fullAccess(q.person) {
			return balancePreferenceTarget{}, fail(403, "Owner authority is required to undo installation preferences")
		}
		id = installationBalanceKey
	case entity == "person" && id != installationBalanceKey:
		if q.person != nil && q.person.Email != id {
			return balancePreferenceTarget{}, fail(403, "Only that director can undo this preference")
		}
	case entity == "account" && change.Field == "preference":
		return loadBalancePreference(q, contract.BalancePreferenceItem{Kind: "subscription", Id: id}, "", true)
	default:
		return balancePreferenceTarget{}, fail(400, "Change is outside balance preferences")
	}
	field, key, _ := strings.Cut(change.Field, ".")
	switch field {
	case "harnessPreferences":
		return loadBalanceStoredPreference(q, id, contract.BalancePreferenceItem{Kind: "harness", Id: key}, true)
	case "modelPreferences":
		return loadBalanceStoredPreference(q, id, contract.BalancePreferenceItem{Kind: "model", Id: key}, true)
	}
	return balancePreferenceTarget{}, fail(400, "Change is outside balance preferences")
}

func expireBalancePreference(q *Request, change db.BalanceAuditChangeRow, now int64) error {
	target, err := balanceJournalPreference(q, change)
	if err != nil {
		return err
	}
	if err := balanceCheckCurrent(q, change, auditValue(target.previous)); err != nil {
		return err
	}
	var next *contract.BalancePreferenceSetting
	if fallback := effectivePreference(balancePreferenceValue(target.previous), now); fallback != contract.BalancePreferenceDefault {
		next = &contract.BalancePreferenceSetting{
			Value: fallback, SetBy: actor(q, "fleet"), SetAt: now, Reason: ptr("Balance setting expired"),
		}
	}
	target.extra.Reason = "Balance setting expired"
	_, err = saveBalancePreference(q, target, next)
	return err
}

func effectivePreference(p contract.BalancePreferenceSetting, now int64) contract.BalancePreference {
	value := p.Value
	if p.Until != nil && *p.Until <= now {
		value = contract.BalancePreferenceDefault
		if p.Fallback != nil {
			value = *p.Fallback
		}
	}
	if !value.Valid() {
		return contract.BalancePreferenceDefault
	}
	return value
}

// A personal Avoid narrows any setting. A personal Prefer can only promote a candidate
// the installation has not set to Avoid. Normal inherits the installation.
func effectiveBalancePreference(installation, director contract.BalancePreferenceSetting, now int64) (contract.BalancePreferenceSetting, string) {
	switch effectivePreference(director, now) {
	case contract.BalancePreferenceAvoid:
		return director, "own"
	case contract.BalancePreferencePrefer:
		if effectivePreference(installation, now) != contract.BalancePreferenceAvoid {
			return director, "own"
		}
	}
	return installation, "inherited"
}

func effectiveBalanceSettings(installation, director contract.PersonSettings, now int64) contract.PersonSettings {
	merge := func(base, personal map[string]contract.BalancePreferenceSetting) map[string]contract.BalancePreferenceSetting {
		if len(personal) == 0 {
			return base
		}
		out := make(map[string]contract.BalancePreferenceSetting, len(base)+len(personal))
		maps.Copy(out, base)
		for id, setting := range personal {
			out[id], _ = effectiveBalancePreference(base[id], setting, now)
		}
		return out
	}
	director.HarnessPreferences = merge(installation.HarnessPreferences, director.HarnessPreferences)
	director.ModelPreferences = merge(installation.ModelPreferences, director.ModelPreferences)
	return director
}

func modelPreference(ps contract.PersonSettings, c contract.ModelClassCandidate, now int64) int {
	harness := effectivePreference(ps.HarnessPreferences[string(c.Harness)], now)
	model := effectivePreference(ps.ModelPreferences[c.Model], now)
	switch {
	case harness == contract.BalancePreferenceAvoid || model == contract.BalancePreferenceAvoid:
		return 2
	case harness == contract.BalancePreferencePrefer || model == contract.BalancePreferencePrefer:
		return 0
	default:
		return 1
	}
}

func modelClassCandidates(class contract.ModelClassDefinition) []contract.ModelClassCandidate {
	out := slices.Clone(class.Candidates)
	if class.Id == codingClass {
		out = slices.DeleteFunc(out, func(c contract.ModelClassCandidate) bool { return routineOnlyCodingModel(c.Model) })
	}
	return out
}

// orderedModelCandidates is shared by dispatch and balance reads. It ranks one tier at a time.
func orderedModelCandidates(class contract.ModelClassDefinition, ps contract.PersonSettings, now int64) []contract.ModelClassCandidate {
	out := modelClassCandidates(class)
	slices.SortStableFunc(out, func(a, b contract.ModelClassCandidate) int {
		return modelPreference(ps, a, now) - modelPreference(ps, b, now)
	})
	return out
}
