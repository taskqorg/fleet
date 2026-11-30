package main

import (
	"errors"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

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
		if seen[link.AccountId] || link.AccountId == link.QuotaAccountId {
			return reply, fail(400, "A quota link requires one distinct routing account")
		}
		seen[link.AccountId] = true
		alias, err := quotaLinkAccount(q, link.AccountId)
		if err != nil {
			return reply, err
		}
		parent := strPtr(link.QuotaAccountId)
		var fingerprint string
		if parent != nil {
			fingerprint, err = validateQuotaLink(q, alias, *parent)
			if err != nil {
				return reply, err
			}
		}
		if deref(alias.QuotaAccountID) == link.QuotaAccountId && deref(alias.QuotaIdentityFingerprint) == fingerprint {
			continue
		}
		n, err := q.db().AccountQuotaLinkSet(q.ctx(), db.AccountQuotaLinkSetParams{AccountID: alias.ID, QuotaAccountID: parent, QuotaIdentityFingerprint: strPtr(fingerprint)})
		if err != nil {
			return reply, err
		}
		if n != 1 {
			return reply, errNotFound
		}
		if err := audit(q, "account:"+alias.ID, "quotaAccountId", alias.QuotaAccountID, parent, auditExtra{Holder: deref(alias.Holder)}); err != nil {
			return reply, err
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
	left, err := quotaIdentity(q, alias)
	if err != nil {
		return "", err
	}
	right, err := quotaIdentity(q, parent)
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
func quotaIdentity(q *Request, a account) (string, error) {
	var fingerprint string
	for _, b := range a.Bindings {
		if deref(b.Readiness) != "ready" {
			return "", nil
		}
		observed, err := q.db().AccountBindingQuotaIdentity(q.ctx(), db.AccountBindingQuotaIdentityParams{
			AccountID: a.ID, HostID: deref(b.HostID), Binding: deref(b.Binding),
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		at, _ := jsonAs[int64](b.ObservedAt)
		if observed.Fingerprint == "" || observed.UpdatedAt.Before(time.UnixMilli(at)) {
			return "", nil
		}
		if fingerprint != "" && fingerprint != observed.Fingerprint {
			return "", nil
		}
		fingerprint = observed.Fingerprint
	}
	return fingerprint, nil
}
