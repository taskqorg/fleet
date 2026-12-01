package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("account_quotas_link", accountQuotasLink)
}

// accountQuotasLink validates native identity and changes quota links atomically.
// The account selected for routing always retains its own authority and bindings.
func accountQuotasLink(q *Request, req *contract.AccountQuotasLinkRequest) (contract.AccountQuotasLinkReply, error) {
	reply := contract.AccountQuotasLinkReply{Links: req.Links}
	if len(req.Links) == 0 {
		return reply, fail(400, "Expected quota links")
	}
	seen := map[string]bool{}
	for _, link := range req.Links {
		target, unlink := deref(link.QuotaAccountId), link.Unlink != nil && *link.Unlink
		if link.AccountId == "" || seen[link.AccountId] || link.AccountId == target {
			return reply, fail(400, "A quota link requires one distinct routing account")
		}
		if target == "" && !unlink || target != "" && unlink {
			return reply, fail(400, "Specify one quota account or explicitly unlink")
		}
		seen[link.AccountId] = true
		alias, err := quotaLinkAccount(q, link.AccountId)
		if err != nil {
			return reply, err
		}
		parent := strPtr(target)
		var fingerprint string
		if parent != nil {
			fingerprint, err = validateQuotaLink(q, alias, *parent)
			if err != nil {
				return reply, err
			}
		}
		if deref(alias.QuotaAccountID) == target && deref(alias.QuotaIdentityFingerprint) == fingerprint {
			continue
		}
		n, err := q.db().AccountQuotaLinkSet(q.ctx(), db.AccountQuotaLinkSetParams{AccountID: alias.ID, QuotaAccountID: parent, QuotaIdentityFingerprint: strPtr(fingerprint)})
		if err != nil {
			return reply, err
		}
		if n != 1 {
			return reply, errNotFound
		}
		extra := auditExtra{Holder: deref(alias.Holder)}
		if deref(alias.QuotaAccountID) != target {
			if err := audit(q, "account:"+alias.ID, "quotaAccountId", alias.QuotaAccountID, parent, extra); err != nil {
				return reply, err
			}
		}
		if deref(alias.QuotaIdentityFingerprint) != fingerprint {
			if err := audit(q, "account:"+alias.ID, "quotaIdentityFingerprint", alias.QuotaIdentityFingerprint, strPtr(fingerprint), extra); err != nil {
				return reply, err
			}
		}
	}
	return reply, nil
}

func quotaLinkAccount(q *Request, id string) (account, error) {
	r, err := q.db().AccountRowOf(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return account{}, errNotFound
	}
	return accountOf(r), err
}

func validateQuotaLink(q *Request, alias account, id string) (string, error) {
	parent, err := quotaLinkAccount(q, id)
	if err != nil {
		return "", err
	}
	if deref(alias.Harness) != "codex" || deref(parent.Harness) != "codex" ||
		deref(alias.Holder) == "" || deref(alias.Holder) != deref(parent.Holder) || parent.QuotaAccountID != nil {
		return "", fail(409, "Quota links require Codex accounts of the same holder and a canonical quota target")
	}
	hasAliases, err := q.db().AccountQuotaHasAliases(q.ctx(), alias.ID)
	if err != nil {
		return "", err
	}
	if hasAliases {
		return "", fail(409, "A canonical quota account with links cannot become a quota alias")
	}
	left, err := quotaIdentity(q, alias, nil)
	if err != nil {
		return "", err
	}
	right, err := quotaIdentity(q, parent, nil)
	if err != nil {
		return "", err
	}
	if left == "" || right == "" {
		return "", fail(409, "Every binding needs current native quota identity proof")
	}
	if left != right {
		return "", fail(409, "Native provider quota identities differ")
	}
	return left, nil
}

// quotaIdentity returns an empty fingerprint when any binding lacks matching current proof.
func quotaIdentity(q *Request, a account, timing *quotaReadTiming) (string, error) {
	var fingerprint string
	for _, b := range a.Bindings {
		if deref(b.Readiness) != "ready" {
			return "", nil
		}
		// The account was already read under the caller's scope. Only its binding's
		// derived proof is consulted here, without widening reading visibility.
		observed, err := timedQuotaRead(timing, func() (db.AccountBindingQuotaIdentityRow, error) {
			return unscoped(q, func() (db.AccountBindingQuotaIdentityRow, error) {
				queries, ctx := q.db(), q.ctx()
				params := db.AccountBindingQuotaIdentityParams{
					AccountID: a.ID, HostID: deref(b.HostID), Binding: deref(b.Binding),
				}
				var sqlSpan *obs.Span
				if timing != nil && timing.traceCtx != nil {
					_, sqlSpan = obs.Start(timing.traceCtx, "dispatch.context.quota-binding-proof.sql", obs.KindInternal)
					sqlSpan.Set("db.call.ordinal", strconv.Itoa(timing.calls+1))
				}
				row, err := queries.AccountBindingQuotaIdentity(ctx, params)
				if errors.Is(err, pgx.ErrNoRows) {
					sqlSpan.End(nil)
				} else {
					sqlSpan.End(err)
				}
				return row, err
			})
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if observed.Fingerprint == "" || observed.ProbeStartedAt < b.quotaIdentityAfter() {
			return "", nil
		}
		if fingerprint != "" && fingerprint != observed.Fingerprint {
			return "", nil
		}
		fingerprint = observed.Fingerprint
	}
	return fingerprint, nil
}

// Keep the aggregate timing and count for each quota-link read stage.
type quotaReadTiming struct {
	elapsed  time.Duration
	calls    int
	traceCtx context.Context
}

func timedQuotaRead[T any](timing *quotaReadTiming, read func() (T, error)) (T, error) {
	if timing == nil {
		return read()
	}
	start := time.Now()
	value, err := read()
	timing.elapsed += time.Since(start)
	timing.calls++
	return value, err
}

func (t *quotaReadTiming) record(span *obs.Span, stage string) {
	key := "fleet.quota_links." + stage
	span.Set(key+"_us", strconv.FormatInt(t.elapsed.Microseconds(), 10))
	span.Set(key+"_calls", strconv.Itoa(t.calls))
}
