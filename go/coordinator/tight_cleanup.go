package main

import (
	"errors"
	"slices"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	tightCleanupOperation = "account_clean_tight"
	tightCleanupPrefix    = "T-FLT-1683:" // Reuse the installed operation's receipts and one-time settlement.
	tightCleanupProject   = "fleet"
	tightCleanupHolder    = "fleet-machine-tight"
	tightCleanupPrimary   = "fleet-primary"
	tightCleanupPrimaryID = "4b144fe2-154e-4753-a6e3-f1a9c6993d0a"
)

var tightCleanupHosts = []string{"pds18-native", "windows"}

// The reviewed FLT-134 scope pins the rows, so a recreated name cannot inherit the authorization.
var tightCleanupIDs = map[string]string{
	tightCleanupPrimary:   tightCleanupPrimaryID,
	"fleet-codex-pds":     "5c3767cc-4f32-498c-80f3-2cc15381d96f",
	"fleet-codex-windows": "336bc0b8-e757-4775-b94f-336cd62463f2",
}

type tightCleanupStep struct {
	Job   string                        `json:"job"`
	Proof contract.TightCleanupRegistry `json:"proof"`
	Ready bool                          `json:"ready"`
}

func init() {
	op(tightCleanupOperation, accountCleanTight)
}

func tightCleanupStepID(phase, host string) string {
	return tightCleanupPrefix + phase + ":" + host
}

func readTightCleanupStep(q *Request, phase, host string) (tightCleanupStep, error) {
	var s tightCleanupStep
	row, err := q.db().TightCleanupCheck(q.ctx(), tightCleanupStepID(phase, host))
	if errors.Is(err, pgx.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	err = lenientDecode(row.Payload, &s)
	return s, err
}

func saveTightCleanupStep(q *Request, host string, s tightCleanupStep) error {
	return q.db().AccountCheckPut(q.ctx(), db.AccountCheckPutParams{
		ID: tightCleanupStepID(s.Proof.Phase, host), HostID: strPtr(host), Payload: jsonBytes(s),
	})
}

func accountCleanTight(q *Request, r *contract.AccountCleanTightRequest) (contract.AccountCleanTightReply, error) {
	out := contract.AccountCleanTightReply{Phase: r.Phase, State: "unconfirmed"}
	if q.person == nil || !q.person.Owner {
		return out, fail(403, "Tight cleanup requires the installation owner")
	}
	if byAgent(q) && firstString(q.hubProject, q.agentRunProject) != tightCleanupProject {
		return out, fail(403, "Agent Tight cleanup requires a Fleet project binding")
	}
	if r.Release == "" || r.Release == "dev" || version == "" || version == "dev" || r.Phase != "rollback" && r.Release != version {
		return out, fail(409, "Specify this installed signed Fleet release")
	}
	if !slices.Contains([]string{"prepare", "apply", "verify", "rollback", "commit"}, r.Phase) {
		return out, fail(400, "Expected prepare, apply, verify, rollback or commit")
	}
	err := q.app.store.Write(q.ctx(), q, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		settled, err := readTightCleanupStep(q, "commit", "")
		if err != nil {
			return err
		}
		if settled.Ready {
			out.State = "committed"
			return nil
		}
		var primary account
		var aliases []string
		if r.Phase != "rollback" {
			primary, aliases, err = tightCleanupAccounts(q)
			if err != nil {
				return err
			}
			busy, err := q.db().TightCleanupBusy(q.ctx(), tightRouteKeys(aliases))
			if err != nil {
				return err
			}
			if busy {
				return fail(409, "A Tight duplicate still has an open execution or command")
			}
		}

		type planned struct {
			proof contract.TightCleanupRegistry
			host  string
		}
		var commands []planned
		pending, refused := false, false
		for _, host := range tightCleanupHosts {
			rolled, err := readTightCleanupStep(q, "rollback", host)
			if err != nil {
				return err
			}
			if r.Phase != "rollback" && rolled.Job != "" {
				return fail(409, "Tight registry rollback has been requested")
			}
			if r.Phase == "commit" {
				if _, err := tightCleanupProof(q, "verify", host, r.Release); err != nil {
					return err
				}
				continue
			}
			s, err := readTightCleanupStep(q, r.Phase, host)
			if err != nil {
				return err
			}
			if s.Job != "" {
				if s.Proof.Release != r.Release {
					return fail(409, "Tight registry "+r.Phase+" belongs to a different release on "+host)
				}
				job, err := q.db().ExecutionByID(q.ctx(), s.Job)
				if err != nil {
					return err
				}
				switch job.State {
				case db.ExecutionStateFailed, db.ExecutionStateCancelled:
					refused = true
					continue
				case db.ExecutionStateSucceeded:
					refused = refused || !s.Ready
					continue
				}
				cmd, err := tightStepCommand(q, s, host)
				if err != nil {
					return err
				}
				if cmd.Status != "unknown" || r.Phase == "apply" {
					pending = true
					continue
				}
				// Reconcile an unknown inspect or compensation using the same
				// registry versions. Apply itself is never issued a second time.
			}
			p := contract.TightCleanupRegistry{Phase: r.Phase, Release: r.Release}
			if r.Phase != "prepare" {
				prev, err := tightCleanupProof(q, "prepare", host, r.Release)
				if err != nil {
					return err
				}
				p.Before, p.After = prev.Before, prev.After
				if r.Phase != "apply" {
					applied, err := tightAppliedCommand(q, host, r.Release)
					if err != nil {
						return err
					}
					// An unknown receipt can be reconciled by a fresh read of
					// this operation's intent and exact resulting registry.
					reconcilable := applied.Status == "completed" || applied.Status == "unknown"
					if r.Phase == "rollback" {
						if !reconcilable && applied.Status != "failed" && applied.Status != "stopped" {
							pending = true
							continue
						}
					} else if !reconcilable {
						return fail(409, "Tight registry apply has not reached reconciliation on "+host)
					}
				}
			}
			commands = append(commands, planned{proof: p, host: host})
		}
		if r.Phase == "commit" {
			if err := tightCleanupOnline(q, r.Release); err != nil {
				return err
			}
			if err := settleTightCleanup(q, primary, aliases); err != nil {
				return err
			}
			out.State = "committed"
			return saveTightCleanupStep(q, "", tightCleanupStep{
				Proof: contract.TightCleanupRegistry{Phase: "commit", Release: r.Release}, Ready: true,
			})
		}
		if len(commands) == 0 {
			out.State = "confirmed"
			if pending {
				out.State = "pending"
			}
			if refused {
				out.State = "refused"
			}
			return nil
		}
		if r.Phase != "rollback" {
			if err := tightCleanupOnline(q, r.Release); err != nil {
				return err
			}
		}
		for _, command := range commands {
			p, host := command.proof, command.host
			binding, _ := contract.TightCleanupBindings(host)
			id, err := accountInspectionJob(q, host, contract.AccountInspectPayload{
				AccountId: tightCleanupPrimaryID, Harness: "codex", Binding: &binding, NativeHostId: &host,
				Mode: ptr(contract.TightCleanupMode), TightCleanup: &p,
			}, contract.TightCleanupMode)
			if err != nil {
				return err
			}
			if err := saveTightCleanupStep(q, host, tightCleanupStep{Job: id, Proof: p}); err != nil {
				return err
			}
		}
		out.State = "pending"
		return nil
	})
	return out, err
}

func tightAppliedCommand(q *Request, host, release string) (agentCommand, error) {
	s, err := readTightCleanupStep(q, "apply", host)
	if err != nil {
		return agentCommand{}, err
	}
	if s.Job == "" || s.Proof.Release != release {
		return agentCommand{}, fail(409, "Tight registry apply was not requested on "+host)
	}
	return tightStepCommand(q, s, host)
}

func tightStepCommand(q *Request, s tightCleanupStep, host string) (agentCommand, error) {
	rows, err := q.db().CommandsOfExecution(q.ctx(), &s.Job)
	if err != nil {
		return agentCommand{}, err
	}
	if len(rows) != 1 {
		return agentCommand{}, fail(409, "Tight registry step has no unique host command")
	}
	cmd, err := commandGet(q, rows[0].ID)
	if err != nil {
		return cmd, err
	}
	legacy, keep := contract.TightCleanupBindings(host)
	if keep == "" || cmd.HostID != host || cmd.Kind != string(contract.CommandKindAccountInspect) ||
		jsonPathString(cmd.Payload, "mode") != contract.TightCleanupMode ||
		jsonPathString(cmd.Payload, "accountId") != tightCleanupPrimaryID ||
		jsonPathString(cmd.Payload, "harness") != "codex" ||
		jsonPathString(cmd.Payload, "binding") != legacy ||
		jsonPathString(cmd.Payload, "nativeHostId") != host ||
		jsonPathString(cmd.Payload, "tightCleanup.phase") != s.Proof.Phase ||
		jsonPathString(cmd.Payload, "tightCleanup.release") != s.Proof.Release {
		return cmd, fail(409, "Tight registry step command no longer matches")
	}
	return cmd, nil
}

func tightRouteKeys(aliases []string) []string {
	keys := slices.Clone(aliases)
	for _, host := range tightCleanupHosts {
		legacy, _ := contract.TightCleanupBindings(host)
		keys = append(keys, legacy)
	}
	return keys
}

// While a fixed binding is being retired, ordinary probes cannot update its
// readiness from the intermediate registry. A confirmed rollback ends the hold.
func tightCleanupProbeHeld(q *Request, a accountRec, host, binding string) (bool, error) {
	legacy, _ := contract.TightCleanupBindings(host)
	if legacy == "" || a.Harness != "codex" || a.Name != legacy || binding != legacy {
		return false, nil
	}
	applied, err := readTightCleanupStep(q, "apply", host)
	if err != nil || applied.Job == "" {
		return false, err
	}
	rolled, err := readTightCleanupStep(q, "rollback", host)
	return !rolled.Ready, err
}

func tightCleanupOnline(q *Request, release string) error {
	for _, host := range tightCleanupHosts {
		o, err := q.db().HostObservationOf(q.ctx(), host)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if o.LastSeenAt == nil || nowMs()-o.LastSeenAt.UnixMilli() >= onlineMs || jsonPathString(o.Payload, "version") != release {
			return fail(409, "Tight executor is not online on the selected release: "+host)
		}
	}
	return nil
}

func tightCleanupProof(q *Request, phase, host, release string) (contract.TightCleanupRegistry, error) {
	s, err := readTightCleanupStep(q, phase, host)
	if err != nil {
		return s.Proof, err
	}
	if !s.Ready || s.Proof.Release != release {
		return s.Proof, fail(409, "Tight registry confirmation is missing on "+host)
	}
	job, err := q.db().ExecutionByID(q.ctx(), s.Job)
	if err != nil {
		return s.Proof, err
	}
	if job.State != db.ExecutionStateSucceeded {
		return s.Proof, fail(409, "Tight registry command has not succeeded on "+host)
	}
	return s.Proof, nil
}

func recordTightCleanup(q *Request, c agentCommand, host string, received *contract.TightCleanupRegistry) error {
	p, ok := jsonAs[contract.AccountInspectPayload](c.Payload)
	if !ok || p.TightCleanup == nil || deref(p.Mode) != contract.TightCleanupMode || c.Kind != string(contract.CommandKindAccountInspect) ||
		deref(p.NativeHostId) != host || received == nil || received.Phase != p.TightCleanup.Phase || received.Release != p.TightCleanup.Release ||
		len(deref(received.Before)) != 64 || len(deref(received.After)) != 64 || deref(received.Before) == deref(received.After) {
		return fail(403, "Tight registry receipt does not match its host command")
	}
	s, err := readTightCleanupStep(q, received.Phase, host)
	if err != nil {
		return err
	}
	if s.Job != c.ExecutionID || s.Proof.Release != received.Release {
		return fail(409, "Tight registry receipt is not current")
	}
	if received.Phase != "prepare" || s.Ready {
		if !sameText(s.Proof.Before, received.Before) || !sameText(s.Proof.After, received.After) {
			return fail(409, "Tight registry versions differ")
		}
	}
	if s.Ready {
		return nil
	}
	s.Proof, s.Ready = *received, true
	return saveTightCleanupStep(q, host, s)
}

func tightCleanupAccounts(q *Request) (account, []string, error) {
	var primary account
	rows, err := accountsAll(q)
	if err != nil {
		return primary, nil, err
	}
	byName := map[string]account{}
	for _, a := range rows {
		name := deref(a.Name)
		want, ok := tightCleanupIDs[name]
		if !ok {
			continue
		}
		if byName[name].ID != "" || a.ID != want || deref(a.Harness) != "codex" || deref(a.Holder) != tightCleanupHolder ||
			deref(a.Intake) != "paused" || a.ProjectID != nil || a.TombstonedAt != nil {
			return primary, nil, fail(409, "Tight record, holder or intake changed: "+name)
		}
		byName[name] = a
	}
	primary = byName[tightCleanupPrimary]
	if primary.ID == "" || len(primary.Bindings) != 3 || primary.QuotaAccountID != nil {
		return primary, nil, fail(409, "Tight canonical record changed")
	}
	if !readyTightBinding(primary, "owner-mac", "fleet-codex") {
		return primary, nil, fail(409, "Tight Mac binding changed")
	}
	aliases := make([]string, 0, len(tightCleanupHosts))
	for _, host := range tightCleanupHosts {
		legacy, keep := contract.TightCleanupBindings(host)
		a := byName[legacy]
		if a.ID == "" || len(a.Bindings) != 1 || !readyTightBinding(a, host, legacy) || !readyTightBinding(primary, host, keep) ||
			!sameText(a.Provider, primary.Provider) || !sameJSON(a.Take, primary.Take) {
			return primary, nil, fail(409, "Tight host binding or take rule changed on "+host)
		}
		proof, err := validateQuotaLink(q, a, primary.ID)
		if err != nil {
			return primary, nil, err
		}
		if deref(a.QuotaAccountID) != primary.ID || deref(a.QuotaIdentityFingerprint) != proof {
			return primary, nil, fail(409, "Tight quota link changed on "+host)
		}
		aliases = append(aliases, a.ID)
	}
	return primary, aliases, nil
}

func readyTightBinding(a account, host, name string) bool {
	return slices.ContainsFunc(a.Bindings, func(b accountBinding) bool {
		return deref(b.HostID) == host && deref(b.Binding) == name && deref(b.Readiness) == "ready" &&
			(b.Login == nil || b.Login.State != "waiting")
	})
}

func settleTightCleanup(q *Request, primary account, aliases []string) error {
	ctx := q.ctx()
	keys := tightRouteKeys(aliases)
	ids, err := q.db().TightCleanupPinnedSessions(ctx, keys)
	if err != nil {
		return err
	}
	locks := make([]string, 0, len(ids))
	for _, id := range ids {
		locks = append(locks, "session:"+id)
	}
	return q.app.store.Write(ctx, q, locks, func(q *Request) error {
		// Keep the historical execution and its effectiveAccount for native-home detection.
		if err := q.db().TightCleanupRedirect(ctx, db.TightCleanupRedirectParams{Aliases: keys, Survivor: primary.ID}); err != nil {
			return err
		}
		for _, host := range tightCleanupHosts {
			binding, _ := contract.TightCleanupBindings(host)
			if err := q.db().TightCleanupCatalogue(ctx, db.TightCleanupCatalogueParams{TargetHost: host, BindingName: binding}); err != nil {
				return err
			}
		}
		if err := q.db().TightCleanupRemoveChecks(ctx, aliases); err != nil {
			return err
		}
		if err := q.db().TightCleanupRemoveInspections(ctx, aliases); err != nil {
			return err
		}
		if err := q.db().TightCleanupRemoveLatest(ctx, aliases); err != nil {
			return err
		}
		if err := q.db().TightCleanupRemoveProvenLatest(ctx, aliases); err != nil {
			return err
		}
		for _, id := range aliases {
			if n, err := q.db().AccountDelete(ctx, id); err != nil {
				return err
			} else if n != 1 {
				return fail(409, "Tight duplicate disappeared before settlement")
			}
			if err := audit(q, "deleted-account:"+id, "account", id, primary.ID, auditExtra{Holder: deref(primary.Holder), Reason: "FLT-134"}); err != nil {
				return err
			}
		}
		return nil
	})
}
