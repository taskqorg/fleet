package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"

	"fleet/contract"

	"github.com/jackc/pgx/v5"
)

func balanceSet(q *Request, r *contract.BalanceSetRequest) (contract.BalanceSetReply, error) {
	out := contract.BalanceSetReply{Item: r.Item, Effective: contract.BalancePreferenceDefault}
	if r.Field != "preference" || r.Item.Kind != "harness" && r.Item.Kind != "model" {
		return out, fail(400, "balance_set supports preference on a harness or model")
	}
	email, err := settingsEmail(q, nil)
	if err != nil {
		return out, err
	}
	if email == "" {
		return out, fail(403, "A director is required")
	}
	id := r.Item.Id
	if id == "" || id[0] == '-' || strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return out, fail(400, "Invalid preference item id")
	}
	if r.Item.Kind == "harness" && !contract.ProfileHarness(id).Valid() {
		return out, fail(400, "Unknown harness")
	}
	if err := acquireTxLock(q, "person-setting:"+email); err != nil {
		return out, err
	}
	now := nowMs()
	if r.Until != nil && *r.Until <= now {
		return out, fail(400, "until must be a future Unix timestamp in milliseconds")
	}
	field := "modelPreferences"
	if r.Item.Kind == "harness" {
		field = "harnessPreferences"
	}
	rowID := "person-setting:" + email
	payload, err := unscoped(q, func() ([]byte, error) {
		return q.db().PersonSettingPayload(q.ctx(), rowID)
	})
	person := rawObject{}
	if err == nil {
		err = json.Unmarshal(payload, &person)
	} else if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	if err != nil {
		return out, err
	}
	if person == nil {
		return out, errors.New("person settings payload must be an object")
	}
	settings := map[string]contract.BalancePreferenceSetting{}
	if raw := person[field]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return out, err
		}
	}
	prev, exists := settings[id]
	var previous *contract.BalancePreferenceSetting
	if exists {
		previous = &prev
	}
	if r.Value == contract.BalancePreferenceDefault && r.Until == nil {
		if !exists {
			return out, nil
		}
		delete(settings, id)
	} else {
		next := contract.BalancePreferenceSetting{Value: r.Value, Until: r.Until, SetBy: actor(q, email), SetAt: now, Reason: r.Reason}
		if r.Until != nil {
			fallback := effectivePreference(prev, now)
			if prev.Until != nil {
				fallback = effectivePreference(prev, *prev.Until)
			}
			next.Fallback = &fallback
		}
		if settings == nil {
			settings = map[string]contract.BalancePreferenceSetting{}
		}
		settings[id] = next
		out.Setting, out.Effective = &next, r.Value
	}
	if len(settings) == 0 {
		delete(person, field)
	} else {
		person[field] = jsonBytes(settings)
	}
	change, err := unscoped(q, func() (string, error) {
		if err := putPersonSettingPayload(q, email, jsonBytes(person)); err != nil {
			return "", err
		}
		return auditChange(q, "person:"+email, field+"."+id, previous, out.Setting, auditExtra{Holder: email, Reason: deref(r.Reason)})
	})
	if err == nil {
		out.ChangeId = &change
		afterCommit(q, q.app.wakeDispatch)
	}
	return out, err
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

// orderedModelCandidates is shared by dispatch and balance reads. Requirements are evaluated per candidate in dispatch.
func orderedModelCandidates(class contract.ModelClassDefinition, ps contract.PersonSettings, now int64) []contract.ModelClassCandidate {
	out := slices.Clone(class.Candidates)
	slices.SortStableFunc(out, func(a, b contract.ModelClassCandidate) int {
		return modelPreference(ps, a, now) - modelPreference(ps, b, now)
	})
	return out
}
