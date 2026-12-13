package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "balance-expiry", time.Minute, func(ctx context.Context) error {
			return expireBalanceSettings(ctx, a, nowMs())
		})
	})
}

type balanceResource struct {
	previous      json.RawMessage
	extra         auditExtra
	target, field string
	put           func(json.RawMessage) error
	apply         func(*dispatchContext, json.RawMessage)
}

type balanceExpiry struct {
	Until    *int64          `json:"until"`
	Fallback json.RawMessage `json:"fallback"`
}

func (k *dispatchContext) pausedSubscriptionIDs(id string) []string {
	root := quotaAccountID(id, k.quotaAliases)
	var paused []string
	for _, account := range k.accounts {
		if (account.ID == id || account.ID == root) && firstString(k.accountIntakeOverrides[account.ID], deref(account.Intake)) == "paused" {
			paused = append(paused, account.ID)
		}
	}
	return paused
}

func pauseCandidate(q *Request, c *candidate, paused []string) error {
	for _, id := range paused {
		change, err := q.db().BalanceLatestChange(q.ctx(), db.BalanceLatestChangeParams{Target: "account:" + id, Field: "intake"})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		expiry, _ := jsonAs[balanceExpiry](change.Payload)
		if expiry.Until == nil || !sameJSON(change.Value, jsonBytes("paused")) || sameJSON(expiry.Fallback, jsonBytes("paused")) {
			c.ResumeAt = 0
			break
		}
		c.ResumeAt = max(c.ResumeAt, *expiry.Until)
	}
	name := firstString(deref(c.Subscription.Name), c.Subscription.ID)
	detail := "Subscription " + name + " is Paused"
	if c.deferQualification || c.ResumeAt != 0 {
		detail = subscriptionPauseMessage("Subscription "+name+" is paused", c.ResumeAt)
	}
	skipCandidate(c, RefusalSubscriptionPaused, "subscription:"+c.Subscription.ID+":paused", detail)
	return nil
}

func subscriptionPauseMessage(reason string, resumeAt int64) string {
	if resumeAt == 0 {
		return reason + ", no resume time recorded"
	}
	return reason + ", scheduled to resume " + time.UnixMilli(resumeAt).UTC().Format("Jan 2, 15:04 UTC")
}

func balanceResourceSet(q *Request, r *contract.BalanceSetRequest, out contract.BalanceSetReply) (contract.BalanceSetReply, error) {
	kind, field := r.Item.Kind, r.Field
	value := r.Value
	switch {
	case field == "intake" && (kind == "host" || kind == "subscription"):
		mode, _ := jsonAs[string](value)
		switch mode {
		case "in":
			value = jsonBytes("all")
		case "out":
			value = jsonBytes("paused")
		case "spare":
			if kind != "host" {
				return out, fail(400, "Only hosts support spare intake")
			}
		default:
			return out, fail(400, "Invalid intake")
		}
	case field == "cap" && kind == "host":
		n, ok := jsonAs[int64](value)
		if !isNull(value) && (!ok || n < 1) {
			return out, fail(400, "cap must be a positive integer or null")
		}
		field = "maxConcurrent"
	case field == "weights" && kind == "installation":
		if !isNull(value) {
			weights, ok := jsonAs[[]*int64](value)
			if !ok || slices.Contains(weights, nil) {
				return out, fail(400, "Expected ten whole tokens across Codex, Antigravity and Claude")
			}
			tokens := make([]int64, len(weights))
			for i, weight := range weights {
				tokens[i] = *weight
			}
			if !validBalanceWeights(tokens) {
				return out, fail(400, "Expected ten whole tokens across Codex, Antigravity and Claude")
			}
			value = jsonBytes(tokens)
		}
	case field == "switchPct" && kind == "subscription":
		pct, ok := jsonAs[float64](value)
		if !isNull(value) && (!ok || !(pct > 0 && pct <= 100)) {
			return out, fail(400, "switchPct: a positive percentage up to 100 or null")
		}
	case field == "take" && kind == "subscription":
		// The account holder and both rule values are checked after loading the target.
	case field == "only" && kind == "project":
		if _, err := parseBalanceOnly(value); err != nil {
			return out, err
		}
	default:
		return out, fail(400, "Unsupported balance field on this item")
	}
	dryRun := isTrue(r.DryRun)
	visible, err := loadDispatchContext(q, context.Background())
	if err != nil {
		return out, err
	}
	if kind == "subscription" && field == "switchPct" {
		out.Item.Id = quotaAccountID(out.Item.Id, visible.quotaAliases)
	}
	resource, err := loadBalanceResource(q, kind, out.Item.Id, field, !dryRun)
	if err != nil {
		return out, err
	}
	if field == "take" {
		value, err = validateTakeProjects(q, resource.extra.Holder, value)
		if err != nil {
			return out, err
		}
		if err := checkBalanceTakeScope(q, resource.previous, value); err != nil {
			return out, err
		}
	}
	resource.extra.Until, err = balanceUntil(r.Until, out.Item, visible, nowMs())
	if err != nil {
		return out, err
	}
	out.Value = &r.Value
	if field == "take" {
		out.Value = &value
	}
	apply := func(k *dispatchContext) { resource.apply(k, value) }
	if kind == "subscription" && field == "intake" {
		out.Warning = balanceCoverageWarning(visible, apply, nowMs())
	}
	out.Preview, err = balancePreview(q, visible, apply)
	if err != nil || dryRun {
		return out, err
	}
	if resource.extra.Until != nil {
		resource.extra.Fallback = resource.previous
		previous, err := balanceLatestChange(q, resource.target, field)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
		if expiry, ok := jsonAs[balanceExpiry](previous.Payload); ok && expiry.Until != nil && sameJSON(previous.Value, resource.previous) {
			resource.extra.Fallback = expiry.Fallback
		}
	}
	resource.extra.Reason = deref(r.Reason)
	id, err := saveBalanceResource(q, resource, value)
	if err == nil {
		out.ChangeId = &id
	}
	return out, err
}

func loadBalanceResource(q *Request, kind, id, field string, lock bool) (balanceResource, error) {
	var r balanceResource
	r.field = field
	switch {
	case kind == "host" && (field == "intake" || field == "maxConcurrent"):
		host, err := liveHost(q, id)
		if err != nil {
			return r, err
		}
		if host == nil {
			return r, fail(404, "Unknown host")
		}
		if q.person != nil && !fullAccess(q.person) && q.person.Email != host.holder() {
			return r, fail(403, "Only the holder or the owner changes this host")
		}
		r.target, r.extra.Holder, r.extra.ProjectID = "host:"+id, host.holder(), host.ProjectID
		r.previous = jsonBytes(host.MaxConcurrent)
		if field == "intake" {
			r.previous = jsonBytes(host.Intake)
		}
		r.put = func(value json.RawMessage) error {
			p := db.HostPatchParams{ID: "host:" + id, Patch: []byte("{}")}
			if field == "intake" {
				mode, ok := jsonAs[string](value)
				if !ok {
					mode = "all"
				}
				p.Intake = &mode
			} else {
				p.Patch = jsonBytes(rawObject{"maxConcurrent": value})
			}
			return q.db().HostPatch(q.ctx(), p)
		}
		r.apply = func(k *dispatchContext, value json.RawMessage) {
			h, ok := k.hosts[id]
			if !ok {
				return
			}
			if field == "intake" {
				h.Intake, _ = jsonAs[*string](value)
			} else {
				h.MaxConcurrent, _ = jsonAs[*int64](value)
			}
			k.hosts[id] = h
		}
	case kind == "installation" && field == "weights":
		if id != "balancing" {
			return r, fail(404, "Unknown installation setting")
		}
		return loadBalanceWeights(q, lock)
	case kind == "subscription" && field == "switchPct":
		a, err := accountGet(q, id)
		if lock {
			a, err = accountGetForUpdate(q, id)
		}
		if err != nil {
			return r, err
		}
		if q.person != nil && !fullAccess(q.person) && q.person.Email != a.Holder {
			return r, fail(403, "Only the holder or the owner changes this subscription")
		}
		r.target, r.extra.Holder, r.extra.ProjectID = "account:"+id, a.Holder, a.ProjectID
		r.previous = nullRaw(a.SwitchPct)
		r.put = func(value json.RawMessage) error {
			a.SwitchPct = value
			return accountPut(q, a)
		}
		r.apply = func(k *dispatchContext, value json.RawMessage) {
			if index := slices.IndexFunc(k.accounts, func(a dispatchAccountRec) bool { return a.ID == id }); index >= 0 {
				k.accounts[index].SwitchPct, _ = jsonAs[*float64](value)
			}
		}
	case kind == "subscription" && (field == "intake" || field == "take"):
		a, err := accountGet(q, id)
		if err != nil {
			return r, err
		}
		if q.person != nil && !fullAccess(q.person) && q.person.Email != a.Holder {
			return r, fail(403, "Only the holder or the owner changes this subscription")
		}
		r.target, r.extra.Holder, r.extra.ProjectID = "account:"+id, a.Holder, a.ProjectID
		if field == "take" {
			r.previous = a.Take
			r.put = func(value json.RawMessage) error {
				return q.db().BalanceAccountTakeSet(q.ctx(), db.BalanceAccountTakeSetParams{ID: id, Take: value})
			}
			r.apply = func(k *dispatchContext, value json.RawMessage) {
				if index := slices.IndexFunc(k.accounts, func(a dispatchAccountRec) bool { return a.ID == id }); index >= 0 {
					k.accounts[index].takeProjects = takeProjectsOf(value)
				}
			}
			break
		}
		r.previous = jsonBytes(a.Intake)
		r.put = func(value json.RawMessage) error {
			mode, ok := jsonAs[string](value)
			if !ok {
				mode = "all"
			}
			return q.db().BalanceAccountIntakeSet(q.ctx(), db.BalanceAccountIntakeSetParams{ID: id, Intake: mode})
		}
		r.apply = func(k *dispatchContext, value json.RawMessage) {
			if k.accountIntakeOverrides == nil {
				k.accountIntakeOverrides = map[string]string{}
			}
			k.accountIntakeOverrides[id], _ = jsonAs[string](value)
		}
	case kind == "project" && field == "only":
		if q.person != nil && !mayEditProject(q) {
			return r, fail(403, "Authenticated operator required")
		}
		head, err := headOf(q, "project", id, lock)
		if err != nil {
			return r, err
		}
		if head == nil || head.Retired != nil || q.person != nil && !mayAccessProjectID(q.person, id) {
			return r, fail(404, "Unknown project")
		}
		bundle := recOf(json.RawMessage(head.Content))
		settings := recOf(bundle["settings"])
		placement := recOf(settings["placement"])
		r.target, r.extra.ProjectID = "project:"+id, &id
		r.previous = placement["only"]
		r.put = func(value json.RawMessage) error {
			if head.state() == contract.DefinitionStateRepositoryChanged {
				return fail(409, "Project source changed; reload and review before saving")
			}
			if isNull(value) {
				delete(placement, "only")
			} else {
				placement["only"] = value
			}
			settings["placement"] = jsonBytes(placement)
			bundle["settings"] = jsonBytes(settings)
			checked, err := projectBundle(id, rawObject(bundle))
			if err != nil {
				return err
			}
			text, err := canonicalText(checked)
			if err != nil {
				return err
			}
			_, err = appendRevision(q, "project", id, head.Head, &text, head.RepoSha, "editor", "Change project placement")
			return err
		}
		r.apply = func(k *dispatchContext, value json.RawMessage) {
			only, _ := jsonAs[contract.BalanceOnly](value)
			if k.projectPlacement == nil {
				k.projectPlacement = map[string]contract.BalanceOnly{}
			}
			k.projectPlacement[id] = only
		}
	default:
		return r, fail(400, "Unsupported balance field on this item")
	}
	return r, nil
}

func saveBalanceResource(q *Request, resource balanceResource, value json.RawMessage) (string, error) {
	value = orNull(value)
	if resource.field == "intake" && isNull(value) {
		value = jsonBytes("all")
	}
	if err := resource.put(value); err != nil {
		return "", err
	}
	if strings.HasPrefix(resource.target, "host:") || resource.field == "only" {
		if err := wakeWaitingScripts(q); err != nil {
			return "", err
		}
	}
	id, err := auditChange(q, resource.target, resource.field, resource.previous, value, resource.extra)
	if err == nil {
		invalidateBalanceDispatch(q)
	}
	return id, err
}

func balanceResourceTarget(change db.BalanceAuditChangeRow) (kind, id string) {
	kind, id, _ = strings.Cut(change.Target, ":")
	if kind == "account" {
		kind = "subscription"
	}
	return kind, id
}

func checkBalanceTakeScope(q *Request, before, after json.RawMessage) error {
	if scopeOf(q.person) == nil {
		return nil
	}
	projects, err := projectIDs(q)
	if err != nil {
		return err
	}
	if !balanceTakeVisible(takeProjectsOf(before), projects) || !balanceTakeVisible(takeProjectsOf(after), projects) {
		return fail(403, "Changing this take rule requires visibility of all affected projects")
	}
	return nil
}

func balanceResourceUndo(q *Request, change db.BalanceAuditChangeRow) (contract.BalanceUndoReply, error) {
	var out contract.BalanceUndoReply
	kind, id := balanceResourceTarget(change)
	resource, err := loadBalanceResource(q, kind, id, change.Field, true)
	if err != nil {
		return out, err
	}
	if err := balanceCheckCurrent(q, change, resource.previous); err != nil {
		return out, err
	}
	p, err := unscoped(q, func() (db.BalancePreviousChangePayloadRow, error) {
		return q.db().BalancePreviousChangePayload(q.ctx(), db.BalancePreviousChangePayloadParams{
			Target: change.Target, Field: change.Field, Seq: change.Seq,
		})
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	var expiry balanceExpiry
	if sameJSON(p.Value, change.Previous) {
		expiry, _ = jsonAs[balanceExpiry](p.Payload)
	}
	resource.extra.Until, resource.extra.Fallback = expiry.Until, expiry.Fallback
	value := change.Previous
	if expiry.Until != nil && *expiry.Until <= nowMs() {
		resource.extra.Until, resource.extra.Fallback = nil, nil
		value = expiry.Fallback
	}
	if resource.field == "take" {
		if err := checkBalanceTakeScope(q, resource.previous, value); err != nil {
			return out, err
		}
	}
	resource.extra.Reason = "Undo balance change"
	out.ChangeId, err = saveBalanceResource(q, resource, value)
	return out, err
}

// Look across holders once write authority over the target is established.
func balanceLatestChange(q *Request, target, field string) (db.BalanceLatestChangeRow, error) {
	return unscoped(q, func() (db.BalanceLatestChangeRow, error) {
		return q.db().BalanceLatestChange(q.ctx(), db.BalanceLatestChangeParams{Target: target, Field: field})
	})
}

func balanceCheckCurrent(q *Request, change db.BalanceAuditChangeRow, previous json.RawMessage) error {
	latest, err := balanceLatestChange(q, change.Target, change.Field)
	if err != nil {
		return err
	}
	if latest.ID != change.ID || !sameJSON(change.Value, previous) {
		return fail(409, "A newer setting change superseded this change")
	}
	return nil
}

// Expiry rechecks the current journal row and setting under the same lock as
// balance_set, so a newer operator change wins over a scheduled restoration.
func expireBalanceSettings(ctx context.Context, a *App, now int64) error {
	var ids []string
	err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		ids, err = q.db().BalanceExpiredChanges(q.ctx(), now)
		return err
	})
	if err != nil || len(ids) == 0 {
		return err
	}
	// Each journal item has its own transaction, so unrelated person and
	// project settings can expire independently in any journal order.
	for _, id := range ids {
		err = errors.Join(err, a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			change, err := q.db().BalanceAuditChange(q.ctx(), id)
			if err != nil {
				return err
			}
			if balanceResourceField(change.Field) {
				err = expireBalanceResource(q, change)
			} else {
				err = expireBalancePreference(q, change, now)
			}
			var he *HTTPError
			if asHTTP(err, &he) && (he.Code == 404 || he.Code == 409) {
				return nil
			}
			if err == nil {
				wakeDispatchAfter(q)
			}
			return err
		}))
	}
	return err
}

func expireBalanceResource(q *Request, change db.BalanceAuditChangeRow) error {
	kind, id := balanceResourceTarget(change)
	resource, err := loadBalanceResource(q, kind, id, change.Field, true)
	if err != nil {
		return err
	}
	if err := balanceCheckCurrent(q, change, resource.previous); err != nil {
		return err
	}
	expiry, _ := jsonAs[balanceExpiry](change.Payload)
	resource.extra.Reason = "Balance setting expired"
	_, err = saveBalanceResource(q, resource, expiry.Fallback)
	return err
}

func balanceResourceField(field string) bool {
	return field == "intake" || field == "maxConcurrent" || field == "only" || field == "take" || field == "weights" || field == "switchPct"
}

// Dispatch refreshes a pass snapshot after a balance write. The pending flag
// covers the interval between releasing the database lock and the commit hook.
func invalidateBalanceDispatch(q *Request) {
	q.app.balancePending.Add(1)
	afterCommit(q, func() {
		q.app.balanceEpoch.Add(1)
		q.app.balancePending.Add(-1)
	})
	afterRollback(q, func() { q.app.balancePending.Add(-1) })
}
